// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

// Package classic is the client for the legacy UniFi controller API.
//
// It exists only to fill the gaps in the official Integration API
// (CONCEPT.md §2.2): site health, per-client SSID and signal, PoE power
// draw, client blocking and WLAN toggles. Everything it powers is
// optional, and the daemon runs entirely without it — that isolation is
// deliberate, because this interface is undocumented and Ubiquiti has
// reshaped it before (UniFi OS path prefix, mandatory CSRF, /v2/api
// endpoints).
//
// The practical consequence for callers: a failure here must degrade,
// never propagate. The facade disables the affected capabilities and
// the official path keeps running.
package classic

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
)

// Console layouts. A UniFi OS console proxies the Network application
// and authenticates centrally; a standalone software controller does
// neither.
type layout struct {
	// loginPath is where credentials are posted.
	loginPath string
	// apiPrefix precedes every data path.
	apiPrefix string
}

var layouts = []layout{
	// UniFi OS (UDM, UCG, UniFi OS Server, …) — by far the common case.
	{loginPath: "/api/auth/login", apiPrefix: "/proxy/network"},
	// Standalone software controller on :8443.
	{loginPath: "/api/login", apiPrefix: ""},
}

// csrfHeader carries the anti-CSRF token UniFi OS requires on every
// state-changing request. A response may replace the token through
// csrfUpdatedHeader.
const (
	csrfHeader        = "X-CSRF-Token"
	csrfUpdatedHeader = "X-Updated-CSRF-Token"
)

// statusMFARequired is what UniFi OS answers a login with when the
// account has a second factor.
const statusMFARequired = 499

// Error identifiers the controller returns in `meta.msg`.
const (
	errLoginRequired = "api.err.LoginRequired"
	err2FARequired   = "api.err.Ubic2faTokenRequired"
	errInvalid       = "api.err.Invalid"
)

// ErrTwoFactorRequired reports an account with 2FA enabled. There is no
// way around it non-interactively, so it is reported as itself and no
// other login endpoint is tried.
var ErrTwoFactorRequired = errors.New("classic: the account requires 2FA, which this daemon cannot satisfy")

// ErrLoginRejected reports a login endpoint that exists and refused the
// credentials.
var ErrLoginRejected = errors.New("classic: login rejected")

// ErrNoLoginEndpoint reports that neither console layout's login
// endpoint accepted the credentials; the joined errors say what each
// one answered.
var ErrNoLoginEndpoint = errors.New("classic: no login endpoint accepted the credentials")

// Client talks to one console's classic API.
//
// Safe for concurrent use: the health and client-enrichment polls run
// from different loops and share the session.
type Client struct {
	tr       *unifi.Transport
	username string
	password string
	log      *slog.Logger
	onSecret func(values ...string)

	// mu guards the session state below. Login is serialised through it
	// so a burst of concurrent 401s produces one re-login rather than
	// one per caller, see [Client.relogin].
	mu sync.Mutex
	// session counts the logins that succeeded, so a request can tell
	// whether the session it used has been replaced since.
	session int
	// refused is the console's last answer to a login when that was a no.
	// Until somebody calls [Client.Login] it is the answer to every
	// request that would need a new session: UniFi OS locks an account
	// after too many failed logins.
	refused   error
	jar       http.CookieJar
	csrf      string
	layout    layout
	loggedIn  bool
	lastLogin time.Time
}

// Config configures a [Client].
type Config struct {
	// Transport is the shared HTTP layer. Required.
	Transport *unifi.Transport
	// BaseURL is the console origin, used to scope the cookie jar.
	BaseURL string
	// Username and Password are a LOCAL UniFi admin account. A Ubiquiti
	// SSO login does not work here, and 2FA cannot be satisfied.
	Username string
	Password string
	// Logger receives diagnostics; nil uses slog.Default().
	Logger *slog.Logger
	// OnSecret receives every credential the console hands out, before it is
	// used or anything can log it: the session's cookies and the CSRF
	// token. Nil when nobody needs them.
	OnSecret func(values ...string)
}

