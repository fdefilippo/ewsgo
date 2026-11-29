// SPDX-FileCopyrightText: 2026 Defilippo srls info@defilippo.org
// SPDX-License-Identifier: AGPL-3.0-or-later

package mapi

import (
	"encoding/binary"
	"encoding/hex"
	"testing"
	"time"

	"ewsgo/internal/core"
)

func TestAppointmentGlobalIdentityKeepsImportedMeetingIdentity(t *testing.T) {
	const imported = "040000008200e00074c5b7101a82e00807d8051c3046642b576ac801000000000000000010000000622c639e40d09342b747a1672730cbba"
	const master = "040000008200e00074c5b7101a82e008000000003046642b576ac801000000000000000010000000622c639e40d09342b747a1672730cbba"
	if got := hex.EncodeToString(appointmentGlobalIdentity(imported)); got != master {
		t.Fatal("imported appointment lost the meeting identifier or retained the occurrence date")
	}
}

func TestCalendarMessagePropertiesAgreeWithContents(t *testing.T) {
	start := time.Date(2027, 2, 9, 11, 0, 0, 0, time.UTC)
	item := core.Appointment{
		Identity: core.Object{
			ID: "appointment:fixture", Parent: "calendar", Kind: core.AppointmentItem,
			Properties: core.Properties{core.CalendarSensitivity: core.Integer(2)},
		},
		Subject: "RE: Calendar fixture", Start: start, End: start.Add(time.Hour),
	}
	object, err := calendarAppointmentMessage(item, item.Identity.Parent)
	if err != nil {
		t.Fatal(err)
	}
	row := messageRow{object: object, special: core.CalendarFolder}
	table, err := projectCalendarSearchItem(row)
	if err != nil {
		t.Fatal(err)
	}
	sensitivity, _ := openedCalendarProperty(row, 0x00360003, nil, specificProperties{}, 1252)
	status := openedMessageProperty(row, storeBinding{}, 0x0e170003, true, 1252, false, 0)
	for _, field := range []struct {
		tag    uint32
		value  folderPropertyValue
		wanted core.Integer
	}{{0x00360003, sensitivity, 2}, {0x0e170003, status, 0}} {
		if table.values[fixedContentsProperty(field.tag)] != field.wanted || field.value.kind != 3 ||
			len(field.value.data) != 4 || binary.LittleEndian.Uint32(field.value.data) != uint32(field.wanted) {
			t.Errorf("property %08x disagrees between the Calendar table and the opened appointment", field.tag)
		}
	}
	if got := table.values[fixedContentsProperty(0x0e1d001f)]; got != core.Text("Calendar fixture") {
		t.Errorf("normalized subject = %v", got)
	}
}
