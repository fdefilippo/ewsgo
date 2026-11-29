// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"context"
	"errors"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"ewsgo/internal/core"
)

func (s *Session) schedulingAddresses(principal *url.URL, row davRow) []string {
	if s.client.kind != Calendar {
		return nil
	}
	outbox := row.property(calendarNS, "schedule-outbox-URL").href()
	addresses := row.property(calendarNS, "calendar-user-address-set")
	if outbox == "" || addresses == nil {
		return nil
	}
	if _, err := s.client.resolve(principal, outbox); err != nil {
		return nil
	}
	var owners []string
	for _, value := range addresses.Children {
		if value.XMLName == xmlName(davNS, "href") {
			if address := schedulingAddress(value.Text); address != "" {
				owners = append(owners, address)
			}
		}
	}
	return owners
}

func schedulingAddress(value string) string {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "mailto" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return ""
	}
	address, err := url.PathUnescape(u.Opaque)
	if err != nil || !validScheduleMailbox(address) {
		return ""
	}
	return address
}

func validScheduleMailbox(address string) bool {
	if len(address) > 320 || strings.ContainsAny(address, "\r\n\x00") {
		return false
	}
	value, err := mail.ParseAddress(address)
	return err == nil && value.Address == address
}

func mailto(address string) string { return "mailto:" + url.PathEscape(address) }

var encodeCalendarParam = strings.NewReplacer("^", "^^", "\"", "^'")
var decodeCalendarParam = strings.NewReplacer("^^", "^", "^'", "\"", "^n", "\n", "^N", "\n")

func invitationLines(owner string, meeting core.MeetingInvitation) ([]contentLine, error) {
	if !validScheduleMailbox(owner) || len(meeting.Attendees) == 0 || len(meeting.Attendees) > core.MaxAvailabilityMailboxes {
		return nil, core.ErrInvalid
	}
	result := []contentLine{{"ORGANIZER", mailto(owner)}, {"STATUS", "CONFIRMED"}, {"SEQUENCE", "0"}}
	seen := map[string]bool{strings.ToLower(owner): true}
	for _, attendee := range meeting.Attendees {
		key := strings.ToLower(attendee.Address)
		if !validScheduleMailbox(attendee.Address) || seen[key] || len(attendee.Name) > 512 ||
			strings.ContainsAny(attendee.Name, "\r\n\x00") {
			return nil, core.ErrInvalid
		}
		seen[key] = true
		role := "REQ-PARTICIPANT"
		if attendee.Optional {
			role = "OPT-PARTICIPANT"
		}
		rsvp := "FALSE"
		if meeting.RequestResponses {
			rsvp = "TRUE"
		}
		descriptor := "ATTENDEE;ROLE=" + role + ";PARTSTAT=NEEDS-ACTION;RSVP=" + rsvp
		if attendee.Name != "" {
			descriptor += ";CN=\"" + encodeCalendarParam.Replace(attendee.Name) + "\""
		}
		result = append(result, contentLine{descriptor, mailto(attendee.Address)})
	}
	return result, nil
}

func schedulingAccepted(attendee contentLine) bool {
	status := attendee.param("SCHEDULE-STATUS")
	// iMIP's 1.1 confirms transport handoff, 1.2 confirms delivery, and
	// 2.0 confirms successful processing on CalDAV scheduling servers.
	return status == "1.1" || status == "1.2" || status == "2.0"
}

func hasSchedulingAddress(owners []string, address string) bool {
	return address != "" && slices.ContainsFunc(owners, func(owner string) bool {
		return strings.EqualFold(owner, address)
	})
}

func (e calendarEvent) projectMeeting(owners []string) (*core.AppointmentMeeting, core.AppointmentParticipation) {
	organizer := e.property("ORGANIZER")
	address := schedulingAddress(organizer.value)
	if address == "" {
		return nil, core.AppointmentParticipationUnknown
	}
	sequence, _ := strconv.ParseUint(e.text("SEQUENCE"), 10, 31)
	meeting := &core.AppointmentMeeting{
		Organizer:      core.MeetingAttendee{Address: address, Name: decodeCalendarParam.Replace(organizer.param("CN"))},
		OwnerOrganizer: hasSchedulingAddress(owners, address),
		Sequence:       uint32(sequence),
	}
	participation := core.AppointmentParticipationUnknown
	if meeting.OwnerOrganizer {
		participation = core.AppointmentOrganized
	}
	for _, member := range e.properties["ATTENDEE"] {
		address := schedulingAddress(member.value)
		if address == "" {
			continue
		}
		var choice core.MeetingReplyChoice
		switch member.param("PARTSTAT") {
		case "ACCEPTED":
			choice = core.MeetingAccept
		case "DECLINED":
			choice = core.MeetingDecline
		case "TENTATIVE":
			choice = core.MeetingTentative
		}
		meeting.Participants = append(meeting.Participants, core.MeetingParticipation{MeetingAttendee: core.MeetingAttendee{
			Address: address, Name: decodeCalendarParam.Replace(member.param("CN")), Optional: member.param("ROLE") == "OPT-PARTICIPANT",
		}, Reply: choice})
		requested := strings.EqualFold(member.param("RSVP"), "TRUE")
		if meeting.OwnerOrganizer {
			meeting.RequestResponse = meeting.RequestResponse || requested
			meeting.InvitationSent = meeting.InvitationSent || schedulingAccepted(member)
		} else if hasSchedulingAddress(owners, address) {
			participation = core.AppointmentReceived
			meeting.OwnerReply = choice
			meeting.OwnerReplyTime, _ = time.Parse("20060102T150405Z", member.param("X-MS-OLK-RESPTIME"))
			meeting.RequestResponse = requested
			meeting.InvitationSent = true
		}
	}
	return meeting, participation
}

