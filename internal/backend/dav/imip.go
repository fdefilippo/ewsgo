// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"strconv"
	"strings"

	"ewsgo/internal/core"
)

// MeetingMessageProperties classifies a directly addressed iMIP message.
// The MIME method, sender and recipient are supplied by the mail backend.
// Classification does not establish that the server processed the invitation.
func MeetingMessageProperties(data []byte, method, sender, recipient string) core.Properties {
	if !validScheduleMailbox(sender) || !validScheduleMailbox(recipient) || strings.EqualFold(sender, recipient) {
		return nil
	}
	doc, err := parseCalendar(data)
	if err != nil || doc.method == "" || !strings.EqualFold(doc.method, method) || len(doc.detached) != 0 {
		return nil
	}
	event := doc.master
	if !localSchedulingEvent(event) {
		return nil
	}
	organizer := schedulingAddress(event.text("ORGANIZER"))
	attendees := event.properties["ATTENDEE"]
	var kind core.MeetingMessageKind
	var rsvp bool
	switch strings.ToUpper(method) {
	case "REQUEST", "CANCEL":
		if !strings.EqualFold(organizer, sender) {
			return nil
		}
		found := false
		for _, attendee := range attendees {
			if strings.EqualFold(schedulingAddress(attendee.value), recipient) {
				if found {
					return nil
				}
				found = true
				rsvp = strings.EqualFold(attendee.param("RSVP"), "TRUE")
			}
		}
		if !found {
			return nil
		}
		kind = core.MeetingRequestMessage
		if strings.EqualFold(method, "CANCEL") {
			kind = core.MeetingCancellationMessage
		}
	case "REPLY":
		if !strings.EqualFold(organizer, recipient) || len(attendees) != 1 ||
			!strings.EqualFold(schedulingAddress(attendees[0].value), sender) {
			return nil
		}
		switch strings.ToUpper(attendees[0].param("PARTSTAT")) {
		case "ACCEPTED":
			kind = core.MeetingAcceptedMessage
		case "TENTATIVE":
			kind = core.MeetingTentativeMessage
		case "DECLINED":
			kind = core.MeetingDeclinedMessage
		default:
			return nil
		}
	default:
		return nil
	}
	if len(event.properties["SEQUENCE"]) > 1 {
		return nil
	}
	var sequence uint64
	if raw := event.text("SEQUENCE"); raw != "" {
		sequence, err = strconv.ParseUint(raw, 10, 31)
		if err != nil {
			return nil
		}
	}
	properties := core.Properties{
		core.MeetingMessageType:     core.Integer(kind),
		core.MeetingMessageUID:      core.Text(doc.uid),
		core.MeetingMessageSequence: core.Integer(sequence),
	}
	if ownerID, ok := event.ownerAppointmentID(); ok {
		properties[core.OwnerAppointmentID] = ownerID
	}
	start, end, err := event.dates()
	if err != nil && kind == core.MeetingRequestMessage {
		return nil
	}
	if err == nil {
		properties[core.MeetingMessageStart] = core.Timestamp(start.instant)
		properties[core.MeetingMessageEnd] = core.Timestamp(end.instant)
		properties[core.MeetingMessageAllDay] = core.Bool(start.date)
	}
	if location := readText(event.text("LOCATION")); len(location) <= 4096 {
		properties[core.MeetingMessageLocation] = core.Text(location)
	}
	if kind == core.MeetingRequestMessage {
		properties[core.MeetingMessageOrganizer] = core.Text(organizer)
		properties[core.MeetingResponseRequested] = core.Bool(rsvp)
		intended := event.intendedAvailability(event.availability())
		properties[core.CalendarAvailability] = core.Integer(tentativeAvailability(intended))
		properties[core.CalendarIntendedAvailability] = core.Integer(intended)
	}
	return properties
}
