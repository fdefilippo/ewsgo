// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package jmap

import (
	"context"
	"crypto/sha256"
	"errors"

	"ewsgo/internal/core"
)

func (s *submissionMailbox) ReplaceMailDraft(ctx context.Context, folder, source core.ID, expected core.Revision, reference string, raw []byte) (core.Object, error) {
	drafts, sourceID, err := s.replacementFolder(ctx, folder, source, expected, reference)
	if err != nil {
		return core.Object{}, err
	}
	raw = core.StripDraftVersionHeader(raw)
	digest := sha256.Sum256(raw)
	mime := append([]byte(core.DraftVersionHeader+": "+reference+"\r\n"), raw...)
	if int64(len(mime)) > s.maxUpload || len(mime) > core.MaxMailContentMIMEBytes {
		return core.Object{}, core.ErrLimit
	}
	blob, err := s.uploadMessage(ctx, mime)
	if err != nil {
		return core.Object{}, err
	}
	before, err := s.getEmails(ctx, []string{sourceID})
	if err != nil {
		return core.Object{}, err
	}
	if len(before.List) != 1 || !exclusiveDraft(before.List[0], drafts.ID, expected) {
		return core.Object{}, core.ErrConflict
	}
	current := before.List[0]
	var result setResult
	err = s.call(ctx, "Email/import", map[string]any{
		"ifInState": before.State,
		"emails": map[string]any{reference: map[string]any{
			"blobId": blob, "mailboxIds": current.MailboxIDs, "keywords": current.Keywords,
			"receivedAt": current.ReceivedAt,
		}},
	}, &result)
	if errors.Is(err, core.ErrConflict) {
		return core.Object{}, err
	}
	if err != nil || result.AccountID != s.account {
		return core.Object{}, core.ErrOutcomeUnknown
	}
	target, err := result.createdID(reference)
	if errors.Is(err, core.ErrSendRejected) {
		return core.Object{}, core.ErrInvalid
	}
	if err != nil || target == sourceID {
		return core.Object{}, core.ErrOutcomeUnknown
	}
	return s.finishDraftReplacement(ctx, drafts.ID, sourceID, target, expected, reference, digest)
}

func (s *submissionMailbox) RecoverMailDraftReplacement(ctx context.Context, folder, source core.ID, expected core.Revision, reference string, digest [32]byte) (core.Object, error) {
	drafts, sourceID, err := s.replacementFolder(ctx, folder, source, expected, reference)
	if err != nil {
		return core.Object{}, err
	}
	matches, err := s.findMailDrafts(ctx, folder, core.DraftVersionHeader, reference)
	if err != nil || len(matches) != 1 || matches[0].ID == source {
		return core.Object{}, core.ErrOutcomeUnknown
	}
	targetID, mailbox, ok := placementParts(matches[0].ID)
	if !ok || mailbox != drafts.ID {
		return core.Object{}, core.ErrOutcomeUnknown
	}
	return s.finishDraftReplacement(ctx, drafts.ID, sourceID, targetID, expected, reference, digest)
}

func (s *submissionMailbox) replacementFolder(ctx context.Context, folderIDValue, source core.ID, expected core.Revision, reference string) (folder, string, error) {
	native, parent, ok := placementParts(source)
	if !ok || folderID(parent) != folderIDValue || expected == 0 || !core.ValidDraftReference(reference) {
		return folder{}, "", core.ErrInvalid
	}
	drafts, err := s.ownDraftFolder(ctx)
	if err != nil {
		return folder{}, "", err
	}
	if drafts.ID != parent || !drafts.Rights.Add || !drafts.Rights.Remove {
		return folder{}, "", core.ErrAccessDenied
	}
	return drafts, native, nil
}

func exclusiveDraft(e email, parent string, expected core.Revision) bool {
	return e.Keywords["$draft"] && len(e.MailboxIDs) == 1 && e.MailboxIDs[parent] &&
		(expected == 0 || e.object(parent).Revision == expected)
}

func (s *submissionMailbox) finishDraftReplacement(ctx context.Context, parent, source, target string, expected core.Revision, reference string, digest [32]byte) (core.Object, error) {
	current, err := s.getEmails(ctx, []string{source, target})
	if err != nil {
		return core.Object{}, core.ErrOutcomeUnknown
	}
	var old, next email
	for _, v := range current.List {
		if v.ID == source {
			old = v
		} else {
			next = v
		}
	}
	if !exclusiveDraft(next, parent, 0) || old.ID != "" && !exclusiveDraft(old, parent, expected) {
		return core.Object{}, core.ErrOutcomeUnknown
	}
	mime, err := s.downloadBlob(ctx, next.BlobID, "message.eml", "message/rfc822", next.Size)
	if err != nil || draftHeader(mime, core.DraftVersionHeader) != reference || sha256.Sum256(core.StripDraftVersionHeader(mime)) != digest {
		return core.Object{}, core.ErrOutcomeUnknown
	}
	object, err := s.mailContentsObject(ctx, next, parent)
	if err != nil {
		return core.Object{}, core.ErrOutcomeUnknown
	}
	object.MIME = mime
	if old.ID == "" {
		return object, nil
	}
	var result struct {
		AccountID, OldState, NewState string
		Destroyed                     []string
		NotDestroyed                  map[string]any
	}
	err = s.call(ctx, "Email/set", map[string]any{"ifInState": current.State, "destroy": []string{source}}, &result)
	if err != nil || result.AccountID != s.account || result.OldState != current.State || !validState(result.NewState) ||
		len(result.Destroyed) != 1 || result.Destroyed[0] != source || len(result.NotDestroyed) != 0 {
		return core.Object{}, core.ErrOutcomeUnknown
	}
	return object, nil
}

var _ core.MailDraftReplacer = (*submissionMailbox)(nil)
