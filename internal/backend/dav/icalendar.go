// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"ewsgo/internal/core"
)

type calendarDocument struct {
	lines        []contentLine
	uid          string
	method       string
	master       calendarEvent
	detached     []calendarEvent
	lastModified time.Time
	owners       []string
	canUpdate    bool
}

type calendarEvent struct {
	first, last int // First and last index, inclusive.
	properties  map[string][]contentLine
}

func parseCalendar(body []byte) (calendarDocument, error) {
	lines, err := decodeLines(body)
	if err != nil {
		return calendarDocument{}, err
	}
	var doc calendarDocument
	var stack []string
	var event calendarEvent
	var version bool
	for i, line := range lines {
		name := strings.ToUpper(line.descriptor)
		switch name {
		case "BEGIN":
			component := strings.ToUpper(line.value)
			if len(stack) == 0 && (i != 0 || component != "VCALENDAR") || len(stack) >= 16 {
				return calendarDocument{}, core.ErrInvalid
			}
			stack = append(stack, component)
			if len(stack) == 2 && component == "VEVENT" {
				event = calendarEvent{first: i, properties: make(map[string][]contentLine)}
			}
		case "END":
			if len(stack) == 0 || !strings.EqualFold(line.value, stack[len(stack)-1]) {
				return calendarDocument{}, core.ErrInvalid
			}
			if len(stack) == 2 && stack[1] == "VEVENT" {
				event.last = i
				uid := readText(event.text("UID"))
				if uid == "" || len(uid) > 1024 || len(event.properties["UID"]) != 1 ||
					len(event.properties["RECURRENCE-ID"]) > 1 || doc.uid != "" && uid != doc.uid {
					return calendarDocument{}, core.ErrInvalid
				}
				doc.uid = uid
				if len(event.properties["RECURRENCE-ID"]) == 0 {
					if doc.master.properties != nil {
						return calendarDocument{}, core.ErrInvalid
					}
					doc.master = event
				} else {
					doc.detached = append(doc.detached, event)
				}
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 && i != len(lines)-1 {
				return calendarDocument{}, core.ErrInvalid
			}
		default:
			switch {
			case len(stack) == 1 && name == "VERSION":
				version = line.value == "2.0"
			case len(stack) == 1 && line.name() == "METHOD":
				if doc.method != "" || line.value == "" {
					return calendarDocument{}, core.ErrInvalid
				}
				doc.method = line.value
			case len(stack) == 2 && stack[1] == "VEVENT":
				property := line.name()
				event.properties[property] = append(event.properties[property], line)
			}
		}
	}
	if len(stack) != 0 || !version {
		return calendarDocument{}, core.ErrInvalid
	}
	if doc.uid == "" {
		return calendarDocument{}, core.ErrUnsupported
	}
	// iTIP can deliver a detached occurrence by itself. It requires the
	// scheduling path before it can be exposed as an editable series.
	if doc.master.properties == nil {
		return calendarDocument{}, core.ErrUnsupported
	}
	doc.lines = lines
	return doc, nil
}

func (e calendarEvent) property(name string) contentLine {
	if lines := e.properties[name]; len(lines) != 0 {
		return lines[0]
	}
	return contentLine{}
}

func (e calendarEvent) text(name string) string {
	return e.property(name).value
}

func (e calendarEvent) dates() (calendarTime, calendarTime, error) {
	if len(e.properties["DTSTART"]) != 1 || len(e.properties["DTEND"]) > 1 || len(e.properties["DURATION"]) > 1 ||
		e.text("DTEND") != "" && e.text("DURATION") != "" {
		return calendarTime{}, calendarTime{}, core.ErrInvalid
	}
	start, err := parseCalendarTime(e.property("DTSTART"))
	if err != nil {
		return calendarTime{}, calendarTime{}, err
	}
	end := start
	switch {
	case e.text("DTEND") != "":
		end, err = parseCalendarTime(e.property("DTEND"))
	case e.text("DURATION") != "":
		end.instant, err = calendarDuration(start, e.text("DURATION"))
	case start.date:
		end.instant = start.instant.AddDate(0, 0, 1)
	}
	if err != nil {
		return calendarTime{}, calendarTime{}, err
	}
	if end.date != start.date || end.instant.Before(start.instant) || start.date && end.instant.Equal(start.instant) {
		return calendarTime{}, calendarTime{}, core.ErrInvalid
	}
	return start, end, nil
}

func (e calendarEvent) meeting() bool {
	return len(e.properties["ORGANIZER"]) != 0 || len(e.properties["ATTENDEE"]) != 0
}

func (e calendarEvent) cancelled() bool {
	return strings.EqualFold(e.text("STATUS"), "CANCELLED")
}

func (e calendarEvent) ownerAppointmentID() (core.Integer, bool) {
	const name = "X-MICROSOFT-CDO-OWNERAPPTID"
	if len(e.properties[name]) != 1 {
		return 0, false
	}
	raw := e.text(name)
	if signed, err := strconv.ParseInt(raw, 10, 32); err == nil {
		return core.Integer(signed), true
	}
	unsigned, err := strconv.ParseUint(raw, 10, 32)
	return core.Integer(int32(unsigned)), err == nil
}

func (d calendarDocument) projectEvent(e calendarEvent, identity core.Object) (core.Appointment, calendarTime, calendarTime, error) {
	start, end, err := e.dates()
	if err != nil {
		return core.Appointment{}, calendarTime{}, calendarTime{}, err
	}
	participation := core.AppointmentPersonal
	var meeting *core.AppointmentMeeting
	if e.meeting() {
		meeting, participation = e.projectMeeting(d.owners)
		if participation == core.AppointmentReceived && meeting != nil {
			meeting.CanSaveOwnerReply = d.canUpdate && meeting.RequestResponse && !start.date && !e.cancelled() &&
				!d.recurring() && validSchedulingEvent(e, true)
		}
	}
	item := core.Appointment{
		Identity: identity, UID: d.uid, Subject: readText(e.text("SUMMARY")), Location: readText(e.text("LOCATION")),
		Body: readText(e.text("DESCRIPTION")), Start: start.instant, End: end.instant, AllDay: start.date,
		Cancelled: e.cancelled(), Participation: participation, Meeting: meeting,
	}
	if !start.date {
		item.StartZone = calendarZone(start)
		item.EndZone = calendarZone(end)
	}
	item.Identity.Properties = cloneCalendarProperties(item.Identity.Properties)
	if ownerID, ok := e.ownerAppointmentID(); ok {
		item.Identity.Properties[core.OwnerAppointmentID] = ownerID
	}
	// CalDAV events have no per-item unread state. Expose them as read
	// when MAPI presents them in a contents table.
	item.Identity.Properties[core.IsRead] = core.Bool(true)
	item.Identity.Properties[core.HasAttachments] = core.Bool(len(e.properties["ATTACH"]) != 0)
	if sensitivity, ok := e.sensitivity(); ok {
		item.Identity.Properties[core.CalendarSensitivity] = sensitivity
	}
	availability := e.availability()
	if participation == core.AppointmentReceived && meeting != nil && !item.Cancelled {
		intended := e.intendedAvailability(availability)
		item.Identity.Properties[core.CalendarIntendedAvailability] = core.Integer(intended)
		switch meeting.OwnerReply {
		case 0, core.MeetingTentative:
			availability = tentativeAvailability(intended)
		case core.MeetingDecline:
			availability = core.AvailabilityFree
		}
	}
	item.Identity.Properties[core.CalendarAvailability] = core.Integer(availability)
	modified := d.modifiedTime(e)
	if !modified.IsZero() {
		item.Identity.Properties[core.LastModifiedAt] = core.Timestamp(modified)
	}
	return item, start, end, nil
}

func tentativeAvailability(intended core.AvailabilityState) core.AvailabilityState {
	if intended == core.AvailabilityFree {
		return core.AvailabilityFree
	}
	return core.AvailabilityTentative
}

func (e calendarEvent) sensitivity() (core.Integer, bool) {
	switch strings.ToUpper(e.text("CLASS")) {
	case "", "PUBLIC":
		return 0, true
	case "X-PERSONAL":
		return 1, true
	case "PRIVATE":
		return 2, true
	case "CONFIDENTIAL":
		return 3, true
	default:
		return 0, false
	}
}

func (e calendarEvent) availability() core.AvailabilityState {
	if status, ok := e.microsoftAvailability("X-MICROSOFT-CDO-BUSYSTATUS", "X-MICROSOFT-MSNCALENDAR-BUSYSTATUS"); ok {
		return status
	}
	switch strings.ToUpper(e.text("TRANSP")) {
	case "TRANSPARENT":
		return core.AvailabilityFree
	case "OPAQUE":
		return core.AvailabilityBusy
	}
	switch strings.ToUpper(e.text("STATUS")) {
	case "CANCELLED":
		return core.AvailabilityFree
	case "TENTATIVE":
		return core.AvailabilityTentative
	default:
		return core.AvailabilityBusy // iCalendar defaults to opaque.
	}
}

func (e calendarEvent) intendedAvailability(fallback core.AvailabilityState) core.AvailabilityState {
	if intended, ok := e.microsoftAvailability("X-MICROSOFT-CDO-INTENDEDSTATUS", "X-MICROSOFT-MSNCALENDAR-INTENDEDSTATUS"); ok {
		return intended
	}
	return fallback
}

func (e calendarEvent) microsoftAvailability(names ...string) (core.AvailabilityState, bool) {
	for _, name := range names {
		switch strings.ToUpper(e.text(name)) {
		case "FREE":
			return core.AvailabilityFree, true
		case "TENTATIVE":
			return core.AvailabilityTentative, true
		case "BUSY":
			return core.AvailabilityBusy, true
		case "OOF":
			return core.AvailabilityOutOfOffice, true
		}
	}
	return core.AvailabilityNoData, false
}

func (d calendarDocument) modifiedTime(e calendarEvent) time.Time {
	if modified, err := time.Parse(calendarUTC, e.text("LAST-MODIFIED")); err == nil {
		return modified
	}
	if !d.lastModified.IsZero() {
		return d.lastModified
	}
	// RFC 5545 makes DTSTAMP a modification date on stored components
	// without METHOD. In a scheduling message it dates the representation.
	if d.method == "" {
		modified, _ := time.Parse(calendarUTC, e.text("DTSTAMP"))
		return modified
	}
	return time.Time{}
}

func cloneCalendarProperties(src core.Properties) core.Properties {
	dst := make(core.Properties, len(src)+1)
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func (d calendarDocument) recurring() bool {
	return len(d.detached) != 0 || len(d.master.properties["RRULE"])+len(d.master.properties["RDATE"])+len(d.master.properties["EXDATE"]) != 0
}

type calendarSeries struct {
	master     core.Appointment
	start, end calendarTime
	excluded   map[time.Time]bool
	exceptions map[time.Time]calendarEvent
}

func (d calendarDocument) series(identity core.Object) (calendarSeries, error) {
	master, start, end, err := d.projectEvent(d.master, identity)
	if err != nil {
		return calendarSeries{}, err
	}
	s := calendarSeries{master: master, start: start, end: end}
	if !d.recurring() {
		return s, nil
	}
	s.master.Type, s.master.SeriesID = core.AppointmentMaster, identity.ID
	if !start.date {
		s.master.TimeZone = start.zone.String()
	}
	if len(d.master.properties["RRULE"]) != 1 || len(d.master.properties["RDATE"])+len(d.master.properties["EXRULE"]) != 0 {
		return s, nil
	}
	s.master.Recurrence, err = parseCalendarRule(d.master.text("RRULE"), start)
	if err != nil {
		if err == core.ErrUnsupported {
			return s, nil
		}
		return calendarSeries{}, err
	}
	s.excluded = make(map[time.Time]bool)
	for _, ex := range d.master.properties["EXDATE"] {
		for raw := range strings.SplitSeq(ex.value, ",") {
			at, err := parseCalendarTime(contentLine{ex.descriptor, raw})
			if err != nil || at.date != start.date {
				return calendarSeries{}, core.ErrInvalid
			}
			s.excluded[at.instant] = true
		}
	}
	s.exceptions = make(map[time.Time]calendarEvent)
	for _, event := range d.detached {
		rid := event.property("RECURRENCE-ID")
		if rid.param("RANGE") != "" {
			s.master.Recurrence = nil
			return s, nil
		}
		at, err := parseCalendarTime(rid)
		if err != nil || at.date != start.date || s.exceptions[at.instant].properties != nil {
			return calendarSeries{}, core.ErrInvalid
		}
		s.exceptions[at.instant] = event
	}
	s.master.SeriesSchedule = d.schedule(s)
	return s, nil
}

func (d calendarDocument) schedule(s calendarSeries) *core.AppointmentSeriesSchedule {
	if !s.start.date && (s.start.zone.String() != s.end.zone.String() || s.master.StartZone == nil || s.master.EndZone == nil ||
		*s.master.StartZone != *s.master.EndZone) {
		return nil
	}
	loc := s.start.zone
	result := &core.AppointmentSeriesSchedule{
		WallStart: calendarWall(s.start.instant, loc), WallEnd: calendarWall(s.end.instant, loc),
	}
	for anchor := range s.excluded {
		if s.exceptions[anchor].properties == nil {
			result.SkippedDates = append(result.SkippedDates, calendarWall(anchor, loc).Truncate(24*time.Hour))
		}
	}
	for anchor, event := range s.exceptions {
		wall := calendarWall(anchor, loc)
		if event.cancelled() {
			result.SkippedDates = append(result.SkippedDates, wall.Truncate(24*time.Hour))
			continue
		}
		exception, _, _, err := d.projectEvent(event, s.master.Identity)
		if err != nil || exception.AllDay != s.master.AllDay || exception.Body != s.master.Body ||
			event.meeting() || d.master.meeting() || containsCalendarAlarm(d.lines[event.first:event.last+1]) ||
			containsCalendarAlarm(d.lines[d.master.first:d.master.last+1]) {
			return nil
		}
		result.Exceptions = append(result.Exceptions, core.AppointmentSeriesException{
			WallStart: calendarWall(exception.Start, loc), WallEnd: calendarWall(exception.End, loc), WallOriginalStart: wall,
			Subject: exception.Subject, Location: exception.Location,
		})
	}
	slices.SortFunc(result.SkippedDates, time.Time.Compare)
	slices.SortFunc(result.Exceptions, func(a, b core.AppointmentSeriesException) int {
		return a.WallOriginalStart.Compare(b.WallOriginalStart)
	})
	return result
}

func containsCalendarAlarm(lines []contentLine) bool {
	for _, line := range lines {
		if strings.EqualFold(line.descriptor, "BEGIN") && strings.EqualFold(line.value, "VALARM") {
			return true
		}
	}
	return false
}

func appointmentOccurrenceID(id core.ID, anchor time.Time, allDay bool) core.ID {
	format := calendarUTC
	if allDay {
		format = calendarDate
	}
	return id + core.ID("@"+anchor.UTC().Format(format))
}

func (d calendarDocument) occurrence(s calendarSeries, anchor time.Time) (core.Appointment, error) {
	exception, detached := s.exceptions[anchor]
	item := s.master
	switch {
	case detached:
		if exception.cancelled() {
			return core.Appointment{}, core.ErrNotFound
		}
		changed, _, _, err := d.projectEvent(exception, item.Identity)
		if err != nil {
			return core.Appointment{}, err
		}
		item = changed
		item.Type = core.AppointmentException
	case s.excluded[anchor]:
		return core.Appointment{}, core.ErrNotFound
	default:
		item.Type = core.AppointmentOccurrence
		item.Start = anchor
		if duration := d.master.text("DURATION"); duration != "" {
			start := s.start
			start.instant = anchor
			var err error
			item.End, err = calendarDuration(start, duration)
			if err != nil {
				return core.Appointment{}, err
			}
		} else {
			item.End = anchor.Add(s.end.instant.Sub(s.start.instant))
		}
	}
	item.SeriesID = s.master.Identity.ID
	item.OriginalStart = anchor
	item.Recurrence, item.SeriesSchedule = nil, nil
	item.Identity.ID = appointmentOccurrenceID(item.SeriesID, anchor, item.AllDay)
	return item, nil
}
