// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package jmap

import (
	"bytes"
	"context"
	"errors"
	"net/mail"
	"strings"

	"ewsgo/internal/core"
)

func (s *submissionMailbox) AppendMailMessage(ctx context.Context, folder core.ID, raw []byte, options core.MailAppendOptions) (core.Object, error) {
	mailbox, ok := strings.CutPrefix(string(folder), "folder:")
	if !ok || !nativeID.MatchString(mailbox) || len(raw) == 0 {
		return core.Object{}, core.ErrInvalid
	}
	if int64(len(raw)) > s.maxUpload || len(raw) > core.MaxMailContentMIMEBytes {
		return core.Object{}, core.ErrLimit
	}
	if _, err := mail.ReadMessage(bytes.NewReader(raw)); err != nil {
		return core.Object{}, core.ErrInvalid
	}
	folders, err := s.readFolders(ctx, []string{mailbox})
	if err != nil {
		return core.Object{}, errors.Join(core.ErrWriteNotDispatched, err)
	}
	if len(folders.List) == 0 && len(folders.NotFound) == 1 && folders.NotFound[0] == mailbox {
		return core.Object{}, core.ErrNotFound
	}
	if len(folders.List) != 1 || folders.List[0].ID != mailbox || len(folders.NotFound) != 0 {
		return core.Object{}, errors.Join(core.ErrWriteNotDispatched, errProtocol)
	}
	if !folders.List[0].Rights.Read || !folders.List[0].Rights.Add {
		return core.Object{}, core.ErrAccessDenied
	}
	blob, err := s.uploadMessage(ctx, raw)
	if err != nil {
		return core.Object{}, errors.Join(core.ErrWriteNotDispatched, err)
	}
	if err := ctx.Err(); err != nil {
		return core.Object{}, errors.Join(core.ErrWriteNotDispatched, err)
	}
	keywords := make(map[string]bool, 2)
	if options.Read {
		keywords["$seen"] = true
	}
	if options.Flagged {
		keywords["$flagged"] = true
	}
	const key = "message"
	result, err := s.importEmail(ctx, key, mailbox, blob, keywords)
	if err != nil {
		return core.Object{}, err
	}
	if len(result.Created) == 0 && len(result.NotCreated) == 1 {
		switch result.NotCreated[key].Type {
		case "alreadyExists":
			return core.Object{}, core.ErrConflict
		case "forbidden":
			return core.Object{}, core.ErrAccessDenied
		case "overQuota", "tooLarge":
			return core.Object{}, core.ErrLimit
		}
	}
	nativeID, err := result.createdID(key)
	if errors.Is(err, core.ErrSendRejected) {
		return core.Object{}, core.ErrInvalid
	}
	if err != nil {
		return core.Object{}, err
	}
	id := placementID(nativeID, mailbox)
	stored, err := s.ReadMailMessageMIME(ctx, folder, id, false)
	if err != nil || stored.ID != id || stored.Properties[core.IsDraft] != core.Bool(false) ||
		stored.Properties[core.IsRead] != core.Bool(options.Read) ||
		(stored.Properties[core.IsFlagged] == core.Bool(true)) != options.Flagged || !bytes.Equal(stored.MIME, raw) {
		return core.Object{ID: id, Kind: core.Message}, errors.Join(core.ErrOutcomeUnknown, err)
	}
	return stored, nil
}

var _ core.MailMessageAppender = (*submissionMailbox)(nil)
var _ core.MailMessageAppender = (*groupwareSubmissionMailbox)(nil)
