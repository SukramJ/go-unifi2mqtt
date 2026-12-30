// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package unifi_test

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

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
