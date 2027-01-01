// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package unifi

import (
	"errors"
	"fmt"
	"net/http"
)

// Sentinel errors callers match with errors.Is.
var (
	// ErrUnauthorized reports a rejected API key or an expired classic
	// session. On the Integration API it means the key is wrong: the
	// daemon ends with it at startup, and later on asks less and less
	// often instead of hammering the console (CONCEPT.md §8.4).
	ErrUnauthorized = errors.New("unifi: unauthorized")

	// ErrLoginRefused reports a classic login the console answered with a
	// no: the credentials, a second factor, or too many attempts. The
	// classic client wraps it around its own error; [Facade] waits much
	// longer after it than after a console that did not answer, because
	// failed logins add up to a locked account.
	ErrLoginRefused = errors.New("the console refused the login")

	// ErrForbidden reports an authenticated caller lacking permission,
	// which usually means the API key was created by a read-only admin
	// while a control was invoked.
	ErrForbidden = errors.New("unifi: forbidden")

	// ErrNotFound reports a missing object or, on a startup probe, an
	// endpoint the console's Network version does not have.
	ErrNotFound = errors.New("unifi: not found")

	// ErrRateLimited reports a 429. The transport already honoured
	// Retry-After before giving up, so seeing this means the console is
	// still limiting after the advertised wait.
	ErrRateLimited = errors.New("unifi: rate limited")

	// ErrResponseTooLarge reports a response beyond [Request.MaxBytes].
	// The size follows it in the text. It is not asked for again.
	ErrResponseTooLarge = errors.New("the response is larger than")

	// ErrCapabilityUnavailable reports a call that needs the classic API
	// layer while it is disabled or unhealthy. The coordinator queries
	// Facade.Has before building discovery so this stays rare, but a
	// capability can also disappear at runtime when the classic login
	// starts failing.
	ErrCapabilityUnavailable = errors.New("unifi: capability unavailable")

	// ErrNoIntegrationAPI reports a console on which no known path prefix
	// answers the Integration API's /v1/info: a UniFi Network too old to
	// have it, or HOST not pointing at a UniFi console. The version in the
	// text is the oldest this project is verified against.
	ErrNoIntegrationAPI = errors.New("integration: no Integration API found on this console (needs UniFi Network 10.5 or newer)")

	// ErrSiteNotFound reports a SITE that names none of the console's
	// sites.
	ErrSiteNotFound = errors.New("site not found")

	// ErrNoSites reports a console that listed no site at all, so that
	// nothing can be said about SITE.
	ErrNoSites = errors.New("the console lists no site")
)

// DecodeError is a 2xx response whose body did not decode. Its text is
// the decoder's own; it exists so a caller can tell an answer the daemon
// cannot read from a network failure.
type DecodeError struct{ Err error }

// Error implements the error interface.
func (e *DecodeError) Error() string { return e.Err.Error() }

// Unwrap returns the decoder's error.
func (e *DecodeError) Unwrap() error { return e.Err }

// APIError is a non-2xx response from the console.
//
// It carries the classic API's `meta.msg` alongside the HTTP status
// because that field is often the only thing distinguishing two failures
// that share a status code.
type APIError struct {
	// Status is the HTTP status code.
	Status int
	// Method and Path locate the call. The path never carries the API
	// key — it travels in a header — so this is safe to log.
	Method string
	Path   string
	// Code is the machine-readable error identifier: `meta.msg` on the
	// classic API, the `statusName` field on the Integration API. Empty
	// when the response carried no parseable body.
	Code string
	// Message is the human-readable detail, when the response had one.
	Message string
}

// Error implements the error interface.
func (e *APIError) Error() string {
	s := fmt.Sprintf("unifi: %s %s: HTTP %d", e.Method, e.Path, e.Status)
	if e.Code != "" {
		s += " (" + e.Code + ")"
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// Unwrap maps the status onto a sentinel so callers can branch with
// errors.Is instead of comparing status codes at every call site.
func (e *APIError) Unwrap() error {
	switch e.Status {
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusForbidden:
		return ErrForbidden
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusTooManyRequests:
		return ErrRateLimited
	default:
		return nil
	}
}

// Retryable reports whether repeating the request could plausibly
// succeed. 5xx and 429 are transient; a 4xx means the request itself is
// wrong and will stay wrong.
func (e *APIError) Retryable() bool {
	return e.Status >= 500 || e.Status == http.StatusTooManyRequests
}
