// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package mapi

const addressCreationTemplates uint32 = 0x00000002

type specialTableRequest struct {
	flags   uint32
	state   *STAT
	version *uint32
}

// MS-OXCMAPIHTTP 2.2.5.8.1 carries optional STAT and hierarchy version.
func parseSpecialTable(data []byte) (specialTableRequest, error) {
	r := reader{data: data}
	request := specialTableRequest{flags: r.u32()}
	if present := r.take(1); len(present) != 0 && present[0] != 0 {
		request.state = readSTAT(&r)
	}
	if present := r.take(1); len(present) != 0 && present[0] != 0 {
		version := r.u32()
		request.version = &version
	}
	r.blob(MaxAuxiliary)
	return request, r.done()
}

// MS-OXNSPI 3.1.4.1.3 permits an empty address creation table. The
// current directory exposes a flat recipient catalog without a hierarchy.
func specialTableResponse(request specialTableRequest, codepage uint32) []byte {
	var result uint32
	version := request.version
	if request.flags&addressCreationTemplates != 0 {
		// No address creation templates are provided for this locale.
		codepage = 0
	} else {
		result = 0x8004010e // OutOfResources: no maintained hierarchy.
		version = nil
		if request.state != nil {
			codepage = request.state.CodePage
		}
	}
	out := append32(append32(append32(nil, 0), result), codepage)
	if version != nil {
		out = append32(append(out, 0xff), *version)
	} else {
		out = append(out, 0)
	}
	return append32(append(out, 0), 0) // No rows and no auxiliary data.
}
