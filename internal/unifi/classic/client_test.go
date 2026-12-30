// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package classic_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SukramJ/go-unifi2mqtt/internal/model"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi/classic"
)

const (
	testUser = "admin"
	testPass = "secret"
	siteRef  = "default"
)

func newClient(t *testing.T, baseURL string) *classic.Client {
	t.Helper()
	return newClientWithSecrets(t, baseURL, nil)
}

func newClientWithSecrets(t *testing.T, baseURL string, onSecret func(...string)) *classic.Client {
	t.Helper()

	tr, err := unifi.NewTransport(unifi.TransportConfig{
		BaseURL: baseURL,
		Timeout: 5 * time.Second,
		Logger:  slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	c, err := classic.New(classic.Config{
		Transport: tr,
		BaseURL:   baseURL,
		Username:  testUser,
		Password:  testPass,
		Logger:    slog.New(slog.DiscardHandler),
		OnSecret:  onSecret,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// unifiOS serves the UniFi OS layout: /api/auth/login, /proxy/network
// prefix, a session cookie and a CSRF token.
type unifiOS struct {
	logins   atomic.Int32
	requests atomic.Int32
	// expireOnce makes the next data request report an expired session,
	// then clears itself — so the re-login that follows succeeds and
	// the retry can be observed.
	expireOnce atomic.Bool
	// body is what data endpoints return.
	body string
	// requireCSRF fails state-changing requests without the token.
	requireCSRF bool
	// lastCSRF records the token the client sent.
	lastCSRF atomic.Value
}

func (s *unifiOS) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/login":
			s.logins.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "TOKEN", Value: "session-abc", Path: "/"})
			w.Header().Set("X-CSRF-Token", "csrf-xyz")
			_, _ = io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)

		case "/proxy/network/api/s/default/stat/health",
			"/proxy/network/api/s/default/stat/sta",
			"/proxy/network/api/s/default/stat/device",
			"/proxy/network/api/s/default/cmd/stamgr",
			"/proxy/network/api/s/default/cmd/devmgr":
			n := s.requests.Add(1)
			if tok := r.Header.Get("X-CSRF-Token"); tok != "" {
				s.lastCSRF.Store(tok)
			}
			if s.requireCSRF && r.Method == http.MethodPost && r.Header.Get("X-CSRF-Token") == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Cookie") == "" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"meta":{"rc":"error","msg":"api.err.LoginRequired"}}`)
				return
			}
			if s.expireOnce.CompareAndSwap(true, false) {
				// The subtle case this exists for: HTTP 200 carrying the
				// error in the body. A client checking only status codes
				// sees success and decodes an empty data array.
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"meta":{"rc":"error","msg":"api.err.LoginRequired"},"data":[]}`)
				return
			}
			_ = n
			body := s.body
			if body == "" {
				body = `{"meta":{"rc":"ok"},"data":[]}`
			}
			_, _ = io.WriteString(w, body)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func TestLoginUniFiOSLayout(t *testing.T) {
	t.Parallel()

	srv := &unifiOS{}
	ts := httptest.NewServer(srv.handler(t))
	t.Cleanup(ts.Close)

	c := newClient(t, ts.URL)
	if err := c.Login(t.Context()); err != nil {
		t.Fatalf("Login: %v", err)
	}
	if !c.LoggedIn() {
		t.Error("LoggedIn() = false after a successful login")
	}
	if got := srv.logins.Load(); got != 1 {
		t.Errorf("made %d login attempts, want 1", got)
	}
}

// A standalone software controller has no /api/auth/login and no
// /proxy/network prefix; the probe has to find that layout too.
// What the console hands out for the session — the cookie, the CSRF token,
// and a token a later response replaces it with — goes to OnSecret.
func TestSessionCredentialsAreReported(t *testing.T) {
	t.Parallel()

	cookie := jwt(`{"csrfToken":"csrf-claim"}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth/login" {
			http.SetCookie(w, &http.Cookie{Name: "TOKEN", Value: cookie, Path: "/"})
		} else {
			w.Header().Set("X-Updated-CSRF-Token", "csrf-updated")
		}
		_, _ = io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)
	}))
	defer srv.Close()

	var got []string
	c := newClientWithSecrets(t, srv.URL, func(v ...string) { got = append(got, v...) })
	if err := c.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := []string{cookie, "csrf-claim"}; !slices.Equal(got, want) {
		t.Errorf("after the login: %q, want %q", got, want)
	}
	if _, err := c.Health(t.Context(), siteRef); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, "csrf-updated") {
		t.Errorf("after a request: %q lacks the new token", got)
	}
}