func (e *Events) SendInvitation(ctx context.Context, owner, uid string, meeting core.MeetingInvitation) (core.ID, error) {
	item := meeting.Appointment
	if !hasSchedulingAddress(e.collection.scheduling, owner) || meeting.HTML || !e.collection.CanCreate ||
		item.Type != core.AppointmentSingle || item.AllDay || !item.Start.Before(item.End) {
		return "", core.ErrSendRejected
	}
	fields, err := invitationLines(owner, meeting)
	if err != nil {
		return "", core.ErrSendRejected
	}
	doc, err := newCalendar(uid, item, time.Now())
	if err != nil {
		return "", core.ErrSendRejected
	}
	lines := slices.Concat(doc.lines[:doc.master.last], fields, doc.lines[doc.master.last:])
	id := groupwareID(core.AppointmentIDPrefix, e.folder, uid)
	member := core.GroupwareMember{ID: id, Locator: e.collection.Href + string(id[len(core.AppointmentIDPrefix):]) + ".ics"}
	if _, err := e.session.Put(ctx, e.collection, member.Locator, "", encodeLines(lines)); err != nil {
		e.invalidate()
		if errors.Is(err, core.ErrOutcomeUnknown) {
			return "", err
		}
		return "", core.ErrSendRejected
	}
	e.invalidate()
	saved, series, _, err := e.read(ctx, member)
	if err != nil || series.master.Participation != core.AppointmentOrganized ||
		saved.uid != uid || !allInviteesAccepted(saved.master, meeting.Attendees) {
		return "", core.ErrOutcomeUnknown
	}
	return id, nil
}

func allInviteesAccepted(event calendarEvent, recipients []core.MeetingAttendee) bool {
	attendees := event.properties["ATTENDEE"]
	if len(attendees) != len(recipients) {
		return false
	}
	for _, recipient := range recipients {
		if !slices.ContainsFunc(attendees, func(attendee contentLine) bool {
			return strings.EqualFold(schedulingAddress(attendee.value), recipient.Address) && schedulingAccepted(attendee)
		}) {
			return false
		}
	}
	return true
}

func (e *Events) ownMeeting(ctx context.Context, expected core.Appointment) (core.GroupwareMember, calendarDocument, calendarSeries, string, error) {
	o := expected.Identity
	if o.Parent != e.folder || o.Kind != core.AppointmentItem || o.Revision == 0 ||
		expected.Type != core.AppointmentSingle || expected.AllDay || expected.Cancelled {
		return core.GroupwareMember{}, calendarDocument{}, calendarSeries{}, "", core.ErrUnsupported
	}
	member, err := e.member(ctx, o.ID)
	if err != nil {
		return core.GroupwareMember{}, calendarDocument{}, calendarSeries{}, "", err
	}
	doc, series, etag, err := e.read(ctx, member)
	if err == nil {
		item := series.master
		switch {
		case item.Identity.Revision != o.Revision || item.UID != expected.UID:
			err = core.ErrConflict
		case item.Participation != core.AppointmentOrganized:
			err = core.ErrAccessDenied
		case item.Cancelled || doc.recurring() || !StrongETag(etag) || !localSchedulingEvent(doc.master):
			err = core.ErrUnsupported
		}
	}
	return member, doc, series, etag, err
}

func localSchedulingEvent(event calendarEvent) bool {
	return validSchedulingEvent(event, false)
}

