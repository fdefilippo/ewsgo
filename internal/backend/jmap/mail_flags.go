// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package jmap

import (
	"context"
	"encoding/json"
	"errors"

	"ewsgo/internal/core"
)

const readReceiptHeaderProperty = "header:Disposition-Notification-To:asRaw"
const meetingProcessedKeyword = "ewsgo-meeting-processed"

func (s *session) SetMailFlag(ctx context.Context, id core.ID, expected core.Revision, flag core.MailFlag, value bool) (core.Object, error) {
	switch flag {
	case core.MailFlagRead:
		return s.setMailKeyword(ctx, id, expected, "$seen", value, false)
	case core.MailFlagMarked:
		return s.setMailKeyword(ctx, id, expected, "$flagged", value, false)
	default:
		return core.Object{}, core.ErrUnsupported
	}
}

func (s *session) MarkMailRead(ctx context.Context, id core.ID, expected core.Revision, suppressReceipt bool) (core.Object, error) {
	return s.setMailKeyword(ctx, id, expected, "$seen", true, !suppressReceipt)
}

func (s *session) MarkMeetingMessageProcessed(ctx context.Context, id core.ID, expected core.Revision) (core.Object, error) {
	return s.setMailKeyword(ctx, id, expected, meetingProcessedKeyword, true, false)
}

func (s *session) setMailKeyword(ctx context.Context, id core.ID, expected core.Revision, keyword string, value, checkReceipt bool) (core.Object, error) {
	native, mailbox, ok := placementParts(id)
	if !ok || expected == 0 {
		return core.Object{}, core.ErrInvalid
	}
	folders, err := s.readFolders(ctx, []string{mailbox})
	if err != nil {
		return core.Object{}, err
	}
	if len(folders.List) == 0 && len(folders.NotFound) == 1 && folders.NotFound[0] == mailbox {
		return core.Object{}, core.ErrNotFound
	}
	if len(folders.List) != 1 || folders.List[0].ID != mailbox || len(folders.NotFound) != 0 {
		return core.Object{}, errProtocol
	}
	if !folders.List[0].Rights.Read {
		return core.Object{}, core.ErrNotFound
	}
	var properties []string
	if checkReceipt {
		properties = []string{readReceiptHeaderProperty}
	}
	before, err := s.getEmails(ctx, []string{native}, properties...)
	if err != nil {
		return core.Object{}, err
	}
	if len(before.List) != 1 || !before.List[0].MailboxIDs[mailbox] {
		return core.Object{}, core.ErrNotFound
	}
	current := before.List[0]
	object := current.versionedObject(mailbox)
	if object.Revision != expected {
		return core.Object{}, core.ErrConflict
	}
	if keyword == meetingProcessedKeyword {
		meeting, err := s.meetingProperties(ctx, current, mailbox)
		if err != nil {
			return core.Object{}, err
		}
		if meeting[core.MeetingMessageType] == nil {
			return core.Object{}, core.ErrUnsupported
		}
	}
	if current.Keywords[keyword] == value {
		return object, nil
	}
	// RFC 8621 keyword updates do not send MDNs. A pending receipt needs
	// the separate RFC 9007 operation when the caller permits receipts.
	if checkReceipt && !current.Keywords["$mdnsent"] && string(current.ReceiptHeader) != "null" {
		return core.Object{}, core.ErrUnsupported
	}
	var patchValue any
	if value {
		patchValue = true
	}
	request := map[string]any{
		"ifInState": before.State,
		"update":    map[string]any{native: map[string]any{"keywords/" + keyword: patchValue}},
	}
	if err := ctx.Err(); err != nil {
		return core.Object{}, err
	}
	var result struct {
		AccountID, OldState, NewState string
		Updated                       map[string]json.RawMessage
		NotUpdated                    map[string]struct{ Type string }
	}
	err = s.call(ctx, "Email/set", request, &result)
	if errors.Is(err, core.ErrConflict) || errors.Is(err, core.ErrAccessDenied) {
		return core.Object{}, err
	}
	if err != nil || result.AccountID != s.account || result.OldState != before.State || !validState(result.NewState) {
		return core.Object{}, errors.Join(core.ErrOutcomeUnknown, err)
	}
	if len(result.Updated) == 0 && len(result.NotUpdated) == 1 {
		switch result.NotUpdated[native].Type {
		case "notFound":
			return core.Object{}, core.ErrNotFound
		case "forbidden":
			return core.Object{}, core.ErrAccessDenied
		}
	}
	if len(result.Updated) != 1 || result.Updated[native] == nil || len(result.NotUpdated) != 0 {
		return core.Object{}, core.ErrOutcomeUnknown
	}
	after, err := s.getEmails(ctx, []string{native})
	if err != nil || len(after.List) != 1 || !after.List[0].MailboxIDs[mailbox] || after.List[0].BlobID != current.BlobID ||
		after.List[0].Keywords[keyword] != value {
		return core.Object{ID: id, Kind: core.Message}, errors.Join(core.ErrOutcomeUnknown, err)
	}
	return after.List[0].versionedObject(mailbox), nil
}

var _ core.MailFlagWriter = (*session)(nil)
var _ core.MailReadWriter = (*session)(nil)
var _ core.MeetingProcessingWriter = (*session)(nil)
