// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package labconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCredentialsAreDataAndPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.env")
	data := "url: https://example.invalid\nuser: lab@example.invalid\npass: $(touch /must-not-run):literal\ndenied_mailbox: other@example.invalid\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Password != "$(touch /must-not-run):literal" {
		t.Fatal("password was interpreted or split on inner colons")
	}
	if strings.Contains(c.String(), c.Password) {
		t.Fatal("credentials formatted a secret")
	}
	if err = os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = Read(path); err == nil {
		t.Fatal("world-readable credentials accepted")
	}
}
func TestCredentialErrorsNeverEchoValues(t *testing.T) {
	for _, data := range []string{"url=https://secret.invalid", "url: https://secret.invalid\nurl: duplicate", "pass: secret\nunknown: secret"} {
		path := filepath.Join(t.TempDir(), "credentials.env")
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := Read(path)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatal("invalid credential format not handled privately")
		}
	}
}
