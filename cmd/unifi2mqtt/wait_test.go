// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package main

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"

	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
)

// After a power cut or an update the console may be ready later than the
// bridge: the start waits for it (CONCEPT.md §1). Credentials it refuses still
// end the daemon (§8.4). Bite: return the first error of connect.
func TestStartWaitsForTheConsole(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nobody listens: the console is still booting
	_, port, _ := strings.Cut(addr, ":")

	dir := t.TempDir()
	t.Setenv("UNIFI_DATA_DIR", dir)
	path := filepath.Join(dir, "config.yaml")
	yaml := "HOST: 127.0.0.1\nPORT: " + port + "\nAPI_KEY: test-key\nVERIFY_TLS: false\nHTTP_RETRIES: 0\nMQTT_SERVER: 127.0.0.1\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	capture := diagreport.NewCapture(slog.DiscardHandler, diagreport.CaptureOptions{Redactor: diagreport.NewRedactor()})
	done := make(chan error, 1)
	go func() { done <- run(t.Context(), path, false, slog.New(capture), new(slog.LevelVar), capture) }()

	select {
	case err := <-done:
		t.Fatalf("the daemon ended while the console was away: %v", err)
	case <-time.After(500 * time.Millisecond):
	}

	if ln, err = net.Listen("tcp", addr); err != nil {
		t.Skipf("the port was taken meanwhile: %v", err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.StartTLS()
	defer srv.Close()

	select {
	case err := <-done:
		if !errors.Is(err, unifi.ErrUnauthorized) {
			t.Fatalf("err = %v, want the refused credentials", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("no second attempt once the console was there, or refused credentials did not end the start")
	}
}
