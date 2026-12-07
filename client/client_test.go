/**
 * Standalone signaling server for the Nextcloud Spreed app.
 * Copyright (C) 2025 struktur AG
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
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/geoip"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/log"
	logtest "github.com/strukturag/nextcloud-spreed-signaling/v2/log/test"
)

func TestCounterWriter(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	var b bytes.Buffer
	var written int
	w := &counterWriter{
		w:       &b,
		counter: &written,
	}
	if count, err := w.Write(nil); assert.NoError(err) && assert.Equal(0, count) {
		assert.Equal(0, written)
	}
	if count, err := w.Write([]byte("foo")); assert.NoError(err) && assert.Equal(3, count) {
		assert.Equal(3, written)
	}
}

type serverClient struct {
	Client

	t       *testing.T
	handler *testHandler

	id            string
	received      atomic.Uint32
	sessionClosed atomic.Bool
	// cancel will cancel the client context once it is closed.
	cancel context.CancelFunc
}

func newTestClient(h *testHandler, r *http.Request, conn *websocket.Conn, id uint64) *serverClient {
	result := &serverClient{
		t:       h.t,
		handler: h,
		id:      fmt.Sprintf("session-%d", id),
	}

	addr := r.RemoteAddr
	if host, _, err := net.SplitHostPort(addr); err == nil {
		addr = host
	}

	logger := logtest.NewLoggerForTest(h.t)
	ctx, cancel := context.WithCancel(log.NewLoggerContext(r.Context(), logger))
	result.cancel = cancel
	result.SetConn(ctx, conn, addr, r.Header.Get("User-Agent"), false, h.timeouts, result)
	return result
}

func (c *serverClient) WaitReceived(ctx context.Context, count uint32) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		} else if c.received.Load() >= count {
			return nil
		}

		time.Sleep(time.Millisecond)
	}
}

func (c *serverClient) GetSessionId() api.PublicSessionId {
	return api.PublicSessionId(c.id)
}

func (c *serverClient) OnClosed() {
	c.Close()
	c.handler.removeClient(c)
	c.cancel()
}

func (c *serverClient) OnMessageReceived(message []byte) {
	switch c.received.Add(1) {
	case 1:
		var s string
		if err := json.Unmarshal(message, &s); assert.NoError(c.t, err) {
			assert.Equal(c.t, "Hello world!", s)
			c.sendPing()
			assert.EqualValues(c.t, "DE", c.Country())
			assert.False(c.t, c.Client.IsInRoom("room-id"))
			c.SendMessage(&api.ServerMessage{
				Type: "welcome",
				Welcome: &api.WelcomeServerMessage{
					Version: "1.0",
				},
			})
		}
	case 2:
		var s string
		if err := json.Unmarshal(message, &s); assert.NoError(c.t, err) {
			assert.Equal(c.t, "Send error", s)
			c.SendError(api.NewError("test_error", "This is a test error."))
		}
	case 3:
		var s string
		if err := json.Unmarshal(message, &s); assert.NoError(c.t, err) {
			assert.Equal(c.t, "Send bye", s)
			c.SendByeResponseWithReason(nil, "Go away!")
		}
	}
}

func (c *serverClient) OnRTTReceived(rtt time.Duration) {

}

func (c *serverClient) OnLookupCountry(addr string) geoip.Country {
	return "DE"
}

func (c *serverClient) IsInRoom(roomId string) bool {
	return false
}

func (c *serverClient) IsPendingCloseRoom(roomId string) bool {
	return false
}

func (c *serverClient) CloseSession() {
	if c.sessionClosed.Swap(true) {
		assert.Fail(c.t, "session closed more than once")
	}
}

type testHandler struct {
	mu sync.Mutex

	t *testing.T

	upgrader websocket.Upgrader
	timeouts Timeouts

	id atomic.Uint64
	// wg tracks running handlers, the server doesn't wait for hijacked connections.
	wg sync.WaitGroup
	// +checklocks:mu
	activeClients map[string]*serverClient
	// +checklocks:mu
	allClients []*serverClient
}

func newTestHandler(t *testing.T) *testHandler {
	h := &testHandler{
		t:             t,
		activeClients: make(map[string]*serverClient),
	}
	// Wait for handlers to finish so they don't log after the test completed.
	t.Cleanup(h.wg.Wait)
	return h
}

func (h *testHandler) addClient(client *serverClient) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.activeClients[client.id] = client
	h.allClients = append(h.allClients, client)
}

func (h *testHandler) removeClient(client *serverClient) {
	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.activeClients, client.id)
}

func (h *testHandler) getClients() []*serverClient {
	h.mu.Lock()
	defer h.mu.Unlock()

	return slices.Clone(h.allClients)
}

func (h *testHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.wg.Add(1)
	defer h.wg.Done()

	conn, err := h.upgrader.Upgrade(w, r, nil)
	if !assert.NoError(h.t, err) {
		return
	}

	id := h.id.Add(1)
	client := newTestClient(h, r, conn, id)
	h.addClient(client)

	h.wg.Go(client.WritePump)
	client.ReadPump()
	// The request context is not cancelled for hijacked connections, so wait
	// for the client to be closed.
	<-client.Context().Done()
}

type localClient struct {
	t *testing.T

	conn *websocket.Conn
}

func newLocalClient(t *testing.T, url string) *localClient {
	t.Helper()

	conn, _, err := websocket.DefaultDialer.DialContext(t.Context(), url, nil)
	require.NoError(t, err)
	return &localClient{
		t: t,

		conn: conn,
	}
}

func (c *localClient) Close() error {
	err := c.conn.Close()
	if errors.Is(err, net.ErrClosed) {
		err = nil
	}
	return err
}

func (c *localClient) WriteJSON(v any) error {
	return c.conn.WriteJSON(v)
}

func (c *localClient) Write(v []byte) error {
	return c.conn.WriteMessage(websocket.BinaryMessage, v)
}

func (c *localClient) ReadJSON(v any) error {
	return c.conn.ReadJSON(v)
}

func TestClient(t *testing.T) {
	t.Parallel()

	require := require.New(t)
	assert := assert.New(t)

	serverHandler := newTestHandler(t)

	server := httptest.NewServer(serverHandler)
	t.Cleanup(func() {
		server.Close()
	})

	client := newLocalClient(t, strings.ReplaceAll(server.URL, "http://", "ws://"))
	t.Cleanup(func() {
		assert.NoError(client.Close())
	})

	var msg api.ServerMessage

	require.NoError(client.WriteJSON("Hello world!"))
	if assert.NoError(client.ReadJSON(&msg)) &&
		assert.Equal("welcome", msg.Type) &&
		assert.NotNil(msg.Welcome) {
		assert.Equal("1.0", msg.Welcome.Version)
	}
	if clients := serverHandler.getClients(); assert.Len(clients, 1) {
		assert.False(clients[0].sessionClosed.Load())
		assert.EqualValues(1, clients[0].received.Load())
	}

	require.NoError(client.Write([]byte("Hello world!")))
	if assert.NoError(client.ReadJSON(&msg)) &&
		assert.Equal("error", msg.Type) &&
		assert.NotNil(msg.Error) {
		assert.Equal("invalid_format", msg.Error.Code)
		assert.Equal("Invalid data format.", msg.Error.Message)
	}

	require.NoError(client.WriteJSON("Send error"))
	if assert.NoError(client.ReadJSON(&msg)) &&
		assert.Equal("error", msg.Type) &&
		assert.NotNil(msg.Error) {
		assert.Equal("test_error", msg.Error.Code)
		assert.Equal("This is a test error.", msg.Error.Message)
	}
	if clients := serverHandler.getClients(); assert.Len(clients, 1) {
		assert.False(clients[0].sessionClosed.Load())
		assert.EqualValues(2, clients[0].received.Load())
	}

	require.NoError(client.WriteJSON("Send bye"))
	if assert.NoError(client.ReadJSON(&msg)) &&
		assert.Equal("bye", msg.Type) &&
		assert.NotNil(msg.Bye) {
		assert.Equal("Go away!", msg.Bye.Reason)
	}
	if clients := serverHandler.getClients(); assert.Len(clients, 1) {
		assert.EqualValues(3, clients[0].received.Load())
	}

	// Sending a "bye" will close the connection.
	var we *websocket.CloseError
	if err := client.ReadJSON(&msg); assert.ErrorAs(err, &we) {
		assert.Equal(websocket.CloseNormalClosure, we.Code)
		assert.Empty(we.Text)
	}
	if clients := serverHandler.getClients(); assert.Len(clients, 1) {
		assert.True(clients[0].sessionClosed.Load())
		assert.EqualValues(3, clients[0].received.Load())
	}
}

func TestClientTimeouts(t *testing.T) {
	t.Parallel()

	require := require.New(t)
	assert := assert.New(t)

	serverHandler := newTestHandler(t)
	serverHandler.timeouts = Timeouts{
		PingInterval: 100 * time.Millisecond,
		ReadTimeout:  200 * time.Millisecond,
		WriteTimeout: time.Second,
	}

	server := httptest.NewServer(serverHandler)
	t.Cleanup(func() {
		server.Close()
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	connect := func(respond bool) (*atomic.Uint32, chan error) {
		client := newLocalClient(t, strings.ReplaceAll(server.URL, "http://", "ws://"))
		t.Cleanup(func() {
			assert.NoError(client.Close())
		})

		var pings atomic.Uint32
		client.conn.SetPingHandler(func(msg string) error {
			pings.Add(1)
			if !respond {
				return nil
			}
			return client.conn.WriteControl(websocket.PongMessage, []byte(msg), time.Now().Add(time.Second))
		})
		closed := make(chan error, 1)
		go func() {
			for {
				if _, _, err := client.conn.NextReader(); err != nil {
					closed <- err
					return
				}
			}
		}()
		return &pings, closed
	}

	pings, closed := connect(true)
	silentPings, silentClosed := connect(false)

	// Clients that don't respond to pings are closed after the ping interval
	// and read timeout expired.
	start := time.Now()
	select {
	case err := <-silentClosed:
		assert.Error(err)
	case <-ctx.Done():
		require.NoError(ctx.Err())
	}
	assert.GreaterOrEqual(time.Since(start), serverHandler.timeouts.ReadTimeout)
	assert.NotZero(silentPings.Load())

	// Clients that respond to pings are kept open.
	time.Sleep(2 * (serverHandler.timeouts.PingInterval + serverHandler.timeouts.ReadTimeout))
	select {
	case err := <-closed:
		assert.Fail("connection closed", "error: %s", err)
	default:
	}
	assert.GreaterOrEqual(pings.Load(), uint32(5))
}

func TestClientWriteFailureCloses(t *testing.T) {
	t.Parallel()

	require := require.New(t)
	assert := assert.New(t)

	serverHandler := newTestHandler(t)
	serverHandler.timeouts = Timeouts{
		// Clients must not be closed because of missing pongs.
		PingInterval: time.Minute,
		ReadTimeout:  time.Minute,
		WriteTimeout: 100 * time.Millisecond,
	}

	server := httptest.NewServer(serverHandler)
	t.Cleanup(func() {
		server.Close()
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// The client never reads from the connection.
	client := newLocalClient(t, strings.ReplaceAll(server.URL, "http://", "ws://"))
	t.Cleanup(func() {
		assert.NoError(client.Close())
	})

	var sc *serverClient
	for sc == nil {
		require.NoError(ctx.Err())
		if clients := serverHandler.getClients(); len(clients) > 0 {
			sc = clients[0]
		} else {
			time.Sleep(time.Millisecond)
		}
	}

	message := &api.ServerMessage{
		Type: "message",
		Message: &api.MessageServerMessage{
			Data: json.RawMessage(`"` + strings.Repeat("x", 60*1024) + `"`),
		},
	}
	// Writes fail once the buffers of the connection are full.
	for sc.SendMessage(message) {
		require.NoError(ctx.Err())
	}

	// The connection is closed after a failed write, even if the client doesn't
	// close it.
	select {
	case <-sc.Context().Done():
	case <-ctx.Done():
		require.NoError(ctx.Err())
	}
	assert.False(sc.SendMessage(message))
}
