// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package integration_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi/integration"
)

// A power cycle can cut the path its own answer takes. It must not be sent
// again for that: every further one cuts the power again. Bite: send the
// actions without Once.
func TestActionsAreSentOnce(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(*integration.Client) error{
		"restart":     func(c *integration.Client) error { return c.RestartDevice(t.Context(), siteID, "dev-1") },
		"power cycle": func(c *integration.Client) error { return c.PowerCyclePort(t.Context(), siteID, "dev-1", 7) },
		"authorize":   func(c *integration.Client) error { return c.AuthorizeGuest(t.Context(), siteID, "cl-1", 0) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				hits.Add(1)
				panic(http.ErrAbortHandler)
			}))
			defer srv.Close()
			if err := run(newClient(t, srv.URL, 1)); err == nil {
				t.Error("no error for an action nobody answered")
			}
			if n := hits.Load(); n != 1 {
				t.Errorf("sent %d times, want once", n)
			}
		})
	}
}

// A console that lists no site at all says nothing about SITE.
func TestNoSitesIsNotAWrongSite(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"offset":0,"limit":200,"count":0,"totalCount":0,"data":[]}`)
	}))
	defer srv.Close()
	_, err := newClient(t, srv.URL, 0).ResolveSite(t.Context(), "default")
	if !errors.Is(err, unifi.ErrNoSites) || errors.Is(err, unifi.ErrSiteNotFound) {
		t.Errorf("err = %v, want ErrNoSites", err)
	}
}
