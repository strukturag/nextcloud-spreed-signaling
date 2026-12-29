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
package janus

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dlintw/goconf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/geoip"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/log"
	logtest "github.com/strukturag/nextcloud-spreed-signaling/v2/log/test"
	metricstest "github.com/strukturag/nextcloud-spreed-signaling/v2/metrics/test"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/mock"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/janus/janus"
	janustest "github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/janus/test"
)

const (
	testTimeout = 10 * time.Second
)

func TestMcuJanusStats(t *testing.T) {
	t.Parallel()
	metricstest.CollectAndLint(t, janusMcuStats...)
}

func TestJanusSettingsSimulcastHold(t *testing.T) {
	t.Parallel()

	testcases := map[string]time.Duration{
		"":    defaultSimulcastHold,
		"0":   0,
		"5":   5 * time.Second,
		"-1":  defaultSimulcastHold,
		"foo": defaultSimulcastHold,
	}
	for value, expected := range testcases {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			config := goconf.NewConfigFile()
			if value != "" {
				config.AddOption("mcu", "simulcasthold", value)
			}
			logger := logtest.NewLoggerForTest(t)
			ctx := log.NewLoggerContext(t.Context(), logger)
			settings, err := newJanusSettings(ctx, config)
			require.NoError(t, err)
			assert.Equal(t, expected, settings.SimulcastHold())
		})
	}
}

func newMcuJanusForTesting(t *testing.T) (*janusSFU, *janustest.JanusGateway) {
	gateway := janustest.NewJanusGateway(t)

	config := goconf.NewConfigFile()
	if strings.Contains(t.Name(), "Filter") {
		config.AddOption("mcu", "blockedcandidates", "192.0.0.0/24, 192.168.0.0/16")
	}
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	mcu, err := NewJanusSFU(ctx, "", config)
	require.NoError(t, err)
	t.Cleanup(func() {
		mcu.Stop()
	})

	mcuJanus := mcu.(*janusSFU)
	mcuJanus.createJanusGateway = func(ctx context.Context, wsURL string, listener janus.GatewayListener) (janus.GatewayInterface, error) {
		return gateway, nil
	}
	require.NoError(t, mcu.Start(ctx))
	return mcuJanus, gateway
}

type TestMcuListener struct {
	id           api.PublicSessionId
	closed       atomic.Bool
	updatedOffer chan api.StringMap
}

func NewTestMcuListener(id api.PublicSessionId) *TestMcuListener {
	return &TestMcuListener{
		id:           id,
		updatedOffer: make(chan api.StringMap),
	}
}

func (t *TestMcuListener) PublicId() api.PublicSessionId {
	return t.id
}

func (t *TestMcuListener) OnUpdateOffer(client sfu.Client, offer api.StringMap) {
	t.updatedOffer <- offer
}

func (t *TestMcuListener) OnIceCandidate(client sfu.Client, candidate any) {

}

func (t *TestMcuListener) OnIceCompleted(client sfu.Client) {

}

func (t *TestMcuListener) SubscriberSidUpdated(subscriber sfu.Subscriber) {

}

func (t *TestMcuListener) PublisherClosed(publisher sfu.Publisher) {
	t.closed.Store(true)
}

func (t *TestMcuListener) SubscriberClosed(subscriber sfu.Subscriber) {
	t.closed.Store(true)
}

type TestMcuController struct {
	id api.PublicSessionId

	startErr atomic.Pointer[error]
}

func (c *TestMcuController) PublisherId() api.PublicSessionId {
	return c.id
}

func (c *TestMcuController) StartPublishing(ctx context.Context, publisher sfu.RemotePublisherProperties) error {
	// TODO: Check parameters?
	if err := c.startErr.Load(); err != nil {
		return *err
	}
	return nil
}

func (c *TestMcuController) StopPublishing(ctx context.Context, publisher sfu.RemotePublisherProperties) error {
	// TODO: Check parameters?
	return nil
}

func (c *TestMcuController) GetStreams(ctx context.Context) ([]sfu.PublisherStream, error) {
	streams := []sfu.PublisherStream{
		{
			Mid:    "0",
			Mindex: 0,
			Type:   "audio",
			Codec:  "opus",
		},
	}
	return streams, nil
}

type TestMcuInitiator struct {
	country geoip.Country
}

func (i *TestMcuInitiator) Country() geoip.Country {
	return i.country
}

func Test_JanusPublisherFilterOffer(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"configure": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			if assert.NotNil(jsep) {
				// The SDP received by Janus will be filtered from blocked candidates.
				if sdpValue, found := jsep["sdp"]; assert.True(found) {
					sdpText, ok := sdpValue.(string)
					if assert.True(ok) {
						assert.Equal(mock.MockSdpOfferAudioOnlyNoFilter, strings.ReplaceAll(sdpText, "\r\n", "\n"))
					}
				}
			}

			return &janus.EventMsg{
				Jsep: api.StringMap{
					"sdp": mock.MockSdpAnswerAudioOnly,
				},
			}, nil
		},
		"trickle": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			return &janus.AckMsg{}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)
	defer pub.Close(context.Background())

	// Send offer containing candidates that will be blocked / filtered.
	data := &api.MessageClientMessageData{
		Type: "offer",
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioOnly,
		},
	}
	require.NoError(data.CheckValid())

	var wg sync.WaitGroup
	wg.Add(1)
	pub.SendMessage(ctx, &api.MessageClientMessage{}, data, func(err error, m api.StringMap) {
		defer wg.Done()

		if assert.NoError(err) {
			if sdpValue, found := m["sdp"]; assert.True(found) {
				sdpText, ok := sdpValue.(string)
				if assert.True(ok) {
					assert.Equal(mock.MockSdpAnswerAudioOnly, strings.ReplaceAll(sdpText, "\r\n", "\n"))
				}
			}
		}
	})
	wg.Wait()

	data = &api.MessageClientMessageData{
		Type: "candidate",
		Payload: api.StringMap{
			"candidate": api.StringMap{
				"candidate": "candidate:1 1 UDP 1685987071 192.168.0.1 49203 typ srflx raddr 198.51.100.7 rport 51556",
			},
		},
	}
	require.NoError(data.CheckValid())
	wg.Add(1)
	pub.SendMessage(ctx, &api.MessageClientMessage{}, data, func(err error, m api.StringMap) {
		defer wg.Done()

		assert.ErrorContains(err, "filtered")
		assert.Empty(m)
	})
	wg.Wait()

	data = &api.MessageClientMessageData{
		Type: "candidate",
		Payload: api.StringMap{
			"candidate": api.StringMap{
				"candidate": "candidate:0 1 UDP 2122194687 198.51.100.7 51556 typ host",
			},
		},
	}
	require.NoError(data.CheckValid())
	wg.Add(1)
	pub.SendMessage(ctx, &api.MessageClientMessage{}, data, func(err error, m api.StringMap) {
		defer wg.Done()

		assert.NoError(err)
		assert.Empty(m)
	})
	wg.Wait()
}

