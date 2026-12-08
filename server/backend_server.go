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
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dlintw/goconf"
	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/async"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/async/events"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/config"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/container"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/internal"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/log"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/pool"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/talk"
)

const (
	maxBodySize = 256 * 1024

	randomUsernameLength = 32

	sessionIdNotInMeeting = api.RoomSessionId("0")

	startDialoutTimeout = 45 * time.Second

	// roomSessionLookupMaxRetries bounds how many additional times
	// lookupByRoomSessionId retries a failed lookup before giving up.
	roomSessionLookupMaxRetries = 2

	// roomSessionLookupRetryDelay is the delay between retries.
	roomSessionLookupRetryDelay = 25 * time.Millisecond
)

type BackendServer struct {
	logger       log.Logger
	hub          *Hub
	events       events.AsyncEvents
	roomSessions RoomSessions

	version        string
	debug          atomic.Bool
	welcomeMessage string

	turn atomic.Pointer[turnSettings]

	statsAllowedIps atomic.Pointer[container.IPList]
	invalidSecret   []byte

	buffers pool.BufferPool
}

type turnSettings struct {
	apikey  string
	secret  []byte
	valid   time.Duration
	servers []string
}

func (t *turnSettings) Equal(other *turnSettings) bool {
	if t == other {
		return true
	} else if t == nil || other == nil {
		return false
	}

	return t.apikey == other.apikey &&
		bytes.Equal(t.secret, other.secret) &&
		t.valid == other.valid &&
		slices.Equal(t.servers, other.servers)
}

func loadTurnSettings(cfg *goconf.ConfigFile) (*turnSettings, error) {
	apikey, _ := config.GetStringOptionWithEnv(cfg, "turn", "apikey")
	secret, _ := config.GetStringOptionWithEnv(cfg, "turn", "secret")
	servers, _ := cfg.GetString("turn", "servers")

	serverslist := slices.Collect(internal.SplitEntries(servers, ","))
	if len(serverslist) != 0 {
		if apikey == "" {
			return nil, errors.New("need a TURN API key if TURN servers are configured")
		}
		if secret == "" {
			return nil, errors.New("need a shared TURN secret if TURN servers are configured")
		}
	}

	return &turnSettings{
		apikey: apikey,
		secret: []byte(secret),
		// TODO(jojo): Make the validity for TURN credentials configurable.
		valid:   24 * time.Hour,
		servers: serverslist,
	}, nil
}

func logTurnSettings(logger log.Logger, settings *turnSettings) {
	if len(settings.servers) == 0 {
		logger.Printf("No TURN servers configured")
		return
	}

	logger.Printf("Using configured TURN API key")
	logger.Printf("Using configured shared TURN secret")
	for _, s := range settings.servers {
		logger.Printf("Adding \"%s\" as TURN server", s)
	}
}

func NewBackendServer(ctx context.Context, cfg *goconf.ConfigFile, hub *Hub, version string) (*BackendServer, error) {
	logger := log.LoggerFromContext(ctx)
	turn, err := loadTurnSettings(cfg)
	if err != nil {
		return nil, err
	}
	if len(turn.servers) != 0 {
		logTurnSettings(logger, turn)
	}

	statsAllowed, _ := cfg.GetString("stats", "allowed_ips")
	statsAllowedIps, err := container.ParseIPList(statsAllowed)
	if err != nil {
		return nil, err
	}

	if !statsAllowedIps.Empty() {
		logger.Printf("Only allowing access to the stats endpoint from %s", statsAllowed)
	} else {
		statsAllowedIps = container.DefaultAllowedIPs()
		logger.Printf("No IPs configured for the stats endpoint, only allowing access from %s", statsAllowedIps)
	}

	invalidSecret := make([]byte, 32)
	if _, err := rand.Read(invalidSecret); err != nil {
		return nil, err
	}

	result := &BackendServer{
		logger:       logger,
		hub:          hub,
		events:       hub.events,
		roomSessions: hub.roomSessions,
		version:      version,

		invalidSecret: invalidSecret,
	}

	result.statsAllowedIps.Store(statsAllowedIps)
	result.turn.Store(turn)
	result.loadDebug(cfg, false)

	return result, nil
}

func (b *BackendServer) reloadTurnSettings(config *goconf.ConfigFile) {
	turn, err := loadTurnSettings(config)
	if err != nil {
		b.logger.Printf("Could not reload TURN settings, keeping existing: %s", err)
		return
	}

	if prev := b.turn.Swap(turn); !prev.Equal(turn) {
		logTurnSettings(b.logger, turn)
	}
}

