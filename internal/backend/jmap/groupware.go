// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package jmap

import (
	"context"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
	"time"

	"ewsgo/internal/backend/dav"
	"ewsgo/internal/core"
)

const (
	davContactsPrefix = "dav-contacts:"
	davCalendarPrefix = "dav-calendar:"
	davTasksPrefix    = "dav-tasks:"
)

type davCollections[T any] struct {
	driver     *dav.Session
	kind       core.SpecialFolderKind
	once       sync.Once
	discovered []dav.Collection
	err        error
	mu         sync.Mutex
	bound      map[core.ID]*T
}

func (c *davCollections[T]) list(ctx context.Context) ([]dav.Collection, error) {
	c.once.Do(func() {
		if c.kind == core.CalendarFolder {
			c.discovered, c.err = c.driver.DiscoverIncludingTasks(ctx)
		} else {
			c.discovered, c.err = c.driver.Discover(ctx)
		}
	})
	return c.discovered, c.err
}

func (c *davCollections[T]) bind(ctx context.Context, s *session, folder core.ID,
	newAdapter func(*dav.Session, dav.Collection, core.ID, core.GroupwareProjection) (*T, error),
) (*T, error) {
	if c == nil {
		return nil, core.ErrUnsupported
	}
	collections, err := c.list(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if adapter := c.bound[folder]; adapter != nil {
		return adapter, nil
	}
	for _, collection := range collections {
		if c.kind == core.CalendarFolder && !collection.CalendarEvents {
			continue
		}
		if davFolder(collection, c.kind, false).ID != folder {
			continue
		}
		projection, err := s.client.groupwareStore.OpenGroupwareProjection(ctx, s.identity.Scope, s.client.instance)
		if err != nil {
			return nil, err
		}
		adapter, err := newAdapter(c.driver, collection, folder, projection)
		if err != nil {
			return nil, err
		}
		if c.bound == nil {
			c.bound = make(map[core.ID]*T)
		}
		c.bound[folder] = adapter
		return adapter, nil
	}
	return nil, core.ErrNotFound
}

type groupwareMailbox struct{ *session }

func (b *groupwareMailbox) ReadFolderAccess(ctx context.Context, folder core.ID) (core.FolderAccess, error) {
	if b.events == nil || !strings.HasPrefix(string(folder), davCalendarPrefix) {
		return core.FolderAccess{}, core.ErrUnsupported
	}
	collections, err := b.events.list(ctx)
	if err != nil {
		return core.FolderAccess{}, err
	}
	for _, collection := range collections {
		if !collection.CalendarEvents || davFolder(collection, core.CalendarFolder, false).ID != folder {
			continue
		}
		grants, err := b.events.driver.ReadPersonalCalendarGrants(ctx, collection)
		if err != nil {
			return core.FolderAccess{}, err
		}
		return core.FolderAccess{
			Scope: b.identity.Scope, Folder: folder, Source: folder, CanViewList: true,
			Completeness: core.AccessComplete, Provenance: core.AccessExplicit, Grants: grants,
		}, nil
	}
	return core.FolderAccess{}, core.ErrNotFound
}

var _ core.FolderAccessReader = (*groupwareMailbox)(nil)

type groupwareSubmissionMailbox struct{ *groupwareMailbox }

func (b *groupwareSubmissionMailbox) StageMailSend(ctx context.Context, intent core.SendIntent, raw []byte) (core.SendAttempt, error) {
	return (&submissionMailbox{b.session}).StageMailSend(ctx, intent, raw)
}

func (b *groupwareSubmissionMailbox) ObserveMailSend(ctx context.Context, intent core.SendIntent) (core.SendObservation, error) {
	return (&submissionMailbox{b.session}).ObserveMailSend(ctx, intent)
}

func (b *groupwareSubmissionMailbox) ObserveMailSendByMessageID(ctx context.Context, messageID string) (core.SendObservation, error) {
	return (&submissionMailbox{b.session}).ObserveMailSendByMessageID(ctx, messageID)
}

func (b *groupwareSubmissionMailbox) SaveMailDraft(ctx context.Context, id core.ID, revision core.Revision, raw []byte) (core.Object, error) {
	return (&submissionMailbox{b.session}).SaveMailDraft(ctx, id, revision, raw)
}

func (b *groupwareSubmissionMailbox) FindMailDraftsByReference(ctx context.Context, folder core.ID, reference string) ([]core.Object, error) {
	return (&submissionMailbox{b.session}).FindMailDraftsByReference(ctx, folder, reference)
}

func (b *groupwareSubmissionMailbox) AppendMailMessage(ctx context.Context, folder core.ID, raw []byte, options core.MailAppendOptions) (core.Object, error) {
	return (&submissionMailbox{b.session}).AppendMailMessage(ctx, folder, raw, options)
}

func (b *groupwareSubmissionMailbox) ReplaceMailDraft(ctx context.Context, folder, source core.ID, expected core.Revision, reference string, raw []byte) (core.Object, error) {
	return (&submissionMailbox{b.session}).ReplaceMailDraft(ctx, folder, source, expected, reference, raw)
}

func (b *groupwareSubmissionMailbox) RecoverMailDraftReplacement(ctx context.Context, folder, source core.ID, expected core.Revision, reference string, digest [32]byte) (core.Object, error) {
	return (&submissionMailbox{b.session}).RecoverMailDraftReplacement(ctx, folder, source, expected, reference, digest)
}

func davFolder(collection dav.Collection, kind core.SpecialFolderKind, defaultFolder bool) core.Object {
	prefix, class, role := davContactsPrefix, "IPF.Contact", "contacts"
	switch kind {
	case core.CalendarFolder:
		prefix, class, role = davCalendarPrefix, "IPF.Appointment", "calendar"
	case core.TasksFolder:
		prefix, class, role = davTasksPrefix, "IPF.Task", "tasks"
		if collection.CalendarEvents || collection.DisplayName == "" {
			collection.DisplayName = "Tasks"
		}
	}
	hash := fingerprint(collection.Href)
	id := core.ID(prefix + hex.EncodeToString(hash[:]))
	properties := core.Properties{
		core.DisplayName:          core.Text(collection.DisplayName),
		core.GroupwareFolderClass: core.Text(class),
	}
	if defaultFolder {
		properties[core.WellKnown] = core.Text(role)
	}
	if collection.HasPrivileges && kind != core.TasksFolder {
		var rights core.AccessRights
		if collection.CanRead {
			rights |= core.AccessReadItems
		}
		if collection.CanCreate {
			rights |= core.AccessCreateItems
		}
		if collection.CanUpdate {
			rights |= core.AccessEditAny
		}
		properties[core.FolderEffectiveRights] = core.Integer(rights)
	}
	return core.Object{ID: id, Parent: rootID, Kind: core.Folder,
		Revision: objectRevision(fingerprint([3]core.Value{properties[core.DisplayName], properties[core.WellKnown],
			properties[core.FolderEffectiveRights]})), Properties: properties}
}

func defaultCollection(collections []dav.Collection) int {
	if len(collections) == 1 {
		return 0
	}
	configured, writable := -1, -1
	numWritable := 0
	for i, collection := range collections {
		if collection.Default {
			if configured != -1 {
				return -1
			}
			configured = i
		}
		if collection.CanCreate {
			writable = i
			numWritable++
		}
	}
	if configured != -1 {
		return configured
	}
	if numWritable == 1 {
		return writable
	}
	return -1
}

func (b *groupwareMailbox) davFolders(ctx context.Context, kind core.SpecialFolderKind) ([]core.Object, error) {
	var collections []dav.Collection
	var err error
	switch {
	case kind == core.ContactsFolder && b.contacts != nil:
		collections, err = b.contacts.list(ctx)
	case (kind == core.CalendarFolder || kind == core.TasksFolder) && b.events != nil:
		collections, err = b.events.list(ctx)
	default:
		return nil, core.ErrUnsupported
	}
	if err != nil {
		return nil, err
	}
	if kind == core.CalendarFolder {
		collections = slices.DeleteFunc(slices.Clone(collections), func(c dav.Collection) bool { return !c.CalendarEvents })
	}
	if kind == core.TasksFolder {
		return taskFolder(collections), nil
	}
	folders := make([]core.Object, 0, len(collections))
	index := defaultCollection(collections)
	for i, collection := range collections {
		folders = append(folders, davFolder(collection, kind, i == index))
	}
	return folders, nil
}

// Prefer a dedicated task collection. Otherwise the default event calendar
// can serve both views if it explicitly advertises VTODO.
func taskFolder(collections []dav.Collection) []core.Object {
	dedicated := make([]dav.Collection, 0, len(collections))
	events := make([]dav.Collection, 0, len(collections))
	for _, collection := range collections {
		if collection.CalendarEvents {
			events = append(events, collection)
		} else if collection.CalendarTasks {
			dedicated = append(dedicated, collection)
		}
	}
	if len(dedicated) != 0 {
		if index := defaultCollection(dedicated); index >= 0 {
			return []core.Object{davFolder(dedicated[index], core.TasksFolder, true)}
		}
		return nil
	}
	if index := defaultCollection(events); index >= 0 && events[index].CalendarTasks {
		return []core.Object{davFolder(events[index], core.TasksFolder, true)}
	}
	return nil
}

func (b *groupwareMailbox) SpecialFolder(ctx context.Context, kind core.SpecialFolderKind) (core.Object, error) {
	folders, err := b.davFolders(ctx, kind)
	if err != nil {
		return core.Object{}, err
	}
	for _, folder := range folders {
		if folder.Properties[core.WellKnown] != nil {
			return folder, nil
		}
	}
	return core.Object{}, core.ErrNotFound
}

func (b *groupwareMailbox) Get(ctx context.Context, id core.ID) (core.Object, error) {
	var kind core.SpecialFolderKind
	switch {
	case strings.HasPrefix(string(id), davContactsPrefix):
		kind = core.ContactsFolder
	case strings.HasPrefix(string(id), davCalendarPrefix):
		kind = core.CalendarFolder
	case strings.HasPrefix(string(id), davTasksPrefix):
		kind = core.TasksFolder
	default:
		return b.session.Get(ctx, id)
	}
	folders, err := b.davFolders(ctx, kind)
	if err != nil {
		return core.Object{}, err
	}
	for _, folder := range folders {
		if folder.ID == id {
			return folder, nil
		}
	}
	return core.Object{}, core.ErrNotFound
}

func (b *groupwareMailbox) OwnFolderTree(ctx context.Context, special []core.SpecialFolderKind) ([]core.Object, error) {
	mail, err := b.session.OwnFolderTree(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, kind := range []core.SpecialFolderKind{core.ContactsFolder, core.CalendarFolder} {
		configured := kind == core.ContactsFolder && b.contacts != nil || kind == core.CalendarFolder && b.events != nil
		if !configured || len(special) != 0 && !slices.Contains(special, kind) {
			continue
		}
		folders, err := b.davFolders(ctx, kind)
		if err != nil && len(special) != 0 {
			return nil, err
		}
		mail = append(mail, folders...)
	}
	if b.events != nil && slices.Contains(special, core.TasksFolder) {
		folders, err := b.davFolders(ctx, core.TasksFolder)
		if err != nil {
			return nil, err
		}
		mail = append(mail, folders...)
	}
	return mail, nil
}

func (b *groupwareMailbox) Query(ctx context.Context, q core.Query) (core.Page, error) {
	if q.Kind != core.Folder {
		return b.session.Query(ctx, q)
	}
	if err := validateFolderQuery(q); err != nil {
		return core.Page{}, err
	}
	folders, err := b.OwnFolderTree(ctx, nil)
	if err != nil {
		return core.Page{}, err
	}
	return pageFolders(q, folders), nil
}

func (b *groupwareMailbox) addressBook(ctx context.Context, folder core.ID) (*dav.Contacts, error) {
	return b.contacts.bind(ctx, b.session, folder, dav.NewContacts)
}

func (b *groupwareMailbox) calendar(ctx context.Context, folder core.ID) (*dav.Events, error) {
	return b.events.bind(ctx, b.session, folder, dav.NewEvents)
}

func (b *groupwareMailbox) observeCollection(ctx context.Context, folder core.ID) (core.GroupwareCollection, error) {
	switch {
	case strings.HasPrefix(string(folder), davContactsPrefix):
		book, err := b.addressBook(ctx, folder)
		if err != nil {
			return core.GroupwareCollection{}, err
		}
		return book.Refresh(ctx)
	case strings.HasPrefix(string(folder), davCalendarPrefix):
		calendar, err := b.calendar(ctx, folder)
		if err != nil {
			return core.GroupwareCollection{}, err
		}
		return calendar.Refresh(ctx)
	default:
		return core.GroupwareCollection{}, core.ErrUnsupported
	}
}

func (b *groupwareMailbox) ObserveFolderContents(ctx context.Context, folder core.ID, prior *uint64) (core.MailFolderObservation, error) {
	state, err := b.observeCollection(ctx, folder)
	if err != nil {
		return core.MailFolderObservation{}, err
	}
	if len(state.Members) > core.MaxMailContentIndexItems {
		return core.MailFolderObservation{}, core.ErrLimit
	}
	observation := core.MailFolderObservation{
		Sequence: state.Checkpoint.Sequence, MessageCount: uint64(len(state.Members)),
	}
	if prior == nil || *prior != observation.Sequence {
		observation.MessageIDs = make([]core.ID, len(state.Members))
		for i, member := range state.Members {
			observation.MessageIDs[i] = member.ID
		}
	}
	return observation, nil
}

func (b *groupwareMailbox) ReadFolderContentsMarkers(ctx context.Context, folders []core.ID) (map[core.ID]core.MailFolderMarker, error) {
	markers := make(map[core.ID]core.MailFolderMarker)
	for _, folder := range folders {
		state, err := b.observeCollection(ctx, folder)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// Optional cells remain unavailable if this collection could not be observed.
			continue
		}
		if len(state.Members) <= core.MaxMailContentIndexItems {
			markers[folder] = core.MailFolderMarker{
				Sequence: state.Checkpoint.Sequence, MessageCount: uint64(len(state.Members)),
			}
		}
	}
	return markers, ctx.Err()
}

func (b *groupwareMailbox) RefreshGroupware(ctx context.Context, folder core.ID, kind core.Kind) error {
	switch kind {
	case core.ContactItem:
		book, err := b.addressBook(ctx, folder)
		if err != nil {
			return err
		}
		_, err = book.Refresh(ctx)
		return err
	case core.AppointmentItem:
		calendar, err := b.calendar(ctx, folder)
		if err != nil {
			return err
		}
		_, err = calendar.Refresh(ctx)
		return err
	default:
		return core.ErrUnsupported
	}
}

func (b *groupwareMailbox) ListContacts(ctx context.Context, folder core.ID) ([]core.Contact, error) {
	book, err := b.addressBook(ctx, folder)
	if err != nil {
		return nil, err
	}
	return book.List(ctx)
}

func (b *groupwareMailbox) GetContact(ctx context.Context, folder, id core.ID) (core.Contact, error) {
	book, err := b.addressBook(ctx, folder)
	if err != nil {
		return core.Contact{}, err
	}
	return book.Get(ctx, id)
}

func (b *groupwareMailbox) CreateContact(ctx context.Context, folder core.ID, patch core.ContactPatch) (core.Contact, error) {
	book, err := b.addressBook(ctx, folder)
	if err != nil {
		return core.Contact{}, err
	}
	return book.Create(ctx, patch)
}

func (b *groupwareMailbox) UpdateContact(ctx context.Context, contact core.Contact, patch core.ContactPatch) (core.Contact, error) {
	book, err := b.addressBook(ctx, contact.Identity.Parent)
	if err != nil {
		return core.Contact{}, err
	}
	return book.Update(ctx, contact, patch)
}

func (*groupwareMailbox) TrashContact(context.Context, core.Contact) error {
	return core.ErrUnsupported
}

func (b *groupwareMailbox) CreateContactWithReference(ctx context.Context, folder core.ID, patch core.ContactPatch, reference [16]byte) (core.Contact, error) {
	book, err := b.addressBook(ctx, folder)
	if err != nil {
		return core.Contact{}, err
	}
	return book.CreateWithReference(ctx, patch, reference)
}

func (b *groupwareMailbox) FindContactByReference(ctx context.Context, folder core.ID, reference [16]byte) (core.Contact, error) {
	book, err := b.addressBook(ctx, folder)
	if err != nil {
		return core.Contact{}, err
	}
	return book.FindByReference(ctx, reference)
}

var _ core.ContactReader = (*groupwareMailbox)(nil)
var _ core.ContactWriter = (*groupwareMailbox)(nil)
var _ core.ContactImportWriter = (*groupwareMailbox)(nil)

func (b *groupwareMailbox) CalendarView(ctx context.Context, folder core.ID, from, to time.Time) ([]core.Appointment, error) {
	calendar, err := b.calendar(ctx, folder)
	if err != nil {
		return nil, err
	}
	return calendar.View(ctx, from, to)
}

func (b *groupwareMailbox) GetAppointment(ctx context.Context, folder, id core.ID) (core.Appointment, error) {
	calendar, err := b.calendar(ctx, folder)
	if err != nil {
		return core.Appointment{}, err
	}
	return calendar.Get(ctx, id)
}

func (b *groupwareMailbox) GetAppointmentOccurrence(ctx context.Context, folder, series core.ID, anchor time.Time, allDay bool) (core.Appointment, error) {
	if strings.ContainsRune(string(series), '@') || anchor.IsZero() {
		return core.Appointment{}, core.ErrNotFound
	}
	format := "20060102T150405Z"
	if allDay {
		format = "20060102"
	}
	return b.GetAppointment(ctx, folder, series+core.ID("@"+anchor.UTC().Format(format)))
}

func (b *groupwareMailbox) ListAppointments(ctx context.Context, folder core.ID) ([]core.Appointment, error) {
	calendar, err := b.calendar(ctx, folder)
	if err != nil {
		return nil, err
	}
	return calendar.List(ctx)
}

func (b *groupwareMailbox) GetCalendarAppointment(ctx context.Context, folder, id core.ID) (core.Appointment, error) {
	if strings.ContainsRune(string(id), '@') {
		return core.Appointment{}, core.ErrNotFound
	}
	return b.GetAppointment(ctx, folder, id)
}

func (b *groupwareMailbox) CreateAppointment(ctx context.Context, folder core.ID, item core.Appointment) (core.Appointment, error) {
	calendar, err := b.calendar(ctx, folder)
	if err != nil {
		return core.Appointment{}, err
	}
	return calendar.Create(ctx, item)
}

func (*groupwareMailbox) TrashAppointment(context.Context, core.Appointment) error {
	return core.ErrUnsupported
}

func (b *groupwareMailbox) CreateAppointmentWithUID(ctx context.Context, folder core.ID, item core.Appointment, uid string) (core.Appointment, error) {
	calendar, err := b.calendar(ctx, folder)
	if err != nil {
		return core.Appointment{}, err
	}
	return calendar.CreateWithUID(ctx, item, uid)
}

func (b *groupwareMailbox) FindAppointmentByUID(ctx context.Context, folder core.ID, uid string) (core.Appointment, error) {
	calendar, err := b.calendar(ctx, folder)
	if err != nil {
		return core.Appointment{}, err
	}
	return calendar.FindUID(ctx, uid)
}

func (b *groupwareMailbox) UpdateAppointmentDetails(ctx context.Context, item core.Appointment, patch core.AppointmentDetailsPatch) (core.Appointment, error) {
	calendar, err := b.calendar(ctx, item.Identity.Parent)
	if err != nil {
		return core.Appointment{}, err
	}
	return calendar.Update(ctx, item, patch)
}

var _ core.AppointmentReader = (*groupwareMailbox)(nil)
var _ core.AppointmentContentsReader = (*groupwareMailbox)(nil)
var _ core.AppointmentOccurrenceReader = (*groupwareMailbox)(nil)
var _ core.AppointmentWriter = (*groupwareMailbox)(nil)
var _ core.AppointmentImportWriter = (*groupwareMailbox)(nil)
var _ core.AppointmentDetailsWriter = (*groupwareMailbox)(nil)

func (b *groupwareMailbox) StageMeetingInvitation(folder core.ID, meeting core.MeetingInvitation, uid string) (core.SendAttempt, error) {
	if b.events == nil {
		return nil, core.ErrUnsupported
	}
	return func(ctx context.Context) (core.ID, error) {
		adapter, err := b.calendar(ctx, folder)
		if err != nil {
			return "", err
		}
		return adapter.SendInvitation(ctx, b.identity.Name, uid, meeting)
	}, nil
}

func (b *groupwareMailbox) GetMeetingByUID(ctx context.Context, folder core.ID, uid string) (core.Appointment, error) {
	item, err := b.FindAppointmentByUID(ctx, folder, uid)
	if err == nil && item.Meeting == nil {
		return core.Appointment{}, core.ErrNotFound
	}
	return item, err
}

func (b *groupwareMailbox) UpdateMeetingDetails(ctx context.Context, item core.Appointment, patch core.AppointmentDetailsPatch) (core.Appointment, error) {
	adapter, err := b.calendar(ctx, item.Identity.Parent)
	if err != nil {
		return core.Appointment{}, err
	}
	return adapter.UpdateMeeting(ctx, item, patch)
}

func (b *groupwareMailbox) StageMeetingCancellation(ctx context.Context, item core.Appointment, details core.MeetingCancellation) (core.SendAttempt, error) {
	adapter, err := b.calendar(ctx, item.Identity.Parent)
	if err != nil {
		return nil, err
	}
	return adapter.StageMeetingCancellation(ctx, item, details)
}

func (b *groupwareMailbox) StageMeetingReply(ctx context.Context, item core.Object, reply core.MeetingReply) (core.SendAttempt, error) {
	if item.Kind != core.AppointmentItem {
		return nil, core.ErrUnsupported
	}
	adapter, err := b.calendar(ctx, item.Parent)
	if err != nil {
		return nil, err
	}
	return adapter.StageMeetingReply(ctx, b.identity.Name, item, reply)
}

func (b *groupwareMailbox) SaveLocalMeetingReply(ctx context.Context, item core.Object, choice core.MeetingReplyChoice, respondedAt time.Time) (core.Appointment, error) {
	adapter, err := b.calendar(ctx, item.Parent)
	if err != nil {
		return core.Appointment{}, err
	}
	return adapter.SaveLocalMeetingReply(ctx, b.identity.Name, item, choice, respondedAt)
}

var _ core.MeetingInvitationBackend = (*groupwareMailbox)(nil)
var _ core.MeetingAppointmentReader = (*groupwareMailbox)(nil)
var _ core.MeetingDetailsWriter = (*groupwareMailbox)(nil)
var _ core.MeetingCancellationBackend = (*groupwareMailbox)(nil)
var _ core.MeetingReplyBackend = (*groupwareMailbox)(nil)
var _ core.LocalMeetingReplyWriter = (*groupwareMailbox)(nil)