func Test_JanusSubscriberFilterAnswer(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"start": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			if assert.NotNil(jsep) {
				// The SDP received by Janus will be filtered from blocked candidates.
				if sdpValue, found := jsep["sdp"]; assert.True(found) {
					sdpText, ok := sdpValue.(string)
					if assert.True(ok) {
						assert.Equal(mock.MockSdpAnswerAudioOnlyNoFilter, strings.ReplaceAll(sdpText, "\r\n", "\n"))
					}
				}
			}

			return &janus.EventMsg{
				Plugindata: janus.PluginData{
					Plugin: pluginVideoRoom,
					Data: api.StringMap{
						"room":      room.Id(),
						"started":   true,
						"videoroom": "event",
					},
				},
			}, nil
		},
		"trickle": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			return &janus.AckMsg{}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)
	defer pub.Close(context.Background())

	listener2 := &TestMcuListener{
		id: pubId,
	}

	initiator2 := &TestMcuInitiator{
		country: "DE",
	}
	sub, err := mcu.NewSubscriber(ctx, listener2, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)
	defer sub.Close(context.Background())

	// Send answer containing candidates that will be blocked / filtered.
	data := &api.MessageClientMessageData{
		Type: "answer",
		Payload: api.StringMap{
			"sdp": mock.MockSdpAnswerAudioOnly,
		},
	}
	require.NoError(data.CheckValid())

	var wg sync.WaitGroup
	wg.Add(1)
	sub.SendMessage(ctx, &api.MessageClientMessage{}, data, func(err error, m api.StringMap) {
		defer wg.Done()

		if assert.NoError(err) {
			assert.Empty(m)
		}
	})
	wg.Wait()

	data = &api.MessageClientMessageData{
		Type: "candidate",
		Payload: api.StringMap{
			"candidate": api.StringMap{
				"candidate": "candidate:1 1 UDP 1685987071 192.168.0.1 49203 typ srflx raddr 198.51.100.7 rport 51556",
			},
		},
	}
	require.NoError(data.CheckValid())
	wg.Add(1)
	sub.SendMessage(ctx, &api.MessageClientMessage{}, data, func(err error, m api.StringMap) {
		defer wg.Done()

		assert.ErrorContains(err, "filtered")
		assert.Empty(m)
	})
	wg.Wait()

	data = &api.MessageClientMessageData{
		Type: "candidate",
		Payload: api.StringMap{
			"candidate": api.StringMap{
				"candidate": "candidate:0 1 UDP 2122194687 198.51.100.7 51556 typ host",
			},
		},
	}
	require.NoError(data.CheckValid())
	wg.Add(1)
	sub.SendMessage(ctx, &api.MessageClientMessage{}, data, func(err error, m api.StringMap) {
		defer wg.Done()

		assert.NoError(err)
		assert.Empty(m)
	})
	wg.Wait()
}

func Test_JanusPublisherGetStreamsAudioOnly(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"configure": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			if assert.NotNil(jsep) {
				if sdpValue, found := jsep["sdp"]; assert.True(found) {
					sdpText, ok := sdpValue.(string)
					if assert.True(ok) {
						assert.Equal(mock.MockSdpOfferAudioOnly, strings.ReplaceAll(sdpText, "\r\n", "\n"))
					}
				}
			}

			return &janus.EventMsg{
				Jsep: api.StringMap{
					"sdp": mock.MockSdpAnswerAudioOnly,
				},
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)
	defer pub.Close(context.Background())

	data := &api.MessageClientMessageData{
		Type: "offer",
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioOnly,
		},
	}
	require.NoError(data.CheckValid())

	done := make(chan struct{})
	pub.SendMessage(ctx, &api.MessageClientMessage{}, data, func(err error, m api.StringMap) {
		defer close(done)

		if assert.NoError(err) {
			if sdpValue, found := m["sdp"]; assert.True(found) {
				sdpText, ok := sdpValue.(string)
				if assert.True(ok) {
					assert.Equal(mock.MockSdpAnswerAudioOnly, strings.ReplaceAll(sdpText, "\r\n", "\n"))
				}
			}
		}
	})
	<-done

	if sb, ok := pub.(*janusPublisher); assert.True(ok, "expected publisher with streams support, got %T", pub) {
		if streams, err := sb.GetStreams(ctx); assert.NoError(err) {
			if assert.Len(streams, 1) {
				stream := streams[0]
				assert.Equal("audio", stream.Type)
				assert.Equal("audio", stream.Mid)
				assert.Equal(0, stream.Mindex)
				assert.False(stream.Disabled)
				assert.Equal("opus", stream.Codec)
				assert.False(stream.Stereo)
				assert.False(stream.Fec)
				assert.False(stream.Dtx)
			}
		}
	}
}

func Test_JanusPublisherGetStreamsAudioVideo(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"configure": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			if assert.NotNil(jsep) {
				_, found := jsep["sdp"]
				assert.True(found)
			}

			return &janus.EventMsg{
				Jsep: api.StringMap{
					"sdp": mock.MockSdpAnswerAudioAndVideo,
				},
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)
	defer pub.Close(context.Background())

	data := &api.MessageClientMessageData{
		Type: "offer",
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}
	require.NoError(data.CheckValid())

	// Defer sending of offer / answer so "GetStreams" will wait.
	go func() {
		done := make(chan struct{})
		pub.SendMessage(ctx, &api.MessageClientMessage{}, data, func(err error, m api.StringMap) {
			defer close(done)

			if assert.NoError(err) {
				if sdpValue, found := m["sdp"]; assert.True(found) {
					sdpText, ok := sdpValue.(string)
					if assert.True(ok) {
						assert.Equal(mock.MockSdpAnswerAudioAndVideo, strings.ReplaceAll(sdpText, "\r\n", "\n"))
					}
				}
			}
		})
		<-done
	}()

	if sb, ok := pub.(*janusPublisher); assert.True(ok, "expected publisher with streams support, got %T", pub) {
		if streams, err := sb.GetStreams(ctx); assert.NoError(err) {
			if assert.Len(streams, 2) {
				stream := streams[0]
				assert.Equal("audio", stream.Type)
				assert.Equal("audio", stream.Mid)
				assert.Equal(0, stream.Mindex)
				assert.False(stream.Disabled)
				assert.Equal("opus", stream.Codec)
				assert.False(stream.Stereo)
				assert.False(stream.Fec)
				assert.False(stream.Dtx)

				stream = streams[1]
				assert.Equal("video", stream.Type)
				assert.Equal("video", stream.Mid)
				assert.Equal(1, stream.Mindex)
				assert.False(stream.Disabled)
				assert.Equal("H264", stream.Codec)
				assert.Equal("4d0028", stream.ProfileH264)
			}
		}
	}
}

type mockBandwidthStats struct {
	incoming uint64
	outgoing uint64
}

func (s *mockBandwidthStats) SetBandwidth(incoming uint64, outgoing uint64) {
	s.incoming = incoming
	s.outgoing = outgoing
}

func Test_JanusPublisherSubscriber(t *testing.T) {
	t.Parallel()

	stats := &mockBandwidthStats{}
	require := require.New(t)
	assert := assert.New(t)

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	// Bandwidth for unknown handles is ignored.
	mcu.UpdateBandwidth(1234, "video", api.BandwidthFromBytes(100), api.BandwidthFromBytes(200))
	mcu.updateBandwidthStats(stats)
	assert.EqualValues(0, stats.incoming)
	assert.EqualValues(0, stats.outgoing)

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)
	defer pub.Close(context.Background())

	janusPub, ok := pub.(*janusPublisher)
	require.True(ok)

	assert.Nil(mcu.Bandwidth())
	assert.Nil(janusPub.Bandwidth())
	mcu.UpdateBandwidth(janusPub.Handle(), "video", api.BandwidthFromBytes(1000), api.BandwidthFromBytes(2000))
	if bw := janusPub.Bandwidth(); assert.NotNil(bw) {
		assert.Equal(api.BandwidthFromBytes(1000), bw.Sent)
		assert.Equal(api.BandwidthFromBytes(2000), bw.Received)
	}
	if bw := mcu.Bandwidth(); assert.NotNil(bw) {
		assert.Equal(api.BandwidthFromBytes(1000), bw.Sent)
		assert.Equal(api.BandwidthFromBytes(2000), bw.Received)
	}
	mcu.updateBandwidthStats(stats)
	assert.EqualValues(2000, stats.incoming)
	assert.EqualValues(1000, stats.outgoing)

	listener2 := &TestMcuListener{
		id: pubId,
	}

	initiator2 := &TestMcuInitiator{
		country: "DE",
	}
	sub, err := mcu.NewSubscriber(ctx, listener2, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)
	defer sub.Close(context.Background())

	janusSub, ok := sub.(*janusSubscriber)
	require.True(ok)

	assert.Nil(janusSub.Bandwidth())
	mcu.UpdateBandwidth(janusSub.Handle(), "video", api.BandwidthFromBytes(3000), api.BandwidthFromBytes(4000))
	if bw := janusSub.Bandwidth(); assert.NotNil(bw) {
		assert.Equal(api.BandwidthFromBytes(3000), bw.Sent)
		assert.Equal(api.BandwidthFromBytes(4000), bw.Received)
	}
	if bw := mcu.Bandwidth(); assert.NotNil(bw) {
		assert.Equal(api.BandwidthFromBytes(4000), bw.Sent)
		assert.Equal(api.BandwidthFromBytes(6000), bw.Received)
	}
	assert.EqualValues(2000, stats.incoming)
	assert.EqualValues(1000, stats.outgoing)
	mcu.updateBandwidthStats(stats)
	assert.EqualValues(6000, stats.incoming)
	assert.EqualValues(4000, stats.outgoing)
}