// New builds a Client. Call [Client.Login] before the first data call.
func New(cfg Config) (*Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("classic: cookie jar: %w", err)
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	onSecret := cfg.OnSecret
	if onSecret == nil {
		onSecret = func(...string) {}
	}
	return &Client{
		onSecret: onSecret,
		tr:       cfg.Transport,
		username: cfg.Username,
		password: cfg.Password,
		log:      log,
		jar:      jar,
		layout:   layouts[0],
	}, nil
}

// loginRequest is the credential payload.
type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Remember bool   `json:"remember"`
}

// Login authenticates and stores the session cookie and CSRF token.
//
// It probes the two console layouts, because which one applies is a
// property of the hardware rather than a preference — the same reason
// the Integration API client probes its path prefix.
//
// A refusal wraps [unifi.ErrLoginRefused] and ends the client's own
// logins: from then on only another call of Login tries again.
func (c *Client) Login(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loginLocked(ctx)
}

func (c *Client) loginLocked(ctx context.Context) error {
	// Errors from every layout, so a failure names what each one said
	// rather than only the last. Reporting the last is actively
	// misleading: the standalone endpoint answers 401 on a UniFi OS
	// console simply because it does not exist there.
	errs := make([]error, 0, len(layouts))
	c.loggedIn = false
	c.refused = nil
	refuse := func(err error) error {
		c.refused = fmt.Errorf("%w: %w", unifi.ErrLoginRefused, err)
		return c.refused
	}

	// unanswered: an earlier endpoint did not get to look at the
	// credentials, so it may be the right one.
	unanswered := false
	for _, l := range layouts {
		err := c.attemptLogin(ctx, l)
		switch {
		case err == nil:
			c.layout = l
			c.loggedIn = true
			c.session++
			c.lastLogin = time.Now()
			c.log.Info("classic.logged_in",
				slog.String("login_path", l.loginPath),
				slog.String("api_prefix", l.apiPrefix))
			return nil
		case errors.Is(err, ErrTwoFactorRequired):
			// Trying the other layout would produce the same answer and
			// bury the real cause.
			return refuse(err)
		case errors.Is(err, unifi.ErrRateLimited):
			// Asking the next endpoint would be one more attempt.
			return refuse(fmt.Errorf("%s: %w", l.loginPath, err))
		case saysInvalid(err),
			!unanswered && (errors.Is(err, unifi.ErrUnauthorized) || errors.Is(err, unifi.ErrForbidden)):
			// Wrong credentials, not the wrong layout: the endpoint
			// exists and rejected us. UniFi OS answers 403 with
			// AUTHENTICATION_FAILED_INVALID_CREDENTIALS while a
			// standalone controller answers 401, so both count —
			// treating 403 as "try the other layout" produces a second
			// failure against an endpoint that was never the problem and
			// reports *that* error instead.
			//
			// The other way round, a bare 401 of the second endpoint
			// means nothing while the first one is out of order: that is
			// what UniFi OS says to a path it does not have.
			return refuse(fmt.Errorf("%w — check CLASSIC_USERNAME/CLASSIC_PASSWORD "+
				"(a local admin, not a Ubiquiti SSO account): %w", ErrLoginRejected, err))
		default:
			unanswered = unanswered || !answered(err)
			errs = append(errs, fmt.Errorf("%s: %w", l.loginPath, err))
		}
	}

	return fmt.Errorf("%w: %w", ErrNoLoginEndpoint, errors.Join(errs...))
}

// saysInvalid reports whether the controller itself, in its own error
// format, turned the credentials down. The self-hosted one does it with
// a 400, or with a 200 carrying the error.
func saysInvalid(err error) bool {
	if errors.Is(err, ErrLoginRejected) {
		return true
	}
	apiErr, ok := errors.AsType[*unifi.APIError](err)
	return ok && apiErr.Status == http.StatusBadRequest && apiErr.Code == errInvalid
}

// answered reports whether err is an answer of the console that a login
// endpoint out of order would not give.
func answered(err error) bool {
	if apiErr, ok := errors.AsType[*unifi.APIError](err); ok {
		return apiErr.Status < http.StatusInternalServerError
	}
	_, ok := errors.AsType[*unifi.DecodeError](err)
	return ok
}