func TestLoginStandaloneLayout(t *testing.T) {
	t.Parallel()

	var logins atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/login":
			logins.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "unifises", Value: "sess", Path: "/"})
			_, _ = io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)
		case "/api/s/default/stat/health":
			_, _ = io.WriteString(w, `{"meta":{"rc":"ok"},"data":[{"subsystem":"wan","status":"ok"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)

	c := newClient(t, ts.URL)
	if err := c.Login(t.Context()); err != nil {
		t.Fatalf("Login: %v", err)
	}
	if got := logins.Load(); got != 1 {
		t.Errorf("standalone login attempts = %d, want 1", got)
	}

	// The data path must use the un-prefixed layout too.
	h, err := c.Health(t.Context(), siteRef)
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if h.WAN.Status != "ok" {
		t.Errorf("WAN status = %q, want ok", h.WAN.Status)
	}
}

// Wrong credentials must be reported as such, not retried against the
// other layout until something else fails.
func TestLoginRejectedIsReportedClearly(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"meta":{"rc":"error","msg":"api.err.Invalid"}}`)
	}))
	t.Cleanup(ts.Close)

	err := newClient(t, ts.URL).Login(t.Context())
	if err == nil {
		t.Fatal("Login succeeded with bad credentials")
	}
	if !errors.Is(err, unifi.ErrUnauthorized) {
		t.Errorf("error = %v, want ErrUnauthorized", err)
	}
	// The message has to point at the actual cause, since "local admin,
	// not SSO" is the mistake people make here.
	if !containsAll(err.Error(), "CLASSIC_USERNAME", "SSO") {
		t.Errorf("error = %v, want it to name the credential keys", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Errorf("made %d attempts on a rejected login, want 1", got)
	}
}