func Test_JanusSubscriberPublisher(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	ready := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)
		time.Sleep(100 * time.Millisecond)
		pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
		if !assert.NoError(err) {
			return
		}

		defer func() {
			<-ready
			pub.Close(context.Background())
		}()
	}()

	listener2 := &TestMcuListener{
		id: pubId,
	}

	initiator2 := &TestMcuInitiator{
		country: "DE",
	}
	sub, err := mcu.NewSubscriber(ctx, listener2, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)
	defer sub.Close(context.Background())
	close(ready)
	<-done
}

func Test_JanusPublisherSubscriberRace(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var originalOffer atomic.Value

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"configure": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			if assert.NotNil(jsep) {
				if sdp, found := jsep["sdp"]; assert.True(found) {
					originalOffer.Store(strings.ReplaceAll(sdp.(string), "\r\n", "\n"))
				}
			}

			return &janus.EventMsg{
				Jsep: api.StringMap{
					"sdp": mock.MockSdpAnswerAudioAndVideo,
				},
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)
	defer pub.Close(context.Background())

	listener2 := &TestMcuListener{
		id: pubId,
	}

	initiator2 := &TestMcuInitiator{
		country: "DE",
	}
	sub, err := mcu.NewSubscriber(ctx, listener2, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)
	defer sub.Close(context.Background())

	data := &api.MessageClientMessageData{
		Type: "offer",
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}
	if !assert.NoError(data.CheckValid()) {
		return
	}

	waiter, release := mcu.newPublisherConnectedWaiter(pubId, sfu.StreamTypeVideo)

	done := make(chan struct{})
	pub.SendMessage(ctx, &api.MessageClientMessage{}, data, func(err error, m api.StringMap) {
		defer func() {
			done <- struct{}{}
		}()

		if assert.NoError(err) {
			if sdpValue, found := m["sdp"]; assert.True(found) {
				sdpText, ok := sdpValue.(string)
				if assert.True(ok) {
					assert.Equal(mock.MockSdpAnswerAudioAndVideo, strings.ReplaceAll(sdpText, "\r\n", "\n"))
				}
			}
		}
	})
	<-done

	assert.NoError(waiter.Wait(ctx))
	release()

	data = &api.MessageClientMessageData{
		Type: "requestoffer",
	}
	require.NoError(data.CheckValid())

	sub.SendMessage(ctx, &api.MessageClientMessage{}, data, func(err error, m api.StringMap) {
		defer func() {
			done <- struct{}{}
		}()

		if assert.NoError(err) {
			if sdpValue, found := m["sdp"]; assert.True(found) {
				sdpText, ok := sdpValue.(string)
				if assert.True(ok) {
					if sdp := originalOffer.Load(); assert.NotNil(sdp) {
						assert.Equal(sdp.(string), strings.ReplaceAll(sdpText, "\r\n", "\n"))
					}
				}
			}
		}
	})
	<-done
}

func Test_JanusSubscriberRequestOffer(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var originalOffer atomic.Value

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"configure": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			if assert.NotNil(jsep) {
				if sdp, found := jsep["sdp"]; assert.True(found) {
					originalOffer.Store(strings.ReplaceAll(sdp.(string), "\r\n", "\n"))
				}
			}

			return &janus.EventMsg{
				Jsep: api.StringMap{
					"sdp": mock.MockSdpAnswerAudioAndVideo,
				},
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)
	defer pub.Close(context.Background())

	listener2 := &TestMcuListener{
		id: pubId,
	}

	initiator2 := &TestMcuInitiator{
		country: "DE",
	}
	sub, err := mcu.NewSubscriber(ctx, listener2, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)
	defer sub.Close(context.Background())

	pubDone := make(chan struct{})
	go func() {
		defer close(pubDone)

		data := &api.MessageClientMessageData{
			Type: "offer",
			Payload: api.StringMap{
				"sdp": mock.MockSdpOfferAudioAndVideo,
			},
		}
		if !assert.NoError(data.CheckValid()) {
			return
		}

		done := make(chan struct{})
		pub.SendMessage(ctx, &api.MessageClientMessage{}, data, func(err error, m api.StringMap) {
			defer close(done)

			if assert.NoError(err) {
				if sdpValue, found := m["sdp"]; assert.True(found) {
					sdpText, ok := sdpValue.(string)
					if assert.True(ok) {
						assert.Equal(mock.MockSdpAnswerAudioAndVideo, strings.ReplaceAll(sdpText, "\r\n", "\n"))
					}
				}
			}
		})
		<-done
	}()

	data := &api.MessageClientMessageData{
		Type: "requestoffer",
	}
	require.NoError(data.CheckValid())

	done := make(chan struct{})
	sub.SendMessage(ctx, &api.MessageClientMessage{}, data, func(err error, m api.StringMap) {
		defer close(done)

		if assert.NoError(err) {
			if sdpValue, found := m["sdp"]; assert.True(found) {
				sdpText, ok := sdpValue.(string)
				if assert.True(ok) {
					if sdp := originalOffer.Load(); assert.NotNil(sdp) {
						assert.Equal(sdp.(string), strings.ReplaceAll(sdpText, "\r\n", "\n"))
					}
				}
			}
		}
	})
	<-done
	// Also wait for the publisher request to finish, otherwise its
	// transaction could still be active when the test gateway is checked.
	<-pubDone
}

func Test_JanusSubscriberClosedDoesntBlock(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	mcu, _ := newMcuJanusForTesting(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)
	defer pub.Close(context.Background())

	listener2 := &TestMcuListener{
		id: pubId,
	}

	initiator2 := &TestMcuInitiator{
		country: "DE",
	}
	sub, err := mcu.NewSubscriber(ctx, listener2, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)

	// The event loop of the subscriber is stopped, so requests are no longer
	// processed.
	sub.Close(context.Background())

	data := &api.MessageClientMessageData{
		Type: "requestoffer",
	}
	require.NoError(data.CheckValid())

	const extra = 10
	errs := make(chan error, maxDeferredRequests+extra)
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for range maxDeferredRequests + extra {
			sub.SendMessage(ctx, &api.MessageClientMessage{}, data, func(err error, m api.StringMap) {
				errs <- err
			})
		}
	}()

	select {
	case <-sent:
	case <-ctx.Done():
		require.Fail("sending messages to closed subscriber blocked")
	}

	// The event loop might not have noticed the close yet and could process some
	// of the requests (which fail as the subscriber is no longer connected). This
	// frees space in the queue for the same number of additional requests, so
	// the total number of callbacks is the same.
	for range extra {
		select {
		case err := <-errs:
			assert.True(errors.Is(err, ErrTooManyPendingRequests) || errors.Is(err, sfu.ErrNotConnected), "unexpected error %v", err)
		case <-ctx.Done():
			require.Fail("callback was not called for rejected message")
		}
	}
}

