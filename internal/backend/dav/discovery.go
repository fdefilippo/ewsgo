// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"ewsgo/internal/core"
)

// Collection is a personal address book or calendar found by discovery.
// A locator is only valid in the session that discovered the collection.
type Collection struct {
	Href, DisplayName, Token                          string
	CanRead, CanCreate, CanUpdate, CanDelete, Default bool
	HasPrivileges                                     bool
	CalendarEvents, CalendarTasks                     bool
	session                                           *Session
	at                                                *url.URL
	scheduling                                        []string
}

type discoveryProperties struct {
	space, home, collection, mediaType string
}

func (k Kind) properties() discoveryProperties {
	if k == Calendar {
		return discoveryProperties{calendarNS, "calendar-home-set", "calendar", "text/calendar; charset=utf-8"}
	}
	return discoveryProperties{contactsNS, "addressbook-home-set", "addressbook", "text/vcard; charset=utf-8"}
}

func xmlName(space, local string) xml.Name { return xml.Name{Space: space, Local: local} }

func (s *Session) propfind(ctx context.Context, at *url.URL, depth string, allowRedirect bool, properties ...xml.Name) (multiStatus, *url.URL, error) {
	type property struct{ XMLName xml.Name }
	request := struct {
		XMLName xml.Name `xml:"DAV: propfind"`
		Props   struct {
			Properties []property `xml:",any"`
		} `xml:"DAV: prop"`
	}{}
	for _, name := range properties {
		request.Props.Properties = append(request.Props.Properties, property{name})
	}
	body, err := xml.Marshal(request)
	if err != nil {
		return multiStatus{}, nil, err
	}
	resp, err := s.request(ctx, "PROPFIND", at, http.Header{
		"Depth": {depth}, "Content-Type": {"application/xml; charset=utf-8"},
	}, body, maxXMLSize, allowRedirect)
	if err != nil {
		return multiStatus{}, nil, err
	}
	result, err := parseMultiStatus(resp)
	return result, resp.at, err
}

func oneRow(result multiStatus) (davRow, error) {
	if len(result.Rows) != 1 {
		return davRow{}, errDAVResponse
	}
	return result.Rows[0], nil
}

func (s *Session) principal(ctx context.Context) (*url.URL, error) {
	result, service, err := s.propfind(ctx, s.client.endpoint, "0", true, xmlName(davNS, "current-user-principal"))
	if err != nil {
		return nil, err
	}
	row, err := oneRow(result)
	if err != nil {
		return nil, err
	}
	return s.client.resolve(service, row.property(davNS, "current-user-principal").href())
}

// Discover follows the authenticated principal to its home set, returning
// only collections that report that principal as their DAV owner.
func (s *Session) Discover(ctx context.Context) ([]Collection, error) {
	return s.discover(ctx, false)
}

// DiscoverIncludingTasks also returns task-only calendar collections.
func (s *Session) DiscoverIncludingTasks(ctx context.Context) ([]Collection, error) {
	return s.discover(ctx, true)
}

func (s *Session) discover(ctx context.Context, includeTasks bool) ([]Collection, error) {
	principal, err := s.principal(ctx)
	if err != nil {
		return nil, fmt.Errorf("discover DAV principal: %w", err)
	}
	protocol := s.client.kind.properties()
	properties := []xml.Name{xmlName(protocol.space, protocol.home)}
	if s.client.kind == Calendar {
		properties = append(properties, xmlName(calendarNS, "schedule-inbox-URL"),
			xmlName(calendarNS, "schedule-outbox-URL"), xmlName(calendarNS, "calendar-user-address-set"))
	}
	result, _, err := s.propfind(ctx, principal, "0", false, properties...)
	if err != nil {
		return nil, fmt.Errorf("discover DAV home set: %w", err)
	}
	row, err := oneRow(result)
	if err != nil {
		return nil, fmt.Errorf("read DAV home properties: %w", err)
	}
	homeSet := row.property(protocol.space, protocol.home)
	if homeSet == nil {
		return nil, core.ErrUnsupported
	}
	defaultHref, err := s.defaultCalendar(ctx, principal, row.property(calendarNS, "schedule-inbox-URL").href())
	if err != nil {
		return nil, err
	}
	scheduling := s.schedulingAddresses(principal, row)
	var collections []Collection
	seen := make(map[string]bool)
	for _, home := range homeSet.Children {
		if home.XMLName != xmlName(davNS, "href") {
			continue
		}
		at, err := s.client.resolve(principal, home.Text)
		if err != nil {
			return nil, err
		}
		result, base, err := s.propfind(ctx, at, "1", false,
			xmlName(davNS, "owner"), xmlName(davNS, "resourcetype"),
			xmlName(davNS, "displayname"), xmlName(davNS, "current-user-privilege-set"),
			xmlName(davNS, "sync-token"), xmlName(calendarNS, "supported-calendar-component-set"))
		if err != nil {
			return nil, err
		}
		for _, row := range result.Rows {
			collection, err := s.collection(row, base, principal, defaultHref, protocol, includeTasks)
			if err != nil {
				return nil, err
			}
			if collection.at != nil && !seen[collection.Href] {
				seen[collection.Href] = true
				collection.scheduling = scheduling
				collections = append(collections, collection)
			}
		}
	}
	slices.SortFunc(collections, func(a, b Collection) int { return strings.Compare(a.Href, b.Href) })
	return collections, nil
}

