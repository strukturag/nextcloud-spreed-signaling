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
package talk

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/log"
	logtest "github.com/strukturag/nextcloud-spreed-signaling/v2/log/test"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/pool"
)

const (
	testTimeout = 10 * time.Second
)

func NewCapabilitiesForTestWithCallback(t *testing.T, callback func(*CapabilitiesResponse, http.ResponseWriter) error) (*url.URL, *Capabilities) {
	require := require.New(t)
	assert := assert.New(t)
	pool, err := pool.NewHttpClientPool(1, false)
	require.NoError(err)
	capabilities, err := NewCapabilities("0.0", pool)
	require.NoError(err)

	r := mux.NewRouter()
	server := httptest.NewServer(r)
	t.Cleanup(func() {
		server.Close()
	})

	u, err := url.Parse(server.URL)
	require.NoError(err)

	handleCapabilitiesFunc := func(w http.ResponseWriter, r *http.Request) {
		features := []string{
			"foo",
			"bar",
		}
		if strings.Contains(t.Name(), "V3Api") {
			features = append(features, "signaling-v3")
		}
		signaling := api.StringMap{
			"foo": "bar",
			"baz": 42,
		}
		config := api.StringMap{
			"signaling": signaling,
		}
		spreedCapa, err := json.Marshal(api.StringMap{
			"features": features,
			"config":   config,
		})
		assert.NoError(err)
		emptyArray := []byte("[]")
		response := &CapabilitiesResponse{
			Version: CapabilitiesVersion{
				Major: 20,
			},
			Capabilities: map[string]json.RawMessage{
				"anotherApp": emptyArray,
				"spreed":     spreedCapa,
			},
		}

		data, err := json.Marshal(response)
		assert.NoError(err, "Could not marshal %+v", response)

		var ocs OcsResponse
		ocs.Ocs = &OcsBody{
			Meta: OcsMeta{
				Status:     "ok",
				StatusCode: http.StatusOK,
				Message:    http.StatusText(http.StatusOK),
			},
			Data: data,
		}
		data, err = json.Marshal(ocs)
		assert.NoError(err)

		var cc []string
		if !strings.Contains(t.Name(), "NoCache") {
			if strings.Contains(t.Name(), "ShortCache") {
				cc = append(cc, "max-age=1")
			} else {
				cc = append(cc, "max-age=60")
			}
		}
		if strings.Contains(t.Name(), "MustRevalidate") && !strings.Contains(t.Name(), "NoMustRevalidate") {
			cc = append(cc, "must-revalidate")
		}
		if len(cc) > 0 {
			w.Header().Add("Cache-Control", strings.Join(cc, ", "))
		}
		if strings.Contains(t.Name(), "ETag") {
			h := sha256.New()
			h.Write(data) // nolint
			etag := fmt.Sprintf("\"%s\"", base64.StdEncoding.EncodeToString(h.Sum(nil)))
			w.Header().Add("ETag", etag)
			if inm := r.Header.Get("If-None-Match"); inm == etag {
				if callback != nil {
					if err := callback(response, w); err != nil {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
				}

				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		w.Header().Add("Content-Type", "application/json")
		if callback != nil {
			if err := callback(response, w); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}

		w.WriteHeader(http.StatusOK)
		w.Write(data) // nolint
	}
	r.HandleFunc("/ocs/v2.php/cloud/capabilities", handleCapabilitiesFunc)

	return u, capabilities
}

func NewCapabilitiesForTest(t *testing.T) (*url.URL, *Capabilities) {
	return NewCapabilitiesForTestWithCallback(t, nil)
}

func SetCapabilitiesGetNow(t *testing.T, capabilities *Capabilities, f func() time.Time) {
	capabilities.mu.Lock()
	defer capabilities.mu.Unlock()

	old := capabilities.getNow

	t.Cleanup(func() {
		capabilities.mu.Lock()
		defer capabilities.mu.Unlock()

		capabilities.getNow = old
	})

	capabilities.getNow = f
}

func TestCapabilities(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	url, capabilities := NewCapabilitiesForTest(t)

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	assert.True(capabilities.HasCapabilityFeature(ctx, url, "foo"))
	assert.False(capabilities.HasCapabilityFeature(ctx, url, "lala"))

	expectedString := "bar"
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.True(cached)
	}
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "baz"); assert.False(found, "should not have found value for \"baz\", got %s", value) {
		assert.True(cached)
	}
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "invalid"); assert.False(found, "should not have found value for \"invalid\", got %s", value) {
		assert.True(cached)
	}
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "invalid", "foo"); assert.False(found, "should not have found value for \"baz\", got %s", value) {
		assert.True(cached)
	}

	expectedInt := 42
	if value, cached, found := capabilities.GetIntegerConfig(ctx, url, "signaling", "baz"); assert.True(found) {
		assert.Equal(expectedInt, value)
		assert.True(cached)
	}
	if value, cached, found := capabilities.GetIntegerConfig(ctx, url, "signaling", "foo"); assert.False(found, "should not have found value for \"foo\", got %d", value) {
		assert.True(cached)
	}
	if value, cached, found := capabilities.GetIntegerConfig(ctx, url, "signaling", "invalid"); assert.False(found, "should not have found value for \"invalid\", got %d", value) {
		assert.True(cached)
	}
	if value, cached, found := capabilities.GetIntegerConfig(ctx, url, "invalid", "baz"); assert.False(found, "should not have found value for \"baz\", got %d", value) {
		assert.True(cached)
	}
}

