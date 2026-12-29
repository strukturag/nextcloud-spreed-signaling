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
package proxy

import (
	"context"
	"crypto/rsa"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dlintw/goconf"
	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/client"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/config"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/dns"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/etcd"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/geoip"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/grpc"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/internal"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/log"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/proxy"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu"
	sfuinternal "github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/internal"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/talk"
)

const (
	closeTimeout = time.Second

	proxyDebugMessages = false

	// Very high value so the connections get sorted at the end.
	loadNotConnected = 1000000

	// Sort connections by load every 10 publishing requests or once per second.
	connectionSortRequests = 10
	connectionSortInterval = time.Second

	proxyUrlTypeStatic = "static"
	proxyUrlTypeEtcd   = "etcd"

	initialReconnectInterval = 1 * time.Second
	maxReconnectInterval     = 16 * time.Second

	defaultProxyTimeoutSeconds = 2

	rttLogDuration = 500 * time.Millisecond

	// Maximum size of messages received from a proxy (e.g. SDP payloads).
	maxProxyMessageSize = 1024 * 1024
)

type ContinentsMap map[geoip.Continent][]geoip.Continent

type McuProxy interface {
	AddConnection(ignoreErrors bool, url string, ips ...net.IP) error
	KeepConnection(url string, ips ...net.IP)
	RemoveConnection(url string, ips ...net.IP)
}

type proxyPubSubCommon struct {
	logger log.Logger

	sid        string
	streamType sfu.StreamType
	maxBitrate api.Bandwidth
	proxyId    string
	conn       *proxyConnection
	listener   sfu.Listener
}

func (c *proxyPubSubCommon) Id() string {
	return c.proxyId
}

func (c *proxyPubSubCommon) Sid() string {
	return c.sid
}

func (c *proxyPubSubCommon) StreamType() sfu.StreamType {
	return c.streamType
}

func (c *proxyPubSubCommon) MaxBitrate() api.Bandwidth {
	return c.maxBitrate
}

func (c *proxyPubSubCommon) doSendMessage(ctx context.Context, msg *proxy.ClientMessage, callback func(error, api.StringMap)) {
	c.conn.performAsyncRequest(ctx, msg, func(err error, response *proxy.ServerMessage) {
		if err != nil {
			callback(err, nil)
			return
		}

		if proxyDebugMessages {
			c.logger.Printf("Response from %s: %+v", c.conn, response)
		}
		if response.Type == "error" {
			callback(response.Error, nil)
		} else if response.Payload != nil {
			callback(nil, response.Payload.Payload)
		} else {
			callback(nil, nil)
		}
	})
}

func (c *proxyPubSubCommon) doProcessPayload(client sfu.Client, msg *proxy.PayloadServerMessage) {
	switch msg.Type {
	case "offer":
		offer, ok := api.ConvertStringMap(msg.Payload["offer"])
		if !ok {
			c.logger.Printf("Unsupported payload from %s: %+v", c.conn, msg)
			return
		}

		c.listener.OnUpdateOffer(client, offer)
	case "candidate":
		c.listener.OnIceCandidate(client, msg.Payload["candidate"])
	default:
		c.logger.Printf("Unsupported payload from %s: %+v", c.conn, msg)
	}
}

type proxyPublisher struct {
	proxyPubSubCommon

	id       api.PublicSessionId
	settings sfu.NewPublisherSettings
}

func newProxyPublisher(logger log.Logger, id api.PublicSessionId, sid string, streamType sfu.StreamType, maxBitrate api.Bandwidth, settings sfu.NewPublisherSettings, proxyId string, conn *proxyConnection, listener sfu.Listener) *proxyPublisher {
	return &proxyPublisher{
		proxyPubSubCommon: proxyPubSubCommon{
			logger: logger,

			sid:        sid,
			streamType: streamType,
			maxBitrate: maxBitrate,
			proxyId:    proxyId,
			conn:       conn,
			listener:   listener,
		},
		id:       id,
		settings: settings,
	}
}

func (p *proxyPublisher) GetConnectionURL() (string, net.IP) {
	return p.conn.rawUrl, p.conn.ip
}

func (p *proxyPublisher) PublisherId() api.PublicSessionId {
	return p.id
}

func (p *proxyPublisher) HasMedia(mt sfu.MediaType) bool {
	return (p.settings.MediaTypes & mt) == mt
}

func (p *proxyPublisher) SetMedia(mt sfu.MediaType) {
	// TODO: Also update mediaTypes on proxy.
	p.settings.MediaTypes = mt
}

func (p *proxyPublisher) NotifyClosed() {
	p.logger.Printf("Publisher %s at %s was closed", p.proxyId, p.conn)
	p.listener.PublisherClosed(p)
	p.conn.removePublisher(p)
}

func (p *proxyPublisher) Close(ctx context.Context) {
	p.NotifyClosed()

	msg := &proxy.ClientMessage{
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:     "delete-publisher",
			ClientId: p.proxyId,
		},
	}

	if response, _, err := p.conn.performSyncRequest(ctx, msg); err != nil {
		p.logger.Printf("Could not delete publisher %s at %s: %s", p.proxyId, p.conn, err)
		return
	} else if response.Type == "error" {
		p.logger.Printf("Could not delete publisher %s at %s: %s", p.proxyId, p.conn, response.Error)
		return
	}

	p.logger.Printf("Deleted publisher %s at %s", p.proxyId, p.conn)
}

func (p *proxyPublisher) SendMessage(ctx context.Context, message *api.MessageClientMessage, data *api.MessageClientMessageData, callback func(error, api.StringMap)) {
	msg := &proxy.ClientMessage{
		Type: "payload",
		Payload: &proxy.PayloadClientMessage{
			Type:     data.Type,
			ClientId: p.proxyId,
			Sid:      data.Sid,
			Payload:  data.Payload,
		},
	}

	p.doSendMessage(ctx, msg, callback)
}

func (p *proxyPublisher) ProcessPayload(msg *proxy.PayloadServerMessage) {
	p.doProcessPayload(p, msg)
}

func (p *proxyPublisher) ProcessEvent(msg *proxy.EventServerMessage) {
	switch msg.Type {
	case "ice-completed":
		p.listener.OnIceCompleted(p)
	case "publisher-closed":
		// The listener might block, don't block processing other messages.
		go p.NotifyClosed()
	default:
		p.logger.Printf("Unsupported event from %s: %+v", p.conn, msg)
	}
}

type proxySubscriber struct {
	proxyPubSubCommon

	publisherId   api.PublicSessionId
	publisherConn *proxyConnection
}

func newProxySubscriber(logger log.Logger, publisherId api.PublicSessionId, sid string, streamType sfu.StreamType, maxBitrate api.Bandwidth, proxyId string, conn *proxyConnection, listener sfu.Listener, publisherConn *proxyConnection) *proxySubscriber {
	return &proxySubscriber{
		proxyPubSubCommon: proxyPubSubCommon{
			logger: logger,

			sid:        sid,
			streamType: streamType,
			maxBitrate: maxBitrate,
			proxyId:    proxyId,
			conn:       conn,
			listener:   listener,
		},

		publisherId:   publisherId,
		publisherConn: publisherConn,
	}
}

func (s *proxySubscriber) GetConnectionURL() (string, net.IP) {
	return s.conn.rawUrl, s.conn.ip
}

func (s *proxySubscriber) Publisher() api.PublicSessionId {
	return s.publisherId
}

func (s *proxySubscriber) NotifyClosed() {
	if s.publisherConn != nil {
		s.logger.Printf("Remote subscriber %s at %s (forwarded to %s) was closed", s.proxyId, s.conn, s.publisherConn)
	} else {
		s.logger.Printf("Subscriber %s at %s was closed", s.proxyId, s.conn)
	}
	s.listener.SubscriberClosed(s)
	s.conn.removeSubscriber(s)
}

func (s *proxySubscriber) Close(ctx context.Context) {
	s.NotifyClosed()

	msg := &proxy.ClientMessage{
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:     "delete-subscriber",
			ClientId: s.proxyId,
		},
	}

	if response, _, err := s.conn.performSyncRequest(ctx, msg); err != nil {
		if s.publisherConn != nil {
			s.logger.Printf("Could not delete remote subscriber %s at %s (forwarded to %s): %s", s.proxyId, s.conn, s.publisherConn, err)
		} else {
			s.logger.Printf("Could not delete subscriber %s at %s: %s", s.proxyId, s.conn, err)
		}
		return
	} else if response.Type == "error" {
		if s.publisherConn != nil {
			s.logger.Printf("Could not delete remote subscriber %s at %s (forwarded to %s): %s", s.proxyId, s.conn, s.publisherConn, response.Error)
		} else {
			s.logger.Printf("Could not delete subscriber %s at %s: %s", s.proxyId, s.conn, response.Error)
		}
		return
	}

	if s.publisherConn != nil {
		s.logger.Printf("Deleted remote subscriber %s at %s (forwarded to %s)", s.proxyId, s.conn, s.publisherConn)
	} else {
		s.logger.Printf("Deleted subscriber %s at %s", s.proxyId, s.conn)
	}
}

func (s *proxySubscriber) SendMessage(ctx context.Context, message *api.MessageClientMessage, data *api.MessageClientMessageData, callback func(error, api.StringMap)) {
	msg := &proxy.ClientMessage{
		Type: "payload",
		Payload: &proxy.PayloadClientMessage{
			Type:     data.Type,
			ClientId: s.proxyId,
			Sid:      data.Sid,
			Payload:  data.Payload,
		},
	}

	s.doSendMessage(ctx, msg, callback)
}

func (s *proxySubscriber) ProcessPayload(msg *proxy.PayloadServerMessage) {
	s.doProcessPayload(s, msg)
}