func newSimulcastHoldHandlers(assert *assert.Assertions, configured chan<- int) map[string]janustest.JanusHandler {
	return map[string]janustest.JanusHandler{
		"configure": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			if jsep != nil {
				return &janus.EventMsg{
					Jsep: api.StringMap{
						"sdp": mock.MockSdpAnswerAudioAndVideo,
					},
				}, nil
			}

			if substream, ok := body["substream"].(float64); assert.True(ok, "no substream in %+v", body) {
				configured <- int(substream)
			}
			return &janus.EventMsg{
				Plugindata: janus.PluginData{
					Plugin: pluginVideoRoom,
					Data: api.StringMap{
						"videoroom":  "event",
						"configured": "ok",
					},
				},
			}, nil
		},
		"start": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			return &janus.EventMsg{
				Plugindata: janus.PluginData{
					Plugin: pluginVideoRoom,
					Data: api.StringMap{
						"room":      room.Id(),
						"started":   true,
						"videoroom": "event",
					},
				},
			}, nil
		},
	}
}

func sendSubscriberMessage(ctx context.Context, t *testing.T, sub sfu.Subscriber, msg *api.MessageClientMessage, data *api.MessageClientMessageData) {
	require.NoError(t, data.CheckValid())

	done := make(chan struct{})
	sub.SendMessage(ctx, msg, data, func(err error, m api.StringMap) {
		defer close(done)
		assert.NoError(t, err)
	})
	<-done
}

func runSimulcastHoldTest(ctx context.Context, t *testing.T, mcu *janusSFU, sub sfu.Subscriber, subscriber *janusSubscriber, configured <-chan int) {
	assert := assert.New(t)

	handle := subscriber.JanusHandle()
	pushEvent := func(data api.StringMap) {
		data["videoroom"] = "event"
		handle.Events <- &janus.EventMsg{
			Plugindata: janus.PluginData{
				Plugin: pluginVideoRoom,
				Data:   data,
			},
		}
	}
	pushSubstream := func(substream int) {
		pushEvent(api.StringMap{
			"substream": float64(substream),
		})
	}
	nextConfigure := func() int {
		select {
		case substream := <-configured:
			return substream
		case <-ctx.Done():
			require.Fail(t, "no configure received")
			return -1
		}
	}
	releaseHold := func() {
		subscriber.deferred <- func() {
			subscriber.releaseSubstreamHold(subscriber.holdGeneration)
		}
	}
	assertNoPendingConfigure := func() {
		processed := make(chan struct{})
		subscriber.deferred <- func() {
			close(processed)
		}
		<-processed
		select {
		case substream := <-configured:
			assert.Fail("unexpected configure", "substream %d", substream)
		default:
		}
	}
	selectSubstream := func(substream int) {
		sendSubscriberMessage(ctx, t, sub, &api.MessageClientMessage{}, &api.MessageClientMessageData{
			Type: "selectStream",
			Payload: api.StringMap{
				"substream": substream,
			},
		})
	}

	// The first configure would be 0 if the ramp-up was treated as a fallback.
	pushSubstream(0)
	pushSubstream(1)
	pushSubstream(2)
	pushSubstream(1)
	assert.Equal(1, nextConfigure())

	pushSubstream(1)
	pushSubstream(0)
	assert.Equal(0, nextConfigure())
	releaseHold()
	assert.Equal(2, nextConfigure())
	assertNoPendingConfigure()

	mcu.settings.simulcastHold.Store(int64(10 * time.Millisecond))
	pushSubstream(2)
	pushSubstream(1)
	assert.Equal(1, nextConfigure())
	assert.Equal(2, nextConfigure())

	mcu.settings.simulcastHold.Store(int64(time.Hour))
	pushSubstream(2)
	pushEvent(api.StringMap{
		"temporal": float64(1),
	})
	pushEvent(api.StringMap{
		"substream": "foo",
	})
	pushSubstream(1)
	assert.Equal(1, nextConfigure())
	pushSubstream(2)
	pushSubstream(1)
	assertNoPendingConfigure()

	selectSubstream(1)
	assert.Equal(1, nextConfigure())
	releaseHold()
	assertNoPendingConfigure()

	selectSubstream(1)
	assert.Equal(1, nextConfigure())
	pushSubstream(2)
	pushSubstream(1)
	assertNoPendingConfigure()

	pushSubstream(0)
	assert.Equal(0, nextConfigure())
	releaseHold()
	assert.Equal(1, nextConfigure())
	assertNoPendingConfigure()
}

func Test_JanusSubscriberSimulcastHold(t *testing.T) {
	t.Parallel()
	require := require.New(t)

	configured := make(chan int, 8)
	mcu, gateway := newMcuJanusForTesting(t)
	mcu.settings.simulcastHold.Store(int64(time.Hour))
	gateway.RegisterHandlers(newSimulcastHoldHandlers(assert.New(t), configured))

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)
	defer pub.Close(context.Background())

	data := &api.MessageClientMessageData{
		Type: "offer",
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}
	require.NoError(data.CheckValid())

	done := make(chan struct{})
	pub.SendMessage(ctx, &api.MessageClientMessage{}, data, func(err error, m api.StringMap) {
		defer close(done)
		assert.NoError(t, err)
	})
	<-done

	listener2 := &TestMcuListener{
		id: pubId,
	}

	initiator2 := &TestMcuInitiator{
		country: "DE",
	}
	sub, err := mcu.NewSubscriber(ctx, listener2, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)
	defer sub.Close(context.Background())

	sendSubscriberMessage(ctx, t, sub, &api.MessageClientMessage{}, &api.MessageClientMessageData{
		Type: "requestoffer",
	})
	sendSubscriberMessage(ctx, t, sub, &api.MessageClientMessage{}, &api.MessageClientMessageData{
		Type: "answer",
		Payload: api.StringMap{
			"sdp": mock.MockSdpAnswerAudioAndVideo,
		},
	})

	runSimulcastHoldTest(ctx, t, mcu, sub, sub.(*janusSubscriber), configured)
}

func Test_JanusRemoteSubscriberSimulcastHold(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	configured := make(chan int, 8)
	mcu, gateway := newMcuJanusForTesting(t)
	mcu.settings.simulcastHold.Store(int64(time.Hour))
	handlers := newRemotePublisherHandlers(assert)
	maps.Copy(handlers, newSimulcastHoldHandlers(assert, configured))
	gateway.RegisterHandlers(handlers)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	listener1 := &TestMcuListener{
		id: "publisher-id",
	}

	controller := &TestMcuController{
		id: listener1.id,
	}

	pub, err := mcu.NewRemotePublisher(ctx, listener1, controller, sfu.StreamTypeVideo)
	require.NoError(err)
	defer pub.Close(context.Background())

	listener2 := &TestMcuListener{
		id: "subscriber-id",
	}

	sub, err := mcu.NewRemoteSubscriber(ctx, listener2, pub)
	require.NoError(err)
	defer sub.Close(context.Background())

	msg := &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: listener1.id,
		},
	}
	sendSubscriberMessage(ctx, t, sub, msg, &api.MessageClientMessageData{
		Type:     "requestoffer",
		RoomType: "video",
	})
	sendSubscriberMessage(ctx, t, sub, msg, &api.MessageClientMessageData{
		Type:     "answer",
		RoomType: "video",
		Payload: api.StringMap{
			"sdp": mock.MockSdpAnswerAudioOnly,
		},
	})

	runSimulcastHoldTest(ctx, t, mcu, sub, &sub.(*janusRemoteSubscriber).janusSubscriber, configured)
}

