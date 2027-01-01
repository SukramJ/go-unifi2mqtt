// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package headercheck

import (
	"os"
	"strings"
	"testing"
)

// TestNoExportHidesAnError: in `export X="$(…)"` the shell drops the exit code of
// the command, so the add-on would start with an empty value when the Supervisor
// does not answer.
func TestNoExportHidesAnError(t *testing.T) {
	script, err := os.ReadFile("../run.sh")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(script)) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "export ") && strings.Contains(line, "$(") {
			t.Errorf("assign first, export after: %s", line)
		}
	}
}
