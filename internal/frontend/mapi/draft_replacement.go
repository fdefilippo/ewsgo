// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package mapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/mail"
	"time"

	"ewsgo/internal/core"
	"ewsgo/internal/mapireplica"
)

func (s *ramStore) loadDraftReplacements(pending []mapireplica.DraftReplacement) error {
	if len(pending) > mapireplica.MaxDraftReplacements {
		return core.ErrLimit
	}
	if len(pending) == 0 {
		return nil
	}
	s.draftReplacements = make(map[uint64]mapireplica.DraftReplacement, len(pending))
	for _, p := range pending {
		mid := folderID(p.Counter)
		if _, exists := s.draftReplacements[mid]; exists || !s.validDraftBinding(p) {
			return core.ErrInvalid
		}
		s.draftReplacements[mid] = p
	}
	return nil
}

// With mu held, restrict a replacement to its original MAPI MID and folder.
func (s *ramStore) validDraftBinding(p mapireplica.DraftReplacement) bool {
	mid, fid := folderID(p.Counter), folderID(p.Folder)
	key := messageKey{id: p.Source}
	if s.byMID[mid] != key || s.byMessage[key] != mid {
		return false
	}
	folder := s.byFID[fid]
	if folder == (folderKey{role: Outbox}) {
		entry := s.outboxDrafts[p.Source]
		return entry.folder == p.NativeFolder && entry.revision == 0 && !entry.sending
	}
	return folder.native == p.NativeFolder && folder.native != "" && s.outboxDrafts[p.Source].folder == ""
}

func (s *ramStore) claimDraftReplacement(ctx context.Context, p mapireplica.DraftReplacement) (mapireplica.DraftReplacement, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.durable.store == nil {
		return p, false, core.ErrUnsupported
	}
	if !s.validDraftBinding(p) {
		return p, false, core.ErrConflict
	}
	mid := folderID(p.Counter)
	if previous, exists := s.draftReplacements[mid]; exists {
		if p.Folder != previous.Folder || p.NativeFolder != previous.NativeFolder ||
			p.Source != previous.Source || p.Revision != previous.Revision || p.Digest != previous.Digest {
			return p, false, core.ErrConflict
		}
		return previous, false, nil
	}
	if len(s.draftReplacements) >= mapireplica.MaxDraftReplacements {
		return p, false, core.ErrLimit
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return p, false, err
	}
	p.Reference = hex.EncodeToString(token[:])
	if err := s.advanceReplicaLocked(ctx, mapireplica.Mutation{DraftReplacement: &p}); err != nil {
		return p, false, err
	}
	if s.draftReplacements == nil {
		s.draftReplacements = make(map[uint64]mapireplica.DraftReplacement)
	}
	s.draftReplacements[mid] = p
	return p, true, nil
}

func (s *ramStore) finishDraftReplacement(ctx context.Context, p mapireplica.DraftReplacement, target core.ID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	mid := folderID(p.Counter)
	to := messageKey{id: target}
	if s.draftReplacements[mid] != p || !s.validDraftBinding(p) || target == p.Source || s.byMessage[to] != 0 {
		return core.ErrConflict
	}
	if err := s.advanceReplicaLocked(ctx, mapireplica.Mutation{
		DraftReplacement: &p, ReplacementTarget: target, CancelReplacement: target == "",
	}); err != nil {
		return err
	}
	delete(s.draftReplacements, mid)
	if target != "" {
		from := messageKey{id: p.Source}
		delete(s.byMessage, from)
		s.byMessage[to], s.byMID[mid] = mid, to
		if version, exists := s.messages[from]; exists {
			delete(s.messages, from)
			s.messages[to] = version
		}
		if entry, exists := s.outboxDrafts[p.Source]; exists {
			delete(s.outboxDrafts, p.Source)
			s.outboxDrafts[target] = entry
			s.localNotifications.publish(objectNotification{
				flag: notifyModified | notifyMessage, fid: folderID(p.Folder), mid: mid,
			})
		}
	}
	return nil
}

