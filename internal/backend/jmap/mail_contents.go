// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package jmap

import (
	"context"
	"strings"

	"ewsgo/internal/core"
)

func (e email) versionedObject(mailbox string) core.Object {
	object := e.object(mailbox)
	object.Properties[core.MetadataRevision] = core.Integer(object.Revision)
	object.Properties[core.ContentRevision] = core.Integer(objectRevision(fingerprint(e.BlobID)))
	object.Properties[core.VersionedMIME] = core.Bool(true)
	return object
}

func (s *session) ReadMailContentIndex(ctx context.Context, folder core.ID) (core.MailContents, error) {
	return s.readMailContents(ctx, folder, false, core.MaxMailContentIndexItems)
}

func (s *session) ReadMailContents(ctx context.Context, folder core.ID) (core.MailContents, error) {
	return s.readMailContents(ctx, folder, true, core.MaxMailContentMessages)
}

func (s *session) readMailContents(ctx context.Context, folder core.ID, includeMIME bool, limit int) (core.MailContents, error) {
	id, ok := strings.CutPrefix(string(folder), "folder:")
	if !ok || !nativeID.MatchString(id) {
		return core.MailContents{}, core.ErrNotFound
	}
	folders, err := s.getFolders(ctx)
	if err != nil {
		return core.MailContents{}, err
	}
	if !readPermissions(folders.List)[id] {
		return core.MailContents{}, core.ErrNotFound
	}
	emails, err := s.getEmails(ctx, []string{})
	if err != nil {
		return core.MailContents{}, err
	}
	state := nativeState{Mailboxes: folders.State, Emails: emails.State}
	view := core.MailContents{Folder: folder}
	var mimeBytes int64
	err = s.scanIDs(ctx, "Email", map[string]any{"inMailbox": id}, limit, func(ids []string) error {
		page, err := s.getEmails(ctx, ids)
		if err != nil {
			return err
		}
		if page.State != state.Emails || len(page.NotFound) != 0 {
			return core.ErrConflict
		}
		for _, email := range page.List {
			if !email.MailboxIDs[id] {
				return core.ErrConflict
			}
			object, err := s.mailContentsObject(ctx, email, id)
			if err != nil {
				return err
			}
			if includeMIME {
				if email.Size > core.MaxMailContentViewBytes-mimeBytes {
					return core.ErrLimit
				}
				object.MIME, err = s.downloadBlob(ctx, email.BlobID, "message.eml", "message/rfc822", email.Size)
				if err != nil {
					return err
				}
				mimeBytes += int64(len(object.MIME))
			}
			view.Messages = append(view.Messages, object)
		}
		return nil
	})
	if err != nil {
		return core.MailContents{}, err
	}
	if err := s.fenceStates(ctx, state); err != nil {
		return core.MailContents{}, err
	}
	return view, nil
}

func (s *session) ReadMailMessageEnvelope(ctx context.Context, folder, message core.ID, deleted bool) (core.Object, error) {
	if deleted {
		return core.Object{}, core.ErrUnsupported
	}
	email, mailbox, err := s.readPlacement(ctx, message)
	if err != nil {
		return core.Object{}, err
	}
	if folderID(mailbox) != folder {
		return core.Object{}, core.ErrNotFound
	}
	return s.mailContentsObject(ctx, email, mailbox)
}

func (s *session) ReadMailMessageMIME(ctx context.Context, folder, message core.ID, deleted bool) (core.Object, error) {
	if deleted {
		return core.Object{}, core.ErrUnsupported
	}
	before, mailbox, err := s.readPlacement(ctx, message)
	if err != nil {
		return core.Object{}, err
	}
	if folderID(mailbox) != folder {
		return core.Object{}, core.ErrNotFound
	}
	mime, err := s.downloadBlob(ctx, before.BlobID, "message.eml", "message/rfc822", before.Size)
	if err != nil {
		return core.Object{}, err
	}
	after, _, err := s.readPlacement(ctx, message)
	if err != nil {
		return core.Object{}, err
	}
	if before.BlobID != after.BlobID {
		return core.Object{}, core.ErrConflict
	}
	object, err := s.mailContentsObject(ctx, after, mailbox)
	if err != nil {
		return core.Object{}, err
	}
	object.MIME = mime
	return object, nil
}
