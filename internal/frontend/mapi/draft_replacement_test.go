// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package mapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"

	"ewsgo/internal/core"
	"ewsgo/internal/mapireplica"
)

type draftReplacementMailbox struct {
	*messageFixtureMailbox
	writes, recoveries int
	reference          string
}

func (b *draftReplacementMailbox) ReplaceMailDraft(_ context.Context, folder, source core.ID, revision core.Revision, reference string, raw []byte) (core.Object, error) {
	b.writes++
	previous := b.objects[0]
	if previous.Parent != folder || previous.ID != source || previous.Revision != revision {
		return core.Object{}, core.ErrConflict
	}
	b.reference = reference
	next := messageTestObject("replacement", folder)
	next.Revision = 2 // Native revisions are opaque and can decrease.
	next.Properties[core.MetadataRevision] = core.Integer(next.Revision)
	next.Properties[core.IsDraft] = core.Bool(true)
	next.MIME = append([]byte(core.DraftVersionHeader+": "+reference+"\r\n"), raw...)
	b.objects = append(b.objects, next)
	return core.Object{}, core.ErrOutcomeUnknown
}

func (b *draftReplacementMailbox) RecoverMailDraftReplacement(_ context.Context, folder, source core.ID, revision core.Revision, reference string, digest [32]byte) (core.Object, error) {
	b.recoveries++
	old, next := b.objects[0], b.objects[1]
	if old.ID != source || old.Revision != revision || next.Parent != folder || b.reference != reference ||
		sha256.Sum256(core.StripDraftVersionHeader(next.MIME)) != digest {
		return core.Object{}, core.ErrConflict
	}
	b.objects = []core.Object{next}
	return next, nil
}

func (b *draftReplacementMailbox) ReadMailMessageMIME(_ context.Context, folder, id core.ID, _ bool) (core.Object, error) {
	for _, object := range b.objects {
		if object.Parent == folder && object.ID == id {
			return object, nil
		}
	}
	return core.Object{}, core.ErrNotFound
}

