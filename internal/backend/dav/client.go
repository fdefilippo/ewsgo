// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package dav talks to the CalDAV and CardDAV services of an authenticated backend.
package dav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"ewsgo/internal/core"
)

const (
	davNS      = "DAV:"
	calendarNS = "urn:ietf:params:xml:ns:caldav"
	contactsNS = "urn:ietf:params:xml:ns:carddav"
	maxXMLSize = 8 << 20
	maxRows    = 20_000
)

var (
	errDAVResponse = errors.New("unexpected DAV response")
	errDAVRequest  = errors.New("DAV service unavailable")
)

// Kind identifies the type of collection discovered at an endpoint.
type Kind uint8

const (
	Calendar Kind = iota + 1
	AddressBook
)

type Client struct {
	endpoint *url.URL
	http     *http.Client
	kind     Kind
}

// New validates a DAV discovery URL against the configured JMAP origin.
func New(kind Kind, discoveryURL, jmapURL string, transport http.RoundTripper) (*Client, error) {
	if kind != Calendar && kind != AddressBook {
		return nil, core.ErrInvalid
	}
	endpoint, err := url.Parse(discoveryURL)
	if err != nil || !validEndpoint(endpoint) {
		return nil, core.ErrInvalid
	}
	mail, err := url.Parse(jmapURL)
	if err != nil || !validEndpoint(mail) || !sameOrigin(mail, endpoint) {
		return nil, core.ErrInvalid
	}
	return &Client{endpoint: endpoint, kind: kind, http: &http.Client{
		Transport: transport,
		Timeout:   20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}, nil
}

func validEndpoint(u *url.URL) bool {
	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.Opaque == ""
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Hostname(), b.Hostname()) && httpsPort(a) == httpsPort(b)
}

func httpsPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	return "443"
}

func (c *Client) resolve(base *url.URL, href string) (*url.URL, error) {
	if href == "" || len(href) > 4096 {
		return nil, errDAVResponse
	}
	u, err := base.Parse(href)
	if err != nil || !validEndpoint(u) || !sameOrigin(c.endpoint, u) ||
		strings.ContainsAny(u.Path, "\\\x00") || strings.Contains(strings.ToLower(u.EscapedPath()), "%2f") ||
		path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/") && u.Path != "/" {
		return nil, errDAVResponse
	}
	return u, nil
}

// A Session belongs to a single authenticated gateway request. Close releases
// its credentials after that request. It must not race with an active request.
type Session struct {
	client   *Client
	user     string
	password string
}

func (c *Client) Session(user, password string) *Session {
	return &Session{client: c, user: user, password: password}
}

func (s *Session) Close() {
	s.user, s.password = "", ""
}

type response struct {
	status int
	header http.Header
	body   []byte
	at     *url.URL
}

func (s *Session) request(ctx context.Context, method string, at *url.URL, headers http.Header, body []byte, limit int, discover bool) (response, error) {
	if s.user == "" || s.password == "" {
		return response{}, core.ErrClosed
	}
	for redirects := 0; ; redirects++ {
		req, err := http.NewRequestWithContext(ctx, method, at.String(), bytes.NewReader(body))
		if err != nil {
			return response{}, errDAVResponse
		}
		req.Header = headers.Clone()
		if req.Header == nil {
			req.Header = make(http.Header)
		}
		req.SetBasicAuth(s.user, s.password)
		resp, err := s.client.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return response{}, ctx.Err()
			}
			return response{}, errDAVRequest
		}
		status := resp.StatusCode
		switch status {
		case 301, 302, 307, 308:
			resp.Body.Close()
			if !discover || redirects >= 4 {
				return response{}, errDAVResponse
			}
			at, err = s.client.resolve(at, resp.Header.Get("Location"))
			if err != nil {
				return response{}, err
			}
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
		resp.Body.Close()
		if err != nil {
			return response{}, errDAVRequest
		}
		if len(data) > limit {
			return response{}, core.ErrLimit
		}
		return response{status: status, header: resp.Header, body: data, at: at}, nil
	}
}

func checkStatus(status int, expected ...int) error {
	for _, code := range expected {
		if status == code {
			return nil
		}
	}
	switch status {
	case http.StatusUnauthorized:
		return core.ErrAuthentication
	case http.StatusForbidden:
		return core.ErrAccessDenied
	case http.StatusNotFound:
		return core.ErrNotFound
	case http.StatusConflict, http.StatusPreconditionFailed:
		return core.ErrConflict
	case http.StatusRequestEntityTooLarge, http.StatusInsufficientStorage:
		return core.ErrLimit
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return core.ErrUnsupported
	default:
		return errDAVResponse
	}
}

type xmlProperty struct {
	XMLName  xml.Name
	Text     string        `xml:",chardata"`
	Children []xmlProperty `xml:",any"`
	Attrs    []xml.Attr    `xml:",any,attr"`
}

func findProperty(props []xmlProperty, space, local string) *xmlProperty {
	name := xml.Name{Space: space, Local: local}
	for i := range props {
		if props[i].XMLName == name {
			return &props[i]
		}
	}
	return nil
}

func (p *xmlProperty) value() string {
	if p == nil {
		return ""
	}
	return p.Text
}

func (p *xmlProperty) href() string {
	if p == nil {
		return ""
	}
	return findProperty(p.Children, davNS, "href").value()
}

// propValues decodes the arbitrary properties nested in DAV:prop. The
// ordinary namespace-qualified fields live on the containing response.
type propValues struct {
	Properties []xmlProperty `xml:",any"`
}

type davRow struct {
	Href   string `xml:"DAV: href"`
	Status string `xml:"DAV: status"`
	Stats  []struct {
		Status string     `xml:"DAV: status"`
		Props  propValues `xml:"DAV: prop"`
	} `xml:"DAV: propstat"`
}

func (row davRow) property(space, local string) *xmlProperty {
	for _, stat := range row.Stats {
		code := strings.Fields(stat.Status)
		if len(code) >= 2 && code[1] == "200" {
			if p := findProperty(stat.Props.Properties, space, local); p != nil {
				return p
			}
		}
	}
	return nil
}

type multiStatus struct {
	XMLName xml.Name `xml:"DAV: multistatus"`
	Rows    []davRow `xml:"DAV: response"`
	Token   string   `xml:"DAV: sync-token"`
}

func parseMultiStatus(resp response) (multiStatus, error) {
	if err := checkStatus(resp.status, http.StatusMultiStatus); err != nil {
		return multiStatus{}, err
	}
	var result multiStatus
	if err := xml.Unmarshal(resp.body, &result); err != nil {
		return multiStatus{}, errDAVResponse
	}
	if len(result.Rows) > maxRows {
		return multiStatus{}, core.ErrLimit
	}
	return result, nil
}
