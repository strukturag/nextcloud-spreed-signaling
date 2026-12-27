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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/sdp/v3"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/async/events"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/internal"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/log"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/nats"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/session"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/talk"
)

var (
	// Warn if a session has 32 or more pending messages.
	warnPendingMessagesCount = 32

	// Maximum number of messages that are buffered for a session (e.g. while
	// the client is disconnected). The session is closed if more messages
	// would have to be buffered.
	maxPendingMessagesCount = 4096
	// Maximum total (estimated) size of messages that are buffered for a
	// session. The session is closed if more data would have to be buffered.
	maxPendingMessagesSize = 16 * 1024 * 1024

	// The "/api/v1/signaling/" URL will be changed to use "v3" as the "signaling-v3"
	// feature is returned by the capabilities endpoint.
	PathToOcsSignalingBackend = "ocs/v2.php/apps/spreed/api/v1/signaling/backend"

	// errRoomRequestSuperseded is the cancel cause of a pending room request
	// that was replaced by a newer room request of the same session.
	errRoomRequestSuperseded = errors.New("room request superseded")

	// ErrNotInRoom is returned if a session tries to publish media while not
	// being joined to a room.
	ErrNotInRoom = errors.New("not in a room")

	// ErrMediaReleased is returned if the publishers / subscribers of a session
	// were released (e.g. because it left the call) while a new one was created.
	ErrMediaReleased = errors.New("media of session released") // +checklocksignore: Global readonly variable.
)

const (
	// maxTrackedSessionsSize is the (approximate) maximum memory a session may
	// use to track other sessions for filtering duplicate / outdated events.
	// This limits the memory a (remote federated) server could make a session
	// use by sending events for random session ids.
	maxTrackedSessionsSize = 2 * 1024 * 1024
	// trackedSessionEntryOverhead is the approximate overhead of a map entry
	// that tracks another session.
	trackedSessionEntryOverhead = 64
	// membershipTimeMaxAge is the age after which membership times of other
	// sessions may be removed if too many sessions are tracked. Outdated events
	// are only expected for a short time after a session joined / left.
	membershipTimeMaxAge = 5 * time.Minute
	// membershipTimesPruneInterval is the minimum interval between pruning
	// old membership times.
	membershipTimesPruneInterval = 10 * time.Second
)

type pendingRoomRequest struct {
	cancel context.CancelCauseFunc
	join   roomJoin
}

// roomJoin identifies a request to join a room. It is empty for requests that
// leave a room or join a federated room.
type roomJoin struct {
	roomId        string
	roomSessionId api.RoomSessionId
}

// ResponseHandlerFunc will return "true" has been fully processed.
type ResponseHandlerFunc func(message *api.ClientMessage) bool

type ClientSession struct {
	sessionWithRoom

	logger    log.Logger
	hub       *Hub
	events    events.AsyncEvents
	privateId api.PrivateSessionId
	publicId  api.PublicSessionId
	data      *session.SessionIdData
	ctx       context.Context
	closeFunc context.CancelFunc

	clientType api.ClientType
	features   []string
	userId     string
	userData   json.RawMessage

	parseUserData func() (api.StringMap, error)

	inCall internal.Flags
	// +checklocks:mu
	supportsPermissions bool
	// +checklocks:mu
	permissions map[api.Permission]bool

	backend          *talk.Backend
	backendUrl       string
	parsedBackendUrl *url.URL

	mu         sync.Mutex
	asyncQueue *events.AsyncQueue

	// +checklocks:mu
	client       ClientWithSession
	roomJoinTime atomic.Int64
	federation   atomic.Pointer[FederationClient]

	roomSessionIdLock sync.RWMutex
	// +checklocks:roomSessionIdLock
	roomSessionId api.RoomSessionId

	// Uses "mu" as locker, can be signaled without holding the lock.
	publishersCond sync.Cond // +checklocksignore

	// +checklocks:mu
	publishers map[sfu.StreamType]sfu.Publisher
	// Stream types for which a publisher is currently being created.
	// +checklocks:mu
	creatingPublishers map[sfu.StreamType]bool
	// +checklocks:mu
	subscribers map[sfu.StreamId]sfu.Subscriber
	// Incremented whenever the publishers / subscribers are released.
	// +checklocks:mu
	sfuGeneration uint64

	// +checklocks:mu
	pendingClientMessages []*api.ServerMessage
	// Estimated total size of the pending client messages.
	// +checklocks:mu
	pendingClientMessagesSize int
	// Set if the session is being closed because too many messages are pending.
	overloaded atomic.Bool
	// +checklocks:mu
	hasPendingChat bool
	// +checklocks:mu
	hasPendingParticipantsUpdate bool

	// +checklocks:mu
	virtualSessions map[*VirtualSession]bool

	// Messages are held back while joining a room, so the response to the join
	// request is sent before any events of the room.
	// +checklocks:mu
	holdMessages bool
	// +checklocks:mu
	heldMessages []heldMessage
	// Estimated total size of the held messages.
	// +checklocks:mu
	heldMessagesSize int
	// Subject of events of the room that is being joined.
	// +checklocks:mu
	heldRoomSubject string

	filterDuplicateLock sync.Mutex
	// +checklocks:filterDuplicateLock
	seenJoinedEvents map[api.PublicSessionId]bool
	// +checklocks:filterDuplicateLock
	seenFlags map[api.PublicSessionId]uint32
	// Send time of the last "join" / "leave" event of other sessions. All these
	// events of a session are published by the server the session is connected
	// to, so their send times can be compared to detect outdated events.
	// +checklocks:filterDuplicateLock
	membershipTimes map[api.PublicSessionId]time.Time
	// Approximate memory used by the entries of "seenJoinedEvents", "seenFlags"
	// and "membershipTimes".
	// +checklocks:filterDuplicateLock
	trackedSessionsSize int
	// Set if events of other sessions could not be tracked because too many
	// sessions were tracked already.
	// +checklocks:filterDuplicateLock
	trackedSessionsOverflow bool
	// +checklocks:filterDuplicateLock
	lastMembershipTimesPrune time.Time
	// Set while it is not known if the session is in the call of its room.
	// +checklocks:filterDuplicateLock
	waitingForInCallState bool
	// Set if an update of the participants was skipped while waiting.
	// +checklocks:filterDuplicateLock
	skippedParticipantsUpdate bool
	// Participants that left the call according to the skipped updates.
	// +checklocks:filterDuplicateLock
	skippedLeftParticipants api.UserDataMap

	responseHandlersLock sync.Mutex
	// +checklocks:responseHandlersLock
	responseHandlers map[string]ResponseHandlerFunc

	// roomJoinLock serializes applying the result of room requests.
	roomJoinLock sync.Mutex

	pendingRoomRequest atomic.Pointer[pendingRoomRequest]
}

func NewClientSession(hub *Hub, privateId api.PrivateSessionId, publicId api.PublicSessionId, data *session.SessionIdData, backend *talk.Backend, hello *api.HelloClientMessage, auth *talk.BackendClientAuthResponse) (*ClientSession, error) {
	ctx := log.NewLoggerContext(context.Background(), hub.logger)
	ctx, closeFunc := context.WithCancel(ctx)
	s := &ClientSession{
		logger:    hub.logger,
		hub:       hub,
		events:    hub.events,
		privateId: privateId,
		publicId:  publicId,
		data:      data,
		ctx:       ctx,
		closeFunc: closeFunc,

		clientType:    hello.Auth.Type,
		features:      hello.Features,
		userId:        auth.UserId,
		userData:      auth.User,
		parseUserData: parseUserData(auth.User),

		backend:    backend,
		asyncQueue: events.NewAsyncQueue(hub.logger, "session "+string(publicId)),
	}
	s.publishersCond.L = &s.mu
	s.asyncQueue.SetOverflowHandler(s.closeOverloaded)
	if s.clientType == api.HelloClientTypeInternal {
		s.backendUrl = hello.Auth.InternalParams.Backend
		s.parsedBackendUrl = hello.Auth.InternalParams.ParsedBackend
		if !s.HasFeature(api.ClientFeatureInternalInCall) {
			s.SetInCall(FlagInCall | FlagWithAudio)
		}
	} else {
		s.backendUrl = hello.Auth.Url
		s.parsedBackendUrl = hello.Auth.ParsedUrl
	}

	if err := s.SubscribeEvents(); err != nil {
		return nil, err
	}
	go s.run()
	return s, nil
}

func (s *ClientSession) Context() context.Context {
	return s.ctx
}

func (s *ClientSession) PrivateId() api.PrivateSessionId {
	return s.privateId
}

func (s *ClientSession) PublicId() api.PublicSessionId {
	return s.publicId
}

func (s *ClientSession) RoomSessionId() api.RoomSessionId {
	s.roomSessionIdLock.RLock()
	defer s.roomSessionIdLock.RUnlock()
	return s.roomSessionId
}

func (s *ClientSession) Data() *session.SessionIdData {
	return s.data
}

func (s *ClientSession) ClientType() api.ClientType {
	return s.clientType
}

// GetInCall is only used for internal clients.
func (s *ClientSession) GetInCall() int {
	return int(s.inCall.Get())
}

func (s *ClientSession) SetInCall(inCall int) bool {
	if inCall < 0 {
		inCall = 0
	}

	return s.inCall.Set(uint32(inCall))
}

func (s *ClientSession) GetFeatures() []string {
	return s.features
}

func (s *ClientSession) HasFeature(feature string) bool {
	return slices.Contains(s.features, feature)
}

