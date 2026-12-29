// SPDX-License-Identifier: AGPL-3.0-or-later

package janus

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/mock"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/janus/janus"
	janustest "github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/janus/test"
)

func newReconnectPublisher(t *testing.T, m *janusSFU) *janusPublisher {
	t.Helper()
	const id api.PublicSessionId = "publisher"
	pub, err := m.NewPublisher(t.Context(), NewTestMcuListener(id), id, "sid",
		sfu.StreamTypeVideo, sfu.NewPublisherSettings{}, &TestMcuInitiator{country: "DE"})
	require.NoError(t, err)
	return pub.(*janusPublisher)
}

// The test gateway keeps rooms and handles across session loss. Drop those
// resources while keeping the signaling clients alive, as on a Janus restart.
func dropPublisherRoom(t *testing.T, pub *janusPublisher) {
	t.Helper()
	handle := pub.handle.Load()
	_, err := handle.Request(t.Context(), api.StringMap{"request": "destroy", "room": pub.roomId})
	require.NoError(t, err)
	_, err = handle.Detach(t.Context())
	require.NoError(t, err)
}

func Test_JanusReconnectPublisher(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, _ := newMcuJanusForTesting(t)
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		defer cancel()
		pub := newReconnectPublisher(t, m)
		defer pub.Close(t.Context())

		for range 2 {
			old := pub.handle.Load()
			dropPublisherRoom(t, pub)
			m.doReconnect(ctx)
			synctest.Wait()
			got, err := m.getPublisher(ctx, pub.id, pub.streamType)
			require.NoError(t, err)
			require.Same(t, pub, got)
			current := pub.handle.Load()
			require.NotNil(t, current)
			require.NotSame(t, old, current)
			require.Equal(t, m.session.Id, pub.session)

			waiter, release := m.newPublisherConnectedWaiter(pub.id, pub.streamType)
			old.Events <- &janus.DetachedMsg{}
			synctest.Wait()
			require.Same(t, current, pub.handle.Load())
			current.Events <- &janus.WebRTCUpMsg{}
			require.NoError(t, waiter.Wait(ctx))
			release()
		}
	})
}

func Test_JanusReconnectSubscriber(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, _ := newMcuJanusForTesting(t)
		ctx := t.Context()
		pub := newReconnectPublisher(t, m)
		defer pub.Close(ctx)
		client, err := m.NewSubscriber(ctx, NewTestMcuListener("viewer"), pub.id, pub.streamType, &TestMcuInitiator{country: "DE"})
		require.NoError(t, err)
		sub := client.(*janusSubscriber)
		defer sub.Close(ctx)
		old := sub.JanusHandle()
		_, err = old.Detach(ctx)
		require.NoError(t, err)
		dropPublisherRoom(t, pub)
		m.doReconnect(ctx)
		// Advance virtual time so a failed reattachment also finishes before cleanup.
		time.Sleep(m.settings.Timeout())
		synctest.Wait()

		current := sub.JanusHandle()
		require.NotNil(t, current)
		require.NotSame(t, old, current)
		require.Equal(t, pub.roomId, sub.roomId)
		old.Events <- &janus.DetachedMsg{}
		synctest.Wait()
		require.Same(t, current, sub.JanusHandle())
		current.Events <- &janus.WebRTCUpMsg{}
		synctest.Wait()
		pub.stats.mu.Lock()
		connected := pub.stats.subscribers[sub.Id()]
		pub.stats.mu.Unlock()
		require.True(t, connected)
	})
}

func Test_JanusReconnectSubscriberClosedDuringLookup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, _ := newMcuJanusForTesting(t)
		ctx := t.Context()
		pub := newReconnectPublisher(t, m)
		client, err := m.NewSubscriber(ctx, NewTestMcuListener("viewer"), pub.id, pub.streamType, &TestMcuInitiator{country: "DE"})
		require.NoError(t, err)
		sub := client.(*janusSubscriber)
		pub.Close(ctx)

		// Hold the reconnect in getPublisher until after the subscriber leaves.
		go sub.NotifyReconnected()
		synctest.Wait()
		sub.Close(ctx)
		replacement := newReconnectPublisher(t, m)
		defer replacement.Close(ctx)
		synctest.Wait()
		if revived := sub.JanusHandle(); revived != nil {
			_, _ = revived.Detach(ctx)
			t.Fatal("a completed lookup revived a closed subscriber")
		}
	})
}

func registerConfigureHandler(gateway *janustest.JanusGateway) {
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
}

func sendPublisherOffer(t *testing.T, pub *janusPublisher) {
	t.Helper()
	offer := &api.MessageClientMessageData{
		Type:     "offer",
		RoomType: "video",
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}
	require.NoError(t, offer.CheckValid())
	published := make(chan error, 1)
	pub.SendMessage(t.Context(), nil, offer, func(err error, _ api.StringMap) {
		published <- err
	})
	require.NoError(t, <-published)
}