func (b *BackendServer) loadDebug(cfg *goconf.ConfigFile, fromReload bool) {
	debug, _ := cfg.GetBool("app", "debug")
	if prev := b.debug.Swap(debug); fromReload && prev == debug {
		return
	}

	if debug {
		b.logger.Println("Debug handlers in \"/debug/pprof\" are enabled")
	} else if fromReload {
		b.logger.Println("Debug handlers in \"/debug/pprof\" are disabled")
	}
}

func (b *BackendServer) Reload(config *goconf.ConfigFile) {
	b.reloadTurnSettings(config)
	b.loadDebug(config, true)

	statsAllowed, _ := config.GetString("stats", "allowed_ips")
	if statsAllowedIps, err := container.ParseIPList(statsAllowed); err == nil {
		if !statsAllowedIps.Empty() {
			b.logger.Printf("Only allowing access to the stats endpoint from %s", statsAllowed)
		} else {
			statsAllowedIps = container.DefaultAllowedIPs()
			b.logger.Printf("No IPs configured for the stats endpoint, only allowing access from %s", statsAllowedIps)
		}
		b.statsAllowedIps.Store(statsAllowedIps)
	} else {
		b.logger.Printf("Error parsing allowed stats ips from \"%s\": %s", statsAllowedIps, err)
	}
}

func (b *BackendServer) Start(r *mux.Router) error {
	welcome := map[string]string{
		"nextcloud-spreed-signaling": "Welcome",
		"version":                    b.version,
	}
	welcomeMessage, _ := json.Marshal(welcome)
	b.welcomeMessage = string(welcomeMessage) + "\n"

	internal.RegisterDebugHandlers(r, b.debug.Load, func(f func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
		return b.setCommonHeaders(b.validateStatsRequest(f))
	})

	s := r.PathPrefix("/api/v1").Subrouter()
	s.HandleFunc("/welcome", b.setCommonHeaders(b.welcomeFunc)).Methods("GET")
	s.HandleFunc("/room/{roomid}", b.setCommonHeaders(b.parseRequestBody(b.roomHandler))).Methods("POST")
	s.HandleFunc("/stats", b.setCommonHeaders(b.validateStatsRequest(b.statsHandler))).Methods("GET")
	s.HandleFunc("/serverinfo", b.setCommonHeaders(b.validateStatsRequest(b.serverinfoHandler))).Methods("GET")

	// Expose prometheus metrics at "/metrics".
	r.HandleFunc("/metrics", b.setCommonHeaders(b.validateStatsRequest(b.metricsHandler))).Methods("GET")

	// Provide a REST service to get TURN credentials.
	// See https://tools.ietf.org/html/draft-uberti-behave-turn-rest-00
	r.HandleFunc("/turn/credentials", b.setCommonHeaders(b.getTurnCredentials)).Methods("GET")
	return nil
}

func (b *BackendServer) setCommonHeaders(f func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "nextcloud-spreed-signaling/"+b.version)
		w.Header().Set("X-Spreed-Signaling-Features", strings.Join(b.hub.info.Features, ", "))
		f(w, r)
	}
}

func (b *BackendServer) welcomeFunc(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, b.welcomeMessage) // nolint
}

func calculateTurnSecret(username string, secret []byte, valid time.Duration) (string, string) {
	expires := time.Now().Add(valid)
	username = fmt.Sprintf("%d:%s", expires.Unix(), username)
	m := hmac.New(sha1.New, secret)
	m.Write([]byte(username)) // nolint
	password := base64.StdEncoding.EncodeToString(m.Sum(nil))
	return username, password
}