func TestInvalidateCapabilities(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	var called atomic.Uint32
	url, capabilities := NewCapabilitiesForTestWithCallback(t, func(cr *CapabilitiesResponse, w http.ResponseWriter) error {
		called.Add(1)
		return nil
	})

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	expectedString := "bar"
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.False(cached)
	}

	value := called.Load()
	assert.EqualValues(1, value)

	// Invalidating will cause the capabilities to be reloaded.
	capabilities.InvalidateCapabilities(url)

	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.False(cached)
	}

	value = called.Load()
	assert.EqualValues(2, value)

	// Invalidating is throttled to about once per minute.
	capabilities.InvalidateCapabilities(url)

	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.True(cached)
	}

	value = called.Load()
	assert.EqualValues(2, value)

	// At a later time, invalidating can be done again.
	SetCapabilitiesGetNow(t, capabilities, func() time.Time {
		return time.Now().Add(2 * time.Minute)
	})

	capabilities.InvalidateCapabilities(url)

	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.False(cached)
	}

	value = called.Load()
	assert.EqualValues(3, value)
}

func TestCapabilitiesNoCache(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	var called atomic.Uint32
	url, capabilities := NewCapabilitiesForTestWithCallback(t, func(cr *CapabilitiesResponse, w http.ResponseWriter) error {
		called.Add(1)
		return nil
	})

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	expectedString := "bar"
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.False(cached)
	}

	value := called.Load()
	assert.EqualValues(1, value)

	// Capabilities are cached for some time if no "Cache-Control" header is set.
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.True(cached)
	}

	value = called.Load()
	assert.EqualValues(1, value)

	SetCapabilitiesGetNow(t, capabilities, func() time.Time {
		return time.Now().Add(minCapabilitiesCacheDuration)
	})

	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.False(cached)
	}

	value = called.Load()
	assert.EqualValues(2, value)
}

func TestCapabilitiesShortCache(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	var called atomic.Uint32
	url, capabilities := NewCapabilitiesForTestWithCallback(t, func(cr *CapabilitiesResponse, w http.ResponseWriter) error {
		called.Add(1)
		return nil
	})

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	expectedString := "bar"
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.False(cached)
	}

	value := called.Load()
	assert.EqualValues(1, value)

	// Capabilities are cached for some time if no "Cache-Control" header is set.
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.True(cached)
	}

	value = called.Load()
	assert.EqualValues(1, value)

	// The capabilities are cached for a minimum duration.
	SetCapabilitiesGetNow(t, capabilities, func() time.Time {
		return time.Now().Add(minCapabilitiesCacheDuration / 2)
	})

	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.True(cached)
	}

	SetCapabilitiesGetNow(t, capabilities, func() time.Time {
		return time.Now().Add(minCapabilitiesCacheDuration)
	})

	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.False(cached)
	}

	value = called.Load()
	assert.EqualValues(2, value)
}