// HasPermission checks if the session has the passed permissions.
func (s *ClientSession) HasPermission(permission api.Permission) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.hasPermissionLocked(permission)
}

func (s *ClientSession) GetPermissions() []api.Permission {
	s.mu.Lock()
	defer s.mu.Unlock()

	result := make([]api.Permission, len(s.permissions))
	for p, ok := range s.permissions {
		if ok {
			result = append(result, p)
		}
	}
	return result
}

// HasAnyPermission checks if the session has one of the passed permissions.
func (s *ClientSession) HasAnyPermission(permission ...api.Permission) bool {
	if len(permission) == 0 {
		return false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.hasAnyPermissionLocked(permission...)
}

// +checklocks:s.mu
// +checklocksignore: See https://github.com/google/gvisor/issues/15728
func (s *ClientSession) hasAnyPermissionLocked(permission ...api.Permission) bool {
	if len(permission) == 0 {
		return false
	}

	return slices.ContainsFunc(permission, s.hasPermissionLocked)
}

// +checklocks:s.mu
func (s *ClientSession) hasPermissionLocked(permission api.Permission) bool {
	if !s.supportsPermissions {
		// Old-style session that doesn't receive permissions from Nextcloud.
		if result, found := api.DefaultPermissionOverrides[permission]; found {
			return result
		}
		return true
	}

	if val, found := s.permissions[permission]; found {
		return val
	}
	return false
}

func (s *ClientSession) SetPermissions(permissions []api.Permission) {
	var p map[api.Permission]bool
	for _, permission := range permissions {
		if p == nil {
			p = make(map[api.Permission]bool)
		}
		p[permission] = true
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.supportsPermissions && maps.Equal(s.permissions, p) {
		return
	}

	s.permissions = p
	s.supportsPermissions = true
	s.logger.Printf("Permissions of session %s changed: %s", s.PublicId(), permissions)
}

func (s *ClientSession) Backend() *talk.Backend {
	return s.backend
}

func (s *ClientSession) BackendUrl() string {
	return s.backendUrl
}

func (s *ClientSession) ParsedBackendUrl() *url.URL {
	return s.parsedBackendUrl
}

func (s *ClientSession) ParsedBackendOcsUrl() *url.URL {
	return s.parsedBackendUrl.JoinPath(PathToOcsSignalingBackend)
}

func (s *ClientSession) AuthUserId() string {
	return s.userId
}

func (s *ClientSession) UserId() string {
	userId := s.userId
	if userId == "" {
		if room := s.GetRoom(); room != nil {
			if data := room.GetRoomSessionData(s); data != nil {
				userId = data.UserId
			}
		}
	}
	return userId
}

func (s *ClientSession) UserData() json.RawMessage {
	return s.userData
}

func (s *ClientSession) ParsedUserData() (api.StringMap, error) {
	return s.parseUserData()
}

func (s *ClientSession) SetRoom(room *Room, joinTime time.Time) {
	s.sessionWithRoom.SetRoom(room, joinTime)
	s.onRoomSet(room != nil, joinTime)
}

func (s *ClientSession) onRoomSet(hasRoom bool, joinTime time.Time) {
	if hasRoom {
		s.roomJoinTime.Store(joinTime.UnixNano())
	} else {
		s.roomJoinTime.Store(0)
	}

	s.filterDuplicateLock.Lock()
	defer s.filterDuplicateLock.Unlock()
	s.seenJoinedEvents = nil
	s.seenFlags = nil
	s.membershipTimes = nil
	s.trackedSessionsSize = 0
	s.trackedSessionsOverflow = false
	s.lastMembershipTimesPrune = time.Time{}
	if !hasRoom {
		// Updates of federated rooms are held back by the remote server.
		s.waitingForInCallState = false
		s.skippedLeftParticipants = nil
	}
}

func (s *ClientSession) GetFederationClient() *FederationClient {
	return s.federation.Load()
}

// SetFederationClient sets the federation client of the session. Returns
// "false" if the session has been closed, the given client is closed then.
func (s *ClientSession) SetFederationClient(federation *FederationClient) bool {
	s.mu.Lock()
	if federation != nil && s.ctx.Err() != nil {
		s.mu.Unlock()
		federation.Close()
		return false
	}

	s.doLeaveRoom(true)
	s.onRoomSet(federation != nil, time.Now())
	prev := s.federation.Swap(federation)
	s.mu.Unlock()

	// The previous client must be closed without holding the session lock, as
	// the client might be sending a message to the session while holding its
	// own lock.
	if prev != nil && prev != federation {
		prev.Close()
	}

	if federation != nil && s.ctx.Err() != nil {
		// The session was closed concurrently. Closing cancels the context before
		// resetting the federation client, so either the session already closed
		// the client or it must be closed here.
		if s.federation.CompareAndSwap(federation, nil) {
			federation.Close()
		}
		return false
	}

	return true
}

// resetFederationClient resets the room state of the session if it is still
// connected through the given federation client. Returns "false" if the session
// is using another (or no) federation client.
func (s *ClientSession) resetFederationClient(federation *FederationClient) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.federation.Load() != federation {
		return false
	}

	s.doLeaveRoom(true)
	s.onRoomSet(true, time.Now())
	return true
}

// isWithoutRoom checks if the session is neither in a local nor in a
// federated room.
func (s *ClientSession) isWithoutRoom() bool {
	return s.GetFederationClient() == nil && s.GetRoom() == nil
}

// notifyFederationLeft notifies the session that it left the federated room
// (in reply to the given message), unless it joined another room in the
// meantime.
func (s *ClientSession) notifyFederationLeft(message *api.ClientMessage) {
	if !s.isWithoutRoom() {
		return
	}

	s.hub.removeFederatedSession(s)
	s.hub.sendRoom(s, message, nil)
}

// leaveFederation removes the federation client from the session if it is
// still the current one. Returns "true" if the session was connected through
// the federation client.
func (s *ClientSession) leaveFederation(federation *FederationClient) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.federation.CompareAndSwap(federation, nil) {
		return false
	}

	s.onRoomSet(false, time.Time{})
	return true
}

func (s *ClientSession) getRoomJoinTime() time.Time {
	t := s.roomJoinTime.Load()
	if t == 0 {
		return time.Time{}
	}

	return time.Unix(0, t)
}

// +checklocks:s.mu
func (s *ClientSession) releaseMcuObjects() {
	s.sfuGeneration++
	if len(s.publishers) > 0 {
		go func(publishers map[sfu.StreamType]sfu.Publisher) {
			ctx := context.Background()
			for _, publisher := range publishers {
				publisher.Close(ctx)
			}
		}(s.publishers)
		s.publishers = nil
	}
	if len(s.subscribers) > 0 {
		go func(subscribers map[sfu.StreamId]sfu.Subscriber) {
			ctx := context.Background()
			for _, subscriber := range subscribers {
				subscriber.Close(ctx)
			}
		}(s.subscribers)
		s.subscribers = nil
	}
}

func (s *ClientSession) AsyncEventReceived(msg *nats.Msg) {
	s.asyncQueue.Push(msg)
}

// QueueMessage sends a message from the goroutine processing the events of
// the session. It doesn't block, so a slow client only delays its own messages.
// If too many messages are queued, the message is dropped and the session gets
// closed.
func (s *ClientSession) QueueMessage(message *api.ServerMessage) {
	s.asyncQueue.ExecuteLimited(func() {
		s.SendMessage(message)
	}, estimateServerMessageSize(message))
}

// closeOverloaded closes the session because too many messages are pending for
// it, e.g. because the client is not reading fast enough or is disconnected.
// Messages can't be dropped as this would break the state of the client, so it
// has to reconnect with a new session.
func (s *ClientSession) closeOverloaded() {
	if !s.overloaded.CompareAndSwap(false, true) {
		return
	}

	s.logger.Printf("Closing session %s because too many messages are pending", s.PublicId())
	// May be called while locks are held, so close asynchronously.
	go s.hub.disconnectSessionWithReason(s, "too_many_pending_messages")
}

func (s *ClientSession) run() {
	s.asyncQueue.Run(s.ctx.Done(), s.processAsyncNatsMessage)
}

func (s *ClientSession) Close() {
	s.closeAndWait(true)
}

func (s *ClientSession) closeAndWait(wait bool) {
	s.closeFunc()
	s.hub.removeSession(s)

	if prev := s.federation.Swap(nil); prev != nil {
		prev.Close()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.userId != "" {
		if err := s.events.UnregisterUserListener(s.userId, s.backend, s); err != nil && !errors.Is(err, nats.ErrConnectionClosed) {
			s.logger.Printf("Error unsubscribing user listener for %s in session %s: %s", s.userId, s.publicId, err)
		}
	}
	if err := s.events.UnregisterSessionListener(s.publicId, s.backend, s); err != nil && !errors.Is(err, nats.ErrConnectionClosed) {
		s.logger.Printf("Error unsubscribing listener in session %s: %s", s.publicId, err)
	}
	go func(virtualSessions map[*VirtualSession]bool) {
		for session := range virtualSessions {
			session.Close()
		}
	}(s.virtualSessions)
	s.virtualSessions = nil
	s.releaseMcuObjects()
	s.clearClientLocked(nil)
	s.backend.RemoveSession(s)
}

func (s *ClientSession) SubscribeEvents() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.userId != "" {
		if err := s.events.RegisterUserListener(s.userId, s.backend, s); err != nil {
			return err
		}
	}

	return s.events.RegisterSessionListener(s.publicId, s.backend, s)
}