func (b *BackendServer) getTurnCredentials(w http.ResponseWriter, r *http.Request) {
	ctx := log.NewLoggerContext(r.Context(), b.logger)
	throttle, err := b.hub.throttler.CheckBruteforce(ctx, b.hub.getRealUserIP(r), "TurnCredentials")
	if err == async.ErrBruteforceDetected {
		http.Error(w, "Too many requests", http.StatusTooManyRequests)
		return
	} else if err != nil {
		b.logger.Printf("Error checking for bruteforce: %s", err)
		http.Error(w, "Could not check for bruteforce", http.StatusInternalServerError)
		return
	}

	q := r.URL.Query()
	service := q.Get("service")
	username := q.Get("username")
	key := q.Get("key")
	if key == "" {
		// The RFC actually defines "key" to be the parameter, but Janus sends it as "api".
		key = q.Get("api")
	}
	if service != "turn" || key == "" {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, "Invalid service and/or key sent.\n") // nolint
		return
	}

	turn := b.turn.Load()
	if subtle.ConstantTimeCompare([]byte(key), []byte(turn.apikey)) != 1 {
		throttle(ctx)
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, "Not allowed to access this service.\n") // nolint
		return
	}

	if len(turn.servers) == 0 {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, "No TURN servers available.\n") // nolint
		return
	}

	if username == "" {
		// Make sure to include an actual username in the credentials.
		username = internal.RandomString(randomUsernameLength)
	}

	username, password := calculateTurnSecret(username, turn.secret, turn.valid)
	result := talk.TurnCredentials{
		Username: username,
		Password: password,
		TTL:      int64(turn.valid.Seconds()),
		URIs:     turn.servers,
	}

	data, err := json.Marshal(result)
	if err != nil {
		b.logger.Printf("Could not serialize TURN credentials: %s", err)
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "Could not serialize credentials.") // nolint
		return
	}

	if data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(data) // nolint
}

func (b *BackendServer) parseRequestBody(f func(context.Context, http.ResponseWriter, *http.Request, []byte)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		// Sanity checks
		if r.ContentLength == -1 {
			http.Error(w, "Length required", http.StatusLengthRequired)
			return
		} else if r.ContentLength > maxBodySize {
			http.Error(w, "Request entity too large", http.StatusRequestEntityTooLarge)
			return
		}
		ct := r.Header.Get("Content-Type")
		if !strings.HasPrefix(ct, "application/json") {
			b.logger.Printf("Received unsupported content-type: %s", ct)
			http.Error(w, "Unsupported Content-Type", http.StatusBadRequest)
			return
		}

		if r.Header.Get(talk.HeaderBackendSignalingRandom) == "" ||
			r.Header.Get(talk.HeaderBackendSignalingChecksum) == "" {
			http.Error(w, "Authentication check failed", http.StatusForbidden)
			return
		}

		body, err := b.buffers.ReadAll(r.Body)
		if err != nil {
			b.logger.Println("Error reading body: ", err)
			http.Error(w, "Could not read body", http.StatusBadRequest)
			return
		}
		defer b.buffers.Put(body)

		ctx := log.NewLoggerContext(r.Context(), b.logger)
		f(ctx, w, r, body.Bytes())
	}
}

func (b *BackendServer) sendRoomInvite(roomid string, backend *talk.Backend, userids []string, properties json.RawMessage) {
	msg := &events.AsyncMessage{
		Type: "message",
		Message: &api.ServerMessage{
			Type: "event",
			Event: &api.EventServerMessage{
				Target: "roomlist",
				Type:   "invite",
				Invite: &api.RoomEventServerMessage{
					RoomId:     roomid,
					Properties: properties,
				},
			},
		},
	}
	for _, userid := range userids {
		if err := b.events.PublishUserMessage(userid, backend, msg); err != nil {
			b.logger.Printf("Could not publish room invite for user %s in backend %s: %s", userid, backend.Id(), err)
		}
	}
}

func (b *BackendServer) sendRoomDisinvite(roomid string, backend *talk.Backend, reason string, userids []string, sessionids []api.RoomSessionId) {
	msg := &events.AsyncMessage{
		Type: "message",
		Message: &api.ServerMessage{
			Type: "event",
			Event: &api.EventServerMessage{
				Target: "roomlist",
				Type:   "disinvite",
				Disinvite: &api.RoomDisinviteEventServerMessage{
					RoomEventServerMessage: api.RoomEventServerMessage{
						RoomId: roomid,
					},
					Reason: reason,
				},
			},
		},
	}
	for _, userid := range userids {
		if err := b.events.PublishUserMessage(userid, backend, msg); err != nil {
			b.logger.Printf("Could not publish room disinvite for user %s in backend %s: %s", userid, backend.Id(), err)
		}
	}

	timeout := time.Second
	ctx := log.NewLoggerContext(context.Background(), b.logger)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, sessionid := range sessionids {
		b.asyncLookupByRoomSessionId(ctx, backend, sessionid, &wg, func(sid api.PublicSessionId) {
			if sid == "" {
				return
			}

			if err := b.events.PublishSessionMessage(sid, backend, msg); err != nil {
				b.logger.Printf("Could not publish room disinvite for session %s: %s", sid, err)
			}
		})
	}
	wg.Wait()
}

