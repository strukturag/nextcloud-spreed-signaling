// SPDX-License-Identifier: AGPL-3.0-or-later

package janus

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu"
	signalingtest "github.com/strukturag/nextcloud-spreed-signaling/v2/test"
)

func Test_JanusPublisherWaitAcrossReconnect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mcu, _ := newMcuJanusForTesting(t)
		id := api.PublicSessionId("publisher-id")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		type result struct {
			publisher *janusPublisher
			err       error
		}
		lookup := func() <-chan result {
			ch := make(chan result, 1)
			go func() {
				p, err := mcu.getPublisher(ctx, id, sfu.StreamTypeVideo)
				ch <- result{p, err}
			}()
			synctest.Wait()
			return ch
		}

		// The first lookup is already waiting when the gateway reconnects.
		before := lookup()
		old := mcu.session
		mcu.doReconnect(ctx)
		require.NotSame(t, old, mcu.session)
		synctest.Wait()
		after := lookup()

		pub, err := mcu.NewPublisher(ctx, NewTestMcuListener(id), id, "sid",
			sfu.StreamTypeVideo, sfu.NewPublisherSettings{}, &TestMcuInitiator{country: "DE"})
		require.NoError(t, err)
		defer pub.Close(context.Background())
		synctest.Wait()

		for _, ch := range []<-chan result{after, before} {
			got := <-ch
			require.NoError(t, got.err)
			require.Same(t, pub, got.publisher)
		}
		mcu.mu.Lock()
		defer mcu.mu.Unlock()
		require.Empty(t, mcu.publisherCreated)
	})
}

func Test_JanusPublisherWaitTimeoutAcrossReconnect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mcu, _ := newMcuJanusForTesting(t)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		done := make(chan error, 1)
		go func() {
			_, err := mcu.getPublisher(ctx, "absent", sfu.StreamTypeVideo)
			done <- err
		}()
		synctest.Wait()
		mcu.doReconnect(ctx)

		// A missing publisher must still time out and release its registration.
		require.ErrorIs(t, <-done, context.DeadlineExceeded)
		mcu.mu.Lock()
		defer mcu.mu.Unlock()
		require.Empty(t, mcu.publisherCreated)
	})
}

func Test_JanusPublisherWaitRegistration(t *testing.T) {
	t.Parallel()
	mcu, _ := newMcuJanusForTesting(t)
	id := api.PublicSessionId("publisher-id")
	key := sfu.GetStreamId(id, sfu.StreamTypeVideo)

	// Model a reader that has not yet reacquired the lock after a broadcast.
	// If the publisher disappears first, it will wait on the same condition again.
	waiting := &refcountCond{ref: 1, cond: sync.NewCond(&mcu.mu)}
	mcu.mu.Lock()
	mcu.publisherCreated[key] = waiting
	mcu.mu.Unlock()

	mcu.notifyPublisherCreated(id, sfu.StreamTypeVideo, &janusPublisher{})
	mcu.mu.Lock()
	defer mcu.mu.Unlock()
	delete(mcu.publishers, key)
	require.Same(t, waiting, mcu.publisherCreated[key])
}

func Test_JanusPublisherWaitCancelled(t *testing.T) {
	t.Parallel()
	mcu, _ := newMcuJanusForTesting(t)

	// The context is cancelled after it was checked but before the lookup waits.
	signalingtest.AssertCancelledWait(t, func(ctx context.Context) {
		_, err := mcu.getPublisher(ctx, "absent", sfu.StreamTypeVideo)
		assert.ErrorIs(t, err, context.Canceled)

		mcu.mu.Lock()
		defer mcu.mu.Unlock()
		assert.Empty(t, mcu.publisherCreated)
	})
}
