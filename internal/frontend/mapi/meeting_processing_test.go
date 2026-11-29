// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package mapi

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestMeetingMessageSetReportsIndividualPropertyProblems(t *testing.T) {
	f := newOSTFixture(t)
	f.transport.EnableCalendarMetadataSpike()
	object, code := f.state.mailbox.lookup(f.handles[1], 4)
	if code != 0 {
		t.Fatal("open fixture object")
	}
	message := &openedMessage{meetingProcessEdit: true}
	object.message = message
	f.state.mailbox.objects[f.handles[1]] = object

	const unknownFixed = 0x10920003
	const unknownNamed = 0x800f0003
	op := []byte{ropSetProperties, 4, 1, 23, 0, 3, 0}
	op = append32(append32(op, unknownFixed), 46)
	op = append32(append32(op, unknownNamed), 79)
	op = append(append32(op, meetingProcessedTag), 1)
	expected := propertyProblemsResponse(ropSetProperties, 1, []faiPropertyProblem{
		{index: 0, tag: unknownFixed, code: NotSupported},
		{index: 1, tag: unknownNamed, code: NotSupported},
	})
	invalid := bytes.Clone(op)
	invalid[len(invalid)-1] = 2
	body, _ := f.execute(invalid, 65535)
	if binary.LittleEndian.Uint32(body[4:8]) == 0 || message.meetingProcessPending {
		t.Fatal("malformed client flag staged a write")
	}
	rop, _ := f.run(op)
	if !bytes.Equal(rop, expected) || !message.meetingProcessPending {
		t.Fatalf("unexpected response %x", rop)
	}
}
