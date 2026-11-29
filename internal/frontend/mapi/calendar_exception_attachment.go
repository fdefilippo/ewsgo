// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package mapi

import (
	"context"
	"encoding/binary"
	"strings"
	"time"

	"ewsgo/internal/core"
)

type calendarExceptionRef struct {
	parent openedMessage
	anchor time.Time
	allDay bool
}

func readCalendarAttachmentParent(ctx context.Context, session core.Session, folder folderKey, key messageKey, message openedMessage) (core.Appointment, error) {
	reader, ok := session.Mailbox().(core.AppointmentContentsReader)
	if !ok {
		return core.Appointment{}, core.ErrUnsupported
	}
	item, err := readOpenedCalendarAppointment(ctx, reader, folder, key)
	if err != nil {
		return core.Appointment{}, err
	}
	if item.Identity.Revision != message.appointmentRevision {
		return core.Appointment{}, core.ErrConflict
	}
	if item.Identity.Properties[core.HasAttachments] != core.Bool(false) {
		return core.Appointment{}, core.ErrUnsupported
	}
	return item, nil
}

func calendarExceptionRows(ctx context.Context, session core.Session, mailboxGUID [16]byte, folder folderKey, key messageKey, message openedMessage) ([]contentsValues, error) {
	item, err := readCalendarAttachmentParent(ctx, session, folder, key, message)
	if err != nil {
		return nil, err
	}
	if item.Type == core.AppointmentSingle {
		return nil, nil
	}
	if item.Type != core.AppointmentMaster || item.SeriesSchedule == nil {
		return nil, core.ErrUnsupported
	}
	if len(item.SeriesSchedule.Exceptions) != 0 {
		if _, ok := session.Mailbox().(core.AppointmentOccurrenceReader); !ok {
			return nil, core.ErrUnsupported
		}
	}
	result := make([]contentsValues, 0, len(item.SeriesSchedule.Exceptions))
	for number, ex := range item.SeriesSchedule.Exceptions {
		anchor, ok := calendarExceptionAnchor(item, ex.WallOriginalStart)
		if !ok || ex.WallStart.Year() < 1601 || ex.WallEnd.Year() > 9999 || anchor.Year() < 1601 ||
			anchor.Year() > 9999 || ex.WallEnd.Before(ex.WallStart) || !validMailText(ex.Subject) || len(ex.Subject) > maxHierarchyText {
			return nil, core.ErrUnsupported
		}
		row := make(contentsValues)
		putContentsValue(row, 0x0e210003, core.Integer(number))
		putContentsValue(row, 0x3001001f, core.Text(ex.Subject))
		putContentsValue(row, 0x37020102, core.Binary{})
		putContentsValue(row, 0x37050003, core.Integer(5)) // Embedded message.
		putContentsValue(row, 0x370b0003, core.Integer(-1))
		putContentsValue(row, 0x37140003, core.Integer(0))
		putContentsValue(row, exceptionReplaceTag, core.Timestamp(anchor))
		putContentsValue(row, 0x7ffa0003, core.Integer(0))
		putContentsValue(row, 0x7ffb0040, core.Timestamp(ex.WallStart))
		putContentsValue(row, 0x7ffc0040, core.Timestamp(ex.WallEnd))
		putContentsValue(row, 0x7ffd0003, core.Integer(2)) // Recurrence exception.
		putContentsValue(row, 0x7ffe000b, core.Bool(true))
		putContentsValue(row, 0x7fff000b, core.Bool(false))
		result = append(result, row)
	}
	prefix := append([]byte("EWSGo MAPI calendar exception attachment"), mailboxGUID[:]...)
	prefix = binary.LittleEndian.AppendUint64(prefix, uint64(item.Identity.Revision))
	return attachmentRecordKeys(projectedMessage{attachments: result}, prefix, key.id), ctx.Err()
}

func calendarExceptionAnchor(item core.Appointment, wall time.Time) (time.Time, bool) {
	if item.AllDay {
		return wall, true
	}
	if item.StartZone == nil {
		return time.Time{}, false
	}
	return wallAppointmentInstant(wall, *item.StartZone)
}

