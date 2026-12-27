/**
 * Standalone signaling server for the Nextcloud Spreed app.
 * Copyright (C) 2026 struktur AG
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
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/dlintw/goconf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/async/events"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/talk"
)

var (
	testInCallStateTimeout = time.Duration(defaultInCallStateTimeoutSeconds) * time.Second
)

type inCallStateTest struct {
	t   *testing.T
	ctx context.Context

	roomId  string
	hubs    []*Hub
	clients []*TestClient
	ids     []api.PublicSessionId
	// Sessions each client assumes to be in the call.
	visible []map[api.PublicSessionId]bool
}

// newInCallStateTest creates two clients (on different hubs if clustered) that joined a
// room but not the call. No message is pending for them.
func newInCallStateTest(ctx context.Context, t *testing.T) *inCallStateTest {
	t.Helper()
	hub1, hub2, server1, server2 := createHubsForClusteredTest(t)
	hub1.inCallStateTimeout.Store(int64(testInCallStateTimeout))
	hub2.inCallStateTimeout.Store(int64(testInCallStateTimeout))

	client1, hello1 := NewTestClientWithHello(ctx, t, server1, hub1, testDefaultUserId+"1")
	t.Cleanup(client1.CloseWithBye)
	client2, hello2 := NewTestClientWithHello(ctx, t, server2, hub2, testDefaultUserId+"2")
	t.Cleanup(client2.CloseWithBye)

	roomId := "test-room"
	MustSucceed2(t, client1.JoinRoom, ctx, roomId)
	client1.RunUntilJoined(ctx, hello1.Hello)
	MustSucceed2(t, client2.JoinRoom, ctx, roomId)
	client1.RunUntilJoined(ctx, hello2.Hello)
	client2.RunUntilJoined(ctx, hello1.Hello, hello2.Hello)

	return &inCallStateTest{
		t:       t,
		ctx:     ctx,
		roomId:  roomId,
		hubs:    []*Hub{hub1, hub2},
		clients: []*TestClient{client1, client2},
		ids:     []api.PublicSessionId{hello1.Hello.SessionId, hello2.Hello.SessionId},
		visible: []map[api.PublicSessionId]bool{{}, {}},
	}
}

func (i *inCallStateTest) session(idx int) *ClientSession {
	i.t.Helper()
	session, ok := i.hubs[idx].GetSessionByPublicId(i.ids[idx]).(*ClientSession)
	require.True(i.t, ok)
	return session
}

func (i *inCallStateTest) resume(idx int) {
	i.t.Helper()
	i.clients[idx].Close()
	require.NoError(i.t, i.clients[idx].WaitForClientRemoved(i.ctx))

	client := NewTestClient(i.t, i.clients[idx].server, i.hubs[idx])
	i.t.Cleanup(client.CloseWithBye)
	require.NoError(i.t, client.SendHelloResume(i.session(idx).PrivateId()))
	if hello, ok := client.RunUntilHello(i.ctx); ok {
		require.Equal(i.t, i.ids[idx], hello.Hello.SessionId)
	}
	i.clients[idx] = client
}

func (i *inCallStateTest) user(idx int, inCall int) api.UserData {
	return api.UserData{
		"sessionId": i.ids[idx],
		"inCall":    inCall,
	}
}

func (i *inCallStateTest) sendInCall(request *talk.BackendRoomInCallRequest) {
	i.t.Helper()
	publishBackendRoomRequest(i.t, i.hubs[0], i.roomId, i.session(0).Backend(), &talk.BackendServerRoomRequest{
		Type:   "incall",
		InCall: request,
	})
}

// changeInCall only sends the changed session like versions of Talk that support the
// "changed-users" feature.
func (i *inCallStateTest) changeInCall(idx int, inCall int) {
	i.t.Helper()
	i.sendInCall(&talk.BackendRoomInCallRequest{
		InCall:  json.RawMessage(strconv.Itoa(inCall)),
		Changed: api.UserDataList{i.user(idx, inCall)},
	})
}

// expectInCall checks the in-call states that are received by a client.
func (i *inCallStateTest) expectInCall(idx int, expected map[api.PublicSessionId]int) {
	i.t.Helper()
	msg, ok := i.clients[idx].RunUntilMessage(i.ctx)
	if !ok {
		return
	}

	if update, ok := checkMessageParticipantsInCall(i.t, msg); ok {
		received := make(map[api.PublicSessionId]int)
		for _, user := range update.Users {
			if id, found := user.SessionId(); assert.True(i.t, found, "no session id in %+v", user) {
				inCall, _ := user["inCall"].(float64)
				received[id] = int(inCall)
			}
		}
		assert.Equal(i.t, expected, received, "wrong participants for client %d", idx+1)
	}
}

// runUntilVisible receives messages until a client assumes that exactly the given sessions
// are in the call. A participant that is not contained in an update didn't change.
func (i *inCallStateTest) runUntilVisible(idx int, expected ...api.PublicSessionId) {
	i.t.Helper()
	expected = slices.Sorted(slices.Values(expected))
	for {
		visible := slices.Sorted(maps.Keys(i.visible[idx]))
		if slices.Equal(expected, visible) {
			return
		}

		msg, ok := i.clients[idx].RunUntilMessage(i.ctx)
		if !ok {
			assert.Fail(i.t, "wrong participants", "expected %v in the call for client %d, got %v", expected, idx+1, visible)
			return
		} else if msg.Type != "event" || msg.Event.Target != "participants" || msg.Event.Type != "update" {
			continue
		}

		for _, user := range msg.Event.Update.Users {
			if id, found := user.SessionId(); assert.True(i.t, found, "no session id in %+v", user) {
				if isUserInCall(user) {
					i.visible[idx][id] = true
				} else {
					delete(i.visible[idx], id)
				}
			}
		}
	}
}

// joinCall lets both clients join the call.
func (i *inCallStateTest) joinCall() {
	i.t.Helper()
	i.changeInCall(0, FlagInCall)
	i.changeInCall(1, FlagInCall)
	i.runUntilVisible(0, i.ids...)
	i.runUntilVisible(1, i.ids...)
}

// waitSynced waits until the room of a session received the participants from other
// servers. It was created again if the session was the only one on its server.
func (i *inCallStateTest) waitSynced(idx int) {
	i.t.Helper()
	room := i.session(idx).GetRoom()
	require.NotNil(i.t, room)
	select {
	case <-room.synced:
	case <-i.ctx.Done():
		require.NoError(i.t, i.ctx.Err())
	}
}

func (i *inCallStateTest) expectNoMessage(idx int) {
	i.t.Helper()
	ctx, cancel := context.WithTimeout(i.ctx, 100*time.Millisecond)
	defer cancel()

	i.clients[idx].RunUntilErrorIs(ctx, ErrNoMessageReceived, context.DeadlineExceeded)
}

func (i *inCallStateTest) expireInCallState() {
	for _, hub := range i.hubs {
		hub.performHousekeeping(time.Now().Add(testInCallStateTimeout + time.Second))
	}
}

func runInCallStateTest(t *testing.T, test func(i *inCallStateTest)) {
	t.Helper()
	for _, subtest := range clusteredTests {
		t.Run(subtest, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
			defer cancel()

			test(newInCallStateTest(ctx, t))
		})
	}
}

// Clients that were in a call join the room and the call again after a restart. They
// leave the call if they receive a list of participants that doesn't contain them.
func TestInCallState_RejoinAfterRestart(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		i.changeInCall(0, FlagInCall)
		i.expectInCall(0, map[api.PublicSessionId]int{i.ids[0]: FlagInCall})
		i.changeInCall(1, FlagInCall)
		both := map[api.PublicSessionId]int{i.ids[0]: FlagInCall, i.ids[1]: FlagInCall}
		i.expectInCall(0, both)
		i.expectInCall(1, both)

		i.changeInCall(1, FlagDisconnected)
		left := map[api.PublicSessionId]int{i.ids[0]: FlagInCall, i.ids[1]: FlagDisconnected}
		i.expectInCall(0, left)
		i.expectInCall(1, left)

		i.expireInCallState()
		i.expectNoMessage(0)
		i.expectNoMessage(1)
	})
}

func TestInCallState_NotInCall(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		i.changeInCall(0, FlagInCall)
		i.expectInCall(0, map[api.PublicSessionId]int{i.ids[0]: FlagInCall})
		i.expectNoMessage(1)

		i.expireInCallState()
		i.expectInCall(1, map[api.PublicSessionId]int{i.ids[0]: FlagInCall, i.ids[1]: FlagDisconnected})

		i.changeInCall(0, FlagDisconnected)
		i.expectInCall(1, map[api.PublicSessionId]int{i.ids[0]: FlagDisconnected})
	})
}

func TestInCallState_LeaveBeforeTimeout(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		i.changeInCall(0, FlagInCall)
		i.expectInCall(0, map[api.PublicSessionId]int{i.ids[0]: FlagInCall})
		i.changeInCall(1, FlagDisconnected)
		i.expectInCall(1, map[api.PublicSessionId]int{i.ids[0]: FlagInCall, i.ids[1]: FlagDisconnected})
	})
}

// Resumed sessions are always notified about the participants in the call.
func TestInCallState_Resume(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		i.changeInCall(0, FlagInCall)
		i.expectInCall(0, map[api.PublicSessionId]int{i.ids[0]: FlagInCall})
		i.expectNoMessage(1)

		i.resume(1)
		i.expectNoMessage(1)

		i.changeInCall(1, FlagInCall)
		both := map[api.PublicSessionId]int{i.ids[0]: FlagInCall, i.ids[1]: FlagInCall}
		i.expectInCall(0, both)
		i.expectInCall(1, both)

		i.resume(1)
		i.expectInCall(1, both)
	})
}

// Older versions of Talk always send all participants that are in the call.
func TestInCallState_CompleteList(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		i.sendInCall(&talk.BackendRoomInCallRequest{
			InCall:  json.RawMessage(strconv.Itoa(FlagInCall)),
			Changed: api.UserDataList{i.user(0, FlagInCall)},
			Users:   api.UserDataList{i.user(0, FlagInCall), i.user(1, FlagInCall)}, // nolint
		})
		both := map[api.PublicSessionId]int{i.ids[0]: FlagInCall, i.ids[1]: FlagInCall}
		i.expectInCall(0, both)
		i.expectInCall(1, both)
	})
}

func TestInCallState_NoCall(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		i.expireInCallState()
		i.expectNoMessage(0)
		i.expectNoMessage(1)

		i.changeInCall(0, FlagInCall)
		inCall := map[api.PublicSessionId]int{i.ids[0]: FlagInCall}
		i.expectInCall(0, inCall)
		i.expectInCall(1, inCall)
	})
}

func TestInCallState_CallEndedForAll(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		i.changeInCall(0, FlagInCall)
		i.expectInCall(0, map[api.PublicSessionId]int{i.ids[0]: FlagInCall})

		i.sendInCall(&talk.BackendRoomInCallRequest{
			All:    true,
			InCall: json.RawMessage(strconv.Itoa(FlagDisconnected)),
		})
		for _, client := range i.clients {
			if msg, ok := client.RunUntilMessage(i.ctx); ok {
				checkMessageInCallAll(t, msg, i.roomId, FlagDisconnected)
			}
		}
	})
}

func TestInCallState_LeaveRoom(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		i.changeInCall(0, FlagInCall)
		i.expectInCall(0, map[api.PublicSessionId]int{i.ids[0]: FlagInCall})
		i.expectNoMessage(1)

		MustSucceed2(i.t, i.clients[1].JoinRoom, i.ctx, "")
		// Updates from federated rooms are not skipped.
		assert.False(i.t, i.session(1).skipParticipantsUpdate(&api.RoomEventServerMessage{}))
		i.expireInCallState()
		i.expectNoMessage(1)
	})
}

func TestInCallState_InternalClient(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	hub, _, _, server := CreateHubForTest(t)
	hub.inCallStateTimeout.Store(int64(testInCallStateTimeout))

	client := NewTestClient(t, server, hub)
	defer client.CloseWithBye()
	require.NoError(t, client.SendHelloInternalWithFeatures([]string{api.ClientFeatureInternalInCall}))
	hello := MustSucceed1(t, client.RunUntilHello, ctx)
	MustSucceed2(t, client.JoinRoom, ctx, "test-room")

	session, ok := hub.GetSessionByPublicId(hello.Hello.SessionId).(*ClientSession)
	require.True(t, ok)
	assert.False(t, session.skipParticipantsUpdate(&api.RoomEventServerMessage{}))
}

func TestInCallState_Timeout(t *testing.T) {
	t.Parallel()
	hub, _, _, _ := CreateHubForTest(t)
	for value, expected := range map[string]time.Duration{
		"":    testInCallStateTimeout,
		"-1":  testInCallStateTimeout,
		"0":   0,
		"120": 2 * time.Minute,
	} {
		config := goconf.NewConfigFile()
		if value != "" {
			config.AddOption("sessions", "incallstatetimeout", value)
		}
		hub.loadInCallStateTimeout(config)
		assert.Equal(t, expected, time.Duration(hub.inCallStateTimeout.Load()), "for \"%s\"", value)
	}
}

// Participants that left the call must be reported to all sessions, even if the session
// that left didn't leave the call before.
func TestInCallState_SessionClosed(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		i.joinCall()
		i.clients[1].CloseWithBye()
		i.runUntilVisible(0, i.ids[0])
	})
}

func TestInCallState_SessionExpired(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		i.joinCall()
		i.clients[1].Close()
		require.NoError(i.t, i.clients[1].WaitForClientRemoved(i.ctx))
		i.expectNoMessage(0)

		i.hubs[1].performHousekeeping(time.Now().Add(sessionExpireDuration + time.Second))
		i.runUntilVisible(0, i.ids[0])
	})
}

// A client that lost its connection creates a new session with the same room session. The
// participant must not be shown twice.
func TestInCallState_SessionReplaced(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		i.joinCall()
		i.clients[1].Close()
		require.NoError(i.t, i.clients[1].WaitForClientRemoved(i.ctx))

		roomSessionId := api.RoomSessionId(i.roomId + "-" + string(i.ids[1]))
		client, hello := NewTestClientWithHello(i.ctx, i.t, i.clients[0].server, i.hubs[0], testDefaultUserId+"2")
		i.t.Cleanup(client.CloseWithBye)
		MustSucceed3(i.t, client.JoinRoomWithRoomSession, i.ctx, i.roomId, roomSessionId)
		i.runUntilVisible(0, i.ids[0])

		i.hubs[1] = i.hubs[0]
		i.clients[1] = client
		i.ids[1] = hello.Hello.SessionId
		clear(i.visible[1])

		i.changeInCall(1, FlagInCall)
		i.runUntilVisible(0, i.ids...)
		i.runUntilVisible(1, i.ids...)
	})
}

// No additional update is sent if the session left the call before it left the room.
func TestInCallState_LeaveCallAndRoom(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		i.joinCall()
		i.changeInCall(1, FlagDisconnected)
		i.runUntilVisible(0, i.ids[0])
		i.runUntilVisible(1, i.ids[0])

		i.clients[1].CloseWithBye()
		if msg, ok := i.clients[0].RunUntilMessage(i.ctx); ok && assert.NotNil(i.t, msg.Event) {
			assert.Equal(i.t, "leave", msg.Event.Type)
		}
		i.expectNoMessage(0)
	})
}

// A session that joined the room again must not be notified that it left the call.
func TestInCallState_RejoinRoom(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		i.joinCall()
		left := time.Now()
		MustSucceed2(i.t, i.clients[1].JoinRoom, i.ctx, "")
		i.runUntilVisible(0, i.ids[0])

		MustSucceed2(i.t, i.clients[1].JoinRoom, i.ctx, i.roomId)
		i.waitSynced(1)
		// The event was delayed and is received after the session joined again.
		require.NoError(i.t, i.hubs[0].events.PublishBackendRoomMessage(i.roomId, i.session(0).Backend(), &events.AsyncMessage{
			Type: "asyncroom",
			AsyncRoom: &events.AsyncRoomMessage{
				Type:       "sessionleft",
				SessionId:  i.ids[1],
				ClientType: api.HelloClientTypeClient,
				LeftTime:   left.UnixNano(),
				InCall:     true,
			},
		}))
		i.changeInCall(1, FlagInCall)
		i.runUntilVisible(0, i.ids...)
		for {
			msg, ok := i.clients[1].RunUntilMessage(i.ctx)
			if !ok {
				return
			} else if msg.Type != "event" || msg.Event.Target != "participants" {
				continue
			}

			if update, ok := checkMessageParticipantsInCall(i.t, msg); ok {
				users := api.UserDataList(update.Users).Map()
				assert.True(i.t, isUserInCall(users[i.ids[0]]), "wrong participants %+v", update.Users)
				assert.True(i.t, isUserInCall(users[i.ids[1]]), "wrong participants %+v", update.Users)
			}
			return
		}
	})
}

// Participants that left the call while updates were held back are part of the next one.
func TestInCallState_LeftWhileWaiting(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		i.changeInCall(0, FlagInCall)
		i.expectInCall(0, map[api.PublicSessionId]int{i.ids[0]: FlagInCall})
		i.changeInCall(0, FlagDisconnected)
		i.expectInCall(0, map[api.PublicSessionId]int{i.ids[0]: FlagDisconnected})
		i.expectNoMessage(1)

		i.changeInCall(1, FlagInCall)
		i.expectInCall(1, map[api.PublicSessionId]int{i.ids[0]: FlagDisconnected, i.ids[1]: FlagInCall})
		i.changeInCall(1, FlagInCall|FlagWithAudio)
		i.expectInCall(1, map[api.PublicSessionId]int{i.ids[1]: FlagInCall | FlagWithAudio})
	})
}

func TestInCallState_JoinAgainWhileWaiting(t *testing.T) {
	t.Parallel()
	runInCallStateTest(t, func(i *inCallStateTest) {
		for _, inCall := range []int{FlagInCall, FlagDisconnected, FlagInCall} {
			i.changeInCall(0, inCall)
			i.expectInCall(0, map[api.PublicSessionId]int{i.ids[0]: inCall})
		}

		i.changeInCall(1, FlagInCall)
		i.expectInCall(1, map[api.PublicSessionId]int{i.ids[0]: FlagInCall, i.ids[1]: FlagInCall})
	})
}
