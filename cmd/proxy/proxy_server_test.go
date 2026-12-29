/**
 * Standalone signaling server for the Nextcloud Spreed app.
 * Copyright (C) 2022 struktur AG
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
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dlintw/goconf"
	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/client"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/geoip"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/internal"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/log"
	logtest "github.com/strukturag/nextcloud-spreed-signaling/v2/log/test"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/mock"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/proxy"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu"
	sfujanus "github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/janus"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/janus/janus"
	janustest "github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/janus/test"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/talk"
)

const (
	KeypairSizeForTest = 2048
	TokenIdForTest     = "foo"

	testTimeout = 10 * time.Second
)

func getWebsocketUrl(url string) string {
	if url, found := strings.CutPrefix(url, "http://"); found {
		return "ws://" + url + "/proxy"
	} else if url, found := strings.CutPrefix(url, "https://"); found {
		return "wss://" + url + "/proxy"
	} else {
		panic("Unsupported URL: " + url)
	}
}

func WaitForProxyServer(ctx context.Context, t *testing.T, proxy *ProxyServer) {
	// Wait for any channel messages to be processed.
	time.Sleep(10 * time.Millisecond)
	proxy.Stop()
	for {
		proxy.clientsLock.RLock()
		clients := len(proxy.clients)
		proxy.clientsLock.RUnlock()
		proxy.sessionsLock.RLock()
		sessions := len(proxy.sessions)
		proxy.sessionsLock.RUnlock()
		proxy.remoteConnectionsLock.Lock()
		remoteConnections := len(proxy.remoteConnections)
		proxy.remoteConnectionsLock.Unlock()
		handlers := proxy.handlersActive.Load()
		if clients == 0 &&
			sessions == 0 &&
			remoteConnections == 0 &&
			handlers == 0 {
			break
		}

		select {
		case <-ctx.Done():
			proxy.clientsLock.Lock()
			proxy.remoteConnectionsLock.Lock()
			assert.Fail(t, "Error waiting for proxy to terminate", "clients %+v / sessions %+v / remoteConnections %+v / handlers %d: %+v", clients, sessions, remoteConnections, handlers, ctx.Err())
			proxy.remoteConnectionsLock.Unlock()
			proxy.clientsLock.Unlock()
			return
		default:
			time.Sleep(time.Millisecond)
		}
	}
}

func newProxyServerForTest(t *testing.T) (*ProxyServer, *rsa.PrivateKey, *httptest.Server) {
	require := require.New(t)
	tempdir := t.TempDir()
	var proxy *ProxyServer
	t.Cleanup(func() {
		if proxy != nil {
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()

			WaitForProxyServer(ctx, t, proxy)
		}
	})

	r := mux.NewRouter()
	key, err := rsa.GenerateKey(rand.Reader, KeypairSizeForTest)
	require.NoError(err)
	priv := &pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}
	privkey, err := os.CreateTemp(tempdir, "privkey*.pem")
	require.NoError(err)
	require.NoError(pem.Encode(privkey, priv))
	require.NoError(privkey.Close())

	pubData, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(err)
	pub := &pem.Block{
		Type:  "RSA PUBLIC KEY",
		Bytes: pubData,
	}
	pubkey, err := os.CreateTemp(tempdir, "pubkey*.pem")
	require.NoError(err)
	require.NoError(pem.Encode(pubkey, pub))
	require.NoError(pubkey.Close())

	config := goconf.NewConfigFile()
	config.AddOption("tokens", TokenIdForTest, pubkey.Name())

	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	proxy, err = NewProxyServer(ctx, r, "0.0", config)
	require.NoError(err)

	server := httptest.NewServer(r)
	t.Cleanup(func() {
		server.Close()
	})

	return proxy, key, server
}

func TestCommandTypeLabel(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	for _, commandType := range []string{
		"create-publisher",
		"create-subscriber",
		"delete-publisher",
		"delete-subscriber",
		"publish-remote",
		"unpublish-remote",
		"get-publisher-streams",
	} {
		assert.Equal(commandType, getCommandTypeLabel(commandType))
	}
	assert.Equal("unknown", getCommandTypeLabel("foo"))
	assert.Equal("unknown", getCommandTypeLabel("\xff"))
}

func TestPayloadTypeLabel(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	for _, payloadType := range []string{
		"offer",
		"answer",
		"selectStream",
		"candidate",
		"endOfCandidates",
		"requestoffer",
		"sendoffer",
	} {
		assert.Equal(payloadType, getPayloadTypeLabel(payloadType))
	}
	assert.Equal("unknown", getPayloadTypeLabel("foo"))
	assert.Equal("unknown", getPayloadTypeLabel("\xff"))
}

func TestTokenValid(t *testing.T) {
	t.Parallel()
	proxyServer, key, _ := newProxyServerForTest(t)

	claims := &proxy.TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt: jwt.NewNumericDate(time.Now().Add(-maxTokenAge / 2)),
			Issuer:   TokenIdForTest,
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tokenString, err := token.SignedString(key)
	require.NoError(t, err)

	hello := &proxy.HelloClientMessage{
		Version: "1.0",
		Token:   tokenString,
	}
	if session, err := proxyServer.NewSession(hello); assert.NoError(t, err) {
		defer proxyServer.DeleteSession(session.Sid())
	}
}

func TestTokenNotSigned(t *testing.T) {
	t.Parallel()
	proxyServer, _, _ := newProxyServerForTest(t)

	claims := &proxy.TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt: jwt.NewNumericDate(time.Now().Add(-maxTokenAge / 2)),
			Issuer:   TokenIdForTest,
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodNone, claims)
	tokenString, err := token.SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)

	hello := &proxy.HelloClientMessage{
		Version: "1.0",
		Token:   tokenString,
	}
	if session, err := proxyServer.NewSession(hello); !assert.ErrorIs(t, err, TokenAuthFailed) {
		if session != nil {
			defer proxyServer.DeleteSession(session.Sid())
		}
	}
}

func TestTokenUnknown(t *testing.T) {
	t.Parallel()
	proxyServer, key, _ := newProxyServerForTest(t)

	claims := &proxy.TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt: jwt.NewNumericDate(time.Now().Add(-maxTokenAge / 2)),
			Issuer:   TokenIdForTest + "2",
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tokenString, err := token.SignedString(key)
	require.NoError(t, err)

	hello := &proxy.HelloClientMessage{
		Version: "1.0",
		Token:   tokenString,
	}
	if session, err := proxyServer.NewSession(hello); !assert.ErrorIs(t, err, TokenAuthFailed) {
		if session != nil {
			defer proxyServer.DeleteSession(session.Sid())
		}
	}
}

func TestTokenInFuture(t *testing.T) {
	t.Parallel()
	proxyServer, key, _ := newProxyServerForTest(t)

	claims := &proxy.TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			Issuer:   TokenIdForTest,
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tokenString, err := token.SignedString(key)
	require.NoError(t, err)

	hello := &proxy.HelloClientMessage{
		Version: "1.0",
		Token:   tokenString,
	}
	if session, err := proxyServer.NewSession(hello); !assert.ErrorIs(t, err, TokenNotValidYet) {
		if session != nil {
			defer proxyServer.DeleteSession(session.Sid())
		}
	}
}

func TestTokenExpired(t *testing.T) {
	t.Parallel()
	proxyServer, key, _ := newProxyServerForTest(t)

	claims := &proxy.TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt: jwt.NewNumericDate(time.Now().Add(-maxTokenAge * 2)),
			Issuer:   TokenIdForTest,
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tokenString, err := token.SignedString(key)
	require.NoError(t, err)

	hello := &proxy.HelloClientMessage{
		Version: "1.0",
		Token:   tokenString,
	}
	if session, err := proxyServer.NewSession(hello); !assert.ErrorIs(t, err, TokenExpired) {
		if session != nil {
			defer proxyServer.DeleteSession(session.Sid())
		}
	}
}

func TestPublicIPs(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	public := []string{
		"8.8.8.8",
		"172.15.1.2",
		"172.32.1.2",
		"192.167.0.1",
		"192.169.0.1",
	}
	private := []string{
		"127.0.0.1",
		"10.1.2.3",
		"172.16.1.2",
		"172.31.1.2",
		"192.168.0.1",
		"192.168.254.254",
	}
	for _, s := range public {
		ip := net.ParseIP(s)
		if assert.NotEmpty(ip, "invalid IP: %s", s) {
			assert.True(IsPublicIP(ip), "should be public IP: %s", s)
		}
	}

	for _, s := range private {
		ip := net.ParseIP(s)
		if assert.NotEmpty(ip, "invalid IP: %s", s) {
			assert.False(IsPublicIP(ip), "should be private IP: %s", s)
		}
	}
}

func TestWebsocketFeatures(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	_, _, server := newProxyServerForTest(t)

	conn, response, err := websocket.DefaultDialer.DialContext(context.Background(), getWebsocketUrl(server.URL), nil)
	require.NoError(t, err)
	defer conn.Close() // nolint

	if server := response.Header.Get("Server"); !strings.HasPrefix(server, "nextcloud-spreed-signaling-proxy/") {
		assert.Fail("expected valid server header", "received \"%s\"", server)
	}
	features := response.Header.Get("X-Spreed-Signaling-Features")
	featuresList := make(map[string]bool)
	for f := range internal.SplitEntries(features, ",") {
		if _, found := featuresList[f]; found {
			assert.Fail("duplicate feature", "id \"%s\" in \"%s\"", f, features)
		}
		featuresList[f] = true
	}
	assert.NotEmpty(featuresList, "expected valid features header, got \"%s\"", features)
	if _, found := featuresList["remote-streams"]; !found {
		assert.Fail("expected feature \"remote-streams\"", "received \"%s\"", features)
	}

	assert.NoError(conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Time{}))
}

func TestProxyMcuTimeout(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	proxy, _, _ := newProxyServerForTest(t)

	assert.Equal(time.Duration(defaultMcuTimeoutSeconds)*time.Second, proxy.getMcuTimeout())

	config := goconf.NewConfigFile()
	config.AddOption("mcu", "timeout", "2")
	require.NoError(proxy.loadConfig(config, true))
	assert.Equal(2*time.Second, proxy.getMcuTimeout())

	// Invalid values fall back to the default.
	config.AddOption("mcu", "timeout", "0")
	require.NoError(proxy.loadConfig(config, true))
	assert.Equal(time.Duration(defaultMcuTimeoutSeconds)*time.Second, proxy.getMcuTimeout())
}

func TestProxyDebugHandlersReload(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	proxy, _, server := newProxyServerForTest(t)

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

	config := goconf.NewConfigFile()
	config.AddOption("app", "debug", "true")
	require.NoError(proxy.loadConfig(config, true))
	assert.Equal(http.StatusOK, getStatus())

	config.RemoveOption("app", "debug")
	require.NoError(proxy.loadConfig(config, true))
	assert.Equal(http.StatusNotFound, getStatus())
}

func TestProxyWebsocketTimeouts(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	proxy, _, server := newProxyServerForTest(t)

	assert.Equal(client.Timeouts{}.WithDefaults(), proxy.getTimeouts())

	config := goconf.NewConfigFile()
	config.AddOption("http", "pinginterval", "1")
	config.AddOption("http", "readtimeout", "2")
	config.AddOption("http", "writetimeout", "3")
	require.NoError(proxy.loadConfig(config, true))
	assert.Equal(client.Timeouts{
		PingInterval: time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 3 * time.Second,
	}, proxy.getTimeouts())

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	conn, _, err := websocket.DefaultDialer.DialContext(ctx, getWebsocketUrl(server.URL), nil)
	require.NoError(err)
	defer conn.Close() // nolint

	pings := make(chan struct{}, 8)
	conn.SetPingHandler(func(msg string) error {
		select {
		case pings <- struct{}{}:
		default:
		}
		return conn.WriteControl(websocket.PongMessage, []byte(msg), time.Now().Add(time.Second))
	})
	go func() {
		for {
			if _, _, err := conn.NextReader(); err != nil {
				return
			}
		}
	}()

	// The initial ping is sent immediately, the next one after the interval.
	start := time.Now()
	for range 3 {
		select {
		case <-pings:
		case <-ctx.Done():
			require.NoError(ctx.Err())
		}
	}
	assert.Less(time.Since(start), 5*time.Second)

	require.NoError(proxy.loadConfig(goconf.NewConfigFile(), true))
	assert.Equal(client.Timeouts{}.WithDefaults(), proxy.getTimeouts())
}

func TestProxyCreateSession(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	_, key, server := newProxyServerForTest(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))

	if hello, err := client.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client.RunUntilLoad(ctx, 0)
	assert.NoError(err)
}

type TestMCU struct {
	t *testing.T
}

func (m *TestMCU) GetBandwidthLimits() (api.Bandwidth, api.Bandwidth) {
	return 0, 0
}

func (m *TestMCU) Start(ctx context.Context) error {
	return nil
}

func (m *TestMCU) Stop() {
}

func (m *TestMCU) Reload(config *goconf.ConfigFile) {
}

func (m *TestMCU) SetOnConnected(f func()) {
}

func (m *TestMCU) SetOnDisconnected(f func()) {
}

func (m *TestMCU) GetStats() any {
	return nil
}

func (m *TestMCU) GetServerInfoSfu() *talk.BackendServerInfoSfu {
	return nil
}

func (m *TestMCU) NewPublisher(ctx context.Context, listener sfu.Listener, id api.PublicSessionId, sid string, streamType sfu.StreamType, settings sfu.NewPublisherSettings, initiator sfu.Initiator) (sfu.Publisher, error) {
	return nil, errors.New("not implemented")
}

func (m *TestMCU) NewSubscriber(ctx context.Context, listener sfu.Listener, publisher api.PublicSessionId, streamType sfu.StreamType, initiator sfu.Initiator) (sfu.Subscriber, error) {
	return nil, errors.New("not implemented")
}

type TestMCUPublisher struct {
	id         api.PublicSessionId
	sid        string
	streamType sfu.StreamType
}

func (p *TestMCUPublisher) Id() string {
	return string(p.id)
}

func (p *TestMCUPublisher) PublisherId() api.PublicSessionId {
	return p.id
}

func (p *TestMCUPublisher) Sid() string {
	return p.sid
}

func (p *TestMCUPublisher) StreamType() sfu.StreamType {
	return p.streamType
}

func (p *TestMCUPublisher) MaxBitrate() api.Bandwidth {
	return 0
}

func (p *TestMCUPublisher) Close(ctx context.Context) {
}

func (p *TestMCUPublisher) SendMessage(ctx context.Context, message *api.MessageClientMessage, data *api.MessageClientMessageData, callback func(error, api.StringMap)) {
	callback(errors.New("not implemented"), nil)
}

func (p *TestMCUPublisher) HasMedia(sfu.MediaType) bool {
	return false
}

func (p *TestMCUPublisher) SetMedia(mediaTypes sfu.MediaType) {
}

func (p *TestMCUPublisher) GetStreams(ctx context.Context) ([]sfu.PublisherStream, error) {
	return nil, errors.New("not implemented")
}

func (p *TestMCUPublisher) PublishRemote(ctx context.Context, remoteId api.PublicSessionId, hostname string, port int, rtcpPort int) error {
	return errors.New("not implemented")
}

func (p *TestMCUPublisher) UnpublishRemote(ctx context.Context, remoteId api.PublicSessionId, hostname string, port int, rtcpPort int) error {
	return errors.New("not implemented")
}

type PublisherTestMCU struct {
	TestMCU
}

type TestPublisherWithBandwidth struct {
	TestMCUPublisher

	t         *testing.T
	bandwidth *sfu.ClientBandwidthInfo
}

func (p *TestPublisherWithBandwidth) Bandwidth() *sfu.ClientBandwidthInfo {
	return p.bandwidth
}

func (p *TestPublisherWithBandwidth) SendMessage(ctx context.Context, message *api.MessageClientMessage, data *api.MessageClientMessageData, callback func(error, api.StringMap)) {
	switch data.Type {
	case "offer":
		assert.Equal(p.t, mock.MockSdpOfferAudioAndVideo, data.Payload["sdp"])
		assert.NotNil(p.t, data.OfferSdp)
		callback(nil, api.StringMap{
			"type": "answer",
			"sdp":  mock.MockSdpAnswerAudioAndVideo,
		})
	case "requestoffer":
		callback(nil, api.StringMap{
			"type": "offer",
			"sdp":  mock.MockSdpOfferAudioOnly,
		})
	default:
		callback(fmt.Errorf("type %s not implemented", data.Type), nil)
	}
}

func (m *PublisherTestMCU) NewPublisher(ctx context.Context, listener sfu.Listener, id api.PublicSessionId, sid string, streamType sfu.StreamType, settings sfu.NewPublisherSettings, initiator sfu.Initiator) (sfu.Publisher, error) {
	publisher := &TestPublisherWithBandwidth{
		TestMCUPublisher: TestMCUPublisher{
			id:         id,
			sid:        sid,
			streamType: streamType,
		},

		t: m.t,
		bandwidth: &sfu.ClientBandwidthInfo{
			Sent:     api.BandwidthFromBytes(1000),
			Received: api.BandwidthFromBytes(2000),
		},
	}
	return publisher, nil
}

func NewPublisherTestMCU(t *testing.T) *PublisherTestMCU {
	return &PublisherTestMCU{
		TestMCU: TestMCU{
			t: t,
		},
	}
}

func TestProxyPublisherBandwidth(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)
	t.Cleanup(func() {
		assert.EqualValues(0, proxyServer.GetSessionsCount())
	})

	proxyServer.maxIncoming.Store(api.BandwidthFromBytes(10000))
	proxyServer.maxOutgoing.Store(api.BandwidthFromBytes(10000))

	mcu := NewPublisherTestMCU(t)
	proxyServer.mcu = mcu

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	assert.EqualValues(0, proxyServer.GetSessionsCount())

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))

	if hello, err := client.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:       "create-publisher",
			StreamType: sfu.StreamTypeVideo,
		},
	}))

	var clientId string
	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("2345", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			assert.NotEmpty(message.Command.Id)
			clientId = message.Command.Id
		}
	}
	require.NotEmpty(clientId)

	if publisher := proxyServer.GetPublisher(clientId); assert.NotNil(publisher) {
		assert.Equal(clientId, proxyServer.GetClientId(publisher))
	}

	proxyServer.updateLoad()

	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		if err := checkMessageType(message, "event"); assert.NoError(err) && assert.Equal("update-load", message.Event.Type) {
			assert.EqualValues(1, message.Event.Load)
			if bw := message.Event.Bandwidth; assert.NotNil(bw) {
				if assert.NotNil(bw.Incoming) {
					assert.InEpsilon(20, *bw.Incoming, 0.0001)
				}
				if assert.NotNil(bw.Outgoing) {
					assert.InEpsilon(10, *bw.Outgoing, 0.0001)
				}
			}
		}
	}

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "3456",
		Type: "payload",
		Payload: &proxy.PayloadClientMessage{
			Type:     "offer",
			ClientId: clientId,
			Payload: api.StringMap{
				"type": "offer",
				"sdp":  mock.MockSdpOfferAudioAndVideo,
			},
		},
	}))
	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("3456", message.Id)
		assert.Equal("payload", message.Type)
		if payload := message.Payload; assert.NotNil(payload) {
			assert.Equal(clientId, payload.ClientId)
			assert.Equal("offer", payload.Type)
			assert.Equal("answer", payload.Payload["type"])
			assert.Equal(mock.MockSdpAnswerAudioAndVideo, payload.Payload["sdp"])
		}
	}

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "4567",
		Type: "payload",
		Payload: &proxy.PayloadClientMessage{
			Type:     "endOfCandidates",
			ClientId: clientId,
		},
	}))
	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("4567", message.Id)
		assert.Equal("payload", message.Type)
		if payload := message.Payload; assert.NotNil(payload) {
			assert.Equal(clientId, payload.ClientId)
			assert.Equal("endOfCandidates", payload.Type)
			assert.Empty(payload.Payload)
		}
	}

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "5678",
		Type: "payload",
		Payload: &proxy.PayloadClientMessage{
			Type:     "requestoffer",
			ClientId: clientId,
		},
	}))
	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("5678", message.Id)
		assert.Equal("payload", message.Type)
		if payload := message.Payload; assert.NotNil(payload) {
			assert.Equal(clientId, payload.ClientId)
			assert.Equal("requestoffer", payload.Type)
			assert.Equal("offer", payload.Payload["type"])
			assert.Equal(mock.MockSdpOfferAudioOnly, payload.Payload["sdp"])
		}
	}
}

type HangingTestMCU struct {
	TestMCU
	ctx       context.Context
	creating  chan struct{}
	created   chan struct{}
	cancelled atomic.Bool
}

func NewHangingTestMCU(t *testing.T) *HangingTestMCU {
	ctx, closeFunc := context.WithCancel(context.Background())
	t.Cleanup(func() {
		closeFunc()
	})

	return &HangingTestMCU{
		TestMCU: TestMCU{
			t: t,
		},
		ctx:      ctx,
		creating: make(chan struct{}),
		created:  make(chan struct{}),
	}
}

func (m *HangingTestMCU) NewPublisher(ctx context.Context, listener sfu.Listener, id api.PublicSessionId, sid string, streamType sfu.StreamType, settings sfu.NewPublisherSettings, initiator sfu.Initiator) (sfu.Publisher, error) {
	ctx2, cancel := context.WithTimeout(m.ctx, testTimeout*2)
	defer cancel()

	m.creating <- struct{}{}
	defer func() {
		m.created <- struct{}{}
	}()

	select {
	case <-ctx.Done():
		m.cancelled.Store(true)
		return nil, ctx.Err()
	case <-ctx2.Done():
		return nil, errors.New("Should have been cancelled before")
	}
}

func (m *HangingTestMCU) NewSubscriber(ctx context.Context, listener sfu.Listener, publisher api.PublicSessionId, streamType sfu.StreamType, initiator sfu.Initiator) (sfu.Subscriber, error) {
	ctx2, cancel := context.WithTimeout(m.ctx, testTimeout*2)
	defer cancel()

	m.creating <- struct{}{}
	defer func() {
		m.created <- struct{}{}
	}()

	select {
	case <-ctx.Done():
		m.cancelled.Store(true)
		return nil, ctx.Err()
	case <-ctx2.Done():
		return nil, errors.New("Should have been cancelled before")
	}
}

func TestProxyCancelOnClose(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	mcu := NewHangingTestMCU(t)
	proxyServer.mcu = mcu

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))

	if hello, err := client.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:       "create-publisher",
			StreamType: sfu.StreamTypeVideo,
		},
	}))

	// Simulate expired session while request is still being processed.
	go func() {
		<-mcu.creating
		if session := proxyServer.GetSession(1); assert.NotNil(session) {
			session.Close()
		}
	}()

	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		if err := checkMessageType(message, "bye"); assert.NoError(err) {
			assert.Equal("session_closed", message.Bye.Reason)
		}
	}

	if message, err := client.RunUntilMessage(ctx); assert.Error(err) {
		assert.True(websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseNoStatusReceived), "expected close error, got %+v", err)
	} else {
		t.Errorf("expected error, got %+v", message)
	}

	<-mcu.created
	assert.True(mcu.cancelled.Load())
}

type CodecsTestMCU struct {
	TestMCU
}

func NewCodecsTestMCU(t *testing.T) *CodecsTestMCU {
	return &CodecsTestMCU{
		TestMCU: TestMCU{
			t: t,
		},
	}
}

func (m *CodecsTestMCU) NewPublisher(ctx context.Context, listener sfu.Listener, id api.PublicSessionId, sid string, streamType sfu.StreamType, settings sfu.NewPublisherSettings, initiator sfu.Initiator) (sfu.Publisher, error) {
	assert.Equal(m.t, "opus,g722", settings.AudioCodec)
	assert.Equal(m.t, "vp9,vp8,av1", settings.VideoCodec)
	return &TestMCUPublisher{
		id:         id,
		sid:        sid,
		streamType: streamType,
	}, nil
}

func TestProxyCodecs(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	mcu := NewCodecsTestMCU(t)
	proxyServer.mcu = mcu

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))

	if hello, err := client.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:       "create-publisher",
			StreamType: sfu.StreamTypeVideo,
			PublisherSettings: &sfu.NewPublisherSettings{
				AudioCodec: "opus,g722",
				VideoCodec: "vp9,vp8,av1",
			},
		},
	}))

	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("2345", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			assert.NotEmpty(message.Command.Id)
		}
	}
}

type StreamTestMCU struct {
	TestMCU

	streams []sfu.PublisherStream
}

type StreamsTestPublisher struct {
	TestMCUPublisher

	streams []sfu.PublisherStream
}

func (m *StreamTestMCU) NewPublisher(ctx context.Context, listener sfu.Listener, id api.PublicSessionId, sid string, streamType sfu.StreamType, settings sfu.NewPublisherSettings, initiator sfu.Initiator) (sfu.Publisher, error) {
	return &StreamsTestPublisher{
		TestMCUPublisher: TestMCUPublisher{
			id:         id,
			sid:        sid,
			streamType: streamType,
		},

		streams: m.streams,
	}, nil
}

func (p *StreamsTestPublisher) GetStreams(ctx context.Context) ([]sfu.PublisherStream, error) {
	return p.streams, nil
}

func NewStreamTestMCU(t *testing.T, streams []sfu.PublisherStream) *StreamTestMCU {
	return &StreamTestMCU{
		TestMCU: TestMCU{
			t: t,
		},

		streams: streams,
	}
}

func TestProxyStreams(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	streams := []sfu.PublisherStream{
		{
			Mid:    "0",
			Mindex: 0,
			Type:   "audio",
			Codec:  "opus",
		},
		{
			Mid:    "1",
			Mindex: 1,
			Type:   "video",
			Codec:  "vp8",
		},
	}

	mcu := NewStreamTestMCU(t, streams)
	proxyServer.mcu = mcu

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))

	if hello, err := client.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:       "create-publisher",
			StreamType: sfu.StreamTypeVideo,
		},
	}))

	var clientId string
	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("2345", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			if assert.NotEmpty(message.Command.Id) {
				clientId = message.Command.Id
			}
		}
	}

	require.NotEmpty(clientId, "should have received publisher id")

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "3456",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:     "get-publisher-streams",
			ClientId: clientId,
		},
	}))
	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("3456", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			assert.Equal(clientId, message.Command.Id)
			assert.Equal(streams, message.Command.Streams)
		}
	}
}

type RemoteSubscriberTestMCU struct {
	TestMCU

	publisher  *TestRemotePublisher
	subscriber *TestRemoteSubscriber
}

func NewRemoteSubscriberTestMCU(t *testing.T) *RemoteSubscriberTestMCU {
	return &RemoteSubscriberTestMCU{
		TestMCU: TestMCU{
			t: t,
		},
	}
}

type TestRemotePublisher struct {
	t *testing.T

	streamType sfu.StreamType
	refcnt     atomic.Int32
	closed     context.Context
	closeFunc  context.CancelFunc
	listener   sfu.Listener
	controller sfu.RemotePublisherController
}

func (p *TestRemotePublisher) Id() string {
	return "id"
}

func (p *TestRemotePublisher) PublisherId() api.PublicSessionId {
	return "id"
}

func (p *TestRemotePublisher) Sid() string {
	return "sid"
}

func (p *TestRemotePublisher) StreamType() sfu.StreamType {
	return p.streamType
}

func (p *TestRemotePublisher) MaxBitrate() api.Bandwidth {
	return 0
}

func (p *TestRemotePublisher) Close(ctx context.Context) {
	if count := p.refcnt.Add(-1); assert.GreaterOrEqual(p.t, int(count), 0) && count == 0 {
		defer p.closeFunc()
		shortCtx, cancel := context.WithTimeout(ctx, time.Millisecond)
		defer cancel()
		// Won't be able to preform remote call to actually stop publishing.
		if err := p.controller.StopPublishing(shortCtx, p); !errors.Is(err, context.DeadlineExceeded) {
			assert.NoError(p.t, err)
		}
		p.listener.PublisherClosed(p)
	}
}

func (p *TestRemotePublisher) SendMessage(ctx context.Context, message *api.MessageClientMessage, data *api.MessageClientMessageData, callback func(error, api.StringMap)) {
	callback(errors.New("not implemented"), nil)
}

func (p *TestRemotePublisher) Port() int {
	return 1
}

func (p *TestRemotePublisher) Controller() sfu.RemotePublisherController {
	return p.controller
}

func (p *TestRemotePublisher) RtcpPort() int {
	return 2
}

func (p *TestRemotePublisher) SetMedia(mediaType sfu.MediaType) {
}

func (p *TestRemotePublisher) HasMedia(mediaType sfu.MediaType) bool {
	return false
}

func (m *RemoteSubscriberTestMCU) NewRemotePublisher(ctx context.Context, listener sfu.Listener, controller sfu.RemotePublisherController, streamType sfu.StreamType) (sfu.RemotePublisher, error) {
	require.Nil(m.t, m.publisher)
	assert.EqualValues(m.t, "video", streamType)
	closeCtx, closeFunc := context.WithCancel(context.Background())
	m.publisher = &TestRemotePublisher{
		t: m.t,

		streamType: streamType,
		closed:     closeCtx,
		closeFunc:  closeFunc,
		listener:   listener,
		controller: controller,
	}
	m.publisher.refcnt.Add(1)
	return m.publisher, nil
}

type TestRemoteSubscriber struct {
	t *testing.T

	publisher *TestRemotePublisher
	listener  sfu.Listener
	closed    context.Context
	closeFunc context.CancelFunc
}

func (s *TestRemoteSubscriber) Id() string {
	return "id"
}

func (s *TestRemoteSubscriber) Sid() string {
	return "sid"
}

func (s *TestRemoteSubscriber) StreamType() sfu.StreamType {
	return s.publisher.StreamType()
}

func (s *TestRemoteSubscriber) MaxBitrate() api.Bandwidth {
	return 0
}

func (s *TestRemoteSubscriber) Close(ctx context.Context) {
	s.publisher.Close(ctx)
	s.closeFunc()
	s.listener.SubscriberClosed(s)
}

func (s *TestRemoteSubscriber) SendMessage(ctx context.Context, message *api.MessageClientMessage, data *api.MessageClientMessageData, callback func(error, api.StringMap)) {
	callback(errors.New("not implemented"), nil)
}

func (s *TestRemoteSubscriber) Publisher() api.PublicSessionId {
	return api.PublicSessionId(s.publisher.Id())
}

func (m *RemoteSubscriberTestMCU) NewRemoteSubscriber(ctx context.Context, listener sfu.Listener, publisher sfu.RemotePublisher) (sfu.RemoteSubscriber, error) {
	require.Nil(m.t, m.subscriber)
	pub, ok := publisher.(*TestRemotePublisher)
	require.True(m.t, ok)
	closeCtx, closeFunc := context.WithCancel(context.Background())
	m.subscriber = &TestRemoteSubscriber{
		t: m.t,

		publisher: pub,
		listener:  listener,
		closed:    closeCtx,
		closeFunc: closeFunc,
	}
	pub.refcnt.Add(1)
	return m.subscriber, nil
}

func TestProxyRemoteSubscriber(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	mcu := NewRemoteSubscriberTestMCU(t)
	proxyServer.mcu = mcu
	// Unused but must be set so remote subscribing works
	proxyServer.remoteToken.Store(&remoteToken{
		id:  "token",
		key: key,
	})
	proxyServer.remoteHostname.Store(new("test-hostname"))

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))

	if hello, err := client.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	publisherId := api.PublicSessionId("the-publisher-id")
	claims := &proxy.TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt: jwt.NewNumericDate(time.Now().Add(-maxTokenAge / 2)),
			Issuer:   TokenIdForTest,
			Subject:  string(publisherId),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tokenString, err := token.SignedString(key)
	require.NoError(err)

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:        "create-subscriber",
			StreamType:  sfu.StreamTypeVideo,
			PublisherId: publisherId,
			RemoteUrl:   "https://remote-hostname",
			RemoteToken: tokenString,
		},
	}))

	var clientId string
	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("2345", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
			clientId = message.Command.Id
		}
	}

	assert.True(proxyServer.hasRemotePublishers())

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "3456",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:     "delete-subscriber",
			ClientId: clientId,
		},
	}))

	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("3456", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			assert.Equal(clientId, message.Command.Id)
		}
	}

	if assert.NotNil(mcu.publisher) && assert.NotNil(mcu.subscriber) {
		select {
		case <-mcu.subscriber.closed.Done():
		case <-ctx.Done():
			assert.Fail("subscriber was not closed")
		}
		select {
		case <-mcu.publisher.closed.Done():
		case <-ctx.Done():
			assert.Fail("publisher was not closed")
		}
	}

	assert.False(proxyServer.hasRemotePublishers())
}

func TestProxyRemoteSubscriberRemotePublisherDeleted(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	mcu := NewRemoteSubscriberTestMCU(t)
	proxyServer.mcu = mcu
	// Unused but must be set so remote subscribing works
	proxyServer.remoteToken.Store(&remoteToken{
		id:  "token",
		key: key,
	})
	proxyServer.remoteHostname.Store(new("test-hostname"))

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))

	if hello, err := client.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	publisherId := api.PublicSessionId("the-publisher-id")
	claims := &proxy.TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt: jwt.NewNumericDate(time.Now().Add(-maxTokenAge / 2)),
			Issuer:   TokenIdForTest,
			Subject:  string(publisherId),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tokenString, err := token.SignedString(key)
	require.NoError(err)

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:        "create-subscriber",
			StreamType:  sfu.StreamTypeVideo,
			PublisherId: publisherId,
			RemoteUrl:   "https://remote-hostname",
			RemoteToken: tokenString,
		},
	}))

	var clientId string
	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("2345", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
			clientId = message.Command.Id
		}
	}

	require.NotNil(mcu.subscriber)
	assert.True(proxyServer.HasClients())

	// The remote publisher was closed.
	proxyServer.RemotePublisherDeleted(mcu.subscriber.Publisher())

	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		if err := checkMessageType(message, "event"); assert.NoError(err) {
			assert.Equal("subscriber-closed", message.Event.Type)
			assert.Equal(clientId, message.Event.ClientId)
		}
	}

	select {
	case <-mcu.subscriber.closed.Done():
	case <-ctx.Done():
		assert.Fail("subscriber was not closed")
	}

	assert.Nil(proxyServer.GetClient(clientId))
	assert.False(proxyServer.HasClients())

	// The subscriber is no longer known.
	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "3456",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:     "delete-subscriber",
			ClientId: clientId,
		},
	}))

	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("3456", message.Id)
		if err := checkMessageType(message, "error"); assert.NoError(err) {
			assert.Equal(UnknownClient.Code, message.Error.Code)
		}
	}
}

type existingRemotePublisherController struct {
	publisherId api.PublicSessionId
}

func (c *existingRemotePublisherController) PublisherId() api.PublicSessionId {
	return c.publisherId
}

func (c *existingRemotePublisherController) StartPublishing(ctx context.Context, publisher sfu.RemotePublisherProperties) error {
	return nil
}

func (c *existingRemotePublisherController) StopPublishing(ctx context.Context, publisher sfu.RemotePublisherProperties) error {
	return nil
}

func (c *existingRemotePublisherController) GetStreams(ctx context.Context) ([]sfu.PublisherStream, error) {
	return nil, nil
}

// ExistingRemotePublisherTestMCU simulates reusing an existing remote publisher
// which was created with a different controller.
type ExistingRemotePublisherTestMCU struct {
	RemoteSubscriberTestMCU
}

func (m *ExistingRemotePublisherTestMCU) NewRemotePublisher(ctx context.Context, listener sfu.Listener, controller sfu.RemotePublisherController, streamType sfu.StreamType) (sfu.RemotePublisher, error) {
	return m.RemoteSubscriberTestMCU.NewRemotePublisher(ctx, listener, &existingRemotePublisherController{
		publisherId: controller.PublisherId(),
	}, streamType)
}

func TestProxyRemoteSubscriberExistingPublisher(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	mcu := &ExistingRemotePublisherTestMCU{
		RemoteSubscriberTestMCU: *NewRemoteSubscriberTestMCU(t),
	}
	proxyServer.mcu = mcu
	proxyServer.remoteToken.Store(&remoteToken{
		id:  "token",
		key: key,
	})
	proxyServer.remoteHostname.Store(new("test-hostname"))

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))

	if hello, err := client.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	publisherId := api.PublicSessionId("the-publisher-id")
	claims := &proxy.TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt: jwt.NewNumericDate(time.Now().Add(-maxTokenAge / 2)),
			Issuer:   TokenIdForTest,
			Subject:  string(publisherId),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tokenString, err := token.SignedString(key)
	require.NoError(err)

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:        "create-subscriber",
			StreamType:  sfu.StreamTypeVideo,
			PublisherId: publisherId,
			RemoteUrl:   "https://remote-hostname",
			RemoteToken: tokenString,
		},
	}))

	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("2345", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
		}
	}

	// The controller of the request is not used by the existing publisher, so
	// it must not be kept registered.
	assert.False(proxyServer.hasRemotePublishers())
}

type FailingRemotePublisherTestMCU struct {
	TestMCU
}

func (m *FailingRemotePublisherTestMCU) NewRemotePublisher(ctx context.Context, listener sfu.Listener, controller sfu.RemotePublisherController, streamType sfu.StreamType) (sfu.RemotePublisher, error) {
	// Fetching the streams creates a connection to the remote proxy which is
	// not reachable.
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()

	if _, err := controller.GetStreams(ctx); err != nil {
		return nil, err
	}

	return nil, errors.New("should not happen")
}

func (m *FailingRemotePublisherTestMCU) NewRemoteSubscriber(ctx context.Context, listener sfu.Listener, publisher sfu.RemotePublisher) (sfu.RemoteSubscriber, error) {
	assert.Fail(m.t, "should not be called")
	return nil, errors.New("not implemented")
}

func (s *ProxyServer) hasRemoteConnections() bool {
	s.remoteConnectionsLock.Lock()
	defer s.remoteConnectionsLock.Unlock()

	return len(s.remoteConnections) > 0
}

func TestProxyRemoteSubscriberFailedClosesConnection(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	proxyServer.mcu = &FailingRemotePublisherTestMCU{
		TestMCU: TestMCU{
			t: t,
		},
	}
	proxyServer.remoteToken.Store(&remoteToken{
		id:  "token",
		key: key,
	})
	proxyServer.remoteHostname.Store(new("test-hostname"))

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))

	if hello, err := client.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	publisherId := api.PublicSessionId("the-publisher-id")
	claims := &proxy.TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt: jwt.NewNumericDate(time.Now().Add(-maxTokenAge / 2)),
			Issuer:   TokenIdForTest,
			Subject:  string(publisherId),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tokenString, err := token.SignedString(key)
	require.NoError(err)

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:        "create-subscriber",
			StreamType:  sfu.StreamTypeVideo,
			PublisherId: publisherId,
			RemoteUrl:   "http://127.0.0.1:1",
			RemoteToken: tokenString,
		},
	}))

	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("2345", message.Id)
		assert.NoError(checkMessageType(message, "error"))
	}

	// The connection to the remote proxy must not be kept (and reconnected)
	// if creating the remote publisher failed.
	assert.False(proxyServer.hasRemotePublishers())
	assert.False(proxyServer.hasRemoteConnections())
}

func TestProxyCloseRemoteOnSessionClose(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	mcu := NewRemoteSubscriberTestMCU(t)
	proxyServer.mcu = mcu
	// Unused but must be set so remote subscribing works
	proxyServer.remoteToken.Store(&remoteToken{
		id:  "token",
		key: key,
	})
	proxyServer.remoteHostname.Store(new("test-hostname"))

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))

	if hello, err := client.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	publisherId := api.PublicSessionId("the-publisher-id")
	claims := &proxy.TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt: jwt.NewNumericDate(time.Now().Add(-maxTokenAge / 2)),
			Issuer:   TokenIdForTest,
			Subject:  string(publisherId),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tokenString, err := token.SignedString(key)
	require.NoError(err)

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:        "create-subscriber",
			StreamType:  sfu.StreamTypeVideo,
			PublisherId: publisherId,
			RemoteUrl:   "https://remote-hostname",
			RemoteToken: tokenString,
		},
	}))

	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("2345", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
		}
	}

	// Closing the session will cause any active remote publishers stop be stopped.
	client.CloseWithBye()

	if assert.NotNil(mcu.publisher) && assert.NotNil(mcu.subscriber) {
		select {
		case <-mcu.subscriber.closed.Done():
		case <-ctx.Done():
			assert.Fail("subscriber was not closed")
		}
		select {
		case <-mcu.publisher.closed.Done():
		case <-ctx.Done():
			assert.Fail("publisher was not closed")
		}
	}
}

type UnpublishRemoteTestMCU struct {
	TestMCU

	publisher atomic.Pointer[UnpublishRemoteTestPublisher]
}

func NewUnpublishRemoteTestMCU(t *testing.T) *UnpublishRemoteTestMCU {
	return &UnpublishRemoteTestMCU{
		TestMCU: TestMCU{
			t: t,
		},
	}
}

type UnpublishRemoteTestPublisher struct {
	TestMCUPublisher

	t *testing.T // +checklocksignore: Only written to from constructor.

	mu sync.RWMutex
	// +checklocks:mu
	remoteId api.PublicSessionId
	// +checklocks:mu
	remoteData *remotePublisherData

	unpublished   context.Context    // +checklocksignore: Only written to from constructor.
	unpublishFunc context.CancelFunc // +checklocksignore: Only written to from constructor.
}

func (m *UnpublishRemoteTestMCU) NewPublisher(ctx context.Context, listener sfu.Listener, id api.PublicSessionId, sid string, streamType sfu.StreamType, settings sfu.NewPublisherSettings, initiator sfu.Initiator) (sfu.Publisher, error) {
	unpublished, unpublishFunc := context.WithCancel(context.Background())
	publisher := &UnpublishRemoteTestPublisher{
		TestMCUPublisher: TestMCUPublisher{
			id:         id,
			sid:        sid,
			streamType: streamType,
		},

		t:             m.t,
		unpublished:   unpublished,
		unpublishFunc: unpublishFunc,
	}
	m.publisher.Store(publisher)
	return publisher, nil
}

func (p *UnpublishRemoteTestPublisher) getRemoteId() api.PublicSessionId {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.remoteId
}

func (p *UnpublishRemoteTestPublisher) getRemoteData() *remotePublisherData {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.remoteData
}

func (p *UnpublishRemoteTestPublisher) clearRemote() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.remoteId = ""
	p.remoteData = nil
}

func (p *UnpublishRemoteTestPublisher) PublishRemote(ctx context.Context, remoteId api.PublicSessionId, hostname string, port int, rtcpPort int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if assert.Empty(p.t, p.remoteId) {
		p.remoteId = remoteId
		p.remoteData = &remotePublisherData{
			hostname: hostname,
			port:     port,
			rtcpPort: rtcpPort,
		}
	}
	return nil
}

func (p *UnpublishRemoteTestPublisher) UnpublishRemote(ctx context.Context, remoteId api.PublicSessionId, hostname string, port int, rtcpPort int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	assert.Equal(p.t, remoteId, p.remoteId)
	if remoteData := p.remoteData; assert.NotNil(p.t, remoteData) &&
		assert.Equal(p.t, remoteData.hostname, hostname) &&
		assert.Equal(p.t, remoteData.port, port) &&
		assert.Equal(p.t, remoteData.rtcpPort, rtcpPort) {
		p.remoteId = ""
		p.remoteData = nil
	}
	p.unpublishFunc()
	return nil
}

func TestProxyUnpublishRemote(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	mcu := NewUnpublishRemoteTestMCU(t)
	proxyServer.mcu = mcu

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client1 := NewProxyTestClient(ctx, t, server.URL)
	defer client1.CloseWithBye()

	require.NoError(client1.SendHello(key))

	if hello, err := client1.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client1.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	publisherId := api.PublicSessionId("the-publisher-id")
	require.NoError(client1.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:        "create-publisher",
			PublisherId: publisherId,
			Sid:         "1234-abcd",
			StreamType:  sfu.StreamTypeVideo,
			PublisherSettings: &sfu.NewPublisherSettings{
				Bitrate:    1234567,
				MediaTypes: sfu.MediaTypeAudio | sfu.MediaTypeVideo,
			},
		},
	}))

	var clientId string
	if message, err := client1.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("2345", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
			clientId = message.Command.Id
		}
	}

	client2 := NewProxyTestClient(ctx, t, server.URL)
	defer client2.CloseWithBye()

	require.NoError(client2.SendHello(key))

	hello2, err := client2.RunUntilHello(ctx)
	if assert.NoError(err) {
		assert.NotEmpty(hello2.Hello.SessionId, "%+v", hello2)
	}

	_, err = client2.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	require.NoError(client2.WriteJSON(&proxy.ClientMessage{
		Id:   "3456",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:       "publish-remote",
			StreamType: sfu.StreamTypeVideo,
			ClientId:   clientId,
			Hostname:   "remote-host",
			Port:       10001,
			RtcpPort:   10002,
		},
	}))

	if message, err := client2.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("3456", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
		}
	}

	if publisher := mcu.publisher.Load(); assert.NotNil(publisher) {
		assert.Equal(hello2.Hello.SessionId, publisher.getRemoteId())
		if remoteData := publisher.getRemoteData(); assert.NotNil(remoteData) {
			assert.Equal("remote-host", remoteData.hostname)
			assert.Equal(10001, remoteData.port)
			assert.Equal(10002, remoteData.rtcpPort)
		}
	}

	require.NoError(client2.WriteJSON(&proxy.ClientMessage{
		Id:   "4567",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:       "unpublish-remote",
			StreamType: sfu.StreamTypeVideo,
			ClientId:   clientId,
			Hostname:   "remote-host",
			Port:       10001,
			RtcpPort:   10002,
		},
	}))

	if message, err := client2.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("4567", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
		}
	}

	if publisher := mcu.publisher.Load(); assert.NotNil(publisher) {
		assert.Empty(publisher.getRemoteId())
		assert.Nil(publisher.getRemoteData())
	}
}

func TestProxyUnpublishRemotePublisherClosed(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	mcu := NewUnpublishRemoteTestMCU(t)
	proxyServer.mcu = mcu

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client1 := NewProxyTestClient(ctx, t, server.URL)
	defer client1.CloseWithBye()

	require.NoError(client1.SendHello(key))

	if hello, err := client1.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client1.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	publisherId := api.PublicSessionId("the-publisher-id")
	require.NoError(client1.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:        "create-publisher",
			PublisherId: publisherId,
			Sid:         "1234-abcd",
			StreamType:  sfu.StreamTypeVideo,
			PublisherSettings: &sfu.NewPublisherSettings{
				Bitrate:    1234567,
				MediaTypes: sfu.MediaTypeAudio | sfu.MediaTypeVideo,
			},
		},
	}))

	var clientId string
	if message, err := client1.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("2345", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
			clientId = message.Command.Id
		}
	}

	client2 := NewProxyTestClient(ctx, t, server.URL)
	defer client2.CloseWithBye()

	require.NoError(client2.SendHello(key))

	hello2, err := client2.RunUntilHello(ctx)
	if assert.NoError(err) {
		assert.NotEmpty(hello2.Hello.SessionId, "%+v", hello2)
	}

	_, err = client2.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	require.NoError(client2.WriteJSON(&proxy.ClientMessage{
		Id:   "3456",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:       "publish-remote",
			StreamType: sfu.StreamTypeVideo,
			ClientId:   clientId,
			Hostname:   "remote-host",
			Port:       10001,
			RtcpPort:   10002,
		},
	}))

	if message, err := client2.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("3456", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
		}
	}

	if publisher := mcu.publisher.Load(); assert.NotNil(publisher) {
		assert.Equal(hello2.Hello.SessionId, publisher.getRemoteId())
		if remoteData := publisher.getRemoteData(); assert.NotNil(remoteData) {
			assert.Equal("remote-host", remoteData.hostname)
			assert.Equal(10001, remoteData.port)
			assert.Equal(10002, remoteData.rtcpPort)
		}
	}

	require.NoError(client1.WriteJSON(&proxy.ClientMessage{
		Id:   "4567",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:     "delete-publisher",
			ClientId: clientId,
		},
	}))

	if message, err := client1.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("4567", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
		}
	}

	// Remote publishing was not stopped explicitly...
	if publisher := mcu.publisher.Load(); assert.NotNil(publisher) {
		assert.Equal(hello2.Hello.SessionId, publisher.getRemoteId())
		if remoteData := publisher.getRemoteData(); assert.NotNil(remoteData) {
			assert.Equal("remote-host", remoteData.hostname)
			assert.Equal(10001, remoteData.port)
			assert.Equal(10002, remoteData.rtcpPort)
		}
	}

	// Wait for the publisher deletion to be handled completely.
	if message, err := client2.RunUntilMessage(ctx); assert.NoError(err) {
		if err := checkMessageType(message, "event"); assert.NoError(err) {
			assert.Equal("publisher-closed", message.Event.Type)
			assert.Equal(clientId, message.Event.ClientId)
		}
	}

	// ...but the session no longer contains information on the remote publisher.
	if data, err := proxyServer.cookie.DecodePublic(hello2.Hello.SessionId); assert.NoError(err) {
		session := proxyServer.GetSession(data.Sid)
		if assert.NotNil(session) {
			session.remotePublishersLock.Lock()
			defer session.remotePublishersLock.Unlock()
			assert.Empty(session.remotePublishers)
		}
	}

	if publisher := mcu.publisher.Load(); assert.NotNil(publisher) {
		publisher.clearRemote()
	}
}

func TestProxyUnpublishRemoteOnSessionClose(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	mcu := NewUnpublishRemoteTestMCU(t)
	proxyServer.mcu = mcu

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client1 := NewProxyTestClient(ctx, t, server.URL)
	defer client1.CloseWithBye()

	require.NoError(client1.SendHello(key))

	if hello, err := client1.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client1.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	publisherId := api.PublicSessionId("the-publisher-id")
	require.NoError(client1.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:        "create-publisher",
			PublisherId: publisherId,
			Sid:         "1234-abcd",
			StreamType:  sfu.StreamTypeVideo,
			PublisherSettings: &sfu.NewPublisherSettings{
				Bitrate:    1234567,
				MediaTypes: sfu.MediaTypeAudio | sfu.MediaTypeVideo,
			},
		},
	}))

	var clientId string
	if message, err := client1.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("2345", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
			clientId = message.Command.Id
		}
	}

	client2 := NewProxyTestClient(ctx, t, server.URL)
	defer client2.CloseWithBye()

	require.NoError(client2.SendHello(key))

	hello2, err := client2.RunUntilHello(ctx)
	if assert.NoError(err) {
		assert.NotEmpty(hello2.Hello.SessionId, "%+v", hello2)
	}

	_, err = client2.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	require.NoError(client2.WriteJSON(&proxy.ClientMessage{
		Id:   "3456",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:       "publish-remote",
			StreamType: sfu.StreamTypeVideo,
			ClientId:   clientId,
			Hostname:   "remote-host",
			Port:       10001,
			RtcpPort:   10002,
		},
	}))

	if message, err := client2.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("3456", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
		}
	}

	if publisher := mcu.publisher.Load(); assert.NotNil(publisher) {
		assert.Equal(hello2.Hello.SessionId, publisher.getRemoteId())
		if remoteData := publisher.getRemoteData(); assert.NotNil(remoteData) {
			assert.Equal("remote-host", remoteData.hostname)
			assert.Equal(10001, remoteData.port)
			assert.Equal(10002, remoteData.rtcpPort)
		}
	}

	// Closing the session will cause any active remote publishers stop be stopped.
	client2.CloseWithBye()

	if publisher := mcu.publisher.Load(); assert.NotNil(publisher) {
		select {
		case <-publisher.unpublished.Done():
		case <-ctx.Done():
			assert.Fail("remote publisher was not unpublished")
		}
		assert.Empty(publisher.getRemoteId())
		assert.Nil(publisher.getRemoteData())
	}
}

func TestExpireSessions(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		proxyServer, key, server := newProxyServerForTest(t)
		server.Close()

		// No-op
		proxyServer.expireSessions()

		claims := &proxy.TokenClaims{
			RegisteredClaims: jwt.RegisteredClaims{
				IssuedAt: jwt.NewNumericDate(time.Now().Add(-maxTokenAge / 2)),
				Issuer:   TokenIdForTest,
			},
		}
		token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tokenString, err := token.SignedString(key)
		require.NoError(err)

		hello := &proxy.HelloClientMessage{
			Version: "1.0",
			Token:   tokenString,
		}
		session, err := proxyServer.NewSession(hello)
		require.NoError(err)
		t.Cleanup(func() {
			proxyServer.DeleteSession(session.Sid())
		})
		assert.Same(session, proxyServer.GetSession(session.Sid()))

		proxyServer.expireSessions()
		assert.Same(session, proxyServer.GetSession(session.Sid()))

		time.Sleep(sessionExpirationTime)
		proxyServer.expireSessions()

		assert.Nil(proxyServer.GetSession(session.Sid()))
	})
}

func TestScheduleShutdownEmpty(t *testing.T) {
	t.Parallel()

	proxyServer, _, _ := newProxyServerForTest(t)

	proxyServer.ScheduleShutdown()
	<-proxyServer.ShutdownChannel()
}

func TestScheduleShutdownNoClients(t *testing.T) {
	t.Parallel()

	require := require.New(t)
	assert := assert.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))

	if hello, err := client.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	proxyServer.ScheduleShutdown()

	if msg, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("event", msg.Type)
		if event := msg.Event; assert.NotNil(event) {
			assert.Equal("shutdown-scheduled", event.Type)
		}
	}

	<-proxyServer.ShutdownChannel()
}

func runUntilEvent(ctx context.Context, t *testing.T, client *ProxyTestClient, eventType string) {
	t.Helper()
	assert := assert.New(t)
	for {
		msg, err := client.RunUntilMessage(ctx)
		if !assert.NoError(err) {
			return
		}

		if msg.Type == "event" && msg.Event != nil && msg.Event.Type == "update-load" {
			continue
		}

		if assert.Equal("event", msg.Type, "%+v", msg) && assert.NotNil(msg.Event, "%+v", msg) {
			assert.Equal(eventType, msg.Event.Type, "%+v", msg)
		}
		return
	}
}

func TestBroadcastSlowSession(t *testing.T) {
	t.Parallel()

	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client1 := NewProxyTestClient(ctx, t, server.URL)
	defer client1.CloseWithBye()
	require.NoError(client1.SendHello(key))
	hello1, err := client1.RunUntilHello(ctx)
	require.NoError(err)
	_, err = client1.RunUntilLoad(ctx, 0)
	require.NoError(err)

	client2 := NewProxyTestClient(ctx, t, server.URL)
	defer client2.CloseWithBye()
	require.NoError(client2.SendHello(key))
	_, err = client2.RunUntilHello(ctx)
	require.NoError(err)
	_, err = client2.RunUntilLoad(ctx, 0)
	require.NoError(err)

	var session1 *ProxySession
	proxyServer.IterateSessions(func(session *ProxySession) {
		if session.PublicId() == hello1.Hello.SessionId {
			session1 = session
		}
	})
	require.NotNil(session1)

	// Simulate a slow connection of the first client, sending to it blocks.
	session1.clientLock.Lock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			session1.clientLock.Unlock()
		}
	}
	defer unlock()

	for _, eventType := range []string{"backend-disconnected", "backend-connected"} {
		processed := make(chan struct{})
		go func() {
			defer close(processed)
			switch eventType {
			case "backend-disconnected":
				proxyServer.onMcuDisconnected()
			case "backend-connected":
				proxyServer.onMcuConnected()
			}
		}()

		// Notifying the sessions is not blocked by the slow session.
		select {
		case <-processed:
		case <-ctx.Done():
			require.NoError(ctx.Err())
		}

		runUntilEvent(ctx, t, client2, eventType)
	}

	// The slow session receives the events in order once it is no longer blocked.
	unlock()
	runUntilEvent(ctx, t, client1, "backend-disconnected")
	runUntilEvent(ctx, t, client1, "backend-connected")
}

func TestScheduleShutdown(t *testing.T) {
	t.Parallel()

	require := require.New(t)
	assert := assert.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	mcu := NewPublisherTestMCU(t)
	proxyServer.mcu = mcu

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))

	if hello, err := client.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err := client.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	publisherId := api.PublicSessionId("the-publisher-id")
	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:        "create-publisher",
			PublisherId: publisherId,
			Sid:         "1234-abcd",
			StreamType:  sfu.StreamTypeVideo,
			PublisherSettings: &sfu.NewPublisherSettings{
				Bitrate:    1234567,
				MediaTypes: sfu.MediaTypeAudio | sfu.MediaTypeVideo,
			},
		},
	}))

	var clientId string
	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("2345", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
			clientId = message.Command.Id
		}
	}

	readyChan := make(chan struct{})
	var readyReceived atomic.Bool
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		select {
		case <-proxyServer.ShutdownChannel():
			// Shutdown must only happen after "readyChan" was closed.
			select {
			case <-readyChan:
				readyReceived.Store(true)
			default:
			}
		case <-ctx.Done():
			assert.NoError(ctx.Err())
		}
	}()

	proxyServer.ScheduleShutdown()

	if msg, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("event", msg.Type)
		if event := msg.Event; assert.NotNil(event) {
			assert.Equal("shutdown-scheduled", event.Type)
		}
	}
	close(readyChan)

	proxyServer.ScheduleShutdown()

	select {
	case <-proxyServer.ShutdownChannel():
		assert.Fail("should only shutdown after all clients closed")
	default:
	}
	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "4567",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:     "delete-publisher",
			ClientId: clientId,
		},
	}))

	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("4567", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
		}
	}

	<-proxyServer.ShutdownChannel()
	<-shutdownDone
	assert.True(readyReceived.Load())
}

func TestScheduleShutdownOnResume(t *testing.T) {
	t.Parallel()

	require := require.New(t)
	assert := assert.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	mcu := NewPublisherTestMCU(t)
	proxyServer.mcu = mcu

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))

	hello, err := client.RunUntilHello(ctx)
	if assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err = client.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	publisherId := api.PublicSessionId("the-publisher-id")
	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:        "create-publisher",
			PublisherId: publisherId,
			Sid:         "1234-abcd",
			StreamType:  sfu.StreamTypeVideo,
			PublisherSettings: &sfu.NewPublisherSettings{
				Bitrate:    1234567,
				MediaTypes: sfu.MediaTypeAudio | sfu.MediaTypeVideo,
			},
		},
	}))

	var clientId string
	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("2345", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
			clientId = message.Command.Id
		}
	}

	readyChan := make(chan struct{})
	var readyReceived atomic.Bool
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		select {
		case <-proxyServer.ShutdownChannel():
			// Shutdown must only happen after "readyChan" was closed.
			select {
			case <-readyChan:
				readyReceived.Store(true)
			default:
			}
		case <-ctx.Done():
			assert.NoError(ctx.Err())
		}
	}()

	client.Close()

	proxyServer.ScheduleShutdown()

	client = NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	hello2 := &proxy.ClientMessage{
		Id:   "1234",
		Type: "hello",
		Hello: &proxy.HelloClientMessage{
			Version:  "1.0",
			Features: []string{},
			ResumeId: hello.Hello.SessionId,
		},
	}
	require.NoError(client.WriteJSON(hello2))

	// The "shutdown-scheduled" event of "ScheduleShutdown" is sent asynchronously
	// to the existing session, so it might also be received by the resumed client
	// (in addition to the event sent after resuming). Duplicate events are fine.
	runUntilMessageSkipShutdown := func() (*proxy.ServerMessage, error) {
		for {
			msg, err := client.RunUntilMessage(ctx)
			if err != nil || msg.Type != "event" || msg.Event == nil || msg.Event.Type != "shutdown-scheduled" {
				return msg, err
			}
		}
	}

	if hello3, err := runUntilMessageSkipShutdown(); assert.NoError(err) {
		if assert.NoError(checkMessageType(hello3, "hello")) {
			assert.Equal(hello.Hello.SessionId, hello3.Hello.SessionId)
		}
	}

	if msg, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("event", msg.Type)
		if event := msg.Event; assert.NotNil(event) {
			assert.Equal("shutdown-scheduled", event.Type)
		}
	}

	client2 := NewProxyTestClient(ctx, t, server.URL)
	defer client2.CloseWithBye()

	require.NoError(client2.SendHello(key))

	if hello, err := client2.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	if msg, err := client2.RunUntilMessage(ctx); assert.NoError(err) {
		assert.Equal("event", msg.Type)
		if event := msg.Event; assert.NotNil(event) {
			assert.Equal("shutdown-scheduled", event.Type)
		}
	}
	close(readyChan)

	proxyServer.ScheduleShutdown()

	select {
	case <-proxyServer.ShutdownChannel():
		assert.Fail("should only shutdown after all clients closed")
	default:
	}
	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "4567",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:     "delete-publisher",
			ClientId: clientId,
		},
	}))

	if message, err := runUntilMessageSkipShutdown(); assert.NoError(err) {
		assert.Equal("4567", message.Id)
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			require.NotEmpty(message.Command.Id)
		}
	}

	<-proxyServer.ShutdownChannel()
	<-shutdownDone
	assert.True(readyReceived.Load())
}

type testRemotePublisherProperties struct {
	port     int
	rtcpPort int
}

func (p *testRemotePublisherProperties) Port() int {
	return p.port
}

func (p *testRemotePublisherProperties) RtcpPort() int {
	return p.rtcpPort
}

func TestProxyReloadRemoteHostname(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	mcu := NewUnpublishRemoteTestMCU(t)
	proxyServer.mcu = mcu
	proxyServer.remoteToken.Store(&remoteToken{
		id:  TokenIdForTest,
		key: key,
	})
	proxyServer.remoteHostname.Store(new("first-host"))

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))
	_, err := client.RunUntilHello(ctx)
	require.NoError(err)
	_, err = client.RunUntilLoad(ctx, 0)
	require.NoError(err)

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:        "create-publisher",
			PublisherId: "the-publisher-id",
			Sid:         "1234-abcd",
			StreamType:  sfu.StreamTypeVideo,
			PublisherSettings: &sfu.NewPublisherSettings{
				MediaTypes: sfu.MediaTypeAudio | sfu.MediaTypeVideo,
			},
		},
	}))

	var clientId string
	if message, err := client.RunUntilMessage(ctx); assert.NoError(err) {
		if err := checkMessageType(message, "command"); assert.NoError(err) {
			clientId = message.Command.Id
		}
	}
	require.NotEmpty(clientId)

	t.Cleanup(func() {
		proxyServer.remoteConnectionsLock.Lock()
		defer proxyServer.remoteConnectionsLock.Unlock()
		if conn, found := proxyServer.remoteConnections[server.URL]; found {
			assert.NoError(conn.SendBye())
			assert.NoError(conn.Close())
			delete(proxyServer.remoteConnections, server.URL)
		}
	})

	controller := &proxyRemotePublisher{
		proxy:       proxyServer,
		remoteUrl:   server.URL,
		publisherId: api.PublicSessionId(clientId),
	}
	props := &testRemotePublisherProperties{
		port:     10001,
		rtcpPort: 10002,
	}
	require.NoError(controller.StartPublishing(ctx, props))
	if publisher := mcu.publisher.Load(); assert.NotNil(publisher) {
		if remoteData := publisher.getRemoteData(); assert.NotNil(remoteData) {
			assert.Equal("first-host", remoteData.hostname)
		}
	}

	config := goconf.NewConfigFile()
	config.AddOption("app", "hostname", "second-host")
	proxyServer.reloadRemoteHostname(config)
	assert.Equal("second-host", proxyServer.getRemoteHostname())

	// Unpublishing uses the hostname the stream was published with.
	require.NoError(controller.StopPublishing(ctx, props))
	if publisher := mcu.publisher.Load(); assert.NotNil(publisher) {
		assert.Nil(publisher.getRemoteData())
	}
}

func TestProxyReloadRemoteHostnameDisabled(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	proxyServer, _, _ := newProxyServerForTest(t)

	config := goconf.NewConfigFile()
	config.AddOption("app", "hostname", "the-host")
	proxyServer.reloadRemoteHostname(config)
	assert.Empty(proxyServer.getRemoteHostname())
}

func TestProxyReloadCountry(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxy, key, server := newProxyServerForTest(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	getCountry := func() geoip.Country {
		t.Helper()
		client := NewProxyTestClient(ctx, t, server.URL)
		defer client.CloseWithBye()

		require.NoError(client.SendHello(key))
		hello, err := client.RunUntilHello(ctx)
		require.NoError(err)
		require.NotNil(hello.Hello.Server)
		return hello.Hello.Server.Country
	}

	assert.Empty(getCountry())

	config := goconf.NewConfigFile()
	config.AddOption("app", "country", "de")
	proxy.reloadCountry(config)
	assert.Equal(geoip.Country("DE"), getCountry())

	// Invalid countries keep the existing value.
	config.AddOption("app", "country", "loopback")
	proxy.reloadCountry(config)
	assert.Equal(geoip.Country("DE"), getCountry())

	config.RemoveOption("app", "country")
	proxy.reloadCountry(config)
	assert.Empty(getCountry())
}

// JanusRemoteTestMCU uses a Janus SFU but doesn't connect to the remote proxy.
type JanusRemoteTestMCU struct {
	sfu.SFU
	sfu.RemoteSfu
}

type streamsRemotePublisherController struct {
	existingRemotePublisherController
}

func (c *streamsRemotePublisherController) GetStreams(ctx context.Context) ([]sfu.PublisherStream, error) {
	return []sfu.PublisherStream{
		{
			Mid:   "0",
			Type:  "audio",
			Codec: "opus",
		},
	}, nil
}

func (m *JanusRemoteTestMCU) NewRemotePublisher(ctx context.Context, listener sfu.Listener, controller sfu.RemotePublisherController, streamType sfu.StreamType) (sfu.RemotePublisher, error) {
	return m.RemoteSfu.NewRemotePublisher(ctx, listener, &streamsRemotePublisherController{
		existingRemotePublisherController{
			publisherId: controller.PublisherId(),
		},
	}, streamType)
}

func TestProxyRemoteSubscriberRoomDestroyed(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	proxyServer, key, server := newProxyServerForTest(t)

	gateway := janustest.NewJanusGateway(t)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"add_remote_publisher": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			return &janus.SuccessMsg{
				PluginData: janus.PluginData{
					Plugin: "janus.plugin.videoroom",
					Data: api.StringMap{
						"id":        12345,
						"port":      10000,
						"rtcp_port": 10001,
					},
				},
			}, nil
		},
		"remove_remote_publisher": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			return &janus.SuccessMsg{
				PluginData: janus.PluginData{
					Plugin: "janus.plugin.videoroom",
					Data:   api.StringMap{},
				},
			}, nil
		},
	})
	mcuCtx := log.NewLoggerContext(t.Context(), logtest.NewLoggerForTest(t))
	mcu, err := sfujanus.NewJanusSFUWithGateway(mcuCtx, gateway, goconf.NewConfigFile())
	require.NoError(err)
	require.NoError(mcu.Start(mcuCtx))
	t.Cleanup(mcu.Stop)
	proxyServer.mcu = &JanusRemoteTestMCU{
		SFU:       mcu,
		RemoteSfu: mcu.(sfu.RemoteSfu),
	}
	// Unused but must be set so remote subscribing works
	proxyServer.remoteToken.Store(&remoteToken{
		id:  "token",
		key: key,
	})
	proxyServer.remoteHostname.Store(new("test-hostname"))

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client := NewProxyTestClient(ctx, t, server.URL)
	defer client.CloseWithBye()

	require.NoError(client.SendHello(key))

	if hello, err := client.RunUntilHello(ctx); assert.NoError(err) {
		assert.NotEmpty(hello.Hello.SessionId, "%+v", hello)
	}

	_, err = client.RunUntilLoad(ctx, 0)
	assert.NoError(err)

	publisherId := api.PublicSessionId("the-publisher-id")
	claims := &proxy.TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt: jwt.NewNumericDate(time.Now().Add(-maxTokenAge / 2)),
			Issuer:   TokenIdForTest,
			Subject:  string(publisherId),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tokenString, err := token.SignedString(key)
	require.NoError(err)

	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "2345",
		Type: "command",
		Command: &proxy.CommandClientMessage{
			Type:        "create-subscriber",
			StreamType:  sfu.StreamTypeVideo,
			PublisherId: publisherId,
			RemoteUrl:   "https://remote-hostname",
			RemoteToken: tokenString,
		},
	}))

	message, err := client.RunUntilMessage(ctx)
	require.NoError(err)
	require.NoError(checkMessageType(message, "command"))
	clientId := message.Command.Id
	require.NotEmpty(clientId)
	assert.True(proxyServer.HasClients())

	// The gateway sends a "destroyed" event after the subscriber has joined.
	require.NoError(client.WriteJSON(&proxy.ClientMessage{
		Id:   "3456",
		Type: "payload",
		Payload: &proxy.PayloadClientMessage{
			Type:     "requestoffer",
			ClientId: clientId,
		},
	}))

	for {
		message, err := client.RunUntilMessage(ctx)
		require.NoError(err, "no event received that the subscriber was closed")
		if message.Type == "event" && message.Event.Type == "subscriber-closed" {
			assert.Equal(clientId, message.Event.ClientId)
			break
		}
	}

	assert.Nil(proxyServer.GetClient(clientId))
	assert.False(proxyServer.HasClients())
}