func (d *mailDraft) replaceDraft(ctx context.Context, replacer core.MailDraftReplacer) (core.Object, error) {
	mime := core.StripDraftVersionHeader(d.staged.MIME)
	p, dispatch, err := d.store.claimDraftReplacement(ctx, mapireplica.DraftReplacement{
		Counter: folderGlobalCount(d.mid), Folder: folderGlobalCount(d.fid),
		NativeFolder: d.folder, Source: d.staged.ID, Revision: d.staged.Revision, Digest: sha256.Sum256(mime),
	})
	if err != nil {
		return core.Object{}, err
	}
	d.replacement = p
	if !dispatch {
		return d.store.recoverDraftReplacement(ctx, replacer, p)
	}
	o, err := replacer.ReplaceMailDraft(ctx, p.NativeFolder, p.Source, p.Revision, p.Reference, mime)
	if err != nil && !errors.Is(err, core.ErrOutcomeUnknown) {
		commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if cancelErr := d.store.finishDraftReplacement(commit, p, ""); cancelErr != nil {
			return core.Object{}, errors.Join(core.ErrOutcomeUnknown, cancelErr)
		}
		return core.Object{}, err
	}
	if err != nil {
		return core.Object{}, err
	}
	return d.store.acknowledgeDraftReplacement(ctx, p, o)
}

// With contentsMu held, allow a retry to find the version a folder observation
// has already committed. It still has to prove that the new version is its own.
func (d *mailDraft) replacementTarget() core.ID {
	if !d.uncertain || d.replacement.Reference == "" {
		return d.staged.ID
	}
	d.store.mu.Lock()
	defer d.store.mu.Unlock()
	key := d.store.byMID[d.mid]
	if key.id != "" && key == (messageKey{id: key.id}) && d.store.byMessage[key] == d.mid {
		return key.id
	}
	return d.staged.ID
}

func (d *mailDraft) readReconciledDraft(ctx context.Context, box core.Mailbox, target core.ID) (core.Object, error) {
	reader, ok := box.(core.MailMessageMIMEReader)
	if !ok {
		return core.Object{}, core.ErrOutcomeUnknown
	}
	o, err := reader.ReadMailMessageMIME(ctx, d.folder, target, false)
	if err != nil || o.ID != target || !matchesDraftReplacement(d.replacement, o) {
		return core.Object{}, errors.Join(core.ErrOutcomeUnknown, err)
	}
	return o, nil
}

func matchesDraftReplacement(p mapireplica.DraftReplacement, o core.Object) bool {
	if !validSavedMailDraft(o, p.NativeFolder) || o.ID == p.Source {
		return false
	}
	message, err := mail.ReadMessage(bytes.NewReader(o.MIME))
	if err != nil {
		return false
	}
	references := message.Header[core.DraftVersionHeader]
	return len(references) == 1 && references[0] == p.Reference &&
		sha256.Sum256(core.StripDraftVersionHeader(o.MIME)) == p.Digest
}

func (s *ramStore) acknowledgeDraftReplacement(ctx context.Context, p mapireplica.DraftReplacement, o core.Object) (core.Object, error) {
	if !matchesDraftReplacement(p, o) {
		return core.Object{}, core.ErrOutcomeUnknown
	}
	commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.finishDraftReplacement(commit, p, o.ID); err != nil {
		return core.Object{}, errors.Join(core.ErrOutcomeUnknown, err)
	}
	return o, nil
}

func (s *ramStore) recoverDraftReplacement(ctx context.Context, replacer core.MailDraftReplacer, p mapireplica.DraftReplacement) (core.Object, error) {
	o, err := replacer.RecoverMailDraftReplacement(ctx, p.NativeFolder, p.Source, p.Revision, p.Reference, p.Digest)
	if err != nil {
		return core.Object{}, errors.Join(core.ErrOutcomeUnknown, err)
	}
	return s.acknowledgeDraftReplacement(ctx, p, o)
}

// Resolve replacements before a folder snapshot can assign a new MID to a
// replacement or treat the absent old native ID as a deletion.
func (s *ramStore) recoverDraftReplacements(ctx context.Context, box core.Mailbox, folder core.ID) error {
	s.mu.Lock()
	var pending []mapireplica.DraftReplacement
	for _, p := range s.draftReplacements {
		if p.NativeFolder == folder {
			pending = append(pending, p)
		}
	}
	s.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	replacer, ok := box.(core.MailDraftReplacer)
	if !ok {
		return core.ErrOutcomeUnknown
	}
	for _, p := range pending {
		if _, err := s.recoverDraftReplacement(ctx, replacer, p); err != nil {
			return err
		}
	}
	return nil
}