func Test_JanusRemotePublisher(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	var added atomic.Int32
	var removed atomic.Int32

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"add_remote_publisher": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			assert.Nil(jsep)
			if streams := body["streams"].([]any); assert.Len(streams, 1) {
				if stream, ok := api.ConvertStringMap(streams[0]); assert.True(ok, "not a string map: %+v", streams[0]) {
					assert.Equal("0", stream["mid"])
					assert.EqualValues(0, stream["mindex"])
					assert.Equal("audio", stream["type"])
					assert.Equal("opus", stream["codec"])
				}
			}
			added.Add(1)
			return &janus.SuccessMsg{
				PluginData: janus.PluginData{
					Plugin: pluginVideoRoom,
					Data: api.StringMap{
						"id":        12345,
						"port":      10000,
						"rtcp_port": 10001,
					},
				},
			}, nil
		},
		"remove_remote_publisher": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			assert.Nil(jsep)
			removed.Add(1)
			return &janus.SuccessMsg{
				PluginData: janus.PluginData{
					Plugin: pluginVideoRoom,
					Data:   api.StringMap{},
				},
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	listener1 := &TestMcuListener{
		id: "publisher-id",
	}

	controller := &TestMcuController{
		id: listener1.id,
	}

	pub, err := mcu.NewRemotePublisher(ctx, listener1, controller, sfu.StreamTypeVideo)
	require.NoError(err)
	defer pub.Close(context.Background())

	assert.EqualValues(1, added.Load())
	assert.EqualValues(0, removed.Load())

	listener2 := &TestMcuListener{
		id: "subscriber-id",
	}

	sub, err := mcu.NewRemoteSubscriber(ctx, listener2, pub)
	require.NoError(err)
	defer sub.Close(context.Background())

	pub.Close(context.Background())

	assert.EqualValues(1, added.Load())
	// The publisher is ref-counted, and still referenced by the subscriber.
	assert.EqualValues(0, removed.Load())

	sub.Close(context.Background())

	assert.EqualValues(1, added.Load())
	assert.EqualValues(1, removed.Load())
}

func Test_JanusRemotePublisherStartFailed(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	var added atomic.Int32
	var removed atomic.Int32

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"add_remote_publisher": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			added.Add(1)
			return &janus.SuccessMsg{
				PluginData: janus.PluginData{
					Plugin: pluginVideoRoom,
					Data: api.StringMap{
						"id":        12345,
						"port":      10000,
						"rtcp_port": 10001,
					},
				},
			}, nil
		},
		"remove_remote_publisher": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			removed.Add(1)
			return &janus.SuccessMsg{
				PluginData: janus.PluginData{
					Plugin: pluginVideoRoom,
					Data:   api.StringMap{},
				},
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	listener := &TestMcuListener{
		id: "publisher-id",
	}

	controller := &TestMcuController{
		id: listener.id,
	}
	startErr := errors.New("start failed")
	controller.startErr.Store(&startErr)

	_, err := mcu.NewRemotePublisher(ctx, listener, controller, sfu.StreamTypeVideo)
	assert.ErrorIs(err, startErr)

	// The failed publisher is removed from Janus.
	assert.Eventually(func() bool {
		return removed.Load() == 1
	}, testTimeout, time.Millisecond)

	// Retrying for the same stream must work.
	controller.startErr.Store(nil)
	pub, err := mcu.NewRemotePublisher(ctx, listener, controller, sfu.StreamTypeVideo)
	require.NoError(err)

	assert.EqualValues(2, added.Load())
	pub.Close(context.Background())
	assert.EqualValues(2, removed.Load())
}

type BlockingTestMcuController struct {
	TestMcuController

	entered chan struct{}
	release chan error
}

func (c *BlockingTestMcuController) GetStreams(ctx context.Context) ([]sfu.PublisherStream, error) {
	close(c.entered)
	select {
	case err := <-c.release:
		if err != nil {
			return nil, err
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return c.TestMcuController.GetStreams(ctx)
}

func Test_JanusRemotePublisherNotBlocking(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"add_remote_publisher": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			return &janus.SuccessMsg{
				PluginData: janus.PluginData{
					Plugin: pluginVideoRoom,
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
					Plugin: pluginVideoRoom,
					Data:   api.StringMap{},
				},
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	listener1 := &TestMcuListener{
		id: "publisher-id",
	}
	blocking := &BlockingTestMcuController{
		TestMcuController: TestMcuController{
			id: listener1.id,
		},
		entered: make(chan struct{}),
		release: make(chan error, 1),
	}

	blockedErr := make(chan error, 1)
	go func() {
		_, err := mcu.NewRemotePublisher(ctx, listener1, blocking, sfu.StreamTypeVideo)
		blockedErr <- err
	}()

	select {
	case <-blocking.entered:
	case <-ctx.Done():
		require.Fail("remote streams were not requested")
	}

	// Remote publishers of other streams can be created while the remote
	// streams of the first publisher are requested.
	listener2 := &TestMcuListener{
		id: "other-publisher-id",
	}
	controller2 := &TestMcuController{
		id: listener2.id,
	}
	pub2, err := mcu.NewRemotePublisher(ctx, listener2, controller2, sfu.StreamTypeVideo)
	require.NoError(err)
	defer pub2.Close(context.Background())

	// Requests for the same stream wait for the pending request and retry with
	// their own controller if it fails.
	controller3 := &TestMcuController{
		id: listener1.id,
	}
	pub3Ch := make(chan sfu.RemotePublisher, 1)
	go func() {
		pub, err := mcu.NewRemotePublisher(ctx, listener1, controller3, sfu.StreamTypeVideo)
		assert.NoError(err)
		pub3Ch <- pub
	}()

	streamsErr := errors.New("remote not reachable")
	blocking.release <- streamsErr
	select {
	case err := <-blockedErr:
		assert.ErrorIs(err, streamsErr)
	case <-ctx.Done():
		require.Fail("blocked request did not finish")
	}

	select {
	case pub3 := <-pub3Ch:
		if assert.NotNil(pub3) {
			pub3.Close(context.Background())
		}
	case <-ctx.Done():
		require.Fail("waiting request did not finish")
	}
}

func Test_JanusPublisherDuplicate(t *testing.T) {
	t.Parallel()
	require := require.New(t)

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener := &TestMcuListener{
		id: pubId,
	}
	initiator := &TestMcuInitiator{
		country: "DE",
	}

	// Multiple publishers for the same stream can exist temporarily, e.g. if
	// created concurrently or while the previous publisher is being closed.
	pub1, err := mcu.NewPublisher(ctx, listener, pubId, "sid1", sfu.StreamTypeVideo, sfu.NewPublisherSettings{}, initiator)
	require.NoError(err)
	defer pub1.Close(context.Background())

	pub2, err := mcu.NewPublisher(ctx, listener, pubId, "sid2", sfu.StreamTypeVideo, sfu.NewPublisherSettings{}, initiator)
	require.NoError(err)

	// Closing the previous publisher must not remove the new one.
	pub1.Close(context.Background())
	found, err := mcu.getPublisher(ctx, pubId, sfu.StreamTypeVideo)
	require.NoError(err)
	require.Same(pub2, found)

	pub2.Close(context.Background())
}

type mockJanusStats struct {
	called atomic.Bool

	mu sync.Mutex
	// +checklocks:mu
	value map[sfu.StreamType]int
}

func (s *mockJanusStats) Value(streamType sfu.StreamType) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.value[streamType]
}

func (s *mockJanusStats) IncSubscriber(streamType sfu.StreamType) {
	s.called.Store(true)

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.value == nil {
		s.value = make(map[sfu.StreamType]int)
	}
	s.value[streamType]++
}

func (s *mockJanusStats) DecSubscriber(streamType sfu.StreamType) {
	s.called.Store(true)

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.value == nil {
		s.value = make(map[sfu.StreamType]int)
	}
	s.value[streamType]--
}

func Test_SubscriberNoSuchRoom(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	stats := &mockJanusStats{}

	t.Cleanup(func() {
		if !t.Failed() {
			assert.True(stats.called.Load(), "stats were not called")
			assert.Equal(0, stats.Value("video"))
		}
	})

	mcu, gateway := newMcuJanusForTesting(t)
	mcu.SetStats(stats)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"configure": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			return &janus.EventMsg{
				Jsep: api.StringMap{
					"type": "answer",
					"sdp":  mock.MockSdpAnswerAudioAndVideo,
				},
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)

	defer pub.Close(context.Background())

	msgData := &api.MessageClientMessageData{
		Type:     "offer",
		RoomType: "video",
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}
	require.NoError(msgData.CheckValid())
	payload, err := json.Marshal(msgData)
	require.NoError(err)
	msg := &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: pubId,
		},
		Data: payload,
	}

	ch := make(chan struct{})
	pub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		assert.NoError(err)
		assert.Equal(mock.MockSdpAnswerAudioAndVideo, sm["sdp"])
	})
	<-ch

	listener2 := &TestMcuListener{
		id: pubId,
	}
	initiator2 := &TestMcuInitiator{
		country: "DE",
	}

	sub, err := mcu.NewSubscriber(ctx, listener2, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)

	defer sub.Close(context.Background())

	msgData = &api.MessageClientMessageData{
		Type:     "requestoffer",
		RoomType: "video",
	}
	require.NoError(msgData.CheckValid())
	payload, err = json.Marshal(msgData)
	require.NoError(err)
	msg = &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: pubId,
		},
		Data: payload,
	}

	sub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		assert.ErrorContains(err, "not created yet for")
		assert.Empty(sm)
	})
	<-ch

	assert.True(listener2.closed.Load())

	listener3 := &TestMcuListener{
		id: pubId,
	}

	sub, err = mcu.NewSubscriber(ctx, listener3, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)

	defer sub.Close(context.Background())

	sub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		assert.NoError(err)
		assert.Equal(mock.MockSdpOfferAudioAndVideo, sm["sdp"])
	})
	<-ch

	assert.False(listener3.closed.Load())
}