func (s *proxySubscriber) ProcessEvent(msg *proxy.EventServerMessage) {
	switch msg.Type {
	case "ice-completed":
		s.listener.OnIceCompleted(s)
	case "subscriber-sid-updated":
		s.sid = msg.Sid
		s.listener.SubscriberSidUpdated(s)
	case "subscriber-closed":
		// The listener might block, don't block processing other messages.
		go s.NotifyClosed()
	default:
		s.logger.Printf("Unsupported event from %s: %+v", s.conn, msg)
	}
}

type mcuProxyCallback func(response *proxy.ServerMessage)

type proxyConnection struct {
	logger       log.Logger
	proxy        *proxySFU
	rawUrl       string
	url          *url.URL
	ip           net.IP
	connectToken string
	timeouts     client.Timeouts

	load       atomic.Uint64
	bandwidth  atomic.Pointer[proxy.EventServerBandwidth]
	mu         sync.Mutex
	closer     *internal.Closer
	closedDone *internal.Closer
	closed     atomic.Bool
	// +checklocks:mu
	conn *websocket.Conn

	// +checklocks:mu
	helloProcessed    bool
	connectedSince    atomic.Int64
	reconnectTimer    *time.Timer
	reconnectInterval atomic.Int64
	shutdownScheduled atomic.Bool
	closeScheduled    atomic.Bool
	trackClose        atomic.Bool
	temporary         atomic.Bool

	// +checklocks:mu
	connectedCond sync.Cond

	msgId      atomic.Int64
	helloMsgId string
	sessionId  atomic.Value
	country    atomic.Value
	version    atomic.Value
	features   atomic.Value

	// +checklocks:mu
	callbacks map[string]mcuProxyCallback
	// +checklocks:mu
	deferredCallbacks map[string]mcuProxyCallback

	publishersLock sync.RWMutex
	// +checklocks:publishersLock
	publishers map[string]*proxyPublisher
	// +checklocks:publishersLock
	publisherIds map[sfu.StreamId]api.PublicSessionId

	subscribersLock sync.RWMutex
	// +checklocks:subscribersLock
	subscribers map[string]*proxySubscriber
}

func newProxyConnection(proxy *proxySFU, baseUrl string, ip net.IP, token string) (*proxyConnection, error) {
	parsed, err := url.Parse(baseUrl)
	if err != nil {
		return nil, err
	}

	conn := &proxyConnection{
		logger:       proxy.logger,
		proxy:        proxy,
		rawUrl:       baseUrl,
		url:          parsed,
		ip:           ip,
		connectToken: token,
		timeouts:     proxy.getTimeouts(),
		closer:       internal.NewCloser(),
		closedDone:   internal.NewCloser(),
		callbacks:    make(map[string]mcuProxyCallback),
		publishers:   make(map[string]*proxyPublisher),
		publisherIds: make(map[sfu.StreamId]api.PublicSessionId),
		subscribers:  make(map[string]*proxySubscriber),
	}
	conn.connectedCond.L = &conn.mu
	conn.reconnectInterval.Store(int64(initialReconnectInterval))
	conn.load.Store(loadNotConnected)
	conn.bandwidth.Store(nil)
	conn.country.Store(geoip.Country(""))
	conn.version.Store("")
	conn.features.Store([]string{})
	statsProxyBackendLoadCurrent.WithLabelValues(conn.url.String()).Set(0)
	statsProxyUsageCurrent.WithLabelValues(conn.url.String(), "incoming").Set(0)
	statsProxyUsageCurrent.WithLabelValues(conn.url.String(), "outgoing").Set(0)
	statsProxyBandwidthCurrent.WithLabelValues(conn.url.String(), "incoming").Set(0)
	statsProxyBandwidthCurrent.WithLabelValues(conn.url.String(), "outgoing").Set(0)
	return conn, nil
}

func (c *proxyConnection) String() string {
	if c.ip != nil {
		return fmt.Sprintf("%s (%s)", c.rawUrl, c.ip)
	}

	return c.rawUrl
}

func (c *proxyConnection) IsSameCountry(initiator sfu.Initiator) bool {
	if initiator == nil {
		return true
	}

	initiatorCountry := initiator.Country()
	if initiatorCountry == "" {
		return true
	}

	connCountry := c.Country()
	if connCountry == "" {
		return true
	}

	return initiatorCountry == connCountry
}

func (c *proxyConnection) IsSameContinent(initiator sfu.Initiator) bool {
	if initiator == nil {
		return true
	}

	initiatorCountry := initiator.Country()
	if initiatorCountry == "" {
		return true
	}

	connCountry := c.Country()
	if connCountry == "" {
		return true
	}

	initiatorContinents, found := geoip.ContinentMap[initiatorCountry]
	if found {
		m := c.proxy.getContinentsMap()
		// Map continents to other continents (e.g. use Europe for Africa).
		for _, continent := range initiatorContinents {
			if toAdd, found := m[continent]; found {
				initiatorContinents = append(initiatorContinents, toAdd...)
			}
		}

	}
	connContinents := geoip.ContinentMap[connCountry]
	return ContinentsOverlap(initiatorContinents, connContinents)
}

type proxyConnectionStats struct {
	Url        string     `json:"url"`
	IP         net.IP     `json:"ip,omitempty"`
	Connected  bool       `json:"connected"`
	Publishers int64      `json:"publishers"`
	Clients    int64      `json:"clients"`
	Load       *uint64    `json:"load,omitempty"`
	Shutdown   *bool      `json:"shutdown,omitempty"`
	Temporary  *bool      `json:"temporary,omitempty"`
	Uptime     *time.Time `json:"uptime,omitempty"`
}

func (c *proxyConnection) GetStats() *proxyConnectionStats {
	result := &proxyConnectionStats{
		Url: c.url.String(),
		IP:  c.ip,
	}
	c.mu.Lock()
	if c.conn != nil {
		result.Connected = true
		if since := c.connectedSince.Load(); since != 0 {
			t := time.UnixMicro(since)
			result.Uptime = &t
		}
		load := c.Load()
		result.Load = &load
		shutdown := c.IsShutdownScheduled()
		result.Shutdown = &shutdown
		temporary := c.IsTemporary()
		result.Temporary = &temporary
	}
	c.mu.Unlock()
	c.publishersLock.RLock()
	result.Publishers = int64(len(c.publishers))
	c.publishersLock.RUnlock()
	c.subscribersLock.RLock()
	result.Clients = int64(len(c.subscribers))
	c.subscribersLock.RUnlock()
	result.Clients += result.Publishers
	return result
}

func (c *proxyConnection) Load() uint64 {
	return c.load.Load()
}

func (c *proxyConnection) Bandwidth() *proxy.EventServerBandwidth {
	return c.bandwidth.Load()
}

func (c *proxyConnection) Country() geoip.Country {
	return c.country.Load().(geoip.Country)
}

func (c *proxyConnection) Version() string {
	return c.version.Load().(string)
}

func (c *proxyConnection) Features() []string {
	return c.features.Load().([]string)
}

func (c *proxyConnection) SessionId() api.PublicSessionId {
	sid := c.sessionId.Load()
	if sid == nil {
		return ""
	}

	return sid.(api.PublicSessionId)
}

func (c *proxyConnection) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn != nil && c.helloProcessed && c.SessionId() != ""
}

func (c *proxyConnection) IsTemporary() bool {
	return c.temporary.Load()
}

func (c *proxyConnection) setTemporary() {
	c.temporary.Store(true)
}

func (c *proxyConnection) clearTemporary() {
	c.temporary.Store(false)
}

func (c *proxyConnection) IsShutdownScheduled() bool {
	return c.shutdownScheduled.Load() || c.closeScheduled.Load()
}

func (c *proxyConnection) readPump() {
	defer func() {
		if !c.closed.Load() {
			c.scheduleReconnect()
		} else {
			c.closedDone.Close()
		}
	}()
	defer c.close()
	defer func() {
		c.load.Store(loadNotConnected)
		c.bandwidth.Store(nil)
	}()

	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()

	conn.SetReadLimit(maxProxyMessageSize)
	conn.SetPongHandler(func(msg string) error {
		now := time.Now()
		conn.SetReadDeadline(now.Add(c.timeouts.ReadWait())) // nolint
		if msg == "" {
			return nil
		}
		if ts, err := strconv.ParseInt(msg, 10, 64); err == nil {
			rtt := now.Sub(time.Unix(0, ts))
			if rtt >= rttLogDuration {
				rtt_ms := rtt.Nanoseconds() / time.Millisecond.Nanoseconds()
				c.logger.Printf("Proxy at %s has RTT of %d ms (%s)", c, rtt_ms, rtt)
			}
		}
		return nil
	})

	for {
		conn.SetReadDeadline(time.Now().Add(c.timeouts.ReadWait())) // nolint
		_, message, err := conn.ReadMessage()
		if err != nil {
			if errors.Is(err, websocket.ErrCloseSent) {
				break
			} else if _, ok := err.(*websocket.CloseError); !ok || websocket.IsUnexpectedCloseError(err,
				websocket.CloseNormalClosure,
				websocket.CloseGoingAway,
				websocket.CloseNoStatusReceived) {
				c.logger.Printf("Error reading from %s: %v", c, err)
			}
			break
		}

		var msg proxy.ServerMessage
		if err := json.Unmarshal(message, &msg); err != nil {
			c.logger.Printf("Error unmarshaling %s from %s: %s", string(message), c, err)
			continue
		}

		if err := msg.CheckValid(); err != nil {
			c.logger.Printf("Invalid message %s from %s: %s", string(message), c, err)
			continue
		}

		c.processMessage(&msg)
	}
}

