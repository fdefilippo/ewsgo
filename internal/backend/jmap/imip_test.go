// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package jmap

import "testing"

func TestOnlySchedulingBodyRequiresMatchingInlinePart(t *testing.T) {
	calendar := schedulingPart{Type: "text/calendar", PartID: "2", BlobID: "calendar-blob"}
	plain := schedulingPart{Type: "text/plain", PartID: "1", BlobID: "plain-blob"}
	file := schedulingPart{Type: "text/plain", PartID: "3", BlobID: "file-blob", Disposition: "attachment"}
	named := calendar
	named.Name = "meeting.ics"
	disposition := calendar
	disposition.Disposition = "attachment"
	unmatched := calendar
	unmatched.PartID = "4"
	alternative := func(parts ...schedulingPart) schedulingPart {
		return schedulingPart{Type: "multipart/alternative", SubParts: parts}
	}
	for _, tt := range []struct {
		name string
		root schedulingPart
		part schedulingPart
		want bool
	}{
		{"top-level scheduling body", calendar, calendar, true},
		{"plain-text alternative", alternative(plain, calendar), calendar, true},
		{"explicit file disposition", alternative(plain, disposition), disposition, false},
		{"named file in structure", alternative(plain, named), calendar, false},
		{"other file in structure", alternative(plain, calendar, file), calendar, false},
		{"indeterminate layout", schedulingPart{Type: "multipart/mixed", SubParts: []schedulingPart{plain, calendar}}, calendar, false},
		{"mismatched part identity", alternative(plain, unmatched), calendar, false},
		{"duplicate part identity", alternative(calendar, calendar), calendar, false},
		{"missing body structure", schedulingPart{}, calendar, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := onlySchedulingBody(tt.root, tt.part); got != tt.want {
				t.Fatalf("onlySchedulingBody() = %t, want %t", got, tt.want)
			}
		})
	}
}
