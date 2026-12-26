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
package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dlintw/goconf"
	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/async/events"
	eventstest "github.com/strukturag/nextcloud-spreed-signaling/v2/async/events/test"
	grpctest "github.com/strukturag/nextcloud-spreed-signaling/v2/grpc/test"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/internal"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/log"
	logtest "github.com/strukturag/nextcloud-spreed-signaling/v2/log/test"
	natstest "github.com/strukturag/nextcloud-spreed-signaling/v2/nats/test"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/talk"
)

var (
	turnApiKey        = "TheApiKey"
	turnSecret        = "TheTurnSecret"
	turnServersString = "turn:1.2.3.4:9991?transport=udp,turn:1.2.3.4:9991?transport=tcp"
	turnServers       = strings.Split(turnServersString, ",")
)

func CreateBackendServerForTest(t *testing.T) (*goconf.ConfigFile, *BackendServer, events.AsyncEvents, *Hub, *mux.Router, *httptest.Server) {
	return CreateBackendServerForTestFromConfig(t, nil)
}

func CreateBackendServerForTestWithTurn(t *testing.T) (*goconf.ConfigFile, *BackendServer, events.AsyncEvents, *Hub, *mux.Router, *httptest.Server) {
	config := goconf.NewConfigFile()
	config.AddOption("turn", "apikey", turnApiKey)
	config.AddOption("turn", "secret", turnSecret)
	config.AddOption("turn", "servers", turnServersString)
	return CreateBackendServerForTestFromConfig(t, config)
}

func CreateBackendServerForTestFromConfig(t *testing.T, config *goconf.ConfigFile) (*goconf.ConfigFile, *BackendServer, events.AsyncEvents, *Hub, *mux.Router, *httptest.Server) {
	require := require.New(t)
	r := mux.NewRouter()
	registerBackendHandler(t, r)

	server := httptest.NewServer(r)
	t.Cleanup(func() {
		server.Close()
	})
	if config == nil {
		config = goconf.NewConfigFile()
	}
	u, err := url.Parse(server.URL)
	require.NoError(err)
	if strings.Contains(t.Name(), "Compat") {
		config.AddOption("backend", "allowed", u.Host)
		config.AddOption("backend", "secret", string(testBackendSecret))
	} else {
		backendId := "backend1"
		config.AddOption("backend", "backends", backendId)
		config.AddOption(backendId, "url", server.URL)
		config.AddOption(backendId, "secret", string(testBackendSecret))
	}
	if u.Scheme == "http" {
		config.AddOption("backend", "allowhttp", "true")
	}
	config.AddOption("sessions", "hashkey", "12345678901234567890123456789012")
	config.AddOption("sessions", "blockkey", "09876543210987654321098765432109")
	config.AddOption("sessions", "incallstatetimeout", "0")
	config.AddOption("clients", "internalsecret", string(testInternalSecret))
	config.AddOption("geoip", "url", "none")
	events := eventstest.GetAsyncEventsForTest(t)
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	hub, err := NewHub(ctx, config, events, nil, nil, nil, r, "no-version")
	require.NoError(err)
	b, err := NewBackendServer(ctx, config, hub, "no-version")
	require.NoError(err)
	require.NoError(b.Start(r))

	go hub.Run()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()

		WaitForHub(ctx, t, hub)
	})

	return config, b, events, hub, r, server
}

func CreateBackendServerWithClusteringForTest(t *testing.T) (*BackendServer, *BackendServer, *Hub, *Hub, *httptest.Server, *httptest.Server) {
	return CreateBackendServerWithClusteringForTestFromConfig(t, nil, nil)
}

func CreateBackendServerWithClusteringForTestFromConfig(t *testing.T, config1 *goconf.ConfigFile, config2 *goconf.ConfigFile) (*BackendServer, *BackendServer, *Hub, *Hub, *httptest.Server, *httptest.Server) {
	require := require.New(t)
	assert := assert.New(t)
	r1 := mux.NewRouter()
	registerBackendHandler(t, r1)

	server1 := httptest.NewServer(r1)
	t.Cleanup(func() {
		server1.Close()
	})

	r2 := mux.NewRouter()
	registerBackendHandler(t, r2)

	server2 := httptest.NewServer(r2)
	t.Cleanup(func() {
		server2.Close()
	})

	nats, _ := natstest.StartLocalServer(t)
	grpcServer1, addr1 := grpctest.NewServerForTest(t)
	grpcServer2, addr2 := grpctest.NewServerForTest(t)

	if config1 == nil {
		config1 = goconf.NewConfigFile()
	}
	u1, err := url.Parse(server1.URL)
	require.NoError(err)
	config1.AddOption("backend", "allowed", u1.Host)
	if u1.Scheme == "http" {
		config1.AddOption("backend", "allowhttp", "true")
	}
	config1.AddOption("backend", "secret", string(testBackendSecret))
	config1.AddOption("sessions", "hashkey", "12345678901234567890123456789012")
	config1.AddOption("sessions", "blockkey", "09876543210987654321098765432109")
	config1.AddOption("sessions", "incallstatetimeout", "0")
	config1.AddOption("clients", "internalsecret", string(testInternalSecret))
	config1.AddOption("geoip", "url", "none")

	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)

	events1, err := events.NewAsyncEvents(ctx, nats.ClientURL())
	require.NoError(err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		assert.NoError(events1.Close(ctx))
	})
	client1, _ := grpctest.NewClientsForTest(t, addr2, nil)
	hub1, err := NewHub(ctx, config1, events1, grpcServer1, client1, nil, r1, "no-version")
	require.NoError(err)

	if config2 == nil {
		config2 = goconf.NewConfigFile()
	}
	u2, err := url.Parse(server2.URL)
	require.NoError(err)
	config2.AddOption("backend", "allowed", u2.Host)
	if u2.Scheme == "http" {
		config2.AddOption("backend", "allowhttp", "true")
	}
	config2.AddOption("backend", "secret", string(testBackendSecret))
	config2.AddOption("sessions", "hashkey", "12345678901234567890123456789012")
	config2.AddOption("sessions", "blockkey", "09876543210987654321098765432109")
	config2.AddOption("sessions", "incallstatetimeout", "0")
	config2.AddOption("clients", "internalsecret", string(testInternalSecret))
	config2.AddOption("geoip", "url", "none")
	events2, err := events.NewAsyncEvents(ctx, nats.ClientURL())
	require.NoError(err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		assert.NoError(events2.Close(ctx))
	})
	client2, _ := grpctest.NewClientsForTest(t, addr1, nil)
	hub2, err := NewHub(ctx, config2, events2, grpcServer2, client2, nil, r2, "no-version")
	require.NoError(err)

	b1, err := NewBackendServer(ctx, config1, hub1, "no-version")
	require.NoError(err)
	require.NoError(b1.Start(r1))
	b2, err := NewBackendServer(ctx, config2, hub2, "no-version")
	require.NoError(err)
	require.NoError(b2.Start(r2))

	go hub1.Run()
	go hub2.Run()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()

		WaitForHub(ctx, t, hub1)
		WaitForHub(ctx, t, hub2)
	})

	return b1, b2, hub1, hub2, server1, server2
}

func performBackendRequest(requestUrl string, body []byte) (*http.Response, error) {
	request, err := http.NewRequest("POST", requestUrl, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	rnd := internal.RandomString(32)
	check := talk.CalculateBackendChecksum(rnd, body, testBackendSecret)
	request.Header.Set("Spreed-Signaling-Random", rnd)
	request.Header.Set("Spreed-Signaling-Checksum", check)
	u, err := url.Parse(requestUrl)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Spreed-Signaling-Backend", u.Scheme+"://"+u.Host)
	client := &http.Client{}
	return client.Do(request)
}

func expectAsyncMessage(t *testing.T, listener *eventstest.Listener) (*events.AsyncMessage, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	return listener.WaitForMessage(ctx)
}

func expectRoomlistEvent(t *testing.T, listener *eventstest.Listener, msgType string) (*api.EventServerMessage, bool) {
	assert := assert.New(t)
	message, ok := expectAsyncMessage(t, listener)
	if !ok ||
		!assert.Equal("message", message.Type, "invalid message type, got %+v", message) ||
		!assert.NotNil(message.Message, "message missing, got %+v", message) {
		return nil, false
	}

	msg := message.Message
	if !assert.Equal("event", msg.Type, "invalid message type, got %+v", msg) ||
		!assert.NotNil(msg.Event, "event missing, got %+v", msg) ||
		!assert.Equal("roomlist", msg.Event.Target, "invalid event target, got %+v", msg.Event) ||
		!assert.Equal(msgType, msg.Event.Type, "invalid event type, got %+v", msg.Event) {
		return nil, false
	}

	return msg.Event, true
}

func TestBackendServer_NoAuth(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, _, _, server := CreateBackendServerForTest(t)

	roomId := "the-room-id"
	data := []byte{'{', '}'}
	request, err := http.NewRequest("POST", server.URL+"/api/v1/room/"+roomId, bytes.NewReader(data))
	require.NoError(err)
	request.Header.Set("Content-Type", "application/json")
	client := &http.Client{}
	res, err := client.Do(request)
	require.NoError(err)

	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusForbidden, res.StatusCode, "Expected error response, got %s: %s", res.Status, string(body))
}

func TestBackendServer_InvalidAuth(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, _, _, server := CreateBackendServerForTest(t)

	roomId := "the-room-id"
	data := []byte{'{', '}'}
	request, err := http.NewRequest("POST", server.URL+"/api/v1/room/"+roomId, bytes.NewReader(data))
	require.NoError(err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Spreed-Signaling-Random", "hello")
	request.Header.Set("Spreed-Signaling-Checksum", "world")
	client := &http.Client{}
	res, err := client.Do(request)
	require.NoError(err)

	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusForbidden, res.StatusCode, "Expected error response, got %s: %s", res.Status, string(body))
}

func TestBackendServer_OldCompatAuth(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, _, _, server := CreateBackendServerForTest(t)

	roomId := "the-room-id"
	userid := "the-user-id"
	roomProperties := json.RawMessage("{\"foo\":\"bar\"}")
	msg := &talk.BackendServerRoomRequest{
		Type: "invite",
		Invite: &talk.BackendRoomInviteRequest{
			UserIds: []string{
				userid,
			},
			Properties: roomProperties,
		},
	}

	data, err := json.Marshal(msg)
	require.NoError(err)

	request, err := http.NewRequest("POST", server.URL+"/api/v1/room/"+roomId, bytes.NewReader(data))
	require.NoError(err)
	request.Header.Set("Content-Type", "application/json")
	rnd := internal.RandomString(32)
	check := talk.CalculateBackendChecksum(rnd, data, testBackendSecret)
	request.Header.Set("Spreed-Signaling-Random", rnd)
	request.Header.Set("Spreed-Signaling-Checksum", check)
	client := &http.Client{}
	res, err := client.Do(request)
	require.NoError(err)

	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected success, got %s: %s", res.Status, string(body))
}

func TestBackendServer_InvalidBody(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, _, _, server := CreateBackendServerForTest(t)

	roomId := "the-room-id"
	data := []byte{1, 2, 3, 4} // Invalid JSON
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusBadRequest, res.StatusCode, "Expected error response, got %s: %s", res.Status, string(body))
}

func TestBackendServer_UnsupportedRequest(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, _, _, server := CreateBackendServerForTest(t)

	msg := &talk.BackendServerRoomRequest{
		Type: "lala",
	}

	data, err := json.Marshal(msg)
	require.NoError(err)
	roomId := "the-room-id"
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusBadRequest, res.StatusCode, "Expected error response, got %s: %s", res.Status, string(body))
}

func TestBackendServer_RoomInvite(t *testing.T) {
	t.Parallel()
	for _, backend := range eventstest.EventBackendsForTest {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			logger := logtest.NewLoggerForTest(t)
			ctx := log.NewLoggerContext(t.Context(), logger)
			RunTestBackendServer_RoomInvite(ctx, t)
		})
	}
}

