// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package jmap

import (
	"context"
	"errors"
	"maps"
	"mime"
	"slices"
	"strings"
	"time"

	"ewsgo/internal/backend/dav"
	"ewsgo/internal/core"
)

const maxSchedulingPart = 64 << 10

type schedulingPart struct {
	Type, BlobID, PartID, Name, Disposition string
	Size                                    int64
	Headers                                 []struct{ Name, Value string }
	SubParts                                []schedulingPart
}

func (p schedulingPart) unnamedInline() bool {
	return p.Name == "" && (p.Disposition == "" || strings.EqualFold(p.Disposition, "inline"))
}

// JMAP includes the scheduling part in attachments even when it is an
// alternative body. Treat it as body metadata only when its placement and
// the absence of file parts are both established by the MIME structure.
func onlySchedulingBody(root, calendar schedulingPart) bool {
	if calendar.PartID == "" || calendar.BlobID == "" || !calendar.unnamedInline() {
		return false
	}
	sameCalendar := func(part schedulingPart) bool {
		return part.PartID == calendar.PartID && part.BlobID == calendar.BlobID &&
			strings.EqualFold(part.Type, "text/calendar") && part.unnamedInline() && len(part.SubParts) == 0
	}
	if sameCalendar(root) {
		return true
	}
	if !strings.EqualFold(root.Type, "multipart/alternative") || !root.unnamedInline() {
		return false
	}
	found := false
	for _, child := range root.SubParts {
		if sameCalendar(child) {
			if found {
				return false
			}
			found = true
			continue
		}
		if !child.unnamedInline() || len(child.SubParts) != 0 ||
			!strings.EqualFold(child.Type, "text/plain") && !strings.EqualFold(child.Type, "text/html") {
			return false
		}
	}
	return found
}

func (s *session) meetingProperties(ctx context.Context, message email, mailbox string) (core.Properties, error) {
	if s.events == nil || message.Keywords["$draft"] || len(message.From) != 1 ||
		strings.EqualFold(message.From[0].Email, s.identity.Name) {
		return nil, nil
	}
	count := 0
	for _, part := range message.Attachments {
		if strings.EqualFold(part.Type, "text/calendar") {
			count++
		}
	}
	if count != 1 {
		return nil, nil
	}
	direct := func(a address) bool { return strings.EqualFold(a.Email, s.identity.Name) }
	if !slices.ContainsFunc(message.To, direct) && !slices.ContainsFunc(message.Cc, direct) && !slices.ContainsFunc(message.Bcc, direct) {
		return nil, nil
	}
	var data getResponse[struct {
		ID, BlobID    string
		MailboxIDs    map[string]bool
		Attachments   []schedulingPart
		BodyStructure schedulingPart
	}]
	err := s.call(ctx, "Email/get", map[string]any{
		"ids":            []string{message.ID},
		"properties":     []string{"id", "blobId", "mailboxIds", "attachments", "bodyStructure"},
		"bodyProperties": []string{"type", "blobId", "partId", "size", "name", "disposition", "headers", "subParts"},
	}, &data)
	if err != nil {
		return nil, err
	}
	if data.AccountID != s.account || len(data.List)+len(data.NotFound) != 1 {
		return nil, errProtocol
	}
	if len(data.List) != 1 || data.List[0].ID != message.ID || data.List[0].BlobID != message.BlobID ||
		!data.List[0].MailboxIDs[mailbox] {
		return nil, core.ErrConflict
	}
	var part schedulingPart
	for _, candidate := range data.List[0].Attachments {
		if strings.EqualFold(candidate.Type, "text/calendar") {
			if part.Type != "" {
				return nil, core.ErrConflict
			}
			part = candidate
		}
	}
	if part.Type == "" {
		return nil, core.ErrConflict
	}
	if part.Size <= 0 || part.Size > maxSchedulingPart || !nativeID.MatchString(part.BlobID) {
		return nil, nil
	}
	var contentType string
	for _, header := range part.Headers {
		if strings.EqualFold(header.Name, "Content-Type") {
			if contentType != "" {
				return nil, nil
			}
			contentType = header.Value
		}
	}
	media, parameters, err := mime.ParseMediaType(contentType)
	if err != nil || media != "text/calendar" || parameters["method"] == "" {
		return nil, nil
	}
	body, err := s.downloadBlob(ctx, part.BlobID, "meeting.ics", media, part.Size)
	if err != nil {
		return nil, err
	}
	properties := dav.MeetingMessageProperties(body, parameters["method"], message.From[0].Email, s.identity.Name)
	if properties != nil && parameters["name"] == "" &&
		len(data.List[0].Attachments) == 1 && onlySchedulingBody(data.List[0].BodyStructure, part) {
		properties[core.HasAttachments] = core.Bool(false)
	}
	if properties[core.MeetingMessageType] == core.Integer(core.MeetingRequestMessage) {
		processed, err := s.nativeMeetingMatches(ctx, message.From[0].Email, properties)
		if err != nil {
			return nil, err
		}
		if processed {
			properties[core.MeetingCalendarProcessed] = core.Bool(true)
		}
	}
	return properties, nil
}

func (s *session) nativeMeetingMatches(ctx context.Context, organizer string, properties core.Properties) (bool, error) {
	box := groupwareMailbox{s}
	folder, err := box.SpecialFolder(ctx, core.CalendarFolder)
	if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrUnsupported) || errors.Is(err, core.ErrAccessDenied) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	uid := string(properties[core.MeetingMessageUID].(core.Text))
	item, err := box.GetMeetingByUID(ctx, folder.ID, uid)
	if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrUnsupported) || errors.Is(err, core.ErrAccessDenied) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	start, _ := properties[core.MeetingMessageStart].(core.Timestamp)
	end, _ := properties[core.MeetingMessageEnd].(core.Timestamp)
	return item.UID == uid && !item.Cancelled && item.Participation == core.AppointmentReceived &&
		item.Meeting != nil && !item.Meeting.OwnerOrganizer && strings.EqualFold(item.Meeting.Organizer.Address, organizer) &&
		core.Integer(item.Meeting.Sequence) == properties[core.MeetingMessageSequence] &&
		item.Start.Equal(time.Time(start)) && item.End.Equal(time.Time(end)) &&
		core.Bool(item.AllDay) == properties[core.MeetingMessageAllDay], nil
}

func (s *session) mailContentsObject(ctx context.Context, message email, folder string) (core.Object, error) {
	properties, err := s.meetingProperties(ctx, message, folder)
	if err != nil {
		return core.Object{}, err
	}
	object := message.versionedObject(folder)
	maps.Copy(object.Properties, properties)
	return object, nil
}