func test_JanusSubscriberAlreadyJoined(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	stats := &mockJanusStats{}

	t.Cleanup(func() {
		if !t.Failed() {
			assert.True(stats.called.Load(), "stats were not called")
			assert.Equal(0, stats.Value("video"))
		}
	})

	mcu, gateway := newMcuJanusForTesting(t)
	mcu.SetStats(stats)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"configure": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			return &janus.EventMsg{
				Jsep: api.StringMap{
					"type": "answer",
					"sdp":  mock.MockSdpAnswerAudioAndVideo,
				},
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)

	defer pub.Close(context.Background())

	msgData := &api.MessageClientMessageData{
		Type:     "offer",
		RoomType: "video",
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}
	require.NoError(msgData.CheckValid())
	payload, err := json.Marshal(msgData)
	require.NoError(err)
	msg := &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: pubId,
		},
		Data: payload,
	}

	ch := make(chan struct{})
	pub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		assert.NoError(err)
		assert.Equal(mock.MockSdpAnswerAudioAndVideo, sm["sdp"])
	})
	<-ch

	listener2 := &TestMcuListener{
		id: pubId,
	}
	initiator2 := &TestMcuInitiator{
		country: "DE",
	}

	sub, err := mcu.NewSubscriber(ctx, listener2, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)

	defer sub.Close(context.Background())

	msgData = &api.MessageClientMessageData{
		Type:     "requestoffer",
		RoomType: "video",
	}
	require.NoError(msgData.CheckValid())
	payload, err = json.Marshal(msgData)
	require.NoError(err)
	msg = &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: pubId,
		},
		Data: payload,
	}

	sub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		if strings.Contains(t.Name(), "AttachError") {
			assert.ErrorContains(err, "already connected as subscriber for")
			assert.Empty(sm)
		} else {
			assert.NoError(err)
			assert.Equal(mock.MockSdpOfferAudioAndVideo, sm["sdp"])
		}
	})
	<-ch

	if strings.Contains(t.Name(), "AttachError") {
		assert.True(listener2.closed.Load())

		listener3 := &TestMcuListener{
			id: pubId,
		}

		sub, err := mcu.NewSubscriber(ctx, listener3, pubId, sfu.StreamTypeVideo, initiator2)
		require.NoError(err)

		defer sub.Close(context.Background())

		sub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
			defer func() {
				ch <- struct{}{}
			}()

			assert.NoError(err)
			assert.Equal(mock.MockSdpOfferAudioAndVideo, sm["sdp"])
		})
		<-ch
	}
}

func Test_SubscriberAlreadyJoined(t *testing.T) {
	t.Parallel()
	test_JanusSubscriberAlreadyJoined(t)
}

func Test_SubscriberAlreadyJoinedAttachError(t *testing.T) {
	t.Parallel()
	test_JanusSubscriberAlreadyJoined(t)
}

type trickleOrderListener struct {
	*TestMcuListener

	mu sync.Mutex
	// +checklocks:mu
	events []string
}

func (l *trickleOrderListener) OnIceCandidate(client sfu.Client, candidate any) {
	l.record("candidate")
}

func (l *trickleOrderListener) record(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *trickleOrderListener) recorded() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// Janus in full-trickle mode may emit the local candidate of a re-joined
// subscriber handle before the offer. The client must receive the offer first,
// as for a subscriber that joins for the first time.
func Test_SubscriberAlreadyJoinedTrickleOrder(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"configure": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			return &janus.EventMsg{
				Jsep: api.StringMap{
					"type": "answer",
					"sdp":  mock.MockSdpAnswerAudioAndVideo,
				},
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	pubListener := &TestMcuListener{
		id: pubId,
	}
	initiator := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, pubListener, pubId, "sid", sfu.StreamTypeVideo, sfu.NewPublisherSettings{}, initiator)
	require.NoError(err)

	defer pub.Close(context.Background())

	msgData := &api.MessageClientMessageData{
		Type:     "offer",
		RoomType: "video",
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}
	require.NoError(msgData.CheckValid())
	payload, err := json.Marshal(msgData)
	require.NoError(err)
	msg := &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: pubId,
		},
		Data: payload,
	}

	ch := make(chan struct{})
	pub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		assert.NoError(err)
		assert.Equal(mock.MockSdpAnswerAudioAndVideo, sm["sdp"])
	})
	<-ch

	subListener := &trickleOrderListener{
		TestMcuListener: &TestMcuListener{
			id: pubId,
		},
	}

	sub, err := mcu.NewSubscriber(ctx, subListener, pubId, sfu.StreamTypeVideo, initiator)
	require.NoError(err)

	defer sub.Close(context.Background())

	msgData = &api.MessageClientMessageData{
		Type:     "requestoffer",
		RoomType: "video",
	}
	require.NoError(msgData.CheckValid())
	payload, err = json.Marshal(msgData)
	require.NoError(err)
	msg = &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: pubId,
		},
		Data: payload,
	}

	sub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		if assert.NoError(err) {
			assert.Equal(mock.MockSdpOfferAudioAndVideo, sm["sdp"])
			subListener.record("offer")
		}
	})
	<-ch

	assert.Eventually(func() bool {
		return len(subListener.recorded()) >= 2
	}, time.Second, 10*time.Millisecond)
	assert.Equal([]string{"offer", "candidate"}, subListener.recorded())
}

func Test_SubscriberTimeout(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	stats := &mockJanusStats{}

	t.Cleanup(func() {
		if !t.Failed() {
			assert.True(stats.called.Load(), "stats were not called")
			assert.Equal(0, stats.Value("video"))
		}
	})

	mcu, gateway := newMcuJanusForTesting(t)
	mcu.SetStats(stats)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"configure": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			return &janus.EventMsg{
				Jsep: api.StringMap{
					"type": "answer",
					"sdp":  mock.MockSdpAnswerAudioAndVideo,
				},
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)

	defer pub.Close(context.Background())

	msgData := &api.MessageClientMessageData{
		Type:     "offer",
		RoomType: "video",
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}
	require.NoError(msgData.CheckValid())
	payload, err := json.Marshal(msgData)
	require.NoError(err)
	msg := &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: pubId,
		},
		Data: payload,
	}

	ch := make(chan struct{})
	pub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		assert.NoError(err)
		assert.Equal(mock.MockSdpAnswerAudioAndVideo, sm["sdp"])
	})
	<-ch

	oldTimeout := mcu.Settings().Timeout()
	mcu.Settings().SetTimeout(100 * time.Millisecond)

	listener2 := &TestMcuListener{
		id: pubId,
	}
	initiator2 := &TestMcuInitiator{
		country: "DE",
	}

	sub, err := mcu.NewSubscriber(ctx, listener2, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)

	defer sub.Close(context.Background())

	msgData = &api.MessageClientMessageData{
		Type:     "requestoffer",
		RoomType: "video",
	}
	require.NoError(msgData.CheckValid())
	payload, err = json.Marshal(msgData)
	require.NoError(err)
	msg = &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: pubId,
		},
		Data: payload,
	}

	sub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		assert.ErrorIs(err, context.DeadlineExceeded)
		assert.Empty(sm)
	})
	<-ch

	assert.True(listener2.closed.Load())

	mcu.Settings().SetTimeout(oldTimeout)

	listener3 := &TestMcuListener{
		id: pubId,
	}

	sub, err = mcu.NewSubscriber(ctx, listener3, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)

	defer sub.Close(context.Background())

	sub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		assert.NoError(err)
		assert.Equal(mock.MockSdpOfferAudioAndVideo, sm["sdp"])
	})
	<-ch
}