func RunTestBackendServer_RoomInvite(ctx context.Context, t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	_, _, asyncEvents, hub, _, server := CreateBackendServerForTest(t)

	u, err := url.Parse(server.URL)
	require.NoError(err)

	userid := "test-userid"
	roomProperties := json.RawMessage("{\"foo\":\"bar\"}")
	backend := hub.backend.GetBackend(u)

	listener := eventstest.NewListener(t)
	require.NoError(asyncEvents.RegisterUserListener(userid, backend, listener))
	defer func() {
		assert.NoError(asyncEvents.UnregisterUserListener(userid, backend, listener))
	}()

	msg := &talk.BackendServerRoomRequest{
		Type: "invite",
		Invite: &talk.BackendRoomInviteRequest{
			UserIds: []string{
				userid,
			},
			Properties: roomProperties,
		},
	}

	data, err := json.Marshal(msg)
	require.NoError(err)
	roomId := "the-room-id"
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s: %s", res.Status, string(body))

	if event, ok := expectRoomlistEvent(t, listener, "invite"); ok && assert.NotNil(event.Invite) {
		assert.Equal(roomId, event.Invite.RoomId)
		assert.Equal(string(roomProperties), string(event.Invite.Properties))
	}
}

func TestBackendServer_RoomDisinvite(t *testing.T) {
	t.Parallel()
	for _, backend := range eventstest.EventBackendsForTest {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			logger := logtest.NewLoggerForTest(t)
			ctx := log.NewLoggerContext(t.Context(), logger)
			RunTestBackendServer_RoomDisinvite(ctx, t)
		})
	}
}

func RunTestBackendServer_RoomDisinvite(ctx context.Context, t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	_, _, asyncEvents, hub, _, server := CreateBackendServerForTest(t)

	u, err := url.Parse(server.URL)
	require.NoError(err)

	backend := hub.backend.GetBackend(u)

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
	defer client.CloseWithBye()

	// Join room by id.
	roomId := "test-room"
	if room, ok := client.JoinRoom(ctx, roomId); assert.True(ok) {
		assert.Equal(roomId, room.Room.RoomId)
	}

	// Ignore "join" events.
	client.RunUntilJoined(ctx, hello.Hello)

	roomProperties := json.RawMessage("{\"foo\":\"bar\"}")

	listener := eventstest.NewListener(t)
	require.NoError(asyncEvents.RegisterUserListener(testDefaultUserId, backend, listener))
	defer func() {
		assert.NoError(asyncEvents.UnregisterUserListener(testDefaultUserId, backend, listener))
	}()

	msg := &talk.BackendServerRoomRequest{
		Type: "disinvite",
		Disinvite: &talk.BackendRoomDisinviteRequest{
			UserIds: []string{
				testDefaultUserId,
			},
			SessionIds: []api.RoomSessionId{
				api.RoomSessionId(fmt.Sprintf("%s-%s", roomId, hello.Hello.SessionId)),
			},
			Properties: roomProperties,
		},
	}

	data, err := json.Marshal(msg)
	require.NoError(err)
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	require.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s: %s", res.Status, string(body))

	if event, ok := expectRoomlistEvent(t, listener, "disinvite"); ok && assert.NotNil(event.Disinvite) {
		assert.Equal(roomId, event.Disinvite.RoomId)
		assert.Equal("disinvited", event.Disinvite.Reason)
		assert.Empty(string(event.Disinvite.Properties))
	}

	// Ordering of "update" and "disinvite" is not defined due to asynchronous
	// NATS processing. Mostly an issue in tests.
	var messages []*api.ServerMessage
	if msg, ok := client.RunUntilMessage(ctx); ok {
		messages = append(messages, msg)
	}
	if msg, ok := client.RunUntilMessageOrClosed(ctx); msg != nil && ok {
		messages = append(messages, msg)

		// The client might receive a second disinvite message as both the userid and the session id were disinvited.
		if msg, ok := client.RunUntilMessageOrClosed(ctx); msg != nil && ok {
			messages = append(messages, msg)
			client.RunUntilClosed(ctx)
		}
	}

	seen := 0
	for _, m := range messages {
		if m.Type == "event" && m.Event.Target == "roomlist" && m.Event.Type == "update" {
			if message, ok := checkMessageRoomlistUpdate(t, m); ok {
				assert.Equal(roomId, message.RoomId)
				seen |= 1
			}
		} else if message, ok := checkMessageRoomlistDisinvite(t, m); ok {
			assert.Equal(roomId, message.RoomId)
			assert.Equal(api.DisinviteReasonDisinvited, message.Reason)
			seen |= 2
		}
	}
	assert.True(seen == 2 || seen == 3, "expected a disinvite and optional update, got %+v", messages)
}

func TestBackendServer_RoomDisinviteDifferentRooms(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, hub, _, server := CreateBackendServerForTest(t)

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	client1, hello1 := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
	defer client1.CloseWithBye()
	client2, hello2 := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
	defer client2.CloseWithBye()

	// Join room by id.
	roomId1 := "test-room1"
	MustSucceed2(t, client1.JoinRoom, ctx, roomId1)
	require.True(client1.RunUntilJoined(ctx, hello1.Hello))
	roomId2 := "test-room2"
	MustSucceed2(t, client2.JoinRoom, ctx, roomId2)
	require.True(client2.RunUntilJoined(ctx, hello2.Hello))

	msg := &talk.BackendServerRoomRequest{
		Type: "disinvite",
		Disinvite: &talk.BackendRoomDisinviteRequest{
			UserIds: []string{
				testDefaultUserId,
			},
			SessionIds: []api.RoomSessionId{
				api.RoomSessionId(fmt.Sprintf("%s-%s", roomId1, hello1.Hello.SessionId)),
			},
		},
	}

	data, err := json.Marshal(msg)
	require.NoError(err)
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId1, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

	if message, ok := client1.RunUntilRoomlistUpdate(ctx); ok {
		assert.Equal(roomId1, message.RoomId)
	}
	if message, ok := client1.RunUntilRoomlistDisinvite(ctx); ok {
		assert.Equal(roomId1, message.RoomId)
		assert.Equal(api.DisinviteReasonDisinvited, message.Reason)
	}
	if message, ok := client1.RunUntilMessageOrClosed(ctx); ok && message != nil {
		// The client might receive a second disinvite message as both the userid and the session id were disinvited.
		if message, ok := checkMessageRoomlistDisinvite(t, message); ok {
			assert.Equal(roomId1, message.RoomId)
			assert.Equal(api.DisinviteReasonDisinvited, message.Reason)
		}
		client1.RunUntilClosed(ctx)
	}

	if message, ok := client2.RunUntilRoomlistDisinvite(ctx); ok {
		assert.Equal(roomId1, message.RoomId)
		assert.Equal(api.DisinviteReasonDisinvited, message.Reason)
	}

	msg = &talk.BackendServerRoomRequest{
		Type: "update",
		Update: &talk.BackendRoomUpdateRequest{
			Properties: testRoomProperties,
		},
	}

	data, err = json.Marshal(msg)
	require.NoError(err)
	res, err = performBackendRequest(server.URL+"/api/v1/room/"+roomId2, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err = io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

	if message, ok := client2.RunUntilRoomlistUpdate(ctx); ok {
		assert.Equal(roomId2, message.RoomId)
	}
}

func TestBackendServer_RoomDisinviteClustered(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)
	_, _, hub1, hub2, server1, server2 := CreateBackendServerWithClusteringForTest(t)

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	client1, hello1 := NewTestClientWithHello(ctx, t, server1, hub1, testDefaultUserId+"1")
	defer client1.CloseWithBye()
	client2, hello2 := NewTestClientWithHello(ctx, t, server2, hub2, testDefaultUserId+"2")
	defer client2.CloseWithBye()

	// Join room by id.
	roomId := "test-room1"
	MustSucceed2(t, client1.JoinRoom, ctx, roomId)
	MustSucceed2(t, client2.JoinRoom, ctx, roomId)
	WaitForUsersJoined(ctx, t, client1, hello1, client2, hello2)

	msg := &talk.BackendServerRoomRequest{
		Type: "disinvite",
		Disinvite: &talk.BackendRoomDisinviteRequest{
			SessionIds: []api.RoomSessionId{
				api.RoomSessionId(fmt.Sprintf("%s-%s", roomId, hello2.Hello.SessionId)),
			},
		},
	}

	data, err := json.Marshal(msg)
	require.NoError(err)
	res, err := performBackendRequest(server1.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

	if message, ok := client1.RunUntilRoomlistUpdate(ctx); ok {
		assert.Equal(roomId, message.RoomId)
	}

	if message, ok := client2.RunUntilRoomlistUpdate(ctx); ok {
		assert.Equal(roomId, message.RoomId)
	}
	if message, ok := client2.RunUntilRoomlistDisinvite(ctx); ok {
		assert.Equal(roomId, message.RoomId)
		assert.Equal(api.DisinviteReasonDisinvited, message.Reason)
	}
	client2.RunUntilClosed(ctx)

	client1.RunUntilLeft(ctx, hello2.Hello)
}

func TestBackendServer_RoomUpdate(t *testing.T) {
	t.Parallel()
	for _, backend := range eventstest.EventBackendsForTest {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			logger := logtest.NewLoggerForTest(t)
			ctx := log.NewLoggerContext(t.Context(), logger)
			RunTestBackendServer_RoomUpdate(ctx, t)
		})
	}
}

func RunTestBackendServer_RoomUpdate(ctx context.Context, t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	_, _, asyncEvents, hub, _, server := CreateBackendServerForTest(t)

	u, err := url.Parse(server.URL)
	require.NoError(err)

	roomId := "the-room-id"
	emptyProperties := json.RawMessage("{}")
	backend := hub.backend.GetBackend(u)
	require.NotNil(backend, "Did not find backend")
	room, err := hub.CreateRoom(roomId, emptyProperties, backend)
	require.NoError(err, "Could not create room")
	defer room.Close()

	roomProperties := json.RawMessage("{\"foo\":\"bar\"}")

	listener := eventstest.NewListener(t)
	require.NoError(asyncEvents.RegisterRoomListener(roomId, backend, listener))
	defer func() {
		assert.NoError(asyncEvents.UnregisterRoomListener(roomId, backend, listener))
	}()

	msg := &talk.BackendServerRoomRequest{
		Type: "update",
		Update: &talk.BackendRoomUpdateRequest{
			Properties: roomProperties,
		},
	}

	data, err := json.Marshal(msg)
	require.NoError(err)
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

	if event, ok := expectRoomlistEvent(t, listener, "update"); ok && assert.NotNil(event.Update) {
		assert.Equal(roomId, event.Update.RoomId)
		assert.Equal(string(roomProperties), string(event.Update.Properties))
	}

	// TODO: Use event to wait for asynchronous messages.
	time.Sleep(10 * time.Millisecond)

	room = hub.getRoom(roomId)
	require.NotNil(room, "Room %s does not exist", roomId)
	assert.Equal(string(roomProperties), string(room.Properties()))
}

func createBackendServersForClusteredTest(t *testing.T) (*Hub, *Hub, *httptest.Server, *httptest.Server) {
	t.Helper()
	if isLocalTest(t) {
		_, _, _, hub, _, server := CreateBackendServerForTest(t)
		return hub, hub, server, server
	}

	_, _, hub1, hub2, server1, server2 := CreateBackendServerWithClusteringForTest(t)
	return hub1, hub2, server1, server2
}

func assertNoMoreMessages(t *testing.T, clients ...*TestClient) {
	t.Helper()
	for _, client := range clients {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		client.RunUntilErrorIs(ctx, ErrNoMessageReceived, context.DeadlineExceeded)
		cancel()
	}
}

