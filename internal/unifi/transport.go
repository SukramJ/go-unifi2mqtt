// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

// Package unifi is the shared HTTP layer both UniFi API clients sit on:
// TLS configuration, timeouts, retry with backoff, rate-limit handling
// and redaction on the way to the log.
//
// The subpackages hold the two API flavours — integration (official,
// API-key authenticated) and classic (unofficial, cookie session). This
// package additionally provides the Facade that combines them, so
// nothing above it needs to know which surface answered a call
// (CONCEPT.md §3.3).
package unifi

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// maxErrorBodyBytes bounds how much of a failed response is read for
// the error message. A console returning an HTML error page would
// otherwise land megabytes of markup in a log line.
const maxErrorBodyBytes = 8 << 10

// How much of one response is read, counted after decompression, because
// that is what lands in memory.
//
// MaxResponseBytes is the limit of a request that names none. The largest
// answer of the Integration API is a page of 200 objects: this leaves
// 40 KB for each. The largest object among its fixtures has 1.2 KB, but
// those are hand-written (testdata/README.md of the integration package);
// how large a console's objects get is not recorded in this repository.
//
// MaxListBytes is for the classic API's lists, which come in one piece
// whatever the size of the site. It leaves 3 KB for each of 20,000
// clients, the most the Integration API client reads of one list, or
// 64 KB for each of 1,000 devices. How large the classic API's records
// get is not recorded in this repository.
const (
	MaxResponseBytes = 8 << 20
	MaxListBytes     = 64 << 20
)

// Doer is the subset of *http.Client the transport uses, so tests can
// inject a stub without spinning up a server.
type Doer interface {
	Do(req *http.Request) (*http.Response, error)
}

// TransportConfig configures a [Transport].
type TransportConfig struct {
	// BaseURL is the console origin, e.g. "https://192.168.1.1:443".
	BaseURL string
	// Timeout bounds a single request attempt.
	Timeout time.Duration
	// Retries is the number of additional attempts after a transient
	// failure. Zero means one attempt total.
	Retries int
	// VerifyTLS enables certificate verification against the system roots.
	VerifyTLS bool
	// CAFile is an optional PEM bundle trusted in addition to the system
	// roots. Naming one enables verification, also without VerifyTLS.
	CAFile string
	// Logger receives retry and rate-limit diagnostics.
	Logger *slog.Logger
	// Client overrides the HTTP client. Tests inject one here; leaving
	// it nil builds a client from the TLS settings above.
	Client Doer
}

// Transport performs HTTP requests against a UniFi console.
//
// It is safe for concurrent use: the bounded worker pool that fetches
// per-device statistics shares one Transport across goroutines.
type Transport struct {
	base    string
	retries int
	client  Doer
	log     *slog.Logger
}

// NewTransport builds a Transport. It returns an error only for a
// configuration problem it cannot recover from, such as an unreadable
// or malformed CA bundle — silently falling back to the system roots
// there would turn an operator's explicit trust decision into a
// surprise.
func NewTransport(cfg TransportConfig) (*Transport, error) {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}

	client := cfg.Client
	if client == nil {
		tlsCfg, err := buildTLSConfig(cfg.VerifyTLS, cfg.CAFile)
		if err != nil {
			return nil, err
		}
		client = &http.Client{
			Timeout: cfg.Timeout,
			Transport: &http.Transport{
				TLSClientConfig:   tlsCfg,
				ForceAttemptHTTP2: true,
			},
		}
	}

	return &Transport{
		base:    strings.TrimRight(cfg.BaseURL, "/"),
		retries: max(cfg.Retries, 0),
		client:  client,
		log:     log,
	}, nil
}