func (s *ClientSession) UpdateRoomSessionId(roomSessionId api.RoomSessionId) error {
	s.roomSessionIdLock.Lock()
	defer s.roomSessionIdLock.Unlock()

	if s.roomSessionId == roomSessionId {
		return nil
	}

	if err := s.hub.roomSessions.SetRoomSession(s, roomSessionId); err != nil {
		return err
	}

	if roomSessionId != "" {
		if room := s.GetRoom(); room != nil {
			s.logger.Printf("Session %s updated room session id to %s in room %s", s.PublicId(), roomSessionId, room.Id())
		} else if client := s.GetFederationClient(); client != nil {
			s.logger.Printf("Session %s updated room session id to %s in federated room %s", s.PublicId(), roomSessionId, client.RemoteRoomId())
		} else {
			s.logger.Printf("Session %s updated room session id to %s in unknown room", s.PublicId(), roomSessionId)
		}
	} else {
		if room := s.GetRoom(); room != nil {
			s.logger.Printf("Session %s cleared room session id in room %s", s.PublicId(), room.Id())
		} else if client := s.GetFederationClient(); client != nil {
			s.logger.Printf("Session %s cleared room session id in federated room %s", s.PublicId(), client.RemoteRoomId())
		} else {
			s.logger.Printf("Session %s cleared room session id in unknown room", s.PublicId())
		}
	}

	s.roomSessionId = roomSessionId
	return nil
}

func (s *ClientSession) SubscribeRoomEvents(roomid string, roomSessionId api.RoomSessionId) error {
	s.roomSessionIdLock.Lock()
	defer s.roomSessionIdLock.Unlock()

	if err := s.events.RegisterRoomListener(roomid, s.backend, s); err != nil {
		return err
	}

	if roomSessionId != "" {
		if err := s.hub.roomSessions.SetRoomSession(s, roomSessionId); err != nil {
			s.doUnsubscribeRoomEvents(true)
			return err
		}
	}
	s.logger.Printf("Session %s joined room %s with room session id %s", s.PublicId(), roomid, roomSessionId)
	s.roomSessionId = roomSessionId
	return nil
}

// LeaveCall releases the media of the session after it left the call in the
// given room. Nothing happens if the session moved to a different room or
// joined the call again in the meantime.
// The media is released from the goroutine processing the events of the
// session, so the caller is not blocked by a slow client.
func (s *ClientSession) LeaveCall(room *Room) {
	s.asyncQueue.Execute(func() {
		s.leaveCall(room)
	})
}

func (s *ClientSession) leaveCall(room *Room) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if current := s.GetRoom(); current == nil || current != room {
		return
	} else if room.IsSessionInCall(s) {
		return
	}

	s.logger.Printf("Session %s left call %s", s.PublicId(), room.Id())
	s.releaseMcuObjects()
}

// LeaveDeletedRoom sends the given message and leaves the deleted room from the
// goroutine processing the events of the session, so the caller is not blocked
// by a slow client. The session doesn't leave the room if it moved to a
// different room in the meantime.
func (s *ClientSession) LeaveDeletedRoom(room *Room, message *api.ServerMessage) {
	s.asyncQueue.Execute(func() {
		s.SendMessage(message)

		s.mu.Lock()
		if s.GetRoom() != room {
			s.mu.Unlock()
			return
		}

		s.doLeaveRoom(true)
		hasClient := s.client != nil
		s.mu.Unlock()

		if hasClient {
			s.SendMessage(s.hub.newRoomResponse(nil, nil))
		}
	})
}

func (s *ClientSession) LeaveRoom(notify bool) *Room {
	return s.LeaveRoomWithMessage(notify, nil)
}

func (s *ClientSession) LeaveRoomWithMessage(notify bool, message *api.ClientMessage) *Room {
	if prev := s.federation.Swap(nil); prev != nil {
		// Session was connected to a federation room.
		if message == nil {
			// The session itself is being torn down, so no reply from the
			// remote server will ever reach it. Close the federation client
			// immediately instead of relying on the remote to acknowledge
			// leaving the room, as that acknowledgement could be lost (e.g.
			// due to a connection hiccup) and leave the connection to the
			// remote server open indefinitely.
			prev.Close()
			return nil
		}

		if err := prev.Leave(message); err != nil {
			s.logger.Printf("Error leaving room for session %s on federation client %s: %s", s.PublicId(), prev.URL(), err)
			prev.Close()
			// No response will be received from the remote server.
			s.notifyFederationLeft(message)
		}
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.doLeaveRoom(notify)
}

// detachFromRoom stops receiving events of the current room and removes the
// session from it. It doesn't acquire the session lock, so it can't be blocked
// by a slow client. The session must still leave the room afterwards to
// release its remaining resources.
func (s *ClientSession) detachFromRoom() {
	room := s.GetRoom()
	if room == nil {
		return
	}

	if err := s.events.UnregisterRoomListener(room.Id(), s.Backend(), s); err != nil && !errors.Is(err, nats.ErrConnectionClosed) {
		s.logger.Printf("Error unsubscribing room listener for %s in session %s: %s", room.Id(), s.publicId, err)
	}
	room.RemoveSession(s)
}

// +checklocks:s.mu
func (s *ClientSession) doLeaveRoom(notify bool) *Room {
	room := s.GetRoom()
	if room == nil {
		return nil
	}

	s.doUnsubscribeRoomEvents(notify)
	s.SetRoom(nil, time.Time{})
	s.releaseMcuObjects()
	room.RemoveSession(s)
	return room
}

func (s *ClientSession) UnsubscribeRoomEvents() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.doUnsubscribeRoomEvents(true)
}

func (s *ClientSession) doUnsubscribeRoomEvents(notify bool) {
	room := s.GetRoom()
	if room != nil {
		if err := s.events.UnregisterRoomListener(room.Id(), s.Backend(), s); err != nil && !errors.Is(err, nats.ErrConnectionClosed) {
			s.logger.Printf("Error unsubscribing room listener for %s in session %s: %s", room.Id(), s.publicId, err)
		}
	}
	s.hub.roomSessions.DeleteRoomSession(s)

	s.roomSessionIdLock.Lock()
	defer s.roomSessionIdLock.Unlock()
	if notify && room != nil && s.roomSessionId != "" && !s.roomSessionId.IsFederated() {
		s.notifyBackendRoomLeft(room.Id(), s.roomSessionId)
	}
	s.roomSessionId = ""
}

func (s *ClientSession) notifyBackendRoomLeft(roomId string, sid api.RoomSessionId) {
	go func() {
		ctx := log.NewLoggerContext(context.Background(), s.logger)
		request := talk.NewBackendClientRoomRequest(roomId, s.userId, sid)
		request.Room.UpdateFromSession(s)
		request.Room.Action = "leave"
		var response api.StringMap
		if err := s.hub.backend.PerformJSONRequest(ctx, s.ParsedBackendOcsUrl(), request, &response); err != nil {
			s.logger.Printf("Could not notify about room session %s left room %s: %s", sid, roomId, err)
		} else {
			s.logger.Printf("Removed room session %s: %+v", sid, response)
		}
	}()
}

// StartRoomRequest cancels any pending room request of the session and
// returns the context to use for a new one. The returned function must be
// called once the request has been processed. The join is empty for requests
// that don't join a (local) room.
func (s *ClientSession) StartRoomRequest(join roomJoin) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(s.Context())
	request := &pendingRoomRequest{
		cancel: cancel,
		join:   join,
	}

	if prev := s.pendingRoomRequest.Swap(request); prev != nil {
		prev.cancel(errRoomRequestSuperseded)
	}
	return ctx, func() {
		s.pendingRoomRequest.CompareAndSwap(request, nil)
		cancel(nil)
	}
}

func isRoomRequestSuperseded(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errRoomRequestSuperseded)
}

// isRoomJoinInUse checks if the session joined the given room with the same
// room session id, or if the latest pending room request joins it. The
// result of room requests must be applied while holding "roomJoinLock".
func (s *ClientSession) isRoomJoinInUse(join roomJoin) bool {
	if join.roomId == "" {
		return false
	}

	if pending := s.pendingRoomRequest.Load(); pending != nil && pending.join == join {
		return true
	}

	roomSessionId := s.RoomSessionId()
	if roomSessionId == "" {
		roomSessionId = api.RoomSessionId(s.PublicId())
	}
	return s.IsInRoom(join.roomId) && roomSessionId == join.roomSessionId
}

func (s *ClientSession) ClearClient(client ClientWithSession) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.clearClientLocked(client)
}

// +checklocks:s.mu
func (s *ClientSession) clearClientLocked(client ClientWithSession) {
	if s.client == nil {
		return
	} else if client != nil && s.client != client {
		s.logger.Printf("Trying to clear other client in session %s", s.PublicId())
		return
	}

	prevClient := s.client
	s.client = nil
	prevClient.SetSession(nil)
}

func (s *ClientSession) GetClient() ClientWithSession {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.getClientUnlocked()
}

// +checklocks:s.mu
func (s *ClientSession) getClientUnlocked() ClientWithSession {
	return s.client
}