func TestBackendServer_RoomUpdateClients(t *testing.T) {
	t.Parallel()
	for _, subtest := range clusteredTests {
		t.Run(subtest, func(t *testing.T) {
			t.Parallel()
			logger := logtest.NewLoggerForTest(t)
			ctx := log.NewLoggerContext(t.Context(), logger)
			require := require.New(t)
			assert := assert.New(t)
			hub1, hub2, server1, server2 := createBackendServersForClusteredTest(t)

			ctx, cancel := context.WithTimeout(ctx, testTimeout)
			defer cancel()

			client1, hello1 := NewTestClientWithHello(ctx, t, server1, hub1, testDefaultUserId+"1")
			defer client1.CloseWithBye()
			client2, hello2 := NewTestClientWithHello(ctx, t, server2, hub2, testDefaultUserId+"2")
			defer client2.CloseWithBye()

			roomId := "test-room"
			MustSucceed2(t, client1.JoinRoom, ctx, roomId)
			client1.RunUntilJoined(ctx, hello1.Hello)
			MustSucceed2(t, client2.JoinRoom, ctx, roomId)
			client1.RunUntilJoined(ctx, hello2.Hello)
			client2.RunUntilJoined(ctx, hello1.Hello, hello2.Hello)

			roomProperties := json.RawMessage("{\"foo\":\"bar\"}")
			msg := &talk.BackendServerRoomRequest{
				Type: "update",
				Update: &talk.BackendRoomUpdateRequest{
					Properties: roomProperties,
				},
			}

			data, err := json.Marshal(msg)
			require.NoError(err)
			res, err := performBackendRequest(server1.URL+"/api/v1/room/"+roomId, data)
			require.NoError(err)
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			assert.NoError(err)
			assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

			for _, client := range []*TestClient{client1, client2} {
				// The "roomlist" and "room" events are sent through different
				// channels, so their order is not defined.
				var gotRoomlist, gotRoom bool
				for range 2 {
					message, ok := client.RunUntilMessage(ctx)
					if !ok {
						break
					}

					switch message.Type {
					case "room":
						assert.False(gotRoom, "received duplicate room event %+v", message)
						gotRoom = true
						if assert.NotNil(message.Room) {
							assert.Equal(roomId, message.Room.RoomId)
							assert.Equal(string(roomProperties), string(message.Room.Properties))
						}
					default:
						if update, ok := checkMessageRoomlistUpdate(t, message); ok {
							assert.False(gotRoomlist, "received duplicate roomlist event %+v", message)
							gotRoomlist = true
							assert.Equal(roomId, update.RoomId)
							assert.Equal(string(roomProperties), string(update.Properties))
						}
					}
				}
				assert.True(gotRoomlist, "should have received roomlist event")
				assert.True(gotRoom, "should have received room event")
			}

			// Each server only notifies its local sessions, so no duplicate
			// events are sent.
			assertNoMoreMessages(t, client1, client2)
		})
	}
}

func TestBackendServer_RoomDelete(t *testing.T) {
	t.Parallel()
	for _, backend := range eventstest.EventBackendsForTest {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			logger := logtest.NewLoggerForTest(t)
			ctx := log.NewLoggerContext(t.Context(), logger)
			RunTestBackendServer_RoomDelete(ctx, t)
		})
	}
}

func RunTestBackendServer_RoomDelete(ctx context.Context, t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	_, _, asyncEvents, hub, _, server := CreateBackendServerForTest(t)

	u, err := url.Parse(server.URL)
	require.NoError(err)

	roomId := "the-room-id"
	emptyProperties := json.RawMessage("{}")
	backend := hub.backend.GetBackend(u)
	require.NotNil(backend, "Did not find backend")
	_, err = hub.CreateRoom(roomId, emptyProperties, backend)
	require.NoError(err)

	listener := eventstest.NewListener(t)
	require.NoError(asyncEvents.RegisterBackendRoomListener(roomId, backend, listener))
	defer func() {
		assert.NoError(asyncEvents.UnregisterBackendRoomListener(roomId, backend, listener))
	}()

	msg := &talk.BackendServerRoomRequest{
		Type:   "delete",
		Delete: &talk.BackendRoomDeleteRequest{},
	}

	data, err := json.Marshal(msg)
	require.NoError(err)
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

	// A deleted room is signalled as a backend room event.
	if message, ok := expectAsyncMessage(t, listener); ok {
		assert.Equal("room", message.Type)
		if assert.NotNil(message.Room) {
			assert.Equal("delete", message.Room.Type)
		}
	}

	// TODO: Use event to wait for asynchronous messages.
	time.Sleep(10 * time.Millisecond)

	room := hub.getRoom(roomId)
	assert.Nil(room, "Room %s should have been deleted", roomId)
}

func TestBackendServer_ParticipantsUpdatePermissions(t *testing.T) {
	t.Parallel()
	for _, subtest := range clusteredTests {
		t.Run(subtest, func(t *testing.T) {
			t.Parallel()
			logger := logtest.NewLoggerForTest(t)
			ctx := log.NewLoggerContext(t.Context(), logger)
			require := require.New(t)
			assert := assert.New(t)
			hub1, hub2, server1, server2 := createBackendServersForClusteredTest(t)

			ctx, cancel := context.WithTimeout(ctx, testTimeout)
			defer cancel()

			client1, hello1 := NewTestClientWithHello(ctx, t, server1, hub1, testDefaultUserId+"1")
			defer client1.CloseWithBye()
			client2, hello2 := NewTestClientWithHello(ctx, t, server2, hub2, testDefaultUserId+"2")
			defer client2.CloseWithBye()

			session1 := hub1.GetSessionByPublicId(hello1.Hello.SessionId)
			require.NotNil(session1, "Session %s does not exist", hello1.Hello.SessionId)
			session2 := hub2.GetSessionByPublicId(hello2.Hello.SessionId)
			require.NotNil(session2, "Session %s does not exist", hello2.Hello.SessionId)

			// Sessions have all permissions initially (fallback for old-style sessions).
			assertSessionHasPermission(t, session1, api.PERMISSION_MAY_PUBLISH_MEDIA)
			assertSessionHasPermission(t, session1, api.PERMISSION_MAY_PUBLISH_SCREEN)
			assertSessionHasPermission(t, session2, api.PERMISSION_MAY_PUBLISH_MEDIA)
			assertSessionHasPermission(t, session2, api.PERMISSION_MAY_PUBLISH_SCREEN)

			// Join room by id.
			roomId := "test-room"
			roomMsg := MustSucceed2(t, client1.JoinRoom, ctx, roomId)
			require.Equal(roomId, roomMsg.Room.RoomId)
			client1.RunUntilJoined(ctx, hello1.Hello)
			roomMsg = MustSucceed2(t, client2.JoinRoom, ctx, roomId)
			require.Equal(roomId, roomMsg.Room.RoomId)

			// Ignore "join" events.
			client1.RunUntilJoined(ctx, hello2.Hello)
			client2.RunUntilJoined(ctx, hello1.Hello, hello2.Hello)

			msg := &talk.BackendServerRoomRequest{
				Type: "participants",
				Participants: &talk.BackendRoomParticipantsRequest{
					Changed: api.UserDataList{
						{
							"sessionId":   fmt.Sprintf("%s-%s", roomId, hello1.Hello.SessionId),
							"permissions": []api.Permission{api.PERMISSION_MAY_PUBLISH_MEDIA},
						},
						{
							"sessionId":   fmt.Sprintf("%s-%s", roomId, hello2.Hello.SessionId),
							"permissions": []api.Permission{api.PERMISSION_MAY_PUBLISH_SCREEN},
						},
					},
				},
			}

			data, err := json.Marshal(msg)
			require.NoError(err)
			// The request could be sent to any of the backend servers.
			res, err := performBackendRequest(server1.URL+"/api/v1/room/"+roomId, data)
			require.NoError(err)
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			assert.NoError(err)
			assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

			// TODO: Use event to wait for asynchronous messages.
			time.Sleep(10 * time.Millisecond)

			assertSessionHasPermission(t, session1, api.PERMISSION_MAY_PUBLISH_MEDIA)
			assertSessionHasNotPermission(t, session1, api.PERMISSION_MAY_PUBLISH_SCREEN)
			assertSessionHasNotPermission(t, session2, api.PERMISSION_MAY_PUBLISH_MEDIA)
			assertSessionHasPermission(t, session2, api.PERMISSION_MAY_PUBLISH_SCREEN)
		})
	}
}

func TestBackendServer_ParticipantsUpdateEmptyPermissions(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, hub, _, server := CreateBackendServerForTest(t)

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
	defer client.CloseWithBye()

	session := hub.GetSessionByPublicId(hello.Hello.SessionId)
	assert.NotNil(session, "Session %s does not exist", hello.Hello.SessionId)

	// Sessions have all permissions initially (fallback for old-style sessions).
	assertSessionHasPermission(t, session, api.PERMISSION_MAY_PUBLISH_MEDIA)
	assertSessionHasPermission(t, session, api.PERMISSION_MAY_PUBLISH_SCREEN)

	// Join room by id.
	roomId := "test-room"
	roomMsg := MustSucceed2(t, client.JoinRoom, ctx, roomId)
	require.Equal(roomId, roomMsg.Room.RoomId)

	// Ignore "join" events.
	client.RunUntilJoined(ctx, hello.Hello)

	// Updating with empty permissions upgrades to non-old-style and removes
	// all previously available permissions.
	msg := &talk.BackendServerRoomRequest{
		Type: "participants",
		Participants: &talk.BackendRoomParticipantsRequest{
			Changed: api.UserDataList{
				{
					"sessionId":   fmt.Sprintf("%s-%s", roomId, hello.Hello.SessionId),
					"permissions": []api.Permission{},
				},
			},
		},
	}

	data, err := json.Marshal(msg)
	require.NoError(err)
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

	// TODO: Use event to wait for asynchronous messages.
	time.Sleep(10 * time.Millisecond)

	assertSessionHasNotPermission(t, session, api.PERMISSION_MAY_PUBLISH_MEDIA)
	assertSessionHasNotPermission(t, session, api.PERMISSION_MAY_PUBLISH_SCREEN)
}

