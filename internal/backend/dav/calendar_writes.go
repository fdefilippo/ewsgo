// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"ewsgo/internal/core"
)

func newCalendar(uid string, item core.Appointment, now time.Time) (calendarDocument, error) {
	if uid == "" || len(uid) > 1024 || strings.ContainsAny(uid, "\r\n\x00") ||
		!validCalendarBounds(item.Start, item.End, item.AllDay) {
		return calendarDocument{}, core.ErrInvalid
	}
	if item.Cancelled || item.Meeting != nil || item.Type == core.AppointmentException || item.Type == core.AppointmentOccurrence ||
		item.SeriesSchedule != nil && (len(item.SeriesSchedule.Exceptions) != 0 || len(item.SeriesSchedule.SkippedDates) != 0) {
		return calendarDocument{}, core.ErrUnsupported
	}
	loc := time.UTC
	if item.TimeZone != "" && item.TimeZone != "UTC" {
		if item.AllDay || item.TimeZone == "Local" {
			return calendarDocument{}, core.ErrUnsupported
		}
		var err error
		loc, err = time.LoadLocation(item.TimeZone)
		if err != nil {
			return calendarDocument{}, core.ErrUnsupported
		}
	}
	start, end := calendarTime{item.Start.UTC(), loc, item.AllDay}, calendarTime{item.End.UTC(), loc, item.AllDay}
	startLine, endLine, err := calendarDateProperties(start, end, start.instant, end.instant)
	if err != nil {
		return calendarDocument{}, err
	}
	zone, err := calendarTimezoneLines(start)
	if err != nil {
		return calendarDocument{}, err
	}
	lines := []contentLine{{"BEGIN", "VCALENDAR"}, {"VERSION", "2.0"}, {"PRODID", "-//Defilippo srls//EWSGo//EN"}}
	lines = append(lines, zone...)
	stamp := now.UTC().Format(calendarUTC)
	lines = append(lines, contentLine{"BEGIN", "VEVENT"}, contentLine{"UID", textEscapes.Replace(uid)},
		contentLine{"DTSTAMP", stamp}, contentLine{"LAST-MODIFIED", stamp}, startLine, endLine)
	for _, field := range []contentLine{{"SUMMARY", item.Subject}, {"LOCATION", item.Location}, {"DESCRIPTION", item.Body}} {
		if field.value != "" {
			lines = append(lines, contentLine{field.descriptor, textEscapes.Replace(field.value)})
		}
	}
	if item.Recurrence != nil {
		rule, err := formatCalendarRule(*item.Recurrence, start)
		if err != nil {
			return calendarDocument{}, err
		}
		lines = append(lines, rule)
	}
	lines = append(lines, contentLine{"END", "VEVENT"}, contentLine{"END", "VCALENDAR"})
	return parseCalendar(encodeLines(lines))
}

func validCalendarBounds(start, end time.Time, date bool) bool {
	if start.IsZero() || end.IsZero() || start.UTC().Year() < 1 || end.UTC().Year() > 9999 ||
		start.Nanosecond() != 0 || end.Nanosecond() != 0 || end.Before(start) {
		return false
	}
	return !date || end.After(start) && start.Equal(start.UTC().Truncate(24*time.Hour)) && end.Equal(end.UTC().Truncate(24*time.Hour))
}

func calendarDateProperties(start, end calendarTime, startsAt, endsAt time.Time) (contentLine, contentLine, error) {
	startLine, endLine := start.property("DTSTART", startsAt), end.property("DTEND", endsAt)
	newStart, startErr := parseCalendarTime(startLine)
	newEnd, endErr := parseCalendarTime(endLine)
	if startErr != nil || endErr != nil || !newStart.instant.Equal(startsAt) || !newEnd.instant.Equal(endsAt) {
		return contentLine{}, contentLine{}, core.ErrUnsupported
	}
	return startLine, endLine, nil
}

