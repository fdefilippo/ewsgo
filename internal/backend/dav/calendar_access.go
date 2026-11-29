// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"context"

	"ewsgo/internal/core"
)

// ReadPersonalCalendarGrants reads the native owner-only ACL, optionally with
// a public free/busy grant. More general ACLs require explicit principal and
// inheritance mapping before they can be reported as a complete observation.
func (s *Session) ReadPersonalCalendarGrants(ctx context.Context, collection Collection) ([]core.AccessGrant, error) {
	if collection.session != s || s.client.kind != Calendar || collection.at == nil || !collection.CalendarEvents {
		return nil, core.ErrUnsupported
	}
	result, _, err := s.propfind(ctx, collection.at, "0", false, xmlName(davNS, "owner"), xmlName(davNS, "acl"),
		xmlName(davNS, "current-user-principal"), xmlName(davNS, "current-user-privilege-set"))
	if err != nil {
		return nil, err
	}
	row, err := oneRow(result)
	if err != nil {
		return nil, err
	}
	location, err := s.client.resolve(collection.at, row.Href)
	if err != nil || location.String() != collection.at.String() {
		return nil, errDAVResponse
	}
	principal, err := s.client.resolve(collection.at, row.property(davNS, "current-user-principal").href())
	if err != nil {
		return nil, core.ErrUnsupported
	}
	owner, err := s.client.resolve(collection.at, row.property(davNS, "owner").href())
	if err != nil || owner.String() != principal.String() {
		return nil, core.ErrUnsupported
	}
	if !hasPrivilege(row.property(davNS, "current-user-privilege-set"), "read-acl") {
		return nil, core.ErrUnsupported
	}
	return personalCalendarGrants(row.property(davNS, "acl"))
}

func personalCalendarGrants(acl *xmlProperty) ([]core.AccessGrant, error) {
	if acl == nil || len(acl.Children) == 0 || len(acl.Children) > 2 {
		return nil, core.ErrUnsupported
	}
	var owner, public bool
	for _, ace := range acl.Children {
		if ace.XMLName != xmlName(davNS, "ace") || len(ace.Children) != 2 {
			return nil, core.ErrUnsupported
		}
		principal := findProperty(ace.Children, davNS, "principal")
		grant := findProperty(ace.Children, davNS, "grant")
		if principal == nil || grant == nil || len(principal.Children) != 1 || len(grant.Children) != 1 {
			return nil, core.ErrUnsupported
		}
		privilege := grant.Children[0]
		if privilege.XMLName != xmlName(davNS, "privilege") || len(privilege.Children) != 1 ||
			len(privilege.Children[0].Children) != 0 || len(principal.Children[0].Children) != 0 {
			return nil, core.ErrUnsupported
		}
		switch {
		case !owner && principal.Children[0].XMLName == xmlName(davNS, "self") && privilege.Children[0].XMLName == xmlName(davNS, "all"):
			owner = true
		case !public && principal.Children[0].XMLName == xmlName(davNS, "all") && privilege.Children[0].XMLName == xmlName(calendarNS, "read-free-busy"):
			public = true
		default:
			return nil, core.ErrUnsupported
		}
	}
	if !owner {
		return nil, core.ErrUnsupported
	}
	if public {
		return []core.AccessGrant{{Kind: core.AccessPublic, Rights: core.AccessFreeBusySimple}}, nil
	}
	return nil, nil
}