func TestBackendServer_ParticipantsUpdateWithPermissions(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, hub, _, server := CreateBackendServerForTest(t)

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	client1, hello1 := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId+"1")
	defer client1.CloseWithBye()

	session1 := hub.GetSessionByPublicId(hello1.Hello.SessionId)
	assert.NotNil(session1, "Session %s does not exist", hello1.Hello.SessionId)

	assertSessionHasPermission(t, session1, api.PERMISSION_MAY_PUBLISH_AUDIO)
	assertSessionHasPermission(t, session1, api.PERMISSION_MAY_PUBLISH_VIDEO)
	assertSessionHasPermission(t, session1, api.PERMISSION_MAY_PUBLISH_SCREEN)

	// Join room by id.
	roomId := "test-room"
	roomMsg := MustSucceed2(t, client1.JoinRoom, ctx, roomId)
	require.Equal(roomId, roomMsg.Room.RoomId)

	// Ignore "join" events.
	client1.RunUntilJoined(ctx, hello1.Hello)

	client2, hello2 := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId+"2")
	defer client2.CloseWithBye()

	MustSucceed2(t, client2.JoinRoom, ctx, roomId)

	// Ignore "join" events.
	client1.RunUntilJoined(ctx, hello2.Hello)
	client2.RunUntilJoined(ctx, hello1.Hello, hello2.Hello)

	msg := &talk.BackendServerRoomRequest{
		Type: "participants",
		Participants: &talk.BackendRoomParticipantsRequest{
			Changed: api.UserDataList{
				{
					"sessionId": fmt.Sprintf("%s-%s", roomId, hello1.Hello.SessionId),
					"permissions": []api.Permission{
						api.PERMISSION_MAY_PUBLISH_AUDIO,
						api.PERMISSION_MAY_PUBLISH_VIDEO,
					},
					"displayName": "Test user 1",
				},
			},
		},
	}

	data, err := json.Marshal(msg)
	require.NoError(err)
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

	if msg, ok := client1.RunUntilMessage(ctx); ok {
		if checkMessageType(t, msg, "event") &&
			assert.Equal("participants", msg.Event.Target, "invalid event target in %+v", msg) &&
			assert.Equal("update", msg.Event.Type, "invalid event type in %+v", msg) &&
			assert.Equal(roomId, msg.Event.Update.RoomId, "invalid room id in %+v", msg) &&
			assert.Len(msg.Event.Update.Users, 1) {
			assert.EqualValues(hello1.Hello.SessionId, msg.Event.Update.Users[0]["sessionId"])
			assert.Equal("Test user 1", msg.Event.Update.Users[0]["displayName"])
		}
	}
	if msg, ok := client2.RunUntilMessage(ctx); ok {
		if checkMessageType(t, msg, "event") &&
			assert.Equal("participants", msg.Event.Target, "invalid event target in %+v", msg) &&
			assert.Equal("update", msg.Event.Type, "invalid event type in %+v", msg) &&
			assert.Equal(roomId, msg.Event.Update.RoomId, "invalid room id in %+v", msg) &&
			assert.Len(msg.Event.Update.Users, 1) {
			assert.EqualValues(hello1.Hello.SessionId, msg.Event.Update.Users[0]["sessionId"])
			assert.Equal("Test user 1", msg.Event.Update.Users[0]["displayName"])
		}
	}

	assertSessionHasPermission(t, session1, api.PERMISSION_MAY_PUBLISH_AUDIO)
	assertSessionHasPermission(t, session1, api.PERMISSION_MAY_PUBLISH_VIDEO)
	assertSessionHasNotPermission(t, session1, api.PERMISSION_MAY_PUBLISH_SCREEN)

	msg2 := &talk.BackendServerRoomRequest{
		Type: "participants",
		Participants: &talk.BackendRoomParticipantsRequest{
			Changed: api.UserDataList{
				{
					"sessionId": fmt.Sprintf("%s-%s", roomId, hello2.Hello.SessionId),
					"permissions": []api.Permission{
						api.PERMISSION_MAY_PUBLISH_SCREEN,
					},
					"displayName": "Test user 2",
				},
			},
		},
	}

	data, err = json.Marshal(msg2)
	require.NoError(err)
	res, err = performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err = io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

	// Updates will only be sent out for changed sessions (and sessions in a call),
	// so the first session is not sent again.
	if msg, ok := client1.RunUntilMessage(ctx); ok {
		if checkMessageType(t, msg, "event") &&
			assert.Equal("participants", msg.Event.Target, "invalid event target in %+v", msg) &&
			assert.Equal("update", msg.Event.Type, "invalid event type in %+v", msg) &&
			assert.Equal(roomId, msg.Event.Update.RoomId, "invalid room id in %+v", msg) &&
			assert.Len(msg.Event.Update.Users, 1) {
			assert.EqualValues(hello2.Hello.SessionId, msg.Event.Update.Users[0]["sessionId"])
			assert.Equal("Test user 2", msg.Event.Update.Users[0]["displayName"])
		}
	}
	if msg, ok := client2.RunUntilMessage(ctx); ok {
		if checkMessageType(t, msg, "event") &&
			assert.Equal("participants", msg.Event.Target, "invalid event target in %+v", msg) &&
			assert.Equal("update", msg.Event.Type, "invalid event type in %+v", msg) &&
			assert.Equal(roomId, msg.Event.Update.RoomId, "invalid room id in %+v", msg) &&
			assert.Len(msg.Event.Update.Users, 1) {
			assert.EqualValues(hello2.Hello.SessionId, msg.Event.Update.Users[0]["sessionId"])
			assert.Equal("Test user 2", msg.Event.Update.Users[0]["displayName"])
		}
	}

	// Disconnected users are not returned in future updates.
	client1.CloseWithBye()
	client2.RunUntilLeft(ctx, hello1.Hello)

	msg3 := &talk.BackendServerRoomRequest{
		Type: "participants",
		Participants: &talk.BackendRoomParticipantsRequest{
			Changed: api.UserDataList{
				{
					"sessionId": fmt.Sprintf("%s-%s", roomId, hello2.Hello.SessionId),
					"permissions": []api.Permission{
						api.PERMISSION_MAY_PUBLISH_AUDIO,
						api.PERMISSION_MAY_PUBLISH_VIDEO,
						api.PERMISSION_MAY_PUBLISH_SCREEN,
					},
					"displayName": "Test user 2b",
				},
			},
		},
	}

	data, err = json.Marshal(msg3)
	require.NoError(err)
	res, err = performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err = io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

	if msg, ok := client2.RunUntilMessage(ctx); ok {
		if checkMessageType(t, msg, "event") &&
			assert.Equal("participants", msg.Event.Target, "invalid event target in %+v", msg) &&
			assert.Equal("update", msg.Event.Type, "invalid event type in %+v", msg) &&
			assert.Equal(roomId, msg.Event.Update.RoomId, "invalid room id in %+v", msg) &&
			assert.Len(msg.Event.Update.Users, 1) {
			assert.EqualValues(hello2.Hello.SessionId, msg.Event.Update.Users[0]["sessionId"])
			assert.Equal("Test user 2b", msg.Event.Update.Users[0]["displayName"])
		}
	}
}

func TestBackendServer_ParticipantsUpdateTimeout(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, hub, _, server := CreateBackendServerForTest(t)

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	client1, hello1 := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId+"1")
	defer client1.CloseWithBye()
	client2, hello2 := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId+"2")
	defer client2.CloseWithBye()

	// Join room by id.
	roomId := "test-room"
	roomMsg := MustSucceed2(t, client1.JoinRoom, ctx, roomId)
	require.Equal(roomId, roomMsg.Room.RoomId)
	roomMsg = MustSucceed2(t, client2.JoinRoom, ctx, roomId)
	require.Equal(roomId, roomMsg.Room.RoomId)

	WaitForUsersJoined(ctx, t, client1, hello1, client2, hello2)

	// The lookup of a session that is joining waits until the join has finished,
	// simulate a join that doesn't finish before the request times out.
	finishJoin := hub.roomSessions.StartJoin(hub.GetSessionByPublicId(hello1.Hello.SessionId).Backend(), "joining-room-session-id")
	defer finishJoin()

	var wg sync.WaitGroup

	wg.Go(func() {
		msg := &talk.BackendServerRoomRequest{
			Type: "incall",
			InCall: &talk.BackendRoomInCallRequest{
				InCall: json.RawMessage("7"),
				Changed: api.UserDataList{
					{
						"sessionId": fmt.Sprintf("%s-%s", roomId, hello1.Hello.SessionId),
						"inCall":    7,
					},
					{
						"sessionId": "joining-room-session-id",
						"inCall":    3,
					},
				},
			},
		}

		data, err := json.Marshal(msg)
		if !assert.NoError(err) {
			return
		}
		res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
		if !assert.NoError(err) {
			return
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		assert.NoError(err)
		assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))
	})

	// Ensure the first request is being processed.
	time.Sleep(100 * time.Millisecond)

	wg.Go(func() {
		msg := &talk.BackendServerRoomRequest{
			Type: "incall",
			InCall: &talk.BackendRoomInCallRequest{
				InCall: json.RawMessage("7"),
				Changed: api.UserDataList{
					{
						"sessionId": fmt.Sprintf("%s-%s", roomId, hello1.Hello.SessionId),
						"inCall":    7,
					},
					{
						"sessionId": fmt.Sprintf("%s-%s", roomId, hello2.Hello.SessionId),
						"inCall":    3,
					},
				},
			},
		}

		data, err := json.Marshal(msg)
		if !assert.NoError(err) {
			return
		}
		res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
		if !assert.NoError(err) {
			return
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		assert.NoError(err)
		assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))
	})

	wg.Wait()
	if t.Failed() {
		return
	}

	// The first request is published after the second one (because of the
	// timeout while looking up the joining session). Its in-call change of the
	// first session is older than the one from the second request, so it is
	// ignored.
	for _, client := range []*TestClient{client1, client2} {
		if msg, ok := client.RunUntilMessage(ctx); ok {
			if inCall, ok := checkMessageParticipantsInCall(t, msg); ok {
				assert.Len(inCall.Users, 2)
			}
		}
	}
	assertRoomUsers(t, roomId, []*Hub{hub}, hello1.Hello.SessionId, hello2.Hello.SessionId)

	ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()

	client1.RunUntilErrorIs(ctx2, context.DeadlineExceeded)

	ctx3, cancel3 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel3()

	client2.RunUntilErrorIs(ctx3, context.DeadlineExceeded)
}

func TestBackendServer_InCallUsersList(t *testing.T) {
	t.Parallel()
	for _, subtest := range clusteredTests {
		t.Run(subtest, func(t *testing.T) {
			t.Parallel()
			logger := logtest.NewLoggerForTest(t)
			ctx := log.NewLoggerContext(t.Context(), logger)
			require := require.New(t)
			assert := assert.New(t)
			hub1, hub2, server1, server2 := createBackendServersForClusteredTest(t)

			ctx, cancel := context.WithTimeout(ctx, testTimeout)
			defer cancel()

			client1, hello1 := NewTestClientWithHello(ctx, t, server1, hub1, testDefaultUserId+"1")
			defer client1.CloseWithBye()
			client2, hello2 := NewTestClientWithHello(ctx, t, server2, hub2, testDefaultUserId+"2")
			defer client2.CloseWithBye()

			roomId := "test-room"
			MustSucceed2(t, client1.JoinRoom, ctx, roomId)
			client1.RunUntilJoined(ctx, hello1.Hello)
			MustSucceed2(t, client2.JoinRoom, ctx, roomId)
			client1.RunUntilJoined(ctx, hello2.Hello)
			client2.RunUntilJoined(ctx, hello1.Hello, hello2.Hello)

			roomSessionId1 := fmt.Sprintf("%s-%s", roomId, hello1.Hello.SessionId)
			roomSessionId2 := fmt.Sprintf("%s-%s", roomId, hello2.Hello.SessionId)
			sendRequest := func(msg *talk.BackendServerRoomRequest) {
				t.Helper()
				data, err := json.Marshal(msg)
				require.NoError(err)
				res, err := performBackendRequest(server1.URL+"/api/v1/room/"+roomId, data)
				require.NoError(err)
				defer res.Body.Close()
				body, err := io.ReadAll(res.Body)
				assert.NoError(err)
				assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

				for _, client := range []*TestClient{client1, client2} {
					if msg, ok := client.RunUntilMessage(ctx); ok {
						checkMessageParticipantsInCall(t, msg)
					}
				}
			}
			assertUsers := func(expected ...api.PublicSessionId) {
				t.Helper()
				assertRoomUsers(t, roomId, []*Hub{hub1, hub2}, expected...)
			}

			// Older versions of Talk send the complete list of users with Nextcloud
			// session ids that get converted to signaling session ids.
			sendRequest(&talk.BackendServerRoomRequest{
				Type: "incall",
				InCall: &talk.BackendRoomInCallRequest{
					InCall: json.RawMessage("7"),
					Changed: api.UserDataList{
						{"sessionId": roomSessionId1, "inCall": 7},
					},
					Users: api.UserDataList{ // nolint
						{"sessionId": roomSessionId1, "inCall": 7},
						{"sessionId": roomSessionId2, "inCall": 3},
					},
				},
			})
			assertUsers(hello1.Hello.SessionId, hello2.Hello.SessionId)

			sendRequest(&talk.BackendServerRoomRequest{
				Type: "participants",
				Participants: &talk.BackendRoomParticipantsRequest{
					Changed: api.UserDataList{
						{"sessionId": roomSessionId1, "inCall": 0},
					},
					Users: api.UserDataList{ // nolint
						{"sessionId": roomSessionId1, "inCall": 0},
						{"sessionId": roomSessionId2, "inCall": 3},
					},
				},
			})
			assertUsers(hello2.Hello.SessionId)

			// The complete list of users is published even if the changed sessions
			// are not connected.
			sendRequest(&talk.BackendServerRoomRequest{
				Type: "incall",
				InCall: &talk.BackendRoomInCallRequest{
					InCall: json.RawMessage("7"),
					Changed: api.UserDataList{
						{"sessionId": "unknown-room-session-id", "inCall": 7},
					},
					Users: api.UserDataList{ // nolint
						{"sessionId": roomSessionId1, "inCall": 7},
						{"sessionId": roomSessionId2, "inCall": 3},
						{"sessionId": "unknown-room-session-id", "inCall": 7},
					},
				},
			})
			assertUsers(hello1.Hello.SessionId, hello2.Hello.SessionId)
			assertNoMoreMessages(t, client1, client2)
		})
	}
}

