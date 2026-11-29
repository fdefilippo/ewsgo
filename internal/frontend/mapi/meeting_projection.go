// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package mapi

import (
	"context"
	"net/mail"
	"strings"

	"ewsgo/internal/core"
)

var (
	appointmentSequence = core.Key{Set: appointmentPropertySet, ID: 0x8201}
	appointmentLastSent = core.Key{Set: appointmentPropertySet, ID: 0x8203}
	appointmentInvited  = core.Key{Set: appointmentPropertySet, ID: 0x8229}
	appointmentResponse = core.Key{Set: appointmentPropertySet, ID: 0x8218}
	meetingClass        = core.Key{Set: meetingPropertySet, ID: 0x0024}
	meetingType         = core.Key{Set: meetingPropertySet, ID: 0x0026}
	serverProcessed     = core.Key{Set: "11000e07-b51b-40d6-af21-caa85edab1d0", ID: 0x85cc}
	serverProcessing    = core.Key{Set: serverProcessed.Set, ID: 0x85cd}
)

var meetingNamedProperties = []calendarNamedProperty{
	calendarSearchNamed(meetingClass, 0x001f),
	calendarSearchNamed(meetingType, 0x0003),
	calendarSearchNamed(serverProcessed, 0x000b),
	calendarSearchNamed(serverProcessing, 0x0003),
}

var meetingMailCorrelationProperties = [...]contentsProperty{
	calendarSearchNamed(appointmentGlobalID, 0x0102).property,
	calendarSearchNamed(appointmentCleanID, 0x0102).property,
}

func meetingMailTableProperty(p contentsProperty) bool {
	for _, property := range meetingMailCorrelationProperties {
		if p == property {
			return true
		}
	}
	for _, field := range meetingNamedProperties {
		if p == field.property {
			return true
		}
	}
	return false
}

const (
	meetingResponseRequestedTag = 0x0063000b
	meetingReplyRequestedTag    = 0x0c17000b
	meetingProcessedTag         = 0x7d01000b
	messageToMeTag              = 0x0057000b
	messageCcMeTag              = 0x0058000b
	messageRecipMeTag           = 0x0059000b
)

func meetingContentMethod(kind core.MeetingMessageKind) string {
	switch kind {
	case core.MeetingRequestMessage:
		return "REQUEST"
	case core.MeetingCancellationMessage:
		return "CANCEL"
	case core.MeetingAcceptedMessage, core.MeetingTentativeMessage, core.MeetingDeclinedMessage:
		return "REPLY"
	default:
		return ""
	}
}

var meetingDeliveryTags = [...]struct{ receivedBy, representing uint32 }{
	{0x003f0102, 0x00430102}, // EntryId
	{0x0040001f, 0x0044001f}, // Name
	{0x0075001f, 0x0077001f}, // AddressType
	{0x0076001f, 0x0078001f}, // EmailAddress (EX legacy DN)
	{0x00510102, 0x00520102}, // SearchKey
}

// Identity-only property reads also need room for the projected string or
// binary values beyond the minimum reserved for per-property errors.
func meetingIdentityVariableProperty(tag uint32) bool {
	id, kind := tag>>16, uint16(tag)
	for _, tags := range [2][4]uint32{senderNameTags, representingNameTags} {
		for _, candidate := range tags {
			if id == candidate>>16 {
				return kind == 0 || kind == 0x001e || kind == 0x001f
			}
		}
	}
	switch id {
	case senderEntryTag >> 16, representingEntryTag >> 16, senderSearchKeyTag >> 16, representingSearchKeyTag >> 16:
		return kind == 0 || kind == 0x0102
	}
	for _, pair := range meetingDeliveryTags {
		if id != pair.receivedBy>>16 && id != pair.representing>>16 {
			continue
		}
		if uint16(pair.receivedBy) == 0x0102 {
			return kind == 0 || kind == 0x0102
		}
		return kind == 0 || kind == 0x001e || kind == 0x001f
	}
	return false
}

