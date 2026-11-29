// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"context"
	"errors"

	"ewsgo/internal/core"
)

// RefreshCollection resumes a previously committed DAV token. Identify reads
// the logical ID from an iCalendar or vCard representation in this collection.
// An empty ID with no error means that the resource belongs to a different item class.
func (s *Session) RefreshCollection(ctx context.Context, collection Collection, folder core.ID, kind core.Kind, projection core.GroupwareProjection, identify func([]byte) (core.ID, error)) (core.GroupwareCollection, error) {
	for range 3 {
		state, err := projection.CollectionState(ctx, folder, kind)
		if err != nil {
			return core.GroupwareCollection{}, err
		}
		token, members, err := s.readChanges(ctx, collection, state, identify)
		if errors.Is(err, core.ErrResync) {
			token, members, err = s.readChanges(ctx, collection, core.GroupwareCollection{}, identify)
		}
		if err == nil {
			err = projection.ApplyCollection(ctx, folder, kind, state.Checkpoint, token, members)
		}
		if errors.Is(err, core.ErrConflict) {
			continue
		}
		if err != nil {
			return core.GroupwareCollection{}, err
		}
		return projection.CollectionState(ctx, folder, kind)
	}
	return core.GroupwareCollection{}, core.ErrConflict
}

func (s *Session) readChanges(ctx context.Context, collection Collection, baseline core.GroupwareCollection, identify func([]byte) (core.ID, error)) (core.Cursor, []core.GroupwareMember, error) {
	token := string(baseline.Checkpoint.Cursor)
	index := make(map[string]core.GroupwareMember, len(baseline.Members))
	for _, item := range baseline.Members {
		index[item.Locator] = item
	}
	for range 128 {
		page, err := s.Changes(ctx, collection, token)
		if err != nil {
			return "", nil, err
		}
		for _, change := range page.Changes {
			if change.Deleted {
				delete(index, change.Href)
				continue
			}
			if index[change.Href].Validator == change.ETag {
				continue
			}
			body, etag, err := s.Get(ctx, collection, change.Href)
			if errors.Is(err, core.ErrNotFound) || err == nil && etag != change.ETag {
				// A concurrent edit occurred after REPORT. Start again from
				// the committed token and observe the newer state.
				return "", nil, core.ErrConflict
			}
			if err != nil {
				return "", nil, err
			}
			id, err := identify(body)
			if err != nil {
				return "", nil, err
			}
			if id == "" {
				delete(index, change.Href)
				continue
			}
			index[change.Href] = core.GroupwareMember{ID: id, Locator: change.Href, Validator: etag}
		}
		if len(index) > maxRows {
			return "", nil, core.ErrLimit
		}
		token = page.Token
		if !page.More {
			members := make([]core.GroupwareMember, 0, len(index))
			for _, item := range index {
				members = append(members, item)
			}
			return core.Cursor(token), members, nil
		}
	}
	return "", nil, core.ErrLimit
}