// buildTLSConfig assembles the console's TLS settings.
//
// UniFi consoles serve a self-signed certificate on their LAN address,
// so operators overwhelmingly run with verification off. That is an
// explicit, warned-about choice (see config.Config.Warnings); CAFile is
// the documented way to get verification back by trusting the console's
// own certificate, and does so by itself: with verification off nothing
// would read it.
func buildTLSConfig(verify bool, caFile string) (*tls.Config, error) {
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		//nolint:gosec // G402: deliberate, operator-controlled opt-out for
		// self-signed console certificates (VERIFY_TLS).
		InsecureSkipVerify: !verify && caFile == "",
	}
	if caFile == "" {
		return cfg, nil
	}

	pem, err := os.ReadFile(caFile) //nolint:gosec // operator-supplied path is the point
	if err != nil {
		return nil, fmt.Errorf("unifi: read CA_FILE %s: %w", caFile, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("unifi: CA_FILE %s contains no usable certificate", caFile)
	}
	cfg.RootCAs = pool
	return cfg, nil
}

// Request describes one call.
type Request struct {
	Method string
	// Path is appended to the base URL, e.g.
	// "/proxy/network/integration/v1/sites". An id in it goes through
	// [url.PathEscape]; a path with an empty segment, "." or "..", which
	// that leaves alone, is refused.
	Path string
	// Query is optional; nil sends no query string.
	Query url.Values
	// Body is marshalled as JSON when non-nil.
	Body any
	// Header carries per-request headers such as X-API-KEY.
	Header http.Header
	// Out receives the decoded JSON response when non-nil. A nil Out
	// discards the body, which is what actuator calls want.
	Out any
	// Raw receives the response body unread when non-nil. It is for a
	// command whose answer has to be looked at: a body that is not the
	// expected JSON is the caller's to judge, and no reason to send the
	// command again.
	Raw *[]byte
	// NoRateLimitRetry hands a 429 back instead of waiting and repeating
	// the request. For a login the repetition is one more attempt on an
	// account the console is about to lock.
	NoRateLimitRetry bool
	// Once is for an action that would be carried out a second time, such as
	// a power cycle: it is sent again only when it surely did not reach the
	// console.
	Once bool
	// MaxBytes bounds the decompressed response; zero is
	// [MaxResponseBytes].
	MaxBytes int64
}

// BaseURL returns the console origin this transport talks to.
func (t *Transport) BaseURL() string { return t.base }

// Do performs req, retrying transient failures with exponential backoff
// and honouring Retry-After on a 429.
//
// The context governs the whole call including waits between attempts,
// so a shutdown signal aborts a backoff sleep instead of running it out.
func (t *Transport) Do(ctx context.Context, req Request) error {
	_, err := t.DoWithResponse(ctx, req)
	return err
}

// ResponseMeta is what remains of a response once its body has been
// read and closed.
//
// The classic API client needs it: that flavour keeps its session in
// cookies and a CSRF header, which are response metadata rather than
// payload. Returning this instead of an *http.Response makes the
// contract honest — there is no body left to read, so the type does not
// pretend otherwise.
type ResponseMeta struct {
	StatusCode int
	Header     http.Header
	Cookies    []*http.Cookie
	// URL is the final request URL, needed to scope cookies correctly
	// after a redirect.
	URL *url.URL
}

// DoWithResponse is Do, additionally returning the response metadata.
func (t *Transport) DoWithResponse(ctx context.Context, req Request) (*ResponseMeta, error) {
	if err := checkPath(req.Path); err != nil {
		return nil, fmt.Errorf("unifi: %s: %w", req.Method, err)
	}
	backoff := time.Second

	for attempt := 0; ; attempt++ {
		resp, err := t.attempt(ctx, req)
		if err == nil {
			return resp, nil
		}
		if attempt >= t.retries || ctx.Err() != nil || !req.retry(err) {
			return nil, err
		}

		wait := backoffFor(err, backoff)
		t.log.Warn("unifi.retry",
			slog.String("method", req.Method),
			slog.String("path", req.Path),
			slog.Int("attempt", attempt+1),
			slog.Duration("retry_in", wait),
			slog.String("err", err.Error()))

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		backoff = min(2*backoff, time.Minute)
	}
}

// checkPath refuses a path that does not name what its caller meant: an
// id that is empty or a dot segment moves the request to another
// endpoint.
func checkPath(path string) error {
	for seg := range strings.SplitSeq(strings.TrimPrefix(path, "/"), "/") {
		switch seg {
		case "", ".", "..":
			return fmt.Errorf("request path %q has the segment %q", path, seg)
		}
	}
	return nil
}