func validSchedulingEvent(event calendarEvent, allowClientOrganizer bool) bool {
	lines := event.properties["ORGANIZER"]
	if len(lines) != 1 || len(event.properties["ATTENDEE"]) == 0 {
		return false
	}
	for _, line := range slices.Concat(lines, event.properties["ATTENDEE"]) {
		if agent := line.param("SCHEDULE-AGENT"); agent != "" && agent != "SERVER" &&
			!(allowClientOrganizer && line.name() == "ORGANIZER" && agent == "CLIENT") {
			return false
		}
		if line.param("SENT-BY") != "" || schedulingAddress(line.value) == "" {
			return false
		}
	}
	return true
}

func (e *Events) UpdateMeeting(ctx context.Context, expected core.Appointment, patch core.AppointmentDetailsPatch) (core.Appointment, error) {
	member, doc, current, etag, err := e.ownMeeting(ctx, expected)
	if err != nil {
		return core.Appointment{}, err
	}
	sequence := current.master.Meeting.Sequence + 1
	if sequence > 1<<31-1 {
		return core.Appointment{}, core.ErrLimit
	}
	next, wanted, err := doc.apply(current, current.master, patch, time.Now(), &sequence)
	if err != nil {
		return core.Appointment{}, err
	}
	if slices.Equal(next.lines, doc.lines) {
		return core.Appointment{}, core.ErrInvalid
	}
	for i := next.master.first + 1; i < next.master.last; i++ {
		if line := next.lines[i]; line.name() == "ATTENDEE" {
			next.lines[i] = line.withParam("SCHEDULE-STATUS", "")
		}
	}
	_, err = e.session.Put(ctx, e.collection, member.Locator, etag, encodeLines(next.lines))
	e.invalidate()
	if err != nil {
		return core.Appointment{}, err
	}
	saved, after, _, err := e.read(ctx, member)
	if err != nil || after.master.Meeting == nil || after.master.Meeting.Sequence != sequence ||
		after.master.Subject != wanted.Subject || after.master.Location != wanted.Location ||
		!after.master.Start.Equal(wanted.Start) || !after.master.End.Equal(wanted.End) ||
		!slices.EqualFunc(current.master.Meeting.Participants, after.master.Meeting.Participants, func(a, b core.MeetingParticipation) bool {
			return a.MeetingAttendee == b.MeetingAttendee
		}) || !allInviteesAccepted(saved.master, meetingRecipients(current.master.Meeting)) {
		return core.Appointment{}, core.ErrOutcomeUnknown
	}
	return after.master, nil
}

func meetingRecipients(meeting *core.AppointmentMeeting) []core.MeetingAttendee {
	recipients := make([]core.MeetingAttendee, 0, len(meeting.Participants))
	for _, attendee := range meeting.Participants {
		recipients = append(recipients, attendee.MeetingAttendee)
	}
	return recipients
}

// StageMeetingReply edits the attendee's stored copy. The DAV server owns
// routing the resulting iTIP reply to the organizer.
func (e *Events) StageMeetingReply(ctx context.Context, owner string, object core.Object, reply core.MeetingReply) (core.SendAttempt, error) {
	if !reply.NotifyOrganizer {
		return nil, core.ErrUnsupported
	}
	save, err := e.prepareMeetingReply(ctx, owner, object, reply.Choice, time.Time{}, true)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (core.ID, error) {
		item, err := save(ctx)
		if err != nil {
			if errors.Is(err, core.ErrOutcomeUnknown) {
				return "", err
			}
			return "", core.ErrSendRejected
		}
		return item.Identity.ID, nil
	}, nil
}

func (e *Events) SaveLocalMeetingReply(ctx context.Context, owner string, object core.Object, choice core.MeetingReplyChoice, respondedAt time.Time) (core.Appointment, error) {
	save, err := e.prepareMeetingReply(ctx, owner, object, choice, respondedAt, false)
	if err != nil {
		return core.Appointment{}, err
	}
	return save(ctx)
}