var meetingRecipientColumns = [...]uint32{
	0x0fff0102, // PidTagEntryId.
	0x0ff90102, // PidTagRecordKey.
	0x0ffe0003, // PidTagObjectType.
	0x5ff70102, // PidTagRecipientEntryId.
	0x39000003, // PidTagDisplayType.
	0x5ff6001f, // PidTagRecipientDisplayName.
	0x5ffd0003, // PidTagRecipientFlags.
	0x0e0f000b, // PidTagResponsibility.
	0x300b0102, // PidTagSearchKey.
	0x39fe001f, // PidTagSmtpAddress.
}

const recipientTransmittableNameTag = 0x3a20001f

func smtpSearchKey(address string) core.Binary {
	return core.Binary(strings.ToUpper("SMTP:"+address) + "\x00")
}

func meetingRecipientName(recipient core.Recipient) string {
	if recipient.DisplayName != "" {
		return recipient.DisplayName
	}
	return recipient.Address
}

func meetingRecipientValues(recipient core.Recipient, organizer bool) [len(meetingRecipientColumns)]core.Value {
	name := meetingRecipientName(recipient)
	entry := smtpOneOffEntry(name, recipient.Address)
	flags := core.Integer(1)
	if organizer {
		flags = 3
	}
	// MS-OXCICAL defines the entry IDs and flags for iCalendar recipients.
	const mailUser = core.Integer(6)
	return [...]core.Value{entry, entry, mailUser, entry, core.Integer(0),
		core.Text(name), flags, core.Bool(true), smtpSearchKey(recipient.Address), core.Text(recipient.Address)}
}

func hasCalendarRecipientRows(row messageRow) bool {
	flags, _ := row.object.Properties[appointmentStateFlags].(core.Integer)
	return row.special == core.CalendarFolder && flags&1 != 0 && len(row.object.Recipients) != 0
}

func meetingMailRecipients(object core.Object) ([]core.Recipient, bool) {
	organizer, ok := object.Properties[core.MeetingMessageOrganizer].(core.Text)
	if !ok || nativeMeetingKind(object.Properties) != core.MeetingRequestMessage ||
		object.Properties[core.IsDraft] == core.Bool(true) || len(object.Recipients) >= core.MaxMailContentMessages {
		return object.Recipients, false
	}
	address, err := mail.ParseAddress(string(organizer))
	if err != nil || address.Address != string(organizer) || len(organizer) > 320 {
		return object.Recipients, false
	}
	// MS-OXCICAL maps the iCalendar organizer onto its own recipient row.
	// Only the MAPI view gains this row. MIME and native mail routing keep
	// the actual email recipients.
	recipients := make([]core.Recipient, 1, len(object.Recipients)+1)
	recipients[0] = core.Recipient{Kind: core.RecipientTo, Address: address.Address, DisplayName: address.Address}
	for _, recipient := range object.Recipients {
		if !strings.EqualFold(recipient.Address, address.Address) {
			recipients = append(recipients, recipient)
		}
	}
	return recipients, true
}

func openedRecipientRows(row messageRow) ([]core.Recipient, bool, bool) {
	if row.special == 0 && !row.associated {
		recipients, organizer := meetingMailRecipients(row.object)
		return recipients, organizer, organizer
	}
	return row.object.Recipients, hasCalendarRecipientRows(row), receivedMeetingOrganizer(row)
}

func projectMeetingRecipientFields(result *projectedMessage, recipients []core.Recipient, organizer bool) {
	for index, recipient := range recipients {
		row := result.recipients[index]
		name := meetingRecipientName(recipient)
		putContentsValue(row, 0x3001001f, core.Text(name))
		putContentsValue(row, recipientTransmittableNameTag, core.Text(name))
		result.bytes += 4 * len(name)
		for i, value := range meetingRecipientValues(recipient, organizer && index == 0) {
			putContentsValue(row, meetingRecipientColumns[i], value)
			switch data := value.(type) {
			case core.Binary:
				result.bytes += len(data)
			case core.Text:
				result.bytes += 2 * len(data)
			}
		}
	}
}

func nativeMeetingKind(p core.Properties) core.MeetingMessageKind {
	kind, _ := p[core.MeetingMessageType].(core.Integer)
	if kind < core.Integer(core.MeetingRequestMessage) || kind > core.Integer(core.MeetingDeclinedMessage) {
		return 0
	}
	return core.MeetingMessageKind(kind)
}