func (s *ClientSession) SetClient(client ClientWithSession) ClientWithSession {
	if client == nil {
		panic("Use ClearClient to set the client to nil")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if client == s.client {
		// No change
		return nil
	}

	client.SetSession(s)
	prev := s.client
	if prev != nil {
		s.clearClientLocked(prev)
	}
	s.client = client
	return prev
}

// +checklocks:s.mu
func (s *ClientSession) sendOffer(client sfu.Client, sender api.PublicSessionId, streamType sfu.StreamType, offer api.StringMap) {
	offer_message := &api.AnswerOfferMessage{
		To:       s.PublicId(),
		From:     sender,
		Type:     "offer",
		RoomType: string(streamType),
		Payload:  offer,
		Sid:      client.Sid(),
	}
	offer_data, err := json.Marshal(offer_message)
	if err != nil {
		s.logger.Println("Could not serialize offer", offer_message, err)
		return
	}
	response_message := &api.ServerMessage{
		Type: "message",
		Message: &api.MessageServerMessage{
			Sender: &api.MessageServerMessageSender{
				Type:      "session",
				SessionId: sender,
			},
			Data: offer_data,
		},
	}

	s.sendMessageUnlocked(response_message)
}

// +checklocks:s.mu
func (s *ClientSession) sendCandidate(client sfu.Client, sender api.PublicSessionId, streamType sfu.StreamType, candidate any) {
	candidate_message := &api.AnswerOfferMessage{
		To:       s.PublicId(),
		From:     sender,
		Type:     "candidate",
		RoomType: string(streamType),
		Payload: api.StringMap{
			"candidate": candidate,
		},
		Sid: client.Sid(),
	}
	candidate_data, err := json.Marshal(candidate_message)
	if err != nil {
		s.logger.Println("Could not serialize candidate", candidate_message, err)
		return
	}
	response_message := &api.ServerMessage{
		Type: "message",
		Message: &api.MessageServerMessage{
			Sender: &api.MessageServerMessageSender{
				Type:      "session",
				SessionId: sender,
			},
			Data: candidate_data,
		},
	}

	s.sendMessageUnlocked(response_message)
}

// +checklocks:s.mu
func (s *ClientSession) sendMessageUnlocked(message *api.ServerMessage) {
	s.sendMessageFromSubjectUnlocked(message, "")
}

type heldMessage struct {
	message *api.ServerMessage
	// The subject the message was received from (if any).
	subject string
}

// sendMessageFromSubjectUnlocked sends a message that was received from the
// given events subject (if any).
//
// +checklocks:s.mu
func (s *ClientSession) sendMessageFromSubjectUnlocked(message *api.ServerMessage, subject string) {
	if s.holdMessages {
		if s.overloaded.Load() {
			return
		}

		size := estimateServerMessageSize(message)
		if len(s.heldMessages) >= maxPendingMessagesCount || s.heldMessagesSize+size > maxPendingMessagesSize {
			s.logger.Printf("Session %s has too many held messages (%d with %d bytes)", s.PublicId(), len(s.heldMessages), s.heldMessagesSize)
			s.heldMessages = nil
			s.heldMessagesSize = 0
			s.closeOverloaded()
			return
		}

		s.heldMessagesSize += size
		s.heldMessages = append(s.heldMessages, heldMessage{
			message: message,
			subject: subject,
		})
		return
	}

	if c := s.getClientUnlocked(); c != nil {
		if c.SendMessage(message) {
			return
		}
	}

	s.storePendingMessage(message)
}

// HoldMessages holds back all messages to the session until ReleaseMessages
// is called while the session is joining the given room.
func (s *ClientSession) HoldMessages(roomId string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.holdMessages = true
	s.heldRoomSubject = events.GetSubjectForRoomId(roomId, s.backend)
}

// ReleaseMessages sends the given messages followed by the messages that were
// held back since HoldMessages was called. If the room was not joined, held
// events of the room are not sent.
func (s *ClientSession) ReleaseMessages(joined bool, first ...*api.ServerMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.holdMessages = false
	held := s.heldMessages
	s.heldMessages = nil
	s.heldMessagesSize = 0
	roomSubject := s.heldRoomSubject
	s.heldRoomSubject = ""
	for _, message := range first {
		s.sendMessageUnlocked(message)
	}
	for _, entry := range held {
		if !joined && entry.subject == roomSubject {
			continue
		}

		s.sendMessageUnlocked(entry.message)
	}
}

func (s *ClientSession) SendError(e *api.Error) bool {
	message := &api.ServerMessage{
		Type:  "error",
		Error: e,
	}
	return s.SendMessage(message)
}

func (s *ClientSession) SendMessage(message *api.ServerMessage) bool {
	return s.sendMessage(message, time.Time{}, "")
}

// sendMessage sends a message that was published at the given time (if known).
func (s *ClientSession) sendMessage(message *api.ServerMessage, sendTime time.Time, subject string) bool {
	message, messages := s.filterMessage(message, sendTime)
	if message == nil && len(messages) == 0 {
		return true
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if message != nil {
		s.sendMessageFromSubjectUnlocked(message, subject)
	}
	for _, msg := range messages {
		s.sendMessageFromSubjectUnlocked(msg, subject)
	}
	return true
}

func (s *ClientSession) SendMessages(messages []*api.ServerMessage) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, message := range messages {
		s.sendMessageUnlocked(message)
	}
	return true
}

func (s *ClientSession) OnUpdateOffer(client sfu.Client, offer api.StringMap) {
	// Called from the SFU, don't block it if the client is slow.
	s.asyncQueue.Execute(func() {
		s.processUpdateOffer(client, offer)
	})
}

func (s *ClientSession) processUpdateOffer(client sfu.Client, offer api.StringMap) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, sub := range s.subscribers {
		if sub.Id() == client.Id() {
			s.sendOffer(client, sub.Publisher(), client.StreamType(), offer)
			return
		}
	}
}

func (s *ClientSession) OnIceCandidate(client sfu.Client, candidate any) {
	// Called from the SFU, don't block it if the client is slow.
	s.asyncQueue.Execute(func() {
		s.processIceCandidate(client, candidate)
	})
}

func (s *ClientSession) processIceCandidate(client sfu.Client, candidate any) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, sub := range s.subscribers {
		if sub.Id() == client.Id() {
			s.sendCandidate(client, sub.Publisher(), client.StreamType(), candidate)
			return
		}
	}

	for _, pub := range s.publishers {
		if pub.Id() == client.Id() {
			s.sendCandidate(client, s.PublicId(), client.StreamType(), candidate)
			return
		}
	}

	s.logger.Printf("Session %s received candidate %+v for unknown client %s", s.PublicId(), candidate, client.Id())
}

func (s *ClientSession) OnIceCompleted(client sfu.Client) {
	// TODO(jojo): This causes a JavaScript error when creating a candidate from "null".
	// Figure out a better way to signal this.

	// An empty candidate signals the end of candidates.
	// s.OnIceCandidate(client, nil)
}

func (s *ClientSession) SubscriberSidUpdated(subscriber sfu.Subscriber) {
}

func (s *ClientSession) PublisherClosed(publisher sfu.Publisher) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for id, p := range s.publishers {
		if p == publisher {
			delete(s.publishers, id)
			break
		}
	}
}

func (s *ClientSession) SubscriberClosed(subscriber sfu.Subscriber) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for id, sub := range s.subscribers {
		if sub == subscriber {
			delete(s.subscribers, id)
			break
		}
	}
}

type PermissionError struct {
	permission api.Permission
}

func (e *PermissionError) Permission() api.Permission {
	return e.permission
}

func (e *PermissionError) Error() string {
	return fmt.Sprintf("permission \"%s\" not found", e.permission)
}

// +checklocks:s.mu
func (s *ClientSession) isSdpAllowedToSendLocked(sdp *sdp.SessionDescription) (sfu.MediaType, error) {
	if sdp == nil {
		// Should have already been checked when data was validated.
		return 0, api.ErrNoSdp
	}

	var mediaTypes sfu.MediaType
	mayPublishMedia := s.hasPermissionLocked(api.PERMISSION_MAY_PUBLISH_MEDIA)
	for _, md := range sdp.MediaDescriptions {
		switch md.MediaName.Media {
		case "audio":
			if !mayPublishMedia && !s.hasPermissionLocked(api.PERMISSION_MAY_PUBLISH_AUDIO) {
				return 0, &PermissionError{api.PERMISSION_MAY_PUBLISH_AUDIO}
			}

			mediaTypes |= sfu.MediaTypeAudio
		case "video":
			if !mayPublishMedia && !s.hasPermissionLocked(api.PERMISSION_MAY_PUBLISH_VIDEO) {
				return 0, &PermissionError{api.PERMISSION_MAY_PUBLISH_VIDEO}
			}

			mediaTypes |= sfu.MediaTypeVideo
		}
	}

	return mediaTypes, nil
}

func (s *ClientSession) IsAllowedToSend(data *api.MessageClientMessageData) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case data != nil && data.RoomType == "screen":
		if s.hasPermissionLocked(api.PERMISSION_MAY_PUBLISH_SCREEN) {
			return nil
		}
		return &PermissionError{api.PERMISSION_MAY_PUBLISH_SCREEN}
	case s.hasPermissionLocked(api.PERMISSION_MAY_PUBLISH_MEDIA):
		// Client is allowed to publish any media (audio / video).
		return nil
	case data != nil && data.Type == "offer":
		// Check what user is trying to publish and check permissions accordingly.
		if _, err := s.isSdpAllowedToSendLocked(data.OfferSdp); err != nil {
			return err
		}

		return nil
	default:
		// Candidate or unknown event, check if client is allowed to publish any media.
		if s.hasAnyPermissionLocked(api.PERMISSION_MAY_PUBLISH_AUDIO, api.PERMISSION_MAY_PUBLISH_VIDEO) {
			return nil
		}

		return errors.New("permission check failed")
	}
}

