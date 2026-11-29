// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"ewsgo/internal/core"
)

type cardBinding struct {
	name, typeName string
	slot           int
	fields         []core.ContactField
}

var cardBindings = []cardBinding{
	{"FN", "", 1, []core.ContactField{"DisplayName"}},
	{"N", "", 1, []core.ContactField{"Surname", "GivenName", "MiddleName", "", ""}},
	{"NICKNAME", "", 1, []core.ContactField{"Nickname"}},
	{"ORG", "", 1, []core.ContactField{"CompanyName", "Department"}},
	{"TITLE", "", 1, []core.ContactField{"JobTitle"}},
	{"URL", "", 1, []core.ContactField{"BusinessHomePage"}},
	{"NOTE", "", 1, []core.ContactField{"Body"}},
	{"BDAY", "", 1, []core.ContactField{"Birthday"}},
	{"EMAIL", "", 1, []core.ContactField{"EmailAddress1"}},
	{"EMAIL", "", 2, []core.ContactField{"EmailAddress2"}},
	{"EMAIL", "", 3, []core.ContactField{"EmailAddress3"}},
	{"TEL", "WORK", 1, []core.ContactField{"BusinessPhone"}},
	{"TEL", "WORK", 2, []core.ContactField{"BusinessPhone2"}},
	{"TEL", "HOME", 1, []core.ContactField{"HomePhone"}},
	{"TEL", "HOME", 2, []core.ContactField{"HomePhone2"}},
	{"TEL", "CELL", 1, []core.ContactField{"MobilePhone"}},
	{"TEL", "WORK,FAX", 1, []core.ContactField{"BusinessFax"}},
	{"TEL", "HOME,FAX", 1, []core.ContactField{"HomeFax"}},
	{"TEL", "OTHER", 1, []core.ContactField{"OtherTelephone"}},
	{"ADR", "WORK", 1, []core.ContactField{"", "", "BusinessStreet", "BusinessCity", "BusinessState", "BusinessPostalCode", "BusinessCountryOrRegion"}},
	{"ADR", "HOME", 1, []core.ContactField{"", "", "HomeStreet", "HomeCity", "HomeState", "HomePostalCode", "HomeCountryOrRegion"}},
	{"ADR", "OTHER", 1, []core.ContactField{"", "", "OtherStreet", "OtherCity", "OtherState", "OtherPostalCode", "OtherCountryOrRegion"}},
}

type vcard struct {
	lines    []contentLine
	uid      string
	modified time.Time
}

func parseCard(body []byte) (vcard, error) {
	lines, err := decodeLines(body)
	if err != nil || len(lines) < 3 || lines[0].name() != "BEGIN" || !strings.EqualFold(lines[0].value, "VCARD") ||
		lines[len(lines)-1].name() != "END" || !strings.EqualFold(lines[len(lines)-1].value, "VCARD") {
		return vcard{}, core.ErrInvalid
	}
	version := contentValue(lines, "VERSION")
	if version != "3.0" && version != "4.0" {
		return vcard{}, core.ErrUnsupported
	}
	card := vcard{lines: lines}
	for _, line := range lines[1 : len(lines)-1] {
		switch line.name() {
		case "BEGIN", "END":
			return vcard{}, core.ErrInvalid
		case "UID":
			if card.uid != "" || line.value == "" {
				return vcard{}, core.ErrInvalid
			}
			card.uid = readText(line.value)
		}
	}
	if !validContentUID(card.uid) {
		return vcard{}, core.ErrInvalid
	}
	return card, nil
}

func validContentUID(uid string) bool {
	return uid != "" && len(uid) <= 1024 && utf8.ValidString(uid) && !strings.ContainsAny(uid, "\x00\r\n")
}

func newCard(uid string) vcard {
	return vcard{uid: uid, lines: []contentLine{
		{"BEGIN", "VCARD"}, {"VERSION", "3.0"}, {"UID", textEscapes.Replace(uid)}, {"FN", ""}, {"N", ";;;;"},
		{"REV", time.Now().UTC().Format("20060102T150405Z")}, {"END", "VCARD"},
	}}
}