func TestDraftReplacementRecoversMIDAfterRestart(t *testing.T) {
	f, native := newContentsDownloadFixture(t)
	reopen := sqliteExecuteFixture(t, f)
	const drafts core.ID = "native-drafts"
	native.page.Objects = append(native.page.Objects, core.Object{
		ID: drafts, Parent: native.Root(), Kind: core.Folder,
		Properties: core.Properties{core.DisplayName: core.Text("Drafts"), core.WellKnown: core.Text("drafts")},
	})
	old := messageTestObject("old-draft", drafts)
	old.Properties[core.IsDraft] = core.Bool(true)
	native.objects = []core.Object{old}
	box := &draftReplacementMailbox{messageFixtureMailbox: native}
	f.session = &testSession{box}
	db := reopen()
	ctx := t.Context()
	store := replicaStore(t, f)
	folders, err := store.assign(ctx, []folderKey{{native: drafts}})
	if err != nil {
		t.Fatal(err)
	}
	fid := folders[0]
	before, err := store.observeMailMessages(ctx, f.session, fid)
	if err != nil || len(before.messages) != 1 {
		t.Fatalf("cannot observe original draft: %v", err)
	}
	row := before.messages[0]
	d := &mailDraft{store: store, fid: fid, mid: row.mid, folder: drafts, staged: old, dirty: true}
	d.staged.MIME = []byte("From: synthetic@example.invalid\r\n\r\nEdited body")
	if _, err := d.save(ctx, f.session, 2); !errors.Is(err, core.ErrOutcomeUnknown) || len(box.objects) != 2 || box.writes != 1 {
		t.Fatalf("lost import response was not retained for recovery: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = reopen()
	store = replicaStore(t, f)
	after, err := store.observeMailMessages(ctx, f.session, fid)
	if err != nil || len(after.messages) != 1 || len(after.known) != 1 {
		t.Fatalf("reconciled folder did not contain exactly one draft: %v", err)
	}
	current := after.messages[0]
	if current.mid != row.mid || current.sourceKey != row.sourceKey || current.cn <= row.cn ||
		current.object.ID != "replacement" || len(box.objects) != 1 || box.writes != 1 || box.recoveries != 1 {
		t.Fatal("recovery changed the MID or replayed the import")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopen()
	after, err = replicaStore(t, f).observeMailMessages(ctx, f.session, fid)
	if err != nil || len(after.messages) != 1 || after.messages[0].mid != current.mid ||
		after.messages[0].cn != current.cn || box.recoveries != 1 {
		t.Fatalf("acknowledged replacement did not survive restart: %v", err)
	}
}

func TestOutboxDraftSaveAdoptsReconciledReplacement(t *testing.T) {
	f, native := newContentsDownloadFixture(t)
	reopen := sqliteExecuteFixture(t, f)
	reopen()
	const drafts core.ID = "native-drafts"
	native.page.Objects = append(native.page.Objects, core.Object{
		ID: drafts, Parent: native.Root(), Kind: core.Folder,
		Properties: core.Properties{core.DisplayName: core.Text("Drafts"), core.WellKnown: core.Text("drafts")},
	})
	box := &draftReplacementMailbox{messageFixtureMailbox: native}
	f.session = &testSession{box}
	ctx := t.Context()
	store := replicaStore(t, f)
	fid := store.outboxFID()
	const reference = "000102030405060708090a0b0c0d0e0f"
	store.mu.Lock()
	mid, err := store.stageIDLocked(ctx, mapireplica.Message)
	if err != nil {
		store.mu.Unlock()
		t.Fatal(err)
	}
	store.pendingMailDrafts = map[string]pendingMailDraft{reference: {mid: mid, fid: fid, folder: drafts}}
	store.mu.Unlock()
	if err := store.setDraftDispatched(ctx, reference, true); err != nil {
		t.Fatal(err)
	}
	old := messageTestObject("old-draft", drafts)
	old.Properties[core.IsDraft] = core.Bool(true)
	box.objects = []core.Object{old}
	if err := store.bindMailDraft(ctx, fid, mid, old.ID, reference); err != nil {
		t.Fatal(err)
	}
	d := &mailDraft{store: store, fid: fid, mid: mid, folder: drafts, staged: old, dirty: true, outbox: true}
	d.staged.MIME = []byte("From: synthetic@example.invalid\r\n\r\nEdited body")
	if _, err := d.save(ctx, f.session, 2); !errors.Is(err, core.ErrOutcomeUnknown) {
		t.Fatalf("lost response returned %v", err)
	}
	visible := map[core.ID]hierarchyNode{drafts: {}}
	created := NotificationEvent{Change: core.Change{Kind: core.Created, ID: "replacement", Parent: drafts}, ObjectKind: core.Message}
	deleted := NotificationEvent{Change: core.Change{Kind: core.Deleted, ID: old.ID, PreviousParent: drafts}, ObjectKind: core.Message}
	for _, event := range []NotificationEvent{created, deleted} {
		if _, err := store.projectObjectNotification(ctx, event, visible, true); !errors.Is(err, core.ErrOutcomeUnknown) {
			t.Fatalf("journal exposed an unacknowledged draft replacement: %v", err)
		}
	}
	head := store.localNotifications.head
	view, err := store.observeMailMessages(ctx, f.session, fid)
	if err != nil || len(view.messages) != 1 || view.messages[0].mid != mid || view.messages[0].object.ID != "replacement" {
		t.Fatalf("Outbox did not reconcile the original MID: %v", err)
	}
	for _, event := range []NotificationEvent{created, deleted} {
		if _, err := store.projectObjectNotification(ctx, event, visible, true); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("journal leaked a native event for a virtual Outbox draft: %v", err)
		}
	}
	got, err := d.save(ctx, f.session, 2)
	if err != nil || got != mid || d.staged.ID != "replacement" || d.dirty || box.writes != 1 || box.recoveries != 1 {
		t.Fatalf("open editor did not adopt the reconciled draft: MID %x, writes %d, recoveries %d, err %v", got, box.writes, box.recoveries, err)
	}
	if store.localNotifications.head != head+1 {
		t.Fatal("reconciliation and retry must publish exactly one Outbox change")
	}
}