// failingRoomSessions fails to lookup a given room session id.
type failingRoomSessions struct {
	RoomSessions

	failing api.RoomSessionId
}

func (r *failingRoomSessions) LookupSessionId(ctx context.Context, backend *talk.Backend, roomSessionId api.RoomSessionId, disconnectReason string) (api.PublicSessionId, error) {
	if roomSessionId == r.failing {
		return "", errors.New("lookup failed")
	}

	return r.RoomSessions.LookupSessionId(ctx, backend, roomSessionId, disconnectReason)
}

// flakyRoomSessions fails a number of lookups before looking up the session.
type flakyRoomSessions struct {
	RoomSessions

	failures atomic.Int32
	calls    atomic.Int32
}

func (r *flakyRoomSessions) LookupSessionId(ctx context.Context, backend *talk.Backend, roomSessionId api.RoomSessionId, disconnectReason string) (api.PublicSessionId, error) {
	r.calls.Add(1)
	if r.failures.Add(-1) >= 0 {
		return "", errors.New("lookup failed")
	}

	return r.RoomSessions.LookupSessionId(ctx, backend, roomSessionId, disconnectReason)
}

func TestBackendServer_LookupRetriesFailures(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	_, b, _, hub, _, server := CreateBackendServerForTest(t)

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
	defer client.CloseWithBye()

	roomId := "test-room"
	MustSucceed2(t, client.JoinRoom, ctx, roomId)
	client.RunUntilJoined(ctx, hello.Hello)
	roomSessionId := api.RoomSessionId(fmt.Sprintf("%s-%s", roomId, hello.Hello.SessionId))
	session := hub.GetSessionByPublicId(hello.Hello.SessionId)
	require.NotNil(t, session)
	backend := session.Backend()

	roomSessions := &flakyRoomSessions{
		RoomSessions: b.roomSessions,
	}
	b.roomSessions = roomSessions

	// Failed lookups are retried.
	roomSessions.failures.Store(roomSessionLookupMaxRetries)
	sid, err := b.lookupByRoomSessionId(ctx, backend, roomSessionId)
	if assert.NoError(err) {
		assert.Equal(hello.Hello.SessionId, sid)
	}
	assert.EqualValues(roomSessionLookupMaxRetries+1, roomSessions.calls.Load())

	// The error is returned if the lookup still fails after all retries.
	roomSessions.calls.Store(0)
	roomSessions.failures.Store(roomSessionLookupMaxRetries + 1)
	_, err = b.lookupByRoomSessionId(ctx, backend, roomSessionId)
	assert.Error(err)
	assert.EqualValues(roomSessionLookupMaxRetries+1, roomSessions.calls.Load())

	// Unknown sessions are not found.
	roomSessions.failures.Store(0)
	sid, err = b.lookupByRoomSessionId(ctx, backend, "unknown-room-session-id")
	if assert.NoError(err) {
		assert.Empty(sid)
	}
}

func TestBackendServer_UsersListFailedLookup(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)
	_, b, _, hub, _, server := CreateBackendServerForTest(t)

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	client1, hello1 := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId+"1")
	defer client1.CloseWithBye()
	client2, hello2 := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId+"2")
	defer client2.CloseWithBye()

	roomId := "test-room"
	MustSucceed2(t, client1.JoinRoom, ctx, roomId)
	client1.RunUntilJoined(ctx, hello1.Hello)
	MustSucceed2(t, client2.JoinRoom, ctx, roomId)
	client1.RunUntilJoined(ctx, hello2.Hello)
	client2.RunUntilJoined(ctx, hello1.Hello, hello2.Hello)

	roomSessionId1 := fmt.Sprintf("%s-%s", roomId, hello1.Hello.SessionId)
	roomSessionId2 := fmt.Sprintf("%s-%s", roomId, hello2.Hello.SessionId)
	b.roomSessions = &failingRoomSessions{
		RoomSessions: b.roomSessions,
		failing:      api.RoomSessionId(roomSessionId2),
	}

	room := hub.getRoom(roomId)
	require.NotNil(room)
	room.addUser(hello2.Hello.SessionId, api.UserData{
		"sessionId": hello2.Hello.SessionId,
		"inCall":    FlagInCall,
	})

	// The session of the second user could not be looked up, so the complete
	// list of users is incomplete and must not remove the user. The changes are
	// still processed.
	msg := &talk.BackendServerRoomRequest{
		Type: "incall",
		InCall: &talk.BackendRoomInCallRequest{
			InCall: json.RawMessage(strconv.Itoa(FlagInCall)),
			Changed: api.UserDataList{
				{"sessionId": roomSessionId1, "inCall": FlagInCall},
			},
			Users: api.UserDataList{ // nolint
				{"sessionId": roomSessionId1, "inCall": FlagInCall},
				{"sessionId": roomSessionId2, "inCall": FlagInCall},
			},
		},
	}
	data, err := json.Marshal(msg)
	require.NoError(err)
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

	for _, client := range []*TestClient{client1, client2} {
		if msg, ok := client.RunUntilMessage(ctx); ok {
			checkMessageParticipantsInCall(t, msg)
		}
	}
	assertRoomUsers(t, roomId, []*Hub{hub}, hello1.Hello.SessionId, hello2.Hello.SessionId)
}

func TestBackendServer_InCallAllUsersList(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, hub, _, server := CreateBackendServerForTest(t)

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
	defer client.CloseWithBye()

	roomId := "test-room"
	MustSucceed2(t, client.JoinRoom, ctx, roomId)
	client.RunUntilJoined(ctx, hello.Hello)

	// The complete list of users sent together with "all" also contains
	// Nextcloud session ids that must be converted.
	msg := &talk.BackendServerRoomRequest{
		Type: "incall",
		InCall: &talk.BackendRoomInCallRequest{
			InCall: json.RawMessage(strconv.Itoa(FlagInCall)),
			All:    true,
			Users: api.UserDataList{ // nolint
				{"sessionId": fmt.Sprintf("%s-%s", roomId, hello.Hello.SessionId), "inCall": FlagInCall},
			},
		},
	}
	data, err := json.Marshal(msg)
	require.NoError(err)
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

	if msg, ok := client.RunUntilMessage(ctx); ok {
		checkMessageInCallAll(t, msg, roomId, FlagInCall)
	}
	assertRoomUsers(t, roomId, []*Hub{hub}, hello.Hello.SessionId)
}

func TestBackendServer_InCallAll(t *testing.T) {
	t.Parallel()
	for _, subtest := range clusteredTests {
		t.Run(subtest, func(t *testing.T) {
			t.Parallel()
			logger := logtest.NewLoggerForTest(t)
			ctx := log.NewLoggerContext(t.Context(), logger)
			require := require.New(t)
			assert := assert.New(t)
			hub1, hub2, server1, server2 := createBackendServersForClusteredTest(t)

			ctx, cancel := context.WithTimeout(ctx, testTimeout)
			defer cancel()

			client1, hello1 := NewTestClientWithHello(ctx, t, server1, hub1, testDefaultUserId+"1")
			defer client1.CloseWithBye()
			client2, hello2 := NewTestClientWithHello(ctx, t, server2, hub2, testDefaultUserId+"2")
			defer client2.CloseWithBye()

			session1 := hub1.GetSessionByPublicId(hello1.Hello.SessionId)
			require.NotNil(session1, "Could not find session %s", hello1.Hello.SessionId)
			session2 := hub2.GetSessionByPublicId(hello2.Hello.SessionId)
			require.NotNil(session2, "Could not find session %s", hello2.Hello.SessionId)

			// Join room by id.
			roomId := "test-room"
			roomMsg := MustSucceed2(t, client1.JoinRoom, ctx, roomId)
			require.Equal(roomId, roomMsg.Room.RoomId)
			roomMsg = MustSucceed2(t, client2.JoinRoom, ctx, roomId)
			require.Equal(roomId, roomMsg.Room.RoomId)

			WaitForUsersJoined(ctx, t, client1, hello1, client2, hello2)

			room1 := hub1.getRoom(roomId)
			require.NotNil(room1, "Could not find room %s in hub1", roomId)
			room2 := hub2.getRoom(roomId)
			require.NotNil(room2, "Could not find room %s in hub2", roomId)

			assert.False(room1.IsSessionInCall(session1), "Session %s should not be in room %s", session1.PublicId(), room1.Id())
			assert.False(room2.IsSessionInCall(session2), "Session %s should not be in room %s", session2.PublicId(), room2.Id())

			var wg sync.WaitGroup
			wg.Go(func() {
				msg := &talk.BackendServerRoomRequest{
					Type: "incall",
					InCall: &talk.BackendRoomInCallRequest{
						InCall: json.RawMessage("7"),
						All:    true,
					},
				}

				data, err := json.Marshal(msg)
				if !assert.NoError(err) {
					return
				}
				res, err := performBackendRequest(server1.URL+"/api/v1/room/"+roomId, data)
				if !assert.NoError(err) {
					return
				}
				defer res.Body.Close()
				body, err := io.ReadAll(res.Body)
				assert.NoError(err)
				assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))
			})

			wg.Wait()
			if t.Failed() {
				return
			}

			if msg1_a, ok := client1.RunUntilMessage(ctx); ok {
				if in_call_1, ok := checkMessageParticipantsInCall(t, msg1_a); ok {
					assert.True(in_call_1.All, "All flag not set in message %+v", in_call_1)
					assert.Equal("7", string(in_call_1.InCall))
				}
			}

			if msg2_a, ok := client2.RunUntilMessage(ctx); ok {
				if in_call_1, ok := checkMessageParticipantsInCall(t, msg2_a); ok {
					assert.True(in_call_1.All, "All flag not set in message %+v", in_call_1)
					assert.Equal("7", string(in_call_1.InCall))
				}
			}

			assert.True(room1.IsSessionInCall(session1), "Session %s should be in room %s", session1.PublicId(), room1.Id())
			assert.True(room2.IsSessionInCall(session2), "Session %s should be in room %s", session2.PublicId(), room2.Id())

			ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel2()

			client1.RunUntilErrorIs(ctx2, ErrNoMessageReceived, context.DeadlineExceeded)

			ctx3, cancel3 := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel3()

			client2.RunUntilErrorIs(ctx3, ErrNoMessageReceived, context.DeadlineExceeded)

			wg.Go(func() {
				msg := &talk.BackendServerRoomRequest{
					Type: "incall",
					InCall: &talk.BackendRoomInCallRequest{
						InCall: json.RawMessage("0"),
						All:    true,
					},
				}

				data, err := json.Marshal(msg)
				if !assert.NoError(err) {
					return
				}
				res, err := performBackendRequest(server1.URL+"/api/v1/room/"+roomId, data)
				if !assert.NoError(err) {
					return
				}
				defer res.Body.Close()
				body, err := io.ReadAll(res.Body)
				assert.NoError(err)
				assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))
			})

			wg.Wait()
			if t.Failed() {
				return
			}

			if msg1_a, ok := client1.RunUntilMessage(ctx); ok {
				if in_call_1, ok := checkMessageParticipantsInCall(t, msg1_a); ok {
					assert.True(in_call_1.All, "All flag not set in message %+v", in_call_1)
					assert.Equal("0", string(in_call_1.InCall))
				}
			}

			if msg2_a, ok := client2.RunUntilMessage(ctx); ok {
				if in_call_1, ok := checkMessageParticipantsInCall(t, msg2_a); ok {
					assert.True(in_call_1.All, "All flag not set in message %+v", in_call_1)
					assert.Equal("0", string(in_call_1.InCall))
				}
			}

			assert.False(room1.IsSessionInCall(session1), "Session %s should not be in room %s", session1.PublicId(), room1.Id())
			assert.False(room2.IsSessionInCall(session2), "Session %s should not be in room %s", session2.PublicId(), room2.Id())

			ctx4, cancel4 := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel4()

			client1.RunUntilErrorIs(ctx4, ErrNoMessageReceived, context.DeadlineExceeded)

			ctx5, cancel5 := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel5()

			client2.RunUntilErrorIs(ctx5, ErrNoMessageReceived, context.DeadlineExceeded)
		})
	}
}

