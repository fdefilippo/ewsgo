// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ewsgo/internal/core"
	"ewsgo/internal/labconfig"
	"ewsgo/internal/storage/sqlite"
)

func TestLiveCyrusDAV(t *testing.T) {
	file := os.Getenv("EWSGO_CONFORMANCE_DAV_CREDENTIALS")
	if file == "" {
		t.Skip("requires an isolated synthetic mailbox")
	}
	credentials, err := labconfig.Read(file)
	if err != nil {
		t.Fatal(err)
	}
	pem, err := os.ReadFile(os.Getenv("EWSGO_CONFORMANCE_DAV_CA"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("invalid test CA")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	defer transport.CloseIdleConnections()
	origin, err := url.Parse(credentials.URL)
	if err != nil {
		t.Fatal("invalid credentials URL")
	}
	for _, tc := range []struct {
		name, extension, fixture string
		kind                     Kind
	}{
		{"caldav", ".ics", "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//EWSGo//Test//EN\r\nBEGIN:VEVENT\r\nUID:UIDFIXTURE\r\nDTSTAMP:20261128T100000Z\r\nDTSTART:20261203T130000Z\r\nDTEND:20261203T140000Z\r\nSUMMARY:FIELDVALUE\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", Calendar},
		{"carddav", ".vcf", "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:UIDFIXTURE\r\nFN:FIELDVALUE\r\nN:Fixture;EWSGo;;;\r\nEND:VCARD\r\n", AddressBook},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := origin.ResolveReference(&url.URL{Path: "/.well-known/" + tc.name})
			client, err := New(tc.kind, endpoint.String(), credentials.URL, transport)
			if err != nil {
				t.Fatal(err)
			}
			session := client.Session(credentials.User, credentials.Password)
			defer session.Close()
			ctx := t.Context()
			collections, err := session.Discover(ctx)
			if err != nil {
				t.Fatal("discovery:", err)
			}
			if len(collections) != 1 || !collections[0].CanCreate || !collections[0].CanUpdate || collections[0].Token == "" {
				t.Fatal("fixture requires one writable collection with a sync token")
			}
			collection := collections[0]
			uid := rand.Text()
			href := collection.Href + uid + tc.extension
			initial := strings.ReplaceAll(strings.ReplaceAll(tc.fixture, "UIDFIXTURE", uid), "FIELDVALUE", "Original EWSGo fixture")
			updated := strings.ReplaceAll(initial, "Original EWSGo fixture", "Updated EWSGo fixture")
			if _, err := session.Put(ctx, collection, href, "", []byte(initial)); err != nil {
				t.Fatal("create:", err)
			}
			at, err := session.resource(collection, href)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_, latest, err := session.Get(ctx, collection, href)
				if err == nil && StrongETag(latest) {
					_, err = session.mutation(ctx, http.MethodDelete, at, http.Header{"If-Match": {latest}}, nil, http.StatusNoContent)
					if err != nil {
						t.Error("fixture cleanup:", err)
					}
				}
			}()
			_, etag, err := session.Get(ctx, collection, href)
			if err != nil || !StrongETag(etag) {
				t.Fatal("initial read:", err)
			}
			page, err := session.Changes(ctx, collection, collection.Token)
			if err != nil || page.More || !hasChange(page, href, etag, false) {
				t.Fatal("create delta:", err)
			}
			initialPage, err := session.Changes(ctx, collection, "")
			if err != nil || initialPage.More || !hasChange(initialPage, href, etag, false) {
				t.Fatal("initial enumeration:", err)
			}
			folder := core.ID("dav:" + tc.name)
			kind, prefix := core.ContactItem, core.ContactIDPrefix
			if tc.kind == Calendar {
				kind, prefix = core.AppointmentItem, core.AppointmentIDPrefix
			}
			identify := func(body []byte) (core.ID, error) {
				for line := range strings.SplitSeq(string(body), "\r\n") {
					if value, ok := strings.CutPrefix(line, "UID:"); ok && value != "" {
						return core.ID(prefix + value), nil
					}
				}
				return "", core.ErrInvalid
			}
			storeFile := filepath.Join(t.TempDir(), "projection.db")
			projection, closeStore := openLiveProjection(t, storeFile)
			checkpoint, err := session.RefreshCollection(ctx, collection, folder, kind, projection, identify)
			closeStore()
			if err != nil || checkpoint.Checkpoint.Cursor == "" {
				t.Fatal("persist initial membership:", err)
			}
			if _, err := session.Put(ctx, collection, href, etag, []byte(updated)); err != nil {
				t.Fatal("update:", err)
			}
			if _, err := session.Put(ctx, collection, href, etag, []byte(initial)); !errors.Is(err, core.ErrConflict) {
				t.Fatal("stale revision:", err)
			}
			reopened := client.Session(credentials.User, credentials.Password)
			defer reopened.Close()
			rediscovered, err := reopened.Discover(ctx)
			if err != nil || len(rediscovered) != 1 || rediscovered[0].Href != collection.Href {
				t.Fatal("rediscovery:", err)
			}
			body, current, err := reopened.Get(ctx, rediscovered[0], href)
			if err != nil || current == etag || !bytes.Contains(body, []byte("Updated EWSGo fixture")) {
				t.Fatal("read from a new session:", err)
			}
			after, err := reopened.Changes(ctx, rediscovered[0], page.Token)
			if err != nil || after.More || !hasChange(after, href, current, false) {
				t.Fatal("update delta:", err)
			}
			projection, closeStore = openLiveProjection(t, storeFile)
			defer closeStore()
			next, err := reopened.RefreshCollection(ctx, rediscovered[0], folder, kind, projection, identify)
			if err != nil || next.Checkpoint.Sequence != checkpoint.Checkpoint.Sequence+1 ||
				!containsMember(next, core.ID(prefix+uid), href, current) {
				t.Fatal("resume durable DAV token after reopen:", err)
			}
			if _, err := session.mutation(ctx, http.MethodDelete, at, http.Header{"If-Match": {current}}, nil, http.StatusNoContent); err != nil {
				t.Fatal("delete fixture:", err)
			}
			afterDelete, err := session.Changes(ctx, collection, after.Token)
			if err != nil || afterDelete.More || !hasChange(afterDelete, href, "", true) {
				t.Fatal("delete delta:", err)
			}
			next, err = reopened.RefreshCollection(ctx, rediscovered[0], folder, kind, projection, identify)
			if err != nil || containsMember(next, core.ID(prefix+uid), href, current) {
				t.Fatal("apply deletion to durable projection:", err)
			}
		})
	}
	t.Run("recurring-event", func(t *testing.T) {
		endpoint := origin.ResolveReference(&url.URL{Path: "/.well-known/caldav"})
		client, err := New(Calendar, endpoint.String(), credentials.URL, transport)
		if err != nil {
			t.Fatal(err)
		}
		session := client.Session(credentials.User, credentials.Password)
		defer session.Close()
		testLiveCyrusRecurringEvent(t, session)
	})
}

