// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package config_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestTheAddOnWaitsForTheMQTTService: after a power cut the add-on can start
// before the broker's. It then has to wait for the service, which hands over
// the login, instead of going on without one until somebody restarts it.
func TestTheAddOnWaitsForTheMQTTService(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	script, err := os.ReadFile("../../script/run.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, block, ok := strings.Cut(string(script), "if bashio::config.has_value 'mqtt_server'; then\n")
	block, _, ok2 := strings.Cut(block, "\nfi\n")
	if !ok || !ok2 {
		t.Fatal("run.sh has no mqtt_server block")
	}
	const stub = `
set -eu
asked=0
bashio::config.has_value() { false; }
bashio::config.true() { false; }
bashio::var.true() { [ "$1" = true ]; }
bashio::services.available() { asked=$((asked + 1)); [ "$asked" -gt 30 ]; }
bashio::services() { case "$2" in host) printf broker ;; port) printf 1883 ;; ssl) printf false ;; *) printf "the-$2" ;; esac; }
bashio::log.info() { :; }
bashio::log.warning() { echo "warning: $1"; }
sleep() { :; }
if bashio::config.has_value 'mqtt_server'; then
`
	cmd := exec.CommandContext(t.Context(), bash, "-c", stub+block+"\nfi\nenv\n")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	out := string(raw)
	for _, want := range []string{"UNIFI_MQTT_SERVER=broker\n", "UNIFI_MQTT_LOGIN=the-username\n", "UNIFI_MQTT_PASSWORD=the-password\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("the daemon does not get %q:\n%s", want, out)
		}
	}
	// 30 tries, 5 s apart: one line a minute.
	if n := strings.Count(out, "warning: "); n != 3 {
		t.Errorf("%d warnings in 150 s, want 3:\n%s", n, out)
	}
}