func (c *proxyConnection) sendPing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return false
	}

	now := time.Now()
	msg := strconv.FormatInt(now.UnixNano(), 10)
	c.conn.SetWriteDeadline(now.Add(c.timeouts.WriteTimeout)) // nolint
	if err := c.conn.WriteMessage(websocket.PingMessage, []byte(msg)); err != nil {
		c.logger.Printf("Could not send ping to proxy at %s: %v", c, err)
		go c.scheduleReconnect()
		return false
	}

	return true
}

func (c *proxyConnection) writePump() {
	ticker := time.NewTicker(c.timeouts.PingInterval)
	defer func() {
		ticker.Stop()
	}()

	c.reconnectTimer = time.NewTimer(0)
	defer c.reconnectTimer.Stop()
	for {
		select {
		case <-c.reconnectTimer.C:
			c.reconnect()
		case <-ticker.C:
			c.sendPing()
		case <-c.closer.C:
			return
		}
	}
}

func (c *proxyConnection) start() {
	go c.writePump()
}

func (c *proxyConnection) sendClose() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return sfu.ErrNotConnected
	}

	c.conn.SetWriteDeadline(time.Now().Add(c.timeouts.WriteTimeout)) // nolint
	return c.conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
}

func (c *proxyConnection) stop(ctx context.Context) {
	if !c.closed.CompareAndSwap(false, true) {
		return
	}

	c.closer.Close()
	if err := c.sendClose(); err != nil {
		if err != sfu.ErrNotConnected {
			c.logger.Printf("Could not send close message to %s: %s", c, err)
		}
		c.close()
		return
	}

	select {
	case <-c.closedDone.C:
	case <-ctx.Done():
		if err := ctx.Err(); err != nil {
			c.logger.Printf("Error waiting for connection to %s get closed: %s", c, err)
			c.close()
		}
	}
}

func (c *proxyConnection) close() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.helloProcessed = false

	if c.conn != nil {
		c.conn.Close()
		c.conn = nil
		c.connectedSince.Store(0)
		if c.trackClose.CompareAndSwap(true, false) {
			statsConnectedProxyBackendsCurrent.WithLabelValues(string(c.Country())).Dec()
		}
	}
}

func (c *proxyConnection) stopCloseIfEmpty() {
	c.closeScheduled.Store(false)
}

func (c *proxyConnection) closeIfEmpty() bool {
	c.closeScheduled.Store(true)

	var total int64
	c.publishersLock.RLock()
	total += int64(len(c.publishers))
	c.publishersLock.RUnlock()
	c.subscribersLock.RLock()
	total += int64(len(c.subscribers))
	c.subscribersLock.RUnlock()
	if total > 0 {
		// Connection will be closed once all clients have disconnected.
		c.logger.Printf("Connection to %s is still used by %d clients, defer closing", c, total)
		return false
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()

		c.logger.Printf("All clients disconnected, closing connection to %s", c)
		c.stop(ctx)

		statsProxyBackendLoadCurrent.DeleteLabelValues(c.url.String())
		statsProxyUsageCurrent.DeleteLabelValues(c.url.String(), "incoming")
		statsProxyUsageCurrent.DeleteLabelValues(c.url.String(), "outgoing")
		statsProxyBandwidthCurrent.DeleteLabelValues(c.url.String(), "incoming")
		statsProxyBandwidthCurrent.DeleteLabelValues(c.url.String(), "outgoing")

		c.proxy.removeConnection(c)
	}()
	return true
}

func (c *proxyConnection) scheduleReconnect() {
	if err := c.sendClose(); err != nil && err != sfu.ErrNotConnected {
		c.logger.Printf("Could not send close message to %s: %s", c, err)
	}
	c.close()

	interval := c.reconnectInterval.Load()
	// Prevent all servers from reconnecting at the same time in case of an
	// interrupted connection to the proxy or a restart.
	jitter := rand.Int64N(interval) - (interval / 2)
	c.reconnectTimer.Reset(time.Duration(interval + jitter))

	interval = min(interval*2, int64(maxReconnectInterval))
	c.reconnectInterval.Store(interval)
}

func (c *proxyConnection) reconnect() {
	u, err := c.url.Parse("proxy")
	if err != nil {
		c.logger.Printf("Could not resolve url to proxy at %s: %s", c, err)
		c.scheduleReconnect()
		return
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	}

	dialer := c.proxy.dialer.Load()
	if c.ip != nil {
		dialer = &websocket.Dialer{
			Proxy:            dialer.Proxy,
			HandshakeTimeout: dialer.HandshakeTimeout,
			TLSClientConfig:  dialer.TLSClientConfig,

			// Override DNS lookup and connect to custom IP address.
			NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if _, port, err := net.SplitHostPort(addr); err == nil {
					addr = net.JoinHostPort(c.ip.String(), port)
				}

				return net.Dial(network, addr)
			},
		}
	}
	conn, _, err := dialer.Dial(u.String(), nil)
	if err != nil {
		c.logger.Printf("Could not connect to %s: %s", c, err)
		c.scheduleReconnect()
		return
	}

	c.logger.Printf("Connected to %s", c)
	c.closed.Store(false)
	c.connectedSince.Store(time.Now().UnixMicro())

	c.mu.Lock()
	c.helloProcessed = false
	c.conn = conn
	c.mu.Unlock()

	c.reconnectInterval.Store(int64(initialReconnectInterval))
	c.shutdownScheduled.Store(false)
	if err := c.sendHello(); err != nil {
		c.logger.Printf("Could not send hello request to %s: %s", c, err)
		c.scheduleReconnect()
		return
	}

	if !c.sendPing() {
		return
	}

	go c.readPump()
}

func (c *proxyConnection) waitUntilConnected(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn != nil {
		return nil
	}

	stop := context.AfterFunc(ctx, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.connectedCond.Broadcast()
	})
	defer stop()

	for !c.helloProcessed {
		if err := ctx.Err(); err != nil {
			return err
		}

		c.connectedCond.Wait()
	}

	return nil
}

func (c *proxyConnection) removePublisher(publisher *proxyPublisher) {
	c.proxy.removePublisher(publisher)

	c.publishersLock.Lock()
	defer c.publishersLock.Unlock()

	if _, found := c.publishers[publisher.proxyId]; found {
		delete(c.publishers, publisher.proxyId)
		sfuinternal.StatsPublishersCurrent.WithLabelValues(string(publisher.StreamType())).Dec()
	}
	delete(c.publisherIds, sfu.GetStreamId(publisher.id, publisher.StreamType()))

	if len(c.publishers) == 0 && (c.closeScheduled.Load() || c.IsTemporary()) {
		go c.closeIfEmpty()
	}
}

func (c *proxyConnection) clearPublishers() {
	c.publishersLock.Lock()
	defer c.publishersLock.Unlock()

	go func(publishers map[string]*proxyPublisher) {
		for _, publisher := range publishers {
			publisher.NotifyClosed()
		}
	}(c.publishers)
	// Can't use clear(...) here as the map is processed by the goroutine above.
	c.publishers = make(map[string]*proxyPublisher)
	clear(c.publisherIds)

	if c.closeScheduled.Load() || c.IsTemporary() {
		go c.closeIfEmpty()
	}
}

func (c *proxyConnection) removeSubscriber(subscriber *proxySubscriber) {
	c.subscribersLock.Lock()
	defer c.subscribersLock.Unlock()

	if _, found := c.subscribers[subscriber.proxyId]; found {
		delete(c.subscribers, subscriber.proxyId)
		sfuinternal.StatsSubscribersCurrent.WithLabelValues(string(subscriber.StreamType())).Dec()
	}

	if len(c.subscribers) == 0 && (c.closeScheduled.Load() || c.IsTemporary()) {
		go c.closeIfEmpty()
	}
}

func (c *proxyConnection) clearSubscribers() {
	c.subscribersLock.Lock()
	defer c.subscribersLock.Unlock()

	go func(subscribers map[string]*proxySubscriber) {
		for _, subscriber := range subscribers {
			subscriber.NotifyClosed()
		}
	}(c.subscribers)
	// Can't use clear(...) here as the map is processed by the goroutine above.
	c.subscribers = make(map[string]*proxySubscriber)

	if c.closeScheduled.Load() || c.IsTemporary() {
		go c.closeIfEmpty()
	}
}

func (c *proxyConnection) clearCallbacks() {
	c.mu.Lock()
	defer c.mu.Unlock()

	clear(c.callbacks)
	clear(c.deferredCallbacks)
}

func (c *proxyConnection) getCallback(id string) func(*proxy.ServerMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()

	callback, found := c.callbacks[id]
	if found {
		delete(c.callbacks, id)
	}
	return callback
}

