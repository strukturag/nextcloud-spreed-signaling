/**
 * Standalone signaling server for the Nextcloud Spreed app.
 * Copyright (C) 2019 struktur AG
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
package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/etcd"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/talk"
)

func TestBuiltinRoomSessions(t *testing.T) {
	t.Parallel()
	sessions, err := NewBuiltinRoomSessions(nil)
	require.NoError(t, err)

	testRoomSessions(t, sessions)
}

func TestBuiltinRoomSessionsBackends(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	sessions, err := NewBuiltinRoomSessions(nil)
	require.NoError(err)

	backend1 := talk.NewBackendFromEtcd("backend1", &etcd.BackendInformationEtcd{})
	backend2 := talk.NewBackendFromEtcd("backend2", &etcd.BackendInformationEtcd{})

	roomSessionId := api.RoomSessionId("the-room-session")
	s1 := &DummySession{
		publicId: "session1",
		backend:  backend1,
	}
	s2 := &DummySession{
		publicId: "session2",
		backend:  backend2,
	}

	require.NoError(sessions.SetRoomSession(s1, roomSessionId))
	// The same room session id of a different backend must not replace the
	// room session of the first backend.
	require.NoError(sessions.SetRoomSession(s2, roomSessionId))

	if sid, err := sessions.GetSessionId(backend1, roomSessionId); assert.NoError(err) {
		assert.Equal(s1.PublicId(), sid)
	}
	if sid, err := sessions.GetSessionId(backend2, roomSessionId); assert.NoError(err) {
		assert.Equal(s2.PublicId(), sid)
	}
	if sid, err := sessions.GetSessionId(nil, roomSessionId); assert.ErrorIs(err, ErrNoSuchRoomSession) {
		assert.Empty(sid)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if sid, err := sessions.LookupSessionId(ctx, backend1, roomSessionId, ""); assert.NoError(err) {
		assert.Equal(s1.PublicId(), sid)
	}
	if sid, err := sessions.LookupSessionId(ctx, backend2, roomSessionId, "reason"); assert.NoError(err) {
		assert.Equal(s2.PublicId(), sid)
	}

	// Pending joins of a room session id of one backend don't block lookups of
	// the same room session id of a different backend.
	finished := sessions.StartJoin(backend1, "other-room-session")
	defer finished()
	if sid, err := sessions.WaitForSessionId(ctx, backend2, "other-room-session"); assert.ErrorIs(err, ErrNoSuchRoomSession) {
		assert.Empty(sid)
	}

	sessions.DeleteRoomSession(s2)
	if sid, err := sessions.GetSessionId(backend2, roomSessionId); assert.ErrorIs(err, ErrNoSuchRoomSession) {
		assert.Empty(sid)
	}
	if sid, err := sessions.GetSessionId(backend1, roomSessionId); assert.NoError(err) {
		assert.Equal(s1.PublicId(), sid)
	}
}
