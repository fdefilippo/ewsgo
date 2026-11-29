// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlite

import (
	"errors"
	"path/filepath"
	"testing"

	"ewsgo/internal/core"
)

func TestGroupwareProjectionRetainsCheckpointAndTypedChanges(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "groupware.db")
	store, err := Open(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	scope := core.Scope{Backend: "jmap", Account: "test"}
	const instance = "https://lab.invalid/jmap"
	box, err := store.BindMailbox(ctx, scope, instance)
	if err != nil {
		t.Fatal(err)
	}
	mail, err := store.ApplyDelta(ctx, box.MailboxID, DeltaCheckpoint{}, "mail-checkpoint", []DeltaEvent{
		{Change: core.Change{ID: "mail-one", Parent: "inbox", Kind: core.Created}, ObjectKind: core.Message},
	})
	if err != nil {
		t.Fatal(err)
	}
	projection, err := store.OpenGroupwareProjection(ctx, scope, instance)
	if err != nil {
		t.Fatal(err)
	}
	const folder core.ID = "dav:contacts"
	contact := core.GroupwareMember{ID: "contact:one", Locator: "/initial.vcf", Validator: `"v1"`}
	if err := projection.ApplyCollection(ctx, folder, core.ContactItem, core.GroupwareCheckpoint{}, "contacts-one", []core.GroupwareMember{contact}); err != nil {
		t.Fatal(err)
	}
	first, err := store.Collection(ctx, box.MailboxID, core.ContactItem, folder, CollectionCursor{}, 50)
	if err != nil || len(first.Changes) != 1 || first.Changes[0].ID != contact.ID || first.More {
		t.Fatalf("first typed snapshot: %+v, %v", first, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	projection, err = store.OpenGroupwareProjection(ctx, scope, instance)
	if err != nil {
		t.Fatal(err)
	}
	previous, err := projection.CollectionState(ctx, folder, core.ContactItem)
	if err != nil || previous.Checkpoint.Cursor != "contacts-one" || len(previous.Members) != 1 || previous.Members[0] != contact {
		t.Fatalf("durable state was not restored: %v", err)
	}

	// The resource URL changes, but the UID-derived client identity remains.
	contact.Locator, contact.Validator = "/renamed.vcf", `"v2"`
	if err := projection.ApplyCollection(ctx, folder, core.ContactItem, previous.Checkpoint, "contacts-two", []core.GroupwareMember{contact}); err != nil {
		t.Fatal(err)
	}
	if err := projection.ApplyCollection(ctx, folder, core.ContactItem, previous.Checkpoint, "contacts-stale", nil); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("stale checkpoint: got %v", err)
	}
	page, err := store.Collection(ctx, box.MailboxID, core.ContactItem, folder, first.Next, 50)
	if err != nil || len(page.Changes) != 1 || page.Changes[0].Kind != core.Updated || page.Changes[0].ID != contact.ID {
		t.Fatalf("typed delta after restart: %+v, %v", page, err)
	}
	current, err := projection.CollectionState(ctx, folder, core.ContactItem)
	if err != nil || current.Checkpoint.Cursor != "contacts-two" || len(current.Members) != 1 || current.Members[0] != contact {
		t.Fatalf("current state after rejected stale transaction: %v", err)
	}
	if err := projection.ApplyCollection(ctx, folder, core.ContactItem, current.Checkpoint, "contacts-three", nil); err != nil {
		t.Fatal(err)
	}
	deleted, err := store.Collection(ctx, box.MailboxID, core.ContactItem, folder, page.Next, 50)
	if err != nil || len(deleted.Changes) != 1 || deleted.Changes[0].Kind != core.Deleted || deleted.Changes[0].ID != contact.ID {
		t.Fatalf("typed deletion: %+v, %v", deleted, err)
	}
	if actual, err := store.DeltaCheckpoint(ctx, box.MailboxID); err != nil || actual != mail {
		t.Fatalf("DAV changed the mail checkpoint: %v, %v", actual, err)
	}
	inbox, err := store.Collection(ctx, box.MailboxID, core.Message, "inbox", CollectionCursor{}, 50)
	if err != nil || len(inbox.Changes) != 1 || inbox.Changes[0].ID != "mail-one" {
		t.Fatalf("mail collection changed: %+v, %v", inbox, err)
	}
}