func TestCapabilitiesNoCacheETag(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	var called atomic.Uint32
	url, capabilities := NewCapabilitiesForTestWithCallback(t, func(cr *CapabilitiesResponse, w http.ResponseWriter) error {
		ct := w.Header().Get("Content-Type")
		switch called.Add(1) {
		case 1:
			assert.NotEmpty(ct, "expected content-type on first request")
		case 2:
			assert.Empty(ct, "expected no content-type on second request")
		}
		return nil
	})

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	expectedString := "bar"
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.False(cached)
	}

	value := called.Load()
	assert.EqualValues(1, value)

	SetCapabilitiesGetNow(t, capabilities, func() time.Time {
		return time.Now().Add(minCapabilitiesCacheDuration)
	})

	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.True(cached)
	}

	value = called.Load()
	assert.EqualValues(2, value)
}

func TestCapabilitiesCacheNoMustRevalidate(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	var called atomic.Uint32
	url, capabilities := NewCapabilitiesForTestWithCallback(t, func(cr *CapabilitiesResponse, w http.ResponseWriter) error {
		if called.Add(1) == 2 {
			return errors.New("trigger error")
		}

		return nil
	})

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	expectedString := "bar"
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.False(cached)
	}

	value := called.Load()
	assert.EqualValues(1, value)

	SetCapabilitiesGetNow(t, capabilities, func() time.Time {
		return time.Now().Add(time.Minute)
	})

	// Expired capabilities can still be used even in case of update errors if
	// "must-revalidate" is not set.
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.True(cached)
	}

	value = called.Load()
	assert.EqualValues(2, value)
}

func TestCapabilitiesNoCacheNoMustRevalidate(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	var called atomic.Uint32
	url, capabilities := NewCapabilitiesForTestWithCallback(t, func(cr *CapabilitiesResponse, w http.ResponseWriter) error {
		if called.Add(1) == 2 {
			return errors.New("trigger error")
		}

		return nil
	})

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	expectedString := "bar"
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.False(cached)
	}

	value := called.Load()
	assert.EqualValues(1, value)

	SetCapabilitiesGetNow(t, capabilities, func() time.Time {
		return time.Now().Add(minCapabilitiesCacheDuration)
	})

	// Expired capabilities can still be used even in case of update errors if
	// "must-revalidate" is not set.
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.True(cached)
	}

	value = called.Load()
	assert.EqualValues(2, value)
}

func TestCapabilitiesNoCacheMustRevalidate(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	var called atomic.Uint32
	url, capabilities := NewCapabilitiesForTestWithCallback(t, func(cr *CapabilitiesResponse, w http.ResponseWriter) error {
		if called.Add(1) == 2 {
			return errors.New("trigger error")
		}

		return nil
	})

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	expectedString := "bar"
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.False(cached)
	}

	value := called.Load()
	assert.EqualValues(1, value)

	SetCapabilitiesGetNow(t, capabilities, func() time.Time {
		return time.Now().Add(minCapabilitiesCacheDuration)
	})

	// Capabilities will be cleared if "must-revalidate" is set and an error
	// occurs while fetching the updated data.
	capaValue, _, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo")
	assert.False(found, "should not have found value for \"foo\", got %s", capaValue)

	value = called.Load()
	assert.EqualValues(2, value)
}

func TestConcurrentExpired(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	var called atomic.Uint32
	url, capabilities := NewCapabilitiesForTestWithCallback(t, func(cr *CapabilitiesResponse, w http.ResponseWriter) error {
		called.Add(1)
		return nil
	})

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	expectedString := "bar"
	if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
		assert.Equal(expectedString, value)
		assert.False(cached)
	}

	count := 100
	start := make(chan struct{})
	var numCached atomic.Uint32
	var numFetched atomic.Uint32
	var finished sync.WaitGroup
	for range count {
		finished.Go(func() {
			<-start
			if value, cached, found := capabilities.GetStringConfig(ctx, url, "signaling", "foo"); assert.True(found) {
				assert.Equal(expectedString, value)
				if cached {
					numCached.Add(1)
				} else {
					numFetched.Add(1)
				}
			}
		})
	}

	SetCapabilitiesGetNow(t, capabilities, func() time.Time {
		return time.Now().Add(minCapabilitiesCacheDuration)
	})

	close(start)
	finished.Wait()

	assert.EqualValues(2, called.Load())
	assert.EqualValues(count, numFetched.Load()+numCached.Load())
	assert.EqualValues(1, numFetched.Load())
	assert.EqualValues(count-1, numCached.Load())
}

