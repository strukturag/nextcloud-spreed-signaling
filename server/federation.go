/**
 * Standalone signaling server for the Nextcloud Spreed app.
 * Copyright (C) 2024 struktur AG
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
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mailru/easyjson"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/client"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/internal"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/log"
)

const (
	// Maximum message size allowed from peer.
	maxMessageSize = 64 * 1024

	initialFederationReconnectInterval = 100 * time.Millisecond
	maxFederationReconnectInterval     = 8 * time.Second

	// Minimum time a connection must have been established (with a successful
	// "hello") before the reconnect interval is reset. This prevents remote
	// servers from triggering fast reconnect loops by closing the connection
	// directly after the "hello".
	federationStableConnectionInterval = 30 * time.Second

	// Maximum time to wait for the remote server to confirm the close request
	// before closing the connection.
	federationCloseTimeout = 5 * time.Second
)

var (
	ErrNotConnected           = errors.New("not connected")
	ErrFederationNotSupported = api.NewError("federation_unsupported", "The target server does not support federation.")

	ErrFederationTooManyPendingMessages = api.NewError("federation_error", "Too many pending messages for the federated server.") // +checklocksignore: Global readonly variable.

	federationWriteBufferPool = &sync.Pool{}
)

func isClosedError(err error) bool {
	return errors.Is(err, net.ErrClosed) ||
		errors.Is(err, websocket.ErrCloseSent) ||
		// Gorilla websocket hides the original net.Error, so also compare error messages
		strings.Contains(err.Error(), net.ErrClosed.Error())
}

func getCloudUrlWithoutPath(s string) string {
	if pos := strings.Index(s, "/ocs/v"); pos != -1 {
		s = s[:pos]
	} else {
		s = strings.TrimSuffix(s, "/")
	}
	return s
}

func getCloudUrl(s string) string {
	var found bool
	if s, found = strings.CutPrefix(s, "https://"); !found {
		s = strings.TrimPrefix(s, "http://")
	}
	return getCloudUrlWithoutPath(s)
}

type FederationClient struct {
	logger  log.Logger
	hub     *Hub
	session *ClientSession
	message atomic.Pointer[api.ClientMessage]

	roomId       atomic.Value
	remoteRoomId atomic.Value
	changeRoomId atomic.Bool
	federation   atomic.Pointer[api.RoomFederationMessage]

	timeouts client.Timeouts

	mu     sync.Mutex
	dialer *websocket.Dialer
	url    string
	// +checklocks:mu
	conn *websocket.Conn
	// Closed when the read pump of "conn" has terminated.
	// +checklocks:mu
	readDone chan struct{}
	closer   *internal.Closer
	// +checklocks:mu
	reconnectDelay time.Duration
	// Time the "hello" on the current connection succeeded, zero if not
	// established (yet).
	// +checklocks:mu
	established  time.Time
	reconnecting atomic.Bool
	// +checklocks:mu
	reconnectFunc *time.Timer
	// Id to resume the remote session and messages to send after it was
	// resumed. Guarded by "mu" (and not "helloMu") as messages are deferred
	// while sending messages.
	// +checklocks:mu
	resumeId api.PrivateSessionId
	// +checklocks:mu
	pendingMessages []*api.ClientMessage
	// Estimated total size of the pending messages.
	// +checklocks:mu
	pendingMessagesSize int

	helloMu sync.Mutex
	// +checklocks:helloMu
	helloMsgId string
	// +checklocks:helloMu
	helloAuth *api.FederationAuthParams
	hello     atomic.Pointer[api.HelloServerMessage]

	// Request to leave the room, the client is closed once it was answered by
	// the remote server.
	leaveMessage atomic.Pointer[api.ClientMessage]
	// Closes the client if the request to leave the room is not answered.
	// +checklocks:mu
	leaveTimer *time.Timer
	// Join of another room on the same remote server that was not answered yet.
	pendingJoin atomic.Pointer[federationPendingJoin]

	ready     chan struct{}
	readyOnce sync.Once
}

func NewFederationClient(ctx context.Context, hub *Hub, session *ClientSession, message *api.ClientMessage) (*FederationClient, error) {
	if message.Type != "room" || message.Room == nil || message.Room.Federation == nil {
		return nil, fmt.Errorf("expected federation room message, got %+v", message)
	}

	dialer := &websocket.Dialer{
		WriteBufferPool: federationWriteBufferPool,
	}
	if hub.skipFederationVerify.Load() {
		dialer.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: true,
		}
	}

	room := message.Room
	u := *room.Federation.ParsedSignalingUrl
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	}
	url := u.String() + "spreed"

	result := &FederationClient{
		logger:  hub.logger,
		hub:     hub,
		session: session,

		reconnectDelay: initialFederationReconnectInterval,

		timeouts: hub.getFederationTimeouts(),

		dialer: dialer,
		url:    url,
		closer: internal.NewCloser(),
		ready:  make(chan struct{}),
	}
	result.setJoinedRoom(message)
	result.message.Store(message)

	if err := result.connect(ctx); err != nil {
		return nil, err
	}

	go func() {
		hub.writePumpActive.Add(1)
		defer hub.writePumpActive.Add(-1)

		result.writePump()
	}()

	return result, nil
}

func (c *FederationClient) signalReady() {
	c.readyOnce.Do(func() { close(c.ready) })
}

func (c *FederationClient) LocalAddr() net.Addr {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return nil
	}

	return c.conn.LocalAddr()
}

func (c *FederationClient) URL() string {
	return c.federation.Load().ParsedSignalingUrl.String()
}

func (c *FederationClient) RoomId() string {
	return c.roomId.Load().(string)
}

func (c *FederationClient) RemoteRoomId() string {
	return c.remoteRoomId.Load().(string)
}

type federationPendingJoin struct {
	// Id of the join request (the id of the message is cleared once answered).
	id      string
	message *api.ClientMessage
	// Join request of the previous room.
	previous *api.ClientMessage
}

func getRemoteRoomId(message *api.ClientMessage) string {
	room := message.Room
	if room.Federation.RoomId != "" {
		return room.Federation.RoomId
	}
	return room.RoomId
}

func (c *FederationClient) CanReuse(federation *api.RoomFederationMessage) bool {
	fed := c.federation.Load()
	return fed.NextcloudUrl == federation.NextcloudUrl &&
		fed.SignalingUrl == federation.SignalingUrl
}

func (c *FederationClient) connect(ctx context.Context) error {
	c.logger.Printf("Creating federation connection to %s for %s", c.URL(), c.session.PublicId())
	conn, response, err := c.dialer.DialContext(ctx, c.url, nil)
	if err != nil {
		return err
	}

	features := strings.Split(response.Header.Get("X-Spreed-Signaling-Features"), ",")
	supportsFederation := false
	for _, f := range features {
		f = strings.TrimSpace(f)
		if f == api.ServerFeatureFederation {
			supportsFederation = true
			break
		}
	}
	if !supportsFederation {
		if err := conn.Close(); err != nil {
			c.logger.Printf("Error closing federation connection to %s: %s", c.URL(), err)
		}

		return ErrFederationNotSupported
	}

	c.logger.Printf("Federation connection established to %s for %s", c.URL(), c.session.PublicId())

	// A new "hello" will be sent after the "welcome" of the new connection.
	c.helloMu.Lock()
	c.helloMsgId = ""
	c.helloMu.Unlock()

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closer.IsClosed() {
		// The client was closed while connecting.
		if err := conn.Close(); err != nil && !isClosedError(err) {
			c.logger.Printf("Error closing federation connection to %s: %s", c.URL(), err)
		}
		return ErrNotConnected
	}

	if c.reconnectFunc != nil {
		c.reconnectFunc.Stop()
		c.reconnectFunc = nil
	}

	c.conn = conn
	readDone := make(chan struct{})
	c.readDone = readDone

	c.hub.readPumpActive.Add(1)
	go func() {
		defer c.hub.readPumpActive.Add(-1)
		defer close(readDone)

		c.readPump(conn)
	}()

	return nil
}

func (c *FederationClient) ChangeRoom(message *api.ClientMessage) error {
	if message.Room == nil || message.Room.Federation == nil {
		return fmt.Errorf("expected federation room message, got %+v", message)
	} else if !c.CanReuse(message.Room.Federation) {
		return fmt.Errorf("can't reuse federation client to join room in %+v", message)
	}

	previous := c.message.Swap(message)
	pending := &federationPendingJoin{
		id:       message.Id,
		message:  message,
		previous: previous,
	}
	c.pendingJoin.Store(pending)
	if err := c.joinRoom(); err != nil {
		c.failPendingJoin(pending)
		return err
	}
	return nil
}

// setJoinedRoom stores the room of the join request as the room the remote
// session has joined and returns the local and remote room ids.
func (c *FederationClient) setJoinedRoom(message *api.ClientMessage) (roomId string, remoteRoomId string) {
	room := message.Room
	roomId = room.RoomId
	remoteRoomId = getRemoteRoomId(message)

	c.roomId.Store(roomId)
	c.remoteRoomId.Store(remoteRoomId)
	c.changeRoomId.Store(roomId != remoteRoomId)
	c.federation.Store(room.Federation)
	return roomId, remoteRoomId
}

// failPendingJoin restores the previous join request if the join of another
// room failed, so it will be used when reconnecting.
func (c *FederationClient) failPendingJoin(pending *federationPendingJoin) {
	if c.pendingJoin.CompareAndSwap(pending, nil) {
		c.message.CompareAndSwap(pending.message, pending.previous)
	}
}

func (c *FederationClient) Leave(message *api.ClientMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if message == nil {
		message = &api.ClientMessage{
			Type: "room",
			Room: &api.RoomClientMessage{
				RoomId: "",
			},
		}
	}

	if c.closer.IsClosed() {
		return ErrNotConnected
	}

	c.leaveMessage.Store(message)
	if err := c.sendMessageLocked(message); err != nil {
		// No response will be received, e.g. if the connection is being closed.
		c.leaveMessage.Store(nil)
		return err
	}

	// The session is no longer connected to the client, so it would never be
	// closed if the remote server doesn't answer the request.
	if c.leaveTimer != nil {
		c.leaveTimer.Stop()
	}
	c.leaveTimer = time.AfterFunc(c.hub.getFederationTimeout(), func() {
		c.leaveTimedOut(message)
	})
	return nil
}

func (c *FederationClient) leaveTimedOut(message *api.ClientMessage) {
	if !c.leaveMessage.CompareAndSwap(message, nil) {
		// The request was answered in the meantime.
		return
	}

	c.logger.Printf("Request to leave room on federation server %s for %s was not answered, closing", c.URL(), c.session.PublicId())
	c.Close()
	c.session.notifyFederationLeft(message)
}

func (c *FederationClient) Close() {
	c.closer.Close()
	c.hub.removeFederationClient(c)

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.leaveTimer != nil {
		c.leaveTimer.Stop()
		c.leaveTimer = nil
	}
	c.closeConnection(true)
}

// +checklocks:c.mu
func (c *FederationClient) closeConnection(withBye bool) {
	if c.conn == nil {
		return
	}

	if withBye {
		if err := c.sendMessageLocked(&api.ClientMessage{
			Type: "bye",
		}); err != nil && !isClosedError(err) {
			c.logger.Printf("Error sending bye on federation connection to %s: %s", c.URL(), err)
		}
	}

	closeMessage := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")
	deadline := time.Now().Add(c.timeouts.WriteTimeout)
	if err := c.conn.WriteControl(websocket.CloseMessage, closeMessage, deadline); err != nil && !isClosedError(err) {
		c.logger.Printf("Error sending close message on federation connection to %s: %s", c.URL(), err)
	}

	conn := c.conn
	readDone := c.readDone
	c.conn = nil
	c.readDone = nil

	closeConn := func() {
		if err := conn.Close(); err != nil && !isClosedError(err) {
			c.logger.Printf("Error closing federation connection to %s: %s", c.URL(), err)
		} else {
			c.logger.Printf("Closed federation connection to %s for %s", c.URL(), c.session.PublicId())
		}
	}

	if !withBye || readDone == nil {
		closeConn()
		return
	}

	// Wait for the remote server to confirm the close request before closing
	// the connection. Closing it while it still has unread data would reset it,
	// and the remote server could lose the "bye" message. The read pump drains
	// the connection until the remote server closes it.
	go func() {
		select {
		case <-readDone:
		case <-time.After(federationCloseTimeout):
		}
		closeConn()
	}()
}

// getReconnectJitter returns a random duration in the range [-interval/2, interval/2)
// to spread reconnects of multiple clients to the same remote server.
func getReconnectJitter(interval time.Duration) time.Duration {
	if interval <= 0 {
		return 0
	}

	return time.Duration(rand.Int64N(int64(interval))) - (interval / 2)
}

func (c *FederationClient) scheduleReconnect() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.scheduleReconnectLocked()
}

// +checklocks:c.mu
func (c *FederationClient) scheduleReconnectLocked() {
	if c.closer.IsClosed() {
		// E.g. sending the "bye" message failed while closing.
		return
	}

	c.reconnecting.Store(true)
	if c.hello.Swap(nil) != nil {
		c.session.SendMessage(&api.ServerMessage{
			Type: "event",
			Event: &api.EventServerMessage{
				Target: "room",
				Type:   "federation_interrupted",
			},
		})
	}
	c.closeConnection(false)

	if !c.established.IsZero() {
		// Only reset the reconnect interval if the previous connection was stable,
		// otherwise remote servers could cause fast reconnect loops.
		if time.Since(c.established) >= federationStableConnectionInterval {
			c.reconnectDelay = initialFederationReconnectInterval
		}
		c.established = time.Time{}
	}

	if c.reconnectFunc != nil {
		c.reconnectFunc.Stop()
	}
	c.reconnectFunc = time.AfterFunc(c.reconnectDelay+getReconnectJitter(c.reconnectDelay), c.reconnect)
	c.reconnectDelay *= 2
	if c.reconnectDelay > maxFederationReconnectInterval {
		c.reconnectDelay = maxFederationReconnectInterval
	}
}

func (c *FederationClient) reconnect() {
	if c.closer.IsClosed() {
		return
	}

	ctx := log.NewLoggerContext(context.Background(), c.logger)
	ctx, cancel := context.WithTimeout(ctx, c.hub.getFederationTimeout())
	defer cancel()

	if err := c.connect(ctx); err != nil {
		c.logger.Printf("Error connecting to federation server %s for %s: %s", c.URL(), c.session.PublicId(), err)
		c.scheduleReconnect()
		return
	}
}

func (c *FederationClient) readPump(conn *websocket.Conn) {
	select {
	case <-c.ready:
	case <-c.closer.C:
		// Closed before being ready, still read until the remote server closes
		// the connection (all messages will be ignored).
	}

	conn.SetReadLimit(maxMessageSize)
	conn.SetPongHandler(func(msg string) error {
		now := time.Now()
		conn.SetReadDeadline(now.Add(c.timeouts.ReadWait())) // nolint
		return nil
	})

	for {
		conn.SetReadDeadline(time.Now().Add(c.timeouts.ReadWait())) // nolint
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			if c.closer.IsClosed() {
				// Connection closed locally, no need to reconnect.
				break
			}

			if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseNoStatusReceived) {
				c.logger.Printf("Error reading from %s for %s: %s", c.URL(), c.session.PublicId(), err)
			}

			c.scheduleReconnect()
			break
		}

		if msgType != websocket.TextMessage {
			continue
		}

		if c.closer.IsClosed() {
			// Connection closed locally, ignore remaining messages (e.g. the
			// "bye" response from the remote server) as they must not be
			// forwarded to the session. Continue reading until the remote server
			// closes the connection.
			continue
		}

		var msg api.ServerMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			c.logger.Printf("Error unmarshalling %s from %s: %s", string(data), c.URL(), err)
			continue
		}

		if err := msg.CheckValid(); err != nil {
			c.logger.Printf("Invalid message %s from %s: %s", string(data), c.URL(), err)
			continue
		}

		if c.hello.Load() == nil {
			switch msg.Type {
			case "welcome":
				c.processWelcome(&msg)
			default:
				c.processHello(&msg)
			}
			continue
		}

		c.processMessage(&msg)
	}
}

func (c *FederationClient) sendPing() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return
	}

	now := time.Now().UnixNano()
	msg := strconv.FormatInt(now, 10)
	c.conn.SetWriteDeadline(time.Now().Add(c.timeouts.WriteTimeout)) // nolint
	if err := c.conn.WriteMessage(websocket.PingMessage, []byte(msg)); err != nil {
		c.logger.Printf("Could not send ping to federated client %s for %s: %v", c.URL(), c.session.PublicId(), err)
		c.scheduleReconnectLocked()
	}
}

func (c *FederationClient) writePump() {
	ticker := time.NewTicker(c.timeouts.PingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			c.sendPing()
		case <-c.closer.C:
			return
		}
	}
}

func (c *FederationClient) closeWithError(err error) {
	wasClosed := c.closer.IsClosed()
	c.Close()
	if wasClosed || c.session.GetFederationClient() != c {
		// The session is no longer using the client (e.g. it switched to another
		// room), so the error doesn't belong to any current request.
		c.logger.Printf("Federation client %s for %s failed after it was closed / replaced: %s", c.URL(), c.session.PublicId(), err)
		return
	}

	e, ok := internal.AsErrorType[*api.Error](err)
	if !ok {
		e = api.NewError("federation_error", err.Error())
	}

	var id string
	if message := c.message.Swap(nil); message != nil {
		id = message.Id
	}

	c.session.SendMessage(&api.ServerMessage{
		Id:    id,
		Type:  "error",
		Error: e,
	})
}

// +checklocks:c.helloMu
func (c *FederationClient) sendHelloLocked(auth *api.FederationAuthParams) error {
	c.helloMsgId = internal.RandomString(8)

	authData, err := json.Marshal(auth)
	if err != nil {
		return fmt.Errorf("Error marshalling hello auth message %+v for %s: %s", auth, c.session.PublicId(), err)
	}

	c.helloAuth = auth
	msg := &api.ClientMessage{
		Id:   c.helloMsgId,
		Type: "hello",
		Hello: &api.HelloClientMessage{
			Version:  api.HelloVersionV2,
			Features: c.session.GetFeatures(),
		},
	}
	c.mu.Lock()
	resumeId := c.resumeId
	c.mu.Unlock()
	if resumeId != "" {
		msg.Hello.ResumeId = resumeId
	} else {
		msg.Hello.Auth = &api.HelloClientMessageAuth{
			Type:   api.HelloClientTypeFederation,
			Url:    c.federation.Load().NextcloudUrl,
			Params: authData,
		}
	}
	return c.SendMessage(msg)
}

func (c *FederationClient) processWelcome(msg *api.ServerMessage) {
	if !msg.Welcome.HasFeature(api.ServerFeatureFederation) {
		c.closeWithError(ErrFederationNotSupported)
		return
	}

	c.helloMu.Lock()
	defer c.helloMu.Unlock()

	if c.helloMsgId != "" {
		// Only one "hello" is sent per connection, ignore additional "welcome"
		// messages so remote servers can't trigger "hello" loops.
		c.logger.Printf("Ignore welcome from %s for %s while hello is pending", c.URL(), c.session.PublicId())
		return
	}

	federationParams := &api.FederationAuthParams{
		Token: c.federation.Load().Token,
	}
	if err := c.sendHelloLocked(federationParams); err != nil {
		c.logger.Printf("Error sending hello message to %s for %s: %s", c.URL(), c.session.PublicId(), err)
		c.closeWithError(err)
	}
}

// resetResumeId clears the resume id and the pending messages. Returns "false"
// if no remote session was being resumed.
func (c *FederationClient) resetResumeId() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.resumeId == "" {
		return false
	}

	c.resumeId = ""
	c.pendingMessages = nil
	c.pendingMessagesSize = 0
	return true
}

func (c *FederationClient) processHello(msg *api.ServerMessage) {
	c.helloMu.Lock()
	defer c.helloMu.Unlock()

	if c.helloMsgId == "" || msg.Id != c.helloMsgId {
		// Don't send another "hello" so remote servers can't trigger loops.
		c.logger.Printf("Ignore hello response %+v from %s for unknown request, expected %s", msg, c.URL(), c.helloMsgId)
		return
	} else if msg.Type != "hello" && msg.Type != "error" {
		c.logger.Printf("Ignore unknown hello response from federated client for %s to %s: %+v", c.session.PublicId(), c.URL(), msg)
		return
	}

	c.helloMsgId = ""
	if msg.Type == "error" {
		if msg.Error.Code == "no_such_session" {
			if c.resetResumeId() {
				// Resume failed (e.g. remote has restarted), try to connect new session
				// which may fail if the auth token has expired in the meantime. This
				// happens at most once per connection as the new "hello" doesn't
				// resume a session.
				if err := c.sendHelloLocked(c.helloAuth); err != nil {
					c.closeWithError(err)
				}
				return
			}
		}

		c.logger.Printf("Received hello error from federated client for %s to %s: %+v", c.session.PublicId(), c.URL(), msg)
		c.closeWithError(msg.Error)
		return
	}

	c.hello.Store(msg.Hello)
	c.mu.Lock()
	c.established = time.Now()
	newSession := c.resumeId == ""
	if newSession {
		c.resumeId = msg.Hello.ResumeId
	}
	c.mu.Unlock()
	if newSession {
		if c.reconnecting.Load() {
			// Reset any information on previously received "join" events. The
			// session might have switched to another room or left the room in the
			// meantime.
			if c.closer.IsClosed() || !c.session.resetFederationClient(c) {
				c.closeReplaced()
				return
			}

			c.session.SendMessage(&api.ServerMessage{
				Type: "event",
				Event: &api.EventServerMessage{
					Target:  "room",
					Type:    "federation_resumed",
					Resumed: new(false),
				},
			})
		}

		if err := c.joinRoom(); err != nil {
			c.closeWithError(err)
		}
	} else {
		if c.session.GetFederationClient() == c {
			// Pending requests are sent even if the session left the room, e.g. a
			// request to leave the room.
			c.session.SendMessage(&api.ServerMessage{
				Type: "event",
				Event: &api.EventServerMessage{
					Target:  "room",
					Type:    "federation_resumed",
					Resumed: new(true),
				},
			})
		}

		c.mu.Lock()
		defer c.mu.Unlock()
		if count := len(c.pendingMessages); count > 0 {
			messages := c.pendingMessages
			c.pendingMessages = nil
			c.pendingMessagesSize = 0

			c.logger.Printf("Sending %d pending messages to %s for %s", count, c.URL(), c.session.PublicId())

			for _, msg := range messages {
				if err := c.sendMessageLocked(msg); err != nil {
					c.logger.Printf("Error sending pending message %+v on federation connection to %s: %s", msg, c.URL(), err)
					break
				}
			}
		}
	}
}

// closeReplaced closes a client that is no longer used by the session after it
// reconnected with a new remote session.
func (c *FederationClient) closeReplaced() {
	c.logger.Printf("Federation client %s for %s was replaced while reconnecting", c.URL(), c.session.PublicId())
	c.Close()

	// A request to leave the room was not sent to the previous remote session,
	// so no response will be received from the remote server.
	if message := c.leaveMessage.Swap(nil); message != nil {
		c.session.notifyFederationLeft(message)
	}
}

func (c *FederationClient) joinRoom() error {
	message := c.message.Load()
	if message == nil {
		// Should not happen as the connection has been closed with an error already.
		return ErrNotConnected
	}

	room := message.Room
	remoteRoomId := getRemoteRoomId(message)

	return c.SendMessage(&api.ClientMessage{
		Id:   message.Id,
		Type: "room",
		Room: &api.RoomClientMessage{
			RoomId:    remoteRoomId,
			SessionId: room.SessionId,
		},
	})
}

func (c *FederationClient) updateActor(u api.UserData, actorIdKey, actorTypeKey string, localCloudUrl string, remoteCloudUrl string) (changed bool) {
	if actorType, found := api.GetStringMapEntry[string](u, actorTypeKey); found {
		if actorId, found := api.GetStringMapEntry[string](u, actorIdKey); found {
			switch actorType {
			case api.ActorTypeFederatedUsers:
				if strings.HasSuffix(actorId, localCloudUrl) {
					u[actorIdKey] = actorId[:len(actorId)-len(localCloudUrl)]
					u[actorTypeKey] = api.ActorTypeUsers
					changed = true
				}
			case api.ActorTypeUsers:
				u[actorIdKey] = actorId + remoteCloudUrl
				u[actorTypeKey] = api.ActorTypeFederatedUsers
				changed = true
			}
		}
	}
	return
}

func (c *FederationClient) updateComment(comment api.StringMap, localCloudUrl string, remoteCloudUrl string) bool {
	changed := c.updateActor(comment, "actorId", "actorType", localCloudUrl, remoteCloudUrl)
	if c.updateActor(comment, "lastEditActorId", "lastEditActorType", localCloudUrl, remoteCloudUrl) {
		changed = true
	}

	if token, found := api.GetStringMapString[string](comment, "token"); found && c.changeRoomId.Load() && token == c.RemoteRoomId() {
		comment["token"] = c.RoomId()
		changed = true
	}

	if params, found := api.GetStringMapEntry[map[string]any](comment, "messageParameters"); found {
		localUrl := getCloudUrlWithoutPath(c.session.BackendUrl())
		remoteUrl := getCloudUrlWithoutPath(c.federation.Load().NextcloudUrl)
		for key, paramOb := range params {
			if !strings.HasPrefix(key, "mention-") {
				// Only need to process mentions.
				continue
			}

			param, ok := api.ConvertStringMap(paramOb)
			if !ok {
				continue
			}

			if ptype, found := api.GetStringMapString[string](param, "type"); found {
				switch ptype {
				case "user":
					if server, found := api.GetStringMapString[string](param, "server"); found && server == localUrl {
						delete(param, "server")
						params[key] = param
						changed = true
						continue
					}

					if _, found := api.GetStringMapString[string](param, "mention-id"); !found {
						param["mention-id"] = param["id"]
						param["server"] = remoteUrl
						params[key] = param
						changed = true
						continue
					}
				case "call":
					roomId := c.RoomId()
					remoteRoomId := c.RemoteRoomId()
					// TODO: Should we also rewrite the room avatar url in "icon-url"?
					if c.changeRoomId.Load() && param["id"] == remoteRoomId {
						param["id"] = roomId
					}
				}
			}
		}
	}
	return changed
}

func (c *FederationClient) updateEventUsers(users api.UserDataList, localSessionId api.PublicSessionId, remoteSessionId api.PublicSessionId) {
	localCloudUrl := "@" + getCloudUrl(c.session.BackendUrl())
	remoteCloudUrl := "@" + getCloudUrl(c.federation.Load().NextcloudUrl)
	checkSessionId := true
	for _, u := range users {
		c.updateActor(u, "actorId", "actorType", localCloudUrl, remoteCloudUrl)

		if checkSessionId {
			key := "sessionId"
			sid, found := api.GetStringMapString[api.PublicSessionId](u, key)
			if !found {
				key := "sessionid"
				sid, found = api.GetStringMapString[api.PublicSessionId](u, key)
			}
			if found && sid == remoteSessionId {
				u[key] = localSessionId
				checkSessionId = false
			}
		}
	}
}

func (c *FederationClient) updateSessionRecipient(recipient *api.MessageClientMessageRecipient, localSessionId api.PublicSessionId, remoteSessionId api.PublicSessionId) {
	if recipient != nil && recipient.Type == api.RecipientTypeSession && remoteSessionId != "" && recipient.SessionId == remoteSessionId {
		recipient.SessionId = localSessionId
	}
}

func (c *FederationClient) updateSessionSender(sender *api.MessageServerMessageSender, localSessionId api.PublicSessionId, remoteSessionId api.PublicSessionId) {
	if sender != nil && sender.Type == api.RecipientTypeSession && remoteSessionId != "" && sender.SessionId == remoteSessionId {
		sender.SessionId = localSessionId
	}
}

func (c *FederationClient) processMessage(msg *api.ServerMessage) {
	localSessionId := c.session.PublicId()
	var remoteSessionId api.PublicSessionId
	if hello := c.hello.Load(); hello != nil {
		remoteSessionId = hello.SessionId
	}

	remoteRoomId := c.RemoteRoomId()
	roomId := c.RoomId()

	var doClose bool
	var leaveRoom bool
	switch msg.Type {
	case "control":
		c.updateSessionRecipient(msg.Control.Recipient, localSessionId, remoteSessionId)
		c.updateSessionSender(msg.Control.Sender, localSessionId, remoteSessionId)
		// Special handling for "forceMute" event.
		if len(msg.Control.Data) > 0 && msg.Control.Data[0] == '{' {
			var data api.StringMap
			if err := json.Unmarshal(msg.Control.Data, &data); err == nil {
				if action, found := data["action"]; found && action == "forceMute" {
					if peerId, found := api.GetStringMapString[api.PublicSessionId](data, "peerId"); found && peerId == remoteSessionId {
						data["peerId"] = localSessionId
						if d, err := json.Marshal(data); err == nil {
							msg.Control.Data = d
						}
					}
				}
			}
		}
	case "event":
		switch msg.Event.Target {
		case "participants":
			switch msg.Event.Type {
			case "update":
				if c.changeRoomId.Load() && msg.Event.Update.RoomId == remoteRoomId {
					msg.Event.Update.RoomId = roomId
				}
				if remoteSessionId != "" {
					c.updateEventUsers(msg.Event.Update.Changed, localSessionId, remoteSessionId)
					c.updateEventUsers(msg.Event.Update.Users, localSessionId, remoteSessionId)
				}
			case "flags":
				if c.changeRoomId.Load() && msg.Event.Flags.RoomId == remoteRoomId {
					msg.Event.Flags.RoomId = roomId
				}
				if remoteSessionId != "" && msg.Event.Flags.SessionId == remoteSessionId {
					msg.Event.Flags.SessionId = localSessionId
				}
			case "message":
				if c.changeRoomId.Load() && msg.Event.Message.RoomId == remoteRoomId {
					msg.Event.Message.RoomId = roomId
				}
			}
		case "room":
			switch msg.Event.Type {
			case "join":
				if remoteSessionId != "" {
					for idx, j := range msg.Event.Join {
						if j.SessionId == remoteSessionId {
							j.SessionId = localSessionId
							msg.Event.Join[idx] = j
							break
						}
					}
				}
			case "leave":
				if remoteSessionId != "" {
					for idx, j := range msg.Event.Leave {
						if j == remoteSessionId {
							msg.Event.Leave[idx] = localSessionId
							if c.leaveMessage.Swap(nil) != nil {
								doClose = true
							}
							break
						}
					}
				}
			case "message":
				if c.changeRoomId.Load() && msg.Event.Message.RoomId == remoteRoomId {
					msg.Event.Message.RoomId = roomId
				}
				if msg.Event.Type == "message" && msg.Event.Message != nil {
					if data, err := msg.Event.Message.GetData(); err == nil && data != nil {
						if data.Type == "chat" && data.Chat != nil && len(data.Chat.Comment) > 0 {
							var comment api.StringMap
							if err := json.Unmarshal(data.Chat.Comment, &comment); err == nil {
								localCloudUrl := "@" + getCloudUrl(c.session.BackendUrl())
								remoteCloudUrl := "@" + getCloudUrl(c.federation.Load().NextcloudUrl)
								changed := c.updateComment(comment, localCloudUrl, remoteCloudUrl)
								if parent, found := comment.GetStringMap("parent"); found {
									if c.updateComment(parent, localCloudUrl, remoteCloudUrl) {
										comment["parent"] = parent
										changed = true
									}
								}
								if changed {
									if encoded, err := json.Marshal(comment); err == nil {
										data.Chat.Comment = encoded
										if encoded, err = json.Marshal(data); err == nil {
											msg.Event.Message.Data = encoded
										}
									}
								}
							}
						}
					}
				}
			}
		case "roomlist":
			switch msg.Event.Type {
			case "invite":
				if c.changeRoomId.Load() && msg.Event.Invite.RoomId == remoteRoomId {
					msg.Event.Invite.RoomId = roomId
				}
			case "disinvite":
				if msg.Event.Disinvite.RoomId == remoteRoomId {
					// The session is no longer allowed in the remote room (or it was
					// deleted), so the remote server closes the connection. Close the
					// client so it doesn't try to reconnect to the room. If the session
					// is switching to another room on the same server, the client is
					// kept and joins the new room after reconnecting.
					if pending := c.pendingJoin.Load(); pending == nil || getRemoteRoomId(pending.message) == remoteRoomId {
						doClose = true
						leaveRoom = true
					}
					if c.changeRoomId.Load() {
						msg.Event.Disinvite.RoomId = roomId
					}
				}
			case "update":
				if c.changeRoomId.Load() && msg.Event.Update.RoomId == remoteRoomId {
					msg.Event.Update.RoomId = roomId
				}
			}
		}
	case "error":
		if pending := c.pendingJoin.Load(); pending != nil && (pending.id == "" || msg.Id == pending.id) {
			switch {
			case msg.Error.Code == "already_joined":
				// The remote session is already in the requested room.
				if c.pendingJoin.CompareAndSwap(pending, nil) {
					roomId, remoteRoomId = c.setJoinedRoom(pending.message)
				}
			case pending.id != "":
				// The join of the other room failed, the remote session is still in
				// the previous room.
				c.failPendingJoin(pending)
			default:
				// Can't check if the error belongs to the join request. Only forget
				// it, so a "disinvite" for the previous room closes the client.
				c.pendingJoin.CompareAndSwap(pending, nil)
			}
		}
		if c.changeRoomId.Load() && msg.Error.Code == "already_joined" {
			if len(msg.Error.Details) > 0 {
				var details api.RoomErrorDetails
				if err := json.Unmarshal(msg.Error.Details, &details); err == nil && details.Room != nil {
					if details.Room.RoomId == remoteRoomId {
						details.Room.RoomId = roomId
						if data, err := json.Marshal(details); err == nil {
							msg.Error.Details = data
						}
					}
				}
			}
		}
	case "room":
		if pending := c.pendingJoin.Load(); pending != nil {
			if (pending.id != "" && msg.Id == pending.id) || (pending.id == "" && msg.Room.RoomId == getRemoteRoomId(pending.message)) {
				c.pendingJoin.CompareAndSwap(pending, nil)
			}
		}
		if message := c.message.Load(); message != nil {
			if msg.Id != "" && message.Id == msg.Id {
				// Got response to initial join request, clear id so future join
				// requests will not be mapped to any client callbacks.
				message.Id = ""
				c.message.Store(message)
			}

			roomId, remoteRoomId = c.setJoinedRoom(message)
		}

		// Swap to prevent the leave timeout from also answering the request.
		if msg.Room.RoomId == "" && c.leaveMessage.Swap(nil) != nil {
			doClose = true
			if !c.session.isWithoutRoom() {
				// The session joined another room after it left the room (e.g. if the
				// request to leave was sent after the connection was interrupted), so
				// the response is outdated.
				c.logger.Printf("Session %s joined another room, not forwarding outdated leave response %+v", c.session.PublicId(), msg)
				c.Close()
				return
			}
		} else if c.changeRoomId.Load() && msg.Room.RoomId == remoteRoomId {
			msg.Room.RoomId = roomId
		}
	case "message":
		c.updateSessionRecipient(msg.Message.Recipient, localSessionId, remoteSessionId)
		c.updateSessionSender(msg.Message.Sender, localSessionId, remoteSessionId)
		if remoteSessionId != "" && len(msg.Message.Data) > 0 {
			var ao api.AnswerOfferMessage
			if json.Unmarshal(msg.Message.Data, &ao) == nil && (ao.Type == "offer" || ao.Type == "answer") {
				changed := false
				if ao.From == remoteSessionId {
					ao.From = localSessionId
					changed = true
				}
				if ao.To == remoteSessionId {
					ao.To = localSessionId
					changed = true
				}

				if changed {
					if data, err := json.Marshal(ao); err == nil {
						msg.Message.Data = data
					}
				}
			}
		}
	case "transient":
		if remoteSessionId != "" && msg.TransientData != nil && msg.TransientData.Key == api.TransientSessionDataPrefix+string(remoteSessionId) {
			msg.TransientData.Key = api.TransientSessionDataPrefix + string(localSessionId)
		}
	}
	// Detach the client from the session before forwarding the message and
	// closing the client, so new requests of the session don't use the closed
	// client.
	left := leaveRoom && c.session.leaveFederation(c)
	c.session.SendMessage(msg)
	if left {
		// Same as for local rooms, notify the session that it is no longer in
		// the room.
		c.session.notifyFederationLeft(nil)
	}
	if doClose {
		c.Close()
	}
}

func (c *FederationClient) ProxyMessage(message *api.ClientMessage) error {
	switch message.Type {
	case "message":
		if hello := c.hello.Load(); hello != nil {
			c.updateSessionRecipient(&message.Message.Recipient, hello.SessionId, c.session.PublicId())
		}
	case "transient":
		if hello := c.hello.Load(); hello != nil {
			if message.TransientData != nil && message.TransientData.Key == api.TransientSessionDataPrefix+string(c.session.PublicId()) {
				message.TransientData.Key = api.TransientSessionDataPrefix + string(hello.SessionId)
			}
		}
	}

	return c.SendMessage(message)
}

func (c *FederationClient) SendMessage(message *api.ClientMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closer.IsClosed() {
		// Messages to closed clients would be deferred and never be sent.
		return ErrNotConnected
	}

	return c.sendMessageLocked(message)
}

// +checklocks:c.mu
func (c *FederationClient) deferMessage(message *api.ClientMessage) {
	if c.resumeId == "" || message.Type == "hello" {
		// A new hello request is sent after reconnecting.
		return
	}

	size := estimateClientMessageSize(message)
	if len(c.pendingMessages) >= maxPendingMessagesCount || c.pendingMessagesSize+size > maxPendingMessagesSize {
		c.logger.Printf("Session %s has too many pending federated messages (%d with %d bytes) for %s", c.session.PublicId(), len(c.pendingMessages), c.pendingMessagesSize, c.URL())
		// Messages can't be dropped as this would break the state of the
		// remote session, so the federation connection is closed.
		c.pendingMessages = nil
		c.pendingMessagesSize = 0
		// Called while locks are held, so close asynchronously.
		go c.closeWithError(ErrFederationTooManyPendingMessages)
		return
	}

	c.pendingMessagesSize += size
	c.pendingMessages = append(c.pendingMessages, message)
	if len(c.pendingMessages) >= warnPendingMessagesCount {
		c.logger.Printf("Session %s has %d pending federated messages", c.session.PublicId(), len(c.pendingMessages))
	}
}

// +checklocks:c.mu
func (c *FederationClient) sendMessageLocked(message *api.ClientMessage) error {
	if c.conn == nil {
		// Messages are sent after the session was resumed. If a new session is
		// created instead, they are dropped and the join request is sent after
		// the hello response has been received.
		c.deferMessage(message)
		return nil
	}

	c.conn.SetWriteDeadline(time.Now().Add(c.timeouts.WriteTimeout)) // nolint
	writer, err := c.conn.NextWriter(websocket.TextMessage)
	if err == nil {
		if m, ok := (any(message)).(easyjson.Marshaler); ok {
			_, err = easyjson.MarshalToWriter(m, writer)
		} else {
			err = json.NewEncoder(writer).Encode(message)
		}
	}
	if err == nil {
		err = writer.Close()
	}
	if err != nil {
		if err == websocket.ErrCloseSent {
			// Already sent a "close", won't be able to send anything else.
			return err
		}

		c.logger.Printf("Could not send message %+v for %s to federated client %s: %v", message, c.session.PublicId(), c.URL(), err)
		c.deferMessage(message)
		c.scheduleReconnectLocked()
	}

	return nil
}
