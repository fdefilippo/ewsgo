// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package jmap

import (
	"context"
	"net/mail"
	"strings"

	"ewsgo/internal/core"
)

// The personal JMAP profile exposes the authenticated owner when a native
// submission identity confirms that the Session username is its address.
func (s *session) Directory() core.DirectoryReader { return personalDirectory{s} }

type personalDirectory struct{ session *session }

func (d personalDirectory) Entries(ctx context.Context) ([]core.DirectoryEntry, error) {
	session := d.session
	owner := session.Identity()
	if session.upload == nil {
		return nil, core.ErrUnsupported
	}
	address, err := mail.ParseAddress(owner.Name)
	if err != nil || address.Address != owner.Name || len(owner.Name) > 320 {
		return nil, core.ErrUnsupported
	}
	identities, err := session.submissionIdentities(ctx)
	if err != nil {
		return nil, err
	}
	for _, identity := range identities {
		if strings.EqualFold(owner.Name, identity.Email) {
			return []core.DirectoryEntry{{Identity: owner, DisplayName: identity.Name, MailUser: true}}, nil
		}
	}
	return []core.DirectoryEntry{}, nil
}
