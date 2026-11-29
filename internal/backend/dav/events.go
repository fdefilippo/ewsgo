// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"ewsgo/internal/core"
)

// Events binds the authenticated event calendar to its durable projection.
type Events struct {
	session    *Session
	collection Collection
	folder     core.ID
	projection core.GroupwareProjection
	mu         sync.Mutex
	state      *core.GroupwareCollection
}

func NewEvents(session *Session, collection Collection, folder core.ID, projection core.GroupwareProjection) (*Events, error) {
	if session == nil || collection.session != session || session.client.kind != Calendar || folder == "" || projection == nil {
		return nil, core.ErrInvalid
	}
	return &Events{session: session, collection: collection, folder: folder, projection: projection}, nil
}

func (e *Events) identify(body []byte) (core.ID, error) {
	doc, err := parseCalendar(body)
	if errors.Is(err, core.ErrUnsupported) {
		return "", nil // A task or a standalone scheduling message is out of scope for the VEVENT view.
	}
	if err != nil {
		return "", err
	}
	return groupwareID(core.AppointmentIDPrefix, e.folder, doc.uid), nil
}

func (e *Events) Refresh(ctx context.Context) (core.GroupwareCollection, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state != nil {
		return *e.state, nil
	}
	state, err := e.session.RefreshCollection(ctx, e.collection, e.folder, core.AppointmentItem, e.projection, e.identify)
	if err == nil {
		e.state = &state
	}
	return state, err
}

func (e *Events) invalidate() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state = nil
}

func (e *Events) member(ctx context.Context, id core.ID) (core.GroupwareMember, error) {
	if !strings.HasPrefix(string(id), core.AppointmentIDPrefix) || strings.ContainsRune(string(id), '@') {
		return core.GroupwareMember{}, core.ErrNotFound
	}
	state, err := e.Refresh(ctx)
	if err != nil {
		return core.GroupwareMember{}, err
	}
	for _, member := range state.Members {
		if member.ID == id {
			return member, nil
		}
	}
	return core.GroupwareMember{}, core.ErrNotFound
}

func (e *Events) read(ctx context.Context, member core.GroupwareMember) (calendarDocument, calendarSeries, string, error) {
	resource, err := e.session.readResource(ctx, e.collection, member.Locator)
	if err != nil {
		return calendarDocument{}, calendarSeries{}, "", err
	}
	doc, err := parseCalendar(resource.body)
	if err != nil {
		return calendarDocument{}, calendarSeries{}, "", err
	}
	if groupwareID(core.AppointmentIDPrefix, e.folder, doc.uid) != member.ID {
		return calendarDocument{}, calendarSeries{}, "", core.ErrConflict
	}
	if resource.etag == "" {
		return calendarDocument{}, calendarSeries{}, "", errDAVResponse
	}
	doc.lastModified, _ = http.ParseTime(resource.lastModified)
	doc.owners = e.collection.scheduling
	doc.canUpdate = e.collection.CanUpdate && StrongETag(resource.etag)
	identity := groupwareObject(member.ID, e.folder, core.AppointmentItem, resource.etag)
	series, err := doc.series(identity)
	return doc, series, resource.etag, err
}

func (e *Events) List(ctx context.Context) ([]core.Appointment, error) {
	state, err := e.Refresh(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]core.Appointment, 0, len(state.Members))
	for _, member := range state.Members {
		_, series, _, err := e.read(ctx, member)
		if err != nil {
			return nil, err
		}
		items = append(items, series.master)
	}
	return items, nil
}

func (e *Events) Get(ctx context.Context, id core.ID) (core.Appointment, error) {
	seriesID, rid, instance := strings.Cut(string(id), "@")
	member, err := e.member(ctx, core.ID(seriesID))
	if err != nil {
		return core.Appointment{}, err
	}
	doc, series, _, err := e.read(ctx, member)
	if err != nil {
		return core.Appointment{}, err
	}
	if !instance {
		return series.master, nil
	}
	format := calendarUTC
	if series.master.AllDay {
		format = calendarDate
	}
	anchor, err := time.Parse(format, rid)
	if err != nil {
		return core.Appointment{}, core.ErrNotFound
	}
	return doc.getOccurrence(series, anchor)
}