// errAnswerLost reports a command the console accepted by its status and
// whose answer broke off. Sending it again could carry it out twice.
var errAnswerLost = errors.New("the console's answer broke off")

// retry reports whether the request may be sent again after err.
func (r *Request) retry(err error) bool {
	switch {
	case errors.Is(err, ErrRateLimited):
		return !r.NoRateLimitRetry
	case r.Once:
		// Without a connection nothing was sent. Everything else may have
		// reached the console, a proxy's 502 included.
		op, ok := errors.AsType[*net.OpError](err)
		return ok && op.Op == "dial"
	case errors.Is(err, context.DeadlineExceeded):
		// The time for one attempt is up, the caller's is not. What the
		// console was told to do it may have done meanwhile.
		return r.Method == http.MethodGet
	}
	return retryable(err)
}

// retryable reports whether err is worth another attempt. A cancelled
// context never is — the caller is shutting down.
func retryable(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, ErrResponseTooLarge) || errors.Is(err, errAnswerLost) {
		return false
	}
	if apiErr, ok := errors.AsType[*APIError](err); ok {
		return apiErr.Retryable()
	}
	// Anything else that got this far is a network-level failure:
	// connection refused, TLS handshake, read timeout. Those are exactly
	// what a console rebooting after a firmware update looks like.
	return true
}

// maxRetryAfterWait bounds the wait a Retry-After puts before the next
// attempt. The poll loop or the command that made the request stands
// still meanwhile, so the limit is the one a loop's pause has for a
// console that refuses it (maxRefusalPause of the coordinator); a loop
// with a longer interval keeps its interval there.
const maxRetryAfterWait = 15 * time.Minute

// backoffFor picks the wait before the next attempt. A rate limit
// carries the console's own answer in Retry-After, which beats our guess
// up to [maxRetryAfterWait]; everything else uses exponential backoff with
// jitter so a fleet of restarted daemons does not resynchronise onto the
// console.
func backoffFor(err error, backoff time.Duration) time.Duration {
	if after := retryAfter(err); after > 0 {
		return min(after, maxRetryAfterWait)
	}
	jitter := time.Duration(rand.Int64N(int64(backoff / 4))) //nolint:gosec // jitter, not cryptography
	return backoff + jitter
}

// retryAfterError carries a server-advertised wait alongside the
// underlying API error.
type retryAfterError struct {
	*APIError
	after time.Duration
}

func (e *retryAfterError) Unwrap() error { return e.APIError }

// retryAfter is the wait the console asked for with err, or zero.
func retryAfter(err error) time.Duration {
	if limited, ok := errors.AsType[*retryAfterError](err); ok {
		return limited.after
	}
	return 0
}

func (t *Transport) attempt(ctx context.Context, req Request) (*ResponseMeta, error) {
	httpReq, err := t.build(ctx, req)
	if err != nil {
		return nil, err
	}

	resp, err := t.client.Do(httpReq)
	if err != nil {
		// A *url.Error stringifies the full URL including any query, so
		// strip it down to the underlying cause before it reaches a log.
		return nil, fmt.Errorf("unifi: %s %s: %w", req.Method, req.Path, unwrapURLError(err))
	}
	limit := req.MaxBytes
	if limit <= 0 {
		limit = MaxResponseBytes
	}
	// Over the decompressed body, and for the rest that is read only to
	// keep the connection as well.
	resp.Body = http.MaxBytesReader(nil, resp.Body, limit)
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, t.responseError(req, resp)
	}
	if req.Raw != nil {
		body, err := io.ReadAll(resp.Body)
		if _, over := errors.AsType[*http.MaxBytesError](err); over {
			err = fmt.Errorf("%w %d bytes", ErrResponseTooLarge, limit)
			return nil, fmt.Errorf("unifi: %s %s: read response: %w", req.Method, req.Path, &DecodeError{Err: err})
		}
		if err != nil {
			return nil, fmt.Errorf("unifi: %s %s: %w: %w", req.Method, req.Path, errAnswerLost, err)
		}
		*req.Raw = body
	}
	if req.Out != nil {
		if err := json.NewDecoder(resp.Body).Decode(req.Out); err != nil {
			if _, over := errors.AsType[*http.MaxBytesError](err); over {
				err = fmt.Errorf("%w %d bytes", ErrResponseTooLarge, limit)
			}
			return nil, fmt.Errorf("unifi: %s %s: decode response: %w", req.Method, req.Path, &DecodeError{Err: err})
		}
	}
	return &ResponseMeta{
		StatusCode: resp.StatusCode,
		Header:     resp.Header,
		Cookies:    resp.Cookies(),
		URL:        resp.Request.URL,
	}, nil
}

