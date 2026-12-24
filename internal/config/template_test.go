// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package config

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const templatePath = "../../config-template.yaml"

// notADefault are the template's keys that show a value of the reader's
// own installation instead of the default.
var notADefault = map[string]string{
	"HOST":        "an example address",
	"API_KEY":     "an example key",
	"MQTT_SERVER": "an example broker",
}

// Whoever copies the template and changes nothing gets what the program
// does without the key. A template saying something else changes an
// installation behind the reader's back.
func TestTemplateCarriesTheDefaults(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(templatePath)
	if err != nil {
		t.Fatal(err)
	}
	var given map[string]any
	if err := yaml.Unmarshal(raw, &given); err != nil {
		t.Fatal(err)
	}
	out, err := yaml.Marshal(defaults())
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := yaml.Unmarshal(out, &want); err != nil {
		t.Fatal(err)
	}
	compareTemplate(t, "", given, want)
}

func compareTemplate(t *testing.T, prefix string, given, want map[string]any) {
	t.Helper()
	for key, value := range given {
		name := prefix + key
		if notADefault[name] != "" {
			continue
		}
		def, known := want[key]
		if !known {
			t.Errorf("%s: the program has no such key", name)
			continue
		}
		if section, ok := value.(map[string]any); ok {
			sub, _ := def.(map[string]any)
			compareTemplate(t, name+".", section, sub)
			continue
		}
		if !reflect.DeepEqual(value, def) {
			t.Errorf("%s: template has %v, the default is %v", name, value, def)
		}
	}
}

// Switching the controls on is one line in the template; the rest of the
// section must not make that an invalid configuration.
func TestTemplateWithControlsOnIsValid(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(templatePath)
	if err != nil {
		t.Fatal(err)
	}
	const off = "CONTROLS:\n  ENABLE: false\n"
	if !strings.Contains(string(raw), off) {
		t.Fatalf("the template has no %q", off)
	}
	on := strings.Replace(string(raw), off, "CONTROLS:\n  ENABLE: true\n", 1)
	if _, err := Load(strings.NewReader(on), MapEnv{"UNIFI_API_KEY": "k"}); err != nil {
		t.Errorf("template with CONTROLS.ENABLE: true: %v", err)
	}
}
