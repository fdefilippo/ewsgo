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

const (
	calendarDate         = "20060102"
	calendarLocal        = "20060102T150405"
	calendarUTC          = calendarLocal + "Z"
	maxCalendarInstances = 1000
)

type calendarTime struct {
	instant time.Time
	zone    *time.Location
	date    bool
}

func parseCalendarTime(line contentLine) (calendarTime, error) {
	zone, kind := line.param("TZID"), strings.ToUpper(line.param("VALUE"))
	switch {
	case kind == "DATE":
		if zone != "" {
			return calendarTime{}, core.ErrInvalid
		}
		at, err := time.Parse(calendarDate, line.value)
		if err != nil {
			return calendarTime{}, core.ErrInvalid
		}
		return calendarTime{at, time.UTC, true}, nil
	case kind != "" && kind != "DATE-TIME":
		return calendarTime{}, core.ErrUnsupported
	case zone == "" && strings.HasSuffix(line.value, "Z"):
		at, err := time.Parse(calendarUTC, line.value)
		if err != nil {
			return calendarTime{}, core.ErrInvalid
		}
		return calendarTime{at, time.UTC, false}, nil
	case zone == "" || zone == "Local":
		// A floating value has no UTC instant without a calendar-local policy.
		return calendarTime{}, core.ErrUnsupported
	default:
		loc, err := time.LoadLocation(zone)
		if err != nil {
			return calendarTime{}, core.ErrUnsupported
		}
		wall, err := time.Parse(calendarLocal, line.value)
		if err != nil {
			return calendarTime{}, core.ErrInvalid
		}
		at, valid := calendarInstant(wall, loc)
		if !valid {
			return calendarTime{}, core.ErrUnsupported
		}
		return calendarTime{at, loc, false}, nil
	}
}

func (t calendarTime) property(name string, instant time.Time) contentLine {
	switch {
	case t.date:
		return contentLine{name + ";VALUE=DATE", instant.UTC().Format(calendarDate)}
	case t.zone == time.UTC:
		return contentLine{name, instant.UTC().Format(calendarUTC)}
	default:
		return contentLine{name + ";TZID=" + t.zone.String(), instant.In(t.zone).Format(calendarLocal)}
	}
}

func calendarWall(at time.Time, loc *time.Location) time.Time {
	local := at.In(loc)
	_, offset := local.Zone()
	return at.UTC().Add(time.Duration(offset) * time.Second)
}

// For repeated wall times iCalendar uses the first instant. An explicit time
// inside a spring gap uses the offset before the gap, while generated RRULE
// instances in that gap are omitted.
func calendarInstant(wall time.Time, loc *time.Location) (time.Time, bool) {
	_, earlyOffset := wall.Add(-36 * time.Hour).In(loc).Zone()
	_, lateOffset := wall.Add(36 * time.Hour).In(loc).Zone()
	early := wall.Add(-time.Duration(earlyOffset) * time.Second)
	late := wall.Add(-time.Duration(lateOffset) * time.Second)
	earlyMatches := calendarWall(early, loc).Equal(wall)
	lateMatches := calendarWall(late, loc).Equal(wall)
	if lateMatches && (!earlyMatches || late.Before(early)) {
		return late, true
	}
	return early, earlyMatches
}

var calendarWeekday = [...]string{"SU", "MO", "TU", "WE", "TH", "FR", "SA"}

func parseCalendarRule(value string, start calendarTime) (*core.AppointmentRecurrence, error) {
	startWall := calendarWall(start.instant, start.zone)
	rule := core.AppointmentRecurrence{Interval: 1, StartDate: startWall.Truncate(24 * time.Hour), FirstDay: time.Monday}
	seen := make(map[string]bool)
	for part := range strings.SplitSeq(strings.ToUpper(value), ";") {
		name, raw, found := strings.Cut(part, "=")
		if !found || raw == "" || seen[name] {
			return nil, core.ErrInvalid
		}
		seen[name] = true
		switch name {
		case "FREQ":
			switch raw {
			case "DAILY":
				rule.Frequency = core.RecurrenceDaily
			case "WEEKLY":
				rule.Frequency = core.RecurrenceWeekly
			default:
				return nil, core.ErrUnsupported
			}
		case "INTERVAL", "COUNT":
			number, err := strconv.Atoi(raw)
			if err != nil || number < 1 {
				return nil, core.ErrInvalid
			}
			if name == "INTERVAL" {
				rule.Interval = number
			} else {
				rule.Count = number
			}
		case "UNTIL":
			format := calendarUTC
			if start.date {
				format = calendarDate
			}
			until, err := time.Parse(format, raw)
			if err != nil {
				return nil, core.ErrInvalid
			}
			rule.Until = calendarWall(until, start.zone).Truncate(24 * time.Hour)
			lastAt, _ := calendarInstant(rule.Until.Add(startWall.Sub(rule.StartDate)), start.zone)
			if lastAt.After(until) {
				rule.Until = rule.Until.AddDate(0, 0, -1)
			}
		case "WKST":
			index := slices.Index(calendarWeekday[:], raw)
			if index < 0 {
				return nil, core.ErrInvalid
			}
			rule.FirstDay = time.Weekday(index)
		case "BYDAY":
			for day := range strings.SplitSeq(raw, ",") {
				index := slices.Index(calendarWeekday[:], day)
				if index < 0 {
					return nil, core.ErrUnsupported
				}
				rule.Days = append(rule.Days, time.Weekday(index))
			}
		default:
			return nil, core.ErrUnsupported
		}
	}
	if rule.Frequency == core.RecurrenceWeekly && len(rule.Days) == 0 {
		rule.Days = []time.Weekday{rule.StartDate.Weekday()}
	}
	if err := validateCalendarRule(rule); err != nil {
		return nil, err
	}
	return &rule, nil
}

