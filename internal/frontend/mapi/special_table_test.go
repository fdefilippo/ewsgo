// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package mapi

import (
	"bytes"
	"testing"
)

func TestNSPIGetSpecialTableUsesMethodResponses(t *testing.T) {
	transport, session, _ := transportFixture(t)
	transport.EnableNativeDirectory()
	stat := &STAT{CodePage: 1252, SortLocale: 1040, TemplateLocale: 1040}
	bind, err := (Bind{State: stat}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	result := directoryRequest(t, transport, session, "Bind", bind, nil)
	requireTransportCode(t, result, 0)
	cookies := result.Result().Cookies()

	request := func(flags uint32) []byte {
		data := appendSTAT(append(append32(nil, flags), 1), stat)
		return append32(append32(append(data, 1), 7), 0)
	}
	result = directoryRequest(t, transport, session, "GetSpecialTable", request(4), cookies)
	hierarchy := []byte{0, 0, 0, 0, 0x0e, 1, 4, 0x80, 0xe4, 4, 0, 0, 0, 0, 0, 0, 0, 0}
	if body := requireTransportCode(t, result, 0); !bytes.Equal(body, hierarchy) {
		t.Fatalf("unexpected absent hierarchy response: %x", body)
	}
	cookies = result.Result().Cookies()

	// Templates take precedence over Unicode and unrelated flags are ignored.
	templates := request(0x80000006)
	for i := range len(templates) {
		if _, err := parseSpecialTable(templates[:i]); err == nil {
			t.Fatalf("truncated request accepted at byte %d", i)
		}
	}
	requireTransportCode(t, directoryRequest(t, transport, session, "GetSpecialTable", templates[:len(templates)-1], cookies), 12)

	result = directoryRequest(t, transport, session, "GetSpecialTable", templates, cookies)
	emptyTemplates := []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 7, 0, 0, 0, 0, 0, 0, 0, 0}
	if body := requireTransportCode(t, result, 0); !bytes.Equal(body, emptyTemplates) {
		t.Fatalf("unexpected empty templates response: %x", body)
	}
	requireTransportCode(t, directoryRequest(t, transport, session, "PING", nil, result.Result().Cookies()), 0)
}