func (e *Events) prepareMeetingReply(ctx context.Context, owner string, object core.Object, choice core.MeetingReplyChoice, respondedAt time.Time, notify bool) (func(context.Context) (core.Appointment, error), error) {
	if !e.collection.CanUpdate || !hasSchedulingAddress(e.collection.scheduling, owner) ||
		object.Kind != core.AppointmentItem || object.Parent != e.folder || object.Revision == 0 {
		return nil, core.ErrUnsupported
	}
	var status string
	switch choice {
	case core.MeetingAccept:
		status = "ACCEPTED"
	case core.MeetingTentative:
		status = "TENTATIVE"
	case core.MeetingDecline:
		status = "DECLINED"
	default:
		return nil, core.ErrInvalid
	}
	member, err := e.member(ctx, object.ID)
	if err != nil {
		return nil, err
	}
	doc, series, etag, err := e.read(ctx, member)
	if err != nil {
		return nil, err
	}
	current := series.master
	if current.Identity.Revision != object.Revision {
		return nil, core.ErrConflict
	}
	if current.Meeting == nil || current.Participation != core.AppointmentReceived ||
		current.Meeting.OwnerOrganizer || strings.EqualFold(current.Meeting.Organizer.Address, owner) {
		return nil, core.ErrAccessDenied
	}
	if !current.Meeting.RequestResponse || current.AllDay || current.Cancelled || doc.recurring() ||
		!StrongETag(etag) || !validSchedulingEvent(doc.master, true) {
		return nil, core.ErrUnsupported
	}
	organizer := doc.master.property("ORGANIZER")
	deferred := organizer.param("SCHEDULE-AGENT") == "CLIENT" && organizer.param("SCHEDULE-STATUS") == ""
	if current.Meeting.OwnerReply == choice && !deferred {
		if notify {
			return nil, core.ErrConflict
		}
		return func(context.Context) (core.Appointment, error) { return current, nil }, nil
	}
	attendee := -1
	var depth int
	for i := doc.master.first + 1; i < doc.master.last; i++ {
		line := doc.lines[i]
		switch line.name() {
		case "BEGIN":
			depth++
		case "END":
			depth--
		}
		if depth != 0 {
			continue
		}
		switch line.name() {
		case "ATTENDEE":
			if strings.EqualFold(schedulingAddress(line.value), owner) {
				if attendee >= 0 {
					return nil, core.ErrUnsupported
				}
				attendee = i
			}
		case "ORGANIZER":
			line = line.withParam("SCHEDULE-STATUS", "").withParam("SCHEDULE-FORCE-SEND", "")
			if !notify {
				line = line.withParam("SCHEDULE-AGENT", "CLIENT")
			} else if line.param("SCHEDULE-AGENT") == "CLIENT" {
				line = line.withParam("SCHEDULE-AGENT", "SERVER").withParam("SCHEDULE-FORCE-SEND", "REPLY")
			}
			doc.lines[i] = line
		}
	}
	if attendee < 0 {
		return nil, core.ErrAccessDenied
	}
	doc.lines[attendee] = doc.lines[attendee].withParam("PARTSTAT", status)
	if !respondedAt.IsZero() {
		doc.lines[attendee] = doc.lines[attendee].withParam("X-MS-OLK-RESPTIME", respondedAt.UTC().Format("20060102T150405Z"))
	}
	data := encodeLines(doc.lines)
	return func(ctx context.Context) (core.Appointment, error) {
		_, err := e.session.Put(ctx, e.collection, member.Locator, etag, data)
		e.invalidate()
		if err != nil {
			return core.Appointment{}, err
		}
		saved, after, _, err := e.read(ctx, member)
		savedOrganizer := saved.master.property("ORGANIZER")
		if err != nil || after.master.Meeting == nil || after.master.Meeting.OwnerReply != choice ||
			after.master.UID != current.UID || after.master.Meeting.Sequence != current.Meeting.Sequence {
			return core.Appointment{}, core.ErrOutcomeUnknown
		}
		if notify && !schedulingAccepted(savedOrganizer) || !notify &&
			(savedOrganizer.param("SCHEDULE-AGENT") != "CLIENT" || savedOrganizer.param("SCHEDULE-STATUS") != "" ||
				!respondedAt.IsZero() && !after.master.Meeting.OwnerReplyTime.Equal(respondedAt.Truncate(time.Second))) {
			return core.Appointment{}, core.ErrOutcomeUnknown
		}
		return after.master, nil
	}, nil
}

func (e *Events) StageMeetingCancellation(ctx context.Context, expected core.Appointment, details core.MeetingCancellation) (core.SendAttempt, error) {
	// CalDAV DELETE generates its cancellation from the stored calendar
	// resource. It has no field for a separate cancellation comment.
	if !e.collection.CanDelete {
		return nil, core.ErrUnsupported
	}
	member, _, current, etag, err := e.ownMeeting(ctx, expected)
	if err != nil {
		return nil, err
	}
	if details.Body != "" && (details.HTML || details.Body != current.master.Body) {
		return nil, core.ErrUnsupported
	}
	at, err := e.session.resource(e.collection, member.Locator)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (core.ID, error) {
		_, err := e.session.mutation(ctx, http.MethodDelete, at, http.Header{"If-Match": {etag}}, nil,
			http.StatusOK, http.StatusNoContent)
		e.invalidate()
		switch {
		case err == nil:
			return member.ID, nil
		case errors.Is(err, core.ErrConflict), errors.Is(err, core.ErrNotFound), errors.Is(err, core.ErrAccessDenied):
			return "", core.ErrSendRejected
		default:
			return "", core.ErrOutcomeUnknown
		}
	}, nil
}