func (d calendarDocument) getOccurrence(series calendarSeries, anchor time.Time) (core.Appointment, error) {
	anchor = anchor.UTC()
	if series.master.Recurrence == nil || series.master.Cancelled {
		if d.recurring() && !series.master.Cancelled {
			return core.Appointment{}, core.ErrUnsupported
		}
		return core.Appointment{}, core.ErrNotFound
	}
	if _, exists := series.exceptions[anchor]; !exists {
		var match bool
		calendarAnchors(series.master.Recurrence, series.start, anchor, anchor.Add(time.Second), func(at time.Time) bool {
			match = at.Equal(anchor)
			return false
		})
		if !match {
			return core.Appointment{}, core.ErrNotFound
		}
	}
	return d.occurrence(series, anchor)
}

func (e *Events) View(ctx context.Context, from, to time.Time) ([]core.Appointment, error) {
	if from.IsZero() || to.IsZero() || from.After(to) || from.UTC().Year() < 1 || to.UTC().Year() > 9999 {
		return nil, core.ErrInvalid
	}
	if from.Equal(to) {
		return nil, nil
	}
	if to.After(from.UTC().AddDate(2, 0, 0)) {
		return nil, core.ErrLimit
	}
	state, err := e.Refresh(ctx)
	if err != nil {
		return nil, err
	}
	var items []core.Appointment
	for _, member := range state.Members {
		doc, series, _, err := e.read(ctx, member)
		if err != nil {
			return nil, err
		}
		if err := doc.appendView(series, from, to, &items); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(items, func(a, b core.Appointment) int {
		if start := a.Start.Compare(b.Start); start != 0 {
			return start
		}
		return strings.Compare(string(a.Identity.ID), string(b.Identity.ID))
	})
	return items, nil
}

func (d calendarDocument) appendView(series calendarSeries, from, to time.Time, items *[]core.Appointment) error {
	appendItem := func(item core.Appointment) error {
		if item.Start.Before(to) && (item.End.After(from) || item.Start.Equal(item.End) && !item.Start.Before(from)) {
			if len(*items) >= maxCalendarInstances {
				return core.ErrLimit
			}
			*items = append(*items, item)
		}
		return nil
	}
	if series.master.Cancelled {
		return nil
	}
	if !d.recurring() {
		return appendItem(series.master)
	}
	if series.master.Recurrence == nil {
		return core.ErrUnsupported
	}
	for anchor := range series.exceptions {
		item, err := d.occurrence(series, anchor)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if err := appendItem(item); err != nil {
			return err
		}
	}
	scanFrom := from.Add(-series.master.End.Sub(series.master.Start))
	if d.master.text("DURATION") != "" {
		// A nominal duration can span a different offset change than the
		// master did. Scan a margin, then test the actual expanded bounds.
		scanFrom = scanFrom.Add(-48 * time.Hour)
	}
	var result error
	calendarAnchors(series.master.Recurrence, series.start, scanFrom, to, func(anchor time.Time) bool {
		if series.excluded[anchor] || series.exceptions[anchor].properties != nil {
			return true
		}
		item, err := d.occurrence(series, anchor)
		if err == nil {
			err = appendItem(item)
		}
		result = err
		return err == nil
	})
	return result
}

func (e *Events) FindUID(ctx context.Context, uid string) (core.Appointment, error) {
	if uid == "" {
		return core.Appointment{}, core.ErrInvalid
	}
	return e.Get(ctx, groupwareID(core.AppointmentIDPrefix, e.folder, uid))
}

func (e *Events) Create(ctx context.Context, item core.Appointment) (core.Appointment, error) {
	return e.CreateWithUID(ctx, item, "urn:ewsgo:event:"+rand.Text())
}

func (e *Events) CreateWithUID(ctx context.Context, item core.Appointment, uid string) (core.Appointment, error) {
	doc, err := newCalendar(uid, item, time.Now())
	if err != nil {
		return core.Appointment{}, err
	}
	id := groupwareID(core.AppointmentIDPrefix, e.folder, uid)
	member := core.GroupwareMember{ID: id, Locator: e.collection.Href + string(id[len(core.AppointmentIDPrefix):]) + ".ics"}
	_, putErr := e.session.Put(ctx, e.collection, member.Locator, "", encodeLines(doc.lines))
	e.invalidate()
	if putErr != nil && !errors.Is(putErr, core.ErrConflict) && !errors.Is(putErr, core.ErrOutcomeUnknown) {
		return core.Appointment{}, putErr
	}
	_, actual, _, err := e.read(ctx, member)
	if errors.Is(putErr, core.ErrConflict) && errors.Is(err, core.ErrNotFound) {
		// An earlier create may have had its href renamed. Look up this UID
		// only in the same authenticated collection.
		item, err := e.FindUID(ctx, uid)
		if err != nil {
			return core.Appointment{}, putErr
		}
		actual.master = item
	} else if err != nil {
		return core.Appointment{Identity: core.Object{ID: id, Parent: e.folder, Kind: core.AppointmentItem}}, core.ErrOutcomeUnknown
	}
	wanted, err := doc.series(actual.master.Identity)
	if err != nil || !matchesCalendarCreate(actual.master, wanted.master) {
		if putErr != nil {
			return core.Appointment{}, putErr
		}
		return core.Appointment{Identity: actual.master.Identity}, core.ErrOutcomeUnknown
	}
	return actual.master, nil
}

func matchesCalendarCreate(actual, expected core.Appointment) bool {
	if actual.UID != expected.UID || actual.Type != expected.Type || actual.Subject != expected.Subject || actual.Location != expected.Location ||
		actual.Body != expected.Body || actual.AllDay != expected.AllDay || actual.TimeZone != expected.TimeZone ||
		!actual.Start.Equal(expected.Start) || !actual.End.Equal(expected.End) || actual.Participation != core.AppointmentPersonal {
		return false
	}
	a, b := actual.Recurrence, expected.Recurrence
	if a == nil || b == nil {
		return a == b
	}
	return a.Frequency == b.Frequency && a.Interval == b.Interval && a.Count == b.Count && a.FirstDay == b.FirstDay &&
		a.StartDate.Equal(b.StartDate) && a.Until.Equal(b.Until) && len(a.Days) == len(b.Days) &&
		!slices.ContainsFunc(a.Days, func(day time.Weekday) bool { return !slices.Contains(b.Days, day) }) &&
		actual.SeriesSchedule != nil && len(actual.SeriesSchedule.Exceptions)+len(actual.SeriesSchedule.SkippedDates) == 0
}

func (e *Events) Update(ctx context.Context, expected core.Appointment, patch core.AppointmentDetailsPatch) (core.Appointment, error) {
	if expected.Identity.Parent != e.folder || expected.Identity.Kind != core.AppointmentItem || expected.Identity.Revision == 0 {
		return core.Appointment{}, core.ErrInvalid
	}
	id := expected.Identity.ID
	isInstance := expected.Type == core.AppointmentException || expected.Type == core.AppointmentOccurrence
	if isInstance {
		id = expected.SeriesID
	}
	member, err := e.member(ctx, id)
	if err != nil {
		return core.Appointment{}, err
	}
	doc, series, etag, err := e.read(ctx, member)
	if err != nil {
		return core.Appointment{}, err
	}
	if series.master.Identity.Revision != expected.Identity.Revision {
		return core.Appointment{}, core.ErrConflict
	}
	current := series.master
	if isInstance {
		current, err = doc.getOccurrence(series, expected.OriginalStart)
		if err != nil {
			return core.Appointment{}, err
		}
	}
	if current.Identity.ID != expected.Identity.ID {
		return core.Appointment{}, core.ErrNotFound
	}
	updated, wanted, err := doc.apply(series, current, patch, time.Now(), nil)
	if err != nil {
		return core.Appointment{}, err
	}
	if slices.Equal(doc.lines, updated.lines) {
		return current, nil
	}
	if !StrongETag(etag) {
		return core.Appointment{}, core.ErrUnsupported
	}
	_, putErr := e.session.Put(ctx, e.collection, member.Locator, etag, encodeLines(updated.lines))
	e.invalidate()
	if putErr != nil && !errors.Is(putErr, core.ErrOutcomeUnknown) {
		return core.Appointment{}, putErr
	}
	afterDoc, afterSeries, _, err := e.read(ctx, member)
	if err == nil {
		saved := afterSeries.master
		if isInstance {
			saved, err = afterDoc.getOccurrence(afterSeries, wanted.OriginalStart)
		}
		if err == nil && saved.Subject == wanted.Subject && saved.Location == wanted.Location &&
			saved.Start.Equal(wanted.Start) && saved.End.Equal(wanted.End) && saved.Identity.ID == wanted.Identity.ID {
			return saved, nil
		}
	}
	return core.Appointment{Identity: current.Identity}, core.ErrOutcomeUnknown
}