func (d calendarDocument) apply(s calendarSeries, current core.Appointment, patch core.AppointmentDetailsPatch, now time.Time, sequence *uint32) (calendarDocument, core.Appointment, error) {
	event := d.master
	after := current
	newException := current.Type == core.AppointmentOccurrence
	var start, end calendarTime
	var err error
	if current.Type == core.AppointmentException {
		event = s.exceptions[current.OriginalStart]
	}
	if (event.meeting() || d.master.meeting()) && sequence == nil || current.Cancelled {
		return calendarDocument{}, core.Appointment{}, core.ErrUnsupported
	}
	if patch.Subject != nil {
		after.Subject = *patch.Subject
	}
	if patch.Location != nil {
		after.Location = *patch.Location
	}
	if patch.Start != nil {
		after.Start = patch.Start.UTC()
	}
	if patch.End != nil {
		after.End = patch.End.UTC()
	}
	if after.Subject == current.Subject && after.Location == current.Location && after.Start.Equal(current.Start) && after.End.Equal(current.End) {
		return d, current, nil
	}
	dateChanged := !after.Start.Equal(current.Start) || !after.End.Equal(current.End)
	if dateChanged && current.Type == core.AppointmentMaster {
		// Changing a master date must also handle its recurrence rule,
		// exclusions and anchors. The details patch carries no such intent.
		return calendarDocument{}, core.Appointment{}, core.ErrUnsupported
	}
	if !validCalendarBounds(after.Start, after.End, after.AllDay) {
		return calendarDocument{}, core.Appointment{}, core.ErrInvalid
	}
	stamp := now.UTC().Format(calendarUTC)
	fields := []contentLine{{"DTSTAMP", stamp}, {"LAST-MODIFIED", stamp}}
	if sequence != nil {
		fields = append(fields, contentLine{"SEQUENCE", strconv.FormatUint(uint64(*sequence), 10)})
	}
	if patch.Subject != nil {
		fields = append(fields, contentLine{"SUMMARY", textEscapes.Replace(after.Subject)})
	}
	if patch.Location != nil {
		fields = append(fields, contentLine{"LOCATION", textEscapes.Replace(after.Location)})
	}
	remove := make(map[string]bool)
	if newException {
		start, end = s.start, s.end
		fields = append(fields, start.property("RECURRENCE-ID", current.OriginalStart))
		for _, name := range []string{"RRULE", "EXRULE", "RDATE", "EXDATE"} {
			remove[name] = true
		}
	} else {
		start, end, err = event.dates()
		if err != nil {
			return calendarDocument{}, core.Appointment{}, err
		}
	}
	if newException || dateChanged {
		startLine, endLine, err := calendarDateProperties(start, end, after.Start, after.End)
		if err != nil {
			return calendarDocument{}, core.Appointment{}, err
		}
		fields = append(fields, startLine, endLine)
		remove["DURATION"] = true
	}
	patched := patchEvent(d.lines[event.first:event.last+1], fields, remove)
	var lines []contentLine
	if newException {
		lines = slices.Concat(d.lines[:len(d.lines)-1], patched, d.lines[len(d.lines)-1:])
	} else {
		lines = slices.Concat(d.lines[:event.first], patched, d.lines[event.last+1:])
	}
	updated, err := parseCalendar(encodeLines(lines))
	return updated, after, err
}

// patchEvent replaces direct VEVENT properties while preserving the order
// and contents of unrelated properties and nested components.
func patchEvent(original, fields []contentLine, remove map[string]bool) []contentLine {
	remaining := make(map[string]contentLine, len(fields))
	for _, field := range fields {
		remaining[field.name()] = field
	}
	pending := maps.Clone(remaining)
	result := []contentLine{original[0]}
	appendPending := func() {
		for _, field := range fields {
			if _, ok := pending[field.name()]; ok {
				result = append(result, field)
				delete(pending, field.name())
			}
		}
	}
	depth := 0
	for _, line := range original[1 : len(original)-1] {
		name := line.name()
		if name == "BEGIN" {
			if depth == 0 {
				appendPending()
			}
			depth++
		}
		if depth != 0 {
			result = append(result, line)
			if name == "END" {
				depth--
			}
			continue
		}
		if remove[name] {
			continue
		}
		if replacement, ok := remaining[name]; ok {
			if _, pending := pending[name]; pending {
				result = append(result, replacement)
			}
			delete(pending, name)
		} else {
			result = append(result, line)
		}
	}
	appendPending()
	return append(result, original[len(original)-1])
}
