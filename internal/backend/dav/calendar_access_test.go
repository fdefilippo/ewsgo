// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"encoding/xml"
	"errors"
	"testing"

	"ewsgo/internal/core"
)

func TestPersonalCalendarGrants(t *testing.T) {
	const owner = `<ace><principal><self/></principal><grant><privilege><all/></privilege></grant></ace>`
	const public = `<ace><principal><all/></principal><grant><privilege><C:read-free-busy/></privilege></grant></ace>`
	const inherited = `<ace><principal><all/></principal><grant><privilege><C:read-free-busy/></privilege></grant><inherited><href>/other/</href></inherited></ace>`
	const other = `<ace><principal><href>/other/</href></principal><grant><privilege><read/></privilege></grant></ace>`
	for _, test := range []struct {
		name, entries string
		wantPublic    bool
		unsupported   bool
	}{
		{name: "private", entries: owner},
		{name: "freebusy", entries: public + owner, wantPublic: true},
		{name: "inherited", entries: owner + inherited, unsupported: true},
		{name: "other principal", entries: owner + other, unsupported: true},
		{name: "missing owner", entries: public, unsupported: true},
		{name: "duplicate", entries: owner + owner, unsupported: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var acl xmlProperty
			if err := xml.Unmarshal([]byte(`<acl xmlns="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">`+test.entries+`</acl>`), &acl); err != nil {
				t.Fatal(err)
			}
			grants, err := personalCalendarGrants(&acl)
			if test.unsupported {
				if !errors.Is(err, core.ErrUnsupported) || len(grants) != 0 {
					t.Fatal("unrepresentable ACL produced grants", err)
				}
				return
			}
			if err != nil || !test.wantPublic && len(grants) != 0 || test.wantPublic &&
				(len(grants) != 1 || grants[0].Kind != core.AccessPublic || grants[0].Rights != core.AccessFreeBusySimple) {
				t.Fatal("unexpected projection", err)
			}
		})
	}
}