func (c *proxyConnection) registerDeferredCallback(msgId string, callback mcuProxyCallback) {
	if msgId == "" {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	delete(c.callbacks, msgId)
	if c.deferredCallbacks == nil {
		c.deferredCallbacks = make(map[string]mcuProxyCallback)
	}
	c.deferredCallbacks[msgId] = callback
}

func (c *proxyConnection) getDeferredCallback(msgId string) mcuProxyCallback {
	c.mu.Lock()
	defer c.mu.Unlock()

	result, found := c.deferredCallbacks[msgId]
	if found {
		delete(c.deferredCallbacks, msgId)
	}

	return result
}

func (c *proxyConnection) processMessage(msg *proxy.ServerMessage) {
	if c.helloMsgId != "" && msg.Id == c.helloMsgId {
		c.helloMsgId = ""
		switch msg.Type {
		case "error":
			if msg.Error.Code == "no_such_session" {
				c.logger.Printf("Session %s could not be resumed on %s, registering new", c.SessionId(), c)
				c.clearPublishers()
				c.clearSubscribers()
				c.clearCallbacks()
				c.sessionId.Store(api.PublicSessionId(""))
				if err := c.sendHello(); err != nil {
					c.logger.Printf("Could not send hello request to %s: %s", c, err)
					c.scheduleReconnect()
				}
				return
			}

			c.logger.Printf("Hello connection to %s failed with %+v, reconnecting", c, msg.Error)
			c.scheduleReconnect()
		case "hello":
			resumed := c.SessionId() == msg.Hello.SessionId
			c.sessionId.Store(msg.Hello.SessionId)
			var country geoip.Country
			if server := msg.Hello.Server; server != nil {
				if country = server.Country; country != "" && !geoip.IsValidCountry(country) {
					c.logger.Printf("Proxy %s sent invalid country %s in hello response", c, country)
					country = ""
				}
				c.version.Store(server.Version)
				if server.Features == nil {
					server.Features = []string{}
				}
				c.features.Store(server.Features)
			} else {
				c.version.Store("")
				c.features.Store([]string{})
			}
			c.country.Store(country)
			if resumed {
				c.logger.Printf("Resumed session %s on %s", c.SessionId(), c)
			} else if country != "" {
				c.logger.Printf("Received session %s from %s (in %s)", c.SessionId(), c, country)
			} else {
				c.logger.Printf("Received session %s from %s", c.SessionId(), c)
			}
			if c.trackClose.CompareAndSwap(false, true) {
				statsConnectedProxyBackendsCurrent.WithLabelValues(string(c.Country())).Inc()
			}

			c.mu.Lock()
			c.helloProcessed = true
			c.connectedCond.Broadcast()
			c.mu.Unlock()
		default:
			c.logger.Printf("Received unsupported hello response %+v from %s, reconnecting", msg, c)
			c.scheduleReconnect()
		}
		return
	}

	if proxyDebugMessages {
		c.logger.Printf("Received from %s: %+v", c, msg)
	}
	if callback := c.getCallback(msg.Id); callback != nil {
		callback(msg)
		return
	} else if callback := c.getDeferredCallback(msg.Id); callback != nil {
		go callback(msg)
		return
	}

	switch msg.Type {
	case "payload":
		c.processPayload(msg)
	case "event":
		c.processEvent(msg)
	case "bye":
		c.processBye(msg)
	default:
		c.logger.Printf("Unsupported message received from %s: %+v", c, msg)
	}
}

func (c *proxyConnection) processPayload(msg *proxy.ServerMessage) {
	payload := msg.Payload
	c.publishersLock.RLock()
	publisher, found := c.publishers[payload.ClientId]
	c.publishersLock.RUnlock()
	if found {
		publisher.ProcessPayload(payload)
		return
	}

	c.subscribersLock.RLock()
	subscriber, found := c.subscribers[payload.ClientId]
	c.subscribersLock.RUnlock()
	if found {
		subscriber.ProcessPayload(payload)
		return
	}

	c.logger.Printf("Received payload for unknown client %+v from %s", payload, c)
}

func (c *proxyConnection) processEvent(msg *proxy.ServerMessage) {
	event := msg.Event
	switch event.Type {
	case "backend-disconnected":
		c.logger.Printf("Upstream backend at %s got disconnected, reset MCU objects", c)
		c.clearPublishers()
		c.clearSubscribers()
		c.clearCallbacks()
		// TODO: Should we also reconnect?
		return
	case "backend-connected":
		c.logger.Printf("Upstream backend at %s is connected", c)
		return
	case "update-load":
		if proxyDebugMessages {
			c.logger.Printf("Load of %s now at %d (%s)", c, event.Load, event.Bandwidth)
		}
		c.load.Store(event.Load)
		c.bandwidth.Store(event.Bandwidth)
		statsProxyBackendLoadCurrent.WithLabelValues(c.url.String()).Set(float64(event.Load))
		if bw := event.Bandwidth; bw != nil {
			statsProxyBandwidthCurrent.WithLabelValues(c.url.String(), "incoming").Set(float64(bw.Received.Bytes()))
			statsProxyBandwidthCurrent.WithLabelValues(c.url.String(), "outgoing").Set(float64(bw.Sent.Bytes()))
			if bw.Incoming != nil {
				statsProxyUsageCurrent.WithLabelValues(c.url.String(), "incoming").Set(*bw.Incoming)
			} else {
				statsProxyUsageCurrent.WithLabelValues(c.url.String(), "incoming").Set(0)
			}
			if bw.Outgoing != nil {
				statsProxyUsageCurrent.WithLabelValues(c.url.String(), "outgoing").Set(*bw.Outgoing)
			} else {
				statsProxyUsageCurrent.WithLabelValues(c.url.String(), "outgoing").Set(0)
			}
		}
		return
	case "shutdown-scheduled":
		c.logger.Printf("Proxy %s is scheduled to shutdown", c)
		c.shutdownScheduled.Store(true)
		return
	}

	if proxyDebugMessages {
		c.logger.Printf("Process event from %s: %+v", c, event)
	}
	c.publishersLock.RLock()
	publisher, found := c.publishers[event.ClientId]
	c.publishersLock.RUnlock()
	if found {
		publisher.ProcessEvent(event)
		return
	}

	c.subscribersLock.RLock()
	subscriber, found := c.subscribers[event.ClientId]
	c.subscribersLock.RUnlock()
	if found {
		subscriber.ProcessEvent(event)
		return
	}

	c.logger.Printf("Received event for unknown client %+v from %s", event, c)
}

func (c *proxyConnection) processBye(msg *proxy.ServerMessage) {
	bye := msg.Bye
	switch bye.Reason {
	case "session_resumed":
		c.logger.Printf("Session %s on %s was resumed by other client, resetting", c.SessionId(), c)
	case "session_expired":
		c.logger.Printf("Session %s expired on %s, resetting", c.SessionId(), c)
	case "session_closed":
		c.logger.Printf("Session %s was closed on %s, resetting", c.SessionId(), c)
	default:
		c.logger.Printf("Received bye with unsupported reason from %s %+v", c, bye)
	}
	c.sessionId.Store(api.PublicSessionId(""))
}

func (c *proxyConnection) sendHello() error {
	c.helloMsgId = strconv.FormatInt(c.msgId.Add(1), 10)
	msg := &proxy.ClientMessage{
		Id:   c.helloMsgId,
		Type: "hello",
		Hello: &proxy.HelloClientMessage{
			Version: "1.0",
		},
	}
	if sessionId := c.SessionId(); sessionId != "" {
		msg.Hello.ResumeId = sessionId
	} else if c.connectToken != "" {
		msg.Hello.Token = c.connectToken
	} else {
		tokenString, err := c.proxy.CreateToken("")
		if err != nil {
			return err
		}

		msg.Hello.Token = tokenString
	}
	return c.sendMessage(msg)
}

func (c *proxyConnection) sendMessage(msg *proxy.ClientMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.sendMessageLocked(msg)
}

// +checklocks:c.mu
func (c *proxyConnection) sendMessageLocked(msg *proxy.ClientMessage) error {
	if proxyDebugMessages {
		c.logger.Printf("Send message to %s: %+v", c, msg)
	}
	if c.conn == nil {
		return sfu.ErrNotConnected
	}
	c.conn.SetWriteDeadline(time.Now().Add(c.timeouts.WriteTimeout)) // nolint
	return c.conn.WriteJSON(msg)
}

func (c *proxyConnection) performAsyncRequest(ctx context.Context, msg *proxy.ClientMessage, callback func(err error, response *proxy.ServerMessage)) string {
	msgId := strconv.FormatInt(c.msgId.Add(1), 10)
	msg.Id = msgId

	c.mu.Lock()
	defer c.mu.Unlock()
	c.callbacks[msgId] = func(msg *proxy.ServerMessage) {
		callback(nil, msg)
	}
	if err := c.sendMessageLocked(msg); err != nil {
		delete(c.callbacks, msgId)
		go callback(err, nil)
		return ""
	}

	context.AfterFunc(ctx, func() {
		c.mu.Lock()
		defer c.mu.Unlock()

		delete(c.callbacks, msgId)
	})

	return msgId
}

func (c *proxyConnection) performSyncRequest(ctx context.Context, msg *proxy.ClientMessage) (*proxy.ServerMessage, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}

	errChan := make(chan error, 1)
	responseChan := make(chan *proxy.ServerMessage, 1)
	msgId := c.performAsyncRequest(ctx, msg, func(err error, response *proxy.ServerMessage) {
		if err != nil {
			errChan <- err
		} else {
			responseChan <- response
		}
	})

	select {
	case <-ctx.Done():
		return nil, msgId, ctx.Err()
	case err := <-errChan:
		return nil, msgId, err
	case response := <-responseChan:
		return response, msgId, nil
	}
}

func (c *proxyConnection) deferredDeletePublisher(id api.PublicSessionId, streamType sfu.StreamType, response *proxy.ServerMessage) {
	if response.Type == "error" {
		c.logger.Printf("Publisher for %s was not created at %s: %s", id, c, response.Error)
		return
	} else if response.Command == nil {
		c.logger.Printf("Received unsupported response %+v for publisher of %s from %s", response, id, c)
		return
	}

	proxyId := response.Command.Id
	c.logger.Printf("Created unused %s publisher %s on %s for %s", streamType, proxyId, c, id)
	msg := &proxy.ClientMessage{
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:     "delete-publisher",
			ClientId: proxyId,
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.proxy.settings.Timeout())
	defer cancel()

	if response, _, err := c.performSyncRequest(ctx, msg); err != nil {
		c.logger.Printf("Could not delete publisher %s at %s: %s", proxyId, c, err)
		return
	} else if response.Type == "error" {
		c.logger.Printf("Could not delete publisher %s at %s: %s", proxyId, c, response.Error)
		return
	}

	c.logger.Printf("Deleted publisher %s at %s", proxyId, c)
}

