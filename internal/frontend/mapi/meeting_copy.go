// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package mapi

import (
	"bytes"
	"context"
	"strings"
	"time"

	"ewsgo/internal/core"
)

const messageAttachmentsTag = 0x0e13000d

// Cyrus can materialize the appointment before Outlook opens the request.
// Copying an empty attachment collection onto that same, attachment-free
// appointment requires no native write.
func copyMeetingRequestAttachments(ctx context.Context, session core.Session, source, target serverObject, request copyMessageToRequest) error {
	if len(request.included) != 1 || request.included[0] != messageAttachmentsTag {
		return core.ErrUnsupported
	}
	store := source.binding.store
	lease, err := store.reserveContentsPeak(ctx, 2*maxMailProjectionBytes)
	if err != nil {
		return err
	}
	defer lease.release()
	key, folder, err := store.openedMessageScope(ctx, session, source.fid, *source.message)
	if err != nil {
		return err
	}
	invite, err := readOpenedMessageMIME(ctx, session, folder, key, *source.message)
	if err != nil {
		return err
	}
	row, err := store.readOpenedMessage(ctx, session, target.fid, *target.message)
	if err != nil {
		return err
	}
	if row.object.Revision != target.message.appointmentRevision {
		return core.ErrConflict
	}
	if !matchesAppointmentForAttachmentCopy(invite.Properties, row.object.Properties) {
		return core.ErrUnsupported
	}
	contents, err := projectMailContents(invite)
	if err != nil {
		return err
	}
	if len(contents.attachments) != 0 {
		return core.ErrUnsupported
	}
	return ctx.Err()
}

func matchesAppointmentForAttachmentCopy(invite, appointment core.Properties) bool {
	uid, _ := invite[core.MeetingMessageUID].(core.Text)
	globalID, _ := appointment[appointmentCleanID].(core.Binary)
	organizer, _ := invite[core.FromAddress].(core.Text)
	representing, _ := appointment[core.Key{ID: 0x5d02}].(core.Text)
	start, startOK := invite[core.MeetingMessageStart].(core.Timestamp)
	end, endOK := invite[core.MeetingMessageEnd].(core.Timestamp)
	appointmentStart, _ := appointment[appointmentStartWhole].(core.Timestamp)
	appointmentEnd, _ := appointment[appointmentEndWhole].(core.Timestamp)
	sequence, hasSequence := invite[core.MeetingMessageSequence].(core.Integer)
	return nativeMeetingKind(invite) == core.MeetingRequestMessage &&
		invite[core.MeetingCalendarProcessed] == core.Bool(true) &&
		appointment[appointmentStateFlags] == core.Integer(3) &&
		appointment[core.HasAttachments] == core.Bool(false) &&
		uid != "" && len(globalID) != 0 && bytes.Equal(appointmentGlobalIdentity(string(uid)), globalID) &&
		organizer != "" && strings.EqualFold(string(organizer), string(representing)) &&
		startOK && endOK && time.Time(start).Equal(time.Time(appointmentStart)) && time.Time(end).Equal(time.Time(appointmentEnd)) &&
		hasSequence && appointment[appointmentSequence] == sequence
}