func (b cardBinding) matches(line contentLine) bool {
	if line.name() != b.name {
		return false
	}
	if b.typeName == "" {
		return true
	}
	types := strings.Split(strings.ToUpper(line.param("TYPE")), ",")
	if b.typeName == "OTHER" {
		return !slices.Contains(types, "WORK") && !slices.Contains(types, "HOME") &&
			!slices.Contains(types, "CELL") && !slices.Contains(types, "FAX")
	}
	place, fax := strings.CutSuffix(b.typeName, ",FAX")
	return slices.Contains(types, place) && (b.name != "TEL" || slices.Contains(types, "FAX") == fax)
}

func (b cardBinding) positions(lines []contentLine) map[int]int {
	positions := make(map[int]int)
	var implicit []int
	for i, line := range lines {
		if !b.matches(line) {
			continue
		}
		slot, _ := strconv.Atoi(line.param("X-EWSGO-SLOT"))
		if slot > 0 && slot <= 3 {
			if _, exists := positions[slot]; !exists {
				positions[slot] = i
				continue
			}
		}
		implicit = append(implicit, i)
	}
	slot := 1
	for _, position := range implicit {
		for {
			if _, occupied := positions[slot]; !occupied {
				break
			}
			slot++
		}
		positions[slot] = position
		slot++
	}
	return positions
}

func cardValue(line contentLine) string {
	if line.name() == "TEL" && strings.HasPrefix(strings.ToLower(line.value), "tel:") {
		return readText(line.value[4:])
	}
	return readText(line.value)
}

func (card *vcard) markModified() {
	value := time.Now().UTC().Format("20060102T150405Z")
	for i, line := range card.lines {
		if line.name() == "REV" {
			card.lines[i].value = value
			return
		}
	}
	card.lines = slices.Insert(card.lines, len(card.lines)-1, contentLine{"REV", value})
}

func (card vcard) group() bool {
	return strings.EqualFold(contentValue(card.lines, "KIND"), "group") ||
		strings.EqualFold(contentValue(card.lines, "X-ADDRESSBOOKSERVER-KIND"), "group")
}

func (card vcard) contact() (core.Contact, error) {
	if card.group() {
		return core.Contact{}, core.ErrUnsupported
	}
	var contact core.Contact
	fields := contactFields(&contact)
	for _, binding := range cardBindings {
		position, found := binding.positions(card.lines)[binding.slot]
		if !found {
			continue
		}
		line := card.lines[position]
		if len(binding.fields) == 1 {
			*fields[binding.fields[0]] = cardValue(line)
			continue
		}
		parts := splitValues(line.value, ';')
		for i, key := range binding.fields {
			if key != "" && i < len(parts) {
				*fields[key] = readText(parts[i])
			}
		}
	}
	contact.FileAs = readText(contentValue(card.lines, "SORT-STRING"))
	if contact.FileAs == "" {
		contact.FileAs = contact.DisplayName
	}
	birthday := contact.Birthday
	contact.Birthday = ""
	for _, layout := range []string{time.DateOnly, "20060102"} {
		if date, err := time.Parse(layout, birthday); err == nil && date.Year() > 0 {
			contact.Birthday = date.Format(time.DateOnly)
			break
		}
	}
	return contact, nil
}

