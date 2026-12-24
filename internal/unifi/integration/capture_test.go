// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package integration_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/SukramJ/go-unifi2mqtt/internal/model"
)

// The capture script replaces every address, and a capture is only good
// for tests when what was different stays different: two subnets that
// became one would put clients into a network they are not in, and two
// devices that became one would lose the second.
func TestCaptureScriptKeepsAddressesApart(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("the script needs a python3 that understands the paths of its bash")
	}
	for _, tool := range []string{"bash", "curl", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found", tool)
		}
	}

	// Six subnets, and more clients than one documentation range has MACs.
	const subnets, clients = 6, 300
	type client struct {
		Name string `json:"name"`
		MAC  string `json:"macAddress"`
		IP   string `json:"ipAddress"`
	}
	page := struct {
		Data []client `json:"data"`
	}{}
	for i := range clients {
		page.Data = append(page.Data, client{
			Name: fmt.Sprintf("client %d", i),
			MAC:  fmt.Sprintf("02:aa:bb:cc:%02x:%02x", i/256, i%256),
			IP:   fmt.Sprintf("10.0.%d.%d", i%subnets, 1+i/subnets),
		})
	}
	page.Data = append(page.Data, client{Name: "v6 a", IP: "fd00::a"}, client{Name: "v6 b", IP: "fd00::b"})
	body, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}

	site := osPrefix + "/v1/sites/" + siteID
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case osPrefix + "/v1/info":
			_, _ = io.WriteString(w, `{"applicationVersion":"10.6.97"}`)
		case osPrefix + "/v1/sites":
			_, _ = io.WriteString(w, `{"data":[{"id":"`+siteID+`","internalReference":"default","name":"Default"}]}`)
		case site + "/clients":
			_, _ = w.Write(body)
		case site + "/devices", site + "/networks", site + "/wifi/broadcasts":
			_, _ = io.WriteString(w, `{"data":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	out := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "bash", "script/capture-fixtures.sh")
	cmd.Dir = "../../.."
	cmd.Env = append(os.Environ(),
		"UNIFI_HOST="+u.Hostname(), "UNIFI_PORT="+u.Port(), "UNIFI_API_KEY="+testAPIKey,
		"UNIFI_SITE=default", "OUT_DIR="+out, "KEEP_RAW=0")
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("capture-fixtures.sh: %v\n%s", err, msg)
	}

	raw, err := os.ReadFile(filepath.Join(out, "clients.json"))
	if err != nil {
		t.Fatal(err)
	}
	got := page
	got.Data = nil
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Data) != len(page.Data) {
		t.Fatalf("%d clients in the capture, want %d", len(got.Data), len(page.Data))
	}

	nets, macs, v6 := map[netip.Prefix]string{}, map[model.MAC]bool{}, map[string]bool{}
	for i, c := range got.Data {
		if orig := page.Data[i]; c.IP == orig.IP || c.MAC != "" && strings.EqualFold(c.MAC, orig.MAC) {
			t.Errorf("client %d went out unredacted: %+v", i, c)
		}
		addr, err := netip.ParseAddr(c.IP)
		if err != nil {
			t.Fatalf("client %d: %v", i, err)
		}
		if addr.Is6() {
			v6[c.IP] = true
			continue
		}
		mac, err := model.ParseMAC(c.MAC)
		if err != nil {
			t.Fatalf("client %d: %v", i, err)
		}
		macs[mac] = true
		orig := netip.MustParseAddr(page.Data[i].IP)
		from, _ := orig.Prefix(24)
		to, _ := addr.Prefix(24)
		if was := nets[to]; was != "" && was != from.String() {
			t.Fatalf("subnets %s and %s both became %s", was, from, to)
		}
		nets[to] = from.String()
	}
	if len(nets) != subnets {
		t.Errorf("%d subnets in the capture, want %d", len(nets), subnets)
	}
	if len(macs) != clients {
		t.Errorf("%d MAC addresses in the capture, want %d", len(macs), clients)
	}
	if len(v6) != 2 {
		t.Errorf("%d IPv6 addresses in the capture, want 2", len(v6))
	}
}