func (s *ClientSession) CheckOfferType(streamType sfu.StreamType, data *api.MessageClientMessageData) (sfu.MediaType, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.checkOfferTypeLocked(streamType, data)
}

// +checklocks:s.mu
func (s *ClientSession) checkOfferTypeLocked(streamType sfu.StreamType, data *api.MessageClientMessageData) (sfu.MediaType, error) {
	if streamType == sfu.StreamTypeScreen {
		if !s.hasPermissionLocked(api.PERMISSION_MAY_PUBLISH_SCREEN) {
			return 0, &PermissionError{api.PERMISSION_MAY_PUBLISH_SCREEN}
		}

		return sfu.MediaTypeScreen, nil
	} else if data != nil && data.Type == "offer" {
		mediaTypes, err := s.isSdpAllowedToSendLocked(data.OfferSdp)
		if err != nil {
			return 0, err
		}

		return mediaTypes, nil
	}

	return 0, nil
}

func (s *ClientSession) GetOrCreatePublisher(ctx context.Context, mcu sfu.SFU, streamType sfu.StreamType, data *api.MessageClientMessageData) (sfu.Publisher, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Media may only be published in the room the session is currently in.
	room := s.GetRoom()
	if room == nil {
		return nil, ErrNotInRoom
	}

	mediaTypes, err := s.checkOfferTypeLocked(streamType, data)
	if err != nil {
		return nil, err
	}

	publisher, found := s.publishers[streamType]
	if !found && s.creatingPublishers[streamType] {
		// Wait for the publisher that is being created by another request, so only
		// one publisher is created for each stream type.
		publisher, found = s.waitForCreatingPublisherLocked(ctx, streamType)
		if err := ctx.Err(); err != nil && !found {
			return nil, err
		}
	}
	if !found {
		if s.creatingPublishers == nil {
			s.creatingPublishers = make(map[sfu.StreamType]bool)
		}
		s.creatingPublishers[streamType] = true
		defer func() {
			// Called while holding the lock.
			delete(s.creatingPublishers, streamType)
			s.publishersCond.Broadcast()
		}()

		client := s.getClientUnlocked()
		generation := s.sfuGeneration
		s.mu.Unlock()
		defer s.mu.Lock()

		settings := sfu.NewPublisherSettings{
			Bitrate:    data.Bitrate,
			MediaTypes: mediaTypes,

			AudioCodec:  data.AudioCodec,
			VideoCodec:  data.VideoCodec,
			VP9Profile:  data.VP9Profile,
			H264Profile: data.H264Profile,
		}
		if backend := s.Backend(); backend != nil {
			var maxBitrate api.Bandwidth
			if streamType == sfu.StreamTypeScreen {
				maxBitrate = backend.MaxScreenBitrate()
			} else {
				maxBitrate = backend.MaxStreamBitrate()
			}
			if settings.Bitrate <= 0 {
				settings.Bitrate = maxBitrate
			} else if maxBitrate > 0 && settings.Bitrate > maxBitrate {
				settings.Bitrate = maxBitrate
			}
		}
		var err error
		publisher, err = mcu.NewPublisher(ctx, s, s.PublicId(), data.Sid, streamType, settings, client)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.GetRoom() != room {
			// The session left the room while the publisher was being created.
			go func(pub sfu.Publisher) {
				closeCtx := context.Background()
				pub.Close(closeCtx)
			}(publisher)
			return nil, ErrNotInRoom
		} else if s.sfuGeneration != generation {
			// The media of the session was released (e.g. it left the call) while
			// the publisher was being created.
			go func(pub sfu.Publisher) {
				closeCtx := context.Background()
				pub.Close(closeCtx)
			}(publisher)
			return nil, ErrMediaReleased
		} else if _, err := s.checkOfferTypeLocked(streamType, data); err != nil {
			// The permissions were changed while the publisher was being created.
			go func(pub sfu.Publisher) {
				closeCtx := context.Background()
				pub.Close(closeCtx)
			}(publisher)
			return nil, err
		}
		if s.publishers == nil {
			s.publishers = make(map[sfu.StreamType]sfu.Publisher)
		}
		if prev, found := s.publishers[streamType]; found {
			// Another thread created the publisher while we were waiting.
			go func(pub sfu.Publisher) {
				closeCtx := context.Background()
				pub.Close(closeCtx)
			}(publisher)
			publisher = prev
		} else {
			s.publishers[streamType] = publisher
		}
		s.logger.Printf("Publishing %s as %s for session %s", streamType, publisher.Id(), s.PublicId())
		s.publishersCond.Broadcast()
	} else {
		publisher.SetMedia(mediaTypes)
	}

	return publisher, nil
}

// waitForCreatingPublisherLocked waits until a publisher of the given stream
// type has been created by another request. Returns "false" if creating the
// publisher failed or the context is done.
//
// +checklocks:s.mu
func (s *ClientSession) waitForCreatingPublisherLocked(ctx context.Context, streamType sfu.StreamType) (sfu.Publisher, bool) {
	stop := context.AfterFunc(ctx, func() {
		s.publishersCond.Broadcast()
	})
	defer stop()

	for s.creatingPublishers[streamType] && ctx.Err() == nil {
		s.publishersCond.Wait()
	}

	publisher, found := s.publishers[streamType]
	return publisher, found
}

// +checklocks:s.mu
func (s *ClientSession) getPublisherLocked(streamType sfu.StreamType) sfu.Publisher {
	return s.publishers[streamType]
}

func (s *ClientSession) GetPublisher(streamType sfu.StreamType) sfu.Publisher {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.getPublisherLocked(streamType)
}

func (s *ClientSession) GetOrWaitForPublisher(ctx context.Context, streamType sfu.StreamType) sfu.Publisher {
	s.mu.Lock()
	defer s.mu.Unlock()

	publisher := s.getPublisherLocked(streamType)
	if publisher != nil {
		return publisher
	}

	stop := context.AfterFunc(ctx, func() {
		s.publishersCond.Broadcast()
	})
	defer stop()

	for publisher == nil {
		if err := ctx.Err(); err != nil {
			return nil
		}

		s.publishersCond.Wait()
		publisher = s.getPublisherLocked(streamType)
	}
	return publisher
}

func (s *ClientSession) GetOrCreateSubscriber(ctx context.Context, mcu sfu.SFU, id api.PublicSessionId, streamType sfu.StreamType) (sfu.Subscriber, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// TODO(jojo): Add method to remove subscribers.

	subscriber, found := s.subscribers[sfu.GetStreamId(id, streamType)]
	if !found {
		client := s.getClientUnlocked()
		room := s.GetRoom()
		generation := s.sfuGeneration
		s.mu.Unlock()
		var err error
		subscriber, err = mcu.NewSubscriber(ctx, s, id, streamType, client)
		s.mu.Lock()
		if err != nil {
			return nil, err
		}
		if s.GetRoom() != room {
			// The session left the room while the subscriber was being created.
			go func(sub sfu.Subscriber) {
				closeCtx := context.Background()
				sub.Close(closeCtx)
			}(subscriber)
			return nil, ErrNotInRoom
		} else if s.sfuGeneration != generation {
			// The media of the session was released (e.g. it left the call) while
			// the subscriber was being created.
			go func(sub sfu.Subscriber) {
				closeCtx := context.Background()
				sub.Close(closeCtx)
			}(subscriber)
			return nil, ErrMediaReleased
		}
		if s.subscribers == nil {
			s.subscribers = make(map[sfu.StreamId]sfu.Subscriber)
		}
		if prev, found := s.subscribers[sfu.GetStreamId(id, streamType)]; found {
			// Another thread created the subscriber while we were waiting.
			go func(sub sfu.Subscriber) {
				closeCtx := context.Background()
				sub.Close(closeCtx)
			}(subscriber)
			subscriber = prev
		} else {
			s.subscribers[sfu.GetStreamId(id, streamType)] = subscriber
		}
		s.logger.Printf("Subscribing %s from %s as %s in session %s", streamType, id, subscriber.Id(), s.PublicId())
	}

	return subscriber, nil
}

func (s *ClientSession) GetSubscriber(id api.PublicSessionId, streamType sfu.StreamType) sfu.Subscriber {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.subscribers[sfu.GetStreamId(id, streamType)]
}

func (s *ClientSession) processAsyncNatsMessage(msg *nats.Msg) {
	var message events.AsyncMessage
	if err := nats.Decode(msg, &message); err != nil {
		s.logger.Printf("Could not decode NATS message %+v: %s", msg, err)
		return
	}

	s.processAsyncMessageFromSubject(&message, msg.Subject)
}

func (s *ClientSession) processAsyncMessage(message *events.AsyncMessage) {
	s.processAsyncMessageFromSubject(message, "")
}

