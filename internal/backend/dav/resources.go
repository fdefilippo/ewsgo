// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/url"
	"strings"

	"ewsgo/internal/core"
)

const maxResourceSize = 4 << 20

type Change struct {
	Href, ETag string
	Deleted    bool
}

type ChangePage struct {
	Token   string
	Changes []Change
	More    bool
}

func (s *Session) resource(collection Collection, href string) (*url.URL, error) {
	if collection.session != s || collection.at == nil {
		return nil, core.ErrInvalid
	}
	at, err := s.client.resolve(collection.at, href)
	if err != nil {
		return nil, err
	}
	if at.RawQuery != "" || !directChild(collection.at.Path, at.Path) || strings.HasSuffix(at.Path, "/") {
		return nil, core.ErrInvalid
	}
	return at, nil
}

// Changes reads the page since a collection token. An empty token starts
// an initial enumeration. A truncated page has a new token and More set.
func (s *Session) Changes(ctx context.Context, collection Collection, token string) (ChangePage, error) {
	if collection.session != s || collection.at == nil || len(token) > 4096 {
		return ChangePage{}, core.ErrInvalid
	}
	request := struct {
		XMLName xml.Name `xml:"DAV: sync-collection"`
		Token   string   `xml:"DAV: sync-token"`
		Level   int      `xml:"DAV: sync-level"`
		Props   struct {
			ETag struct{} `xml:"DAV: getetag"`
		} `xml:"DAV: prop"`
	}{Token: token, Level: 1}
	body, err := xml.Marshal(request)
	if err != nil {
		return ChangePage{}, err
	}
	resp, err := s.request(ctx, "REPORT", collection.at, http.Header{"Depth": {"1"},
		"Content-Type": {"application/xml; charset=utf-8"}}, body, maxXMLSize, false)
	if err != nil {
		return ChangePage{}, err
	}
	if resp.status == http.StatusForbidden && token != "" {
		var envelope xmlProperty
		if xml.Unmarshal(resp.body, &envelope) == nil &&
			envelope.XMLName == xmlName(davNS, "error") &&
			findProperty(envelope.Children, davNS, "valid-sync-token") != nil {
			return ChangePage{}, core.ErrResync
		}
	}
	result, err := parseMultiStatus(resp)
	if err != nil {
		return ChangePage{}, err
	}
	if result.Token == "" || len(result.Token) > 4096 {
		return ChangePage{}, errDAVResponse
	}
	page := ChangePage{Token: result.Token}
	seen := make(map[string]bool)
	for _, row := range result.Rows {
		status := strings.Fields(row.Status)
		if len(status) >= 2 && status[1] == "507" {
			at, err := s.client.resolve(collection.at, row.Href)
			if err != nil || at.Path != collection.at.Path || at.RawQuery != "" || page.More {
				return ChangePage{}, errDAVResponse
			}
			page.More = true
			continue
		}
		at, err := s.resource(collection, row.Href)
		if err != nil || seen[at.Path] {
			return ChangePage{}, errDAVResponse
		}
		seen[at.Path] = true
		change := Change{Href: at.EscapedPath()}
		if len(status) >= 2 && status[1] == "404" {
			change.Deleted = true
		} else {
			if row.Status != "" && (len(status) < 2 || status[1] != "200") {
				return ChangePage{}, errDAVResponse
			}
			change.ETag = row.property(davNS, "getetag").value()
			if !isETag(change.ETag) {
				return ChangePage{}, errDAVResponse
			}
		}
		page.Changes = append(page.Changes, change)
	}
	if result.Token == token && (page.More || len(page.Changes) != 0) {
		return ChangePage{}, errDAVResponse
	}
	return page, nil
}

func isETag(etag string) bool {
	etag = strings.TrimPrefix(etag, "W/")
	if len(etag) < 2 || len(etag) > 4096 || etag[0] != '"' || etag[len(etag)-1] != '"' {
		return false
	}
	for _, char := range []byte(etag[1 : len(etag)-1]) {
		if char < 0x21 || char == '"' || char == 0x7f {
			return false
		}
	}
	return true
}

func StrongETag(etag string) bool { return isETag(etag) && !strings.HasPrefix(etag, "W/") }

type resourceBody struct {
	body               []byte
	etag, lastModified string
}

func (s *Session) Get(ctx context.Context, collection Collection, href string) ([]byte, string, error) {
	resource, err := s.readResource(ctx, collection, href)
	return resource.body, resource.etag, err
}

func (s *Session) readResource(ctx context.Context, collection Collection, href string) (resourceBody, error) {
	at, err := s.resource(collection, href)
	if err != nil {
		return resourceBody{}, err
	}
	// Match the representation used for DAV:getetag and conditional writes.
	// Cyrus returns a weak validator for compressed resource responses.
	headers := http.Header{"Accept": {s.client.kind.properties().mediaType}, "Accept-Encoding": {"identity"}}
	if s.client.kind == Calendar {
		// Request the original timezone components. Cyrus can otherwise
		// strip and persist them on GET, changing the sync REPORT's ETag.
		headers.Set("CalDAV-Timezones", "T")
	}
	resp, err := s.request(ctx, http.MethodGet, at, headers, nil, maxResourceSize, false)
	if err != nil {
		return resourceBody{}, err
	}
	if err := checkStatus(resp.status, http.StatusOK); err != nil {
		return resourceBody{}, err
	}
	etag := resp.header.Get("ETag")
	if etag != "" && !isETag(etag) {
		return resourceBody{}, errDAVResponse
	}
	return resourceBody{resp.body, etag, resp.header.Get("Last-Modified")}, nil
}

// Put creates when priorETag is empty and replaces a known version otherwise.
// An uncertain result must be reconciled by a read before another attempt.
func (s *Session) Put(ctx context.Context, collection Collection, href, priorETag string, data []byte) (string, error) {
	at, err := s.resource(collection, href)
	if err != nil {
		return "", err
	}
	if len(data) == 0 {
		return "", core.ErrInvalid
	}
	if len(data) > maxResourceSize {
		return "", core.ErrLimit
	}
	headers := http.Header{"Content-Type": {s.client.kind.properties().mediaType}}
	if priorETag == "" {
		if !collection.CanCreate {
			return "", core.ErrAccessDenied
		}
		headers.Set("If-None-Match", "*")
	} else {
		if !StrongETag(priorETag) {
			return "", core.ErrInvalid
		}
		if !collection.CanUpdate {
			return "", core.ErrAccessDenied
		}
		headers.Set("If-Match", priorETag)
	}
	return s.mutation(ctx, http.MethodPut, at, headers, data,
		http.StatusCreated, http.StatusOK, http.StatusNoContent)
}

func (s *Session) mutation(ctx context.Context, method string, at *url.URL, headers http.Header, body []byte, success ...int) (string, error) {
	resp, err := s.request(ctx, method, at, headers, body, maxXMLSize, false)
	if err == core.ErrClosed {
		return "", err
	}
	if err != nil || resp.status >= 500 && resp.status != http.StatusInsufficientStorage && resp.status != http.StatusNotImplemented {
		return "", core.ErrOutcomeUnknown
	}
	if err := checkStatus(resp.status, success...); err != nil {
		if resp.status >= 200 && resp.status < 300 {
			return "", core.ErrOutcomeUnknown
		}
		return "", err
	}
	etag := resp.header.Get("ETag")
	if etag != "" && !isETag(etag) {
		return "", core.ErrOutcomeUnknown
	}
	return etag, nil
}
