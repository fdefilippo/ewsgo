// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import "context"

// GroupwareCheckpoint is one collection's resumable backend position.
// Sequence detects concurrent replacement even when a backend reuses a token.
type GroupwareCheckpoint struct {
	Cursor   Cursor
	Sequence uint64
}

func (GroupwareCheckpoint) String() string { return "groupware checkpoint [redacted]" }

// GroupwareMember stores the last verified native locator and revision of a
// logical item. The caller must still authorize use of the locator.
type GroupwareMember struct {
	ID        ID
	Locator   string
	Validator string
}

type GroupwareCollection struct {
	Checkpoint GroupwareCheckpoint
	Members    []GroupwareMember
}

// GroupwareProjection commits an already verified collection membership and
// its cursor together. Applying an incomplete enumeration would discard
// members, so callers must merge deltas or finish a snapshot before applying.
type GroupwareProjection interface {
	CollectionState(context.Context, ID, Kind) (GroupwareCollection, error)
	ApplyCollection(context.Context, ID, Kind, GroupwareCheckpoint, Cursor, []GroupwareMember) error
}

type GroupwareProjectionStore interface {
	OpenGroupwareProjection(context.Context, Scope, string) (GroupwareProjection, error)
}

// GroupwareSync refreshes one typed item collection from its native service.
type GroupwareSync interface {
	RefreshGroupware(context.Context, ID, Kind) error
}