func (c *proxyConnection) newPublisher(ctx context.Context, listener sfu.Listener, id api.PublicSessionId, sid string, streamType sfu.StreamType, settings sfu.NewPublisherSettings) (sfu.Publisher, error) {
	msg := &proxy.ClientMessage{
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:              "create-publisher",
			Sid:               sid,
			StreamType:        streamType,
			PublisherSettings: &settings,
			// Include for older version of the signaling proxy.
			Bitrate:    settings.Bitrate,    // nolint
			MediaTypes: settings.MediaTypes, // nolint
		},
	}

	response, msgId, err := c.performSyncRequest(ctx, msg)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			c.registerDeferredCallback(msgId, func(response *proxy.ServerMessage) {
				c.deferredDeletePublisher(id, streamType, response)
			})
		}
		return nil, err
	} else if response.Type == "error" {
		return nil, fmt.Errorf("error creating %s publisher for %s on %s: %+v", streamType, id, c, response.Error)
	} else if response.Command == nil {
		return nil, fmt.Errorf("unsupported response creating %s publisher for %s on %s: %+v", streamType, id, c, response)
	}

	proxyId := response.Command.Id
	c.logger.Printf("Created %s publisher %s on %s for %s", streamType, proxyId, c, id)
	publisher := newProxyPublisher(c.logger, id, sid, streamType, response.Command.Bitrate, settings, proxyId, c, listener)
	c.publishersLock.Lock()
	c.publishers[proxyId] = publisher
	c.publisherIds[sfu.GetStreamId(id, streamType)] = api.PublicSessionId(proxyId)
	c.publishersLock.Unlock()
	sfuinternal.StatsPublishersCurrent.WithLabelValues(string(streamType)).Inc()
	sfuinternal.StatsPublishersTotal.WithLabelValues(string(streamType)).Inc()
	return publisher, nil
}

func (c *proxyConnection) deferredDeleteSubscriber(publisherSessionId api.PublicSessionId, streamType sfu.StreamType, publisherConn *proxyConnection, response *proxy.ServerMessage) {
	if response.Type == "error" {
		c.logger.Printf("Subscriber for %s was not created at %s: %s", publisherSessionId, c, response.Error)
		return
	} else if response.Command == nil {
		c.logger.Printf("Received unsupported response %+v for subscriber of %s from %s", response, publisherSessionId, c)
		return
	}

	proxyId := response.Command.Id
	c.logger.Printf("Created unused %s subscriber %s on %s for %s", streamType, proxyId, c, publisherSessionId)

	msg := &proxy.ClientMessage{
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:     "delete-subscriber",
			ClientId: proxyId,
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.proxy.settings.Timeout())
	defer cancel()

	if response, _, err := c.performSyncRequest(ctx, msg); err != nil {
		if publisherConn != nil {
			c.logger.Printf("Could not delete remote subscriber %s at %s (forwarded to %s): %s", proxyId, c, publisherConn, err)
		} else {
			c.logger.Printf("Could not delete subscriber %s at %s: %s", proxyId, c, err)
		}
		return
	} else if response.Type == "error" {
		if publisherConn != nil {
			c.logger.Printf("Could not delete remote subscriber %s at %s (forwarded to %s): %s", proxyId, c, publisherConn, response.Error)
		} else {
			c.logger.Printf("Could not delete subscriber %s at %s: %s", proxyId, c, response.Error)
		}
		return
	}

	if publisherConn != nil {
		c.logger.Printf("Deleted remote subscriber %s at %s (forwarded to %s)", proxyId, c, publisherConn)
	} else {
		c.logger.Printf("Deleted subscriber %s at %s", proxyId, c)
	}
}

func (c *proxyConnection) newSubscriber(ctx context.Context, listener sfu.Listener, publisherId api.PublicSessionId, publisherSessionId api.PublicSessionId, streamType sfu.StreamType) (sfu.Subscriber, error) {
	msg := &proxy.ClientMessage{
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:        "create-subscriber",
			StreamType:  streamType,
			PublisherId: publisherId,
		},
	}

	response, msgId, err := c.performSyncRequest(ctx, msg)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			c.registerDeferredCallback(msgId, func(response *proxy.ServerMessage) {
				c.deferredDeleteSubscriber(publisherSessionId, streamType, nil, response)
			})
		}
		return nil, err
	} else if response.Type == "error" {
		return nil, fmt.Errorf("error creating %s subscriber for %s on %s: %+v", streamType, publisherSessionId, c, response.Error)
	} else if response.Command == nil {
		return nil, fmt.Errorf("unsupported response creating %s subscriber for %s on %s: %+v", streamType, publisherSessionId, c, response)
	}

	proxyId := response.Command.Id
	c.logger.Printf("Created %s subscriber %s on %s for %s", streamType, proxyId, c, publisherSessionId)
	subscriber := newProxySubscriber(c.logger, publisherSessionId, response.Command.Sid, streamType, response.Command.Bitrate, proxyId, c, listener, nil)
	c.subscribersLock.Lock()
	c.subscribers[proxyId] = subscriber
	c.subscribersLock.Unlock()
	sfuinternal.StatsSubscribersCurrent.WithLabelValues(string(streamType)).Inc()
	sfuinternal.StatsSubscribersTotal.WithLabelValues(string(streamType)).Inc()
	return subscriber, nil
}

func (c *proxyConnection) newRemoteSubscriber(ctx context.Context, listener sfu.Listener, publisherId api.PublicSessionId, publisherSessionId api.PublicSessionId, streamType sfu.StreamType, publisherConn *proxyConnection, remoteToken string) (sfu.Subscriber, error) {
	if c == publisherConn {
		return c.newSubscriber(ctx, listener, publisherId, publisherSessionId, streamType)
	}

	if remoteToken == "" {
		var err error
		if remoteToken, err = c.proxy.CreateToken(string(publisherId)); err != nil {
			return nil, err
		}
	}

	msg := &proxy.ClientMessage{
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:        "create-subscriber",
			StreamType:  streamType,
			PublisherId: publisherId,

			RemoteUrl:   publisherConn.rawUrl,
			RemoteToken: remoteToken,
		},
	}

	response, msgId, err := c.performSyncRequest(ctx, msg)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			c.registerDeferredCallback(msgId, func(response *proxy.ServerMessage) {
				c.deferredDeleteSubscriber(publisherSessionId, streamType, publisherConn, response)
			})
		}
		return nil, err
	} else if response.Type == "error" {
		return nil, fmt.Errorf("error creating remote %s subscriber for %s on %s (forwarded to %s): %+v", streamType, publisherSessionId, c, publisherConn, response.Error)
	} else if response.Command == nil {
		return nil, fmt.Errorf("unsupported response creating remote %s subscriber for %s on %s (forwarded to %s): %+v", streamType, publisherSessionId, c, publisherConn, response)
	}

	proxyId := response.Command.Id
	c.logger.Printf("Created remote %s subscriber %s on %s for %s (forwarded to %s)", streamType, proxyId, c, publisherSessionId, publisherConn)
	subscriber := newProxySubscriber(c.logger, publisherSessionId, response.Command.Sid, streamType, response.Command.Bitrate, proxyId, c, listener, publisherConn)
	c.subscribersLock.Lock()
	c.subscribers[proxyId] = subscriber
	c.subscribersLock.Unlock()
	sfuinternal.StatsSubscribersCurrent.WithLabelValues(string(streamType)).Inc()
	sfuinternal.StatsSubscribersTotal.WithLabelValues(string(streamType)).Inc()
	return subscriber, nil
}

type proxySettings struct {
	sfuinternal.CommonSettings
}

func newProxySettings(ctx context.Context, config *goconf.ConfigFile) (sfu.Settings, error) {
	settings := &proxySettings{
		CommonSettings: sfuinternal.CommonSettings{
			Logger: log.LoggerFromContext(ctx),
		},
	}
	if err := settings.load(config); err != nil {
		return nil, err
	}

	return settings, nil
}

func (s *proxySettings) load(config *goconf.ConfigFile) error {
	if err := s.Load(config); err != nil {
		return err
	}

	proxyTimeoutSeconds, _ := config.GetInt("mcu", "proxytimeout")
	if proxyTimeoutSeconds <= 0 {
		proxyTimeoutSeconds = defaultProxyTimeoutSeconds
	}
	proxyTimeout := time.Duration(proxyTimeoutSeconds) * time.Second
	s.Logger.Printf("Using a timeout of %s for proxy requests", proxyTimeout)
	s.SetTimeout(proxyTimeout)
	return nil
}

func (s *proxySettings) Reload(config *goconf.ConfigFile) {
	if err := s.load(config); err != nil {
		s.Logger.Printf("Error reloading proxy settings: %s", err)
	}
}

type proxySFU struct {
	logger  log.Logger
	urlType string
	token   atomic.Pointer[proxyToken]
	config  Config

	dialer        atomic.Pointer[websocket.Dialer]
	skipVerify    atomic.Bool
	connectionsMu sync.RWMutex
	// +checklocks:connectionsMu
	connections []*proxyConnection
	// +checklocks:connectionsMu
	connectionsMap map[string][]*proxyConnection
	connRequests   atomic.Int64
	nextSort       atomic.Int64

	settings sfu.Settings

	mu sync.RWMutex
	// +checklocks:mu
	publishers map[sfu.StreamId]*proxyConnection
	// +checklocks:mu
	publishersCond sync.Cond

	continentsMap atomic.Value

	// Timeouts for connections to proxy servers.
	timeouts atomic.Pointer[client.Timeouts]

	rpcClients *grpc.Clients
}