// processAsyncMessageFromSubject processes a message that was received from
// the given events subject (if known).
func (s *ClientSession) processAsyncMessageFromSubject(message *events.AsyncMessage, subject string) {
	switch message.Type {
	case "permissions":
		s.SetPermissions(message.Permissions)
		go func() {
			s.mu.Lock()
			defer s.mu.Unlock()

			if !s.hasPermissionLocked(api.PERMISSION_MAY_PUBLISH_MEDIA) {
				if publisher, found := s.publishers[sfu.StreamTypeVideo]; found {
					if (publisher.HasMedia(sfu.MediaTypeAudio) && !s.hasPermissionLocked(api.PERMISSION_MAY_PUBLISH_AUDIO)) ||
						(publisher.HasMedia(sfu.MediaTypeVideo) && !s.hasPermissionLocked(api.PERMISSION_MAY_PUBLISH_VIDEO)) {
						delete(s.publishers, sfu.StreamTypeVideo)
						s.logger.Printf("Session %s is no longer allowed to publish media, closing publisher %s", s.PublicId(), publisher.Id())
						go func() {
							publisher.Close(context.Background())
						}()
					}
				}
			}
			if !s.hasPermissionLocked(api.PERMISSION_MAY_PUBLISH_SCREEN) {
				if publisher, found := s.publishers[sfu.StreamTypeScreen]; found {
					delete(s.publishers, sfu.StreamTypeScreen)
					s.logger.Printf("Session %s is no longer allowed to publish screen, closing publisher %s", s.PublicId(), publisher.Id())
					go func() {
						publisher.Close(context.Background())
					}()
				}
			}
		}()
		return
	case "message":
		if message.Message.Type == "bye" && message.Message.Bye.Reason == "room_session_reconnected" {
			s.logger.Printf("Closing session %s because same room session %s connected", s.PublicId(), s.RoomSessionId())
			s.LeaveRoom(false)
			defer s.closeAndWait(false)
		}
	case "sendoffer":
		if !isMessageRecipientAllowed(s, message.RestrictToRoom) {
			// Offers may only be sent to sessions in the same room.
			s.logger.Printf("Ignore sendoffer from %s to session %s in different room", message.SendOffer.SessionId, s.PublicId())
			return
		}

		// Process asynchronously to not block other messages received.
		go func() {
			ctx, cancel := context.WithTimeout(s.Context(), s.hub.getMcuTimeout())
			defer cancel()

			mc, err := s.GetOrCreateSubscriber(ctx, s.hub.mcu, message.SendOffer.SessionId, sfu.StreamType(message.SendOffer.Data.RoomType))
			if err != nil {
				s.logger.Printf("Could not create MCU subscriber for session %s to process sendoffer in %s: %s", message.SendOffer.SessionId, s.PublicId(), err)
				if err := s.events.PublishSessionMessage(message.SendOffer.SessionId, s.backend, &events.AsyncMessage{
					Type: "message",
					Message: &api.ServerMessage{
						Id:    message.SendOffer.MessageId,
						Type:  "error",
						Error: api.NewError("client_not_found", "No MCU client found to send message to."),
					},
				}); err != nil {
					s.logger.Printf("Error sending sendoffer error response to %s: %s", message.SendOffer.SessionId, err)
				}
				return
			} else if mc == nil {
				s.logger.Printf("No MCU subscriber found for session %s to process sendoffer in %s", message.SendOffer.SessionId, s.PublicId())
				if err := s.events.PublishSessionMessage(message.SendOffer.SessionId, s.backend, &events.AsyncMessage{
					Type: "message",
					Message: &api.ServerMessage{
						Id:    message.SendOffer.MessageId,
						Type:  "error",
						Error: api.NewError("client_not_found", "No MCU client found to send message to."),
					},
				}); err != nil {
					s.logger.Printf("Error sending sendoffer error response to %s: %s", message.SendOffer.SessionId, err)
				}
				return
			}

			mc.SendMessage(s.Context(), nil, message.SendOffer.Data, func(err error, response api.StringMap) {
				if err != nil {
					s.logger.Printf("Could not send MCU message %+v for session %s to %s: %s", message.SendOffer.Data, message.SendOffer.SessionId, s.PublicId(), err)
					if err := s.events.PublishSessionMessage(message.SendOffer.SessionId, s.backend, &events.AsyncMessage{
						Type: "message",
						Message: &api.ServerMessage{
							Id:    message.SendOffer.MessageId,
							Type:  "error",
							Error: api.NewError("processing_failed", "Processing of the message failed, please check server logs."),
						},
					}); err != nil {
						s.logger.Printf("Error sending sendoffer error response to %s: %s", message.SendOffer.SessionId, err)
					}
					return
				} else if response == nil {
					// No response received
					return
				}

				s.hub.sendMcuMessageResponse(s, mc, &api.MessageClientMessage{
					Recipient: api.MessageClientMessageRecipient{
						SessionId: message.SendOffer.SessionId,
					},
				}, message.SendOffer.Data, response)
			})
		}()
		return
	}

	serverMessage := s.filterAsyncMessage(message)
	if serverMessage == nil {
		return
	}

	s.sendMessage(serverMessage, message.SendTime, subject)
}

// Estimated size of a message besides its payload.
const messageSizeOverhead = 256

// estimateServerMessageSize returns the estimated size of the given message.
// Only the payloads that can be controlled by clients are counted exactly.
func estimateServerMessageSize(message *api.ServerMessage) int {
	size := messageSizeOverhead
	if message.Message != nil {
		size += len(message.Message.Data)
	}
	if message.Control != nil {
		size += len(message.Control.Data)
	}
	return size
}

// estimateClientMessageSize returns the estimated size of the given message.
// Only the payloads that can be controlled by clients are counted exactly.
func estimateClientMessageSize(message *api.ClientMessage) int {
	size := messageSizeOverhead
	if message.Message != nil {
		size += len(message.Message.Data)
	}
	if message.Control != nil {
		size += len(message.Control.Data)
	}
	return size
}

// +checklocks:s.mu
func (s *ClientSession) storePendingMessage(message *api.ServerMessage) {
	if s.overloaded.Load() {
		// The session is being closed, no need to store messages for resuming.
		return
	}

	if message.IsChatRefresh() && s.hasPendingChat {
		// Only send a single "chat-refresh" message on resume.
		return
	}

	size := estimateServerMessageSize(message)
	if len(s.pendingClientMessages) >= maxPendingMessagesCount || s.pendingClientMessagesSize+size > maxPendingMessagesSize {
		s.logger.Printf("Session %s has too many pending messages (%d with %d bytes)", s.PublicId(), len(s.pendingClientMessages), s.pendingClientMessagesSize)
		s.pendingClientMessages = nil
		s.pendingClientMessagesSize = 0
		s.hasPendingChat = false
		s.hasPendingParticipantsUpdate = false
		s.closeOverloaded()
		return
	}

	if message.IsChatRefresh() {
		s.hasPendingChat = true
	}
	if !s.hasPendingParticipantsUpdate && message.IsParticipantsUpdate() {
		s.hasPendingParticipantsUpdate = true
	}
	s.pendingClientMessagesSize += size
	s.pendingClientMessages = append(s.pendingClientMessages, message)
	if len(s.pendingClientMessages) >= warnPendingMessagesCount {
		s.logger.Printf("Session %s has %d pending messages", s.PublicId(), len(s.pendingClientMessages))
	}
}

func filterDisplayNames(events []api.EventServerMessageSessionEntry) []api.EventServerMessageSessionEntry {
	result := make([]api.EventServerMessageSessionEntry, 0, len(events))
	for _, event := range events {
		if len(event.User) == 0 {
			result = append(result, event)
			continue
		}

		var userdata api.StringMap
		if err := json.Unmarshal(event.User, &userdata); err != nil {
			result = append(result, event)
			continue
		}

		if _, found := userdata["displayname"]; !found {
			result = append(result, event)
			continue
		}

		delete(userdata, "displayname")
		if len(userdata) == 0 {
			// No more userdata, no need to serialize empty map.
			e := event.Clone()
			e.User = nil
			result = append(result, e)
			continue
		}

		data, err := json.Marshal(userdata)
		if err != nil {
			result = append(result, event)
			continue
		}

		e := event.Clone()
		e.User = data
		result = append(result, e)
	}
	return result
}

// isOutdatedMembershipEvent checks if a "join" or "leave" event for the given
// session was published before the last event that was processed for it. This
// can happen as the events are received through different channels.
//
// +checklocks:s.filterDuplicateLock
func (s *ClientSession) isOutdatedMembershipEvent(sessionId api.PublicSessionId, sendTime time.Time, join bool) bool {
	if sendTime.IsZero() {
		return false
	}

	last, found := s.membershipTimes[sessionId]
	if !found {
		return false
	} else if join {
		return !sendTime.After(last)
	}

	return sendTime.Before(last)
}

func getTrackedSessionSize(sessionId api.PublicSessionId) int {
	return len(sessionId) + trackedSessionEntryOverhead
}

// reserveTrackedSession checks if another session can be tracked and reserves
// the memory for it. Returns "false" if too many sessions are tracked already.
//
// +checklocks:s.filterDuplicateLock
func (s *ClientSession) reserveTrackedSession(sessionId api.PublicSessionId) bool {
	size := getTrackedSessionSize(sessionId)
	if s.trackedSessionsSize+size > maxTrackedSessionsSize {
		s.pruneMembershipTimes(time.Now())
		if s.trackedSessionsSize+size > maxTrackedSessionsSize {
			if !s.trackedSessionsOverflow {
				s.logger.Printf("Session %s is tracking too many sessions, no longer filtering events of new sessions", s.publicId)
				s.trackedSessionsOverflow = true
			}
			return false
		}
	}

	s.trackedSessionsSize += size
	return true
}

// +checklocks:s.filterDuplicateLock
func (s *ClientSession) releaseTrackedSession(sessionId api.PublicSessionId) {
	s.trackedSessionsSize -= getTrackedSessionSize(sessionId)
}

// pruneMembershipTimes removes old membership times to make room for tracking
// new sessions.
//
// +checklocks:s.filterDuplicateLock
func (s *ClientSession) pruneMembershipTimes(now time.Time) {
	if now.Sub(s.lastMembershipTimesPrune) < membershipTimesPruneInterval {
		return
	}

	s.lastMembershipTimesPrune = now
	maxTime := now.Add(-membershipTimeMaxAge)
	for sessionId, t := range s.membershipTimes {
		if t.Before(maxTime) {
			delete(s.membershipTimes, sessionId)
			s.releaseTrackedSession(sessionId)
		}
	}
}