func (c *Client) attemptLogin(ctx context.Context, l layout) error {
	var out envelope[json.RawMessage]

	resp, err := c.tr.DoWithResponse(ctx, unifi.Request{
		Method: http.MethodPost,
		Path:   l.loginPath,
		Body:   loginRequest{Username: c.username, Password: c.password, Remember: true},
		Out:    &out,

		NoRateLimitRetry: true,
	})
	if err != nil {
		// A missing second factor is worth reporting as itself rather
		// than as a generic rejection. The self-hosted controller names
		// it in meta.msg, UniFi OS by the status.
		var apiErr *unifi.APIError
		if errors.As(err, &apiErr) && (apiErr.Status == statusMFARequired || apiErr.Code == err2FARequired) {
			return ErrTwoFactorRequired
		}
		return err
	}
	switch {
	case out.Meta.Msg == err2FARequired:
		return ErrTwoFactorRequired
	case out.Meta.RC == "error":
		return fmt.Errorf("%w: %s", ErrLoginRejected, out.Meta.Msg)
	}

	// The token belongs to the session; one left over from the previous
	// session is worthless.
	c.csrf = ""
	c.storeSession(resp)
	return nil
}

// storeSession records the cookies and CSRF token from a response.
func (c *Client) storeSession(resp *unifi.ResponseMeta) {
	if resp == nil {
		return
	}
	for _, ck := range resp.Cookies {
		c.onSecret(ck.Value)
	}
	if resp.URL != nil {
		c.jar.SetCookies(resp.URL, resp.Cookies)
	}
	if token := csrfToken(resp); token != "" && token != c.csrf {
		c.onSecret(token)
		c.csrf = token
	}
}

// csrfToken is the CSRF token a response hands out, or empty. UniFi OS
// sends it as a header; where it does not, the token is inside the
// session cookie.
func csrfToken(resp *unifi.ResponseMeta) string {
	for _, name := range []string{csrfUpdatedHeader, csrfHeader} {
		if token := resp.Header.Get(name); token != "" {
			return token
		}
	}
	for _, ck := range resp.Cookies {
		if strings.EqualFold(ck.Name, "TOKEN") {
			return csrfClaim(ck.Value)
		}
	}
	return ""
}