type proxyToken struct {
	id  string
	key *rsa.PrivateKey
}

func loadProxyToken(config *goconf.ConfigFile) (*proxyToken, error) {
	tokenId, _ := config.GetString("mcu", "token_id")
	if tokenId == "" {
		return nil, errors.New("no token id configured")
	}
	tokenKeyFilename, _ := config.GetString("mcu", "token_key")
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

	return &proxyToken{
		id:  tokenId,
		key: tokenKey,
	}, nil
}

func NewProxySFU(ctx context.Context, config *goconf.ConfigFile, etcdClient etcd.Client, rpcClients *grpc.Clients, dnsMonitor *dns.Monitor) (sfu.SFU, error) {
	logger := log.LoggerFromContext(ctx)
	urlType, _ := config.GetString("mcu", "urltype")
	if urlType == "" {
		urlType = proxyUrlTypeStatic
	}

	token, err := loadProxyToken(config)
	if err != nil {
		return nil, err
	}

	settings, err := newProxySettings(ctx, config)
	if err != nil {
		return nil, err
	}

	mcu := &proxySFU{
		logger:  logger,
		urlType: urlType,

		connectionsMap: make(map[string][]*proxyConnection),
		settings:       settings,

		publishers: make(map[sfu.StreamId]*proxyConnection),

		rpcClients: rpcClients,
	}
	mcu.token.Store(token)
	mcu.publishersCond.L = &mcu.mu
	mcu.loadTimeouts(config)

	if err := mcu.loadContinentsMap(config); err != nil {
		return nil, err
	}

	mcu.loadSkipVerify(config, false)
	mcu.updateDialer()

	switch urlType {
	case proxyUrlTypeStatic:
		mcu.config, err = NewConfigStatic(logger, config, mcu, dnsMonitor)
	case proxyUrlTypeEtcd:
		mcu.config, err = NewConfigEtcd(logger, config, etcdClient, mcu)
	default:
		err = fmt.Errorf("unsupported proxy URL type %s", urlType)
	}
	if err != nil {
		return nil, err
	}

	return mcu, nil
}

func (m *proxySFU) GetBandwidthLimits() (api.Bandwidth, api.Bandwidth) {
	return m.settings.MaxStreamBitrate(), m.settings.MaxScreenBitrate()
}

func (m *proxySFU) loadContinentsMap(cfg *goconf.ConfigFile) error {
	options, err := config.GetStringOptions(cfg, "continent-overrides", false)
	if err != nil {
		return err
	}

	if len(options) == 0 {
		m.setContinentsMap(nil)
		return nil
	}

	continentsMap := make(ContinentsMap)
	for option, value := range options {
		option := geoip.Continent(strings.ToUpper(strings.TrimSpace(option)))
		if !geoip.IsValidContinent(option) {
			m.logger.Printf("Ignore unknown continent %s", option)
			continue
		}

		var values []geoip.Continent
		for v := range internal.SplitEntries(value, ",") {
			v := geoip.Continent(strings.ToUpper(v))
			if !geoip.IsValidContinent(v) {
				m.logger.Printf("Ignore unknown continent %s for override %s", v, option)
				continue
			}
			values = append(values, v)
		}
		if len(values) == 0 {
			m.logger.Printf("No valid values found for continent override %s, ignoring", option)
			continue
		}

		continentsMap[option] = values
		m.logger.Printf("Mapping users on continent %s to %s", option, values)
	}

	m.setContinentsMap(continentsMap)
	return nil
}

func (m *proxySFU) Start(ctx context.Context) error {
	return m.config.Start()
}

func (m *proxySFU) Stop() {
	m.connectionsMu.RLock()
	defer m.connectionsMu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	for _, c := range m.connections {
		c.stop(ctx)
	}

	m.config.Stop()
}

func (m *proxySFU) CreateToken(subject string) (string, error) {
	tok := m.token.Load()
	claims := &proxy.TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt: jwt.NewNumericDate(time.Now()),
			Issuer:   tok.id,
			Subject:  subject,
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tokenString, err := token.SignedString(tok.key)
	if err != nil {
		return "", err
	}

	return tokenString, nil
}

func (m *proxySFU) getConnections() []*proxyConnection {
	m.connectionsMu.RLock()
	defer m.connectionsMu.RUnlock()

	return m.connections
}

func (m *proxySFU) ConnectionsCount() int {
	m.connectionsMu.RLock()
	defer m.connectionsMu.RUnlock()

	return len(m.connections)
}

func (m *proxySFU) hasConnections() bool {
	m.connectionsMu.RLock()
	defer m.connectionsMu.RUnlock()

	return slices.ContainsFunc(m.connections, func(conn *proxyConnection) bool {
		return conn.IsConnected()
	})
}

func (m *proxySFU) WaitForDisconnected(ctx context.Context) error {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()

	for m.hasConnections() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

func (m *proxySFU) WaitForConnections(ctx context.Context) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for !m.hasConnections() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

func (m *proxySFU) WaitForConnectionsEstablished(ctx context.Context, waitMap map[string]bool) error {
	m.connectionsMu.RLock()
	defer m.connectionsMu.RUnlock()

	for len(waitMap) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}

		for u := range waitMap {
			for _, c := range m.connections {
				if c.rawUrl == u && c.IsConnected() && c.SessionId() != "" {
					delete(waitMap, u)
					break
				}
			}
		}

		m.connectionsMu.RUnlock()
		time.Sleep(time.Millisecond)
		m.connectionsMu.RLock()
	}

	return nil
}

func (m *proxySFU) AddConnection(ignoreErrors bool, url string, ips ...net.IP) error {
	m.connectionsMu.Lock()
	defer m.connectionsMu.Unlock()

	var conns []*proxyConnection
	if len(ips) == 0 {
		conn, err := newProxyConnection(m, url, nil, "")
		if err != nil {
			if ignoreErrors {
				m.logger.Printf("Could not create proxy connection to %s: %s", url, err)
				return nil
			}

			return err
		}

		conns = append(conns, conn)
	} else {
		for _, ip := range ips {
			conn, err := newProxyConnection(m, url, ip, "")
			if err != nil {
				if ignoreErrors {
					m.logger.Printf("Could not create proxy connection to %s (%s): %s", url, ip, err)
					continue
				}

				return err
			}

			conns = append(conns, conn)
		}
	}

	for _, conn := range conns {
		m.logger.Printf("Adding new connection to %s", conn)
		conn.start()

		m.connections = append(m.connections, conn)
		if existing, found := m.connectionsMap[url]; found {
			m.connectionsMap[url] = append(existing, conn)
		} else {
			m.connectionsMap[url] = []*proxyConnection{conn}
		}
	}

	m.nextSort.Store(0)
	return nil
}

func (m *proxySFU) iterateConnections(url string, ips []net.IP) iter.Seq[*proxyConnection] {
	return func(yield func(*proxyConnection) bool) {
		m.connectionsMu.Lock()
		defer m.connectionsMu.Unlock()

		conns, found := m.connectionsMap[url]
		if !found {
			return
		}

		if len(ips) == 0 {
			for _, conn := range conns {
				if !yield(conn) {
					return
				}
			}
		} else {
			for _, conn := range conns {
				if slices.ContainsFunc(ips, func(i net.IP) bool {
					return i.Equal(conn.ip)
				}) {
					if !yield(conn) {
						return
					}
				}
			}
		}
	}
}

func (m *proxySFU) RemoveConnection(url string, ips ...net.IP) {
	for conn := range m.iterateConnections(url, ips) {
		m.logger.Printf("Removing connection to %s", conn)
		conn.closeIfEmpty()
	}
}

func (m *proxySFU) KeepConnection(url string, ips ...net.IP) {
	for conn := range m.iterateConnections(url, ips) {
		conn.stopCloseIfEmpty()
		conn.clearTemporary()
	}
}

func (m *proxySFU) getTimeouts() client.Timeouts {
	return *m.timeouts.Load()
}

func (m *proxySFU) loadTimeouts(config *goconf.ConfigFile) {
	timeouts := client.LoadTimeouts(m.logger, config, "mcu", client.Timeouts{})
	if prev := m.timeouts.Swap(&timeouts); prev == nil || *prev != timeouts {
		m.logger.Printf("Using ping interval of %s, read timeout of %s and write timeout of %s for proxy connections", timeouts.PingInterval, timeouts.ReadTimeout, timeouts.WriteTimeout)
	}
}

func (m *proxySFU) loadSkipVerify(config *goconf.ConfigFile, fromReload bool) {
	skipVerify, _ := config.GetBool("mcu", "skipverify")
	if prev := m.skipVerify.Swap(skipVerify); fromReload && prev == skipVerify {
		return
	}

	if skipVerify {
		m.logger.Println("WARNING: MCU verification is disabled!")
	} else if fromReload {
		m.logger.Println("MCU verification is enabled")
	}
}

// updateDialer replaces the dialer used for new connections to proxy servers
// if any of its settings changed.
func (m *proxySFU) updateDialer() {
	timeout := m.settings.Timeout()
	skipVerify := m.skipVerify.Load()
	if prev := m.dialer.Load(); prev != nil && prev.HandshakeTimeout == timeout &&
		(prev.TLSClientConfig != nil) == skipVerify {
		return
	}

	dialer := &websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: timeout,
	}
	if skipVerify {
		dialer.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: true,
		}
	}
	m.dialer.Store(dialer)
}

