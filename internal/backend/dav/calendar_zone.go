// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"ewsgo/internal/core"
)

var eventDuration = regexp.MustCompile(`^P(?:([0-9]+)W|(?:([0-9]+)D)?(?:T(?:([0-9]+)H)?(?:([0-9]+)M)?(?:([0-9]+)S)?)?)$`)

func calendarDuration(start calendarTime, value string) (time.Time, error) {
	fields := eventDuration.FindStringSubmatch(value)
	if fields == nil || value == "P" || strings.HasSuffix(value, "T") || start.date && strings.Contains(value, "T") {
		return time.Time{}, core.ErrInvalid
	}
	var part [5]int
	for i, raw := range fields[1:] {
		if raw == "" {
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n > 36500 {
			return time.Time{}, core.ErrLimit
		}
		part[i] = n
	}
	days := part[0]*7 + part[1]
	wall := calendarWall(start.instant, start.zone).AddDate(0, 0, days)
	at, _ := calendarInstant(wall, start.zone)
	return at.Add(time.Duration(part[2])*time.Hour + time.Duration(part[3])*time.Minute + time.Duration(part[4])*time.Second), nil
}

// calendarZone describes modern IANA rules when they fit the two annual
// transition rules carried by MAPI. Historical or irregular rules can still
// be read through EWS as instants.
func calendarZone(at calendarTime) *core.AppointmentZone {
	if at.date {
		return nil
	}
	name := at.zone.String()
	_, seconds := at.instant.In(at.zone).Zone()
	if seconds%60 != 0 {
		return nil
	}
	result := &core.AppointmentZone{Name: name, StandardOffset: seconds / 60, DaylightOffset: seconds / 60}
	if at.zone == time.UTC {
		return result
	}
	type transition struct {
		wall   time.Time
		offset int
	}
	var rules [2][]transition
	year := at.instant.In(at.zone).Year()
	limit := time.Date(year+2, 1, 1, 0, 0, 0, 0, at.zone)
	for cursor := time.Date(year-1, 1, 1, 0, 0, 0, 0, at.zone); cursor.Before(limit); {
		_, end := cursor.ZoneBounds()
		if end.IsZero() || !end.Before(limit) {
			break
		}
		if !end.After(cursor) {
			return nil
		}
		_, before := cursor.Zone()
		after := end.In(at.zone)
		_, next := after.Zone()
		if before != next {
			if next%60 != 0 {
				return nil
			}
			i := 0
			if after.IsDST() {
				i = 1
			}
			rules[i] = append(rules[i], transition{end.UTC().Add(time.Duration(before) * time.Second), next / 60})
		}
		cursor = after
	}
	if len(rules[0])+len(rules[1]) == 0 {
		return result
	}
	destinations := []*core.AppointmentZoneTransition{&result.Standard, &result.Daylight}
	offsets := []*int{&result.StandardOffset, &result.DaylightOffset}
	for i, changes := range rules {
		if len(changes) != 3 {
			return nil
		}
		first := changes[0]
		h, m, s := first.wall.Clock()
		shape := core.AppointmentZoneTransition{Month: first.wall.Month(), Week: (first.wall.Day()-1)/7 + 1, Weekday: first.wall.Weekday(), Hour: h, Minute: m, Second: s}
		lastWeek := true
		sameWeek := true
		for _, change := range changes {
			wall := change.wall
			h, m, s := wall.Clock()
			if change.offset != first.offset || wall.Month() != shape.Month || wall.Weekday() != shape.Weekday ||
				h != shape.Hour || m != shape.Minute || s != shape.Second {
				return nil
			}
			lastWeek = lastWeek && wall.AddDate(0, 0, 7).Month() != wall.Month()
			sameWeek = sameWeek && (wall.Day()-1)/7+1 == shape.Week
		}
		if lastWeek {
			shape.Week = 5
		} else if !sameWeek {
			return nil
		}
		*destinations[i], *offsets[i] = shape, first.offset
	}
	if result.OffsetAt(at.instant) != seconds/60 {
		return nil
	}
	return result
}

func calendarTimezoneLines(start calendarTime) ([]contentLine, error) {
	if start.date || start.zone == time.UTC {
		return nil, nil
	}
	zone := calendarZone(start)
	if zone == nil {
		return nil, core.ErrUnsupported
	}
	year := start.instant.In(start.zone).Year() - 1
	if year < 1 {
		return nil, core.ErrInvalid
	}
	zoneLines := []contentLine{{"BEGIN", "VTIMEZONE"}, {"TZID", zone.Name}}
	for _, t := range []struct {
		name     string
		rule     core.AppointmentZoneTransition
		from, to int
	}{
		{"STANDARD", zone.Standard, zone.DaylightOffset, zone.StandardOffset},
		{"DAYLIGHT", zone.Daylight, zone.StandardOffset, zone.DaylightOffset},
	} {
		month := t.rule.Month
		if month == 0 {
			if t.name == "DAYLIGHT" {
				continue
			}
			month = time.January
		}
		first := time.Date(year, month, 1, t.rule.Hour, t.rule.Minute, t.rule.Second, 0, time.UTC)
		if week := t.rule.Week; week != 0 {
			days := (int(t.rule.Weekday-first.Weekday())+7)%7 + 7*(week-1)
			first = first.AddDate(0, 0, days)
			if first.Month() != month {
				first = first.AddDate(0, 0, -7)
			}
		}
		zoneLines = append(zoneLines, contentLine{"BEGIN", t.name},
			contentLine{"DTSTART", first.Format(calendarLocal)},
			contentLine{"TZOFFSETFROM", calendarUTCOffset(t.from)},
			contentLine{"TZOFFSETTO", calendarUTCOffset(t.to)})
		if week := t.rule.Week; week != 0 {
			if week == 5 {
				week = -1
			}
			zoneLines = append(zoneLines, contentLine{"RRULE", fmt.Sprintf("FREQ=YEARLY;BYMONTH=%d;BYDAY=%d%s", month, week, calendarWeekday[t.rule.Weekday])})
		}
		zoneLines = append(zoneLines, contentLine{"END", t.name})
	}
	return append(zoneLines, contentLine{"END", "VTIMEZONE"}), nil
}

func calendarUTCOffset(minutes int) string {
	sign := "+"
	if minutes < 0 {
		sign, minutes = "-", -minutes
	}
	return fmt.Sprintf("%s%02d%02d", sign, minutes/60, minutes%60)
}