// csrfClaim reads the csrfToken claim of the TOKEN cookie, a JWT. The
// signature is the console's business: the value only goes back to where
// it came from. A cookie of any other shape has no claim.
func csrfClaim(cookie string) string {
	parts := strings.Split(cookie, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		CSRFToken string `json:"csrfToken"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return claims.CSRFToken
}

// get performs an authenticated GET against a site path.
func (c *Client) get(ctx context.Context, siteRef, path string, out any) error {
	return c.do(ctx, http.MethodGet, c.sitePath(siteRef, path), nil, out)
}

// post performs an authenticated POST against a site path.
func (c *Client) post(ctx context.Context, siteRef, path string, body, out any) error {
	return c.do(ctx, http.MethodPost, c.sitePath(siteRef, path), body, out)
}

// Do exposes the authenticated request path for callers that need a
// method other than the GET/POST helpers.
func (c *Client) Do(ctx context.Context, method, path string, body, out any) error {
	return c.do(ctx, method, path, body, out)
}

// do issues a request, logging in first when needed and retrying once
// after a session expiry.
//
// The single retry is the important part: controller sessions expire on
// their own schedule, and an expired one is indistinguishable from a
// wrong password until you try. Retrying more than once on a genuinely
// wrong password would hammer the login endpoint.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	if err := c.ensureSession(ctx); err != nil {
		return err
	}

	session, err := c.request(ctx, method, path, body, out)
	if !isSessionExpired(err) {
		return err
	}

	c.log.Debug("classic.session_expired", slog.String("path", path))
	if err := c.relogin(ctx, session); err != nil {
		return err
	}
	_, err = c.request(ctx, method, path, body, out)
	return err
}

// relogin replaces the session a request found expired. Requests that
// find out together share one login: whoever comes second gets the new
// session, or the refusal the first one met.
func (c *Client) relogin(ctx context.Context, expired int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.refused != nil:
		return c.refused
	case c.loggedIn && c.session != expired:
		return nil
	}
	return c.loginLocked(ctx)
}

func (c *Client) ensureSession(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.loggedIn:
		return nil
	case c.refused != nil:
		return c.refused
	}
	return c.loginLocked(ctx)
}

// request issues one request and reports which session it used.
func (c *Client) request(ctx context.Context, method, path string, body, out any) (session int, err error) {
	c.mu.Lock()
	session = c.session
	header := http.Header{}
	if c.csrf != "" {
		header.Set(csrfHeader, c.csrf)
	}
	cookies := c.cookieHeaderLocked(path)
	c.mu.Unlock()

	if cookies != "" {
		header.Set("Cookie", cookies)
	}

	req := unifi.Request{
		Method: method,
		Path:   path,
		Body:   body,
		Header: header,
		Out:    out,
		// This API has no pages: a list comes whole.
		MaxBytes: unifi.MaxListBytes,
	}
	// A command has no use for the data, but its answer says whether it
	// was carried out.
	var answer []byte
	if out == nil {
		req.Raw = &answer
		req.MaxBytes = 0
	}
	resp, err := c.tr.DoWithResponse(ctx, req)
	if err != nil {
		return session, err
	}

	// A refreshed CSRF token can arrive on any response.
	c.mu.Lock()
	if c.session == session {
		c.storeSession(resp)
	}
	c.mu.Unlock()

	// The status code alone is not enough here: the controller reports
	// an expired session as HTTP 200 with meta.rc = "error".
	if carrier, ok := out.(metaCarrier); ok {
		return session, carrier.apiError()
	}
	if out == nil {
		return session, commandError(method, path, answer)
	}
	return session, nil
}

// commandError reads the answer to a command: nil when the console
// carried it out. It expects the envelope the API's lists come in, as the
// tests serve one; whether a console answers every command with one is not
// verified. An empty body has nothing to say against the status, anything
// else is an error.
func commandError(method, path string, answer []byte) error {
	if len(bytes.TrimSpace(answer)) == 0 {
		return nil
	}
	var e struct {
		Meta meta `json:"meta"`
	}
	if err := json.Unmarshal(answer, &e); err != nil {
		return fmt.Errorf("classic: %s %s: decode response: %w", method, path, &unifi.DecodeError{Err: err})
	}
	return envelope[json.RawMessage]{Meta: e.Meta}.apiError()
}

// cookieHeaderLocked renders the stored cookies. Must be called with
// the mutex held.
func (c *Client) cookieHeaderLocked(path string) string {
	u, err := url.Parse(c.tr.BaseURL() + path)
	if err != nil {
		return ""
	}
	cookies := c.jar.Cookies(u)
	parts := make([]string, 0, len(cookies))
	for _, ck := range cookies {
		parts = append(parts, ck.Name+"="+ck.Value)
	}
	return strings.Join(parts, "; ")
}

// isSessionExpired reports whether an error means "log in again".
//
// The controller signals this two ways: a plain 401, and a 200 whose
// body carries meta.msg = api.err.LoginRequired. Missing the second
// would turn an expired session into a permanent, silent failure.
func isSessionExpired(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, unifi.ErrUnauthorized) {
		return true
	}
	var apiErr *unifi.APIError
	return errors.As(err, &apiErr) && apiErr.Code == errLoginRequired
}

// sitePath builds a site-scoped API path. siteRef is the controller's
// own site identifier ("default"), not the Integration API's UUID.
func (c *Client) sitePath(siteRef, path string) string {
	c.mu.Lock()
	prefix := c.layout.apiPrefix
	c.mu.Unlock()
	return prefix + "/api/s/" + url.PathEscape(siteRef) + path
}

// LoggedIn reports whether a session is currently established.
func (c *Client) LoggedIn() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loggedIn
}