func (m *proxySFU) Reload(config *goconf.ConfigFile) {
	if token, err := loadProxyToken(config); err != nil {
		m.logger.Printf("Could not reload proxy token, keeping existing: %s", err)
	} else {
		m.token.Store(token)
	}

	m.settings.Reload(config)
	m.loadTimeouts(config)

	m.loadSkipVerify(config, true)
	m.updateDialer()

	if err := m.loadContinentsMap(config); err != nil {
		m.logger.Printf("Error loading continents map: %s", err)
	}

	if err := m.config.Reload(config); err != nil {
		m.logger.Printf("could not reload proxy configuration: %s", err)
	}
}

func (m *proxySFU) removeConnection(c *proxyConnection) {
	m.connectionsMu.Lock()
	defer m.connectionsMu.Unlock()

	if conns, found := m.connectionsMap[c.rawUrl]; found {
		idx := slices.Index(conns, c)
		if idx == -1 {
			return
		}

		conns = slices.Delete(conns, idx, idx+1)
		if len(conns) == 0 {
			delete(m.connectionsMap, c.rawUrl)
		} else {
			m.connectionsMap[c.rawUrl] = conns
		}

		m.connections = nil
		for _, conns := range m.connectionsMap {
			m.connections = append(m.connections, conns...)
		}

		m.nextSort.Store(0)
	}
}

func (m *proxySFU) SetOnConnected(f func()) {
	// Not supported.
}

func (m *proxySFU) SetOnDisconnected(f func()) {
	// Not supported.
}

type mcuProxyStats struct {
	Publishers int64                   `json:"publishers"`
	Clients    int64                   `json:"clients"`
	Details    []*proxyConnectionStats `json:"details"`
}

func (m *proxySFU) GetStats() any {
	result := &mcuProxyStats{}

	m.connectionsMu.RLock()
	defer m.connectionsMu.RUnlock()

	for _, conn := range m.connections {
		stats := conn.GetStats()
		result.Publishers += stats.Publishers
		result.Clients += stats.Clients
		result.Details = append(result.Details, stats)
	}
	return result
}

func (m *proxySFU) GetServerInfoSfu() *talk.BackendServerInfoSfu {
	m.connectionsMu.RLock()
	defer m.connectionsMu.RUnlock()

	sfu := &talk.BackendServerInfoSfu{
		Mode: talk.SfuModeProxy,
	}
	for _, c := range m.connections {
		proxy := talk.BackendServerInfoSfuProxy{
			Url: c.rawUrl,

			Temporary: c.IsTemporary(),
		}
		if len(c.ip) > 0 {
			proxy.IP = c.ip.String()
		}
		if c.IsConnected() {
			proxy.Connected = true
			proxy.Shutdown = new(c.IsShutdownScheduled())
			if since := c.connectedSince.Load(); since != 0 {
				t := time.UnixMicro(since)
				proxy.Uptime = &t
			}
			proxy.Version = c.Version()
			proxy.Features = c.Features()
			proxy.Country = c.Country()
			proxy.Load = new(c.Load())
			if bw := c.Bandwidth(); bw != nil {
				proxy.Bandwidth = &talk.BackendServerInfoSfuProxyBandwidth{
					Incoming: bw.Incoming,
					Outgoing: bw.Outgoing,
					Received: bw.Received,
					Sent:     bw.Sent,
				}
			}
		}
		sfu.Proxies = append(sfu.Proxies, proxy)
	}
	slices.SortFunc(sfu.Proxies, func(a, b talk.BackendServerInfoSfuProxy) int {
		c := strings.Compare(a.Url, b.Url)
		if c == 0 {
			c = strings.Compare(a.IP, b.IP)
		}
		return c
	})
	return sfu
}

func (m *proxySFU) getContinentsMap() ContinentsMap {
	continentsMap := m.continentsMap.Load()
	if continentsMap == nil {
		return nil
	}
	return continentsMap.(ContinentsMap)
}

func (m *proxySFU) setContinentsMap(continentsMap ContinentsMap) {
	if continentsMap == nil {
		continentsMap = make(ContinentsMap)
	}
	m.continentsMap.Store(continentsMap)
}

type mcuProxyConnectionsList []*proxyConnection

func ContinentsOverlap(a, b []geoip.Continent) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}

	for _, checkA := range a {
		if slices.Contains(b, checkA) {
			return true
		}
	}
	return false
}

func sortConnectionsForCountry(connections []*proxyConnection, country geoip.Country, continentMap ContinentsMap) []*proxyConnection {
	// Move connections in the same country to the start of the list.
	sorted := make(mcuProxyConnectionsList, 0, len(connections))
	unprocessed := make(mcuProxyConnectionsList, 0, len(connections))
	for _, conn := range connections {
		if country == conn.Country() {
			sorted = append(sorted, conn)
		} else {
			unprocessed = append(unprocessed, conn)
		}
	}
	if continents, found := geoip.ContinentMap[country]; found && len(unprocessed) > 1 {
		remaining := make(mcuProxyConnectionsList, 0, len(unprocessed))
		// Map continents to other continents (e.g. use Europe for Africa).
		for _, continent := range continents {
			if toAdd, found := continentMap[continent]; found {
				continents = append(continents, toAdd...)
			}
		}

		// Next up are connections on the same or mapped continent.
		for _, conn := range unprocessed {
			connCountry := conn.Country()
			if geoip.IsValidCountry(connCountry) {
				connContinents := geoip.ContinentMap[connCountry]
				if ContinentsOverlap(continents, connContinents) {
					sorted = append(sorted, conn)
				} else {
					remaining = append(remaining, conn)
				}
			} else {
				remaining = append(remaining, conn)
			}
		}
		unprocessed = remaining
	}
	// Add all other connections by load.
	sorted = append(sorted, unprocessed...)
	return sorted
}

func (m *proxySFU) getSortedConnections(initiator sfu.Initiator) []*proxyConnection {
	m.connectionsMu.RLock()
	connections := m.connections
	m.connectionsMu.RUnlock()
	if len(connections) < 2 {
		return connections
	}

	// Connections are re-sorted every <connectionSortRequests> requests or
	// every <connectionSortInterval>.
	now := time.Now().UnixNano()
	if m.connRequests.Add(1)%connectionSortRequests == 0 || m.nextSort.Load() <= now {
		m.nextSort.Store(now + int64(connectionSortInterval))

		sorted := slices.Clone(connections)
		slices.SortFunc(sorted, func(a, b *proxyConnection) int {
			return int(a.Load() - b.Load())
		})

		m.connectionsMu.Lock()
		m.connections = sorted
		m.connectionsMu.Unlock()
		connections = sorted
	}

	if initiator != nil {
		if country := initiator.Country(); geoip.IsValidCountry(country) {
			connections = sortConnectionsForCountry(connections, country, m.getContinentsMap())
		}
	}
	return connections
}

func (m *proxySFU) removePublisher(publisher *proxyPublisher) {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.publishers, sfu.GetStreamId(publisher.id, publisher.StreamType()))
}

func (m *proxySFU) createPublisher(ctx context.Context, listener sfu.Listener, id api.PublicSessionId, sid string, streamType sfu.StreamType, settings sfu.NewPublisherSettings, initiator sfu.Initiator, connections []*proxyConnection, isAllowed func(c *proxyConnection) bool) sfu.Publisher {
	var maxBitrate api.Bandwidth
	if streamType == sfu.StreamTypeScreen {
		maxBitrate = m.settings.MaxScreenBitrate()
	} else {
		maxBitrate = m.settings.MaxStreamBitrate()
	}

	publisherSettings := settings
	if publisherSettings.Bitrate <= 0 {
		publisherSettings.Bitrate = maxBitrate
	} else {
		publisherSettings.Bitrate = min(publisherSettings.Bitrate, maxBitrate)
	}

	for _, conn := range connections {
		if !isAllowed(conn) || conn.IsShutdownScheduled() || conn.IsTemporary() {
			continue
		}

		subctx, cancel := context.WithTimeout(ctx, m.settings.Timeout())
		defer cancel()

		publisher, err := conn.newPublisher(subctx, listener, id, sid, streamType, publisherSettings)
		if err != nil {
			m.logger.Printf("Could not create %s publisher for %s on %s: %s", streamType, id, conn, err)
			continue
		}

		m.mu.Lock()
		defer m.mu.Unlock()
		m.publishers[sfu.GetStreamId(id, streamType)] = conn
		m.publishersCond.Broadcast()
		return publisher
	}

	return nil
}

func (m *proxySFU) NewPublisher(ctx context.Context, listener sfu.Listener, id api.PublicSessionId, sid string, streamType sfu.StreamType, settings sfu.NewPublisherSettings, initiator sfu.Initiator) (sfu.Publisher, error) {
	connections := m.getSortedConnections(initiator)
	publisher := m.createPublisher(ctx, listener, id, sid, streamType, settings, initiator, connections, func(c *proxyConnection) bool {
		bw := c.Bandwidth()
		return bw == nil || bw.AllowIncoming()
	})
	if publisher == nil {
		// No proxy has available bandwidth, select one with the lowest currently used bandwidth.
		connections2 := make([]*proxyConnection, 0, len(connections))
		for _, c := range connections {
			if c.Bandwidth() != nil {
				connections2 = append(connections2, c)
			}
		}
		slices.SortFunc(connections2, func(a *proxyConnection, b *proxyConnection) int {
			var incoming_a *float64
			if bw := a.Bandwidth(); bw != nil {
				incoming_a = bw.Incoming
			}

			var incoming_b *float64
			if bw := b.Bandwidth(); bw != nil {
				incoming_b = bw.Incoming
			}

			switch {
			case incoming_a == nil && incoming_b == nil:
				return 0
			case incoming_a == nil && incoming_b != nil:
				return -1
			case incoming_a != nil && incoming_b == nil:
				return -1
			case *incoming_a < *incoming_b:
				return -1
			case *incoming_a > *incoming_b:
				return 1
			default:
				return 0
			}
		})
		publisher = m.createPublisher(ctx, listener, id, sid, streamType, settings, initiator, connections2, func(c *proxyConnection) bool {
			return true
		})
	}

	if publisher == nil {
		statsProxyNobackendAvailableTotal.WithLabelValues(string(streamType)).Inc()
		return nil, errors.New("no MCU connection available")
	}

	return publisher, nil
}