func TestBackendServer_RoomMessage(t *testing.T) {
	t.Parallel()
	for _, subtest := range clusteredTests {
		t.Run(subtest, func(t *testing.T) {
			t.Parallel()
			logger := logtest.NewLoggerForTest(t)
			ctx := log.NewLoggerContext(t.Context(), logger)
			require := require.New(t)
			assert := assert.New(t)
			hub1, hub2, server1, server2 := createBackendServersForClusteredTest(t)

			ctx, cancel := context.WithTimeout(ctx, testTimeout)
			defer cancel()

			client1, hello1 := NewTestClientWithHello(ctx, t, server1, hub1, testDefaultUserId+"1")
			defer client1.CloseWithBye()
			client2, hello2 := NewTestClientWithHello(ctx, t, server2, hub2, testDefaultUserId+"2")
			defer client2.CloseWithBye()

			// Join room by id.
			roomId := "test-room"
			roomMsg := MustSucceed2(t, client1.JoinRoom, ctx, roomId)
			require.Equal(roomId, roomMsg.Room.RoomId)
			client1.RunUntilJoined(ctx, hello1.Hello)
			roomMsg = MustSucceed2(t, client2.JoinRoom, ctx, roomId)
			require.Equal(roomId, roomMsg.Room.RoomId)
			client1.RunUntilJoined(ctx, hello2.Hello)
			client2.RunUntilJoined(ctx, hello1.Hello, hello2.Hello)

			messageData := json.RawMessage("{\"foo\":\"bar\"}")
			msg := &talk.BackendServerRoomRequest{
				Type: "message",
				Message: &talk.BackendRoomMessageRequest{
					Data: messageData,
				},
			}

			data, err := json.Marshal(msg)
			require.NoError(err)
			res, err := performBackendRequest(server1.URL+"/api/v1/room/"+roomId, data)
			require.NoError(err)
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			assert.NoError(err)
			assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

			if message, ok := client1.RunUntilRoomMessage(ctx); ok {
				assert.Equal(roomId, message.RoomId)
				assert.Equal(string(messageData), string(message.Data))
			}
			if message, ok := client2.RunUntilRoomMessage(ctx); ok {
				assert.Equal(roomId, message.RoomId)
				assert.Equal(string(messageData), string(message.Data))
			}

			// Each server only notifies its local sessions, so no duplicate
			// events are sent.
			assertNoMoreMessages(t, client1, client2)
		})
	}
}

func TestBackendServer_ParticipantsUpdateClients(t *testing.T) {
	t.Parallel()
	for _, subtest := range clusteredTests {
		t.Run(subtest, func(t *testing.T) {
			t.Parallel()
			logger := logtest.NewLoggerForTest(t)
			ctx := log.NewLoggerContext(t.Context(), logger)
			require := require.New(t)
			assert := assert.New(t)
			hub1, hub2, server1, server2 := createBackendServersForClusteredTest(t)

			ctx, cancel := context.WithTimeout(ctx, testTimeout)
			defer cancel()

			client1, hello1 := NewTestClientWithHello(ctx, t, server1, hub1, testDefaultUserId+"1")
			defer client1.CloseWithBye()
			client2, hello2 := NewTestClientWithHello(ctx, t, server2, hub2, testDefaultUserId+"2")
			defer client2.CloseWithBye()

			roomId := "test-room"
			MustSucceed2(t, client1.JoinRoom, ctx, roomId)
			client1.RunUntilJoined(ctx, hello1.Hello)
			MustSucceed2(t, client2.JoinRoom, ctx, roomId)
			client1.RunUntilJoined(ctx, hello2.Hello)
			client2.RunUntilJoined(ctx, hello1.Hello, hello2.Hello)

			msg := &talk.BackendServerRoomRequest{
				Type: "participants",
				Participants: &talk.BackendRoomParticipantsRequest{
					Changed: api.UserDataList{
						{
							"sessionId":   fmt.Sprintf("%s-%s", roomId, hello1.Hello.SessionId),
							"displayName": "Test user 1",
						},
					},
				},
			}

			data, err := json.Marshal(msg)
			require.NoError(err)
			res, err := performBackendRequest(server2.URL+"/api/v1/room/"+roomId, data)
			require.NoError(err)
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			assert.NoError(err)
			assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

			for _, client := range []*TestClient{client1, client2} {
				if message, ok := client.RunUntilMessage(ctx); ok {
					if update, ok := checkMessageParticipantsInCall(t, message); ok {
						assert.Equal(roomId, update.RoomId)
						if assert.Len(update.Users, 1, "%+v", update) {
							assert.EqualValues(hello1.Hello.SessionId, update.Users[0]["sessionId"])
							assert.Equal("Test user 1", update.Users[0]["displayName"])
						}
					}
				}
			}

			// Each server only notifies its local sessions, so no duplicate
			// events are sent.
			assertNoMoreMessages(t, client1, client2)
		})
	}
}

func TestBackendServer_TurnCredentials(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, _, _, server := CreateBackendServerForTestWithTurn(t)

	q := make(url.Values)
	q.Set("service", "turn")
	q.Set("api", turnApiKey)
	request, err := http.NewRequest("GET", server.URL+"/turn/credentials?"+q.Encode(), nil)
	require.NoError(err)
	client := &http.Client{}
	res, err := client.Do(request)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

	var cred talk.TurnCredentials
	require.NoError(json.Unmarshal(body, &cred))

	m := hmac.New(sha1.New, []byte(turnSecret))
	m.Write([]byte(cred.Username)) // nolint
	password := base64.StdEncoding.EncodeToString(m.Sum(nil))
	assert.Equal(password, cred.Password)
	assert.InEpsilon((24 * time.Hour).Seconds(), cred.TTL, 0.0001)
	assert.Equal(turnServers, cred.URIs)
}

func TestBackendServer_TurnCredentialsReload(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	config, server, _, _, _, _ := CreateBackendServerForTestWithTurn(t)

	getCredentials := func(key string) (int, *talk.TurnCredentials) {
		t.Helper()
		q := make(url.Values)
		q.Set("service", "turn")
		q.Set("api", key)
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/turn/credentials?"+q.Encode(), nil)
		w := httptest.NewRecorder()
		server.getTurnCredentials(w, r)
		if w.Code != http.StatusOK {
			return w.Code, nil
		}

		var cred talk.TurnCredentials
		require.NoError(json.Unmarshal(w.Body.Bytes(), &cred))
		return w.Code, &cred
	}
	checkPassword := func(cred *talk.TurnCredentials, secret string) {
		t.Helper()
		m := hmac.New(sha1.New, []byte(secret))
		m.Write([]byte(cred.Username)) // nolint
		assert.Equal(base64.StdEncoding.EncodeToString(m.Sum(nil)), cred.Password)
	}

	if code, cred := getCredentials(turnApiKey); assert.Equal(http.StatusOK, code) {
		checkPassword(cred, turnSecret)
		assert.Equal(turnServers, cred.URIs)
	}

	newServers := []string{"turn:5.6.7.8:3478?transport=udp"}
	config.AddOption("turn", "apikey", "new-"+turnApiKey)
	config.AddOption("turn", "secret", "new-"+turnSecret)
	config.AddOption("turn", "servers", strings.Join(newServers, ","))
	server.Reload(config)

	if code, cred := getCredentials("new-" + turnApiKey); assert.Equal(http.StatusOK, code) {
		checkPassword(cred, "new-"+turnSecret)
		assert.Equal(newServers, cred.URIs)
	}

	// Invalid configurations keep the existing settings.
	config.RemoveOption("turn", "secret")
	server.Reload(config)
	if code, cred := getCredentials("new-" + turnApiKey); assert.Equal(http.StatusOK, code) {
		checkPassword(cred, "new-"+turnSecret)
		assert.Equal(newServers, cred.URIs)
	}

	// TURN can be disabled.
	config.RemoveOption("turn", "servers")
	server.Reload(config)
	code, _ := getCredentials("new-" + turnApiKey)
	assert.Equal(http.StatusNotFound, code)
}

func TestBackendServer_DebugHandlersReload(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	config, b, _, _, _, server := CreateBackendServerForTest(t)

	getStatus := func() int {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/debug/pprof/cmdline", nil)
		require.NoError(err)
		res, err := http.DefaultClient.Do(request)
		require.NoError(err)
		defer res.Body.Close()
		_, err = io.ReadAll(res.Body)
		require.NoError(err)
		return res.StatusCode
	}

	assert.Equal(http.StatusNotFound, getStatus())

	config.AddOption("app", "debug", "true")
	b.Reload(config)
	assert.Equal(http.StatusOK, getStatus())

	config.RemoveOption("app", "debug")
	b.Reload(config)
	assert.Equal(http.StatusNotFound, getStatus())
}

func TestBackendServer_TurnCredentialsInvalid(t *testing.T) {
	t.Parallel()

	_, server, _, _, _, _ := CreateBackendServerForTestWithTurn(t)

	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		delay := 100 * time.Millisecond
		for range 10 {
			q := make(url.Values)
			q.Set("service", "turn")
			q.Set("api", "invalid-"+turnApiKey)
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/turn/credentials?"+q.Encode(), nil)
			w := httptest.NewRecorder()
			start := time.Now()
			server.getTurnCredentials(w, r)
			synctest.Wait()
			end := time.Now()
			assert.Equal(http.StatusForbidden, w.Result().StatusCode, "Expected successful request, got %s", w.Body.String())
			assert.Equal(delay, end.Sub(start))
			delay = min(delay*2, 25*time.Second)
		}

		q := make(url.Values)
		q.Set("service", "turn")
		q.Set("api", turnApiKey)
		r1 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/turn/credentials?"+q.Encode(), nil)
		w1 := httptest.NewRecorder()
		start := time.Now()
		server.getTurnCredentials(w1, r1)
		synctest.Wait()
		end := time.Now()

		assert.Equal(http.StatusTooManyRequests, w1.Result().StatusCode, "Expected successful request, got %s", w1.Body.String())
		assert.EqualValues(0, end.Sub(start))

		time.Sleep(12 * time.Hour)
		synctest.Wait()

		r2 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/turn/credentials?"+q.Encode(), nil)
		w2 := httptest.NewRecorder()
		start = time.Now()
		server.getTurnCredentials(w2, r2)
		synctest.Wait()
		end = time.Now()

		assert.Equal(http.StatusOK, w2.Result().StatusCode, "Expected successful request, got %s", w2.Body.String())
		assert.EqualValues(0, end.Sub(start))

		var cred talk.TurnCredentials
		require.NoError(json.Unmarshal(w2.Body.Bytes(), &cred))

		m := hmac.New(sha1.New, []byte(turnSecret))
		m.Write([]byte(cred.Username)) // nolint
		password := base64.StdEncoding.EncodeToString(m.Sum(nil))
		assert.Equal(password, cred.Password)
		assert.InEpsilon((24 * time.Hour).Seconds(), cred.TTL, 0.0001)
		assert.Equal(turnServers, cred.URIs)
	})
}

