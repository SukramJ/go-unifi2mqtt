// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"

	mqtt "sukramj.dev/go-mqtt"

	"github.com/SukramJ/go-unifi2mqtt/internal/config"
	"github.com/SukramJ/go-unifi2mqtt/internal/coordinator"
	"github.com/SukramJ/go-unifi2mqtt/internal/model"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
)

// logBuffer is the daemon's log.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// freePort is an address nobody listens on.
func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

// startDaemon runs the daemon without a broker, with the page on webBind and
// the console at address.
func startDaemon(t *testing.T, webBind, address string) (logged *logBuffer) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("UNIFI_DATA_DIR", dir)
	_, brokerPort, _ := net.SplitHostPort(freePort(t))
	_, consolePort, _ := net.SplitHostPort(address)
	file := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(file, fmt.Appendf(nil,
		"HOST: 127.0.0.1\nPORT: %s\nAPI_KEY: test-key\nVERIFY_TLS: false\nHTTP_RETRIES: 0\nMQTT_SERVER: 127.0.0.1\nMQTT_PORT: %s\nWEB_ENABLE: true\nWEB_BIND: %s\n",
		consolePort, brokerPort, webBind), 0o600); err != nil {
		t.Fatal(err)
	}
	logged = &logBuffer{}
	capture := diagreport.NewCapture(slog.NewTextHandler(logged, nil), diagreport.CaptureOptions{Redactor: diagreport.NewRedactor()})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, file, false, slog.New(capture), new(slog.LevelVar), capture) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if fatalErr(err) {
				t.Errorf("run: %v", err)
			}
		case <-time.After(9 * time.Second):
			t.Error("the daemon takes longer to stop than docker waits")
		}
	})
	return logged
}

func waitUntil(t *testing.T, what string, logged *logBuffer, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s; log:\n%s", what, logged)
}

// fetch is a GET of the page, or 0 when it does not answer.
func fetch(t *testing.T, url string) (code int, body string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, ""
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// Without broker and console the page is there and says what is missing. The
// health check stays green: starting the bridge again would bring neither
// back. Bite: start the page after the first connect.
func TestThePageRunsWithoutBrokerAndConsole(t *testing.T) {
	bind := freePort(t)
	logged := startDaemon(t, bind, freePort(t))
	var code int
	var body string
	waitUntil(t, "the page with the console's failure", logged, func() bool {
		code, body = fetch(t, "http://"+bind+"/api/health")
		return strings.Contains(body, "loop.console")
	})
	if code != http.StatusOK || !strings.Contains(body, "val.disconnected") {
		t.Errorf("health = %d %s, want 200 and the missing broker", code, body)
	}
}

// A taken web port costs the page, not the bridge.
func TestATakenWebPortDoesNotEndTheBridge(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	logged := startDaemon(t, ln.Addr().String(), freePort(t))
	waitUntil(t, "the port in the log", logged, func() bool { return strings.Contains(logged.String(), "web.listen_failed") })
	waitUntil(t, "a second try at the console", logged, func() bool {
		return strings.Count(logged.String(), "console_start_retry") > 1
	})
	// startDaemon fails the test when the daemon has ended with an error.
}

// The console is read and shown while the broker is away.
func TestTheConsoleIsReadWithoutTheBroker(t *testing.T) {
	const api = "/proxy/network/integration/v1"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := func(items string, n int) string {
			return fmt.Sprintf(`{"offset":0,"limit":200,"count":%d,"totalCount":%d,"data":[%s]}`, n, n, items)
		}
		switch strings.TrimSuffix(r.URL.Path, "/") {
		case api + "/info":
			_, _ = io.WriteString(w, `{"applicationVersion":"10.5.1"}`)
		case api + "/sites":
			_, _ = io.WriteString(w, page(`{"id":"00000000-0000-4000-8000-000000000001","internalReference":"default","name":"Home"}`, 1))
		default:
			_, _ = io.WriteString(w, page("", 0))
		}
	}))
	defer srv.Close()
	bind := freePort(t)
	logged := startDaemon(t, bind, srv.Listener.Addr().String())
	var body string
	waitUntil(t, "the first poll on the page", logged, func() bool {
		_, body = fetch(t, "http://"+bind+"/api/health")
		return strings.Contains(body, "loop.devices") && strings.Contains(body, "Home")
	})
	if !strings.Contains(body, "val.disconnected") || strings.Contains(body, "loop.console") {
		t.Errorf("health = %s, want the missing broker and no failure of the console", body)
	}
	if n := strings.Count(logged.String(), "level=WARN"); n > 15 {
		t.Errorf("%d warnings within seconds of a missing broker:\n%s", n, logged)
	}
}

