/**
 * Standalone signaling server for the Nextcloud Spreed app.
 * Copyright (C) 2020 struktur AG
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
package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dlintw/goconf"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/async"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/client"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/config"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/container"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/geoip"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/internal"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/log"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/proxy"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/session"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/janus"
	janusapi "github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/janus/janus"
)

const (
	// Buffer sizes when reading/writing websocket connections.
	websocketReadBufferSize  = 4096
	websocketWriteBufferSize = 4096

	initialMcuRetry = time.Second
	maxMcuRetry     = time.Second * 16

	// MCU requests will be cancelled if they take too long.
	defaultMcuTimeoutSeconds = 10

	updateLoadInterval     = time.Second
	expireSessionsInterval = 10 * time.Second

	// Maximum age a token may have to prevent reuse of old tokens.
	maxTokenAge = 5 * time.Minute

	// Allow time differences of up to one minute between server and proxy.
	tokenLeeway = time.Minute

	remotePublisherTimeout = 5 * time.Second

	ProxyFeatureRemoteStreams = "remote-streams"
)

var (
	InvalidFormat = client.InvalidFormat

	defaultProxyFeatures = []string{
		ProxyFeatureRemoteStreams,
	}
)

type ContextKey string

var (
	ContextKeySession = ContextKey("session")

	// HelloExpected is returned if a client sends a message before the "hello" request.
	HelloExpected = api.NewError("hello_expected", "Expected Hello request.")
	// NoSuchSession is returned if the session to be resumed is unknown or expired.
	NoSuchSession = api.NewError("no_such_session", "The session to resume does not exist.")

	TimeoutCreatingPublisher      = api.NewError("timeout", "Timeout creating publisher.")
	TimeoutCreatingSubscriber     = api.NewError("timeout", "Timeout creating subscriber.")
	TokenAuthFailed               = api.NewError("auth_failed", "The token could not be authenticated.")
	TokenExpired                  = api.NewError("token_expired", "The token is expired.")
	TokenNotValidYet              = api.NewError("token_not_valid_yet", "The token is not valid yet.")
	UnknownClient                 = api.NewError("unknown_client", "Unknown client id given.")
	UnsupportedCommand            = api.NewError("bad_request", "Unsupported command received.")
	UnsupportedMessage            = api.NewError("bad_request", "Unsupported message received.")
	UnsupportedPayload            = api.NewError("unsupported_payload", "Unsupported payload type.")
	ShutdownScheduled             = api.NewError("shutdown_scheduled", "The server is scheduled to shutdown.")
	RemoteSubscribersNotSupported = api.NewError("unsupported_subscriber", "Remote subscribers are not supported.")
)

type ProxyServer struct {
	version        string
	welcomeMessage string
	welcomeMsg     atomic.Pointer[api.WelcomeServerMessage]
	config         *goconf.ConfigFile
	mcuTimeout     atomic.Int64
	debug          atomic.Bool
	logger         log.Logger

	url     string
	mcu     sfu.SFU
	stopped atomic.Bool
	load    atomic.Uint64

	// handlersActive counts running websocket handlers and write pumps.
	handlersActive atomic.Int32

	maxIncoming     api.AtomicBandwidth
	currentIncoming api.AtomicBandwidth
	maxOutgoing     api.AtomicBandwidth
	currentOutgoing api.AtomicBandwidth

	shutdownChannel   chan struct{}
	shutdownScheduled atomic.Bool

	upgrader websocket.Upgrader

	tokens          ProxyTokens
	statsAllowedIps atomic.Pointer[container.IPList]
	trustedProxies  atomic.Pointer[container.IPList]
	timeouts        atomic.Pointer[client.Timeouts]
	remoteTimeouts  atomic.Pointer[client.Timeouts]

	sid          atomic.Uint64
	cookie       *session.SessionIdCodec
	sessionsLock sync.RWMutex
	// +checklocks:sessionsLock
	sessions map[uint64]*ProxySession

	clientsLock sync.RWMutex
	// +checklocks:clientsLock
	clients map[string]sfu.Client
	// +checklocks:clientsLock
	clientIds map[string]string

	remoteToken           atomic.Pointer[remoteToken]
	remoteTlsConfig       atomic.Pointer[tls.Config]
	remoteHostname        atomic.Pointer[string]
	remoteConnectionsLock sync.Mutex
	// +checklocks:remoteConnectionsLock
	remoteConnections map[string]*RemoteConnection
	// +checklocks:remoteConnectionsLock
	remotePublishers map[string]map[*proxyRemotePublisher]bool
}

func IsPublicIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsLinkLocalMulticast() || ip.IsLinkLocalUnicast() {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		switch {
		case ip4[0] == 10:
			return false
		case ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31:
			return false
		case ip4[0] == 192 && ip4[1] == 168:
			return false
		default:
			return true
		}
	}
	return false
}

func GetLocalIP() (string, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "", err
	}

	for _, address := range addrs {
		if ipnet, ok := address.(*net.IPNet); ok && IsPublicIP(ipnet.IP) {
			if ipnet.IP.To4() != nil {
				return ipnet.IP.String(), nil
			}
		}
	}
	return "", nil
}

func getTargetBandwidths(logger log.Logger, config *goconf.ConfigFile) (api.Bandwidth, api.Bandwidth) {
	maxIncomingValue, _ := config.GetInt("bandwidth", "incoming")
	if maxIncomingValue < 0 {
		maxIncomingValue = 0
	}
	maxIncoming := api.BandwidthFromMegabits(uint64(maxIncomingValue))
	if maxIncoming > 0 {
		logger.Printf("Target bandwidth for incoming streams: %s", maxIncoming)
	} else {
		logger.Printf("Target bandwidth for incoming streams: unlimited")
	}

	maxOutgoingValue, _ := config.GetInt("bandwidth", "outgoing")
	if maxOutgoingValue < 0 {
		maxOutgoingValue = 0
	}
	maxOutgoing := api.BandwidthFromMegabits(uint64(maxOutgoingValue))
	if maxOutgoing > 0 {
		logger.Printf("Target bandwidth for outgoing streams: %s", maxOutgoing)
	} else {
		logger.Printf("Target bandwidth for outgoing streams: unlimited")
	}

	return maxIncoming, maxOutgoing
}

func NewProxyServer(ctx context.Context, r *mux.Router, version string, config *goconf.ConfigFile) (*ProxyServer, error) {
	logger := log.LoggerFromContext(ctx)
	hashKey := make([]byte, 64)
	if _, err := rand.Read(hashKey); err != nil {
		return nil, fmt.Errorf("could not generate random hash key: %s", err)
	}

	blockKey := make([]byte, 32)
	if _, err := rand.Read(blockKey); err != nil {
		return nil, fmt.Errorf("could not generate random block key: %s", err)
	}

	sessionIds, err := session.NewSessionIdCodec(hashKey, blockKey)
	if err != nil {
		return nil, fmt.Errorf("error creating session id codec: %w", err)
	}

	var tokens ProxyTokens
	tokenType, _ := config.GetString("app", "tokentype")
	if tokenType == "" {
		tokenType = TokenTypeDefault
	}

	switch tokenType {
	case TokenTypeEtcd:
		tokens, err = NewProxyTokensEtcd(logger, config)
	case TokenTypeStatic:
		tokens, err = NewProxyTokensStatic(logger, config)
	default:
		return nil, fmt.Errorf("unsupported token type configured: %s", tokenType)
	}
	if err != nil {
		return nil, err
	}

	country, err := loadCountry(config)
	if err != nil {
		return nil, err
	}
	logCountry(logger, country)

	welcome := map[string]string{
		"nextcloud-spreed-signaling-proxy": "Welcome",
		"version":                          version,
	}
	welcomeMessage, _ := json.Marshal(welcome)

	token, err := loadRemoteToken(config)
	if err != nil {
		return nil, err
	}
	var remoteHostname string
	if token != nil {
		logger.Printf("Using \"%s\" as token id for remote streams", token.id)

		remoteHostname, err = loadRemoteHostname(config)
		if err != nil {
			return nil, err
		}
		logRemoteHostname(logger, remoteHostname)
	} else {
		logger.Printf("No token id configured, remote streams will be disabled")
	}

	result := &ProxyServer{
		version:        version,
		welcomeMessage: string(welcomeMessage) + "\n",
		config:         config,
		logger:         logger,

		shutdownChannel: make(chan struct{}),

		upgrader: websocket.Upgrader{
			ReadBufferSize:  websocketReadBufferSize,
			WriteBufferSize: websocketWriteBufferSize,
			Subprotocols: []string{
				janus.EventsSubprotocol,
			},
		},

		tokens: tokens,

		cookie:   sessionIds,
		sessions: make(map[uint64]*ProxySession),

		clients:   make(map[string]sfu.Client),
		clientIds: make(map[string]string),

		remoteConnections: make(map[string]*RemoteConnection),
		remotePublishers:  make(map[string]map[*proxyRemotePublisher]bool),
	}

	result.setCountry(country)
	if token != nil {
		result.remoteToken.Store(token)
		result.remoteHostname.Store(&remoteHostname)
		result.loadRemoteTlsConfig(config, false)
	}

	if err := result.loadConfig(config, false); err != nil {
		return nil, err
	}

	result.upgrader.CheckOrigin = result.checkOrigin

	statsLoadCurrent.Set(0)

	internal.RegisterDebugHandlers(r, result.debug.Load, func(f func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
		return result.setCommonHeaders(result.validateStatsRequest(f))
	})

	r.HandleFunc("/welcome", result.setCommonHeaders(result.welcomeHandler)).Methods("GET")
	r.HandleFunc("/proxy", result.setCommonHeaders(result.proxyHandler)).Methods("GET")
	r.HandleFunc("/stats", result.setCommonHeaders(result.validateStatsRequest(result.statsHandler))).Methods("GET")
	r.HandleFunc("/metrics", result.setCommonHeaders(result.validateStatsRequest(result.metricsHandler))).Methods("GET")
	return result, nil
}

func (s *ProxyServer) checkOrigin(r *http.Request) bool {
	// We allow any Origin to connect to the service.
	return true
}

func (s *ProxyServer) Start(cfg *goconf.ConfigFile) error {
	s.url, _ = config.GetStringOptionWithEnv(cfg, "mcu", "url")
	if s.url == "" {
		return errors.New("no MCU server url configured")
	}

	mcuType, _ := cfg.GetString("mcu", "type")
	if mcuType == "" {
		mcuType = sfu.TypeDefault
	}

	backoff, err := async.NewExponentialBackoff(initialMcuRetry, maxMcuRetry)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var mcu sfu.SFU
	for {
		switch mcuType {
		case sfu.TypeJanus:
			mcu, err = janus.NewJanusSFU(ctx, s.url, cfg)
			if err == nil {
				janus.RegisterStats()
			}
		default:
			return fmt.Errorf("unsupported MCU type: %s", mcuType)
		}
		if err == nil {
			mcu.SetOnConnected(s.onMcuConnected)
			mcu.SetOnDisconnected(s.onMcuDisconnected)
			err = mcu.Start(ctx)
			if err != nil {
				s.logger.Printf("Could not create %s MCU at %s: %s", mcuType, s.url, err)
			}
		}
		if err == nil {
			break
		}

		s.logger.Printf("Could not initialize %s MCU at %s (%s) will retry in %s", mcuType, s.url, err, backoff.NextWait())
		backoff.Wait(ctx)
		if ctx.Err() != nil {
			return errors.New("cancelled")
		}
	}

	s.mcu = mcu

	go s.run()

	return nil
}

func (s *ProxyServer) run() {
	updateLoadTicker := time.NewTicker(updateLoadInterval)
	expireSessionsTicker := time.NewTicker(expireSessionsInterval)
loop:
	for {
		select {
		case <-updateLoadTicker.C:
			if s.stopped.Load() {
				break loop
			}
			s.updateLoad()
		case <-expireSessionsTicker.C:
			if s.stopped.Load() {
				break loop
			}
			s.expireSessions()
		}
	}
}

func (s *ProxyServer) newLoadEvent(load uint64, incoming api.Bandwidth, outgoing api.Bandwidth) *proxy.ServerMessage {
	msg := &proxy.ServerMessage{
		Type: "event",
		Event: &proxy.EventServerMessage{
			Type: "update-load",
			Load: load,
		},
	}
	maxIncoming := s.maxIncoming.Load()
	maxOutgoing := s.maxOutgoing.Load()
	if maxIncoming > 0 || maxOutgoing > 0 || incoming != 0 || outgoing != 0 {
		msg.Event.Bandwidth = &proxy.EventServerBandwidth{
			Received: incoming,
			Sent:     outgoing,
		}
		if maxIncoming > 0 {
			value := float64(incoming) / float64(maxIncoming) * 100
			msg.Event.Bandwidth.Incoming = &value
		}
		if maxOutgoing > 0 {
			value := float64(outgoing) / float64(maxOutgoing) * 100
			msg.Event.Bandwidth.Outgoing = &value
		}
	}
	return msg
}

func (s *ProxyServer) updateLoad() {
	load, incoming, outgoing := s.GetClientsLoad()
	oldLoad := s.load.Swap(load)
	oldIncoming := s.currentIncoming.Swap(incoming)
	oldOutgoing := s.currentOutgoing.Swap(outgoing)
	if oldLoad == load && oldIncoming == incoming && oldOutgoing == outgoing {
		return
	}

	statsLoadCurrent.Set(float64(load))
	s.sendLoadToAll(load, incoming, outgoing)
}

func (s *ProxyServer) sendLoadToAll(load uint64, incoming api.Bandwidth, outgoing api.Bandwidth) {
	if s.shutdownScheduled.Load() {
		// Server is scheduled to shutdown, no need to update clients with current load.
		return
	}

	msg := s.newLoadEvent(load, incoming, outgoing)
	s.IterateSessions(func(session *ProxySession) {
		session.queueMessage(msg)
	})
}

func (s *ProxyServer) getExpiredSessions() []*ProxySession {
	var expired []*ProxySession
	s.IterateSessions(func(session *ProxySession) {
		if session.IsExpired() {
			expired = append(expired, session)
		}
	})
	return expired
}

func (s *ProxyServer) expireSessions() {
	expired := s.getExpiredSessions()
	if len(expired) == 0 {
		return
	}

	s.sessionsLock.Lock()
	defer s.sessionsLock.Unlock()
	for _, session := range expired {
		if !session.IsExpired() {
			// Session was used while waiting for the lock.
			continue
		}

		s.logger.Printf("Delete expired session %s", session.PublicId())
		s.deleteSessionLocked(session.Sid())
	}
}

func (s *ProxyServer) Stop() {
	if !s.stopped.CompareAndSwap(false, true) {
		return
	}

	if s.mcu != nil {
		s.mcu.Stop()
	}
	s.tokens.Close()
}

func (s *ProxyServer) ShutdownChannel() <-chan struct{} {
	return s.shutdownChannel
}

func (s *ProxyServer) ScheduleShutdown() {
	if !s.shutdownScheduled.CompareAndSwap(false, true) {
		return
	}

	msg := &proxy.ServerMessage{
		Type: "event",
		Event: &proxy.EventServerMessage{
			Type: "shutdown-scheduled",
		},
	}
	s.IterateSessions(func(session *ProxySession) {
		session.queueMessage(msg)
	})

	if !s.HasClients() {
		go close(s.shutdownChannel)
	}
}

func loadCountry(config *goconf.ConfigFile) (geoip.Country, error) {
	countryString, _ := config.GetString("app", "country")
	country := geoip.Country(strings.ToUpper(countryString))
	if country != "" && !geoip.IsValidCountry(country) {
		return "", fmt.Errorf("invalid country: %s", country)
	}
	return country, nil
}

func logCountry(logger log.Logger, country geoip.Country) {
	if country != "" {
		logger.Printf("Sending %s as country information", country)
	} else {
		logger.Printf("Not sending country information")
	}
}

func (s *ProxyServer) setCountry(country geoip.Country) {
	s.welcomeMsg.Store(&api.WelcomeServerMessage{
		Version:  s.version,
		Country:  country,
		Features: defaultProxyFeatures,
	})
}

// reloadCountry updates the country sent to new sessions. Existing sessions
// will receive the updated country when they reconnect or resume.
func (s *ProxyServer) reloadCountry(config *goconf.ConfigFile) {
	country, err := loadCountry(config)
	if err != nil {
		s.logger.Printf("Could not reload country, keeping existing: %s", err)
		return
	}

	if s.welcomeMsg.Load().Country == country {
		return
	}

	s.setCountry(country)
	logCountry(s.logger, country)
}

func (s *ProxyServer) loadConfig(config *goconf.ConfigFile, fromReload bool) error {
	debug, _ := config.GetBool("app", "debug")
	if prev := s.debug.Swap(debug); !fromReload || prev != debug {
		if debug {
			s.logger.Println("Debug handlers in \"/debug/pprof\" are enabled")
		} else if fromReload {
			s.logger.Println("Debug handlers in \"/debug/pprof\" are disabled")
		}
	}

	statsAllowed, _ := config.GetString("stats", "allowed_ips")
	if statsAllowedIps, err := container.ParseIPList(statsAllowed); err == nil {
		if !statsAllowedIps.Empty() {
			s.logger.Printf("Only allowing access to the stats endpoint from %s", statsAllowed)
		} else {
			statsAllowedIps = container.DefaultAllowedIPs()
			s.logger.Printf("No IPs configured for the stats endpoint, only allowing access from %s", statsAllowedIps)
		}
		s.statsAllowedIps.Store(statsAllowedIps)
	} else if fromReload {
		s.logger.Printf("Error parsing allowed stats ips from \"%s\": %s", statsAllowedIps, err)
	} else {
		return fmt.Errorf("error parsing allowed stats ips from \"%s\": %w", statsAllowedIps, err)
	}

	trustedProxies, _ := config.GetString("app", "trustedproxies")
	if trustedProxiesIps, err := container.ParseIPList(trustedProxies); err == nil {
		if !trustedProxiesIps.Empty() {
			s.logger.Printf("Trusted proxies: %s", trustedProxiesIps)
		} else {
			trustedProxiesIps = client.DefaultTrustedProxies
			s.logger.Printf("No trusted proxies configured, only allowing for %s", trustedProxiesIps)
		}
		s.trustedProxies.Store(trustedProxiesIps)
	} else if fromReload {
		s.logger.Printf("Error parsing trusted proxies from \"%s\": %s", trustedProxies, err)
	} else {
		return fmt.Errorf("error parsing trusted proxies ips from \"%s\": %w", trustedProxies, err)
	}

	timeouts := client.LoadTimeouts(s.logger, config, "http", client.Timeouts{})
	if prev := s.timeouts.Swap(&timeouts); prev == nil || *prev != timeouts {
		s.logger.Printf("Using ping interval of %s, read timeout of %s and write timeout of %s for websocket connections", timeouts.PingInterval, timeouts.ReadTimeout, timeouts.WriteTimeout)
	}

	mcuTimeoutSeconds, _ := config.GetInt("mcu", "timeout")
	if mcuTimeoutSeconds <= 0 {
		mcuTimeoutSeconds = defaultMcuTimeoutSeconds
	}
	mcuTimeout := time.Duration(mcuTimeoutSeconds) * time.Second
	if prev := time.Duration(s.mcuTimeout.Swap(int64(mcuTimeout))); prev != mcuTimeout {
		s.logger.Printf("Using a timeout of %s for MCU requests", mcuTimeout)
	}

	remoteTimeouts := client.LoadTimeouts(s.logger, config, "mcu", client.Timeouts{})
	if prev := s.remoteTimeouts.Swap(&remoteTimeouts); prev == nil || *prev != remoteTimeouts {
		s.logger.Printf("Using ping interval of %s, read timeout of %s and write timeout of %s for connections to remote proxies", remoteTimeouts.PingInterval, remoteTimeouts.ReadTimeout, remoteTimeouts.WriteTimeout)
	}

	maxIncoming, maxOutgoing := getTargetBandwidths(s.logger, config)
	oldIncoming := s.maxIncoming.Swap(maxIncoming)
	oldOutgoing := s.maxOutgoing.Swap(maxOutgoing)
	if fromReload && (oldIncoming != maxIncoming || oldOutgoing != maxOutgoing) {
		// Notify sessions about updated load / bandwidth usage.
		go s.sendLoadToAll(s.load.Load(), s.currentIncoming.Load(), s.currentOutgoing.Load())
	}

	return nil
}

func (s *ProxyServer) getTimeouts() client.Timeouts {
	return *s.timeouts.Load()
}

func (s *ProxyServer) getMcuTimeout() time.Duration {
	return time.Duration(s.mcuTimeout.Load())
}

func (s *ProxyServer) getRemoteTimeouts() client.Timeouts {
	return *s.remoteTimeouts.Load()
}

type remoteToken struct {
	id  string
	key *rsa.PrivateKey
}

// loadRemoteToken returns the token to use for remote streams or nil if
// remote streams are not configured.
func loadRemoteToken(config *goconf.ConfigFile) (*remoteToken, error) {
	tokenId, _ := config.GetString("app", "token_id")
	if tokenId == "" {
		return nil, nil
	}

	tokenKeyFilename, _ := config.GetString("app", "token_key")
	if tokenKeyFilename == "" {
		return nil, errors.New("no token key configured")
	}
	tokenKeyData, err := os.ReadFile(tokenKeyFilename)
	if err != nil {
		return nil, fmt.Errorf("could not read private key from %s: %s", tokenKeyFilename, err)
	}
	tokenKey, err := jwt.ParseRSAPrivateKeyFromPEM(tokenKeyData)
	if err != nil {
		return nil, fmt.Errorf("could not parse private key from %s: %s", tokenKeyFilename, err)
	}

	return &remoteToken{
		id:  tokenId,
		key: tokenKey,
	}, nil
}

func getRemoteSkipVerify(logger log.Logger, config *goconf.ConfigFile) bool {
	if config.HasOption("app", "skipverify") {
		skipVerify, _ := config.GetBool("app", "skipverify")
		return skipVerify
	}

	// Compatibility: older versions read the value from the "backend" section.
	if config.HasOption("backend", "skipverify") {
		logger.Println("WARNING: Configuring \"skipverify\" in section \"backend\" is deprecated, use section \"app\" instead")
		skipVerify, _ := config.GetBool("backend", "skipverify")
		return skipVerify
	}

	return false
}

// loadRemoteTlsConfig loads the TLS configuration for connections to remote
// proxies and returns true if it changed.
func (s *ProxyServer) loadRemoteTlsConfig(config *goconf.ConfigFile, fromReload bool) bool {
	skipVerify := getRemoteSkipVerify(s.logger, config)
	if prev := s.remoteTlsConfig.Load(); fromReload && (prev != nil) == skipVerify {
		return false
	}

	if skipVerify {
		s.logger.Println("WARNING: Remote stream requests verification is disabled!")
		s.remoteTlsConfig.Store(&tls.Config{
			InsecureSkipVerify: true,
		})
	} else {
		if fromReload {
			s.logger.Println("Remote stream requests verification is enabled")
		}
		s.remoteTlsConfig.Store(nil)
	}
	return true
}

func (s *ProxyServer) reloadRemoteTlsConfig(config *goconf.ConfigFile) {
	if s.remoteToken.Load() == nil {
		// Remote streams were not enabled on startup.
		return
	}

	if !s.loadRemoteTlsConfig(config, true) {
		return
	}

	tlsConfig := s.remoteTlsConfig.Load()

	s.remoteConnectionsLock.Lock()
	defer s.remoteConnectionsLock.Unlock()
	for _, conn := range s.remoteConnections {
		conn.setTlsConfig(tlsConfig)
	}
}

func loadRemoteHostname(config *goconf.ConfigFile) (string, error) {
	hostname, _ := config.GetString("app", "hostname")
	if hostname == "" {
		var err error
		if hostname, err = GetLocalIP(); err != nil {
			return "", fmt.Errorf("could not get local ip: %w", err)
		}
	}
	return hostname, nil
}

func logRemoteHostname(logger log.Logger, hostname string) {
	if hostname == "" {
		logger.Printf("WARNING: Could not determine hostname for remote streams, will be disabled. Please configure manually.")
	} else {
		logger.Printf("Using \"%s\" as hostname for remote streams", hostname)
	}
}

func (s *ProxyServer) getRemoteHostname() string {
	if hostname := s.remoteHostname.Load(); hostname != nil {
		return *hostname
	}
	return ""
}

func (s *ProxyServer) reloadRemoteHostname(config *goconf.ConfigFile) {
	if s.remoteToken.Load() == nil {
		// Remote streams were not enabled on startup.
		return
	}

	hostname, err := loadRemoteHostname(config)
	if err != nil {
		s.logger.Printf("Could not reload hostname for remote streams, keeping existing: %s", err)
		return
	}

	if prev := s.remoteHostname.Swap(&hostname); prev == nil || *prev != hostname {
		logRemoteHostname(s.logger, hostname)
	}
}

func (s *ProxyServer) reloadRemoteToken(config *goconf.ConfigFile) {
	if s.remoteToken.Load() == nil {
		// Remote streams were not enabled on startup.
		return
	}

	token, err := loadRemoteToken(config)
	if err != nil {
		s.logger.Printf("Could not reload token for remote streams, keeping existing: %s", err)
		return
	} else if token == nil {
		s.logger.Printf("No token id configured for remote streams, keeping existing")
		return
	}

	s.remoteToken.Store(token)

	s.remoteConnectionsLock.Lock()
	defer s.remoteConnectionsLock.Unlock()
	for _, conn := range s.remoteConnections {
		conn.setToken(token.id, token.key)
	}
}

func (s *ProxyServer) Reload(config *goconf.ConfigFile) {
	if err := s.loadConfig(config, true); err != nil {
		s.logger.Printf("Error reloading configuration: %s", err)
	}

	s.reloadCountry(config)
	s.reloadRemoteToken(config)
	s.reloadRemoteTlsConfig(config)
	s.reloadRemoteHostname(config)

	s.tokens.Reload(config)
	s.mcu.Reload(config)
}

func (s *ProxyServer) setCommonHeaders(f func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "nextcloud-spreed-signaling-proxy/"+s.version)
		w.Header().Set("X-Spreed-Signaling-Features", strings.Join(s.welcomeMsg.Load().Features, ", "))
		f(w, r)
	}
}

func (s *ProxyServer) welcomeHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, s.welcomeMessage) // nolint
}

func (s *ProxyServer) proxyHandler(w http.ResponseWriter, r *http.Request) {
	s.handlersActive.Add(1)
	defer s.handlersActive.Add(-1)

	addr := client.GetRealUserIP(r, s.trustedProxies.Load())
	header := http.Header{}
	header.Set("Server", "nextcloud-spreed-signaling-proxy/"+s.version)
	header.Set("X-Spreed-Signaling-Features", strings.Join(s.welcomeMsg.Load().Features, ", "))
	conn, err := s.upgrader.Upgrade(w, r, header)
	if err != nil {
		s.logger.Printf("Could not upgrade request from %s: %s", addr, err)
		return
	}

	agent := r.Header.Get("User-Agent")
	ctx := log.NewLoggerContext(r.Context(), s.logger)
	if conn.Subprotocol() == janus.EventsSubprotocol {
		janus.RunEventsHandler(ctx, s.mcu, conn, addr, agent)
		return
	}

	client, err := NewProxyClient(ctx, s, conn, addr, agent)
	if err != nil {
		s.logger.Printf("Could not create client for %s: %s", addr, err)
		return
	}

	s.handlersActive.Add(1)
	go func() {
		defer s.handlersActive.Add(-1)
		client.WritePump()
	}()
	client.ReadPump()
}

func (s *ProxyServer) clientClosed(client *ProxyClient) {
	s.logger.Printf("Connection from %s closed", client.RemoteAddr())
}

func (s *ProxyServer) onMcuConnected() {
	s.logger.Printf("Connection to %s established", s.url)
	msg := &proxy.ServerMessage{
		Type: "event",
		Event: &proxy.EventServerMessage{
			Type: "backend-connected",
		},
	}

	s.IterateSessions(func(session *ProxySession) {
		session.queueMessage(msg)
	})
}

func (s *ProxyServer) onMcuDisconnected() {
	if s.stopped.Load() {
		// Shutting down, no need to notify.
		return
	}

	s.logger.Printf("Connection to %s lost", s.url)
	msg := &proxy.ServerMessage{
		Type: "event",
		Event: &proxy.EventServerMessage{
			Type: "backend-disconnected",
		},
	}

	s.IterateSessions(func(session *ProxySession) {
		// Don't block notifying other sessions if a client is slow.
		session.execute(func() {
			session.sendMessage(msg)
			session.NotifyDisconnected()
		})
	})
}

func (s *ProxyServer) sendCurrentLoad(session *ProxySession) {
	msg := s.newLoadEvent(s.load.Load(), s.currentIncoming.Load(), s.currentOutgoing.Load())
	session.sendMessage(msg)
}

func (s *ProxyServer) sendShutdownScheduled(session *ProxySession) {
	msg := &proxy.ServerMessage{
		Type: "event",
		Event: &proxy.EventServerMessage{
			Type: "shutdown-scheduled",
		},
	}
	session.sendMessage(msg)
}

func (s *ProxyServer) processMessage(client *ProxyClient, data []byte) {
	if proxyDebugMessages {
		s.logger.Printf("Message: %s", string(data))
	}
	var message proxy.ClientMessage
	if err := message.UnmarshalJSON(data); err != nil {
		if session := client.GetSession(); session != nil {
			s.logger.Printf("Error decoding message from client %s: %v", session.PublicId(), err)
		} else {
			s.logger.Printf("Error decoding message from %s: %v", client.RemoteAddr(), err)
		}
		client.SendError(InvalidFormat)
		return
	}

	if err := message.CheckValid(); err != nil {
		if session := client.GetSession(); session != nil {
			s.logger.Printf("Invalid message %+v from client %s: %v", message, session.PublicId(), err)
		} else {
			s.logger.Printf("Invalid message %+v from %s: %v", message, client.RemoteAddr(), err)
		}
		client.SendMessage(message.NewErrorServerMessage(InvalidFormat))
		return
	}

	session := client.GetSession()
	if session == nil {
		if message.Type != "hello" {
			client.SendMessage(message.NewErrorServerMessage(HelloExpected))
			return
		}

		var session *ProxySession
		if resumeId := api.PublicSessionId(message.Hello.ResumeId); resumeId != "" {
			if data, err := s.cookie.DecodePublic(resumeId); err == nil {
				session = s.GetSession(data.Sid)
			}

			if session == nil || resumeId != session.PublicId() {
				client.SendMessage(message.NewErrorServerMessage(NoSuchSession))
				return
			}

			s.logger.Printf("Resumed session %s", session.PublicId())
			session.MarkUsed()
			if s.shutdownScheduled.Load() {
				s.sendShutdownScheduled(session)
			} else {
				s.sendCurrentLoad(session)
			}
			statsSessionsResumedTotal.Inc()
		} else {
			var err error
			if session, err = s.NewSession(message.Hello); err != nil {
				if e, ok := err.(*api.Error); ok {
					client.SendMessage(message.NewErrorServerMessage(e))
				} else {
					client.SendMessage(message.NewWrappedErrorServerMessage(err))
				}
				return
			}
		}

		prev := session.SetClient(client)
		if prev != nil {
			msg := &proxy.ServerMessage{
				Type: "bye",
				Bye: &proxy.ByeServerMessage{
					Reason: "session_resumed",
				},
			}
			prev.SendMessage(msg)
		}
		response := &proxy.ServerMessage{
			Id:   message.Id,
			Type: "hello",
			Hello: &proxy.HelloServerMessage{
				Version:   api.HelloVersionV1,
				SessionId: session.PublicId(),
				Server:    s.welcomeMsg.Load(),
			},
		}
		client.SendMessage(response)
		if s.shutdownScheduled.Load() {
			s.sendShutdownScheduled(session)
		} else {
			s.sendCurrentLoad(session)
		}
		return
	}

	ctx := context.WithValue(session.Context(), ContextKeySession, session)
	session.MarkUsed()

	switch message.Type {
	case "command":
		s.processCommand(ctx, client, session, &message)
	case "payload":
		s.processPayload(ctx, client, session, &message)
	case "bye":
		s.processBye(ctx, client, session, &message)
	default:
		session.sendMessage(message.NewErrorServerMessage(UnsupportedMessage))
	}
}

type emptyInitiator struct{}

func (i *emptyInitiator) Country() geoip.Country {
	return ""
}

type proxyRemotePublisher struct {
	proxy     *ProxyServer
	remoteUrl string
	// Hostname used when the stream was published.
	hostname atomic.Pointer[string]

	publisherId api.PublicSessionId
}

func (p *proxyRemotePublisher) PublisherId() api.PublicSessionId {
	return p.publisherId
}

func (p *proxyRemotePublisher) StartPublishing(ctx context.Context, publisher sfu.RemotePublisherProperties) error {
	hostname := p.proxy.getRemoteHostname()
	conn, err := p.proxy.getRemoteConnection(p.remoteUrl)
	if err != nil {
		return err
	}

	if _, err := conn.RequestMessage(ctx, &proxy.ClientMessage{
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:     "publish-remote",
			ClientId: string(p.publisherId),
			Hostname: hostname,
			Port:     publisher.Port(),
			RtcpPort: publisher.RtcpPort(),
		},
	}); err != nil {
		return err
	}

	p.hostname.Store(&hostname)
	return nil
}

func (p *proxyRemotePublisher) StopPublishing(ctx context.Context, publisher sfu.RemotePublisherProperties) error {
	defer p.proxy.removeRemotePublisher(p)

	// The remote proxy identifies the stream by the hostname it was published
	// with, which might be different from the current one after a reload.
	var hostname string
	if h := p.hostname.Load(); h != nil {
		hostname = *h
	} else {
		hostname = p.proxy.getRemoteHostname()
	}

	conn, err := p.proxy.getRemoteConnection(p.remoteUrl)
	if err != nil {
		return err
	}

	if _, err := conn.RequestMessage(ctx, &proxy.ClientMessage{
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:     "unpublish-remote",
			ClientId: string(p.publisherId),
			Hostname: hostname,
			Port:     publisher.Port(),
			RtcpPort: publisher.RtcpPort(),
		},
	}); err != nil {
		return err
	}

	return nil
}

func (p *proxyRemotePublisher) GetStreams(ctx context.Context) ([]sfu.PublisherStream, error) {
	conn, err := p.proxy.getRemoteConnection(p.remoteUrl)
	if err != nil {
		return nil, err
	}

	response, err := conn.RequestMessage(ctx, &proxy.ClientMessage{
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:     "get-publisher-streams",
			ClientId: string(p.publisherId),
		},
	})
	if err != nil {
		return nil, err
	} else if response.Command == nil {
		return nil, fmt.Errorf("unsupported response %+v from %s", response, p.remoteUrl)
	}

	return response.Command.Streams, nil
}

func (s *ProxyServer) addRemotePublisher(publisher *proxyRemotePublisher) {
	s.remoteConnectionsLock.Lock()
	defer s.remoteConnectionsLock.Unlock()

	publishers, found := s.remotePublishers[publisher.remoteUrl]
	if !found {
		publishers = make(map[*proxyRemotePublisher]bool)
		s.remotePublishers[publisher.remoteUrl] = publishers
	}

	publishers[publisher] = true
	s.logger.Printf("Add remote publisher to %s", publisher.remoteUrl)
}

func (s *ProxyServer) hasRemotePublishers() bool {
	s.remoteConnectionsLock.Lock()
	defer s.remoteConnectionsLock.Unlock()

	return len(s.remotePublishers) > 0
}

func (s *ProxyServer) removeRemotePublisher(publisher *proxyRemotePublisher) {
	s.remoteConnectionsLock.Lock()
	defer s.remoteConnectionsLock.Unlock()

	s.logger.Printf("Removing remote publisher to %s", publisher.remoteUrl)
	publishers, found := s.remotePublishers[publisher.remoteUrl]
	if !found {
		return
	}

	delete(publishers, publisher)
	if len(publishers) > 0 {
		return
	}

	delete(s.remotePublishers, publisher.remoteUrl)
	if conn, found := s.remoteConnections[publisher.remoteUrl]; found {
		delete(s.remoteConnections, publisher.remoteUrl)
		if err := conn.Close(); err != nil {
			s.logger.Printf("Error closing remote connection to %s: %s", publisher.remoteUrl, err)
		} else {
			s.logger.Printf("Remote connection to %s closed", publisher.remoteUrl)
		}
	}
}

func (s *ProxyServer) processCommand(ctx context.Context, client *ProxyClient, session *ProxySession, message *proxy.ClientMessage) {
	cmd := message.Command

	statsCommandMessagesTotal.WithLabelValues(getCommandTypeLabel(cmd.Type)).Inc()

	switch cmd.Type {
	case "create-publisher":
		if s.shutdownScheduled.Load() {
			session.sendMessage(message.NewErrorServerMessage(ShutdownScheduled))
			return
		}

		ctx2, cancel := context.WithTimeout(ctx, s.getMcuTimeout())
		defer cancel()

		id := uuid.New().String()
		settings := cmd.PublisherSettings
		if settings == nil {
			settings = &sfu.NewPublisherSettings{
				Bitrate:    cmd.Bitrate,    // nolint
				MediaTypes: cmd.MediaTypes, // nolint
			}
		}
		publisher, err := s.mcu.NewPublisher(ctx2, session, api.PublicSessionId(id), cmd.Sid, cmd.StreamType, *settings, &emptyInitiator{})
		if err == context.DeadlineExceeded {
			s.logger.Printf("Timeout while creating %s publisher %s for %s", cmd.StreamType, id, session.PublicId())
			session.sendMessage(message.NewErrorServerMessage(TimeoutCreatingPublisher))
			return
		} else if err != nil {
			s.logger.Printf("Error while creating %s publisher %s for %s: %s", cmd.StreamType, id, session.PublicId(), err)
			session.sendMessage(message.NewWrappedErrorServerMessage(err))
			return
		}

		s.logger.Printf("Created %s publisher %s as %s for %s", cmd.StreamType, publisher.Id(), id, session.PublicId())
		session.StorePublisher(ctx, id, publisher)
		s.StoreClient(id, publisher)

		response := &proxy.ServerMessage{
			Id:   message.Id,
			Type: "command",
			Command: &proxy.CommandServerMessage{
				Id:      id,
				Bitrate: publisher.MaxBitrate(),
			},
		}
		session.sendMessage(response)
		statsPublishersCurrent.WithLabelValues(string(cmd.StreamType)).Inc()
		statsPublishersTotal.WithLabelValues(string(cmd.StreamType)).Inc()
	case "create-subscriber":
		id := uuid.New().String()
		publisherId := cmd.PublisherId
		var subscriber sfu.Subscriber
		var err error

		handleCreateError := func(err error) {
			if err == context.DeadlineExceeded {
				s.logger.Printf("Timeout while creating %s subscriber on %s for %s", cmd.StreamType, publisherId, session.PublicId())
				session.sendMessage(message.NewErrorServerMessage(TimeoutCreatingSubscriber))
				return
			} else if errors.Is(err, janus.ErrRemoteStreamsNotSupported) {
				session.sendMessage(message.NewErrorServerMessage(RemoteSubscribersNotSupported))
				return
			}

			s.logger.Printf("Error while creating %s subscriber on %s for %s: %s", cmd.StreamType, publisherId, session.PublicId(), err)
			session.sendMessage(message.NewWrappedErrorServerMessage(err))
		}

		if cmd.RemoteUrl != "" {
			if s.remoteToken.Load() == nil || s.getRemoteHostname() == "" {
				session.sendMessage(message.NewErrorServerMessage(RemoteSubscribersNotSupported))
				return
			}

			remoteMcu, ok := s.mcu.(sfu.RemoteSfu)
			if !ok {
				session.sendMessage(message.NewErrorServerMessage(RemoteSubscribersNotSupported))
				return
			}

			claims, _, err := s.parseToken(cmd.RemoteToken)
			if err != nil {
				if e, ok := err.(*api.Error); ok {
					client.SendMessage(message.NewErrorServerMessage(e))
				} else {
					client.SendMessage(message.NewWrappedErrorServerMessage(err))
				}
				return
			}

			if claims.Subject != string(publisherId) {
				session.sendMessage(message.NewErrorServerMessage(TokenAuthFailed))
				return
			}

			subCtx, cancel := context.WithTimeout(ctx, remotePublisherTimeout)
			defer cancel()

			s.logger.Printf("Creating remote subscriber for %s on %s", publisherId, cmd.RemoteUrl)

			controller := &proxyRemotePublisher{
				proxy:       s,
				remoteUrl:   cmd.RemoteUrl,
				publisherId: publisherId,
			}

			// Register the controller before creating the publisher, so the remote
			// connection that might get created while doing so is not closed by
			// a concurrent request and will be closed if creating fails.
			s.addRemotePublisher(controller)

			var publisher sfu.RemotePublisher
			publisher, err = remoteMcu.NewRemotePublisher(subCtx, session, controller, cmd.StreamType)
			if err != nil {
				// Also closes the remote connection if it is no longer used.
				s.removeRemotePublisher(controller)
				handleCreateError(err)
				return
			}

			if publisher.Controller() != controller {
				// An existing publisher (with its own controller) is used, so the
				// controller of this request will never be stopped.
				s.removeRemotePublisher(controller)
			}

			defer func() {
				go publisher.Close(context.Background())
			}()

			subscriber, err = remoteMcu.NewRemoteSubscriber(subCtx, session, publisher)
			if err != nil {
				handleCreateError(err)
				return
			}

			s.logger.Printf("Created remote %s subscriber %s as %s for %s on %s", cmd.StreamType, subscriber.Id(), id, session.PublicId(), cmd.RemoteUrl)
		} else {
			ctx2, cancel := context.WithTimeout(ctx, s.getMcuTimeout())
			defer cancel()

			subscriber, err = s.mcu.NewSubscriber(ctx2, session, publisherId, cmd.StreamType, &emptyInitiator{})
			if err != nil {
				handleCreateError(err)
				return
			}

			s.logger.Printf("Created %s subscriber %s as %s for %s", cmd.StreamType, subscriber.Id(), id, session.PublicId())
		}

		session.StoreSubscriber(ctx, id, subscriber)
		s.StoreClient(id, subscriber)

		response := &proxy.ServerMessage{
			Id:   message.Id,
			Type: "command",
			Command: &proxy.CommandServerMessage{
				Id:  id,
				Sid: subscriber.Sid(),
			},
		}
		session.sendMessage(response)
		statsSubscribersCurrent.WithLabelValues(string(cmd.StreamType)).Inc()
		statsSubscribersTotal.WithLabelValues(string(cmd.StreamType)).Inc()
	case "delete-publisher":
		client := s.GetClient(cmd.ClientId)
		if client == nil {
			session.sendMessage(message.NewErrorServerMessage(UnknownClient))
			return
		}

		publisher, ok := client.(sfu.Publisher)
		if !ok {
			session.sendMessage(message.NewErrorServerMessage(UnknownClient))
			return
		}

		if session.DeletePublisher(publisher) == "" {
			session.sendMessage(message.NewErrorServerMessage(UnknownClient))
			return
		}

		if s.DeleteClient(cmd.ClientId, client) {
			statsPublishersCurrent.WithLabelValues(string(client.StreamType())).Dec()
		}

		go func() {
			s.logger.Printf("Closing %s publisher %s as %s", client.StreamType(), client.Id(), cmd.ClientId)
			client.Close(context.Background())
		}()

		response := &proxy.ServerMessage{
			Id:   message.Id,
			Type: "command",
			Command: &proxy.CommandServerMessage{
				Id: cmd.ClientId,
			},
		}
		session.sendMessage(response)
	case "delete-subscriber":
		client := s.GetClient(cmd.ClientId)
		if client == nil {
			session.sendMessage(message.NewErrorServerMessage(UnknownClient))
			return
		}

		subscriber, ok := client.(sfu.Subscriber)
		if !ok {
			session.sendMessage(message.NewErrorServerMessage(UnknownClient))
			return
		}

		if session.DeleteSubscriber(subscriber) == "" {
			session.sendMessage(message.NewErrorServerMessage(UnknownClient))
			return
		}

		if s.DeleteClient(cmd.ClientId, client) {
			statsSubscribersCurrent.WithLabelValues(string(client.StreamType())).Dec()
		}

		go func() {
			s.logger.Printf("Closing %s subscriber %s as %s", client.StreamType(), client.Id(), cmd.ClientId)
			client.Close(context.Background())
		}()

		response := &proxy.ServerMessage{
			Id:   message.Id,
			Type: "command",
			Command: &proxy.CommandServerMessage{
				Id: cmd.ClientId,
			},
		}
		session.sendMessage(response)
	case "publish-remote":
		client := s.GetClient(cmd.ClientId)
		if client == nil {
			session.sendMessage(message.NewErrorServerMessage(UnknownClient))
			return
		}

		publisher, ok := client.(sfu.RemoteAwarePublisher)
		if !ok {
			session.sendMessage(message.NewErrorServerMessage(UnknownClient))
			return
		}

		ctx2, cancel := context.WithTimeout(ctx, s.getMcuTimeout())
		defer cancel()

		if err := publisher.PublishRemote(ctx2, session.PublicId(), cmd.Hostname, cmd.Port, cmd.RtcpPort); err != nil {
			if je, ok := internal.AsErrorType[*janusapi.ErrorMsg](err); !ok || je.Err.Code != janusapi.JANUS_VIDEOROOM_ERROR_ID_EXISTS {
				s.logger.Printf("Error publishing %s %s to remote %s (port=%d, rtcpPort=%d): %s", publisher.StreamType(), cmd.ClientId, cmd.Hostname, cmd.Port, cmd.RtcpPort, err)
				session.sendMessage(message.NewWrappedErrorServerMessage(err))
				return
			}

			ctx2, cancel = context.WithTimeout(ctx, s.getMcuTimeout())
			defer cancel()

			if err := publisher.UnpublishRemote(ctx2, session.PublicId(), cmd.Hostname, cmd.Port, cmd.RtcpPort); err != nil {
				s.logger.Printf("Error unpublishing old %s %s to remote %s (port=%d, rtcpPort=%d): %s", publisher.StreamType(), cmd.ClientId, cmd.Hostname, cmd.Port, cmd.RtcpPort, err)
				session.sendMessage(message.NewWrappedErrorServerMessage(err))
				return
			}

			ctx2, cancel = context.WithTimeout(ctx, s.getMcuTimeout())
			defer cancel()

			if err := publisher.PublishRemote(ctx2, session.PublicId(), cmd.Hostname, cmd.Port, cmd.RtcpPort); err != nil {
				s.logger.Printf("Error publishing %s %s to remote %s (port=%d, rtcpPort=%d): %s", publisher.StreamType(), cmd.ClientId, cmd.Hostname, cmd.Port, cmd.RtcpPort, err)
				session.sendMessage(message.NewWrappedErrorServerMessage(err))
				return
			}
		}

		session.AddRemotePublisher(publisher, cmd.Hostname, cmd.Port, cmd.RtcpPort)
		response := &proxy.ServerMessage{
			Id:   message.Id,
			Type: "command",
			Command: &proxy.CommandServerMessage{
				Id: cmd.ClientId,
			},
		}
		session.sendMessage(response)
	case "unpublish-remote":
		client := s.GetClient(cmd.ClientId)
		if client == nil {
			session.sendMessage(message.NewErrorServerMessage(UnknownClient))
			return
		}

		publisher, ok := client.(sfu.RemoteAwarePublisher)
		if !ok {
			session.sendMessage(message.NewErrorServerMessage(UnknownClient))
			return
		}

		ctx2, cancel := context.WithTimeout(ctx, s.getMcuTimeout())
		defer cancel()

		if err := publisher.UnpublishRemote(ctx2, session.PublicId(), cmd.Hostname, cmd.Port, cmd.RtcpPort); err != nil {
			s.logger.Printf("Error unpublishing %s %s from remote %s: %s", publisher.StreamType(), cmd.ClientId, cmd.Hostname, err)
			session.sendMessage(message.NewWrappedErrorServerMessage(err))
			return
		}

		session.RemoveRemotePublisher(publisher, cmd.Hostname, cmd.Port, cmd.RtcpPort)

		response := &proxy.ServerMessage{
			Id:   message.Id,
			Type: "command",
			Command: &proxy.CommandServerMessage{
				Id: cmd.ClientId,
			},
		}
		session.sendMessage(response)
	case "get-publisher-streams":
		client := s.GetClient(cmd.ClientId)
		if client == nil {
			session.sendMessage(message.NewErrorServerMessage(UnknownClient))
			return
		}

		publisher, ok := client.(sfu.PublisherWithStreams)
		if !ok {
			session.sendMessage(message.NewErrorServerMessage(UnknownClient))
			return
		}

		streamsCtx, cancel := context.WithTimeout(ctx, s.getMcuTimeout())
		defer cancel()

		streams, err := publisher.GetStreams(streamsCtx)
		if err != nil {
			s.logger.Printf("Could not get streams of publisher %s: %s", publisher.Id(), err)
			session.sendMessage(message.NewWrappedErrorServerMessage(err))
			return
		}

		response := &proxy.ServerMessage{
			Id:   message.Id,
			Type: "command",
			Command: &proxy.CommandServerMessage{
				Id:      cmd.ClientId,
				Streams: streams,
			},
		}
		session.sendMessage(response)
	default:
		s.logger.Printf("Unsupported command %+v", message.Command)
		session.sendMessage(message.NewErrorServerMessage(UnsupportedCommand))
	}
}

func (s *ProxyServer) processPayload(ctx context.Context, client *ProxyClient, session *ProxySession, message *proxy.ClientMessage) {
	payload := message.Payload
	mcuClient := s.GetClient(payload.ClientId)
	if mcuClient == nil {
		session.sendMessage(message.NewErrorServerMessage(UnknownClient))
		return
	}

	statsPayloadMessagesTotal.WithLabelValues(getPayloadTypeLabel(payload.Type)).Inc()

	var mcuData *api.MessageClientMessageData
	switch payload.Type {
	case "offer":
		fallthrough
	case "answer":
		fallthrough
	case "selectStream":
		fallthrough
	case "candidate":
		mcuData = &api.MessageClientMessageData{
			RoomType: string(mcuClient.StreamType()),
			Type:     payload.Type,
			Sid:      payload.Sid,
			Payload:  payload.Payload,
		}
	case "endOfCandidates":
		// Ignore but confirm, not passed along to Janus anyway.
		session.sendMessage(&proxy.ServerMessage{
			Id:   message.Id,
			Type: "payload",
			Payload: &proxy.PayloadServerMessage{
				Type:     payload.Type,
				ClientId: payload.ClientId,
			},
		})
		return
	case "requestoffer":
		fallthrough
	case "sendoffer":
		mcuData = &api.MessageClientMessageData{
			RoomType: string(mcuClient.StreamType()),
			Type:     payload.Type,
			Sid:      payload.Sid,
		}
	default:
		session.sendMessage(message.NewErrorServerMessage(UnsupportedPayload))
		return
	}

	if err := mcuData.CheckValid(); err != nil {
		s.logger.Printf("Received invalid payload %+v for %s client %s: %s", mcuData, mcuClient.StreamType(), payload.ClientId, err)
		session.sendMessage(message.NewErrorServerMessage(UnsupportedPayload))
		return
	}

	ctx2, cancel := context.WithTimeout(ctx, s.getMcuTimeout())
	defer cancel()

	mcuClient.SendMessage(ctx2, nil, mcuData, func(err error, response api.StringMap) {
		var responseMsg *proxy.ServerMessage
		if errors.Is(err, api.ErrCandidateFiltered) {
			// Silently ignore filtered candidates.
			err = nil
		}

		if err != nil {
			s.logger.Printf("Error sending %+v to %s client %s: %s", mcuData, mcuClient.StreamType(), payload.ClientId, err)
			responseMsg = message.NewWrappedErrorServerMessage(err)
		} else {
			responseMsg = &proxy.ServerMessage{
				Id:   message.Id,
				Type: "payload",
				Payload: &proxy.PayloadServerMessage{
					Type:     payload.Type,
					ClientId: payload.ClientId,
					Payload:  response,
				},
			}
		}

		session.sendMessage(responseMsg)
	})
}

func (s *ProxyServer) processBye(ctx context.Context, client *ProxyClient, session *ProxySession, message *proxy.ClientMessage) {
	s.logger.Printf("Closing session %s", session.PublicId())
	s.DeleteSession(session.Sid())
}

func (s *ProxyServer) parseToken(tokenValue string) (*proxy.TokenClaims, string, error) {
	reason := "auth-failed"
	token, err := jwt.ParseWithClaims(tokenValue, &proxy.TokenClaims{}, func(token *jwt.Token) (any, error) {
		// Don't forget to validate the alg is what you expect:
		if _, ok := token.Method.(*jwt.SigningMethodRSA); !ok {
			s.logger.Printf("Unexpected signing method: %v", token.Header["alg"])
			reason = "unsupported-signing-method"
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}

		claims, ok := token.Claims.(*proxy.TokenClaims)
		if !ok {
			s.logger.Printf("Unsupported claims type: %+v", token.Claims)
			reason = "unsupported-claims"
			return nil, errors.New("unsupported claims type")
		}

		tokenKey, err := s.tokens.Get(claims.Issuer)
		if err != nil {
			s.logger.Printf("Could not get token for %s: %s", claims.Issuer, err)
			reason = "missing-issuer"
			return nil, err
		}

		if tokenKey == nil || tokenKey.key == nil {
			s.logger.Printf("Issuer %s is not supported", claims.Issuer)
			reason = "unsupported-issuer"
			return nil, errors.New("no key found for issuer")
		}

		return tokenKey.key, nil
	}, jwt.WithValidMethods([]string{
		jwt.SigningMethodRS256.Alg(),
		jwt.SigningMethodRS384.Alg(),
		jwt.SigningMethodRS512.Alg(),
	}), jwt.WithIssuedAt(), jwt.WithLeeway(tokenLeeway))
	if err != nil {
		if errors.Is(err, jwt.ErrTokenNotValidYet) || errors.Is(err, jwt.ErrTokenUsedBeforeIssued) {
			return nil, "not-valid-yet", TokenNotValidYet
		} else if errors.Is(err, jwt.ErrTokenExpired) {
			return nil, "expired", TokenExpired
		}

		return nil, reason, TokenAuthFailed
	}

	claims, ok := token.Claims.(*proxy.TokenClaims)
	if !ok || !token.Valid {
		return nil, "auth-failed", TokenAuthFailed
	}

	now := time.Now()
	minIssuedAt := now.Add(-(maxTokenAge + tokenLeeway))
	if issuedAt := claims.IssuedAt; issuedAt == nil || issuedAt.Before(minIssuedAt) {
		return nil, "expired", TokenExpired
	}

	return claims, "", nil
}

func (s *ProxyServer) NewSession(hello *proxy.HelloClientMessage) (*ProxySession, error) {
	if proxyDebugMessages {
		s.logger.Printf("Hello: %+v", hello)
	}

	claims, reason, err := s.parseToken(hello.Token)
	if err != nil {
		statsTokenErrorsTotal.WithLabelValues(reason).Inc()
		return nil, err
	}

	sid := s.sid.Add(1)
	for sid == 0 {
		sid = s.sid.Add(1)
	}

	sessionIdData := &session.SessionIdData{
		Sid:     sid,
		Created: time.Now().UnixMicro(),
	}

	encoded, err := s.cookie.EncodePublic(sessionIdData)
	if err != nil {
		return nil, err
	}

	s.logger.Printf("Created session %s for %+v", encoded, claims)
	session := NewProxySession(s, sid, encoded)
	s.StoreSession(sid, session)
	statsSessionsCurrent.Inc()
	statsSessionsTotal.Inc()
	return session, nil
}

func (s *ProxyServer) StoreSession(id uint64, session *ProxySession) {
	s.sessionsLock.Lock()
	defer s.sessionsLock.Unlock()
	s.sessions[id] = session
}

func (s *ProxyServer) GetSession(id uint64) *ProxySession {
	s.sessionsLock.RLock()
	defer s.sessionsLock.RUnlock()
	return s.sessions[id]
}

func (s *ProxyServer) GetSessionsCount() int64 {
	s.sessionsLock.RLock()
	defer s.sessionsLock.RUnlock()
	return int64(len(s.sessions))
}

// IterateSessions calls the function for all sessions. The sessions lock is not
// held while the function is called.
func (s *ProxyServer) IterateSessions(f func(*ProxySession)) {
	s.sessionsLock.RLock()
	sessions := slices.Collect(maps.Values(s.sessions))
	s.sessionsLock.RUnlock()

	for _, session := range sessions {
		f(session)
	}
}

func (s *ProxyServer) DeleteSession(id uint64) {
	s.sessionsLock.Lock()
	defer s.sessionsLock.Unlock()
	s.deleteSessionLocked(id)
}

// +checklocks:s.sessionsLock
func (s *ProxyServer) deleteSessionLocked(id uint64) {
	if session, found := s.sessions[id]; found {
		delete(s.sessions, id)
		s.sessionsLock.Unlock()
		defer s.sessionsLock.Lock()
		session.Close()
		statsSessionsCurrent.Dec()
	}
}

func (s *ProxyServer) StoreClient(id string, client sfu.Client) {
	s.clientsLock.Lock()
	defer s.clientsLock.Unlock()
	s.clients[id] = client
	s.clientIds[client.Id()] = id
}

func (s *ProxyServer) DeleteClient(id string, client sfu.Client) bool {
	s.clientsLock.Lock()
	defer s.clientsLock.Unlock()
	if _, found := s.clients[id]; !found {
		return false
	}

	delete(s.clients, id)
	delete(s.clientIds, client.Id())

	if len(s.clients) == 0 && s.shutdownScheduled.Load() {
		go close(s.shutdownChannel)
	}
	return true
}

func (s *ProxyServer) HasClients() bool {
	s.clientsLock.RLock()
	defer s.clientsLock.RUnlock()
	return len(s.clients) > 0
}

func (s *ProxyServer) GetClientsLoad() (load uint64, incoming api.Bandwidth, outgoing api.Bandwidth) {
	s.clientsLock.RLock()
	defer s.clientsLock.RUnlock()

	for _, c := range s.clients {
		// Use "current" bandwidth usage if supported.
		if bw, ok := c.(sfu.ClientWithBandwidth); ok {
			if bandwidth := bw.Bandwidth(); bandwidth != nil {
				incoming += bandwidth.Received
				outgoing += bandwidth.Sent
				continue
			}
		}

		bitrate := c.MaxBitrate()
		if _, ok := c.(sfu.Publisher); ok {
			incoming += bitrate
		} else if _, ok := c.(sfu.Subscriber); ok {
			outgoing += bitrate
		}
	}
	load = incoming.Bits() + outgoing.Bits()
	load = min(uint64(len(s.clients)), load/1024)
	return
}

func (s *ProxyServer) GetClient(id string) sfu.Client {
	s.clientsLock.RLock()
	defer s.clientsLock.RUnlock()
	return s.clients[id]
}

func (s *ProxyServer) GetPublisher(publisherId string) sfu.Publisher {
	s.clientsLock.RLock()
	defer s.clientsLock.RUnlock()
	for _, c := range s.clients {
		pub, ok := c.(sfu.Publisher)
		if !ok {
			continue
		}

		if pub.Id() == publisherId {
			return pub
		}
	}
	return nil
}

func (s *ProxyServer) GetClientId(client sfu.Client) string {
	s.clientsLock.RLock()
	defer s.clientsLock.RUnlock()
	return s.clientIds[client.Id()]
}

func (s *ProxyServer) getStats() api.StringMap {
	result := api.StringMap{
		"sessions": s.GetSessionsCount(),
		"load":     s.load.Load(),
		"mcu":      s.mcu.GetStats(),
	}
	return result
}

func (s *ProxyServer) allowStatsAccess(r *http.Request) bool {
	addr := client.GetRealUserIP(r, s.trustedProxies.Load())
	ip := net.ParseIP(addr)
	if len(ip) == 0 {
		return false
	}

	allowed := s.statsAllowedIps.Load()
	return allowed != nil && allowed.Contains(ip)
}

func (s *ProxyServer) validateStatsRequest(f func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.allowStatsAccess(r) {
			http.Error(w, "Authentication check failed", http.StatusForbidden)
			return
		}

		f(w, r)
	}
}

func (s *ProxyServer) statsHandler(w http.ResponseWriter, r *http.Request) {
	stats := s.getStats()
	statsData, err := json.MarshalIndent(stats, "", "  ")
	if err != nil {
		s.logger.Printf("Could not serialize stats %+v: %s", stats, err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	w.Write(statsData) // nolint
}

func (s *ProxyServer) metricsHandler(w http.ResponseWriter, r *http.Request) {
	// Expose prometheus metrics at "/metrics".
	promhttp.Handler().ServeHTTP(w, r)
}

func (s *ProxyServer) getRemoteConnection(url string) (*RemoteConnection, error) {
	s.remoteConnectionsLock.Lock()
	defer s.remoteConnectionsLock.Unlock()

	conn, found := s.remoteConnections[url]
	if found {
		return conn, nil
	}

	token := s.remoteToken.Load()
	if token == nil {
		return nil, errors.New("remote streams are not configured")
	}

	conn, err := NewRemoteConnection(s, url, token.id, token.key, s.remoteTlsConfig.Load())
	if err != nil {
		return nil, err
	}

	s.remoteConnections[url] = conn
	return conn, nil
}

func (s *ProxyServer) PublisherDeleted(publisher sfu.Publisher) {
	s.sessionsLock.RLock()
	defer s.sessionsLock.RUnlock()

	for _, session := range s.sessions {
		session.OnPublisherDeleted(publisher)
	}
}

func (s *ProxyServer) RemotePublisherDeleted(publisherId api.PublicSessionId) {
	s.sessionsLock.RLock()
	defer s.sessionsLock.RUnlock()

	for _, session := range s.sessions {
		session.OnRemotePublisherDeleted(publisherId)
	}
}
