// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package mapi

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"ewsgo/internal/core"
)

type meetingUpdateMailbox struct {
	core.Mailbox
	save func(core.Appointment, core.AppointmentDetailsPatch) (core.Appointment, error)
}

func (m meetingUpdateMailbox) UpdateMeetingDetails(_ context.Context, item core.Appointment, patch core.AppointmentDetailsPatch) (core.Appointment, error) {
	return m.save(item, patch)
}

func TestMAPIMeetingUpdateKeepsNativeInvitationScope(t *testing.T) {
	start := time.Date(2027, 4, 9, 14, 0, 0, 0, time.UTC)
	attendee := core.MeetingAttendee{Address: "recipient@example.test", Optional: true}
	item := core.Appointment{
		Identity: core.Object{ID: "appointment", Parent: "calendar", Kind: core.AppointmentItem, Revision: 10},
		UID:      "meeting@example.test", Type: core.AppointmentSingle, Start: start, End: start.Add(time.Hour),
		Subject: "Meeting", Body: "Original description",
		Meeting: &core.AppointmentMeeting{OwnerOrganizer: true, RequestResponse: true, Sequence: 2,
			Participants: []core.MeetingParticipation{{MeetingAttendee: attendee}}},
	}
	base := core.MeetingInvitation{Appointment: item, Attendees: []core.MeetingAttendee{attendee}, RequestResponses: true}
	base.Appointment.Location = "Updated room"
	saves := 0
	box := meetingUpdateMailbox{save: func(current core.Appointment, patch core.AppointmentDetailsPatch) (core.Appointment, error) {
		saves++
		if current.Identity.Revision != 10 || *patch.Location != base.Appointment.Location {
			t.Fatal("native update lost the current revision or the requested change")
		}
		current.Identity.Revision = 7 // An opaque DAV revision may decrease.
		current.Location = *patch.Location
		meeting := *current.Meeting
		meeting.Sequence++
		current.Meeting = &meeting
		return current, nil
	}}
	for _, tc := range []struct {
		name   string
		change func(*core.MeetingInvitation)
		want   error
	}{
		{"changed body", func(r *core.MeetingInvitation) { r.Appointment.Body = "Different description" }, core.ErrUnsupported},
		{"changed recipient", func(r *core.MeetingInvitation) { r.Attendees = nil }, core.ErrInvalidSendRecipients},
		{"changed RSVP", func(r *core.MeetingInvitation) { r.RequestResponses = false }, core.ErrUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := base
			tc.change(&request)
			if attempt, err := stageMAPIMeetingUpdate(box, item, 3, request); attempt != nil || !errors.Is(err, tc.want) {
				t.Fatalf("staging error = %v, want %v", err, tc.want)
			}
		})
	}
	if attempt, err := stageMAPIMeetingUpdate(box, item, 2, base); attempt != nil || !errors.Is(err, core.ErrConflict) {
		t.Fatalf("stale sequence returned %v", err)
	}
	attempt, err := stageMAPIMeetingUpdate(box, item, 3, base)
	if err != nil || saves != 0 {
		t.Fatalf("staging wrote to the calendar or failed: %v", err)
	}
	id, err := attempt(t.Context())
	if err != nil || id != item.Identity.ID || saves != 1 {
		t.Fatalf("native update returned %q, %v after %d saves", id, err, saves)
	}
}

func TestMeetingDeliveryOnlyIdentifiesDirectRecipient(t *testing.T) {
	ns, err := NewNamespace("da39a3ee-5e6b-4b0d-b255-bfef95601890")
	if err != nil {
		t.Fatal(err)
	}
	identity := core.Identity{Name: "attendee@example.test", Scope: core.Scope{Backend: "lab", Account: "attendee"}}
	store := ramStore{allocator: &ramStores{namespace: ns}, scope: identity.Scope}
	for _, tc := range []struct {
		name, sender, recipient, account string
		want                             bool
	}{
		{"direct", "organizer@example.test", identity.Name, "attendee", true},
		{"organizer", identity.Name, identity.Name, "attendee", false},
		{"unmatched recipient", "organizer@example.test", "other@example.test", "attendee", false},
		{"foreign store", "organizer@example.test", identity.Name, "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := identity
			user.Scope.Account = tc.account
			obj := core.Object{
				Properties: core.Properties{
					core.MeetingMessageType: core.Integer(core.MeetingRequestMessage),
					core.FromAddress:        core.Text(tc.sender),
				},
				Recipients: []core.Recipient{{Kind: core.RecipientTo, Address: tc.recipient}},
			}
			values := contentsValues{}
			used := store.projectMeetingDelivery(values, obj, user)
			if !tc.want {
				if len(values) != 0 || used != 0 {
					t.Fatal("projected a receiving identity without direct private-mailbox delivery")
				}
				return
			}
			if used <= 0 || values[fixedContentsProperty(messageToMeTag)] != core.Bool(true) ||
				values[fixedContentsProperty(messageRecipMeTag)] != core.Bool(true) ||
				values[fixedContentsProperty(meetingDeliveryTags[2].receivedBy)] != core.Text("EX") {
				t.Fatal("direct private-mailbox delivery lost the receiving identity")
			}
			if values[calendarSearchNamed(serverProcessed, 0x000b).property] != nil {
				t.Fatal("classified an invitation without native calendar evidence as processed")
			}
		})
	}
}

