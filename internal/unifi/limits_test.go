// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package unifi_test

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
)

// jsonString serves one JSON string of n characters, compressed, and
// counts the requests.
func jsonString(t *testing.T, n int) (url string, requests *atomic.Int32) {
	t.Helper()
	requests = &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Encoding", "gzip")
		z := gzip.NewWriter(w)
		_, _ = io.WriteString(z, `"`+strings.Repeat("x", n)+`"`)
		_ = z.Close()
	}))
	t.Cleanup(srv.Close)
	return srv.URL, requests
}

// The limit counts what the response decompresses to: that is what lands
// in memory. Asking again would bring the same answer.
func TestOversizedResponseIsRefused(t *testing.T) {
	t.Parallel()

	url, requests := jsonString(t, 9<<20)
	var out string
	err := newTransport(t, url, 1).Do(t.Context(), unifi.Request{Method: http.MethodGet, Path: "/x", Out: &out})
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("error = %v with %d characters decoded, want the response refused for its size", err, len(out))
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("made %d requests, want 1", got)
	}
}

func TestLargeResponseWithinTheLimitIsRead(t *testing.T) {
	t.Parallel()

	const size = 7 << 20
	url, _ := jsonString(t, size)
	var out string
	if err := newTransport(t, url, 0).Do(t.Context(), unifi.Request{Method: http.MethodGet, Path: "/x", Out: &out}); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if len(out) != size {
		t.Errorf("decoded %d characters, want %d", len(out), size)
	}
}

// limitedConsole answers every request with a 429 until its time has
// come.
type limitedConsole struct {
	retryAfter string
	until      time.Time
	requests   int
}

func (c *limitedConsole) Do(r *http.Request) (*http.Response, error) {
	c.requests++
	status, h := http.StatusOK, http.Header{}
	if time.Now().Before(c.until) {
		status = http.StatusTooManyRequests
		h.Set("Retry-After", c.retryAfter)
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
}

// The console's own word on how long to wait counts up to a quarter of an
// hour; the poll loop or the command that waits is held up no longer.
func TestRetryAfterIsCapped(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, header string
		want         time.Duration
	}{
		{"below the limit", "600", 10 * time.Minute},
		{"years", "999999999", 15 * time.Minute},
		{"beyond a duration", "9223372037", 15 * time.Minute},
		{"beyond an integer", "99999999999999999999", 15 * time.Minute},
		{"a date far ahead", "Mon, 01 Jan 2999 00:00:00 GMT", 15 * time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				console := &limitedConsole{retryAfter: tt.header, until: start.Add(time.Nanosecond)}
				tr, err := unifi.NewTransport(unifi.TransportConfig{
					BaseURL: "https://192.0.2.1", Retries: 1, Client: console, Logger: quietLogger(),
				})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 24*time.Hour)
				defer cancel()
				err = tr.Do(ctx, unifi.Request{Method: http.MethodGet, Path: "/x"})
				if got := time.Since(start); err != nil || got != tt.want {
					t.Errorf("waited %v (error %v), want %v", got, err, tt.want)
				}
			})
		})
	}
}

// For a login the limit is the daemon's own longest pause.
func TestRetryAfterOfALoginIsCapped(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f, console := startOnConsole(t, 0)
		console.changePassword()
		console.set(func(c *fakeConsole) {
			c.refusal = func(h http.Header) (int, string) {
				h.Set("Retry-After", "999999999")
				return http.StatusTooManyRequests, "{}"
			}
		})
		useEverything(t, f, 13*time.Hour)
		if got, want := minutes(console.loginTimes()), []int{0, 360, 720}; !slices.Equal(got, want) {
			t.Errorf("logins at minutes %v, want %v", got, want)
		}
	})
}

// A command whose answer is too large was carried out: the error names the
// size, and the command is not sent again.
func TestOversizedCommandAnswerNamesTheSize(t *testing.T) {
	t.Parallel()

	url, requests := jsonString(t, 9<<20)
	var raw []byte
	err := newTransport(t, url, 1).Do(t.Context(), unifi.Request{Method: http.MethodPost, Path: "/x", Raw: &raw})
	if !errors.Is(err, unifi.ErrResponseTooLarge) || !strings.Contains(err.Error(), "8388608 bytes") {
		t.Errorf("error = %v, want one that names the limit of 8388608 bytes", err)
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("made %d requests, want 1", got)
	}
}
