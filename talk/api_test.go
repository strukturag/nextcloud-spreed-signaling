/**
 * Standalone signaling server for the Nextcloud Spreed app.
 * Copyright (C) 2017 struktur AG
 *
 * @author Joachim Bauch <bauch@struktur.de>
 *
 * @license GNU AGPL version 3 or any later version
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 */
package talk

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/internal"
)

func TestBackendChecksum(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	rnd := internal.RandomString(32)
	body := []byte{1, 2, 3, 4, 5}
	secret := []byte("shared-secret")

	check1 := CalculateBackendChecksum(rnd, body, secret)
	check2 := CalculateBackendChecksum(rnd, body, secret)
	assert.Equal(check1, check2, "Expected equal checksums")

	assert.True(ValidateBackendChecksumValue(check1, rnd, body, secret), "Checksum should be valid")
	assert.False(ValidateBackendChecksumValue(check1[1:], rnd, body, secret), "Checksum should not be valid")
	assert.False(ValidateBackendChecksumValue(check1[:len(check1)-1], rnd, body, secret), "Checksum should not be valid")

	request := &http.Request{
		Header: make(http.Header),
	}
	request.Header.Set("Spreed-Signaling-Random", rnd)
	request.Header.Set("Spreed-Signaling-Checksum", check1)
	assert.True(ValidateBackendChecksum(request, body, secret), "Checksum could not be validated from request")
}

func TestValidNumbers(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	valid := []string{
		"+12",
		"+12345",
	}
	invalid := []string{
		"+1",
		"12345",
		" +12345",
		" +12345 ",
		"+123-45",
	}
	for _, number := range valid {
		assert.True(isValidNumber(number), "number %s should be valid", number)
	}
	for _, number := range invalid {
		assert.False(isValidNumber(number), "number %s should not be valid", number)
	}
}

var roomRequestTypesWithObject = []string{
	"invite",
	"disinvite",
	"update",
	"incall",
	"participants",
	"message",
	"switchto",
	"dialout",
}

func TestBackendServerRoomRequest_CheckValid(t *testing.T) {
	t.Parallel()
	for _, requestType := range roomRequestTypesWithObject {
		request := &BackendServerRoomRequest{Type: requestType}
		assert.Error(t, request.CheckValid(), "type %s", requestType)
	}

	valid := []*BackendServerRoomRequest{
		{Type: "invite", Invite: &BackendRoomInviteRequest{}},
		{Type: "disinvite", Disinvite: &BackendRoomDisinviteRequest{}},
		{Type: "update", Update: &BackendRoomUpdateRequest{}},
		{Type: "delete", Delete: &BackendRoomDeleteRequest{}},
		// "delete" never reads its object, keep accepting it without one.
		{Type: "delete"},
		{Type: "incall", InCall: &BackendRoomInCallRequest{}},
		{Type: "participants", Participants: &BackendRoomParticipantsRequest{}},
		{Type: "message", Message: &BackendRoomMessageRequest{}},
		{Type: "switchto", SwitchTo: &BackendRoomSwitchToMessageRequest{}},
		{Type: "dialout", Dialout: &BackendRoomDialoutRequest{}},
		// Unknown types are rejected by the handler, not here.
		{Type: "unknown"},
	}
	for _, request := range valid {
		assert.NoError(t, request.CheckValid(), "type %s", request.Type)
	}
}
