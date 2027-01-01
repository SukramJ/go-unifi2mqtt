// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package unifi_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
)

// slowOnce answers its first request only after the client has given up.
func slowOnce(t *testing.T, hits *atomic.Int32) string {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if hits.Add(1) == 1 {
			<-release
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv.URL
}

func impatient(t *testing.T, url string, retries int) *unifi.Transport {
	t.Helper()
	tr, err := unifi.NewTransport(unifi.TransportConfig{
		BaseURL: url, Timeout: 100 * time.Millisecond, Retries: retries, Logger: quietLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

// A console that is busy for a moment is asked again (CONCEPT.md §8.4); a
// caller whose own time is up is not kept waiting. Bite: refuse every
// context.DeadlineExceeded in retryable.
func TestReadIsRetriedAfterATimeout(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	tr := impatient(t, slowOnce(t, &hits), 1)
	if err := tr.Do(t.Context(), unifi.Request{Method: http.MethodGet, Path: "/x"}); err != nil {
		t.Errorf("err = %v, want the second answer", err)
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("%d requests, want 2", n)
	}

	hits.Store(0)
	tr = newTransport(t, slowOnce(t, &hits), 3)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := tr.Do(ctx, unifi.Request{Method: http.MethodGet, Path: "/x"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the caller's deadline", err)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("%d requests after the caller's deadline, want 1", n)
	}
}

// A command that may have arrived is not sent again on a timeout.
func TestCommandIsNotRetriedAfterATimeout(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	tr := impatient(t, slowOnce(t, &hits), 2)
	if err := tr.Do(t.Context(), unifi.Request{Method: http.MethodPost, Path: "/x"}); err == nil {
		t.Error("no error for a command nobody answered")
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

// An action that would be carried out twice goes out once: also when the
// connection breaks or a proxy answers for the console. Bite: leave Once out
// of DoWithResponse.
func TestOnceIsSentOnce(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	for name, answer := range map[string]http.HandlerFunc{
		"broken connection": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"bad gateway":       func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
	} {
		hits.Store(0)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			hits.Add(1)
			answer(w, r)
		}))
		err := newTransport(t, srv.URL, 1).Do(t.Context(), unifi.Request{Method: http.MethodPost, Path: "/x", Once: true, Body: map[string]string{"a": "b"}})
		srv.Close()
		if err == nil {
			t.Errorf("%s: no error", name)
		}
		if n := hits.Load(); n != 1 {
			t.Errorf("%s: sent %d times, want once", name, n)
		}
	}
}

// What surely did not reach the console is tried again.
func TestOnceIsRetriedWhenNothingWasSent(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer srv.Close()
	once := unifi.Request{Method: http.MethodPost, Path: "/x", Once: true}
	if err := newTransport(t, srv.URL, 1).Do(t.Context(), once); err != nil {
		t.Errorf("after a 429: %v", err)
	}

	dials := &refusingDoer{}
	tr, err := unifi.NewTransport(unifi.TransportConfig{BaseURL: "http://127.0.0.1:1", Retries: 1, Logger: quietLogger(), Client: dials})
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.Do(t.Context(), once); err == nil {
		t.Error("no error from a closed port")
	}
	if n := dials.n.Load(); n != 2 {
		t.Errorf("%d tries on a closed port, want 2", n)
	}
}

// refusingDoer counts the tries of a client that gets no connection.
type refusingDoer struct{ n atomic.Int32 }

func (d *refusingDoer) Do(r *http.Request) (*http.Response, error) {
	d.n.Add(1)
	return http.DefaultClient.Do(r)
}
