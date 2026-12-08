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
package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	logtest "github.com/strukturag/nextcloud-spreed-signaling/v2/log/test"
)

func makeLongSessionId(idx int) api.PublicSessionId {
	// Long session ids, so the limit is reached with a few entries.
	return api.PublicSessionId(fmt.Sprintf("%04d-%s", idx, strings.Repeat("x", 60000)))
}

func makeJoinEntries(ids ...api.PublicSessionId) []api.EventServerMessageSessionEntry {
	result := make([]api.EventServerMessageSessionEntry, 0, len(ids))
	for _, id := range ids {
		result = append(result, api.EventServerMessageSessionEntry{
			SessionId: id,
		})
	}
	return result
}

func filterLeaveForTest(s *ClientSession, ids []api.PublicSessionId, sendTime time.Time) []api.PublicSessionId {
	s.filterDuplicateLock.Lock()
	defer s.filterDuplicateLock.Unlock()
	return s.filterLeave(ids, sendTime)
}

func getTrackedSessionsSizeForTest(s *ClientSession) (int, bool) {
	s.filterDuplicateLock.Lock()
	defer s.filterDuplicateLock.Unlock()
	return s.trackedSessionsSize, s.trackedSessionsOverflow
}

func TestClientSessionTrackedSessionsLimit(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	s := &ClientSession{
		logger:   logtest.NewLoggerForTest(t),
		publicId: "the-session",
	}

	count := maxTrackedSessionsSize / getTrackedSessionSize(makeLongSessionId(0))
	ids := make([]api.PublicSessionId, 0, count+1)
	for i := range count + 1 {
		ids = append(ids, makeLongSessionId(i))
	}
	tracked := ids[:count]
	untracked := ids[count]

	// All join events are forwarded, even if they can't be tracked.
	result := s.filterDuplicateJoin(makeJoinEntries(ids...), time.Time{})
	assert.Len(result, len(ids))
	size, overflow := getTrackedSessionsSizeForTest(s)
	assert.LessOrEqual(size, maxTrackedSessionsSize)
	assert.True(overflow)

	// Duplicate join events of tracked sessions are filtered.
	assert.Empty(s.filterDuplicateJoin(makeJoinEntries(tracked[0]), time.Time{}))
	// Untracked sessions can't be filtered.
	assert.Len(s.filterDuplicateJoin(makeJoinEntries(untracked), time.Time{}), 1)

	// Flags of new sessions can't be tracked.
	flags := &api.RoomFlagsServerMessage{
		SessionId: untracked,
		Flags:     1,
	}
	assert.False(s.filterDuplicateFlags(flags))
	assert.False(s.filterDuplicateFlags(flags))

	// Leave events of untracked sessions are forwarded after an overflow.
	assert.Equal([]api.PublicSessionId{untracked}, filterLeaveForTest(s, []api.PublicSessionId{untracked}, time.Time{}))

	// Leaving releases the memory of tracked sessions.
	assert.Equal([]api.PublicSessionId{tracked[0]}, filterLeaveForTest(s, []api.PublicSessionId{tracked[0]}, time.Time{}))
	newSize, _ := getTrackedSessionsSizeForTest(s)
	assert.Equal(size-getTrackedSessionSize(tracked[0]), newSize)

	// Flags can be tracked again.
	assert.False(s.filterDuplicateFlags(flags))
	assert.True(s.filterDuplicateFlags(flags))

	// Leaving the room resets everything.
	s.onRoomSet(false, time.Time{})
	size, overflow = getTrackedSessionsSizeForTest(s)
	require.Zero(size)
	require.False(overflow)
}

func TestClientSessionTrackedSessionsPruneMembershipTimes(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	s := &ClientSession{
		logger:   logtest.NewLoggerForTest(t),
		publicId: "the-session",
	}

	// Each joined session uses memory for the membership time and the join event.
	count := maxTrackedSessionsSize / getTrackedSessionSize(makeLongSessionId(0)) / 2
	ids := make([]api.PublicSessionId, 0, count)
	for i := range count {
		ids = append(ids, makeLongSessionId(i))
	}

	oldTime := time.Now().Add(-2 * membershipTimeMaxAge)
	assert.Len(s.filterDuplicateJoin(makeJoinEntries(ids...), oldTime), count)
	// The sessions left, only the (old) membership times are tracked.
	assert.Equal(ids, filterLeaveForTest(s, ids, oldTime))
	size, overflow := getTrackedSessionsSizeForTest(s)
	assert.Positive(size)
	assert.False(overflow)

	// Fill the remaining space with new sessions, the old membership times will
	// be pruned to make room for them.
	newIds := make([]api.PublicSessionId, 0, count)
	for i := range count {
		newIds = append(newIds, makeLongSessionId(count+i))
	}
	now := time.Now()
	assert.Len(s.filterDuplicateJoin(makeJoinEntries(newIds...), now), count)
	_, overflow = getTrackedSessionsSizeForTest(s)
	assert.False(overflow)

	// All new sessions are tracked.
	assert.Empty(s.filterDuplicateJoin(makeJoinEntries(newIds...), now.Add(time.Second)))
}