// 2FA cannot be satisfied non-interactively, so it must be reported as
// what it is, and without trying the other layout. The self-hosted
// controller names it in the body; UniFi OS answers with a status of its
// own.
func TestTwoFactorIsReportedNotRetried(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"self-hosted controller", http.StatusOK, `{"meta":{"rc":"error","msg":"api.err.Ubic2faTokenRequired"}}`},
		{"UniFi OS", 499, `{"code":"MFA_AUTH_REQUIRED"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var attempts atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			t.Cleanup(ts.Close)

			err := newClient(t, ts.URL).Login(t.Context())
			if !errors.Is(err, classic.ErrTwoFactorRequired) {
				t.Fatalf("error = %v, want ErrTwoFactorRequired", err)
			}
			if got := attempts.Load(); got != 1 {
				t.Errorf("made %d attempts on a 2FA challenge, want 1", got)
			}
		})
	}
}

// Controller sessions expire on their own schedule, and the expiry
// arrives as HTTP 200 with an error in the body — missing that would
// turn it into a permanent silent failure.
func TestSessionExpiryTriggersOneRelogin(t *testing.T) {
	t.Parallel()

	srv := &unifiOS{body: `{"meta":{"rc":"ok"},"data":[{"subsystem":"wan","status":"ok"}]}`}
	ts := httptest.NewServer(srv.handler(t))
	t.Cleanup(ts.Close)

	c := newClient(t, ts.URL)
	if _, err := c.Health(t.Context(), siteRef); err != nil {
		t.Fatalf("first Health: %v", err)
	}
	if got := srv.logins.Load(); got != 1 {
		t.Fatalf("logins after first call = %d, want 1", got)
	}

	// The next call finds the session expired, re-logs in and retries.
	srv.expireOnce.Store(true)
	h, err := c.Health(t.Context(), siteRef)
	if err != nil {
		t.Fatalf("Health after expiry: %v", err)
	}
	if got := srv.logins.Load(); got != 2 {
		t.Errorf("logins = %d, want 2 (one re-login after expiry)", got)
	}
	// The retry must return real data, not the error response.
	if h.WAN.Status != "ok" {
		t.Errorf("WAN status after re-login = %q, want ok", h.WAN.Status)
	}
}

// The CSRF token from login must be sent back on state-changing calls;
// UniFi OS rejects them otherwise.
func TestCSRFTokenIsSentBack(t *testing.T) {
	t.Parallel()

	srv := &unifiOS{requireCSRF: true}
	ts := httptest.NewServer(srv.handler(t))
	t.Cleanup(ts.Close)

	c := newClient(t, ts.URL)
	if err := c.SetClientBlocked(t.Context(), siteRef, model.MustParseMAC("00:00:5e:00:53:10"), true); err != nil {
		t.Fatalf("SetClientBlocked: %v", err)
	}
	if got, _ := srv.lastCSRF.Load().(string); got != "csrf-xyz" {
		t.Errorf("CSRF token sent = %q, want csrf-xyz", got)
	}
}

// jwt is a session cookie in the shape UniFi OS uses, with the given
// payload.
func jwt(payload string) string {
	part := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	return part(`{"alg":"HS256"}`) + "." + part(payload) + "." + part("signature")
}

// Where a console does not send the CSRF token as a header, it is inside
// the session cookie: the csrfToken claim of its payload. What goes back
// is that claim, and always the one that belongs to the current session.
func TestCSRFTokenSources(t *testing.T) {
	t.Parallel()

	// A step is one response of the console: the login first, then the
	// commands. The token the console expects is the one the previous
	// steps handed out.
	type step struct {
		cookie string
		header map[string]string
		status int
		want   string
	}
	tests := []struct {
		name  string
		login []step
		cmds  []step
	}{
		{
			name:  "claim of the session cookie",
			login: []step{{cookie: jwt(`{"userId":"u","csrfToken":"claim-1"}`)}},
			cmds:  []step{{want: "claim-1"}},
		},
		{
			name: "the header wins over the claim",
			login: []step{{
				cookie: jwt(`{"csrfToken":"claim-1"}`),
				header: map[string]string{"X-CSRF-Token": "header-1"},
			}},
			cmds: []step{{want: "header-1"}},
		},
		{
			name:  "a cookie without the claim is not sent as a token",
			login: []step{{cookie: "opaque-session"}},
			cmds:  []step{{want: ""}},
		},
		{
			name:  "a replaced token is used from the next request on",
			login: []step{{header: map[string]string{"X-CSRF-Token": "header-1"}}},
			cmds: []step{
				{want: "header-1", header: map[string]string{"X-Updated-CSRF-Token": "header-2"}},
				{want: "header-2"},
			},
		},
		{
			name: "a new session brings its own token",
			login: []step{
				{cookie: jwt(`{"csrfToken":"claim-1"}`)},
				{cookie: jwt(`{"csrfToken":"claim-2"}`)},
			},
			cmds: []step{
				{want: "claim-1", status: http.StatusUnauthorized},
				{want: "claim-2"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var mu sync.Mutex
			var sent []string
			login, cmds := tt.login, tt.cmds
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				queue := &cmds
				if r.URL.Path == "/api/auth/login" {
					queue = &login
				} else {
					sent = append(sent, r.Header.Get("X-CSRF-Token"))
				}
				if len(*queue) == 0 {
					t.Errorf("unexpected request %s", r.URL.Path)
					return
				}
				s := (*queue)[0]
				*queue = (*queue)[1:]
				if s.cookie != "" {
					http.SetCookie(w, &http.Cookie{Name: "TOKEN", Value: s.cookie, Path: "/"})
				}
				for k, v := range s.header {
					w.Header().Set(k, v)
				}
				if s.status != 0 {
					w.WriteHeader(s.status)
				}
				_, _ = io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)
			}))
			t.Cleanup(ts.Close)

			c := newClient(t, ts.URL)
			mac := model.MustParseMAC("00:00:5e:00:53:10")
			var want []string
			for _, s := range tt.cmds {
				want = append(want, s.want)
				if s.status != 0 {
					continue // answered inside the same call, by the retry
				}
				if err := c.SetClientBlocked(t.Context(), siteRef, mac, true); err != nil {
					t.Fatalf("SetClientBlocked: %v", err)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(sent, want) {
				t.Errorf("CSRF tokens sent = %q, want %q", sent, want)
			}
		})
	}
}

func TestHealthDecoding(t *testing.T) {
	t.Parallel()

	srv := &unifiOS{body: `{"meta":{"rc":"ok"},"data":[
		{"subsystem":"wan","status":"ok","wan_ip":"203.0.113.7","latency":12,"uptime":864000,
		 "rx_bytes-r":2300000,"tx_bytes-r":262144,"num_gw":1},
		{"subsystem":"wlan","status":"ok","num_user":40,"num_guest":3,"num_ap":3},
		{"subsystem":"lan","status":"warning","num_user":20,"num_sw":8},
		{"subsystem":"vpn","status":"unknown"}
	]}`}
	ts := httptest.NewServer(srv.handler(t))
	t.Cleanup(ts.Close)

	h, err := newClient(t, ts.URL).Health(t.Context(), siteRef)
	if err != nil {
		t.Fatalf("Health: %v", err)
	}

	if h.WAN.Status != "ok" || h.LAN.Status != "warning" || h.VPN.Status != "unknown" {
		t.Errorf("subsystem statuses = %+v", h)
	}
	if got := h.WANIP.String(); got != "203.0.113.7" {
		t.Errorf("WANIP = %q", got)
	}
	if h.LatencyMs == nil || *h.LatencyMs != 12 {
		t.Errorf("latency = %v, want 12", h.LatencyMs)
	}
	if h.UptimeSec == nil || *h.UptimeSec != 864000 {
		t.Errorf("uptime = %v, want 864000", h.UptimeSec)
	}
	// The controller reports bytes/s; the topic layout is bits/s, to
	// match the device uplink rates.
	if got, want := h.RxBps, uint64(2300000*8); got != want {
		t.Errorf("RxBps = %d, want %d (bytes converted to bits)", got, want)
	}
	// User counts appear on several subsystems and are summed.
	if got, want := h.NumUser, 60; got != want {
		t.Errorf("NumUser = %d, want %d", got, want)
	}
	if h.NumAP != 3 || h.NumSwitch != 8 || h.NumGateway != 1 {
		t.Errorf("device counts = ap %d sw %d gw %d", h.NumAP, h.NumSwitch, h.NumGateway)
	}
}

func TestClientDetailsDecoding(t *testing.T) {
	t.Parallel()

	srv := &unifiOS{body: `{"meta":{"rc":"ok"},"data":[
		{"mac":"00:00:5e:00:53:10","_id":"abc","hostname":"phone","essid":"HomeNet",
		 "signal":-52,"is_wired":false,"blocked":false,"last_seen":1786000000,"vlan":20,"network":"IoT"},
		{"mac":"00:00:5e:00:53:11","_id":"def","hostname":"nas","rssi":40,"blocked":true},
		{"mac":"not-a-mac","_id":"ghi"}
	]}`}
	ts := httptest.NewServer(srv.handler(t))
	t.Cleanup(ts.Close)

	details, err := newClient(t, ts.URL).ClientDetails(t.Context(), siteRef)
	if err != nil {
		t.Fatalf("ClientDetails: %v", err)
	}
	if got, want := len(details), 2; got != want {
		t.Fatalf("got %d clients, want %d (the malformed MAC is skipped)", got, want)
	}

	phone := details[model.MustParseMAC("00:00:5e:00:53:10")]
	if phone.SSID != "HomeNet" || phone.SignalDBm != -52 || phone.Hostname != "phone" {
		t.Errorf("phone = %+v", phone)
	}
	if phone.VLAN != 20 || phone.Network != "IoT" {
		t.Errorf("phone network = %q/vlan %d", phone.Network, phone.VLAN)
	}
	if phone.LastSeen.IsZero() {
		t.Error("phone LastSeen was not decoded")
	}

	// `rssi` is a positive number and no dBm value: a client reported
	// without `signal` has no signal strength.
	nas := details[model.MustParseMAC("00:00:5e:00:53:11")]
	if nas.SignalDBm != 0 {
		t.Errorf("nas SignalDBm = %d, want none: the rssi field is not dBm", nas.SignalDBm)
	}
	if !nas.Blocked {
		t.Error("nas Blocked = false, want true")
	}
}

func TestDeviceDetailDecoding(t *testing.T) {
	t.Parallel()

	srv := &unifiOS{body: `{"meta":{"rc":"ok"},"data":[
		{"mac":"00:00:5e:00:53:02","_id":"sw","locating":true,"port_table":[
			{"port_idx":1,"poe_power":"7.40","poe_enable":true},
			{"port_idx":2,"poe_power":"0.00","poe_enable":false},
			{"port_idx":3},
			{"port_idx":4,"poe_power":"not-a-number"}
		]},
		{"mac":"00:00:5e:00:53:03","_id":"ap","locating":false},
		{"mac":"00:00:5e:00:53:04","_id":"old"}
	]}`}
	ts := httptest.NewServer(srv.handler(t))
	t.Cleanup(ts.Close)

	details, err := newClient(t, ts.URL).DeviceDetails(t.Context(), siteRef)
	if err != nil {
		t.Fatalf("DeviceDetails: %v", err)
	}

	sw := details[model.MustParseMAC("00:00:5e:00:53:02")]
	if got, want := sw.PortPowerW[1], 7.4; got != want {
		t.Errorf("port 1 = %v W, want %v", got, want)
	}
	// A port drawing nothing, one with no field, and one with garbage
	// must all be absent rather than reported as 0 W — the distinction
	// between "no power" and "no data" matters for the sensor.
	for _, idx := range []int{2, 3, 4} {
		if _, ok := sw.PortPowerW[idx]; ok {
			t.Errorf("port %d has a power reading, want none", idx)
		}
	}

	// The locate read-back: true, explicitly false, and the field
	// absent entirely, which the classic API does rather than sending
	// null and which must read as off rather than as an error.
	if !sw.Locating {
		t.Error("switch Locating = false, want true")
	}
	if details[model.MustParseMAC("00:00:5e:00:53:03")].Locating {
		t.Error("ap Locating = true, want false")
	}
	if details[model.MustParseMAC("00:00:5e:00:53:04")].Locating {
		t.Error("a device with no locating field reported the LED on")
	}
}

func TestCommands(t *testing.T) {
	t.Parallel()

	type call struct{ path, body string }
	got := make(chan call, 2)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth/login" {
			http.SetCookie(w, &http.Cookie{Name: "TOKEN", Value: "s", Path: "/"})
			_, _ = io.WriteString(w, `{"meta":{"rc":"ok"}}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		got <- call{path: r.URL.Path, body: string(body)}
		_, _ = io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)
	}))
	t.Cleanup(ts.Close)

	c := newClient(t, ts.URL)
	mac := model.MustParseMAC("00:00:5e:00:53:10")

	if err := c.SetClientBlocked(t.Context(), siteRef, mac, true); err != nil {
		t.Fatalf("block: %v", err)
	}
	if v := <-got; v.body != `{"cmd":"block-sta","mac":"00:00:5e:00:53:10"}` {
		t.Errorf("block body = %s", v.body)
	}

	if err := c.SetLocate(t.Context(), siteRef, mac, false); err != nil {
		t.Fatalf("locate: %v", err)
	}
	if v := <-got; v.body != `{"cmd":"unset-locate","mac":"00:00:5e:00:53:10"}` {
		t.Errorf("locate body = %s", v.body)
	}
}