func (m *proxySFU) getPublisherConnection(publisher api.PublicSessionId, streamType sfu.StreamType) *proxyConnection {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.publishers[sfu.GetStreamId(publisher, streamType)]
}

func (m *proxySFU) waitForPublisherConnection(ctx context.Context, publisher api.PublicSessionId, streamType sfu.StreamType) *proxyConnection {
	m.mu.Lock()
	defer m.mu.Unlock()

	conn := m.publishers[sfu.GetStreamId(publisher, streamType)]
	if conn != nil {
		// Publisher was created while waiting for lock.
		return conn
	}

	stop := context.AfterFunc(ctx, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.publishersCond.Broadcast()
	})
	defer stop()

	sfuinternal.StatsWaitingForPublisherTotal.WithLabelValues(string(streamType)).Inc()
	for conn == nil {
		if err := ctx.Err(); err != nil {
			return nil
		}

		m.publishersCond.Wait()
		conn = m.publishers[sfu.GetStreamId(publisher, streamType)]
	}
	return conn
}

type proxyPublisherInfo struct {
	id    api.PublicSessionId
	conn  *proxyConnection
	token string
	err   error
}

func (m *proxySFU) createSubscriber(ctx context.Context, listener sfu.Listener, info *proxyPublisherInfo, publisher api.PublicSessionId, streamType sfu.StreamType, connections []*proxyConnection, isAllowed func(c *proxyConnection) bool) sfu.Subscriber {
	for _, conn := range connections {
		if !isAllowed(conn) || conn.IsShutdownScheduled() || conn.IsTemporary() {
			continue
		}

		subctx, cancel := context.WithTimeout(ctx, m.settings.Timeout())
		defer cancel()

		var subscriber sfu.Subscriber
		var err error
		if conn == info.conn {
			subscriber, err = conn.newSubscriber(subctx, listener, info.id, publisher, streamType)
		} else {
			subscriber, err = conn.newRemoteSubscriber(subctx, listener, info.id, publisher, streamType, info.conn, info.token)
		}
		if err != nil {
			m.logger.Printf("Could not create subscriber for %s publisher %s on %s: %s", streamType, publisher, conn, err)
			continue
		}

		return subscriber
	}

	return nil
}

func (m *proxySFU) NewSubscriber(ctx context.Context, listener sfu.Listener, publisher api.PublicSessionId, streamType sfu.StreamType, initiator sfu.Initiator) (sfu.Subscriber, error) {
	var publisherInfo *proxyPublisherInfo
	if conn := m.getPublisherConnection(publisher, streamType); conn != nil {
		// Fast common path: publisher is available locally.
		conn.publishersLock.Lock()
		id, found := conn.publisherIds[sfu.GetStreamId(publisher, streamType)]
		conn.publishersLock.Unlock()
		if !found {
			return nil, fmt.Errorf("unknown publisher %s", publisher)
		}

		publisherInfo = &proxyPublisherInfo{
			id:   id,
			conn: conn,
		}
	} else {
		m.logger.Printf("No %s publisher %s found yet, deferring", streamType, publisher)
		ch := make(chan *proxyPublisherInfo, 1)
		getctx, cancel := context.WithCancel(ctx)
		defer cancel()

		// Multiple lookups could find the publisher at the same time, only the
		// first result is used. Must not block so the lookups can finish.
		sendResult := func(info *proxyPublisherInfo) bool {
			select {
			case ch <- info:
				return true
			default:
				return false
			}
		}

		var wg sync.WaitGroup

		// Wait for publisher to be created locally.
		wg.Go(func() {
			if conn := m.waitForPublisherConnection(getctx, publisher, streamType); conn != nil {
				cancel() // Cancel pending RPC calls.

				conn.publishersLock.Lock()
				id, found := conn.publisherIds[sfu.GetStreamId(publisher, streamType)]
				conn.publishersLock.Unlock()
				if !found {
					sendResult(&proxyPublisherInfo{
						err: fmt.Errorf("unknown id for local %s publisher %s", streamType, publisher),
					})
					return
				}

				sendResult(&proxyPublisherInfo{
					id:   id,
					conn: conn,
				})
			}
		})

		// Wait for publisher to be created on one of the other servers in the cluster.
		if clients := m.rpcClients.GetClients(); len(clients) > 0 {
			for _, client := range clients {
				wg.Go(func() {
					id, url, ip, connectToken, publisherToken, err := client.GetPublisherId(getctx, publisher, streamType)
					if errors.Is(err, context.Canceled) {
						return
					} else if err != nil {
						m.logger.Printf("Error getting %s publisher id %s from %s: %s", streamType, publisher, client.Target(), err)
						return
					} else if id == "" {
						// Publisher not found on other server
						return
					}

					cancel() // Cancel pending RPC calls.
					m.logger.Printf("Found publisher id %s through %s on proxy %s", id, client.Target(), url)

					m.connectionsMu.RLock()
					connections := m.connections
					m.connectionsMu.RUnlock()
					var publisherConn *proxyConnection
					var temporaryConn bool
					for _, conn := range connections {
						if conn.rawUrl != url || !ip.Equal(conn.ip) {
							continue
						}

						// Simple case, signaling server has a connection to the same endpoint
						publisherConn = conn
						break
					}

					if publisherConn == nil {
						publisherConn, err = newProxyConnection(m, url, ip, connectToken)
						if err != nil {
							m.logger.Printf("Could not create temporary connection to %s for %s publisher %s: %s", url, streamType, publisher, err)
							return
						}

						temporaryConn = true
						publisherConn.setTemporary()
						publisherConn.start()
						if err := publisherConn.waitUntilConnected(ctx); err != nil {
							m.logger.Printf("Could not establish new connection to %s: %s", publisherConn, err)
							publisherConn.closeIfEmpty()
							return
						}

						m.connectionsMu.Lock()
						m.connections = append(m.connections, publisherConn)
						conns, found := m.connectionsMap[url]
						if found {
							conns = append(conns, publisherConn)
						} else {
							conns = []*proxyConnection{publisherConn}
						}
						m.connectionsMap[url] = conns
						m.connectionsMu.Unlock()
					}

					if !sendResult(&proxyPublisherInfo{
						id:    id,
						conn:  publisherConn,
						token: publisherToken,
					}) && temporaryConn {
						// Publisher was already found through another lookup.
						publisherConn.closeIfEmpty()
					}
				})
			}
		}

		wg.Wait()
		sendResult(&proxyPublisherInfo{
			err: fmt.Errorf("no %s publisher %s found", streamType, publisher),
		})

		select {
		case info := <-ch:
			publisherInfo = info
		case <-ctx.Done():
			return nil, fmt.Errorf("no %s publisher %s found", streamType, publisher)
		}
	}

	if publisherInfo.err != nil {
		return nil, publisherInfo.err
	}

	bw := publisherInfo.conn.Bandwidth()
	allowOutgoing := bw == nil || bw.AllowOutgoing()
	if !allowOutgoing || !publisherInfo.conn.IsSameCountry(initiator) {
		connections := m.getSortedConnections(initiator)
		if !allowOutgoing || len(connections) > 0 && !connections[0].IsSameCountry(publisherInfo.conn) {
			// Connect to remote publisher through "closer" gateway.
			subscriber := m.createSubscriber(ctx, listener, publisherInfo, publisher, streamType, connections, func(c *proxyConnection) bool {
				bw := c.Bandwidth()
				return bw == nil || bw.AllowOutgoing()
			})
			if subscriber == nil {
				connections2 := make([]*proxyConnection, 0, len(connections))
				for _, c := range connections {
					if c.Bandwidth() != nil {
						connections2 = append(connections2, c)
					}
				}
				slices.SortFunc(connections2, func(a *proxyConnection, b *proxyConnection) int {
					var outgoing_a *float64
					if bw := a.Bandwidth(); bw != nil {
						outgoing_a = bw.Outgoing
					}

					var outgoing_b *float64
					if bw := b.Bandwidth(); bw != nil {
						outgoing_b = bw.Outgoing
					}

					switch {
					case outgoing_a == nil && outgoing_b == nil:
						return 0
					case outgoing_a == nil && outgoing_b != nil:
						return -1
					case outgoing_a != nil && outgoing_b == nil:
						return -1
					case *outgoing_a < *outgoing_b:
						return -1
					case *outgoing_a > *outgoing_b:
						return 1
					default:
						return 0
					}
				})
				subscriber = m.createSubscriber(ctx, listener, publisherInfo, publisher, streamType, connections2, func(c *proxyConnection) bool {
					return true
				})
			}
			if subscriber != nil {
				return subscriber, nil
			}
		}
	}

	subctx, cancel := context.WithTimeout(ctx, m.settings.Timeout())
	defer cancel()

	subscriber, err := publisherInfo.conn.newSubscriber(subctx, listener, publisherInfo.id, publisher, streamType)
	if err != nil {
		if publisherInfo.conn.IsTemporary() {
			publisherInfo.conn.closeIfEmpty()
		}
		m.logger.Printf("Could not create subscriber for %s publisher %s on %s: %s", streamType, publisher, publisherInfo.conn, err)
		return nil, err
	}

	return subscriber, nil
}