// topicLog records what is published.
type topicLog struct {
	mu   sync.Mutex
	got  []string
	fail bool // the next publish is refused
}

func (p *topicLog) Publish(_ context.Context, topic string, payload []byte, _ mqtt.QoS, _ bool, _ ...mqtt.PublishOption) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail {
		p.fail = false
		return errors.New("refused")
	}
	if strings.HasSuffix(topic, "/connected") {
		p.got = append(p.got, string(payload))
	} else {
		p.got = append(p.got, topic)
	}
	return nil
}

func (p *topicLog) take() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := strings.Join(p.got, " ")
	p.got = nil
	return s
}

// The broker may answer before the console or after it, and may go in between.
func TestHandover(t *testing.T) {
	t.Parallel()
	build := func(site model.Site, p *topicLog) *coordinator.Coordinator {
		c := coordinator.New(coordinator.Deps{
			Cfg: &config.Config{MQTTTopic: "unifi"}, Site: site, MQTT: p, Logger: slog.New(slog.DiscardHandler),
		})
		t.Cleanup(c.Close)
		return c
	}
	ctx := t.Context()
	p := &topicLog{}
	h := &handover{waiting: build(model.Site{}, p)}
	h.announceOffline(ctx)
	if got := p.take(); got != "" {
		t.Errorf("published without a connection: %s", got)
	}
	h.onConnect(ctx)
	if got := p.take(); got != "1" {
		t.Errorf("before the console is known: %s, want connected 1 alone", got)
	}
	h.take(ctx, build(model.Site{ID: "s", Internal: "default"}, p))
	if got := p.take(); got != "1 unifi/info" {
		t.Errorf("after it: %s, want connected 1 and the info", got)
	}
	h.onDisconnect(ctx)
	h.announceOffline(ctx)
	if got := p.take(); got != "" {
		t.Errorf("published without a connection: %s", got)
	}
	h.onConnect(ctx)
	h.announceOffline(ctx)
	if got := p.take(); got != "1 unifi/info 0" {
		t.Errorf("a reconnect and the stop: %s", got)
	}
}

// The broker refuses `connected` once while the console is missing. Bite: say
// it once per connection.
func TestConnectedIsSaidAgainWhileWaiting(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := &topicLog{fail: true}
		c := coordinator.New(coordinator.Deps{Cfg: &config.Config{MQTTTopic: "unifi"}, MQTT: p, Logger: slog.New(slog.DiscardHandler)})
		defer c.Close()
		h := &handover{waiting: c}
		h.onConnect(t.Context())
		time.Sleep(waitingRetry)
		synctest.Wait()
		if got := p.take(); got != "1" {
			t.Errorf("published %q, want connected 1", got)
		}
	})
}

// An account without a site may get one; a site that is not there is a
// setting.
func TestWaitFor(t *testing.T) {
	t.Parallel()
	for err, want := range map[error]bool{
		unifi.ErrNoSites: true, context.DeadlineExceeded: true,
		unifi.ErrSiteNotFound: false, unifi.ErrUnauthorized: false, errConsoleSetup: false,
	} {
		if got := waitFor(err); got != want {
			t.Errorf("waitFor(%v) = %v, want %v", err, got, want)
		}
	}
}
