// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package mapi

import (
	"testing"
	"time"

	"ewsgo/internal/core"
)

func TestMeetingProjectionDistinguishesCalendarBodyFromFile(t *testing.T) {
	for _, tc := range []struct {
		name, headers string
		kind          core.MeetingMessageKind
		want          int
	}{
		{"scheduling body", "", core.MeetingRequestMessage, 0},
		{"ordinary calendar", "", 0, 1},
		{"explicit file", "Content-Disposition: attachment; filename=meeting.ics\r\n", core.MeetingRequestMessage, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "Subject: test\r\nContent-Type: multipart/alternative; boundary=test\r\n\r\n" +
				"--test\r\nContent-Type: text/plain\r\n\r\nMessage body\r\n" +
				"--test\r\nContent-Type: text/calendar; method=REQUEST\r\n" + tc.headers +
				"\r\nBEGIN:VCALENDAR\r\nMETHOD:REQUEST\r\nEND:VCALENDAR\r\n--test--\r\n"
			object := core.Object{Kind: core.Message, MIME: []byte(raw), Properties: core.Properties{core.MeetingMessageType: core.Integer(tc.kind)}}
			projected, err := projectMailContents(object)
			if err != nil || len(projected.attachments) != tc.want ||
				projected.values[fixedContentsProperty(0x1000001f)] != core.Text("Message body") {
				t.Fatalf("attachment count=%d, error=%v", len(projected.attachments), err)
			}
		})
	}
}

func TestMeetingAttachmentCopyRequiresMatchingProcessedRequest(t *testing.T) {
	start := time.Date(2027, 1, 20, 13, 0, 0, 0, time.UTC)
	end := start.Add(30 * time.Minute)
	from := core.Text("organizer@example.test")
	invite := core.Properties{
		core.MeetingMessageType: core.Integer(core.MeetingRequestMessage), core.MeetingCalendarProcessed: core.Bool(true),
		core.MeetingMessageUID: core.Text("test-uid"), core.FromAddress: from, core.MeetingMessageSequence: core.Integer(0),
		core.MeetingMessageStart: core.Timestamp(start), core.MeetingMessageEnd: core.Timestamp(end),
	}
	appointment := core.Properties{
		appointmentStateFlags: core.Integer(3), core.HasAttachments: core.Bool(false),
		appointmentCleanID: appointmentGlobalIdentity("test-uid"), {ID: 0x5d02}: from,
		appointmentStartWhole: core.Timestamp(start.In(time.FixedZone("alternate", 3600))),
		appointmentEndWhole:   core.Timestamp(end), appointmentSequence: core.Integer(0),
	}
	if !matchesAppointmentForAttachmentCopy(invite, appointment) {
		t.Fatal("same native processed request should match")
	}
	for _, key := range []core.Key{appointmentCleanID, appointmentSequence, appointmentStateFlags, core.HasAttachments, {ID: 0x5d02}} {
		value := appointment[key]
		delete(appointment, key)
		if matchesAppointmentForAttachmentCopy(invite, appointment) {
			t.Fatal("match admitted missing target metadata")
		}
		appointment[key] = value
	}
	invite[core.MeetingCalendarProcessed] = core.Bool(false)
	if matchesAppointmentForAttachmentCopy(invite, appointment) {
		t.Fatal("unprocessed request matched")
	}
}
