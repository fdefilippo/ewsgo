// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package jmap

import (
	"bytes"
	"context"
	"errors"
	"net/mail"

	"ewsgo/internal/core"
)

func (s *submissionMailbox) ownDraftFolder(ctx context.Context) (folder, error) {
	folders, err := s.getFolders(ctx)
	if err != nil {
		return folder{}, err
	}
	var drafts folder
	for _, f := range folders.List {
		if f.Role != "drafts" {
			continue
		}
		if drafts.ID != "" {
			return folder{}, errProtocol
		}
		drafts = f
	}
	if drafts.ID == "" || !drafts.Rights.Read {
		return folder{}, core.ErrUnsupported
	}
	return drafts, nil
}

func draftReference(raw []byte) string {
	return draftHeader(raw, core.DraftReferenceHeader)
}

func draftHeader(raw []byte, name string) string {
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	values := message.Header[name]
	if len(values) == 1 && core.ValidDraftReference(values[0]) {
		return values[0]
	}
	return ""
}

func (s *submissionMailbox) SaveMailDraft(ctx context.Context, id core.ID, expected core.Revision, raw []byte) (core.Object, error) {
	if id != "" {
		return core.Object{}, core.ErrUnsupported
	}
	reference := draftReference(raw)
	if expected != 0 || reference == "" {
		return core.Object{}, core.ErrInvalid
	}
	if int64(len(raw)) > s.maxUpload || len(raw) > core.MaxMailContentMIMEBytes {
		return core.Object{}, core.ErrLimit
	}
	drafts, err := s.ownDraftFolder(ctx)
	if err != nil {
		return core.Object{}, err
	}
	if !drafts.Rights.Add {
		return core.Object{}, core.ErrAccessDenied
	}
	blob, err := s.uploadMessage(ctx, raw)
	if err != nil {
		return core.Object{}, err
	}
	if err := ctx.Err(); err != nil {
		return core.Object{}, err
	}
	nativeID, err := s.importDraft(ctx, reference, drafts.ID, blob)
	if err != nil {
		if errors.Is(err, core.ErrSendRejected) {
			return core.Object{}, core.ErrInvalid
		}
		return core.Object{}, err
	}
	id = placementID(nativeID, drafts.ID)
	object, err := s.ReadMailMessageMIME(ctx, folderID(drafts.ID), id, false)
	if err != nil || object.Properties[core.IsDraft] != core.Bool(true) || !bytes.Equal(object.MIME, raw) {
		return core.Object{ID: id}, core.ErrOutcomeUnknown
	}
	return object, nil
}

func (s *submissionMailbox) FindMailDraftsByReference(ctx context.Context, folder core.ID, reference string) ([]core.Object, error) {
	return s.findMailDrafts(ctx, folder, core.DraftReferenceHeader, reference)
}

func (s *submissionMailbox) findMailDrafts(ctx context.Context, folder core.ID, header, reference string) ([]core.Object, error) {
	if !core.ValidDraftReference(reference) {
		return nil, core.ErrInvalid
	}
	drafts, err := s.ownDraftFolder(ctx)
	if err != nil {
		return nil, err
	}
	if folderID(drafts.ID) != folder {
		return nil, core.ErrNotFound
	}
	filter := map[string]any{"inMailbox": drafts.ID, "header": []string{header, reference}}
	const maxDraftMatches = 8
	var matches []core.Object
	err = s.scanIDs(ctx, "Email", filter, maxDraftMatches, func(ids []string) error {
		for _, id := range ids {
			object, err := s.ReadMailMessageMIME(ctx, folder, placementID(id, drafts.ID), false)
			if err != nil {
				return err
			}
			if object.Properties[core.IsDraft] == core.Bool(true) && draftHeader(object.MIME, header) == reference {
				matches = append(matches, object)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return matches, nil
}

var _ core.MailDraftWriter = (*submissionMailbox)(nil)
var _ core.MailDraftReferenceFinder = (*submissionMailbox)(nil)
