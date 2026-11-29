// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"ewsgo/internal/core"
)

// Contacts binds one authenticated personal address book to its durable
// collection projection.
type Contacts struct {
	session    *Session
	collection Collection
	folder     core.ID
	projection core.GroupwareProjection
	mu         sync.Mutex
	state      *core.GroupwareCollection
}

func NewContacts(session *Session, collection Collection, folder core.ID, projection core.GroupwareProjection) (*Contacts, error) {
	if session == nil || collection.session != session || session.client.kind != AddressBook || folder == "" || projection == nil {
		return nil, core.ErrInvalid
	}
	return &Contacts{session: session, collection: collection, folder: folder, projection: projection}, nil
}

func groupwareID(prefix string, folder core.ID, uid string) core.ID {
	key := sha256.Sum256([]byte(string(folder) + "\x00" + uid))
	return core.ID(prefix + hex.EncodeToString(key[:]))
}

func groupwareObject(id, folder core.ID, kind core.Kind, etag string) core.Object {
	hash := sha256.Sum256([]byte(etag))
	revision := core.Revision(max(1, binary.BigEndian.Uint64(hash[:8])&math.MaxInt64))
	return core.Object{ID: id, Parent: folder, Kind: kind, Revision: revision, Properties: core.Properties{
		core.MetadataRevision: core.Integer(revision), core.ContentRevision: core.Integer(revision),
	}}
}

func (c *Contacts) identify(body []byte) (core.ID, error) {
	card, err := parseCard(body)
	if err != nil {
		return "", err
	}
	if card.group() {
		return "", nil
	}
	return groupwareID(core.ContactIDPrefix, c.folder, card.uid), nil
}

func (c *Contacts) Refresh(ctx context.Context) (core.GroupwareCollection, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != nil {
		return *c.state, nil
	}
	state, err := c.session.RefreshCollection(ctx, c.collection, c.folder, core.ContactItem, c.projection, c.identify)
	if err == nil {
		c.state = &state
	}
	return state, err
}

func (c *Contacts) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state = nil
}

func (c *Contacts) List(ctx context.Context) ([]core.Contact, error) {
	state, err := c.Refresh(ctx)
	if err != nil {
		return nil, err
	}
	contacts := make([]core.Contact, 0, len(state.Members))
	for _, member := range state.Members {
		contact, err := c.read(ctx, member)
		if errors.Is(err, core.ErrUnsupported) {
			continue
		}
		if err != nil {
			return nil, err
		}
		contacts = append(contacts, contact)
	}
	return contacts, nil
}

func (c *Contacts) member(ctx context.Context, id core.ID) (core.GroupwareMember, error) {
	if id == "" {
		return core.GroupwareMember{}, core.ErrInvalid
	}
	state, err := c.Refresh(ctx)
	if err != nil {
		return core.GroupwareMember{}, err
	}
	for _, member := range state.Members {
		if member.ID == id {
			return member, nil
		}
	}
	return core.GroupwareMember{}, core.ErrNotFound
}

func (c *Contacts) Get(ctx context.Context, id core.ID) (core.Contact, error) {
	member, err := c.member(ctx, id)
	if err != nil {
		return core.Contact{}, err
	}
	return c.read(ctx, member)
}

func (c *Contacts) read(ctx context.Context, member core.GroupwareMember) (core.Contact, error) {
	card, etag, err := c.getCard(ctx, member)
	if err != nil {
		return core.Contact{}, err
	}
	return c.project(card, member.ID, etag)
}

func (c *Contacts) getCard(ctx context.Context, member core.GroupwareMember) (vcard, string, error) {
	resource, err := c.session.readResource(ctx, c.collection, member.Locator)
	if err != nil {
		return vcard{}, "", err
	}
	card, err := parseCard(resource.body)
	if err != nil {
		return vcard{}, "", err
	}
	if groupwareID(core.ContactIDPrefix, c.folder, card.uid) != member.ID {
		return vcard{}, "", core.ErrConflict
	}
	if resource.etag == "" {
		return vcard{}, "", errDAVResponse
	}
	card.modified, _ = http.ParseTime(resource.lastModified)
	return card, resource.etag, nil
}

func (c *Contacts) project(card vcard, id core.ID, etag string) (core.Contact, error) {
	contact, err := card.contact()
	if err != nil {
		return core.Contact{}, err
	}
	contact.Identity = groupwareObject(id, c.folder, core.ContactItem, etag)
	if !card.modified.IsZero() {
		contact.Identity.Properties[core.LastModifiedAt] = core.Timestamp(card.modified)
	}
	for _, format := range []string{"20060102T150405Z", time.RFC3339} {
		if modified, err := time.Parse(format, contentValue(card.lines, "REV")); err == nil {
			contact.Identity.Properties[core.LastModifiedAt] = core.Timestamp(modified)
			break
		}
	}
	if reference, ok := strings.CutPrefix(card.uid, contactReferencePrefix); ok && len(reference) == 32 {
		if _, err := hex.Decode(contact.ImportReference[:], []byte(reference)); err != nil {
			contact.ImportReference = [16]byte{}
		}
	}
	return contact, nil
}