// The classic API has no schema, so a response missing fields must
// decode to zero values rather than failing the poll.
func TestPartialResponsesDoNotFail(t *testing.T) {
	t.Parallel()

	srv := &unifiOS{body: `{"meta":{"rc":"ok"},"data":[{"subsystem":"wan"}]}`}
	ts := httptest.NewServer(srv.handler(t))
	t.Cleanup(ts.Close)

	h, err := newClient(t, ts.URL).Health(t.Context(), siteRef)
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	// A controller that omits latency entirely — the reference console
	// does — must leave it absent rather than reporting a measured 0.
	if h.LatencyMs != nil {
		t.Errorf("absent latency decoded to %v, want nil", *h.LatencyMs)
	}
	if h.WANIP.IsValid() {
		t.Errorf("absent WAN IP decoded to %v", h.WANIP)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !contains(s, sub) {
			return false
		}
	}
	return true
}

func contains(s, sub string) bool {
	return sub == "" || len(s) >= len(sub) && indexOf(s, sub) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

var _ = context.Background

// UniFi OS answers a bad password with 403 and
// AUTHENTICATION_FAILED_INVALID_CREDENTIALS, not 401. Treating that as
// "wrong layout" makes the client try the standalone endpoint, get a
// 401 because it does not exist there, and report *that* — pointing the
// operator at the wrong problem entirely.
func TestForbiddenIsTreatedAsBadCredentials(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if r.URL.Path == "/api/auth/login" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w,
				`{"message":"Invalid username or password","code":"AUTHENTICATION_FAILED_INVALID_CREDENTIALS"}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(ts.Close)

	err := newClient(t, ts.URL).Login(t.Context())
	if err == nil {
		t.Fatal("Login succeeded with a rejected password")
	}
	if !errors.Is(err, unifi.ErrForbidden) {
		t.Errorf("error = %v, want it to carry ErrForbidden", err)
	}
	if !containsAll(err.Error(), "CLASSIC_USERNAME", "SSO") {
		t.Errorf("error = %v, want it to name the credential keys", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Errorf("made %d attempts, want 1 — a rejected password must not retry the other layout", got)
	}
}

// Polls and commands share one session. When it ends while several of
// them are under way, they share the one new login as well, whether it
// succeeds or is refused: each refused one brings the account closer to
// being locked.
func TestConcurrentRequestsShareOneLogin(t *testing.T) {
	t.Parallel()

	const callers = 6
	for name, accepted := range map[string]bool{"accepted": true, "refused": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var logins atomic.Int32
			var ended, inFlight sync.WaitGroup
			inFlight.Add(callers)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				cookie, _ := r.Cookie("TOKEN")
				switch {
				case r.URL.Path == "/api/auth/login":
					n := logins.Add(1)
					if n > 1 && !accepted {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					http.SetCookie(w, &http.Cookie{Name: "TOKEN", Value: fmt.Sprintf("session-%d", n), Path: "/"})
				case cookie != nil && cookie.Value == "session-1":
					// The first session is over, and every caller hears it
					// only once all of them have asked.
					inFlight.Done()
					inFlight.Wait()
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)
			}))
			t.Cleanup(ts.Close)

			c := newClient(t, ts.URL)
			if err := c.Login(t.Context()); err != nil {
				t.Fatalf("Login: %v", err)
			}
			for range callers {
				ended.Go(func() {
					_, err := c.Health(t.Context(), siteRef)
					if accepted && err != nil {
						t.Errorf("Health: %v", err)
					}
					if !accepted && !errors.Is(err, classic.ErrLoginRejected) {
						t.Errorf("Health: %v, want ErrLoginRejected", err)
					}
				})
			}
			ended.Wait()
			if got := logins.Load(); got != 2 {
				t.Errorf("%d login requests, want 2: the first, and one for all %d callers", got, callers)
			}
		})
	}
}

// The self-hosted controller refuses a password with 400 and names it in
// the body.
func TestStandaloneRefusalIsARefusal(t *testing.T) {
	t.Parallel()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/login" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"meta":{"rc":"error","msg":"api.err.Invalid"},"data":[]}`)
	}))
	t.Cleanup(ts.Close)

	if err := newClient(t, ts.URL).Login(t.Context()); !errors.Is(err, classic.ErrLoginRejected) {
		t.Errorf("error = %v, want ErrLoginRejected", err)
	}
}