func TestCapabilitiesBaseUrl(t *testing.T) {
	t.Parallel()
	testcases := []struct {
		url      string
		expected string
	}{
		{"https://domain.invalid", "https://domain.invalid/"},
		{"https://domain.invalid/", "https://domain.invalid/"},
		{"https://Domain.Invalid:443/", "https://domain.invalid/"},
		{"https://domain.invalid:8443/", "https://domain.invalid:8443/"},
		{"https://user:pass@domain.invalid/?foo=bar#baz", "https://domain.invalid/"},
		{"https://domain.invalid/nextcloud", "https://domain.invalid/nextcloud/"},
		{"https://domain.invalid/nextcloud/", "https://domain.invalid/nextcloud/"},
		{"https://domain.invalid/nextcloud/?foo=bar", "https://domain.invalid/nextcloud/"},
		{"https://domain.invalid/nextcloud/../other/", "https://domain.invalid/other/"},
		{"https://domain.invalid/../../", "https://domain.invalid/"},
		{"https://domain.invalid/ocs/v2.php", "https://domain.invalid/"},
		{"https://domain.invalid/ocs/v2.php/apps/spreed/api/v3/signaling/backend", "https://domain.invalid/"},
		{"https://domain.invalid/nextcloud/ocs/v2.php/apps/spreed/api/v3/signaling/backend", "https://domain.invalid/nextcloud/"},
		{"https://domain.invalid/nextcloud/ocs/v2.php.foo/", "https://domain.invalid/nextcloud/ocs/v2.php.foo/"},
	}

	for _, tc := range testcases {
		u, err := url.Parse(tc.url)
		require.NoError(t, err, "invalid url %s", tc.url)
		assert.Equal(t, tc.expected, getBaseUrl(u).String(), "failed for %s", tc.url)
	}
}

func TestCapabilitiesSameInstance(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	require := require.New(t)
	var called atomic.Uint32
	u, capabilities := NewCapabilitiesForTestWithCallback(t, func(cr *CapabilitiesResponse, w http.ResponseWriter) error {
		called.Add(1)
		return nil
	})

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	urls := []string{
		u.String(),
		u.String() + "/",
		u.String() + "/?foo=bar",
		u.String() + "/foo/../",
		u.String() + "/ocs/v2.php/apps/spreed/api/v3/signaling/backend",
		u.String() + "/ocs/v2.php/apps/spreed/api/v3/signaling/backend?foo=bar",
	}
	for _, s := range urls {
		parsed, err := url.Parse(s)
		require.NoError(err)
		assert.True(capabilities.HasCapabilityFeature(ctx, parsed, "foo"), "failed for %s", s)
	}

	assert.EqualValues(1, called.Load())

	capabilities.mu.RLock()
	defer capabilities.mu.RUnlock()
	assert.Len(capabilities.entries, 1)
}