func TestBackendServer_StatsAllowedIps(t *testing.T) {
	t.Parallel()
	config := goconf.NewConfigFile()
	config.AddOption("app", "trustedproxies", "1.2.3.4")
	config.AddOption("stats", "allowed_ips", "127.0.0.1, 192.168.0.1, 192.168.1.1/24")
	_, backend, _, _, _, _ := CreateBackendServerForTestFromConfig(t, config)

	allowed := []string{
		"127.0.0.1",
		"127.0.0.1:1234",
		"192.168.0.1:1234",
		"192.168.1.1:1234",
		"192.168.1.100:1234",
	}
	notAllowed := []string{
		"192.168.0.2:1234",
		"10.1.2.3:1234",
	}

	for _, addr := range allowed {
		t.Run(addr, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			r1 := &http.Request{
				RemoteAddr: addr,
			}
			assert.True(backend.allowStatsAccess(r1), "should allow %s", addr)

			if host, _, err := net.SplitHostPort(addr); err == nil {
				addr = host
			}

			r2 := &http.Request{
				RemoteAddr: "1.2.3.4:12345",
				Header: http.Header{
					textproto.CanonicalMIMEHeaderKey("x-real-ip"): []string{addr},
				},
			}
			assert.True(backend.allowStatsAccess(r2), "should allow %s", addr)

			r3 := &http.Request{
				RemoteAddr: "1.2.3.4:12345",
				Header: http.Header{
					textproto.CanonicalMIMEHeaderKey("x-forwarded-for"): []string{addr},
				},
			}
			assert.True(backend.allowStatsAccess(r3), "should allow %s", addr)

			r4 := &http.Request{
				RemoteAddr: "1.2.3.4:12345",
				Header: http.Header{
					textproto.CanonicalMIMEHeaderKey("x-forwarded-for"): []string{addr + ", 1.2.3.4:23456"},
				},
			}
			assert.True(backend.allowStatsAccess(r4), "should allow %s", addr)
		})
	}

	for _, addr := range notAllowed {
		t.Run(addr, func(t *testing.T) {
			t.Parallel()
			r := &http.Request{
				RemoteAddr: addr,
			}
			assert.False(t, backend.allowStatsAccess(r), "should not allow %s", addr)
		})
	}
}

func Test_IsNumeric(t *testing.T) {
	t.Parallel()
	numeric := []string{
		"0",
		"1",
		"12345",
	}
	nonNumeric := []string{
		"",
		" ",
		" 0",
		"0 ",
		" 0 ",
		"-1",
		"1.2",
		"1a",
		"a1",
	}
	for _, s := range numeric {
		assert.True(t, isNumeric(s), "%s should be numeric", s)
	}
	for _, s := range nonNumeric {
		assert.False(t, isNumeric(s), "%s should not be numeric", s)
	}
}

func TestBackendServer_DialoutNoSipBridge(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, hub, _, server := CreateBackendServerForTest(t)

	client := NewTestClient(t, server, hub)
	defer client.CloseWithBye()
	require.NoError(client.SendHelloInternal())

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	MustSucceed1(t, client.RunUntilHello, ctx)

	roomId := "12345"
	msg := &talk.BackendServerRoomRequest{
		Type: "dialout",
		Dialout: &talk.BackendRoomDialoutRequest{
			Number: "+1234567890",
		},
	}

	data, err := json.Marshal(msg)
	require.NoError(err)
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	require.Equal(http.StatusNotFound, res.StatusCode, "Expected error, got %s", string(body))

	var response talk.BackendServerRoomResponse
	if assert.NoError(json.Unmarshal(body, &response)) {
		assert.Equal("dialout", response.Type)
		if assert.NotNil(response.Dialout) &&
			assert.NotNil(response.Dialout.Error) {
			assert.Equal("no_client_available", response.Dialout.Error.Code)
		}
	}
}

func TestBackendServer_DialoutAccepted(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, hub, _, server := CreateBackendServerForTest(t)

	client := NewTestClient(t, server, hub)
	defer client.CloseWithBye()
	require.NoError(client.SendHelloInternalWithFeatures([]string{"start-dialout"}))

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	MustSucceed1(t, client.RunUntilHello, ctx)

	roomId := "12345"
	callId := "call-123"

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)

		msg, ok := client.RunUntilMessage(ctx)
		if !ok {
			return
		}

		if !assert.Equal("internal", msg.Type) ||
			!assert.NotNil(msg.Internal) ||
			!assert.Equal("dialout", msg.Internal.Type) ||
			!assert.NotNil(msg.Internal.Dialout) {
			return
		}

		assert.Equal(roomId, msg.Internal.Dialout.RoomId)
		assert.Equal(server.URL+"/", msg.Internal.Dialout.Backend)

		response := &api.ClientMessage{
			Id:   msg.Id,
			Type: "internal",
			Internal: &api.InternalClientMessage{
				Type: "dialout",
				Dialout: &api.DialoutInternalClientMessage{
					Type:   "status",
					RoomId: msg.Internal.Dialout.RoomId,
					Status: &api.DialoutStatusInternalClientMessage{
						Status: "accepted",
						CallId: callId,
					},
				},
			},
		}
		assert.NoError(client.WriteJSON(response))
	}()

	defer func() {
		<-stopped
	}()

	msg := &talk.BackendServerRoomRequest{
		Type: "dialout",
		Dialout: &talk.BackendRoomDialoutRequest{
			Number: "+1234567890",
		},
	}

	data, err := json.Marshal(msg)
	require.NoError(err)
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	require.Equal(http.StatusOK, res.StatusCode, "Expected success, got %s", string(body))

	var response talk.BackendServerRoomResponse
	if err := json.Unmarshal(body, &response); assert.NoError(err) {
		assert.Equal("dialout", response.Type)
		if assert.NotNil(response.Dialout) {
			assert.Nil(response.Dialout.Error, "expected dialout success, got %s", string(body))
			assert.Equal(callId, response.Dialout.CallId)
		}
	}
}

func TestBackendServer_DialoutAcceptedCompat(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, hub, _, server := CreateBackendServerForTest(t)

	client := NewTestClient(t, server, hub)
	defer client.CloseWithBye()
	require.NoError(client.SendHelloInternalWithFeatures([]string{"start-dialout"}))

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	MustSucceed1(t, client.RunUntilHello, ctx)

	roomId := "12345"
	callId := "call-123"

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)

		msg, ok := client.RunUntilMessage(ctx)
		if !ok {
			return
		}

		if !assert.Equal("internal", msg.Type) ||
			!assert.NotNil(msg.Internal) ||
			!assert.Equal("dialout", msg.Internal.Type) ||
			!assert.NotNil(msg.Internal.Dialout) {
			return
		}

		assert.Equal(roomId, msg.Internal.Dialout.RoomId)
		assert.Equal(server.URL+"/", msg.Internal.Dialout.Backend)

		response := &api.ClientMessage{
			Id:   msg.Id,
			Type: "internal",
			Internal: &api.InternalClientMessage{
				Type: "dialout",
				Dialout: &api.DialoutInternalClientMessage{
					Type:   "status",
					RoomId: msg.Internal.Dialout.RoomId,
					Status: &api.DialoutStatusInternalClientMessage{
						Status: "accepted",
						CallId: callId,
					},
				},
			},
		}
		assert.NoError(client.WriteJSON(response))
	}()

	defer func() {
		<-stopped
	}()

	msg := &talk.BackendServerRoomRequest{
		Type: "dialout",
		Dialout: &talk.BackendRoomDialoutRequest{
			Number: "+1234567890",
		},
	}

	data, err := json.Marshal(msg)
	require.NoError(err)
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	require.Equal(http.StatusOK, res.StatusCode, "Expected success, got %s", string(body))

	var response talk.BackendServerRoomResponse
	if err := json.Unmarshal(body, &response); assert.NoError(err) {
		assert.Equal("dialout", response.Type)
		if assert.NotNil(response.Dialout) {
			assert.Nil(response.Dialout.Error, "expected dialout success, got %s", string(body))
			assert.Equal(callId, response.Dialout.CallId)
		}
	}
}

func TestBackendServer_DialoutRejected(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, hub, _, server := CreateBackendServerForTest(t)

	client := NewTestClient(t, server, hub)
	defer client.CloseWithBye()
	require.NoError(client.SendHelloInternalWithFeatures([]string{"start-dialout"}))

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	MustSucceed1(t, client.RunUntilHello, ctx)

	roomId := "12345"
	errorCode := "error-code"
	errorMessage := "rejected call"

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)

		msg, ok := client.RunUntilMessage(ctx)
		if !ok {
			return
		}

		if !assert.Equal("internal", msg.Type) ||
			!assert.NotNil(msg.Internal) ||
			!assert.Equal("dialout", msg.Internal.Type) ||
			!assert.NotNil(msg.Internal.Dialout) {
			return
		}

		assert.Equal(roomId, msg.Internal.Dialout.RoomId)
		assert.Equal(server.URL+"/", msg.Internal.Dialout.Backend)

		response := &api.ClientMessage{
			Id:   msg.Id,
			Type: "internal",
			Internal: &api.InternalClientMessage{
				Type: "dialout",
				Dialout: &api.DialoutInternalClientMessage{
					Type:  "error",
					Error: api.NewError(errorCode, errorMessage),
				},
			},
		}
		assert.NoError(client.WriteJSON(response))
	}()

	defer func() {
		<-stopped
	}()

	msg := &talk.BackendServerRoomRequest{
		Type: "dialout",
		Dialout: &talk.BackendRoomDialoutRequest{
			Number: "+1234567890",
		},
	}

	data, err := json.Marshal(msg)
	require.NoError(err)
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	require.Equal(http.StatusBadGateway, res.StatusCode, "Expected error, got %s", string(body))

	var response talk.BackendServerRoomResponse
	if err := json.Unmarshal(body, &response); assert.NoError(err) {
		assert.Equal("dialout", response.Type)
		if assert.NotNil(response.Dialout) &&
			assert.NotNil(response.Dialout.Error, "expected dialout error, got %s", string(body)) {
			assert.Equal(errorCode, response.Dialout.Error.Code)
			assert.Equal(errorMessage, response.Dialout.Error.Message)
		}
	}
}