// When both layouts genuinely fail, the error must name what each one
// said. Reporting only the last points at the endpoint that was never
// the right one.
func TestBothLayoutsFailingNamesBoth(t *testing.T) {
	t.Parallel()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(ts.Close)

	err := newClient(t, ts.URL).Login(t.Context())
	if err == nil {
		t.Fatal("Login succeeded against a broken console")
	}
	if !containsAll(err.Error(), "/api/auth/login", "/api/login") {
		t.Errorf("error = %v, want it to name both login paths", err)
	}
}

// A command meets an expired session in the same form as a read does: a
// 200 with the error in its body.
func TestCommandOnAnExpiredSessionIsRepeated(t *testing.T) {
	t.Parallel()

	srv := &unifiOS{}
	ts := httptest.NewServer(srv.handler(t))
	t.Cleanup(ts.Close)

	c := newClient(t, ts.URL)
	if err := c.Login(t.Context()); err != nil {
		t.Fatalf("Login: %v", err)
	}
	srv.expireOnce.Store(true)
	if err := c.SetClientBlocked(t.Context(), siteRef, model.MustParseMAC("00:00:5e:00:53:10"), true); err != nil {
		t.Fatalf("SetClientBlocked: %v", err)
	}
	if logins, requests := srv.logins.Load(), srv.requests.Load(); logins != 2 || requests != 2 {
		t.Errorf("%d logins and %d requests, want one new login and the command once more", logins, requests)
	}
}