func TestCapabilitiesMaxEntries(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	require := require.New(t)
	u, capabilities := NewCapabilitiesForTest(t)

	maxEntries := 2
	capabilities.mu.Lock()
	capabilities.maxEntries = maxEntries
	capabilities.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	now := time.Now()
	SetCapabilitiesGetNow(t, capabilities, func() time.Time {
		return now
	})

	assert.True(capabilities.HasCapabilityFeature(ctx, u, "foo"))
	for i := range 5 {
		// Use a different time for each request so the least recently used
		// entry is well-defined.
		now = now.Add(time.Second)
		// The test server doesn't serve capabilities for these paths.
		other := u.JoinPath(fmt.Sprintf("other%d", i))
		assert.False(capabilities.HasCapabilityFeature(ctx, other, "foo"))

		now = now.Add(time.Second)
		// Keep the main entry in use.
		assert.True(capabilities.HasCapabilityFeature(ctx, u, "foo"))

		capabilities.mu.RLock()
		assert.LessOrEqual(len(capabilities.entries), maxEntries)
		_, found := capabilities.entries[getBaseUrl(u).String()]
		assert.True(found, "main entry should not have been removed")
		capabilities.mu.RUnlock()
	}

	capabilities.mu.RLock()
	defer capabilities.mu.RUnlock()
	require.Len(capabilities.entries, maxEntries)
	_, found := capabilities.entries[getBaseUrl(u.JoinPath("other4")).String()]
	assert.True(found, "most recent entry should be cached")
}

func TestCapabilitiesExpireIdle(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	u, capabilities := NewCapabilitiesForTest(t)

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	now := time.Now()
	SetCapabilitiesGetNow(t, capabilities, func() time.Time {
		return now
	})

	other := u.JoinPath("other")
	assert.False(capabilities.HasCapabilityFeature(ctx, other, "foo"))
	capabilities.InvalidateCapabilities(other)

	capabilities.mu.RLock()
	assert.Len(capabilities.entries, 1)
	assert.Len(capabilities.nextInvalidate, 1)
	capabilities.mu.RUnlock()

	now = now.Add(maxCapabilitiesIdleTime + time.Second)
	assert.True(capabilities.HasCapabilityFeature(ctx, u, "foo"))

	capabilities.mu.RLock()
	defer capabilities.mu.RUnlock()
	if assert.Len(capabilities.entries, 1) {
		_, found := capabilities.entries[getBaseUrl(u).String()]
		assert.True(found)
	}
	assert.Empty(capabilities.nextInvalidate)
}

func TestCheckCapabilityFeature(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	url, capabilities := NewCapabilitiesForTest(t)

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	if found, err := capabilities.CheckCapabilityFeature(ctx, url, "foo"); assert.NoError(err) {
		assert.True(found)
	}
	if found, err := capabilities.CheckCapabilityFeature(ctx, url, "lala"); assert.NoError(err) {
		assert.False(found)
	}
}

func TestCheckCapabilityFeatureErrorResponse(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	url, capabilities := NewCapabilitiesForTestWithCallback(t, func(cr *CapabilitiesResponse, w http.ResponseWriter) error {
		return errors.New("trigger error")
	})

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	found, err := capabilities.CheckCapabilityFeature(ctx, url, "foo")
	assert.ErrorIs(err, ErrNoCapabilities)
	assert.False(found)

	assert.False(capabilities.HasCapabilityFeature(ctx, url, "foo"))
}

func TestCheckCapabilityFeatureUnreachable(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	require := require.New(t)
	pool, err := pool.NewHttpClientPool(1, false)
	require.NoError(err)
	capabilities, err := NewCapabilities("0.0", pool)
	require.NoError(err)

	server := httptest.NewServer(http.NotFoundHandler())
	u, err := url.Parse(server.URL)
	require.NoError(err)
	server.Close()

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	found, err := capabilities.CheckCapabilityFeature(ctx, u, "foo")
	assert.Error(err)
	assert.False(found)
}

func TestCapabilitiesResponseTooLarge(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	assert := assert.New(t)
	require := require.New(t)
	pool, err := pool.NewHttpClientPool(1, false)
	require.NoError(err)
	capabilities, err := NewCapabilities("0.0", pool)
	require.NoError(err)

	r := mux.NewRouter()
	r.HandleFunc("/ocs/v2.php/cloud/capabilities", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		// Flush headers without the body, so no Content-Length is sent.
		w.(http.Flusher).Flush()
		w.Write([]byte(strings.Repeat(" ", 4*maxBackendResponseSize))) // nolint
	})
	server := httptest.NewServer(r)
	defer server.Close()

	u, err := url.Parse(server.URL)
	require.NoError(err)

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	found, err := capabilities.CheckCapabilityFeature(ctx, u, "foo")
	assert.ErrorIs(err, ErrNoCapabilities)
	assert.False(found)
}
