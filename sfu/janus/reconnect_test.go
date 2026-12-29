// SPDX-License-Identifier: AGPL-3.0-or-later

package janus

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/janus/janus"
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