// +checklocks:s.filterDuplicateLock
func (s *ClientSession) updateMembershipTime(sessionId api.PublicSessionId, sendTime time.Time) {
	if sendTime.IsZero() {
		return
	}

	if last, found := s.membershipTimes[sessionId]; !found || sendTime.After(last) {
		if !found && !s.reserveTrackedSession(sessionId) {
			return
		}

		if s.membershipTimes == nil {
			s.membershipTimes = make(map[api.PublicSessionId]time.Time)
		}
		s.membershipTimes[sessionId] = sendTime
	}
}

// +checklocks:s.filterDuplicateLock
func (s *ClientSession) filterLeave(entries []api.PublicSessionId, sendTime time.Time) []api.PublicSessionId {
	result := make([]api.PublicSessionId, 0, len(entries))
	var unknown []api.PublicSessionId
	var outdated []api.PublicSessionId
	for _, e := range entries {
		if s.isOutdatedMembershipEvent(e, sendTime, false) {
			// The session joined again after the leave event was published.
			outdated = append(outdated, e)
			continue
		}

		s.updateMembershipTime(e, sendTime)
		if _, found := s.seenFlags[e]; found {
			delete(s.seenFlags, e)
			s.releaseTrackedSession(e)
		}
		if !s.seenJoinedEvents[e] {
			if s.trackedSessionsOverflow {
				// The join event might not have been tracked.
				result = append(result, e)
			} else {
				unknown = append(unknown, e)
			}
			continue
		}

		delete(s.seenJoinedEvents, e)
		s.releaseTrackedSession(e)
		result = append(result, e)
	}
	if len(unknown) > 0 {
		s.logger.Printf("Session %s got unknown leave events for %+v", s.publicId, unknown)
	}
	if len(outdated) > 0 {
		s.logger.Printf("Session %s got outdated leave events for %+v", s.publicId, outdated)
	}
	return result
}

func (s *ClientSession) filterDuplicateJoin(entries []api.EventServerMessageSessionEntry, sendTime time.Time) []api.EventServerMessageSessionEntry {
	s.filterDuplicateLock.Lock()
	defer s.filterDuplicateLock.Unlock()

	// Due to the asynchronous events, a session might received a "Joined" event
	// for the same (other) session twice, so filter these out on a per-session
	// level.
	result := make([]api.EventServerMessageSessionEntry, 0, len(entries))
	for _, e := range entries {
		if s.isOutdatedMembershipEvent(e.SessionId, sendTime, true) {
			// The session left after the join event was published.
			s.logger.Printf("Session %s got outdated joined event for %s, ignoring", s.publicId, e.SessionId)
			continue
		}

		s.updateMembershipTime(e.SessionId, sendTime)
		if s.seenJoinedEvents[e.SessionId] {
			s.logger.Printf("Session %s got duplicate joined event for %s, ignoring", s.publicId, e.SessionId)
			continue
		}

		if s.reserveTrackedSession(e.SessionId) {
			if s.seenJoinedEvents == nil {
				s.seenJoinedEvents = make(map[api.PublicSessionId]bool)
			}
			s.seenJoinedEvents[e.SessionId] = true
		}
		result = append(result, e)
	}
	return result
}

func (s *ClientSession) filterDuplicateFlags(message *api.RoomFlagsServerMessage) bool {
	if message == nil {
		return true
	}

	s.filterDuplicateLock.Lock()
	defer s.filterDuplicateLock.Unlock()

	// Due to the asynchronous events, a session might received a "flags" event
	// for the same (other) session twice, so filter these out on a per-session
	// level.
	prev, found := s.seenFlags[message.SessionId]
	if found && prev == message.Flags {
		s.logger.Printf("Session %s got duplicate flags event for %s, ignoring", s.publicId, message.SessionId)
		return true
	} else if !found && !s.reserveTrackedSession(message.SessionId) {
		return false
	}

	if s.seenFlags == nil {
		s.seenFlags = make(map[api.PublicSessionId]uint32)
	}
	s.seenFlags[message.SessionId] = message.Flags
	return false
}

// startWaitForInCallState holds back updates of the participants until it is known if
// the session is in the call.
//
// Newer versions of Talk only send participants that changed, so nothing is known about a
// session until it joins or leaves the call. After a server was restarted, all clients that
// were in the call join the room and the call again at about the same time. A client that
// receives an update without itself before its own change was processed assumes that it has
// been removed from the call and leaves it.
func (s *ClientSession) startWaitForInCallState() {
	s.filterDuplicateLock.Lock()
	defer s.filterDuplicateLock.Unlock()

	s.waitingForInCallState = true
	s.skippedParticipantsUpdate = false
	s.skippedLeftParticipants = nil
}

// skipParticipantsUpdate returns true if the update must not be sent to the session yet.
// Nothing gets lost, updates always contain everybody that is in the call and participants
// that left the call are added to the next update.
func (s *ClientSession) skipParticipantsUpdate(update *api.RoomEventServerMessage) bool {
	s.filterDuplicateLock.Lock()
	defer s.filterDuplicateLock.Unlock()

	if !s.waitingForInCallState {
		return false
	} else if !hasInCallState(update, s.PublicId()) {
		s.skippedParticipantsUpdate = true
		for _, user := range update.Changed {
			sessionId, found := user.SessionId()
			if _, changed := user["inCall"]; !found || !changed {
				continue
			}

			if isUserInCall(user) {
				delete(s.skippedLeftParticipants, sessionId)
			} else {
				if s.skippedLeftParticipants == nil {
					s.skippedLeftParticipants = make(api.UserDataMap)
				}
				s.skippedLeftParticipants[sessionId] = user
			}
		}
		return true
	}

	s.waitingForInCallState = false
	return false
}

// getChangedParticipants returns the changed participants of an update that will be sent to
// the session, including the ones that left the call while updates were skipped.
func (s *ClientSession) getChangedParticipants(update *api.RoomEventServerMessage) api.UserDataList {
	s.filterDuplicateLock.Lock()
	defer s.filterDuplicateLock.Unlock()

	left := s.skippedLeftParticipants
	s.skippedLeftParticipants = nil
	if len(left) == 0 || update.All {
		return update.Changed
	}

	for _, user := range update.Changed {
		if sessionId, found := user.SessionId(); found {
			delete(left, sessionId)
		}
	}
	return slices.Concat(update.Changed, left.Users())
}

// hasInCallState checks if the update tells whether the given session is in the call.
func hasInCallState(update *api.RoomEventServerMessage, sessionId api.PublicSessionId) bool {
	if update.All {
		return true
	}

	isSession := func(user api.UserData) bool {
		id, found := user.SessionId()
		if !found || id != sessionId {
			return false
		}

		_, ok := IsInCall(user["inCall"])
		return ok
	}
	return slices.ContainsFunc(update.Changed, isSession) || slices.ContainsFunc(update.Users, isSession)
}

// onInCallStateTimeout is called if the session joined its room some time ago.
func (s *ClientSession) onInCallStateTimeout() {
	// Events of the room are also processed there, so the order of updates is kept.
	s.asyncQueue.Execute(func() {
		if !s.stopWaitForInCallState() {
			return
		}

		if room := s.GetRoom(); room != nil {
			room.notifyNotInCall(s)
		}
	})
}

// stopWaitForInCallState returns true if the session must be notified about the current
// participants.
func (s *ClientSession) stopWaitForInCallState() bool {
	s.filterDuplicateLock.Lock()
	defer s.filterDuplicateLock.Unlock()

	if !s.waitingForInCallState {
		return false
	}

	s.waitingForInCallState = false
	return s.skippedParticipantsUpdate
}

