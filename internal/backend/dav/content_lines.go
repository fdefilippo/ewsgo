// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package dav

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"ewsgo/internal/core"
)

type contentLine struct {
	descriptor string
	value      string
}

func decodeLines(body []byte) ([]contentLine, error) {
	if len(body) == 0 || len(body) > maxResourceSize || !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 {
		return nil, core.ErrInvalid
	}
	var lines []contentLine
	body = bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
	body = bytes.ReplaceAll(body, []byte("\n "), nil)
	body = bytes.ReplaceAll(body, []byte("\n\t"), nil)
	for raw := range strings.SplitSeq(strings.TrimSuffix(string(body), "\n"), "\n") {
		quoted := false
		colon := -1
		for i, r := range raw {
			if r == '"' {
				quoted = !quoted
			}
			if r == ':' && !quoted {
				colon = i
				break
			}
		}
		if colon < 1 || strings.ContainsRune(raw, '\r') {
			return nil, core.ErrInvalid
		}
		lines = append(lines, contentLine{raw[:colon], raw[colon+1:]})
	}
	return lines, nil
}

func encodeLines(lines []contentLine) []byte {
	var buffer bytes.Buffer
	for _, line := range lines {
		text := line.descriptor + ":" + line.value
		for len(text) > 75 {
			end := 75
			for !utf8.RuneStart(text[end]) {
				end--
			}
			buffer.WriteString(text[:end])
			buffer.WriteString("\r\n")
			text = " " + text[end:]
		}
		buffer.WriteString(text)
		buffer.WriteString("\r\n")
	}
	return buffer.Bytes()
}

func (l contentLine) name() string {
	name, _, _ := strings.Cut(l.descriptor, ";")
	if _, property, grouped := strings.Cut(name, "."); grouped {
		name = property
	}
	return strings.ToUpper(name)
}

func (l contentLine) param(name string) string {
	_, rest, _ := strings.Cut(l.descriptor, ";")
	for segment := range calendarParams(rest) {
		key, value, _ := strings.Cut(segment, "=")
		if strings.EqualFold(key, name) {
			return strings.Trim(value, "\"")
		}
	}
	return ""
}

func (l contentLine) withParam(name, value string) contentLine {
	base, rest, _ := strings.Cut(l.descriptor, ";")
	var descriptor strings.Builder
	descriptor.WriteString(base)
	for segment := range calendarParams(rest) {
		key, _, _ := strings.Cut(segment, "=")
		if !strings.EqualFold(key, name) {
			descriptor.WriteByte(';')
			descriptor.WriteString(segment)
		}
	}
	if value != "" {
		descriptor.WriteByte(';')
		descriptor.WriteString(name)
		descriptor.WriteByte('=')
		descriptor.WriteString(value)
	}
	return contentLine{descriptor.String(), l.value}
}

func calendarParams(rest string) func(func(string) bool) {
	return func(yield func(string) bool) {
		quoted := false
		start := 0
		for i, r := range rest {
			if r == '"' {
				quoted = !quoted
			}
			if r == ';' && !quoted {
				if !yield(rest[start:i]) {
					return
				}
				start = i + 1
			}
		}
		if start < len(rest) {
			yield(rest[start:])
		}
	}
}

var textEscapes = strings.NewReplacer("\\", "\\\\", "\r\n", "\\n", "\r", "\\n", "\n", "\\n", ";", "\\;", ",", "\\,")

func readText(raw string) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+1 < len(raw) {
			i++
			switch raw[i] {
			case 'n', 'N':
				b.WriteByte('\n')
			case '\\', ';', ',':
				b.WriteByte(raw[i])
			default:
				b.WriteByte('\\')
				b.WriteByte(raw[i])
			}
			continue
		}
		b.WriteByte(raw[i])
	}
	return b.String()
}

func splitValues(raw string, delimiter byte) []string {
	var values []string
	from := 0
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			i++
		case delimiter:
			values = append(values, raw[from:i])
			from = i + 1
		}
	}
	return append(values, raw[from:])
}

func contentValue(lines []contentLine, name string) string {
	for _, line := range lines {
		if line.name() == name {
			return line.value
		}
	}
	return ""
}
