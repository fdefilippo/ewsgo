// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlite

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"

	"ewsgo/internal/core"
	"ewsgo/internal/mapireplica"
)

func validMAPIDraftReplacement(p mapireplica.DraftReplacement, highWater uint64) bool {
	return p.Counter != 0 && p.Folder != 0 && p.Counter != p.Folder && max(p.Counter, p.Folder) <= highWater &&
		len(p.Source) > 0 && len(p.Source) <= 4096 && len(p.NativeFolder) > 0 && len(p.NativeFolder) <= 4096 &&
		p.Revision != 0 && core.ValidDraftReference(p.Reference) && p.Digest != ([32]byte{})
}

func loadMAPIDraftReplacements(ctx context.Context, tx *sql.Tx, mailbox string, highWater uint64) ([]mapireplica.DraftReplacement, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT counter, folder, native_folder, source, revision, reference, mime_digest
		FROM mapi_draft_replacements WHERE mailbox_id = ? ORDER BY counter LIMIT ?
	`, mailbox, mapireplica.MaxDraftReplacements+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []mapireplica.DraftReplacement
	for rows.Next() {
		var p mapireplica.DraftReplacement
		var revision, digest []byte
		if err := rows.Scan(&p.Counter, &p.Folder, &p.NativeFolder, &p.Source, &revision, &p.Reference, &digest); err != nil {
			return nil, err
		}
		if len(result) >= mapireplica.MaxDraftReplacements || len(revision) != 8 || len(digest) != len(p.Digest) {
			return nil, core.ErrInvalid
		}
		p.Revision = core.Revision(binary.LittleEndian.Uint64(revision))
		copy(p.Digest[:], digest)
		if !validMAPIDraftReplacement(p, highWater) {
			return nil, core.ErrInvalid
		}
		result = append(result, p)
	}
	return result, rows.Err()
}

func writeMAPIDraftReplacement(ctx context.Context, tx *sql.Tx, mailbox string, previous uint64, change MAPIReplicaMutation) error {
	target := change.ReplacementTarget
	if change.DraftReplacement == nil {
		if target != "" || change.CancelReplacement {
			return core.ErrInvalid
		}
		return nil
	}
	p := *change.DraftReplacement
	if !validMAPIDraftReplacement(p, previous) || len(target) > 4096 || target == p.Source ||
		target != "" && change.CancelReplacement {
		return core.ErrInvalid
	}
	revision := binary.LittleEndian.AppendUint64(nil, uint64(p.Revision))
	sourceKey := append([]byte{0}, p.Source...)
	if target == "" && !change.CancelReplacement {
		result, err := tx.ExecContext(ctx, `
			INSERT INTO mapi_draft_replacements (mailbox_id, counter, folder, native_folder, source, revision, reference, mime_digest)
			SELECT id.mailbox_id, id.counter, parent.counter, ?, ?, ?, ?, ?
			FROM mapi_object_ids AS id
			JOIN mapi_object_ids AS parent ON parent.mailbox_id = id.mailbox_id
			WHERE id.mailbox_id = ? AND id.counter = ? AND id.namespace = ? AND id.object_key = ?
			AND parent.counter = ? AND parent.namespace = ?
			AND (SELECT count(*) FROM mapi_draft_replacements WHERE mailbox_id = id.mailbox_id) < ?
			ON CONFLICT (mailbox_id, counter) DO NOTHING
		`, p.NativeFolder, p.Source, revision, p.Reference, p.Digest[:],
			mailbox, p.Counter, MAPIMessage, sourceKey, p.Folder, MAPIFolder, mapireplica.MaxDraftReplacements)
		return oneDraftReplacementRow(result, err)
	}
	result, err := tx.ExecContext(ctx, `
		DELETE FROM mapi_draft_replacements WHERE mailbox_id = ? AND counter = ?
		AND folder = ? AND native_folder = ? AND source = ? AND revision = ?
		AND reference = ? AND mime_digest = ?
	`, mailbox, p.Counter, p.Folder, p.NativeFolder, p.Source, revision, p.Reference, p.Digest[:])
	if err := oneDraftReplacementRow(result, err); err != nil || target == "" {
		return err
	}
	result, err = tx.ExecContext(ctx, `
		UPDATE mapi_object_ids SET object_key = ?
		WHERE mailbox_id = ? AND counter = ? AND namespace = ? AND object_key = ?
		AND NOT EXISTS (SELECT 1 FROM mapi_object_ids WHERE mailbox_id = ? AND namespace = ? AND object_key = ?)
	`, append([]byte{0}, target...), mailbox, p.Counter, MAPIMessage, sourceKey,
		mailbox, MAPIMessage, append([]byte{0}, target...))
	if err := oneDraftReplacementRow(result, err); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE mapi_draft_placements SET native_id = ?
		WHERE mailbox_id = ? AND counter = ? AND folder = ? AND native_folder = ? AND native_id = ?
	`, target, mailbox, p.Counter, p.Folder, p.NativeFolder, p.Source)
	return err
}

func oneDraftReplacementRow(result sql.Result, err error) error {
	if err != nil {
		return fmt.Errorf("write MAPI draft replacement: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return core.ErrConflict
	}
	return nil
}