func Test_SubscriberCloseEmptyStreams(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	stats := &mockJanusStats{}

	t.Cleanup(func() {
		if !t.Failed() {
			assert.True(stats.called.Load(), "stats were not called")
			assert.Equal(0, stats.Value("video"))
		}
	})

	mcu, gateway := newMcuJanusForTesting(t)
	mcu.SetStats(stats)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"configure": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			return &janus.EventMsg{
				Jsep: api.StringMap{
					"type": "answer",
					"sdp":  mock.MockSdpAnswerAudioAndVideo,
				},
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)

	defer pub.Close(context.Background())

	msgData := &api.MessageClientMessageData{
		Type:     "offer",
		RoomType: "video",
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}
	require.NoError(msgData.CheckValid())
	payload, err := json.Marshal(msgData)
	require.NoError(err)
	msg := &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: pubId,
		},
		Data: payload,
	}

	ch := make(chan struct{})
	pub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		assert.NoError(err)
		assert.Equal(mock.MockSdpAnswerAudioAndVideo, sm["sdp"])
	})
	<-ch

	listener2 := &TestMcuListener{
		id: pubId,
	}
	initiator2 := &TestMcuInitiator{
		country: "DE",
	}

	sub, err := mcu.NewSubscriber(ctx, listener2, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)

	defer sub.Close(context.Background())

	msgData = &api.MessageClientMessageData{
		Type:     "requestoffer",
		RoomType: "video",
	}
	require.NoError(msgData.CheckValid())
	payload, err = json.Marshal(msgData)
	require.NoError(err)
	msg = &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: pubId,
		},
		Data: payload,
	}

	sub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		assert.NoError(err)
		assert.Equal(mock.MockSdpOfferAudioAndVideo, sm["sdp"])
	})
	<-ch

	subscriber, ok := sub.(*janusSubscriber)
	require.True(ok)
	handle := subscriber.JanusHandle()
	require.NotNil(handle)

	for ctx.Err() == nil {
		if handle = subscriber.JanusHandle(); handle == nil && listener2.closed.Load() {
			break
		}

		time.Sleep(time.Millisecond)
	}

	assert.Nil(handle, "subscriber should have been closed")
	assert.True(listener2.closed.Load())
}

func Test_SubscriberRoomDestroyed(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	stats := &mockJanusStats{}

	t.Cleanup(func() {
		if !t.Failed() {
			assert.True(stats.called.Load(), "stats were not called")
			assert.Equal(0, stats.Value("video"))
		}
	})

	mcu, gateway := newMcuJanusForTesting(t)
	mcu.SetStats(stats)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"configure": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			return &janus.EventMsg{
				Jsep: api.StringMap{
					"type": "answer",
					"sdp":  mock.MockSdpAnswerAudioAndVideo,
				},
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)

	defer pub.Close(context.Background())

	msgData := &api.MessageClientMessageData{
		Type:     "offer",
		RoomType: "video",
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}
	require.NoError(msgData.CheckValid())
	payload, err := json.Marshal(msgData)
	require.NoError(err)
	msg := &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: pubId,
		},
		Data: payload,
	}

	ch := make(chan struct{})
	pub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		assert.NoError(err)
		assert.Equal(mock.MockSdpAnswerAudioAndVideo, sm["sdp"])
	})
	<-ch

	listener2 := &TestMcuListener{
		id: pubId,
	}
	initiator2 := &TestMcuInitiator{
		country: "DE",
	}

	sub, err := mcu.NewSubscriber(ctx, listener2, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)

	defer sub.Close(context.Background())

	msgData = &api.MessageClientMessageData{
		Type:     "requestoffer",
		RoomType: "video",
	}
	require.NoError(msgData.CheckValid())
	payload, err = json.Marshal(msgData)
	require.NoError(err)
	msg = &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: pubId,
		},
		Data: payload,
	}

	sub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		assert.NoError(err)
		assert.Equal(mock.MockSdpOfferAudioAndVideo, sm["sdp"])
	})
	<-ch

	subscriber, ok := sub.(*janusSubscriber)
	require.True(ok)
	handle := subscriber.JanusHandle()
	require.NotNil(handle)

	for ctx.Err() == nil {
		if handle = subscriber.JanusHandle(); handle == nil && listener2.closed.Load() {
			break
		}

		time.Sleep(time.Millisecond)
	}

	assert.Nil(handle, "subscriber should have been closed")
	assert.True(listener2.closed.Load())
}

func Test_SubscriberUpdateOffer(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	stats := &mockJanusStats{}

	t.Cleanup(func() {
		if !t.Failed() {
			assert.True(stats.called.Load(), "stats were not called")
			assert.Equal(0, stats.Value("video"))
		}
	})

	mcu, gateway := newMcuJanusForTesting(t)
	mcu.SetStats(stats)
	gateway.RegisterHandlers(map[string]janustest.JanusHandler{
		"configure": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			return &janus.EventMsg{
				Jsep: api.StringMap{
					"type": "answer",
					"sdp":  mock.MockSdpAnswerAudioAndVideo,
				},
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	pubId := api.PublicSessionId("publisher-id")
	listener1 := &TestMcuListener{
		id: pubId,
	}

	settings1 := sfu.NewPublisherSettings{}
	initiator1 := &TestMcuInitiator{
		country: "DE",
	}

	pub, err := mcu.NewPublisher(ctx, listener1, pubId, "sid", sfu.StreamTypeVideo, settings1, initiator1)
	require.NoError(err)

	defer pub.Close(context.Background())

	msgData := &api.MessageClientMessageData{
		Type:     "offer",
		RoomType: "video",
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}
	require.NoError(msgData.CheckValid())
	payload, err := json.Marshal(msgData)
	require.NoError(err)
	msg := &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: pubId,
		},
		Data: payload,
	}

	ch := make(chan struct{})
	pub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		assert.NoError(err)
		assert.Equal(mock.MockSdpAnswerAudioAndVideo, sm["sdp"])
	})
	<-ch

	listener2 := NewTestMcuListener(pubId)
	initiator2 := &TestMcuInitiator{
		country: "DE",
	}

	sub, err := mcu.NewSubscriber(ctx, listener2, pubId, sfu.StreamTypeVideo, initiator2)
	require.NoError(err)

	defer sub.Close(context.Background())

	msgData = &api.MessageClientMessageData{
		Type:     "requestoffer",
		RoomType: "video",
	}
	require.NoError(msgData.CheckValid())
	payload, err = json.Marshal(msgData)
	require.NoError(err)
	msg = &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: pubId,
		},
		Data: payload,
	}

	sub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer func() {
			ch <- struct{}{}
		}()

		assert.NoError(err)
		assert.Equal(mock.MockSdpOfferAudioAndVideo, sm["sdp"])
	})
	<-ch

	// Test MCU will trigger an updated offer.
	select {
	case offer := <-listener2.updatedOffer:
		assert.Equal(mock.MockSdpOfferAudioOnly, offer["sdp"])
	case <-ctx.Done():
		assert.NoError(ctx.Err())
	}
}

