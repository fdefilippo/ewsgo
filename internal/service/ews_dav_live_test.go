// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package service

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ewsgo/internal/backend/jmap"
	"ewsgo/internal/core"
	"ewsgo/internal/labconfig"
	"ewsgo/internal/storage/sqlite"
)

func TestLiveCyrusGroupwareThroughEWS(t *testing.T) {
	file := os.Getenv("EWSGO_CONFORMANCE_DAV_CREDENTIALS")
	if file == "" {
		t.Skip("requires an isolated synthetic mailbox")
	}
	credentials, err := labconfig.Read(file)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(os.Getenv("EWSGO_CONFORMANCE_DAV_CA"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("invalid fixture CA")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	defer transport.CloseIdleConnections()
	origin, err := url.Parse(credentials.URL)
	if err != nil {
		t.Fatal(err)
	}
	services := jmap.DAVConfig{
		AddressBookURL: origin.ResolveReference(&url.URL{Path: "/.well-known/carddav"}).String(),
		CalendarURL:    origin.ResolveReference(&url.URL{Path: "/.well-known/caldav"}).String(),
	}
	ctx := t.Context()
	db := filepath.Join(t.TempDir(), "store.db")
	var store *sqlite.Store
	var handler http.Handler
	var backend *jmap.Client
	reopen := func() {
		t.Helper()
		if store != nil {
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
		}
		store, err = sqlite.Open(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		backend, err = jmap.NewWithDAV(credentials.URL, services, transport, store)
		if err != nil {
			t.Fatal(err)
		}
		handler, err = jmapEWS(ctx, Handler(), backend, store, credentials.URL)
		if err != nil {
			t.Fatal(err)
		}
	}
	reopen()
	defer func() { _ = store.Close() }()

	request := func(op, attrs, args string) string {
		t.Helper()
		envelope := fmt.Sprintf(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><s:Body><m:%s%s>%s</m:%s></s:Body></s:Envelope>`, op, attrs, args, op)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "https://ewsgo.test/EWS/Exchange.asmx", strings.NewReader(envelope))
		req.SetBasicAuth(credentials.User, credentials.Password)
		req.Header.Set("Content-Type", "text/xml")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || soapText(rec.Body.String(), "ResponseCode") != "NoError" {
			t.Fatalf("%s returned HTTP %d, EWS %s", op, rec.Code, soapText(rec.Body.String(), "ResponseCode"))
		}
		return rec.Body.String()
	}
	syncRequest := func(folder, token string) string {
		t.Helper()
		body := `<m:ItemShape><t:BaseShape>AllProperties</t:BaseShape></m:ItemShape><m:SyncFolderId><t:DistinguishedFolderId Id="` + folder + `"/></m:SyncFolderId><m:MaxChangesReturned>200</m:MaxChangesReturned>`
		if token != "" {
			body += `<m:SyncState>` + token + `</m:SyncState>`
		}
		return request("SyncFolderItems", "", body)
	}

	removeFixture := func(special core.SpecialFolderKind, kind core.Kind, title string) {
		t.Helper()
		account, err := backend.Authenticate(ctx, credentials.User, credentials.Password)
		if err != nil {
			t.Error("cleanup authentication:", err)
			return
		}
		defer account.Close(ctx)
		box := account.Mailbox()
		folder, err := box.(core.SpecialFolderReader).SpecialFolder(ctx, special)
		if err != nil {
			t.Error("cleanup folder:", err)
			return
		}
		var id core.ID
		switch kind {
		case core.ContactItem:
			cards, listErr := box.(core.ContactReader).ListContacts(ctx, folder.ID)
			if listErr != nil {
				t.Error("cleanup list:", listErr)
				return
			}
			for _, card := range cards {
				if card.DisplayName == title {
					id = card.Identity.ID
					break
				}
			}
		case core.AppointmentItem:
			events, listErr := box.(core.AppointmentContentsReader).ListAppointments(ctx, folder.ID)
			if listErr != nil {
				t.Error("cleanup list:", listErr)
				return
			}
			for _, event := range events {
				if event.Subject == title {
					id = event.Identity.ID
					break
				}
			}
		}
		projection, err := store.OpenGroupwareProjection(ctx, account.Identity().Scope, credentials.URL)
		if err != nil {
			t.Error("cleanup projection:", err)
			return
		}
		state, err := projection.CollectionState(ctx, folder.ID, kind)
		if err != nil {
			t.Error("cleanup state:", err)
			return
		}
		for _, member := range state.Members {
			if member.ID != id {
				continue
			}
			locator, err := url.Parse(member.Locator)
			if err != nil || locator.IsAbs() || locator.Host != "" {
				t.Error("invalid fixture locator")
				return
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodDelete, origin.ResolveReference(locator).String(), nil)
			if err != nil {
				t.Error("cleanup request:", err)
				return
			}
			req.SetBasicAuth(credentials.User, credentials.Password)
			req.Header.Set("If-Match", member.Validator)
			resp, err := transport.RoundTrip(req)
			if err != nil {
				t.Error("cleanup delete:", err)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Error("cleanup status:", resp.StatusCode)
			}
			return
		}
		t.Error("cleanup could not locate synthetic item")
	}

	first := syncRequest("contacts", "")
	cursor := soapText(first, "SyncState")
	if cursor == "" {
		t.Fatal("initial EWS contact sync did not return a cursor")
	}
	deep := request("FindFolder", ` Traversal="Deep"`, `<m:FolderShape><t:BaseShape>AllProperties</t:BaseShape></m:FolderShape>`+
		`<m:IndexedPageFolderView MaxEntriesReturned="512" Offset="0" BasePoint="Beginning"/>`+
		`<m:ParentFolderIds><t:DistinguishedFolderId Id="msgfolderroot"/></m:ParentFolderIds>`)
	if !strings.Contains(deep, ">IPF.Contact<") || !strings.Contains(deep, ">IPF.Appointment<") {
		t.Fatal("deep discovery did not return both DAV collections")
	}
	if strings.Contains(deep, ">IPF.Task<") {
		t.Fatal("EWS discovery exposed the MAPI Tasks metadata view")
	}
	account, err := backend.Authenticate(ctx, credentials.User, credentials.Password)
	if err != nil {
		t.Fatal(err)
	}
	defer account.Close(ctx)
	box := account.Mailbox()
	tasks, err := box.(core.SpecialFolderReader).SpecialFolder(ctx, core.TasksFolder)
	if err != nil || tasks.Properties[core.WellKnown] != core.Text("tasks") ||
		tasks.Properties[core.GroupwareFolderClass] != core.Text("IPF.Task") {
		t.Fatal("Cyrus did not expose Tasks metadata from its VTODO-capable calendar:", err)
	}
	tree, err := box.(core.OwnFolderTreeReader).OwnFolderTree(ctx, []core.SpecialFolderKind{core.CalendarFolder, core.TasksFolder})
	if err != nil {
		t.Fatal(err)
	}
	var hasTasks bool
	var calendarID core.ID
	for _, folder := range tree {
		hasTasks = hasTasks || folder.ID == tasks.ID
		if folder.ID != tasks.ID && folder.Properties[core.WellKnown] == core.Text("calendar") {
			calendarID = folder.ID
		}
	}
	if !hasTasks || calendarID == "" {
		t.Fatal("MAPI folder discovery did not return separate Calendar and Tasks identities")
	}
	rights := request("GetFolder", "", `<m:FolderShape><t:BaseShape>IdOnly</t:BaseShape><t:AdditionalProperties>`+
		`<t:FieldURI FieldURI="folder:EffectiveRights"/></t:AdditionalProperties></m:FolderShape>`+
		`<m:FolderIds><t:DistinguishedFolderId Id="contacts"/></m:FolderIds>`)
	if soapText(rights, "Read") != "true" || soapText(rights, "CreateContents") != "true" || soapText(rights, "Modify") != "true" {
		t.Fatal("EWS discovery did not return the writable CardDAV collection's rights")
	}
	name := "EWSGo CardDAV " + rand.Text()
	longNotes := strings.Repeat("a", 254) + "😀 and more"
	body := `<m:SavedItemFolderId><t:DistinguishedFolderId Id="contacts"/></m:SavedItemFolderId><m:Items><t:Contact><t:DisplayName>` + name +
		`</t:DisplayName><t:GivenName>Fixture</t:GivenName><t:Body BodyType="Text">` + longNotes +
		`</t:Body><t:Birthday>2000-02-29T00:00:00Z</t:Birthday>` +
		`<t:EmailAddresses><t:Entry Key="EmailAddress1">keep@example.invalid</t:Entry><t:Entry Key="EmailAddress2">before@example.invalid</t:Entry></t:EmailAddresses></t:Contact></m:Items>`
	created := request("CreateItem", "", body)
	id, _ := soapItemID(created)
	if id == "" {
		t.Fatal("CreateItem did not return a contact ID")
	}
	defer func() { removeFixture(core.ContactsFolder, core.ContactItem, name) }()
	findContacts := request("FindItem", ` Traversal="Shallow"`, `<m:ItemShape><t:BaseShape>AllProperties</t:BaseShape><t:AdditionalProperties>`+
		`<t:FieldURI FieldURI="item:Body"/><t:FieldURI FieldURI="contacts:PhysicalAddresses"/><t:FieldURI FieldURI="contacts:Birthday"/>`+
		`</t:AdditionalProperties></m:ItemShape><m:IndexedPageItemView MaxEntriesReturned="512" Offset="0" BasePoint="Beginning"/>`+
		`<m:ParentFolderIds><t:DistinguishedFolderId Id="contacts"/></m:ParentFolderIds>`)
	fullContact := request("GetItem", "", `<m:ItemShape><t:BaseShape>AllProperties</t:BaseShape></m:ItemShape><m:ItemIds><t:ItemId Id="`+id+`"/></m:ItemIds>`)
	if !strings.Contains(findContacts, strings.Repeat("a", 254)+"</") || strings.Contains(findContacts, longNotes) ||
		soapText(fullContact, "Body") != longNotes || soapText(fullContact, "Birthday") != "2000-02-29T00:00:00Z" {
		t.Fatal("FindItem should bound contact notes without truncating GetItem")
	}
	added := syncRequest("contacts", cursor)
	addedID, changeKey := soapItemID(added)
	if addedID != id || changeKey == "" || !strings.Contains(added, name) || !strings.Contains(added, "before@example.invalid") {
		t.Fatal("contact creation did not reach the typed EWS delta")
	}
	cursor = soapText(added, "SyncState")
	observeContacts := func(prior *uint64) core.MailFolderObservation {
		t.Helper()
		account, err := backend.Authenticate(ctx, credentials.User, credentials.Password)
		if err != nil {
			t.Fatal(err)
		}
		defer account.Close(ctx)
		box := account.Mailbox()
		folder, err := box.(core.SpecialFolderReader).SpecialFolder(ctx, core.ContactsFolder)
		if err != nil {
			t.Fatal(err)
		}
		observer := box.(core.FolderContentsObserver)
		markers, err := observer.ReadFolderContentsMarkers(ctx, []core.ID{folder.ID, box.Root()})
		if err != nil {
			t.Fatal(err)
		}
		observation, err := observer.ObserveFolderContents(ctx, folder.ID, prior)
		if err != nil {
			t.Fatal(err)
		}
		marker, ok := markers[folder.ID]
		if len(markers) != 1 || !ok || marker.Sequence != observation.Sequence ||
			marker.MessageCount == 0 || marker.MessageCount != observation.MessageCount {
			t.Fatal("MAPI marker does not describe the verified address book membership")
		}
		return observation
	}
	beforeUpdate := observeContacts(nil)
	stable := observeContacts(&beforeUpdate.Sequence)
	if stable.Sequence != beforeUpdate.Sequence || len(stable.MessageIDs) != 0 {
		t.Fatal("an unchanged DAV checkpoint should not enumerate membership again")
	}
	update := `<m:ItemChanges><t:ItemChange><t:ItemId Id="` + id + `" ChangeKey="` + changeKey +
		`"/><t:Updates><t:SetItemField><t:FieldURI FieldURI="contacts:JobTitle"/><t:Contact><t:JobTitle>After restart</t:JobTitle></t:Contact></t:SetItemField>` +
		`<t:SetItemField><t:FieldURI FieldURI="contacts:EmailAddresses"/><t:Contact><t:EmailAddresses><t:Entry Key="EmailAddress1">after@example.invalid</t:Entry></t:EmailAddresses></t:Contact></t:SetItemField>` +
		`</t:Updates></t:ItemChange></m:ItemChanges>`
	request("UpdateItem", "", update)
	reopen()
	afterUpdate := observeContacts(&beforeUpdate.Sequence)
	if afterUpdate.Sequence <= beforeUpdate.Sequence || afterUpdate.MessageCount != beforeUpdate.MessageCount ||
		uint64(len(afterUpdate.MessageIDs)) != afterUpdate.MessageCount {
		t.Fatal("address book marker did not advance after the contact edit and restart")
	}
	changed := syncRequest("contacts", cursor)
	changedID, newKey := soapItemID(changed)
	if changedID != id || newKey == changeKey || !strings.Contains(changed, "After restart") ||
		!strings.Contains(changed, "after@example.invalid") || strings.Contains(changed, "before@example.invalid") ||
		strings.Contains(changed, "keep@example.invalid") || !strings.Contains(changed, name) ||
		soapText(changed, "Birthday") != "2000-02-29T00:00:00Z" {
		t.Fatal("restarted gateway did not serve the native contact update with the original cursor")
	}
	calendarCursor := soapText(syncRequest("calendar", ""), "SyncState")
	if calendarCursor == "" {
		t.Fatal("initial EWS calendar sync did not return a cursor")
	}
	subject := "EWSGo CalDAV " + rand.Text()
	appointment := `<m:Items><t:CalendarItem><t:Subject>` + subject + `</t:Subject><t:Location>Main room</t:Location>` +
		`<t:Importance>Normal</t:Importance><t:LegacyFreeBusyStatus>Busy</t:LegacyFreeBusyStatus>` +
		`<t:IsResponseRequested>true</t:IsResponseRequested><t:AllowNewTimeProposal>true</t:AllowNewTimeProposal>` +
		`<t:ExtendedProperty><t:ExtendedFieldURI PropertySetId="00062002-0000-0000-C000-000000000046" PropertyId="33303" PropertyType="Integer"/><t:Value>0</t:Value></t:ExtendedProperty>` +
		`<t:Start>2027-03-21T08:30:00Z</t:Start><t:End>2027-03-21T09:30:00Z</t:End>` +
		`<t:StartTimeZone Id="Europe/Rome"/><t:EndTimeZone Id="Europe/Rome"/>` +
		`<t:Recurrence><t:WeeklyRecurrence><t:Interval>1</t:Interval><t:DaysOfWeek>Sunday</t:DaysOfWeek><t:FirstDayOfWeek>Monday</t:FirstDayOfWeek></t:WeeklyRecurrence>` +
		`<t:NumberedRecurrence><t:StartDate>2027-03-21</t:StartDate><t:NumberOfOccurrences>3</t:NumberOfOccurrences></t:NumberedRecurrence></t:Recurrence></t:CalendarItem></m:Items>`
	createdSeries := request("CreateItem", ` SendMeetingInvitations="SendToNone"`, appointment)
	defer func() { removeFixture(core.CalendarFolder, core.AppointmentItem, subject) }()
	seriesID, _ := soapItemID(createdSeries)
	calendarAccount, err := backend.Authenticate(ctx, credentials.User, credentials.Password)
	if err != nil {
		t.Fatal(err)
	}
	defer calendarAccount.Close(ctx)
	items, err := calendarAccount.Mailbox().(core.AppointmentContentsReader).ListAppointments(ctx, calendarID)
	if err != nil {
		t.Fatal("read calendar contents for MAPI:", err)
	}
	foundSeries := false
	for _, item := range items {
		if item.Subject == subject {
			modified, ok := item.Identity.Properties[core.LastModifiedAt].(core.Timestamp)
			foundSeries = ok && !time.Time(modified).IsZero() && item.Identity.Properties[core.IsRead] == core.Bool(true)
			break
		}
	}
	if !foundSeries {
		t.Fatal("DAV series is missing the read state or modification date required by MAPI")
	}
	masterPage := request("FindItem", ` Traversal="Shallow"`, `<m:ItemShape><t:BaseShape>AllProperties</t:BaseShape><t:AdditionalProperties>`+
		`<t:FieldURI FieldURI="item:ReminderIsSet"/><t:FieldURI FieldURI="calendar:StartTimeZone"/><t:FieldURI FieldURI="calendar:Recurrence"/>`+
		`</t:AdditionalProperties></m:ItemShape><m:IndexedPageItemView MaxEntriesReturned="512" Offset="0" BasePoint="Beginning"/>`+
		`<m:ParentFolderIds><t:DistinguishedFolderId Id="calendar"/></m:ParentFolderIds>`)
	if !strings.Contains(masterPage, seriesID) || !strings.Contains(masterPage, "RecurringMaster") ||
		!strings.Contains(masterPage, `Id="Europe/Rome"`) || strings.Contains(masterPage, "OriginalStart") {
		t.Fatal("unexpanded calendar did not return the master and its time zone")
	}
	delta := syncRequest("calendar", calendarCursor)
	deltaID, seriesKey := soapItemID(delta)
	if seriesID == "" || deltaID != seriesID || seriesKey == "" || soapText(delta, "CalendarItemType") != "RecurringMaster" {
		t.Fatal("series creation did not reach EWS calendar synchronization")
	}
	calendarCursor = soapText(delta, "SyncState")
	view := `<m:ItemShape><t:BaseShape>AllProperties</t:BaseShape></m:ItemShape><m:CalendarView StartDate="2027-03-28T00:00:00Z" EndDate="2027-03-29T00:00:00Z"/>` +
		`<m:ParentFolderIds><t:DistinguishedFolderId Id="calendar"/></m:ParentFolderIds>`
	occ := request("FindItem", ` Traversal="Shallow"`, view)
	occurrence := calendarFixture(t, occ, subject)
	occurrenceID, occurrenceKey := occurrence.ItemID.ID, occurrence.ItemID.ChangeKey
	if occurrenceID == "" || occurrenceID == seriesID || occurrenceKey == "" || occurrence.OriginalStart != "2027-03-28T07:30:00Z" ||
		occurrence.Type != "Occurrence" {
		t.Fatal("calendar view did not expand the expected occurrence")
	}
	patch := `<m:ItemChanges><t:ItemChange><t:ItemId Id="` + occurrenceID + `" ChangeKey="` + occurrenceKey +
		`"/><t:Updates><t:SetItemField><t:FieldURI FieldURI="calendar:Location"/><t:CalendarItem><t:Location>Occurrence room</t:Location></t:CalendarItem></t:SetItemField></t:Updates></t:ItemChange></m:ItemChanges>`
	saved := request("UpdateItem", ` SendMeetingInvitationsOrCancellations="SendToNone"`, patch)
	savedID, _ := soapItemID(saved)
	if savedID != occurrenceID || soapText(saved, "CalendarItemType") != "Exception" {
		t.Fatal("the occurrence ID changed when its details were updated")
	}
	reopen()
	delta = syncRequest("calendar", calendarCursor)
	syncedSeries, syncedKey := soapItemID(delta)
	if syncedSeries != seriesID || syncedKey == "" || syncedKey == seriesKey || soapText(delta, "Location") != "Main room" {
		t.Fatal("the original calendar cursor did not observe the master's new revision")
	}
	after := request("FindItem", ` Traversal="Shallow"`, view)
	exception := calendarFixture(t, after, subject)
	if exception.ItemID.ID != occurrenceID || exception.Location != "Occurrence room" || exception.OriginalStart != "2027-03-28T07:30:00Z" {
		t.Fatal("the exception did not persist in Cyrus after reopening the EWS store")
	}
	if soapText(syncRequest("inbox", ""), "SyncState") == "" {
		t.Fatal("combined profile did not provide its independent mail sync state")
	}

}

type calendarViewItem struct {
	ItemID struct {
		ID        string `xml:"Id,attr"`
		ChangeKey string `xml:"ChangeKey,attr"`
	} `xml:"ItemId"`
	Subject       string
	Location      string
	OriginalStart string
	Type          string `xml:"CalendarItemType"`
}

func calendarFixture(t *testing.T, payload, subject string) calendarViewItem {
	t.Helper()
	decoder := xml.NewDecoder(strings.NewReader(payload))
	for {
		token, err := decoder.Token()
		if err != nil {
			t.Fatalf("CalendarView did not include the fixture: %v", err)
		}
		element, ok := token.(xml.StartElement)
		if !ok || element.Name.Local != "CalendarItem" {
			continue
		}
		var item calendarViewItem
		if err := decoder.DecodeElement(&item, &element); err != nil {
			t.Fatal(err)
		}
		if item.Subject == subject {
			return item
		}
	}
}

func soapText(payload, local string) string {
	decoder := xml.NewDecoder(strings.NewReader(payload))
	for {
		token, err := decoder.Token()
		if err != nil {
			return ""
		}
		if element, ok := token.(xml.StartElement); ok && element.Name.Local == local &&
			element.Name.Space != "http://schemas.xmlsoap.org/soap/envelope/" {
			var value string
			if decoder.DecodeElement(&value, &element) == nil {
				return value
			}
			return ""
		}
	}
}

func soapItemID(payload string) (id, changeKey string) {
	decoder := xml.NewDecoder(strings.NewReader(payload))
	for {
		token, err := decoder.Token()
		if err != nil {
			return "", ""
		}
		if element, ok := token.(xml.StartElement); ok && element.Name.Local == "ItemId" {
			for _, attr := range element.Attr {
				switch attr.Name.Local {
				case "Id":
					id = attr.Value
				case "ChangeKey":
					changeKey = attr.Value
				}
			}
			return id, changeKey
		}
	}
}
