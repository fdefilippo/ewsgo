// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"ewsgo/internal/core"
)

const maxGroupwareMembers = 20_000

type groupwareProjection struct {
	store     *Store
	mailboxID string
}

func (s *Store) OpenGroupwareProjection(ctx context.Context, scope core.Scope, instance string) (core.GroupwareProjection, error) {
	mailbox, err := s.BindMailbox(ctx, scope, instance)
	if err != nil {
		return nil, err
	}
	return &groupwareProjection{s, mailbox.MailboxID}, nil
}

func (p *groupwareProjection) CollectionState(ctx context.Context, folder core.ID, kind core.Kind) (core.GroupwareCollection, error) {
	if !validGroupwareCollection(folder, kind) {
		return core.GroupwareCollection{}, core.ErrInvalid
	}
	tx, err := p.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return core.GroupwareCollection{}, fmt.Errorf("begin groupware membership read: %w", err)
	}
	defer tx.Rollback()
	state, err := p.readCollection(ctx, tx, folder, kind)
	if err != nil {
		return core.GroupwareCollection{}, err
	}
	return state, nil
}

func validGroupwareCollection(folder core.ID, kind core.Kind) bool {
	return folder != "" && (kind == core.ContactItem || kind == core.AppointmentItem)
}

func (p *groupwareProjection) readCollection(ctx context.Context, tx *sql.Tx, folder core.ID, kind core.Kind) (core.GroupwareCollection, error) {
	var state core.GroupwareCollection
	var storedKind core.Kind
	err := tx.QueryRowContext(ctx, `
		SELECT token, sequence, item_kind FROM dav_collection_checkpoints
		WHERE mailbox_id = ? AND folder_id = ?
	`, p.mailboxID, folder).Scan(&state.Checkpoint.Cursor, &state.Checkpoint.Sequence, &storedKind)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return core.GroupwareCollection{}, fmt.Errorf("read groupware checkpoint: %w", err)
	}
	if storedKind != kind {
		return core.GroupwareCollection{}, core.ErrConflict
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT object_id, href, etag FROM dav_collection_members
		WHERE mailbox_id = ? AND folder_id = ? ORDER BY object_id
	`, p.mailboxID, folder)
	if err != nil {
		return core.GroupwareCollection{}, fmt.Errorf("read groupware membership: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var item core.GroupwareMember
		if err := rows.Scan(&item.ID, &item.Locator, &item.Validator); err != nil {
			return core.GroupwareCollection{}, fmt.Errorf("scan groupware member: %w", err)
		}
		if len(state.Members) == maxGroupwareMembers {
			return core.GroupwareCollection{}, core.ErrLimit
		}
		state.Members = append(state.Members, item)
	}
	if err := rows.Err(); err != nil {
		return core.GroupwareCollection{}, fmt.Errorf("iterate groupware membership: %w", err)
	}
	return state, nil
}

func (p *groupwareProjection) ApplyCollection(ctx context.Context, folder core.ID, kind core.Kind, expected core.GroupwareCheckpoint, cursor core.Cursor, members []core.GroupwareMember) error {
	if !validGroupwareCollection(folder, kind) || cursor == "" || len(cursor) > 4096 || expected.Sequence >= math.MaxInt64 {
		return core.ErrInvalid
	}
	if len(members) > maxGroupwareMembers {
		return core.ErrLimit
	}
	index, err := indexGroupwareMembers(members, kind)
	if err != nil {
		return err
	}
	tx, err := p.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin groupware projection: %w", err)
	}
	defer tx.Rollback()
	current, err := p.readCollection(ctx, tx, folder, kind)
	if err != nil {
		return err
	}
	if current.Checkpoint != expected {
		return core.ErrConflict
	}

	var events []core.Change
	var additions []core.GroupwareMember
	for _, existing := range current.Members {
		item, present := index[existing.ID]
		delete(index, existing.ID)
		if present && item == existing {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM dav_collection_members
			WHERE mailbox_id = ? AND folder_id = ? AND object_id = ?
		`, p.mailboxID, folder, existing.ID); err != nil {
			return fmt.Errorf("remove groupware member: %w", err)
		}
		if present {
			additions = append(additions, item)
			events = append(events, core.Change{Kind: core.Updated, ID: item.ID, Parent: folder})
		} else {
			events = append(events, core.Change{Kind: core.Deleted, ID: existing.ID, PreviousParent: folder})
		}
	}
	for _, item := range index {
		additions = append(additions, item)
		events = append(events, core.Change{Kind: core.Created, ID: item.ID, Parent: folder})
	}
	if expected.Cursor == cursor {
		if len(events) != 0 {
			return core.ErrConflict
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO dav_collection_checkpoints (mailbox_id, folder_id, item_kind, token, sequence)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (mailbox_id, folder_id)
		DO UPDATE SET token = excluded.token, sequence = excluded.sequence
	`, p.mailboxID, folder, kind, cursor, expected.Sequence+1); err != nil {
		return fmt.Errorf("write groupware checkpoint: %w", err)
	}
	for _, item := range additions {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO dav_collection_members (mailbox_id, folder_id, object_id, href, etag)
			VALUES (?, ?, ?, ?, ?)
		`, p.mailboxID, folder, item.ID, item.Locator, item.Validator); err != nil {
			return fmt.Errorf("write groupware membership: %w", err)
		}
	}
	if len(events) != 0 {
		slices.SortFunc(events, func(a, b core.Change) int { return strings.Compare(string(a.ID), string(b.ID)) })
		last, err := reserveJournalRevisions(ctx, tx, p.mailboxID, len(events))
		if err != nil {
			return err
		}
		first := last - core.Revision(len(events)-1)
		for i, event := range events {
			event.Revision = first + core.Revision(i)
			if err := appendJournalChange(ctx, tx, p.mailboxID, event, kind); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit groupware projection: %w", err)
	}
	return nil
}

func indexGroupwareMembers(members []core.GroupwareMember, kind core.Kind) (map[core.ID]core.GroupwareMember, error) {
	prefix := core.ContactIDPrefix
	if kind == core.AppointmentItem {
		prefix = core.AppointmentIDPrefix
	}
	index := make(map[core.ID]core.GroupwareMember, len(members))
	locators := make(map[string]bool, len(members))
	for _, item := range members {
		_, duplicate := index[item.ID]
		if !strings.HasPrefix(string(item.ID), prefix) || len(item.ID) <= len(prefix) || len(item.ID) > 4096 ||
			item.Locator == "" || len(item.Locator) > 4096 || item.Validator == "" || len(item.Validator) > 4096 ||
			duplicate || locators[item.Locator] {
			return nil, core.ErrInvalid
		}
		index[item.ID] = item
		locators[item.Locator] = true
	}
	return index, nil
}
