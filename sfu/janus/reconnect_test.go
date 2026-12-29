// SPDX-License-Identifier: AGPL-3.0-or-later

package janus

import (
	"context"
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
				offer := &api.MessageClientMessageData{
					Type:     "offer",
					RoomType: "video",
					Payload: api.StringMap{
						"sdp": mock.MockSdpOfferAudioAndVideo,
					},
				}
				require.NoError(t, offer.CheckValid())
				published := make(chan error, 1)
				replacement.SendMessage(ctx, nil, offer, func(err error, _ api.StringMap) {
					published <- err
				})
				require.NoError(t, <-published)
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