func mailMessageClass(p core.Properties) core.Text {
	switch nativeMeetingKind(p) {
	case core.MeetingRequestMessage:
		return "IPM.Schedule.Meeting.Request"
	case core.MeetingCancellationMessage:
		return "IPM.Schedule.Meeting.Canceled"
	case core.MeetingAcceptedMessage:
		return "IPM.Schedule.Meeting.Resp.Pos"
	case core.MeetingTentativeMessage:
		return "IPM.Schedule.Meeting.Resp.Tent"
	case core.MeetingDeclinedMessage:
		return "IPM.Schedule.Meeting.Resp.Neg"
	default:
		return "IPM.Note"
	}
}

func projectMeetingProperties(values contentsValues, p core.Properties) {
	kind := nativeMeetingKind(p)
	if kind == 0 {
		return
	}
	if p[core.MeetingClientProcessed] == core.Bool(true) {
		putContentsValue(values, meetingProcessedTag, core.Bool(true))
	}
	if ownerID, ok := p[core.OwnerAppointmentID].(core.Integer); ok {
		putContentsValue(values, ownerAppointmentIDTag, ownerID)
	}
	put := func(key core.Key, typ uint16, value core.Value) {
		if contentsValueType(typ, value) {
			values[calendarSearchNamed(key, typ).property] = value
		}
	}
	if uid, ok := p[core.MeetingMessageUID].(core.Text); ok {
		if id := appointmentGlobalIdentity(string(uid)); id != nil {
			for _, property := range meetingMailCorrelationProperties {
				values[property] = id
			}
		}
	}
	put(meetingClass, 0x001f, core.Text("IPM.Appointment"))
	if address, ok := p[core.FromAddress].(core.Text); ok && len(address) <= 320 {
		raw := string(address)
		if parsed, err := mail.ParseAddress(raw); err == nil && parsed.Address == raw && validMailText(raw) {
			for i, value := range []string{raw, "SMTP", raw, raw} {
				putContentsValue(values, representingNameTags[i], core.Text(value))
				putContentsValue(values, senderNameTags[i], core.Text(value))
			}
			putContentsValue(values, representingEntryTag, smtpOneOffEntry(raw, raw))
			putContentsValue(values, senderEntryTag, smtpOneOffEntry(raw, raw))
			key := smtpSearchKey(raw)
			putContentsValue(values, representingSearchKeyTag, key)
			putContentsValue(values, senderSearchKeyTag, key)
		}
	}
	if value, ok := p[core.MeetingMessageStart].(core.Timestamp); ok {
		putContentsValue(values, appointmentStartDateTag, value)
		put(appointmentStartWhole, 0x0040, value)
		put(appointmentStart, 0x0040, value)
	}
	if value, ok := p[core.MeetingMessageEnd].(core.Timestamp); ok {
		putContentsValue(values, appointmentEndDateTag, value)
		put(appointmentEndWhole, 0x0040, value)
		put(appointmentEnd, 0x0040, value)
	}
	if value, ok := p[core.MeetingMessageLocation].(core.Text); ok && validMailText(string(value)) {
		put(appointmentLocation, 0x001f, value)
	}
	put(appointmentAllDay, 0x000b, p[core.MeetingMessageAllDay])
	put(appointmentSequence, 0x0003, p[core.MeetingMessageSequence])
	switch kind {
	case core.MeetingRequestMessage:
		put(appointmentStateFlags, 0x0003, core.Integer(3))
		put(appointmentResponse, 0x0003, core.Integer(5))
		put(appointmentInvited, 0x000b, core.Bool(true))
		put(appointmentBusy, 0x0003, p[core.CalendarAvailability])
		put(appointmentIntended, 0x0003, p[core.CalendarIntendedAvailability])
		requestType := core.Integer(1)
		if sequence, ok := p[core.MeetingMessageSequence].(core.Integer); ok && sequence > 0 {
			requestType = 0x00010000
		}
		put(meetingType, 0x0003, requestType)
		if value, ok := p[core.MeetingResponseRequested].(core.Bool); ok {
			putContentsValue(values, meetingResponseRequestedTag, value)
			putContentsValue(values, meetingReplyRequestedTag, value)
		}
	case core.MeetingCancellationMessage:
		put(appointmentStateFlags, 0x0003, core.Integer(7))
	case core.MeetingAcceptedMessage:
		put(appointmentResponse, 0x0003, core.Integer(3))
	case core.MeetingTentativeMessage:
		put(appointmentResponse, 0x0003, core.Integer(2))
	case core.MeetingDeclinedMessage:
		put(appointmentResponse, 0x0003, core.Integer(4))
	}
}