func Test_JanusReconnectSubscriberAlreadyJoined(t *testing.T) {
	t.Parallel()

	testcases := []struct {
		name string
		// Called before the subscriber closes its old handle.
		before func(m *janusSFU, sub *janusSubscriber)
		// Called while the subscriber waits for the publisher without a handle.
		during func(m *janusSFU, sub *janusSubscriber)
	}{
		{
			name: "MarkedBeforeClose",
			before: func(m *janusSFU, sub *janusSubscriber) {
				sub.markReconnecting()
			},
		},
		{
			name: "ReconnectWithoutHandle",
			during: func(m *janusSFU, sub *janusSubscriber) {
				m.doReconnect(context.Background())
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				m, gateway := newMcuJanusForTesting(t)
				registerConfigureHandler(gateway)
				ctx := t.Context()
				pub := newReconnectPublisher(t, m)
				client, err := m.NewSubscriber(ctx, NewTestMcuListener("viewer"), pub.id, pub.streamType, &TestMcuInitiator{country: "DE"})
				require.NoError(t, err)
				sub := client.(*janusSubscriber)
				defer sub.Close(ctx)
				old := sub.JanusHandle()
				// Block the re-join in getPublisher until a new publisher is created.
				pub.Close(ctx)

				if tc.before != nil {
					tc.before(m, sub)
				}
				joined := make(chan error, 1)
				sub.SendMessage(ctx, nil, &api.MessageClientMessageData{
					Type:     "requestoffer",
					RoomType: "video",
				}, func(err error, _ api.StringMap) {
					joined <- err
				})
				synctest.Wait()
				require.Nil(t, sub.JanusHandle())
				if tc.during != nil {
					tc.during(m, sub)
					synctest.Wait()
				}

				replacement := newReconnectPublisher(t, m)
				defer replacement.Close(ctx)
				sendPublisherOffer(t, replacement)
				require.NoError(t, <-joined)

				current := sub.JanusHandle()
				require.NotNil(t, current)
				require.NotSame(t, old, current)

				// The gateway sends a "webrtcup" event on the new handle.
				time.Sleep(time.Second)
				synctest.Wait()
				replacement.stats.mu.Lock()
				connected := replacement.stats.subscribers[sub.Id()]
				replacement.stats.mu.Unlock()
				require.True(t, connected, "event on the new handle was discarded")
			})
		})
	}
}

// closeHookStats runs a function when a subscriber closes its handle.
type closeHookStats struct {
	once sync.Once
	hook func()
}

func (s *closeHookStats) IncSubscriber(streamType sfu.StreamType) {}

func (s *closeHookStats) DecSubscriber(streamType sfu.StreamType) {
	s.once.Do(s.hook)
}

// A subscriber must not send "join" requests in a loop if it was notified while
// re-joining but the current publisher is not sending yet.
func Test_JanusSubscriberAlreadyJoinedWaitForPublisher(t *testing.T) {
	t.Parallel()

	testcases := []struct {
		name string
		// The publisher was connected before the subscriber re-joins.
		connected bool
		// The connection to Janus is reset while the subscriber re-joins.
		reconnect bool
	}{
		{
			name:      "PublisherReplaced",
			connected: true,
		},
		{
			name:      "Reconnect",
			reconnect: true,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Doesn't use "synctest" as its clock would never advance while
			// requests are sent in a loop, so the test could not fail.
			m, gateway := newMcuJanusForTesting(t)
			registerConfigureHandler(gateway)
			ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
			defer cancel()

			pub := newReconnectPublisher(t, m)
			if tc.connected {
				waiter, release := m.newPublisherConnectedWaiter(pub.id, pub.streamType)
				defer release()
				sendPublisherOffer(t, pub)
				require.NoError(t, waiter.Wait(ctx))
			}

			// The hook is called by the re-join before it looks up the publisher.
			closed := make(chan struct{})
			m.SetStats(&closeHookStats{
				hook: func() {
					defer close(closed)
					pub.Close(context.Background())
					if tc.reconnect {
						m.doReconnect(context.Background())
					}
				},
			})

			client, err := m.NewSubscriber(ctx, NewTestMcuListener("viewer"), pub.id, pub.streamType, &TestMcuInitiator{country: "DE"})
			require.NoError(t, err)
			defer client.Close(context.Background())

			joined := make(chan error, 1)
			client.SendMessage(ctx, nil, &api.MessageClientMessageData{
				Type:     "requestoffer",
				RoomType: "video",
			}, func(err error, _ api.StringMap) {
				joined <- err
			})
			<-closed

			replacement := newReconnectPublisher(t, m)
			defer replacement.Close(context.Background())

			// Expected are the initial request, the one on the new handle and one
			// retry because of the notification that was received while re-joining.
			time.Sleep(100 * time.Millisecond)
			require.LessOrEqual(t, gateway.JoinCount(), 3)

			sendPublisherOffer(t, replacement)
			require.NoError(t, <-joined)
			require.LessOrEqual(t, gateway.JoinCount(), 4)
		})
	}
}