func (b *BackendServer) sendRoomUpdate(roomid string, backend *talk.Backend, properties json.RawMessage) {
	msg := &events.AsyncMessage{
		Type: "message",
		Message: &api.ServerMessage{
			Type: "event",
			Event: &api.EventServerMessage{
				Target: "roomlist",
				Type:   "update",
				Update: &api.RoomEventServerMessage{
					RoomId:     roomid,
					Properties: properties,
				},
			},
		},
	}
	if err := b.events.PublishRoomMessage(roomid, backend, msg); err != nil {
		b.logger.Printf("Could not publish room update for %s in backend %s: %s", roomid, backend.Id(), err)
	}
}

func (b *BackendServer) lookupByRoomSessionId(ctx context.Context, backend *talk.Backend, roomSessionId api.RoomSessionId) (api.PublicSessionId, error) {
	if roomSessionId == sessionIdNotInMeeting {
		b.logger.Printf("Trying to lookup empty room session id: %s", roomSessionId)
		return "", nil
	}

	for attempt := 0; ; attempt++ {
		// Lookups wait for sessions that are still joining, so sessions that are
		// not found don't exist. Retry if a server failed while looking up the
		// session, it might be registered on a different server in the meantime.
		sid, err := b.roomSessions.LookupSessionId(ctx, backend, roomSessionId, "")
		switch {
		case err == nil:
			return sid, nil
		case errors.Is(err, ErrNoSuchRoomSession):
			return "", nil
		case attempt >= roomSessionLookupMaxRetries:
			return "", err
		}

		select {
		case <-time.After(roomSessionLookupRetryDelay):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// fixupUserSessions converts the Nextcloud session ids of the users to signaling
// session ids, users without a signaling session are removed. Returns "false"
// if a session id could not be looked up (e.g. because of a timeout).
func (b *BackendServer) fixupUserSessions(ctx context.Context, backend *talk.Backend, users api.UserDataList) (api.UserDataList, bool) {
	if len(users) == 0 {
		return users, true
	}

	var wg sync.WaitGroup
	var failed atomic.Bool
	for _, user := range users {
		roomSessionId, found := user.SessionId()
		if !found {
			b.logger.Printf("User %+v has invalid room session id, ignoring", user)
			delete(user, "sessionId")
			continue
		}

		if api.RoomSessionId(roomSessionId) == sessionIdNotInMeeting {
			b.logger.Printf("User %+v is not in the meeting, ignoring", user)
			delete(user, "sessionId")
			continue
		}

		wg.Go(func() {
			sessionId, err := b.lookupByRoomSessionId(ctx, backend, api.RoomSessionId(roomSessionId))
			if err != nil {
				b.logger.Printf("Could not lookup by room session %s: %s", roomSessionId, err)
				failed.Store(true)
				delete(user, "sessionId")
			} else if sessionId == "" {
				delete(user, "sessionId")
			} else {
				user["sessionId"] = sessionId
			}
		})
	}
	wg.Wait()

	result := slices.DeleteFunc(users, func(user api.UserData) bool {
		_, found := user["sessionId"]
		return !found
	})
	return result, !failed.Load()
}

// fixupAllUserSessions converts the Nextcloud session ids of a complete list
// of users (sent by older versions of Talk). Returns nil if a session id could
// not be looked up, as the list would be incomplete and remove users that are
// still in the room. The request will then only update the changed users.
func (b *BackendServer) fixupAllUserSessions(ctx context.Context, backend *talk.Backend, users api.UserDataList) api.UserDataList {
	if users == nil {
		return nil
	}

	result, ok := b.fixupUserSessions(ctx, backend, users)
	if !ok {
		b.logger.Printf("Could not lookup all sessions of complete list of users, ignoring list")
		return nil
	}

	return result
}

// fixupChangedAndAllUserSessions converts the Nextcloud session ids of the
// changed users and of the complete list of users (if present) in parallel.
func (b *BackendServer) fixupChangedAndAllUserSessions(ctx context.Context, backend *talk.Backend, changed api.UserDataList, users api.UserDataList) (api.UserDataList, api.UserDataList) {
	var wg sync.WaitGroup
	wg.Go(func() {
		changed, _ = b.fixupUserSessions(ctx, backend, changed)
	})
	wg.Go(func() {
		users = b.fixupAllUserSessions(ctx, backend, users)
	})
	wg.Wait()
	return changed, users
}

func (b *BackendServer) sendRoomIncall(roomid string, backend *talk.Backend, request *talk.BackendServerRoomRequest) error {
	timeout := time.Second

	ctx := log.NewLoggerContext(context.Background(), b.logger)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Convert (Nextcloud) session ids to signaling session ids.
	request.InCall.Changed, request.InCall.Users = b.fixupChangedAndAllUserSessions(ctx, backend, request.InCall.Changed, request.InCall.Users) // nolint
	if !request.InCall.All && len(request.InCall.Changed) == 0 && request.InCall.Users == nil {                                                 // nolint
		return nil
	}

	message := &events.AsyncMessage{
		Type: "room",
		Room: request,
	}
	return b.events.PublishBackendRoomMessage(roomid, backend, message)
}

func (b *BackendServer) sendRoomParticipantsUpdate(ctx context.Context, roomid string, backend *talk.Backend, request *talk.BackendServerRoomRequest) error {
	timeout := time.Second

	// Convert (Nextcloud) session ids to signaling session ids.
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	request.Participants.Changed, request.Participants.Users = b.fixupChangedAndAllUserSessions(ctx, backend, request.Participants.Changed, request.Participants.Users) // nolint
	if len(request.Participants.Changed) == 0 && request.Participants.Users == nil {                                                                                    // nolint
		return nil
	}

	var wg sync.WaitGroup
loop:
	for _, user := range request.Participants.Changed {
		permissionsInterface, found := user["permissions"]
		if !found {
			continue
		}

		sessionId, found := user.SessionId()
		if !found {
			b.logger.Printf("User entry has no session id: %+v", user)
			continue
		}

		permissionsList, ok := permissionsInterface.([]any)
		if !ok {
			b.logger.Printf("Received invalid permissions %+v (%s) for session %s", permissionsInterface, reflect.TypeOf(permissionsInterface), sessionId)
			continue
		}
		var permissions []api.Permission
		for idx, ob := range permissionsList {
			permission, ok := ob.(string)
			if !ok {
				b.logger.Printf("Received invalid permission at position %d %+v (%s) for session %s", idx, ob, reflect.TypeOf(ob), sessionId)
				continue loop
			}
			permissions = append(permissions, api.Permission(permission))
		}

		wg.Go(func() {
			message := &events.AsyncMessage{
				Type:        "permissions",
				Permissions: permissions,
			}
			if err := b.events.PublishSessionMessage(sessionId, backend, message); err != nil {
				b.logger.Printf("Could not send permissions update (%+v) to session %s: %s", permissions, sessionId, err)
			}
		})
	}
	wg.Wait()

	message := &events.AsyncMessage{
		Type: "room",
		Room: request,
	}
	return b.events.PublishBackendRoomMessage(roomid, backend, message)
}

func (b *BackendServer) sendRoomMessage(roomid string, backend *talk.Backend, request *talk.BackendServerRoomRequest) error {
	message := &events.AsyncMessage{
		Type: "room",
		Room: request,
	}
	return b.events.PublishBackendRoomMessage(roomid, backend, message)
}

func (b *BackendServer) asyncLookupByRoomSessionId(ctx context.Context, backend *talk.Backend, roomSessionId api.RoomSessionId, wg *sync.WaitGroup, callback func(sessionId api.PublicSessionId)) {
	if roomSessionId == sessionIdNotInMeeting {
		return
	}

	wg.Go(func() {
		if sessionId, err := b.lookupByRoomSessionId(ctx, backend, roomSessionId); err != nil {
			b.logger.Printf("Could not lookup by room session %s: %s", roomSessionId, err)
			callback("")
		} else {
			callback(sessionId)
		}
	})
}

func (b *BackendServer) sendRoomSwitchTo(ctx context.Context, roomid string, backend *talk.Backend, request *talk.BackendServerRoomRequest) error {
	timeout := time.Second

	// Convert (Nextcloud) session ids to signaling session ids.
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var wg sync.WaitGroup
	var mu sync.Mutex
	if len(request.SwitchTo.Sessions) > 0 {
		// We support both a list of sessions or a map with additional details per session.
		if request.SwitchTo.Sessions[0] == '[' {
			var sessionsList talk.BackendRoomSwitchToSessionsList
			if err := json.Unmarshal(request.SwitchTo.Sessions, &sessionsList); err != nil {
				return err
			}

			if len(sessionsList) == 0 {
				return nil
			}

			var internalSessionsList talk.BackendRoomSwitchToPublicSessionsList
			for _, roomSessionId := range sessionsList {
				b.asyncLookupByRoomSessionId(ctx, backend, roomSessionId, &wg, func(sessionId api.PublicSessionId) {
					if sessionId == "" {
						return
					}

					mu.Lock()
					defer mu.Unlock()
					internalSessionsList = append(internalSessionsList, sessionId)
				})
			}
			wg.Wait()

			mu.Lock()
			defer mu.Unlock()
			if len(internalSessionsList) == 0 {
				return nil
			}

			request.SwitchTo.SessionsList = internalSessionsList
			request.SwitchTo.SessionsMap = nil
		} else {
			var sessionsMap talk.BackendRoomSwitchToSessionsMap
			if err := json.Unmarshal(request.SwitchTo.Sessions, &sessionsMap); err != nil {
				return err
			}

			if len(sessionsMap) == 0 {
				return nil
			}

			internalSessionsMap := make(talk.BackendRoomSwitchToPublicSessionsMap)
			for roomSessionId, details := range sessionsMap {
				b.asyncLookupByRoomSessionId(ctx, backend, roomSessionId, &wg, func(sessionId api.PublicSessionId) {
					if sessionId == "" {
						return
					}

					mu.Lock()
					defer mu.Unlock()
					internalSessionsMap[sessionId] = details
				})
			}
			wg.Wait()

			mu.Lock()
			defer mu.Unlock()
			if len(internalSessionsMap) == 0 {
				return nil
			}

			request.SwitchTo.SessionsList = nil
			request.SwitchTo.SessionsMap = internalSessionsMap
		}
	}
	request.SwitchTo.Sessions = nil

	message := &events.AsyncMessage{
		Type: "room",
		Room: request,
	}
	return b.events.PublishBackendRoomMessage(roomid, backend, message)
}

type BackendResponseWithStatus interface {
	Status() int
}

type DialoutErrorResponse struct {
	talk.BackendServerRoomResponse

	status int
}

func (r *DialoutErrorResponse) Status() int {
	return r.status
}

func returnDialoutError(status int, err *api.Error) (any, error) {
	response := &DialoutErrorResponse{
		BackendServerRoomResponse: talk.BackendServerRoomResponse{
			Type: "dialout",
			Dialout: &talk.BackendRoomDialoutResponse{
				Error: err,
			},
		},

		status: status,
	}
	return response, nil
}

var checkNumeric = regexp.MustCompile(`^[0-9]+$`)

func isNumeric(s string) bool {
	return checkNumeric.MatchString(s)
}

func (b *BackendServer) startDialoutInSession(ctx context.Context, session *ClientSession, roomid string, backend *talk.Backend, backendUrl string, request *talk.BackendServerRoomRequest) (any, error) {
	url := backendUrl
	if url != "" && url[len(url)-1] != '/' {
		url += "/"
	}
	if urls := backend.Urls(); len(urls) > 0 {
		// Check if client-provided URL is registered for backend and use that.
		if !slices.ContainsFunc(urls, func(u string) bool {
			return strings.HasPrefix(url, u)
		}) {
			url = urls[0]
		}
	}
	id := internal.RandomString(32)
	msg := &api.ServerMessage{
		Id:   id,
		Type: "internal",
		Internal: &api.InternalServerMessage{
			Type: "dialout",
			Dialout: &api.InternalServerDialoutRequest{
				RoomId:  roomid,
				Backend: url,
				Request: &api.InternalServerDialoutRequestContents{
					Number:  request.Dialout.Number,
					Options: request.Dialout.Options,
				},
			},
		},
	}

	subCtx, cancel := context.WithTimeout(ctx, startDialoutTimeout)
	defer cancel()

	var response atomic.Pointer[api.DialoutInternalClientMessage]

	session.HandleResponse(id, func(message *api.ClientMessage) bool {
		response.Store(message.Internal.Dialout)
		cancel()
		// Don't send error to other sessions in the room.
		return message.Internal.Dialout.Error != nil
	})
	defer session.ClearResponseHandler(id)

	// Send from the goroutine processing the events of the session, so a slow
	// client can't block the request longer than the dialout timeout.
	var notifyFailed atomic.Bool
	session.asyncQueue.Execute(func() {
		if subCtx.Err() != nil {
			// The request was cancelled or timed out while the message was queued.
			return
		}

		if !session.SendMessage(msg) {
			notifyFailed.Store(true)
			cancel()
		}
	})

	<-subCtx.Done()
	if notifyFailed.Load() {
		return nil, api.NewError("error_notify", "Could not notify about new dialout.")
	}
	if err := subCtx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, api.NewError("timeout", "Timeout while waiting for dialout to start.")
		} else if errors.Is(err, context.Canceled) && errors.Is(ctx.Err(), context.Canceled) {
			// Upstream request was cancelled.
			return nil, err
		}
	}

	dialout := response.Load()
	if dialout == nil {
		return nil, api.NewError("error_notify", "No dialout response received.")
	}

	switch dialout.Type {
	case "error":
		return nil, dialout.Error
	case "status":
		if dialout.Status.Status != api.DialoutStatusAccepted {
			return nil, api.NewError("unsupported_status", fmt.Sprintf("Unsupported dialout status received: %+v", dialout))
		}

		return &talk.BackendServerRoomResponse{
			Type: "dialout",
			Dialout: &talk.BackendRoomDialoutResponse{
				CallId: dialout.Status.CallId,
			},
		}, nil
	default:
		return nil, api.NewError("unsupported_type", fmt.Sprintf("Unsupported dialout type received: %+v", dialout))
	}
}

func (b *BackendServer) startDialout(ctx context.Context, roomid string, backend *talk.Backend, backendUrl string, request *talk.BackendServerRoomRequest) (any, error) {
	if err := request.Dialout.ValidateNumber(); err != nil {
		return returnDialoutError(http.StatusBadRequest, err)
	}

	if !isNumeric(roomid) {
		return returnDialoutError(http.StatusBadRequest, api.NewError("invalid_roomid", "The room id must be numeric."))
	}

	var sessionError *api.Error
	sessions := b.hub.GetDialoutSessions(roomid, backend)
	for _, session := range sessions {
		if ctx.Err() != nil {
			// Upstream request was cancelled.
			break
		}

		response, err := b.startDialoutInSession(ctx, session, roomid, backend, backendUrl, request)
		if err != nil {
			b.logger.Printf("Error starting dialout request %+v in session %s: %+v", request.Dialout, session.PublicId(), err)
			if sessionError == nil {
				if e, ok := internal.AsErrorType[*api.Error](err); ok {
					sessionError = e
				}
			}
			continue
		}

		return response, nil
	}

	if sessionError != nil {
		return returnDialoutError(http.StatusBadGateway, sessionError)
	}

	return returnDialoutError(http.StatusNotFound, api.NewError("no_client_available", "No available client found to trigger dialout."))
}

func (b *BackendServer) roomHandler(ctx context.Context, w http.ResponseWriter, r *http.Request, body []byte) {
	throttle, err := b.hub.throttler.CheckBruteforce(ctx, b.hub.getRealUserIP(r), "BackendRoomAuth")
	if err == async.ErrBruteforceDetected {
		http.Error(w, "Too many requests", http.StatusTooManyRequests)
		return
	} else if err != nil {
		b.logger.Printf("Error checking for bruteforce: %s", err)
		http.Error(w, "Could not check for bruteforce", http.StatusInternalServerError)
		return
	}

	v := mux.Vars(r)
	roomid := v["roomid"]

	var backend *talk.Backend
	backendUrl := r.Header.Get(talk.HeaderBackendServer)
	if backendUrl != "" {
		if u, err := url.Parse(backendUrl); err == nil {
			backend = b.hub.backend.GetBackend(u)
		}

		if backend == nil {
			// Unknown backend URL passed, return immediately.
			throttle(ctx)
			http.Error(w, "Authentication check failed", http.StatusForbidden)
			return
		}
	}

	if backend == nil {
		if compatBackend := b.hub.backend.GetCompatBackend(); compatBackend != nil {
			// Old-style configuration using a single secret for all backends.
			backend = compatBackend
		} else {
			// Old-style Talk, find backend that created the checksum.
			// TODO(fancycode): Remove once all supported Talk versions send the backend header.
			for _, b := range b.hub.backend.GetBackends() {
				if talk.ValidateBackendChecksum(r, body, b.Secret()) {
					backend = b
					break
				}
			}
		}

		if backend == nil {
			throttle(ctx)
			http.Error(w, "Authentication check failed", http.StatusForbidden)
			return
		}
	}

	if !talk.ValidateBackendChecksum(r, body, backend.Secret()) {
		throttle(ctx)
		http.Error(w, "Authentication check failed", http.StatusForbidden)
		return
	}

	var request talk.BackendServerRoomRequest
	if err := json.Unmarshal(body, &request); err != nil {
		b.logger.Printf("Error decoding body %s: %s", string(body), err)
		http.Error(w, "Could not read body", http.StatusBadRequest)
		return
	}

	if err := request.CheckValid(); err != nil {
		b.logger.Printf("Invalid %s request for room %s: %s", request.Type, roomid, err)
		http.Error(w, "Invalid request: "+err.Error(), http.StatusBadRequest)
		return
	}

	request.ReceivedTime = time.Now().UnixNano()

	var response any
	switch request.Type {
	case "invite":
		b.sendRoomInvite(roomid, backend, request.Invite.UserIds, request.Invite.Properties)
		b.sendRoomUpdate(roomid, backend, request.Invite.Properties)
	case "disinvite":
		b.sendRoomUpdate(roomid, backend, request.Disinvite.Properties)
		b.sendRoomDisinvite(roomid, backend, api.DisinviteReasonDisinvited, request.Disinvite.UserIds, request.Disinvite.SessionIds)
	case "update":
		message := &events.AsyncMessage{
			Type: "room",
			Room: &request,
		}
		err = b.events.PublishBackendRoomMessage(roomid, backend, message)
		b.sendRoomUpdate(roomid, backend, request.Update.Properties)
	case "delete":
		// Notify the backend about the room deletion.
		message := &events.AsyncMessage{
			Type: "room",
			Room: &request,
		}
		err = b.events.PublishBackendRoomMessage(roomid, backend, message)
	case "incall":
		err = b.sendRoomIncall(roomid, backend, &request)
	case "participants":
		err = b.sendRoomParticipantsUpdate(ctx, roomid, backend, &request)
	case "message":
		err = b.sendRoomMessage(roomid, backend, &request)
	case "switchto":
		err = b.sendRoomSwitchTo(ctx, roomid, backend, &request)
	case "dialout":
		response, err = b.startDialout(ctx, roomid, backend, backendUrl, &request)
	default:
		http.Error(w, "Unsupported request type: "+request.Type, http.StatusBadRequest)
		return
	}

	if err != nil {
		b.logger.Printf("Error processing %s for room %s: %s", string(body), roomid, err)
		http.Error(w, "Error while processing", http.StatusInternalServerError)
		return
	}

	var responseData []byte
	responseStatus := http.StatusOK
	if response == nil {
		// TODO(jojo): Return better response struct.
		responseData = []byte("{}")
	} else {
		if s, ok := response.(BackendResponseWithStatus); ok {
			responseStatus = s.Status()
		}
		responseData, err = json.Marshal(response)
		if err != nil {
			b.logger.Printf("Could not serialize backend response %+v: %s", response, err)
			responseStatus = http.StatusInternalServerError
			responseData = []byte("{\"error\":\"could_not_serialize\"}")
		}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(responseStatus)
	w.Write(responseData) // nolint
}

func (b *BackendServer) allowStatsAccess(r *http.Request) bool {
	addr := b.hub.getRealUserIP(r)
	ip := net.ParseIP(addr)
	if len(ip) == 0 {
		return false
	}

	allowed := b.statsAllowedIps.Load()
	return allowed != nil && allowed.Contains(ip)
}

func (b *BackendServer) validateStatsRequest(f func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if !b.allowStatsAccess(r) {
			http.Error(w, "Authentication check failed", http.StatusForbidden)
			return
		}

		f(w, r)
	}
}

func (b *BackendServer) statsHandler(w http.ResponseWriter, r *http.Request) {
	stats := b.hub.GetStats()
	statsData, err := json.MarshalIndent(stats, "", "  ")
	if err != nil {
		b.logger.Printf("Could not serialize stats %+v: %s", stats, err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	w.Write(statsData) // nolint
}

type withServerInfoNats interface {
	GetServerInfoNats() *talk.BackendServerInfoNats
}

func (b *BackendServer) serverinfoHandler(w http.ResponseWriter, r *http.Request) {
	info := talk.BackendServerInfo{
		Version:  b.version,
		Features: b.hub.info.Features,

		Dialout: b.hub.GetServerInfoDialout(),
	}
	if mcu := b.hub.mcu; mcu != nil {
		info.Sfu = mcu.GetServerInfoSfu()
	}
	if e, ok := b.events.(withServerInfoNats); ok {
		info.Nats = e.GetServerInfoNats()
	}
	if rpcClients := b.hub.rpcClients; rpcClients != nil {
		info.Grpc = rpcClients.GetServerInfoGrpc()
	}
	if etcdClient := b.hub.etcdClient; etcdClient != nil {
		info.Etcd = etcdClient.GetServerInfoEtcd()
	}

	infoData, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		b.logger.Printf("Could not serialize server info %+v: %s", info, err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	w.Write(infoData) // nolint
}

func (b *BackendServer) metricsHandler(w http.ResponseWriter, r *http.Request) {
	promhttp.Handler().ServeHTTP(w, r)
}