func validateCalendarRule(r core.AppointmentRecurrence) error {
	if r.Interval < 1 || r.Interval > 999 || r.Count < 0 || r.Count > 100000 ||
		r.StartDate.IsZero() || r.StartDate != r.StartDate.UTC().Truncate(24*time.Hour) ||
		!r.Until.IsZero() && (r.Count != 0 || r.Until.Before(r.StartDate) || r.Until != r.Until.UTC().Truncate(24*time.Hour)) {
		return core.ErrInvalid
	}
	switch r.Frequency {
	case core.RecurrenceDaily:
		if len(r.Days) != 0 {
			return core.ErrUnsupported
		}
	case core.RecurrenceWeekly:
		if r.FirstDay < time.Sunday || r.FirstDay > time.Saturday || !slices.Contains(r.Days, r.StartDate.Weekday()) {
			return core.ErrUnsupported
		}
		var seen [7]bool
		for _, day := range r.Days {
			if day < time.Sunday || day > time.Saturday || seen[day] {
				return core.ErrInvalid
			}
			seen[day] = true
		}
	default:
		return core.ErrUnsupported
	}
	return nil
}

func formatCalendarRule(r core.AppointmentRecurrence, start calendarTime) (contentLine, error) {
	if err := validateCalendarRule(r); err != nil {
		return contentLine{}, err
	}
	startWall := calendarWall(start.instant, start.zone)
	if !r.StartDate.Equal(startWall.Truncate(24 * time.Hour)) {
		return contentLine{}, core.ErrInvalid
	}
	value := "FREQ=DAILY"
	if r.Frequency == core.RecurrenceWeekly {
		var days []string
		for _, day := range r.Days {
			days = append(days, calendarWeekday[day])
		}
		value = "FREQ=WEEKLY;BYDAY=" + strings.Join(days, ",") + ";WKST=" + calendarWeekday[r.FirstDay]
	}
	if r.Interval != 1 {
		value += ";INTERVAL=" + strconv.Itoa(r.Interval)
	}
	if r.Count != 0 {
		value += ";COUNT=" + strconv.Itoa(r.Count)
	}
	if !r.Until.IsZero() {
		if start.date {
			value += ";UNTIL=" + r.Until.Format(calendarDate)
		} else {
			wall := r.Until.Add(startWall.Sub(r.StartDate))
			last, _ := calendarInstant(wall, start.zone)
			value += ";UNTIL=" + last.Format(calendarUTC)
		}
	}
	return contentLine{"RRULE", value}, nil
}

// calendarAnchors yields original schedule anchors; detached exceptions and
// exclusions are applied by the caller. COUNT starts at the original DTSTART.
func calendarAnchors(rule *core.AppointmentRecurrence, start calendarTime, from, to time.Time, visit func(time.Time) bool) {
	wallStart := calendarWall(start.instant, start.zone)
	dayOffset := wallStart.Sub(rule.StartDate)
	days, cycle, origin := []int{0}, rule.Interval, rule.StartDate
	if rule.Frequency == core.RecurrenceWeekly {
		cycle = 7 * rule.Interval
		origin = origin.AddDate(0, 0, -(int(origin.Weekday()-rule.FirstDay)+7)%7)
		days = make([]int, 0, len(rule.Days))
		for _, day := range rule.Days {
			days = append(days, (int(day-rule.FirstDay)+7)%7)
		}
		slices.Sort(days)
	}
	firstDay := calendarWall(from, start.zone).Truncate(24 * time.Hour)
	lastDay := calendarWall(to, start.zone).Truncate(24 * time.Hour)
	if !rule.Until.IsZero() && rule.Until.Before(lastDay) {
		lastDay = rule.Until
	}
	cycles := 0
	if rule.Count == 0 {
		cycles = max(0, int((firstDay.Unix()-origin.Unix())/86400)/cycle)
	}
	count := 0
	for period := origin.AddDate(0, 0, cycles*cycle); !period.After(lastDay); period = period.AddDate(0, 0, cycle) {
		for _, offset := range days {
			day := period.AddDate(0, 0, offset)
			if day.Before(rule.StartDate) || day.After(lastDay) {
				continue
			}
			at, valid := calendarInstant(day.Add(dayOffset), start.zone)
			if day.Equal(rule.StartDate) {
				at, valid = start.instant, true
			}
			if !valid {
				continue
			}
			count++
			if rule.Count != 0 && count > rule.Count || !at.Before(to) {
				return
			}
			if !at.Before(from) && !visit(at) {
				return
			}
		}
	}
}