// Direct delivery to the authenticated mailbox carries the same EX identity
// in ReceivedBy and ReceivedRepresenting. Aliases and delegation need separate
// delivery evidence.
func (s *ramStore) projectMeetingDelivery(values contentsValues, object core.Object, identity core.Identity) int {
	if s.allocator == nil || s.scope != identity.Scope ||
		nativeMeetingKind(object.Properties) != core.MeetingRequestMessage ||
		object.Properties[core.IsDraft] == core.Bool(true) {
		return 0
	}
	sender, _ := object.Properties[core.FromAddress].(core.Text)
	if sender == "" || strings.EqualFold(string(sender), identity.Name) {
		return 0
	}
	var to, cc, bcc bool
	name := identity.Name
	for _, recipient := range object.Recipients {
		if !strings.EqualFold(recipient.Address, identity.Name) {
			continue
		}
		switch recipient.Kind {
		case core.RecipientTo:
			to = true
		case core.RecipientCc:
			cc = true
		case core.RecipientBcc:
			bcc = true
		default:
			continue
		}
		if recipient.DisplayName != "" && len(recipient.DisplayName) <= 320 && validMailText(recipient.DisplayName) {
			name = recipient.DisplayName
		}
	}
	if !to && !cc && !bcc {
		return 0
	}
	ns := s.allocator.namespace
	mapped, err := ns.Mailbox(identity)
	if err != nil {
		return 0
	}
	entry, err := ns.mailUserEntryID(identity)
	if err != nil {
		return 0
	}
	key := core.Binary(strings.ToUpper("EX:"+mapped.LegacyDN) + "\x00")
	for i, value := range [...]core.Value{core.Binary(entry), core.Text(name), core.Text("EX"), core.Text(mapped.LegacyDN), key} {
		tags := meetingDeliveryTags[i]
		putContentsValue(values, tags.receivedBy, value)
		putContentsValue(values, tags.representing, value)
	}
	putContentsValue(values, messageToMeTag, core.Bool(to))
	putContentsValue(values, messageCcMeTag, core.Bool(cc))
	putContentsValue(values, messageRecipMeTag, core.Bool(true))
	size := 13*64 + 2*(len(entry)+len(name)+len(mapped.LegacyDN)+len(key)+len("EX"))
	if object.Properties[core.MeetingCalendarProcessed] == core.Bool(true) {
		// MS-OXOCAL 3.1.4.7.2.2 records creation and update together.
		const createdOnPrincipal, updatedCalItem = 0x10, 0x80
		values[calendarSearchNamed(serverProcessed, 0x000b).property] = core.Bool(true)
		values[calendarSearchNamed(serverProcessing, 0x0003).property] = core.Integer(createdOnPrincipal | updatedCalItem)
		size += 2 * 64
	}
	return size
}

func registerMeetingNames(ctx context.Context, names *namedPropertyRegistry) error {
	if err := registerCalendarNames(ctx, names); err != nil {
		return err
	}
	return registerCalendarNamedProperties(ctx, names, meetingNamedProperties)
}

func openedMeetingProperty(values contentsValues, tag uint32, names *namedPropertyRegistry, request specificProperties, cp uint32) (folderPropertyValue, bool) {
	property, err := resolveContentsIdentity(tag, names)
	if err != nil {
		return folderPropertyValue{}, false
	}
	for canonical, value := range values {
		if canonical.id == property.id && canonical.name == property.name {
			return calendarPropertyValue(property, canonical, value, tag, names, request, cp), true
		}
	}
	return folderPropertyValue{}, false
}