func TestMeetingSenderSearchKeys(t *testing.T) {
	const organizer = "organizer@example.test"
	const transportSender = "agent@example.test"
	props := core.Properties{
		core.MeetingMessageType: core.Integer(core.MeetingRequestMessage),
		core.FromAddress:        core.Text(organizer),
	}
	checkKey := func(values contentsValues, tag uint32, address string) {
		t.Helper()
		if actual, ok := values[fixedContentsProperty(tag)].(core.Binary); !ok || !bytes.Equal(actual, smtpSearchKey(address)) {
			t.Fatalf("property %08x did not carry the sender search key", tag)
		}
	}
	envelope := contentsValues{}
	projectMeetingProperties(envelope, props)
	checkKey(envelope, representingSearchKeyTag, organizer)
	checkKey(envelope, senderSearchKeyTag, organizer)
	message, err := projectMailContents(core.Object{Kind: core.Message, Properties: props, MIME: []byte(
		"From: Organizer <" + organizer + ">\r\nSender: Agent <" + transportSender + ">\r\n\r\nMeeting")})
	if err != nil {
		t.Fatal(err)
	}
	checkKey(message.values, representingSearchKeyTag, organizer)
	checkKey(message.values, senderSearchKeyTag, transportSender)
	if actual, ok := message.values[fixedContentsProperty(senderEntryTag)].(core.Binary); !ok ||
		!bytes.Equal(actual, smtpOneOffEntry("Agent", transportSender)) {
		t.Fatal("message sender entry ID and search key refer to different identities")
	}
	calendar := mapAppointmentProperties(core.Appointment{Meeting: &core.AppointmentMeeting{
		Organizer: core.MeetingAttendee{Address: organizer, Name: "Organizer"},
	}})
	for _, tag := range []uint32{representingSearchKeyTag, senderSearchKeyTag} {
		if actual, ok := calendar[core.Key{ID: tag >> 16}].(core.Binary); !ok || !bytes.Equal(actual, smtpSearchKey(organizer)) {
			t.Fatalf("appointment property %08x did not carry the organizer search key", tag)
		}
	}
}

func TestMeetingRequestProjectsOrganizerRecipient(t *testing.T) {
	const organizer = "organizer@example.test"
	const attendee = "attendee@example.test"
	object := core.Object{
		Kind: core.Message,
		Properties: core.Properties{
			core.MeetingMessageType:      core.Integer(core.MeetingRequestMessage),
			core.MeetingMessageOrganizer: core.Text(organizer),
			core.FromAddress:             core.Text(organizer),
		},
		Recipients: []core.Recipient{{Kind: core.RecipientTo, Address: attendee}},
		MIME:       []byte("From: " + organizer + "\r\nTo: " + attendee + "\r\n\r\nMeeting"),
	}
	opened, meeting, hasOrganizer := openedRecipientRows(messageRow{object: object})
	if !meeting || !hasOrganizer || len(opened) != 2 || opened[0].Address != organizer || opened[1].Address != attendee ||
		len(object.Recipients) != 1 || object.Recipients[0].Address != attendee {
		t.Fatal("projected recipient list did not preserve organizer, attendee and original email routing")
	}
	projected, err := projectMailContents(object)
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range []uint32{representingNameTags[0], senderNameTags[0]} {
		if projected.values[fixedContentsProperty(tag)] != core.Text(organizer) {
			t.Fatalf("property %08x did not retain a display name for the bare organizer address", tag)
		}
	}
	if len(projected.recipients) != 2 ||
		projected.recipients[0][fixedContentsProperty(0x39fe001f)] != core.Text(organizer) ||
		projected.recipients[0][fixedContentsProperty(0x5ffd0003)] != core.Integer(3) ||
		projected.recipients[1][fixedContentsProperty(0x39fe001f)] != core.Text(attendee) ||
		projected.recipients[1][fixedContentsProperty(0x5ffd0003)] != core.Integer(1) {
		t.Fatal("the synchronized recipient table did not identify the organizer")
	}
	checkOrganizer := func(row contentsValues) {
		t.Helper()
		record, ok := row[fixedContentsProperty(0x0ff90102)].(core.Binary)
		if !ok || !bytes.Equal(record, smtpOneOffEntry(organizer, organizer)) ||
			row[fixedContentsProperty(0x0ffe0003)] != core.Integer(6) ||
			row[fixedContentsProperty(recipientTransmittableNameTag)] != core.Text(organizer) {
			t.Fatal("the synchronized organizer is missing its mail-user record or transmittable name")
		}
	}
	checkOrganizer(projected.recipients[0])
	start := time.Date(2027, time.January, 20, 13, 0, 0, 0, time.UTC)
	calendar, err := calendarAppointmentMessage(core.Appointment{
		Identity: core.Object{ID: core.AppointmentIDPrefix + "test", Parent: "calendar", Kind: core.AppointmentItem},
		Type:     core.AppointmentSingle, Start: start, End: start.Add(30 * time.Minute),
		Participation: core.AppointmentReceived,
		Meeting: &core.AppointmentMeeting{Organizer: core.MeetingAttendee{Address: organizer},
			Participants: []core.MeetingParticipation{{MeetingAttendee: core.MeetingAttendee{Address: attendee}}}},
	}, "calendar")
	if err != nil {
		t.Fatal(err)
	}
	appointment, err := projectCalendarSearchItem(messageRow{special: core.CalendarFolder, object: calendar})
	if err != nil || len(appointment.recipients) != 2 {
		t.Fatalf("the synchronized appointment did not preserve both rows: %v", err)
	}
	checkOrganizer(appointment.recipients[0])
	if appointment.values[fixedContentsProperty(appointmentDisplayToTag)] != core.Text(organizer+"; "+attendee) {
		t.Fatal("the calendar display list did not include the named organizer")
	}
	object.Properties[core.IsDraft] = core.Bool(true)
	if rows, _, organizer := openedRecipientRows(messageRow{object: object}); organizer || len(rows) != 1 {
		t.Fatal("the invitation projection changed a draft's recipients")
	}
}