func (s *Session) defaultCalendar(ctx context.Context, principal *url.URL, inboxHref string) (string, error) {
	if inboxHref == "" {
		return "", nil
	}
	inbox, err := s.client.resolve(principal, inboxHref)
	if err != nil {
		return "", err
	}
	result, _, err := s.propfind(ctx, inbox, "0", false, xmlName(calendarNS, "schedule-default-calendar-URL"))
	if err != nil {
		return "", err
	}
	row, err := oneRow(result)
	if err != nil {
		return "", err
	}
	href := row.property(calendarNS, "schedule-default-calendar-URL").href()
	if href == "" {
		return "", nil
	}
	at, err := s.client.resolve(inbox, href)
	if err != nil {
		return "", err
	}
	return at.Path, nil
}

func (s *Session) collection(row davRow, home, principal *url.URL, defaultHref string, protocol discoveryProperties, includeTasks bool) (Collection, error) {
	resourceType := row.property(davNS, "resourcetype")
	if resourceType == nil || findProperty(resourceType.Children, protocol.space, protocol.collection) == nil {
		return Collection{}, nil
	}
	var events, tasks bool
	if s.client.kind == Calendar {
		components := row.property(calendarNS, "supported-calendar-component-set")
		events = components == nil || supportsComponent(components, "VEVENT")
		tasks = components != nil && supportsComponent(components, "VTODO")
		if !events && !(includeTasks && tasks) {
			return Collection{}, nil
		}
	}
	ownerHref := row.property(davNS, "owner").href()
	if ownerHref == "" {
		return Collection{}, nil
	}
	owner, err := s.client.resolve(home, ownerHref)
	if err != nil || owner.Path != principal.Path || owner.RawQuery != principal.RawQuery {
		return Collection{}, nil
	}
	at, err := s.client.resolve(home, row.Href)
	if err != nil {
		return Collection{}, err
	}
	if !strings.HasSuffix(at.Path, "/") || at.RawQuery != "" || !directChild(home.Path, at.Path) {
		return Collection{}, errDAVResponse
	}
	privileges := row.property(davNS, "current-user-privilege-set")
	return Collection{
		Href: at.EscapedPath(), DisplayName: row.property(davNS, "displayname").value(),
		Token: row.property(davNS, "sync-token").value(), Default: at.Path == defaultHref,
		HasPrivileges: privileges != nil, CanRead: hasPrivilege(privileges, "read"),
		CanCreate: hasPrivilege(privileges, "bind"), CanUpdate: hasPrivilege(privileges, "write-content"),
		CanDelete:      hasPrivilege(privileges, "unbind"),
		CalendarEvents: events, CalendarTasks: tasks,
		session: s, at: at,
	}, nil
}

func directChild(parent, child string) bool {
	return path.Dir(strings.TrimSuffix(child, "/")) == path.Clean(parent) && path.Clean(parent) != path.Clean(child)
}

func supportsComponent(components *xmlProperty, name string) bool {
	for _, component := range components.Children {
		if component.XMLName == xmlName(calendarNS, "comp") {
			for _, attr := range component.Attrs {
				if attr.Name.Space == "" && attr.Name.Local == "name" && attr.Value == name {
					return true
				}
			}
		}
	}
	return false
}

func hasPrivilege(set *xmlProperty, privilege string) bool {
	if set == nil {
		return false
	}
	for _, child := range set.Children {
		if child.XMLName == xmlName(davNS, "privilege") {
			for _, p := range child.Children {
				if p.XMLName.Space == davNS && (p.XMLName.Local == privilege || p.XMLName.Local == "all" ||
					p.XMLName.Local == "write" && (privilege == "bind" || privilege == "write-content" || privilege == "unbind")) {
					return true
				}
			}
		}
	}
	return false
}
