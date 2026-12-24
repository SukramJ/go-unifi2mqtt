// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package web

import (
	"encoding/json"
	"testing"

	"github.com/SukramJ/go-unifi2mqtt/internal/diag"
)

// Every code of this bridge and every step it guides to has a text in
// both bundles, so the diagnostics section never falls back to English
// for a German user.
func TestDiagCatalogTranslated(t *testing.T) {
	for _, lang := range []string{"en", "de"} {
		raw, err := i18nFS.ReadFile("i18n/" + lang + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var bundle map[string]string
		if err := json.Unmarshal(raw, &bundle); err != nil {
			t.Fatal(err)
		}
		for code, e := range diag.Catalog() {
			if bundle["diag.code."+string(code)] == "" {
				t.Errorf("%s: diag.code.%s missing", lang, code)
			}
			for _, g := range e.Steps {
				if g.ID != "" && bundle["diag.step."+g.ID] == "" && !commonGuide(g.ID) {
					t.Errorf("%s: diag.step.%s missing", lang, g.ID)
				}
			}
		}
	}
}

// commonGuide reports a step id go-bridgeui translates itself.
func commonGuide(id string) bool { return id == "report-issue" }