func (c *Contacts) Create(ctx context.Context, patch core.ContactPatch) (core.Contact, error) {
	return c.create(ctx, "urn:ewsgo:contact:"+rand.Text(), patch)
}

const contactReferencePrefix = "urn:ewsgo:contact-ref:"

func contactReferenceUID(reference [16]byte) string {
	return contactReferencePrefix + hex.EncodeToString(reference[:])
}

func (c *Contacts) CreateWithReference(ctx context.Context, patch core.ContactPatch, reference [16]byte) (core.Contact, error) {
	if reference == ([16]byte{}) {
		return core.Contact{}, core.ErrInvalid
	}
	return c.create(ctx, contactReferenceUID(reference), patch)
}

func (c *Contacts) FindByReference(ctx context.Context, reference [16]byte) (core.Contact, error) {
	if reference == ([16]byte{}) {
		return core.Contact{}, core.ErrInvalid
	}
	return c.Get(ctx, groupwareID(core.ContactIDPrefix, c.folder, contactReferenceUID(reference)))
}

func (c *Contacts) create(ctx context.Context, uid string, patch core.ContactPatch) (core.Contact, error) {
	card := newCard(uid)
	if err := card.apply(patch); err != nil {
		return core.Contact{}, err
	}
	id := groupwareID(core.ContactIDPrefix, c.folder, uid)
	member := core.GroupwareMember{ID: id, Locator: c.collection.Href + string(id[len(core.ContactIDPrefix):]) + ".vcf"}
	_, err := c.session.Put(ctx, c.collection, member.Locator, "", encodeLines(card.lines))
	c.invalidate()
	if err != nil && !errors.Is(err, core.ErrConflict) && !errors.Is(err, core.ErrOutcomeUnknown) {
		return core.Contact{}, err
	}
	actual, readErr := c.read(ctx, member)
	if readErr != nil {
		if errors.Is(err, core.ErrConflict) {
			return core.Contact{}, err
		}
		// The UID may already have been stored even if the response was lost.
		// The caller can use the assigned ID or the import reference to observe it.
		return core.Contact{Identity: core.Object{ID: id, Parent: c.folder, Kind: core.ContactItem}}, core.ErrOutcomeUnknown
	}
	if err != nil {
		expected, projectErr := card.contact()
		if projectErr != nil || !matchesContactPatch(actual, expected, patch) {
			return core.Contact{}, err
		}
	}
	return actual, nil
}

func (c *Contacts) Update(ctx context.Context, expected core.Contact, patch core.ContactPatch) (core.Contact, error) {
	if expected.Identity.Parent != c.folder || expected.Identity.Kind != core.ContactItem || expected.Identity.Revision == 0 {
		return core.Contact{}, core.ErrInvalid
	}
	member, err := c.member(ctx, expected.Identity.ID)
	if err != nil {
		return core.Contact{}, err
	}
	card, etag, err := c.getCard(ctx, member)
	if err != nil {
		return core.Contact{}, err
	}
	current, err := c.project(card, member.ID, etag)
	if err != nil {
		return core.Contact{}, err
	}
	if current.Identity.Revision != expected.Identity.Revision {
		return core.Contact{}, core.ErrConflict
	}
	if !StrongETag(etag) {
		return core.Contact{}, core.ErrUnsupported
	}
	if err := card.apply(patch); err != nil {
		return core.Contact{}, err
	}
	card.markModified()
	_, err = c.session.Put(ctx, c.collection, member.Locator, etag, encodeLines(card.lines))
	c.invalidate()
	if err != nil && !errors.Is(err, core.ErrOutcomeUnknown) {
		return core.Contact{}, err
	}
	updated, readErr := c.read(ctx, member)
	if readErr != nil {
		return core.Contact{Identity: current.Identity}, core.ErrOutcomeUnknown
	}
	wanted, projectErr := card.contact()
	if projectErr != nil || !matchesContactPatch(updated, wanted, patch) {
		return core.Contact{Identity: current.Identity}, core.ErrOutcomeUnknown
	}
	return updated, nil
}

func matchesContactPatch(actual, expected core.Contact, patch core.ContactPatch) bool {
	a, e := contactFields(&actual), contactFields(&expected)
	for field := range patch {
		if a[field] == nil || e[field] == nil || *a[field] != *e[field] {
			return false
		}
	}
	return true
}
