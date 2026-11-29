// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"strings"
	"testing"
	"time"

	"ewsgo/internal/core"
)

func TestMeetingMessageProperties(t *testing.T) {
	const organizer, attendee = "organizer@example.test", "attendee@example.test"
	calendar := func(method, status string) string {
		return strings.Join([]string{
			"BEGIN:VCALENDAR", "VERSION:2.0", "METHOD:" + method, "BEGIN:VEVENT",
			"UID:lab-uid", "SEQUENCE:2", "DTSTART:20270401T140000Z", "DTEND:20270401T143000Z",
			"ORGANIZER:mailto:" + organizer, "ATTENDEE;PARTSTAT=" + status + ";RSVP=TRUE:mailto:" + attendee,
			"LOCATION:Lab", "END:VEVENT", "END:VCALENDAR", "",
		}, "\r\n")
	}
	for _, tc := range []struct {
		name, method, sender, recipient, body string
		want                                  core.MeetingMessageKind
	}{
		{"request", "request", organizer, attendee, calendar("REQUEST", "NEEDS-ACTION"), core.MeetingRequestMessage},
		{"cancel", "CANCEL", organizer, attendee, calendar("CANCEL", "NEEDS-ACTION"), core.MeetingCancellationMessage},
		{"accepted", "REPLY", attendee, organizer, calendar("REPLY", "ACCEPTED"), core.MeetingAcceptedMessage},
		{"tentative", "REPLY", attendee, organizer, calendar("REPLY", "TENTATIVE"), core.MeetingTentativeMessage},
		{"declined", "REPLY", attendee, organizer, calendar("REPLY", "DECLINED"), core.MeetingDeclinedMessage},
		{"mime method mismatch", "CANCEL", organizer, attendee, calendar("REQUEST", "NEEDS-ACTION"), 0},
		{"duplicate method", "REQUEST", organizer, attendee, strings.Replace(calendar("REQUEST", "NEEDS-ACTION"),
			"METHOD:REQUEST\r\n", "METHOD:CANCEL\r\nMETHOD:REQUEST\r\n", 1), 0},
		{"published appointment", "PUBLISH", organizer, attendee, calendar("PUBLISH", "NEEDS-ACTION"), 0},
		{"different organizer", "REQUEST", "other@example.test", attendee, calendar("REQUEST", "NEEDS-ACTION"), 0},
		{"different attendee", "REQUEST", organizer, "other@example.test", calendar("REQUEST", "NEEDS-ACTION"), 0},
		{"different respondent", "REPLY", "other@example.test", organizer, calendar("REPLY", "ACCEPTED"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := MeetingMessageProperties([]byte(tc.body), tc.method, tc.sender, tc.recipient)
			if tc.want == 0 {
				if len(got) != 0 {
					t.Fatal("unrelated iCalendar was classified as a scheduling message")
				}
				return
			}
			start := time.Date(2027, 4, 1, 14, 0, 0, 0, time.UTC)
			if got[core.MeetingMessageType] != core.Integer(tc.want) ||
				got[core.MeetingMessageUID] != core.Text("lab-uid") ||
				got[core.MeetingMessageSequence] != core.Integer(2) ||
				got[core.MeetingMessageStart] != core.Timestamp(start) ||
				got[core.MeetingCalendarProcessed] != nil {
				t.Fatal("lost calendar properties or claimed processing without native evidence")
			}
			if tc.want == core.MeetingRequestMessage && got[core.MeetingResponseRequested] != core.Bool(true) {
				t.Fatal("lost the attendee's RSVP")
			}
			if tc.want == core.MeetingRequestMessage && (got[core.CalendarAvailability] != core.Integer(core.AvailabilityTentative) ||
				got[core.CalendarIntendedAvailability] != core.Integer(core.AvailabilityBusy)) {
				t.Fatal("meeting request lost its tentative and intended availability")
			}
			if got[core.OwnerAppointmentID] != nil {
				t.Fatal("an absent native owner appointment ID must stay absent")
			}
			withOwnerID := strings.Replace(tc.body, "UID:lab-uid\r\n", "UID:lab-uid\r\nX-MICROSOFT-CDO-OWNERAPPTID:4294967294\r\n", 1)
			got = MeetingMessageProperties([]byte(withOwnerID), tc.method, tc.sender, tc.recipient)
			if got[core.OwnerAppointmentID] != core.Integer(-2) {
				t.Fatal("native owner appointment ID did not retain its 32-bit value")
			}
		})
	}
}

func TestReceivedCalendarAvailability(t *testing.T) {
	const body = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:test\r\n" +
		"DTSTART:20270401T140000Z\r\nDTEND:20270401T143000Z\r\nORGANIZER:mailto:organizer@example.test\r\n" +
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:attendee@example.test\r\nTRANSP:TRANSPARENT\r\nCLASS:PRIVATE\r\n" +
		"X-MICROSOFT-CDO-INTENDEDSTATUS:OOF\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	for _, tc := range []struct {
		status            string
		intendedStatus    string
		current, intended core.AvailabilityState
	}{
		{"NEEDS-ACTION", "OOF", core.AvailabilityTentative, core.AvailabilityOutOfOffice},
		{"TENTATIVE", "OOF", core.AvailabilityTentative, core.AvailabilityOutOfOffice},
		{"ACCEPTED", "OOF", core.AvailabilityFree, core.AvailabilityOutOfOffice},
		{"DECLINED", "OOF", core.AvailabilityFree, core.AvailabilityOutOfOffice},
		{"NEEDS-ACTION", "FREE", core.AvailabilityFree, core.AvailabilityFree},
		{"TENTATIVE", "FREE", core.AvailabilityFree, core.AvailabilityFree},
	} {
		t.Run(tc.status+"/"+tc.intendedStatus, func(t *testing.T) {
			data := strings.NewReplacer("NEEDS-ACTION", tc.status, "INTENDEDSTATUS:OOF", "INTENDEDSTATUS:"+tc.intendedStatus).Replace(body)
			doc, err := parseCalendar([]byte(data))
			if err != nil {
				t.Fatal(err)
			}
			doc.owners = []string{"attendee@example.test"}
			item, _, _, err := doc.projectEvent(doc.master, core.Object{})
			if err != nil || item.Participation != core.AppointmentReceived {
				t.Fatalf("could not read the attendee's appointment: %v", err)
			}
			if props := item.Identity.Properties; props[core.CalendarAvailability] != core.Integer(tc.current) ||
				props[core.CalendarIntendedAvailability] != core.Integer(tc.intended) ||
				props[core.CalendarSensitivity] != core.Integer(2) {
				t.Fatal("did not preserve availability and sensitivity")
			}
		})
	}
}
