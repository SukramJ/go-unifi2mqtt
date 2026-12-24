// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package unifi_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi/classic"
)

// fakeConsole is a UniFi OS console at the HTTP level, without a socket,
// so a test can let hours pass.
type fakeConsole struct {
	start time.Time

	mu sync.Mutex
	// password is the one the console accepts.
	password string
	// session is the cookie of the open session; empty when it has none.
	session string
	// down makes every request fail as if nothing listened.
	down bool
	// refusal overrides the answer to a login with a wrong password.
	refusal func(h http.Header) (status int, body string)
	// logins is when each login request arrived.
	logins []time.Duration
}

func (c *fakeConsole) Do(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	login := strings.HasSuffix(r.URL.Path, "/login")
	if login {
		c.logins = append(c.logins, time.Since(c.start).Truncate(time.Minute))
	}
	if c.down {
		return nil, errors.New("connection refused")
	}
	h := http.Header{}
	answer := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	switch {
	case r.URL.Path == "/api/auth/login":
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"password":"`+c.password+`"`) {
			c.session = "s-" + c.password
			h.Set("Set-Cookie", "TOKEN="+c.session+"; Path=/")
			return answer(http.StatusOK, `{"meta":{"rc":"ok"}}`)
		}
		if c.refusal != nil {
			return answer(c.refusal(h))
		}
		return answer(http.StatusForbidden, `{"code":"AUTHENTICATION_FAILED_INVALID_CREDENTIALS"}`)
	case login:
		return answer(http.StatusUnauthorized, "")
	case c.session == "" || !strings.Contains(r.Header.Get("Cookie"), c.session):
		return answer(http.StatusUnauthorized, "")
	default:
		return answer(http.StatusOK, `{"meta":{"rc":"ok"},"data":[]}`)
	}
}

func (c *fakeConsole) set(change func(c *fakeConsole)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change(c)
}

// changePassword does what an operator does: the sessions end, and the
// daemon's password is wrong from now on. The clock of logins restarts.
func (c *fakeConsole) changePassword() {
	c.set(func(c *fakeConsole) {
		c.password, c.session, c.logins, c.start = "new", "", nil, time.Now()
	})
}

func (c *fakeConsole) loginTimes() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.logins)
}

// startOnConsole is a facade over the real classic client, logged in.
func startOnConsole(t *testing.T, retries int) (*unifi.Facade, *fakeConsole) {
	t.Helper()
	console := &fakeConsole{password: "secret", start: time.Now()}
	tr, err := unifi.NewTransport(unifi.TransportConfig{
		BaseURL: "https://192.0.2.1", Retries: retries, Client: console, Logger: quietLogs,
	})
	if err != nil {
		t.Fatal(err)
	}
	cl, err := classic.New(classic.Config{
		Transport: tr, BaseURL: "https://192.0.2.1", Username: "bridge", Password: "secret", Logger: quietLogs,
	})
	if err != nil {
		t.Fatal(err)
	}
	f := unifi.NewFacade(unifi.FacadeConfig{
		Integration: &stubIntegration{}, Classic: cl, SiteRef: "default", Logger: quietLogs,
	})
	if !f.StartClassic(t.Context()) {
		t.Fatal("the first login failed")
	}
	return f, console
}

// useEverything asks for all six capabilities at once, every 30 seconds,
// for as long as d.
func useEverything(t *testing.T, f *unifi.Facade, d time.Duration) {
	t.Helper()
	calls := []func(ctx context.Context) error{
		func(ctx context.Context) error { _, err := f.Health(ctx, "site"); return err },
		func(ctx context.Context) error { _, err := f.Clients(ctx, "site"); return err },
		func(ctx context.Context) error { _, err := f.DevicesWithDetails(ctx, "site"); return err },
		func(ctx context.Context) error { return f.SetClientBlocked(ctx, "site", phoneMAC, true) },
		func(ctx context.Context) error { return f.SetLocate(ctx, "site", swMAC, true) },
		func(ctx context.Context) error { return f.SetWLANEnabled(ctx, "site", "wlan", true) },
	}
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(30 * time.Second) {
		var wg sync.WaitGroup
		for _, call := range calls {
			wg.Go(func() { _ = call(t.Context()) })
		}
		wg.Wait()
	}
}

func minutes(ds []time.Duration) []int {
	out := make([]int, len(ds))
	for i, d := range ds {
		out[i] = int(d.Minutes())
	}
	return out
}

// UniFi OS locks an account after too many failed logins. A password
// changed while the daemon runs therefore costs one login per try, and
// few tries, however many capabilities and commands ask meanwhile.
func TestRefusedLoginIsNotRepeatedByEveryCapability(t *testing.T) {
	t.Parallel()

	answers := map[string]func(http.Header) (int, string){
		"wrong password": nil,
		"second factor":  func(http.Header) (int, string) { return 499, `{"code":"MFA_AUTH_REQUIRED"}` },
		"account locked": func(http.Header) (int, string) {
			return http.StatusTooManyRequests, `{"code":"AUTHENTICATION_FAILED_LIMIT_REACHED"}`
		},
	}
	for name, refusal := range answers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f, console := startOnConsole(t, 3)
				console.changePassword()
				console.set(func(c *fakeConsole) { c.refusal = refusal })
				useEverything(t, f, 2*time.Hour)

				// After 0, 15 and 30 more minutes, then an hour.
				if got, want := minutes(console.loginTimes()), []int{0, 15, 45, 105}; !slices.Equal(got, want) {
					t.Errorf("%d login requests in two hours, at minutes %v, want %d at %v", len(got), got, len(want), want)
				}
				for _, c := range allCapabilities {
					if f.Has(c) {
						t.Errorf("capability %s is offered while the login is refused", c)
					}
				}
			})
		})
	}
}

// The pause after a refusal ends at six hours.
func TestRefusedLoginPauseHasACeiling(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f, console := startOnConsole(t, 0)
		console.changePassword()
		useEverything(t, f, 24*time.Hour)
		times := minutes(console.loginTimes())
		if want := []int{0, 15, 45, 105, 225, 465, 825, 1185}; !slices.Equal(times, want) {
			t.Errorf("logins at minutes %v, want %v", times, want)
		}
	})
}

// A Retry-After beyond the daemon's own pause is what the console asked
// for.
func TestRetryAfterOfALoginIsHonoured(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f, console := startOnConsole(t, 3)
		console.changePassword()
		console.set(func(c *fakeConsole) {
			c.refusal = func(h http.Header) (int, string) {
				h.Set("Retry-After", "3600")
				return http.StatusTooManyRequests, "{}"
			}
		})
		useEverything(t, f, 2*time.Hour)
		if got, want := minutes(console.loginTimes()), []int{0, 60}; !slices.Equal(got, want) {
			t.Errorf("logins at minutes %v, want %v", got, want)
		}
	})
}

// Once the password is right again everything comes back with the next
// try, without a restart.
func TestRefusedLoginRecovers(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f, console := startOnConsole(t, 0)
		console.changePassword()
		useEverything(t, f, 20*time.Minute)
		console.set(func(c *fakeConsole) { c.password = "secret" })
		useEverything(t, f, 30*time.Minute)

		if got, want := minutes(console.loginTimes()), []int{0, 15, 45}; !slices.Equal(got, want) {
			t.Errorf("logins at minutes %v, want %v", got, want)
		}
		for _, c := range allCapabilities {
			if !f.Has(c) {
				t.Errorf("capability %s did not come back", c)
			}
		}
		if err := f.SetLocate(t.Context(), "site", swMAC, true); err != nil {
			t.Errorf("SetLocate after the recovery: %v", err)
		}
	})
}

// A command during the pause is turned down with the reason, so that the
// person who gave it knows what to do.
func TestCommandDuringTheRefusalNamesTheReason(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f, console := startOnConsole(t, 0)
		console.changePassword()
		// The command itself finds out.
		if err := f.SetLocate(t.Context(), "site", swMAC, true); !errors.Is(err, classic.ErrLoginRejected) {
			t.Fatalf("first command: %v, want ErrLoginRejected", err)
		}
		time.Sleep(time.Hour) // the pause is over, but only a poll tries again
		for name, err := range map[string]error{
			"block":  f.SetClientBlocked(t.Context(), "site", phoneMAC, true),
			"locate": f.SetLocate(t.Context(), "site", swMAC, true),
			"wlan":   f.SetWLANEnabled(t.Context(), "site", "wlan", true),
		} {
			if !errors.Is(err, unifi.ErrCapabilityUnavailable) || !errors.Is(err, classic.ErrLoginRejected) {
				t.Errorf("%s: %v, want ErrCapabilityUnavailable with the refused login as its reason", name, err)
			}
		}
		if got := len(console.loginTimes()); got != 1 {
			t.Errorf("%d login requests, want 1", got)
		}
	})
}

// An unreachable console refuses nobody: it is asked at the short pauses
// and everything is back within minutes, also when its login service
// comes up later than the rest.
func TestUnreachableConsoleComesBackWithinMinutes(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f, console := startOnConsole(t, 0)
		console.set(func(c *fakeConsole) { c.down, c.session = true, "" })
		useEverything(t, f, 5*time.Minute)
		console.set(func(c *fakeConsole) { c.down = false })
		useEverything(t, f, 5*time.Minute)
		for _, c := range allCapabilities {
			if !f.Has(c) {
				t.Errorf("capability %s is still off five minutes after the console came back", c)
			}
		}
	})
	synctest.Test(t, func(t *testing.T) {
		f, console := startOnConsole(t, 0)
		console.changePassword()
		// The standalone login path does not exist here and answers 401;
		// that must not be taken for a refusal.
		console.set(func(c *fakeConsole) {
			c.refusal = func(http.Header) (int, string) { return http.StatusBadGateway, "" }
		})
		useEverything(t, f, 5*time.Minute)
		console.set(func(c *fakeConsole) { c.password = "secret" })
		useEverything(t, f, 5*time.Minute)
		for _, c := range allCapabilities {
			if !f.Has(c) {
				t.Errorf("login service back: capability %s is still off after five minutes", c)
			}
		}
	})
}

// A login that failed because nothing answered and is refused later has a
// new cause, one that needs a person: that is reported, once.
func TestLaterRefusalIsReported(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var heard []error
		stub := &stubClassic{loginErr: errors.New("connection refused")}
		f := unifi.NewFacade(unifi.FacadeConfig{
			Integration: &stubIntegration{}, Classic: stub, SiteRef: "default", Logger: quietLogs,
			Observe: func(_ unifi.Capability, err error) { heard = append(heard, err) },
		})
		f.StartClassic(t.Context())
		stub.loginErr = unifi.ErrLoginRefused
		for range 20 {
			time.Sleep(time.Hour)
			_, _ = f.Health(t.Context(), "site")
		}
		if len(heard) != 2 || !errors.Is(heard[1], unifi.ErrLoginRefused) {
			t.Errorf("heard %v, want the failure and then the refusal, once each", heard)
		}
	})
}