func Test_JanusReconnectPublisherAttachError(t *testing.T) {
	t.Parallel()

	const failAlways = 1000

	// Reconnect while attaching the publisher fails the given number of times.
	reconnect := func(ctx context.Context, m *janusSFU, gateway *janustest.JanusGateway, errors int) {
		// Called after the handle of the SFU itself was attached.
		m.SetOnConnected(func() {
			gateway.SetAttachErrors(errors)
		})
		m.doReconnect(ctx)
		synctest.Wait()
	}

	t.Run("Retry", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			m, gateway := newMcuJanusForTesting(t)
			ctx := t.Context()
			pub := newReconnectPublisher(t, m)
			defer pub.Close(ctx)
			old := pub.JanusHandle()
			dropPublisherRoom(t, pub)

			reconnect(ctx, m, gateway, 2)
			lookupCtx, cancel := context.WithTimeout(ctx, m.settings.Timeout())
			defer cancel()
			got, err := m.getPublisher(lookupCtx, pub.id, pub.streamType)
			require.NoError(t, err)
			require.Same(t, pub, got)
			require.NotSame(t, old, pub.JanusHandle())
			require.False(t, pub.reconnecting.Load())
			require.False(t, pub.listener.(*TestMcuListener).closed.Load())
		})
	})

	t.Run("Close", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			m, gateway := newMcuJanusForTesting(t)
			ctx := t.Context()
			pub := newReconnectPublisher(t, m)
			defer pub.Close(ctx)
			dropPublisherRoom(t, pub)

			reconnect(ctx, m, gateway, failAlways)
			require.False(t, pub.listener.(*TestMcuListener).closed.Load())
			time.Sleep(m.settings.Timeout())
			synctest.Wait()
			require.True(t, pub.listener.(*TestMcuListener).closed.Load())
			require.Nil(t, pub.JanusHandle())
			m.mu.Lock()
			require.Empty(t, m.publishers)
			require.Empty(t, m.reattaching)
			m.mu.Unlock()

			// The session can create a new publisher.
			gateway.SetAttachErrors(0)
			replacement := newReconnectPublisher(t, m)
			defer replacement.Close(ctx)
			got, err := m.getPublisher(ctx, pub.id, pub.streamType)
			require.NoError(t, err)
			require.Same(t, replacement, got)
		})
	})

	t.Run("ReconnectWhileRetrying", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			m, gateway := newMcuJanusForTesting(t)
			ctx := t.Context()
			pub := newReconnectPublisher(t, m)
			defer pub.Close(ctx)
			dropPublisherRoom(t, pub)

			reconnect(ctx, m, gateway, failAlways)
			time.Sleep(m.settings.Timeout() / 2)
			gateway.SetAttachErrors(0)
			reconnect(ctx, m, gateway, 0)
			current := pub.JanusHandle()

			// The attempts for the previous connection must not close the publisher.
			time.Sleep(m.settings.Timeout())
			synctest.Wait()
			require.False(t, pub.listener.(*TestMcuListener).closed.Load())
			require.NotNil(t, current)
			require.Same(t, current, pub.JanusHandle())
			require.Equal(t, m.session.Id, pub.session)
		})
	})
}

func Test_JanusReconnectRemoteSubscriber(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, _ := newMcuJanusForTesting(t)
		ctx := t.Context()
		pub := newReconnectPublisher(t, m)
		defer pub.Close(ctx)

		// Only used to look up the room, the additional reference makes sure it is
		// not closed together with the subscriber.
		remote := &janusRemotePublisher{
			janusPublisher: janusPublisher{
				janusClient: janusClient{
					mcu:        m,
					roomId:     pub.roomId,
					streamType: pub.streamType,
				},
				id: pub.id,
			},
		}
		remote.addRef()

		client, err := m.NewRemoteSubscriber(ctx, NewTestMcuListener("viewer"), remote)
		require.NoError(t, err)
		sub := client.(*janusRemoteSubscriber)
		defer sub.Close(ctx)
		old := sub.JanusHandle()
		_, err = old.Detach(ctx)
		require.NoError(t, err)
		dropPublisherRoom(t, pub)

		m.doReconnect(ctx)
		synctest.Wait()
		current := sub.JanusHandle()
		require.NotNil(t, current)
		require.NotSame(t, old, current)

		// Events of the old handle are ignored, the ones of the new are processed.
		old.Events <- &janus.DetachedMsg{}
		synctest.Wait()
		require.Same(t, current, sub.JanusHandle())
		current.Events <- &janus.WebRTCUpMsg{}
		synctest.Wait()
		pub.stats.mu.Lock()
		connected := pub.stats.subscribers[sub.Id()]
		pub.stats.mu.Unlock()
		require.True(t, connected)
	})
}