func (card *vcard) apply(patch core.ContactPatch) error {
	if len(patch) == 0 {
		return core.ErrInvalid
	}
	var contact core.Contact
	allowed := contactFields(&contact)
	for field, value := range patch {
		if allowed[field] == nil {
			return core.ErrUnsupported
		}
		if strings.ContainsRune(value, 0) || !utf8.ValidString(value) {
			return core.ErrInvalid
		}
		if len(value) > 65536 {
			return core.ErrLimit
		}
	}
	for _, binding := range cardBindings {
		positions := binding.positions(card.lines)
		position, found := positions[binding.slot]
		line := contentLine{descriptor: binding.name}
		if found {
			line = card.lines[position]
		} else if binding.typeName != "" {
			line.descriptor += ";TYPE=" + binding.typeName
		}
		var values []string
		if len(binding.fields) == 1 {
			values = []string{line.value}
		} else {
			values = splitValues(line.value, ';')
			for len(values) < len(binding.fields) {
				values = append(values, "")
			}
		}
		changed := false
		for i, field := range binding.fields {
			if value, ok := patch[field]; ok && field != "" {
				if field == "Birthday" && value != "" {
					date, err := time.Parse(time.DateOnly, value)
					if err != nil || date.Year() < 1 {
						return core.ErrInvalid
					}
					line.descriptor = "BDAY"
					if contentValue(card.lines, "VERSION") == "4.0" {
						value = date.Format("20060102")
					}
				}
				values[i] = textEscapes.Replace(value)
				changed = true
			}
		}
		if !changed {
			continue
		}
		if binding.name == "TEL" && strings.HasPrefix(strings.ToLower(line.value), "tel:") && values[0] != "" {
			values[0] = "tel:" + values[0]
		}
		line.value = strings.Join(values, ";")
		if binding.name != "FN" && binding.name != "N" && strings.Trim(line.value, ";") == "" {
			if found {
				// Preserve the existing slot numbers of repeated native properties.
				for slot, index := range positions {
					if slot > binding.slot && slot <= 3 && card.lines[index].param("X-EWSGO-SLOT") == "" {
						card.lines[index].descriptor += ";X-EWSGO-SLOT=" + strconv.Itoa(slot)
					}
				}
				card.lines = slices.Delete(card.lines, position, position+1)
			}
			continue
		}
		if found {
			card.lines[position] = line
			continue
		}
		if binding.slot > 1 {
			line.descriptor += ";X-EWSGO-SLOT=" + strconv.Itoa(binding.slot)
		}
		card.lines = slices.Insert(card.lines, len(card.lines)-1, line)
	}
	if contentValue(card.lines, "FN") == "" {
		contact, err := card.contact()
		if err != nil {
			return err
		}
		name := strings.Join(slices.DeleteFunc([]string{contact.GivenName, contact.MiddleName, contact.Surname},
			func(part string) bool { return strings.TrimSpace(part) == "" }), " ")
		if name == "" {
			for _, email := range contact.Emails {
				if email != "" {
					name = email
					break
				}
			}
		}
		if name == "" {
			return core.ErrInvalid
		}
		for i, line := range card.lines {
			if line.name() == "FN" {
				card.lines[i].value = textEscapes.Replace(name)
				return nil
			}
		}
		card.lines = slices.Insert(card.lines, len(card.lines)-1, contentLine{"FN", textEscapes.Replace(name)})
	}
	return nil
}

func contactFields(c *core.Contact) map[core.ContactField]*string {
	return map[core.ContactField]*string{
		"DisplayName": &c.DisplayName, "GivenName": &c.GivenName, "MiddleName": &c.MiddleName, "Surname": &c.Surname,
		"Nickname": &c.Nickname, "CompanyName": &c.CompanyName, "Department": &c.Department, "JobTitle": &c.JobTitle,
		"BusinessHomePage": &c.WebPage, "Body": &c.Notes, "Birthday": &c.Birthday,
		"EmailAddress1": &c.Emails[0], "EmailAddress2": &c.Emails[1], "EmailAddress3": &c.Emails[2],
		"BusinessPhone": &c.BusinessPhone, "BusinessPhone2": &c.BusinessPhone2, "HomePhone": &c.HomePhone,
		"HomePhone2": &c.HomePhone2, "MobilePhone": &c.MobilePhone, "BusinessFax": &c.BusinessFax,
		"HomeFax": &c.HomeFax, "OtherTelephone": &c.OtherPhone,
		"BusinessStreet": &c.BusinessAddress.Street, "BusinessCity": &c.BusinessAddress.City, "BusinessState": &c.BusinessAddress.State,
		"BusinessPostalCode": &c.BusinessAddress.PostalCode, "BusinessCountryOrRegion": &c.BusinessAddress.Country,
		"HomeStreet": &c.HomeAddress.Street, "HomeCity": &c.HomeAddress.City, "HomeState": &c.HomeAddress.State,
		"HomePostalCode": &c.HomeAddress.PostalCode, "HomeCountryOrRegion": &c.HomeAddress.Country,
		"OtherStreet": &c.OtherAddress.Street, "OtherCity": &c.OtherAddress.City, "OtherState": &c.OtherAddress.State,
		"OtherPostalCode": &c.OtherAddress.PostalCode, "OtherCountryOrRegion": &c.OtherAddress.Country,
	}
}
