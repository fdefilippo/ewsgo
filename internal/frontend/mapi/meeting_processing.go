// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package mapi

import (
	"context"
	"encoding/binary"

	"ewsgo/internal/core"
)

func parseMeetingProcessedSet(r *reader) (bool, error) {
	wire := r.take(9)
	if r.err != nil || binary.LittleEndian.Uint16(wire) != 7 || binary.LittleEndian.Uint16(wire[2:]) != 1 ||
		binary.LittleEndian.Uint32(wire[4:]) != meetingProcessedTag || wire[8] > 1 {
		return false, ErrMalformed
	}
	return wire[8] == 1, nil
}

func stageMeetingProcessing(objects *mailboxObjects, op Operation, handles []uint32) []byte {
	op.FAISet = faiSetRequest{{tag: meetingProcessedTag, value: core.Bool(*op.MeetingProcessedSet)}}
	return stageMeetingMessageProperties(objects, op, handles)
}

func parseMeetingMessageSet(r *reader) (faiSetRequest, error) {
	return parseMessageSetValues(r, func(r *reader, tag uint32) (core.Value, error) {
		if tag == meetingProcessedTag {
			return readContentsValue(r, uint16(tag))
		}
		if !skipScalarPropertyValue(r, uint16(tag)) {
			return nil, ErrUnsupported
		}
		return nil, r.err
	})
}

func stageMeetingMessageProperties(objects *mailboxObjects, op Operation, handles []uint32) []byte {
	object, code := objects.lookup(handles[op.Input], op.Logon)
	if code != 0 {
		return ropError(op.ID, op.Input, code)
	}
	var problems []faiPropertyProblem
	for index, value := range op.FAISet {
		code := NotSupported
		if object.message == nil || !object.message.meetingProcessEdit {
			code = accessDenied
		} else if op.ID == ropSetProperties && value.tag == meetingProcessedTag && value.value == core.Bool(true) {
			object.message.meetingProcessPending = true
			continue
		}
		problems = append(problems, faiPropertyProblem{index: uint16(index), tag: value.tag, code: code})
	}
	return propertyProblemsResponse(op.ID, op.Input, problems)
}

func saveMeetingProcessing(ctx context.Context, session core.Session, object serverObject, flags byte) error {
	mode, valid := faiSaveMode(flags)
	if !valid {
		return core.ErrInvalid
	}
	message := object.message
	row, err := object.binding.store.readOpenedMessage(ctx, session, object.fid, *message)
	if err != nil {
		return err
	}
	if nativeMeetingKind(row.object.Properties) == 0 {
		return core.ErrUnsupported
	}
	if err := message.requireContentRevision(row.object); err != nil {
		return err
	}
	if message.meetingProcessPending && row.object.Properties[core.MeetingClientProcessed] != core.Bool(true) {
		writer, ok := session.Mailbox().(core.MeetingProcessingWriter)
		if !ok {
			return core.ErrUnsupported
		}
		updated, err := writer.MarkMeetingMessageProcessed(ctx, row.object.ID, row.object.Revision)
		if err != nil {
			return err
		}
		if updated.ID != row.object.ID || updated.Parent != row.object.Parent || updated.Kind != core.Message ||
			updated.Properties[core.MeetingClientProcessed] != core.Bool(true) || message.requireContentRevision(updated) != nil {
			return core.ErrOutcomeUnknown
		}
	}
	message.meetingProcessPending = false
	message.meetingProcessEdit = mode != 1
	return nil
}