func testLiveCyrusRecurringEvent(t *testing.T, session *Session) {
	ctx := t.Context()
	collections, err := session.Discover(ctx)
	if err != nil || len(collections) != 1 {
		t.Fatal("calendar discovery:", err)
	}
	collection := collections[0]
	folder := core.ID("dav:calendar")
	path := filepath.Join(t.TempDir(), "projection.db")
	projection, closeStore := openLiveProjection(t, path)
	defer func() { closeStore() }()
	events, err := NewEvents(session, collection, folder, projection)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := events.Refresh(ctx)
	if err != nil {
		t.Fatal("initial native sync:", err)
	}
	uid := "urn:ewsgo:fixture:" + rand.Text()
	id := groupwareID(core.AppointmentIDPrefix, folder, uid)
	href := collection.Href + strings.TrimPrefix(string(id), core.AppointmentIDPrefix) + ".ics"
	at, err := session.resource(collection, href)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, etag, err := session.Get(ctx, collection, href)
		if err == nil {
			_, err = session.mutation(ctx, http.MethodDelete, at, http.Header{"If-Match": {etag}}, nil, http.StatusNoContent)
		}
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			t.Error("cleanup:", err)
		}
	}()
	day := func(n, h int) time.Time { return time.Date(2027, time.March, n, h, 30, 0, 0, time.UTC) }
	want := core.Appointment{Type: core.AppointmentMaster, TimeZone: "Europe/Rome", Subject: "Cyrus event fixture",
		Location: "Main room", Body: "Fixture notes", Start: day(21, 8), End: day(21, 9),
		Recurrence: &core.AppointmentRecurrence{Frequency: core.RecurrenceWeekly, Interval: 1, Count: 3,
			StartDate: day(21, 0).Truncate(24 * time.Hour), Days: []time.Weekday{time.Sunday}, FirstDay: time.Monday}}
	master, err := events.CreateWithUID(ctx, want, uid)
	if err != nil || master.Identity.ID != id || master.SeriesSchedule == nil {
		t.Fatal("create recurring event:", err)
	}
	if again, err := events.CreateWithUID(ctx, want, uid); err != nil || again.Identity.Revision != master.Identity.Revision {
		t.Fatal("create replay:", err)
	}
	created, err := events.Refresh(ctx)
	if err != nil || created.Checkpoint.Sequence <= initial.Checkpoint.Sequence {
		_, actual, getErr := session.Get(ctx, collection, href)
		page, reportErr := session.Changes(ctx, collection, string(initial.Checkpoint.Cursor))
		for _, change := range page.Changes {
			if change.Href == href {
				t.Logf("synthetic fixture validator GET=%q REPORT=%q", actual, change.ETag)
			}
		}
		t.Log("native read errors:", getErr, reportErr, "token advanced:", page.Token != string(initial.Checkpoint.Cursor))
		t.Fatal("created event delta:", err)
	}
	body, etag, err := session.Get(ctx, collection, href)
	if err != nil || !bytes.Contains(body, []byte("BEGIN:VTIMEZONE")) {
		t.Fatal("native timezone:", err)
	}
	doc, err := parseCalendar(body)
	if err != nil {
		t.Fatal(err)
	}
	// Write a native-only property on Cyrus and simulate a restarted gateway.
	changed := patchEvent(doc.lines[doc.master.first:doc.master.last+1], []contentLine{{"X-EWSGO-FIXTURE", "retain"}}, nil)
	native := append(append(append([]contentLine(nil), doc.lines[:doc.master.first]...), changed...), doc.lines[doc.master.last+1:]...)
	if _, err := session.Put(ctx, collection, href, etag, encodeLines(native)); err != nil {
		t.Fatal("native update:", err)
	}
	closeStore()
	projection, closeStore = openLiveProjection(t, path)
	events, err = NewEvents(session, collection, folder, projection)
	if err != nil {
		t.Fatal(err)
	}
	next, err := events.Refresh(ctx)
	if err != nil || next.Checkpoint.Sequence <= created.Checkpoint.Sequence ||
		!hasChangedValidator(next, id, etag) {
		t.Fatal("native event delta across restart:", err)
	}
	room := "Occurrence room"
	if _, err := events.Update(ctx, master, core.AppointmentDetailsPatch{Location: &room}); !errors.Is(err, core.ErrConflict) {
		t.Fatal("stale revision accepted:", err)
	}
	items, err := events.View(ctx, day(20, 0), day(36, 0))
	if err != nil {
		t.Fatal("calendar expansion:", err)
	}
	var own []core.Appointment
	for _, item := range items {
		if item.SeriesID == id {
			own = append(own, item)
		}
	}
	if len(own) != 3 || !own[1].Start.Equal(day(28, 7)) || own[0].Location != "Main room" {
		t.Fatal("weekly local time did not survive the daylight transition")
	}
	newStart, newEnd := day(28, 8), day(28, 9)
	saved, err := events.Update(ctx, own[1], core.AppointmentDetailsPatch{Location: &room, Start: &newStart, End: &newEnd})
	if err != nil || saved.Type != core.AppointmentException || saved.Identity.ID != own[1].Identity.ID ||
		!saved.OriginalStart.Equal(own[1].Start) || saved.Location != room || !saved.Start.Equal(newStart) {
		t.Fatal("update a single occurrence:", err)
	}
	master, err = events.Get(ctx, id)
	if err != nil || master.Location != "Main room" || master.SeriesSchedule == nil || len(master.SeriesSchedule.Exceptions) != 1 {
		t.Fatal("master recurrence after instance edit:", err)
	}
	body, _, err = session.Get(ctx, collection, href)
	if err != nil || !bytes.Contains(body, []byte("RECURRENCE-ID;TZID=Europe/Rome:20270328T093000")) ||
		!bytes.Contains(body, []byte("X-EWSGO-FIXTURE:retain")) {
		t.Fatal("detached native event or preserved property missing:", err)
	}
}

func hasChangedValidator(state core.GroupwareCollection, id core.ID, previous string) bool {
	for _, member := range state.Members {
		if member.ID == id {
			return member.Validator != previous
		}
	}
	return false
}

func openLiveProjection(t *testing.T, file string) (core.GroupwareProjection, func()) {
	t.Helper()
	store, err := sqlite.Open(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	projection, err := store.OpenGroupwareProjection(t.Context(), core.Scope{Backend: "jmap", Account: "test"}, "test-server")
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	return projection, func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}
}

func containsMember(state core.GroupwareCollection, id core.ID, href, etag string) bool {
	for _, member := range state.Members {
		if member.ID == id && member.Locator == href && member.Validator == etag {
			return true
		}
	}
	return false
}

func hasChange(page ChangePage, href, etag string, deleted bool) bool {
	for _, change := range page.Changes {
		if change.Href == href && change.ETag == etag && change.Deleted == deleted {
			return true
		}
	}
	return false
}