func (t *Transport) build(ctx context.Context, req Request) (*http.Request, error) {
	u := t.base + req.Path
	if len(req.Query) > 0 {
		u += "?" + req.Query.Encode()
	}

	var body io.Reader
	if req.Body != nil {
		buf, err := json.Marshal(req.Body)
		if err != nil {
			return nil, fmt.Errorf("unifi: encode request body: %w", err)
		}
		body = bytes.NewReader(buf)
	}

	httpReq, err := http.NewRequestWithContext(ctx, req.Method, u, body)
	if err != nil {
		return nil, fmt.Errorf("unifi: build request: %w", unwrapURLError(err))
	}
	for k, vs := range req.Header {
		for _, v := range vs {
			httpReq.Header.Add(k, v)
		}
	}
	httpReq.Header.Set("Accept", "application/json")
	if req.Body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	return httpReq, nil
}

// responseError turns a non-2xx response into an [APIError], pulling
// out whichever error shape the two API flavours use.
func (t *Transport) responseError(req Request, resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))

	apiErr := &APIError{
		Status: resp.StatusCode,
		Method: req.Method,
		Path:   req.Path,
	}
	apiErr.Code, apiErr.Message = parseErrorBody(raw)

	if resp.StatusCode == http.StatusTooManyRequests {
		return &retryAfterError{APIError: apiErr, after: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	return apiErr
}

// errorBody covers both flavours: the Integration API returns
// {"statusName": "...", "message": "..."}, the classic API
// {"meta": {"rc": "error", "msg": "api.err.…"}}.
type errorBody struct {
	StatusName string `json:"statusName"`
	Message    string `json:"message"`
	Error      string `json:"error"`
	Meta       struct {
		RC  string `json:"rc"`
		Msg string `json:"msg"`
	} `json:"meta"`
}

func parseErrorBody(raw []byte) (code, message string) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", ""
	}
	var b errorBody
	if err := json.Unmarshal(raw, &b); err != nil {
		// Not JSON — an HTML error page or a proxy banner. Keep a short
		// excerpt so the operator sees *something* actionable.
		return "", truncate(strings.TrimSpace(string(raw)), 200)
	}
	switch {
	case b.Meta.Msg != "":
		return b.Meta.Msg, ""
	case b.StatusName != "":
		return b.StatusName, b.Message
	case b.Error != "":
		return b.Error, b.Message
	default:
		return "", b.Message
	}
}

// parseRetryAfter reads the header in both its forms: delta-seconds and
// an HTTP-date. An unparseable value yields zero, which makes the
// caller fall back to normal backoff. The result is at most
// [maxRefusalPause], the longest pause anything here makes.
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	// A number too large for an int64 comes back as the largest one.
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		// Limited as a number: as a duration it may not fit any more.
		return time.Duration(min(max(secs, 0), int64(maxRefusalPause/time.Second))) * time.Second
	}
	if when, err := http.ParseTime(v); err == nil {
		return min(max(time.Until(when), 0), maxRefusalPause)
	}
	return 0
}

// unwrapURLError strips the *url.Error wrapper, whose Error() embeds
// the full request URL. Nothing secret travels in a UniFi URL today,
// but keeping URLs out of error strings on principle means a future
// query parameter cannot quietly start leaking.
func unwrapURLError(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return ue.Err
	}
	return err
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