func TestBackendServer_DialoutFirstFailed(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, hub, _, server := CreateBackendServerForTest(t)

	client1 := NewTestClient(t, server, hub)
	defer client1.CloseWithBye()
	require.NoError(client1.SendHelloInternalWithFeatures([]string{"start-dialout"}))

	client2 := NewTestClient(t, server, hub)
	defer client2.CloseWithBye()
	require.NoError(client2.SendHelloInternalWithFeatures([]string{"start-dialout"}))

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	MustSucceed1(t, client1.RunUntilHello, ctx)
	MustSucceed1(t, client2.RunUntilHello, ctx)

	roomId := "12345"
	callId := "call-123"

	var returnedError atomic.Bool

	var wg sync.WaitGroup
	runClient := func(client *TestClient) {
		msg, ok := client.RunUntilMessage(ctx)
		if !ok {
			return
		}

		if !assert.Equal("internal", msg.Type) ||
			!assert.NotNil(msg.Internal) ||
			!assert.Equal("dialout", msg.Internal.Type) ||
			!assert.NotNil(msg.Internal.Dialout) {
			return
		}

		assert.Equal(roomId, msg.Internal.Dialout.RoomId)
		assert.Equal(server.URL+"/", msg.Internal.Dialout.Backend)

		var dialout *api.DialoutInternalClientMessage
		// The first session should return an error to make sure the second is retried afterwards.
		if returnedError.CompareAndSwap(false, true) {
			errorCode := "error-code"
			errorMessage := "rejected call"

			dialout = &api.DialoutInternalClientMessage{
				Type:  "error",
				Error: api.NewError(errorCode, errorMessage),
			}
		} else {
			dialout = &api.DialoutInternalClientMessage{
				Type:   "status",
				RoomId: msg.Internal.Dialout.RoomId,
				Status: &api.DialoutStatusInternalClientMessage{
					Status: "accepted",
					CallId: callId,
				},
			}
		}

		response := &api.ClientMessage{
			Id:   msg.Id,
			Type: "internal",
			Internal: &api.InternalClientMessage{
				Type:    "dialout",
				Dialout: dialout,
			},
		}
		assert.NoError(client.WriteJSON(response))
	}

	wg.Go(func() {
		runClient(client1)
	})
	wg.Go(func() {
		runClient(client2)
	})

	defer func() {
		wg.Wait()
	}()

	msg := &talk.BackendServerRoomRequest{
		Type: "dialout",
		Dialout: &talk.BackendRoomDialoutRequest{
			Number: "+1234567890",
		},
	}

	data, err := json.Marshal(msg)
	require.NoError(err)
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, data)
	require.NoError(err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	assert.NoError(err)
	require.Equal(http.StatusOK, res.StatusCode, "Expected success, got %s", string(body))

	var response talk.BackendServerRoomResponse
	if err := json.Unmarshal(body, &response); assert.NoError(err) {
		assert.Equal("dialout", response.Type)
		if assert.NotNil(response.Dialout) {
			assert.Nil(response.Dialout.Error, "expected dialout success, got %s", string(body))
			assert.Equal(callId, response.Dialout.CallId)
		}
	}
}

// countingRoomSessions counts the lookups of room session ids.
type countingRoomSessions struct {
	RoomSessions

	calls atomic.Int32
}

func (r *countingRoomSessions) LookupSessionId(ctx context.Context, backend *talk.Backend, roomSessionId api.RoomSessionId, disconnectReason string) (api.PublicSessionId, error) {
	r.calls.Add(1)
	return r.RoomSessions.LookupSessionId(ctx, backend, roomSessionId, disconnectReason)
}

func TestBackendServer_LookupByRoomSessionIdUnknown(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	roomSessions, err := NewBuiltinRoomSessions(nil)
	require.NoError(err)
	counting := &countingRoomSessions{
		RoomSessions: roomSessions,
	}
	b := &BackendServer{roomSessions: counting}

	// Unknown sessions are not retried.
	start := time.Now()
	if sid, err := b.lookupByRoomSessionId(t.Context(), nil, "unknown"); assert.NoError(err) {
		assert.Empty(sid)
	}
	assert.Less(time.Since(start), roomSessionLookupRetryDelay)
	assert.EqualValues(1, counting.calls.Load())
}

func TestBackendServer_LookupByRoomSessionIdWaitsForJoin(t *testing.T) {
	t.Parallel()

	for _, failJoin := range []bool{false, true} {
		t.Run(fmt.Sprintf("failJoin=%t", failJoin), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)

				roomSessions, err := NewBuiltinRoomSessions(nil)
				require.NoError(err)
				b := &BackendServer{roomSessions: roomSessions}

				session := &DummySession{
					publicId: "session1",
				}
				roomSessionId := api.RoomSessionId("room-session-1")
				finished := roomSessions.StartJoin(nil, roomSessionId)

				var done atomic.Bool
				var sid api.PublicSessionId
				go func() {
					defer done.Store(true)
					var err error
					sid, err = b.lookupByRoomSessionId(t.Context(), nil, roomSessionId)
					assert.NoError(err)
				}()

				// The lookup waits while the session is joining.
				time.Sleep(time.Second)
				synctest.Wait()
				assert.False(done.Load())

				// Lookups to disconnect previous sessions don't wait.
				_, err = roomSessions.LookupSessionId(t.Context(), nil, roomSessionId, "reason")
				assert.ErrorIs(err, ErrNoSuchRoomSession)

				if failJoin {
					finished()
				} else {
					// The lookup returns once the room session id was registered, even
					// if the join didn't finish yet.
					require.NoError(roomSessions.SetRoomSession(session, roomSessionId))
				}
				synctest.Wait()
				assert.True(done.Load())
				if failJoin {
					assert.Empty(sid)
				} else {
					assert.Equal(session.PublicId(), sid)
					finished()
				}
			})
		})
	}
}

func TestBackendServer_ParticipantsUpdateRaceAcrossCluster(t *testing.T) {
	t.Parallel()

	for _, subtest := range clusteredTests {
		t.Run(subtest, func(t *testing.T) {
			t.Parallel()
			logger := logtest.NewLoggerForTest(t)
			ctx := log.NewLoggerContext(t.Context(), logger)
			require := require.New(t)
			assert := assert.New(t)
			hub1, hub2, server1, server2 := createBackendServersForClusteredTest(t)

			ctx, cancel := context.WithTimeout(ctx, testTimeout)
			defer cancel()

			roomId := "test-room-slow"
			client2, hello2 := NewTestClientWithHello(ctx, t, server2, hub2, testDefaultUserId+"B")
			defer client2.CloseWithBye()
			roomMsg := MustSucceed2(t, client2.JoinRoom, ctx, roomId)
			require.Equal(roomId, roomMsg.Room.RoomId)
			client2.RunUntilJoined(ctx, hello2.Hello)

			client1, hello1 := NewTestClientWithHello(ctx, t, server1, hub1, testDefaultUserId+"A")
			defer client1.CloseWithBye()

			roomSessionId1 := api.RoomSessionId(fmt.Sprintf("%s-%s", roomId, hello1.Hello.SessionId))
			joinMsg := &api.ClientMessage{
				Id:   "join-a",
				Type: "room",
				Room: &api.RoomClientMessage{
					RoomId:    roomId,
					SessionId: roomSessionId1,
				},
			}
			require.NoError(client1.WriteJSON(joinMsg))

			// Wait until the backend received the join request of client 1, the join
			// is registered as pending before the request is sent.
			require.Eventually(func() bool {
				return slices.ContainsFunc(getRoomRequests(t), func(r *talk.BackendClientRoomRequest) bool {
					return r.SessionId == roomSessionId1
				})
			}, testTimeout, time.Millisecond)

			// The join from client 1 is still pending (from room "test-room-slow"), make
			// sure any participants update received on other servers in the mean time is
			// handled correctly.
			msg := &talk.BackendServerRoomRequest{
				Type: "participants",
				Participants: &talk.BackendRoomParticipantsRequest{
					Changed: []api.StringMap{
						{
							"sessionId":   string(roomSessionId1),
							"permissions": []api.Permission{api.PERMISSION_MAY_PUBLISH_MEDIA},
						},
					},
				},
			}

			data, err := json.Marshal(msg)
			require.NoError(err)
			res, err := performBackendRequest(server2.URL+"/api/v1/room/"+roomId, data)
			require.NoError(err)
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			require.NoError(err)
			assert.Equal(http.StatusOK, res.StatusCode, "Expected successful request, got %s", string(body))

			// Check that client 2 receives the correct event (i.e. the backend waits for
			// the join to be processed).
			found := false
			for !found {
				message, ok := client2.RunUntilMessage(ctx)
				if !assert.True(ok, "did not receive expected message") {
					break
				}

				if message.Type != "event" || message.Event == nil ||
					message.Event.Target != "participants" || message.Event.Type != "update" ||
					message.Event.Update == nil {
					continue
				}

				for _, entry := range message.Event.Update.Users {
					if sid, ok := api.GetStringMapString[api.PublicSessionId](entry, "sessionId"); ok && sid == hello1.Hello.SessionId {
						found = true
						break
					}
				}
			}
			assert.True(found, "did not receive participants update for client 1")
		})
	}
}

// Room request types whose type-specific object is dereferenced while the
// request is processed.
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

func TestBackendServer_RoomRequestMissingObject(t *testing.T) {
	t.Parallel()
	_, _, _, _, _, server := CreateBackendServerForTest(t)

	for _, requestType := range roomRequestTypesWithObject {
		for _, body := range []string{
			fmt.Sprintf(`{"type":%q}`, requestType),
			fmt.Sprintf(`{"type":%q,%q:null}`, requestType, requestType),
		} {
			t.Run(body, func(t *testing.T) {
				t.Parallel()
				assert := assert.New(t)
				// Dialout requires a numeric room id.
				res, err := performBackendRequest(server.URL+"/api/v1/room/12345", []byte(body))
				// Before the fix the handler panicked, net/http recovered and
				// dropped the connection, so the client got an error here.
				require.NoError(t, err)
				defer res.Body.Close()
				data, err := io.ReadAll(res.Body)
				assert.NoError(err)
				assert.Equal(http.StatusBadRequest, res.StatusCode, "unexpected response %s", string(data))
			})
		}
	}
}

func TestBackendServer_RoomUpdateMissingObjectLiveRoom(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, hub, _, server := CreateBackendServerForTest(t)

	u, err := url.Parse(server.URL)
	require.NoError(err)
	backend := hub.backend.GetBackend(u)
	require.NotNil(backend)

	roomId := "liveroom"
	properties := json.RawMessage(`{"foo":"bar"}`)
	room, err := hub.CreateRoom(roomId, properties, backend)
	require.NoError(err)
	defer room.Close()

	// Before the fix, the request was published to the room before the handler
	// panicked, and the room's event processing then dereferenced the missing
	// "update" object without any recover, which crashed the whole process.
	res, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, []byte(`{"type":"update"}`))
	require.NoError(err)
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	assert.NoError(err)
	assert.Equal(http.StatusBadRequest, res.StatusCode, "unexpected response %s", string(data))

	// A valid update is still processed afterwards.
	newProperties := json.RawMessage(`{"foo":"baz"}`)
	msg := &talk.BackendServerRoomRequest{
		Type: "update",
		Update: &talk.BackendRoomUpdateRequest{
			Properties: newProperties,
		},
	}
	body, err := json.Marshal(msg)
	require.NoError(err)
	res2, err := performBackendRequest(server.URL+"/api/v1/room/"+roomId, body)
	require.NoError(err)
	defer res2.Body.Close()
	data, err = io.ReadAll(res2.Body)
	assert.NoError(err)
	require.Equal(http.StatusOK, res2.StatusCode, "unexpected response %s", string(data))

	assert.Eventually(func() bool {
		return string(room.Properties()) == string(newProperties)
	}, testTimeout, 10*time.Millisecond)
}

// Requests can also reach a room without passing the backend handler, e.g.
// through NATS from another signaling server. They must not crash the process
// either.
func TestRoom_ProcessAsyncMessageMissingObject(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	_, _, _, hub, _, server := CreateBackendServerForTest(t)

	u, err := url.Parse(server.URL)
	require.NoError(err)
	backend := hub.backend.GetBackend(u)
	require.NotNil(backend)

	properties := json.RawMessage(`{"foo":"bar"}`)
	room, err := hub.CreateRoom("asyncroom", properties, backend)
	require.NoError(err)
	defer room.Close()

	room.processAsyncMessage(&events.AsyncMessage{Type: "room"})
	room.processAsyncMessage(&events.AsyncMessage{Type: "asyncroom"})
	for _, requestType := range append(roomRequestTypesWithObject, "transient") {
		room.processAsyncMessage(&events.AsyncMessage{
			Type: "room",
			Room: &talk.BackendServerRoomRequest{
				Type: requestType,
			},
		})
	}

	assert.False(room.IsClosed())
	assert.Equal(string(properties), string(room.Properties()))
}