func (s *ramStore) readCalendarExceptionOccurrence(ctx context.Context, session core.Session, fid uint64, ref calendarExceptionRef) (core.Appointment, error) {
	key, folder, err := s.openedMessageScope(ctx, session, fid, ref.parent)
	if err != nil {
		return core.Appointment{}, err
	}
	if key.special != core.CalendarFolder {
		return core.Appointment{}, core.ErrNotFound
	}
	reader, ok := session.Mailbox().(core.AppointmentOccurrenceReader)
	if !ok {
		return core.Appointment{}, core.ErrUnsupported
	}
	native, valid := strings.CutPrefix(string(key.id), "a:")
	if !valid || native == "" {
		return core.Appointment{}, core.ErrNotFound
	}
	series := core.ID(core.AppointmentIDPrefix + native)
	item, err := reader.GetAppointmentOccurrence(ctx, folder.native, series, ref.anchor, ref.allDay)
	if err != nil {
		return core.Appointment{}, err
	}
	if item.Identity.Kind != core.AppointmentItem || item.Identity.Parent != folder.native ||
		item.SeriesID != series || item.Type != core.AppointmentException || item.AllDay != ref.allDay ||
		!item.OriginalStart.Equal(ref.anchor) || item.Identity.Revision != ref.parent.appointmentRevision {
		return core.Appointment{}, core.ErrConflict
	}
	if item.Identity.Properties[core.HasAttachments] != core.Bool(false) {
		return core.Appointment{}, core.ErrUnsupported
	}
	return item, ctx.Err()
}

func openNativeCalendarException(ctx context.Context, session core.Session, objects *mailboxObjects, input serverObject, op Operation, handles []uint32, cp uint32) []byte {
	fail := func(code uint32) []byte { return ropError(op.ID, op.Output, code) }
	if op.OpenMessage.mode != 0 {
		return fail(accessDenied)
	}
	if len(objects.objects) >= maxLiveStoreHandles || objects.allocated >= maxContextHandleAllocations {
		return fail(0x8007000e)
	}
	attachment := input.attachment
	store := input.binding.store
	key, folder, err := store.openedMessageScope(ctx, session, input.fid, attachment.message)
	if err != nil {
		return fail(attachmentError(err))
	}
	parent, err := readCalendarAttachmentParent(ctx, session, folder, key, attachment.message)
	if err != nil {
		return fail(attachmentError(err))
	}
	if parent.SeriesSchedule == nil || uint64(attachment.number) >= uint64(len(parent.SeriesSchedule.Exceptions)) {
		return fail(PropertyNotFound)
	}
	anchor, ok := calendarExceptionAnchor(parent, parent.SeriesSchedule.Exceptions[attachment.number].WallOriginalStart)
	if !ok {
		return fail(NotSupported)
	}
	ref := calendarExceptionRef{parent: attachment.message, anchor: anchor, allDay: parent.AllDay}
	item, err := store.readCalendarExceptionOccurrence(ctx, session, input.fid, ref)
	if err != nil {
		return fail(attachmentError(err))
	}
	row := messageRow{object: core.Object{Properties: core.Properties{core.Subject: core.Text(item.Subject)}}}
	reply, code := openMessageResponse(op.ID, op.Output, row, op.OpenMessage.limit)
	if code != 0 {
		return fail(code)
	}
	handle, err := objects.allocator.handle()
	if err != nil {
		return fail(0x8007000e)
	}
	address := embeddedMessageRef{rootMID: attachment.message.mid, depth: 1}
	address.path[0] = attachment.number
	mid, err := store.bindEmbeddedMessage(ctx, address, core.Integer(parent.Identity.Revision))
	if err != nil {
		return fail(storeError(err))
	}
	objects.objects[handle] = serverObject{logon: op.Logon, binding: input.binding, fid: input.fid,
		message: &openedMessage{mid: mid, codePage: cp, nativeException: &ref}}
	objects.allocated++
	handles[op.Output] = handle
	response := binary.LittleEndian.AppendUint64(append(reply[:6:6], 0), mid)
	return append(response, reply[6:]...)
}

func readNativeCalendarExceptionProperties(ctx context.Context, session core.Session, object serverObject, op Operation, diagnostic *StorePropertyDiagnostic) []byte {
	store := object.binding.store
	item, err := store.readCalendarExceptionOccurrence(ctx, session, object.fid, *object.message.nativeException)
	if err != nil {
		return ropError(op.ID, op.Input, attachmentError(err))
	}
	properties := mapAppointmentProperties(item)
	values := make(contentsValues)
	for _, field := range appointmentNamedProperties {
		if value := properties[field.key]; value != nil {
			values[field.property] = value
		}
	}
	for _, tag := range appointmentFixedProperties {
		if value := properties[core.Key{ID: tag >> 16}]; value != nil {
			putContentsValue(values, tag, value)
		}
	}
	putContentsValue(values, 0x001a001f, core.Text(calendarExceptionClass))
	putContentsValue(values, 0x0037001f, core.Text(item.Subject))
	putContentsValue(values, 0x0e1d001f, core.Text(item.Subject))
	putContentsValue(values, 0x0e1b000b, core.Bool(false))
	values[exceptionReplaceProperty] = core.Timestamp(item.OriginalStart)
	return readCalendarExceptionValues(object, op, diagnostic, values)
}
