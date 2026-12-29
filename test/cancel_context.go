/**
 * Standalone signaling server for the Nextcloud Spreed app.
 * Copyright (C) 2026 struktur AG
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
package test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// cancelOnCheckContext is cancelled directly after the first call to "Err" has
// checked that it is still active.
type cancelOnCheckContext struct {
	context.Context

	once   sync.Once
	cancel context.CancelFunc
}

func (c *cancelOnCheckContext) Err() error {
	err := c.Context.Err()
	if err == nil {
		c.once.Do(func() {
			c.cancel()
			// Give callbacks registered with "context.AfterFunc" time to run (or
			// to block on a lock held by the caller).
			time.Sleep(50 * time.Millisecond)
		})
	}
	return err
}

// AssertCancelledWait checks that the given function returns if the context is
// cancelled between the function checking the context and starting to wait.
func AssertCancelledWait(t *testing.T, wait func(ctx context.Context)) bool {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		wait(&cancelOnCheckContext{
			Context: ctx,
			cancel:  cancel,
		})
	}()

	select {
	case <-done:
		return true
	case <-time.After(2 * time.Second):
		return assert.Fail(t, "still waiting after the context was cancelled")
	}
}