func (s *ClientSession) filterMessage(message *api.ServerMessage, sendTime time.Time) (*api.ServerMessage, []*api.ServerMessage) {
	switch message.Type {
	case "event":
		switch message.Event.Target {
		case "participants":
			switch message.Event.Type {
			case "update":
				m := message.Event.Update
				if s.skipParticipantsUpdate(m) {
					return nil, nil
				}

				changed := s.getChangedParticipants(m)
				if len(changed) == 0 {
					break
				}

				// Session ids could be stored as "string" or "api.PublicSessionId".
				users := make(map[api.PublicSessionId]bool)
				for _, entry := range m.Users {
					if sid, found := entry.SessionId(); found {
						users[sid] = true
					}
				}
				// The same message might be sent to multiple sessions concurrently,
				// so create unique copy of message for only this client.
				merged := slices.Clone(m.Users)
				for _, entry := range changed {
					if sid, found := entry.SessionId(); found && users[sid] {
						continue
					}
					merged = append(merged, entry)
				}
				update := *m
				// TODO(jojo): Only send all users if current session id has
				// changed its "inCall" flag to true.
				update.Changed = nil
				update.Users = merged
				event := *message.Event
				event.Update = &update
				copied := *message
				copied.Event = &event
				message = &copied
			case "flags":
				if s.filterDuplicateFlags(message.Event.Flags) {
					return nil, nil
				}
			}
		case "room":
			switch message.Event.Type {
			case "join":
				join := s.filterDuplicateJoin(message.Event.Join, sendTime)
				if len(join) == 0 {
					return nil, nil
				}
				copied := false
				if len(join) != len(message.Event.Join) {
					// Create unique copy of message for only this client.
					copied = true
					message = &api.ServerMessage{
						Id:   message.Id,
						Type: message.Type,
						Event: &api.EventServerMessage{
							Type:   message.Event.Type,
							Target: message.Event.Target,
							Join:   join,
						},
					}
				}

				if s.HasPermission(api.PERMISSION_HIDE_DISPLAYNAMES) {
					if copied {
						message.Event.Join = filterDisplayNames(message.Event.Join)
					} else {
						message = &api.ServerMessage{
							Id:   message.Id,
							Type: message.Type,
							Event: &api.EventServerMessage{
								Type:   message.Event.Type,
								Target: message.Event.Target,
								Join:   filterDisplayNames(message.Event.Join),
							},
						}
					}
				}
			case "leave":
				s.filterDuplicateLock.Lock()
				defer s.filterDuplicateLock.Unlock()

				leave := s.filterLeave(message.Event.Leave, sendTime)
				if len(leave) == 0 {
					return nil, nil
				}

				if len(leave) != len(message.Event.Leave) {
					message = &api.ServerMessage{
						Id:   message.Id,
						Type: message.Type,
						Event: &api.EventServerMessage{
							Type:   message.Event.Type,
							Target: message.Event.Target,
							Leave:  leave,
						},
					}
				}
			case "message":
				if message.Event.Message == nil || len(message.Event.Message.Data) == 0 {
					return message, nil
				}

				data, err := message.Event.Message.GetData()
				if data == nil || err != nil {
					return message, nil
				}

				if data.Type == "chat" && data.Chat != nil {
					update := false
					if data.Chat.Refresh && data.Chat.HasComment() {
						// New-style chat event, check what the client supports.
						if s.HasFeature(api.ClientFeatureChatRelay) {
							data.Chat.Refresh = false
						} else {
							data.Chat.Comment = nil
							data.Chat.Comments = nil
						}
						update = true
					}

					if data.Chat.HasComment() {
						data.Chat.Comments = slices.DeleteFunc(data.Chat.Comments, func(comment json.RawMessage) bool {
							return len(comment) == 0
						})
						if len(data.Chat.Comment) > 0 {
							if len(data.Chat.Comments) == 0 {
								data.Chat.Comments = []json.RawMessage{data.Chat.Comment}
							} else {
								data.Chat.Comments = append([]json.RawMessage{data.Chat.Comment}, data.Chat.Comments...)
							}
							data.Chat.Comment = nil
						}
						if len(data.Chat.Comments) > 0 && s.HasPermission(api.PERMISSION_HIDE_DISPLAYNAMES) {
							for i, commentData := range data.Chat.Comments {
								var comment api.ChatComment
								if err := json.Unmarshal(commentData, &comment); err != nil {
									continue
								}

								if displayName, found := comment["actorDisplayName"]; found && displayName != "" {
									comment["actorDisplayName"] = ""
									var err error
									if commentData, err = json.Marshal(comment); err != nil {
										continue
									}
									data.Chat.Comments[i] = commentData
									update = true
								}
							}
						}
					}

					if update || len(data.Chat.Comments) > 0 {
						if len(data.Chat.Comment) == 0 && len(data.Chat.Comments) == 0 {
							if encoded, err := json.Marshal(data); err == nil {
								// Create unique copy of message for only this client.
								message = &api.ServerMessage{
									Id:   message.Id,
									Type: message.Type,
									Event: &api.EventServerMessage{
										Type:   message.Event.Type,
										Target: message.Event.Target,
										Message: &api.RoomEventMessage{
											RoomId: message.Event.Message.RoomId,
											Data:   encoded,
										},
									},
								}
							}
						} else {
							// Forward different chat comments individually.
							var result []*api.ServerMessage
							for _, comment := range data.Chat.Comments {
								commentData := api.RoomEventMessageData{
									Type: data.Type,
									Chat: &api.RoomEventMessageDataChat{
										Refresh: data.Chat.Refresh,
										Comment: comment,
									},
								}
								if encoded, err := json.Marshal(commentData); err == nil {
									// Create unique copy of message for only this client.
									result = append(result, &api.ServerMessage{
										Id:   message.Id,
										Type: message.Type,
										Event: &api.EventServerMessage{
											Type:   message.Event.Type,
											Target: message.Event.Target,
											Message: &api.RoomEventMessage{
												RoomId: message.Event.Message.RoomId,
												Data:   encoded,
											},
										},
									})
								}
							}
							return nil, result
						}
					}
				}
			}
		}
	case "message":
		if message.Message != nil && len(message.Message.Data) > 0 && s.HasPermission(api.PERMISSION_HIDE_DISPLAYNAMES) {
			if api.HasMessageDataType(message.Message.Data, "nickChanged") {
				return nil, nil
			}
		}
	}

	return message, nil
}

func (s *ClientSession) filterAsyncMessage(msg *events.AsyncMessage) *api.ServerMessage {
	switch msg.Type {
	case "message":
		if msg.Message == nil {
			s.logger.Printf("Received asynchronous message without payload: %+v", msg)
			return nil
		}

		switch msg.Message.Type {
		case "message":
			if msg.Message.Message != nil {
				if !isMessageRecipientAllowed(s, msg.RestrictToRoom) {
					// Messages are only allowed to sessions in the same room.
					return nil
				}

				if sender := msg.Message.Message.Sender; sender != nil {
					if sender.SessionId == s.PublicId() {
						// Don't send message back to sender (can happen if sent to user or room)
						return nil
					}
					if sender.Type == api.RecipientTypeCall {
						if room := s.GetRoom(); room == nil || !room.IsSessionInCall(s) {
							// Session is not in call, so discard.
							return nil
						}
					}
				}
			}
		case "control":
			if msg.Message.Control != nil {
				if !isSessionInRestrictedRoom(s, msg.RestrictToRoom) {
					// Control messages are only allowed to sessions in the same room.
					return nil
				}

				if sender := msg.Message.Control.Sender; sender != nil {
					if sender.SessionId == s.PublicId() {
						// Don't send message back to sender (can happen if sent to user or room)
						return nil
					}
					if sender.Type == api.RecipientTypeCall {
						if room := s.GetRoom(); room == nil || !room.IsSessionInCall(s) {
							// Session is not in call, so discard.
							return nil
						}
					}
				}
			}
		case "event":
			if msg.Message.Event.Target == "room" || msg.Message.Event.Target == "participants" {
				// Can happen mostly during tests where an older room async message
				// could be received by a subscriber that joined after it was sent.
				if joined := s.getRoomJoinTime(); joined.IsZero() || msg.SendTime.Before(joined) {
					s.logger.Printf("Message %+v was sent on %s before session %s join room on %s, ignoring", msg.Message, msg.SendTime, s.publicId, joined)
					return nil
				}
			}
		}

		return msg.Message
	default:
		s.logger.Printf("Received async message with unsupported type %s: %+v", msg.Type, msg)
		return nil
	}
}

func (s *ClientSession) NotifySessionResumed(client ClientWithSession) {
	s.mu.Lock()
	if len(s.pendingClientMessages) == 0 {
		s.mu.Unlock()
		if room := s.GetRoom(); room != nil {
			room.NotifySessionResumed(s)
		}
		return
	}

	messages := s.pendingClientMessages
	hasPendingParticipantsUpdate := s.hasPendingParticipantsUpdate
	s.pendingClientMessages = nil
	s.pendingClientMessagesSize = 0
	s.hasPendingChat = false
	s.hasPendingParticipantsUpdate = false
	s.mu.Unlock()

	s.logger.Printf("Send %d pending messages to session %s", len(messages), s.PublicId())
	// Send through session to handle connection interruptions.
	s.SendMessages(messages)

	if !hasPendingParticipantsUpdate {
		// Only need to send initial participants list update if none was part of the pending messages.
		if room := s.GetRoom(); room != nil {
			room.NotifySessionResumed(s)
		}
	}
}

func (s *ClientSession) AddVirtualSession(session *VirtualSession) {
	s.mu.Lock()
	if s.virtualSessions == nil {
		s.virtualSessions = make(map[*VirtualSession]bool)
	}
	s.virtualSessions[session] = true
	s.mu.Unlock()
}

func (s *ClientSession) RemoveVirtualSession(session *VirtualSession) {
	s.mu.Lock()
	delete(s.virtualSessions, session)
	s.mu.Unlock()
}

func (s *ClientSession) GetVirtualSessions() []*VirtualSession {
	s.mu.Lock()
	defer s.mu.Unlock()

	result := make([]*VirtualSession, 0, len(s.virtualSessions))
	for session := range s.virtualSessions {
		result = append(result, session)
	}
	return result
}

func (s *ClientSession) HandleResponse(id string, handler ResponseHandlerFunc) {
	s.responseHandlersLock.Lock()
	defer s.responseHandlersLock.Unlock()

	if s.responseHandlers == nil {
		s.responseHandlers = make(map[string]ResponseHandlerFunc)
	}

	s.responseHandlers[id] = handler
}

func (s *ClientSession) ClearResponseHandler(id string) {
	s.responseHandlersLock.Lock()
	defer s.responseHandlersLock.Unlock()

	delete(s.responseHandlers, id)
}

func (s *ClientSession) ProcessResponse(message *api.ClientMessage) bool {
	id := message.Id
	if id == "" {
		return false
	}

	s.responseHandlersLock.Lock()
	cb, found := s.responseHandlers[id]
	defer s.responseHandlersLock.Unlock()

	if !found {
		return false
	}

	return cb(message)
}