// What the console answers to a command decides whether it was carried
// out; the status alone does not.
func TestCommandAnswers(t *testing.T) {
	t.Parallel()

	mac := model.MustParseMAC("00:00:5e:00:53:10")
	commands := map[string]func(ctx context.Context, c *classic.Client) error{
		"block":  func(ctx context.Context, c *classic.Client) error { return c.SetClientBlocked(ctx, siteRef, mac, true) },
		"locate": func(ctx context.Context, c *classic.Client) error { return c.SetLocate(ctx, siteRef, mac, true) },
		"wlan":   func(ctx context.Context, c *classic.Client) error { return c.SetWLANEnabled(ctx, siteRef, "w1", true) },
	}
	for _, tt := range []struct {
		name, body string
		wantErr    string
	}{
		{"done", `{"meta":{"rc":"ok"},"data":[]}`, ""},
		{"no body", "", ""},
		{"refused", `{"meta":{"rc":"error","msg":"api.err.NoPermission"},"data":[]}`, "api.err.NoPermission"},
		{"not this API", `<html>sign in</html>`, "decode response"},
	} {
		for name, run := range commands {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				t.Parallel()

				var requests atomic.Int32
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/api/auth/login" {
						_, _ = io.WriteString(w, `{"meta":{"rc":"ok"}}`)
						return
					}
					requests.Add(1)
					_, _ = io.WriteString(w, tt.body)
				}))
				t.Cleanup(ts.Close)

				err := run(t.Context(), newClient(t, ts.URL))
				if (err == nil) != (tt.wantErr == "") || err != nil && !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("error = %v, want %q", err, tt.wantErr)
				}
				if got := requests.Load(); got != 1 {
					t.Errorf("sent the command %d times, want once", got)
				}
			})
		}
	}
}

// An id is one segment of the request path, whatever characters it has.
func TestWLANIDIsOnePathSegment(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var sent []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth/login" {
			mu.Lock()
			sent = append(sent, r.RequestURI)
			mu.Unlock()
		}
		_, _ = io.WriteString(w, `{"meta":{"rc":"ok"}}`)
	}))
	t.Cleanup(ts.Close)
	c := newClient(t, ts.URL)

	const base = "/proxy/network/api/s/default/rest/wlanconf/"
	for id, want := range map[string]string{
		"64a1":     base + "64a1",
		"a/b":      base + "a%2Fb",
		"..%2Fx":   base + "..%252Fx",
		"id?x=1#y": base + "id%3Fx=1%23y",
		"..":       "",
		".":        "",
		"":         "",
	} {
		sent = nil
		err := c.SetWLANEnabled(t.Context(), siteRef, id, true)
		if want == "" {
			if err == nil || len(sent) != 0 {
				t.Errorf("id %q: error %v, requests %q; want it refused", id, err, sent)
			}
			continue
		}
		if err != nil || !slices.Equal(sent, []string{want}) {
			t.Errorf("id %q: error %v, requests %q, want %q", id, err, sent, want)
		}
	}
}
