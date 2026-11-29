// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package mapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
	"time"

	"ewsgo/internal/core"
)

type calendarExceptionFixture struct {
	*appointmentImportMailbox
	exception core.Appointment
}

func (b *calendarExceptionFixture) GetAppointmentOccurrence(_ context.Context, folder, series core.ID, anchor time.Time, allDay bool) (core.Appointment, error) {
	x := b.exception
	if folder != x.Identity.Parent || series != x.SeriesID || !anchor.Equal(x.OriginalStart) || allDay != x.AllDay {
		return core.Appointment{}, core.ErrNotFound
	}
	return x, nil
}

func TestCalendarExceptionAttachmentThroughExecute(t *testing.T) {
	f, cal := newCalendarFixture(t)
	f.transport.EnableContentsDownloadSpike()
	f.transport.EnableContentsTableSpike()
	t.Cleanup(f.state.mailbox.close)
	f.handles = append(f.handles, 0xffffffff, 0xffffffff, 0xffffffff, 0xffffffff)
	day := time.Date(2027, time.January, 18, 0, 0, 0, 0, time.UTC)
	wall := day.Add(10 * time.Hour)
	anchor := wall.Add(-time.Hour)
	identity := core.Object{ID: "appointment:42", Parent: cal.calendar.ID, Kind: core.AppointmentItem, Revision: 7,
		Properties: core.Properties{core.IsRead: core.Bool(true), core.HasAttachments: core.Bool(false),
			core.MetadataRevision: core.Integer(7), core.ContentRevision: core.Integer(7), core.LastModifiedAt: core.Timestamp(anchor)}}
	master := core.Appointment{Identity: identity, Type: core.AppointmentMaster, UID: "native-uid", Subject: "Series",
		SeriesID: identity.ID, Start: anchor, End: anchor.Add(time.Hour), Participation: core.AppointmentPersonal,
		StartZone: &core.AppointmentZone{StandardOffset: 60, DaylightOffset: 60},
		SeriesSchedule: &core.AppointmentSeriesSchedule{
			WallStart: wall, WallEnd: wall.Add(time.Hour),
			Exceptions: []core.AppointmentSeriesException{{WallOriginalStart: wall, WallStart: wall.Add(2 * time.Hour),
				WallEnd: wall.Add(3 * time.Hour), Subject: "Exception", Location: "Changed room"}},
		}}
	exception := master
	exception.Identity.ID += "@20270118T090000Z"
	exception.Type, exception.SeriesSchedule = core.AppointmentException, nil
	exception.OriginalStart, exception.Start, exception.End = anchor, anchor.Add(2*time.Hour), anchor.Add(3*time.Hour)
	exception.Subject, exception.Location = "Exception", "Changed room"
	box := &calendarExceptionFixture{&appointmentImportMailbox{calendarMailbox: cal, item: master}, exception}
	f.session = &testSession{box: box}

	converted := faiRunOK(t, f, conversionOperation(0x44, calendarEntry(t, f)[22:]))
	fid := binary.LittleEndian.Uint64(converted[6:])
	faiRunOK(t, f, folderOperation(fid, 4, 0, 1))
	store := replicaStore(t, f)
	view, err := store.observeCalendarSearchItems(t.Context(), f.session, fid, core.CalendarFolder)
	if err != nil || len(view.messages) != 1 {
		t.Fatal("could not observe the calendar series", err)
	}
	status := binary.LittleEndian.AppendUint64([]byte{ropGetMessageStatus, 4, 1}, view.messages[0].mid)
	if got := faiRunOK(t, f, status); !bytes.Equal(got, append32(ropError(ropSetMessageStatus, 1, 0), 0)) {
		t.Fatalf("incorrect status for the native calendar item: %x", got)
	}
	faiRunOK(t, f, folderOperation(f.fids[Inbox], 4, 0, 2))
	status[2] = 2
	if got := faiRunOK(t, f, status); !bytes.Equal(got, append32(ropError(ropSetMessageStatus, 2, 0), 0)) {
		t.Fatalf("status queried through the Inbox handle: %x", got)
	}
	faiRunOK(t, f, []byte{1, 4, 2})
	if got, _ := f.run(binary.LittleEndian.AppendUint64([]byte{ropGetMessageStatus, 4, 1}, 0)); !bytes.Equal(got, ropError(ropSetMessageStatus, 1, PropertyNotFound)) {
		t.Fatalf("unknown MID returned status: %x", got)
	}
	faiRunOK(t, f, []byte{5, 4, 1, 2, 0})
	masterTags := []uint32{0x0e1b000b, 0x0e070003}
	faiRunOK(t, f, tableColumnsWire(2, masterTags...))
	masterRows := decodeTableRows(t, faiRunOK(t, f, tableQueryWire(2, 0, 1, 1)), masterTags)
	if len(masterRows) != 1 || masterRows[0][0] != true || masterRows[0][1] != uint32(0x11) {
		t.Fatal("calendar contents row has inconsistent attachment properties", masterRows)
	}
	faiRunOK(t, f, []byte{1, 4, 2})
	faiRunOK(t, f, openMessageOperation(4, 1, 3, fid, view.messages[0].mid, 0x0fff, 0))
	attachmentProps := folderPropertiesOperation(4, 3, 1, 0x0e1b000b, 0x0e070003)
	wantAttachmentProps := append32(append(ropError(7, 3, 0), 0, 1), 0x11)
	if got := faiRunOK(t, f, attachmentProps); !bytes.Equal(got, wantAttachmentProps) {
		t.Fatalf("attachment properties disagree with the recurring master's attachment table: %x", got)
	}
	faiRunOK(t, f, []byte{0x21, 4, 3, 2, 0})
	tags := []uint32{0x0e210003, 0x37050003, exceptionReplaceTag, 0x7ffb0040, 0x7ffe000b}
	faiRunOK(t, f, tableColumnsWire(2, tags...))
	rows := decodeTableRows(t, faiRunOK(t, f, tableQueryWire(2, 0, 1, 1)), tags)
	if len(rows) != 1 || rows[0][0] != uint32(0) || rows[0][1] != uint32(5) ||
		rows[0][2] != fileTime(anchor) || rows[0][3] != fileTime(wall.Add(2*time.Hour)) || rows[0][4] != true {
		t.Fatal("exception attachment table has the wrong method, clock or visibility")
	}

	faiRunOK(t, f, attachmentOpenWire(4, 3, 4, 0, 0))
	open := []byte{ropOpenEmbeddedMessage, 4, 4, 5, 0xff, 0x0f, 0}
	edit := bytes.Clone(open)
	edit[6] = 1
	if reply, _ := f.run(edit); !bytes.Equal(reply, ropError(ropOpenEmbeddedMessage, 5, accessDenied)) {
		t.Fatalf("unexpected native occurrence write-handle response: %x", reply)
	}
	mid := binary.LittleEndian.Uint64(faiRunOK(t, f, open)[7:])
	faiRunOK(t, f, []byte{1, 4, 5})
	if again := binary.LittleEndian.Uint64(faiRunOK(t, f, open)[7:]); again != mid || mid == 0 || mid == view.messages[0].mid {
		t.Fatal("native occurrence attachment identity changed")
	}
	request := propertyIDsOperation(4, 1, 2, exceptionReplaceProperty.name, calendarSearchNamed(appointmentLocation, 0x001f).property.name)
	ids := propertyResponseIDs(t, ROPBuffer{Operations: faiRunOK(t, f, request)})
	props := folderPropertiesOperation(4, 5, 1, 0x001a001f, uint32(ids[0])<<16|0x0040, uint32(ids[1])<<16|0x001f)
	want := append(ropError(7, 5, 0), 0)
	want = append(want, contentsUnicode(calendarExceptionClass)...)
	want = binary.LittleEndian.AppendUint64(want, fileTime(anchor))
	want = append(want, contentsUnicode("Changed room")...)
	if got := faiRunOK(t, f, props); !bytes.Equal(got, want) {
		t.Fatalf("incorrect exception projection: %x", got)
	}
	box.exception.Identity.Revision++
	if got, _ := f.run(props); !bytes.Equal(got, ropError(7, 5, 0x80040109)) {
		t.Fatal("an open embedded exception served a later native revision")
	}
}