func newRemotePublisherHandlers(assert *assert.Assertions) map[string]janustest.JanusHandler {
	return map[string]janustest.JanusHandler{
		"add_remote_publisher": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			return &janus.SuccessMsg{
				PluginData: janus.PluginData{
					Plugin: pluginVideoRoom,
					Data: api.StringMap{
						"id":        12345,
						"port":      10000,
						"rtcp_port": 10001,
					},
				},
			}, nil
		},
		"remove_remote_publisher": func(room *janustest.JanusRoom, body, jsep api.StringMap) (any, *janus.ErrorMsg) {
			assert.EqualValues(1, room.Id())
			return &janus.SuccessMsg{
				PluginData: janus.PluginData{
					Plugin: pluginVideoRoom,
					Data:   api.StringMap{},
				},
			}, nil
		},
	}
}

// A remote subscriber that receives JANUS_VIDEOROOM_ERROR_ALREADY_JOINED on
// joining must attach its new handle from the remote publisher instead of
// blocking in "getPublisher" (remote publishers only exist in
// "remotePublishers") until the timeout closes the subscriber.
func Test_JanusRemoteSubscriberAlreadyJoined(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	stats := &mockJanusStats{}

	t.Cleanup(func() {
		if !t.Failed() {
			assert.True(stats.called.Load(), "stats were not called")
			assert.Equal(0, stats.Value("video"))
		}
	})

	mcu, gateway := newMcuJanusForTesting(t)
	mcu.SetStats(stats)
	gateway.RegisterHandlers(newRemotePublisherHandlers(assert))

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	listener1 := &TestMcuListener{
		id: "publisher-id",
	}

	controller := &TestMcuController{
		id: listener1.id,
	}

	pub, err := mcu.NewRemotePublisher(ctx, listener1, controller, sfu.StreamTypeVideo)
	require.NoError(err)
	defer pub.Close(context.Background())

	listener2 := &TestMcuListener{
		id: "subscriber-id",
	}

	sub, err := mcu.NewRemoteSubscriber(ctx, listener2, pub)
	require.NoError(err)
	defer sub.Close(context.Background())

	// Without the fix, the re-join after ALREADY_JOINED blocks in
	// "getPublisher" until this timeout and the subscriber is closed.
	oldTimeout := mcu.Settings().Timeout()
	defer mcu.Settings().SetTimeout(oldTimeout)
	mcu.Settings().SetTimeout(500 * time.Millisecond)

	msgData := &api.MessageClientMessageData{
		Type:     "requestoffer",
		RoomType: "video",
	}
	require.NoError(msgData.CheckValid())
	payload, err := json.Marshal(msgData)
	require.NoError(err)
	msg := &api.MessageClientMessage{
		Recipient: api.MessageClientMessageRecipient{
			Type:      "session",
			SessionId: listener1.id,
		},
		Data: payload,
	}

	// The mock gateway returns ALREADY_JOINED for the first subscriber
	// "join" (test name contains "AlreadyJoined"), exercising the
	// re-attach path of the remote subscriber.
	ch := make(chan struct{})
	sub.SendMessage(ctx, msg, msgData, func(err error, sm api.StringMap) {
		defer close(ch)

		assert.NoError(err)
		assert.Equal(mock.MockSdpOfferAudioOnly, sm["sdp"])
	})
	<-ch

	assert.False(listener2.closed.Load())
}

// A reconnect of a remote subscriber must attach its new handle from the
// remote publisher instead of blocking in "getPublisher" until the timeout.
func Test_JanusRemoteSubscriberReconnect(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(newRemotePublisherHandlers(assert))

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	listener1 := &TestMcuListener{
		id: "publisher-id",
	}

	controller := &TestMcuController{
		id: listener1.id,
	}

	pub, err := mcu.NewRemotePublisher(ctx, listener1, controller, sfu.StreamTypeVideo)
	require.NoError(err)
	defer pub.Close(context.Background())

	listener2 := &TestMcuListener{
		id: "subscriber-id",
	}

	sub, err := mcu.NewRemoteSubscriber(ctx, listener2, pub)
	require.NoError(err)
	defer sub.Close(context.Background())

	subscriber, ok := sub.(*janusRemoteSubscriber)
	require.True(ok)

	// Without the fix, reconnecting blocks in "getPublisher" until this
	// timeout and then closes the subscriber.
	oldTimeout := mcu.Settings().Timeout()
	defer mcu.Settings().SetTimeout(oldTimeout)
	mcu.Settings().SetTimeout(500 * time.Millisecond)

	oldHandle := subscriber.Handle()
	subscriber.NotifyReconnected()

	assert.NotEqual(oldHandle, subscriber.Handle())
	assert.False(listener2.closed.Load())
}

type subscriberClosedListener struct {
	*TestMcuListener

	closedCh chan sfu.Subscriber
}

func (l *subscriberClosedListener) SubscriberClosed(subscriber sfu.Subscriber) {
	l.closedCh <- subscriber
}

// The listener must be notified with the subscriber it knows and the remote
// publisher must be released if a remote subscriber is closed by the SFU.
func testRemoteSubscriberClosed(t *testing.T, trigger func(ctx context.Context, sub *janusRemoteSubscriber)) {
	require := require.New(t)
	assert := assert.New(t)

	mcu, gateway := newMcuJanusForTesting(t)
	gateway.RegisterHandlers(newRemotePublisherHandlers(assert))

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	pubListener := NewTestMcuListener("publisher-id")
	controller := &TestMcuController{
		id: pubListener.id,
	}
	pub, err := mcu.NewRemotePublisher(ctx, pubListener, controller, sfu.StreamTypeVideo)
	require.NoError(err)

	listener := &subscriberClosedListener{
		TestMcuListener: NewTestMcuListener("subscriber-id"),
		closedCh:        make(chan sfu.Subscriber, 10),
	}
	sub, err := mcu.NewRemoteSubscriber(ctx, listener, pub)
	require.NoError(err)
	// The remote publisher is only used by the subscriber.
	pub.Close(ctx)

	subscriber, ok := sub.(*janusRemoteSubscriber)
	require.True(ok)
	trigger(ctx, subscriber)

	select {
	case closed := <-listener.closedCh:
		assert.Same(sub, closed)
	case <-ctx.Done():
		require.NoError(ctx.Err())
	}

	released := assert.Eventually(func() bool {
		mcu.mu.Lock()
		defer mcu.mu.Unlock()
		return len(mcu.remotePublishers) == 0
	}, time.Second, time.Millisecond, "remote publisher was not released")
	if !released {
		sub.Close(ctx)
	}
	// The lock is held until the remote publisher is closed completely.
	remote := pub.(*janusRemotePublisher)
	remote.mu.Lock()
	assert.Nil(remote.JanusHandle())
	remote.mu.Unlock()
	if released {
		assert.Empty(listener.closedCh, "listener was notified multiple times")
	}
}

func requestOfferWithError(ctx context.Context, t *testing.T, sub sfu.Subscriber) {
	ch := make(chan error, 1)
	sub.SendMessage(ctx, nil, &api.MessageClientMessageData{
		Type:     "requestoffer",
		RoomType: "video",
	}, func(err error, _ api.StringMap) {
		ch <- err
	})
	assert.Error(t, <-ch)
}

func Test_JanusRemoteSubscriberClosedHangup(t *testing.T) {
	t.Parallel()
	testRemoteSubscriberClosed(t, func(ctx context.Context, sub *janusRemoteSubscriber) {
		sub.JanusHandle().Events <- &janus.HangupMsg{
			Reason: "test",
		}
	})
}

func Test_JanusRemoteSubscriberClosedNoSuchRoom(t *testing.T) {
	t.Parallel()
	testRemoteSubscriberClosed(t, func(ctx context.Context, sub *janusRemoteSubscriber) {
		requestOfferWithError(ctx, t, sub)
	})
}

func Test_JanusRemoteSubscriberClosedAlreadyJoinedAttachError(t *testing.T) {
	t.Parallel()
	testRemoteSubscriberClosed(t, func(ctx context.Context, sub *janusRemoteSubscriber) {
		requestOfferWithError(ctx, t, sub)
	})
}
