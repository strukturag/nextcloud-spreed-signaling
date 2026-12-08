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
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pquerna/cachecontrol/cacheobject"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/internal"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/log"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/pool"
)

const (
	// Name of the "Talk" app in Nextcloud.
	AppNameSpreed = "spreed"

	// Name of capability to enable the "v3" API for the signaling endpoint.
	FeatureSignalingV3Api = "signaling-v3"

	// Name of capability that is set if the server supports Federation V2.
	FeatureFederationV2 = "federation-v2"

	// Name of capability that is set if server requires federation signaling auth.
	FeatureFederationSignalingAuth = "federation-signaling-auth"

	// minCapabilitiesCacheDuration specifies the minimum duration to cache
	// capabilities.
	// This could overwrite the "max-age" from a "Cache-Control" header.
	minCapabilitiesCacheDuration = time.Minute

	// Don't invalidate more than once per minute.
	maxInvalidateInterval = time.Minute

	// defaultMaxCapabilitiesEntries is the maximum number of capabilities to
	// cache. The least recently used entry is removed if the limit is reached.
	defaultMaxCapabilitiesEntries = 1024

	// maxCapabilitiesIdleTime is the duration after which unused capabilities
	// are removed from the cache.
	maxCapabilitiesIdleTime = time.Hour

	// capabilitiesCleanupInterval specifies how often unused capabilities are
	// removed from the cache.
	capabilitiesCleanupInterval = time.Minute

	// ocsBasePath is the path of the OCS endpoint below the Nextcloud base url.
	ocsBasePath = "/ocs/v2.php/"
)

var (
	ErrUnexpectedHttpStatus = errors.New("unexpected_http_status")    // +checklocksignore: Global readonly variable.
	ErrNoCapabilities       = errors.New("no capabilities available") // +checklocksignore: Global readonly variable.
)

type capabilitiesEntry struct {
	// lastUsed is the time (in unix nanoseconds) the entry was last used.
	lastUsed atomic.Int64

	mu sync.RWMutex
	// +checklocks:mu
	c *Capabilities

	// +checklocks:mu
	nextUpdate time.Time
	// +checklocks:mu
	etag string
	// +checklocks:mu
	mustRevalidate bool
	// +checklocks:mu
	capabilities api.StringMap
}

func newCapabilitiesEntry(c *Capabilities) *capabilitiesEntry {
	return &capabilitiesEntry{
		c: c,
	}
}

func (e *capabilitiesEntry) valid(now time.Time) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()

	return e.validLocked(now)
}

// +checklocksread:e.mu
func (e *capabilitiesEntry) validLocked(now time.Time) bool {
	return e.nextUpdate.After(now)
}

// +checklocks:e.mu
func (e *capabilitiesEntry) updateRequest(r *http.Request) {
	if e.etag != "" {
		r.Header.Set("If-None-Match", e.etag)
	}
}

func (e *capabilitiesEntry) invalidate() {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.nextUpdate = time.Now()
}

// +checklocks:e.mu
func (e *capabilitiesEntry) errorIfMustRevalidate(err error) (bool, error) {
	if !e.mustRevalidate {
		return false, nil
	}

	e.capabilities = nil
	return false, err
}

func (e *capabilitiesEntry) update(ctx context.Context, u *url.URL, now time.Time) (bool, error) {
	logger := log.LoggerFromContext(ctx)
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.validLocked(now) {
		// Capabilities were updated while waiting for the lock.
		return false, nil
	}

	// The passed url is the base url of the Nextcloud instance.
	capUrl := *u
	capUrl.Path += "ocs/v2.php/cloud/capabilities"

	logger.Printf("Capabilities expired for %s, updating", capUrl.String())

	client, pool, err := e.c.pool.Get(ctx, &capUrl)
	if err != nil {
		logger.Printf("Could not get client for host %s: %s", capUrl.Host, err)
		return false, err
	}
	defer pool.Put(client)

	req, err := http.NewRequestWithContext(ctx, "GET", capUrl.String(), nil)
	if err != nil {
		logger.Printf("Could not create request to %s: %s", &capUrl, err)
		return false, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("OCS-APIRequest", "true")
	req.Header.Set("User-Agent", "nextcloud-spreed-signaling/"+e.c.version)
	e.updateRequest(req)

	response, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()

	url := response.Request.URL
	e.etag = response.Header.Get("ETag")

	var maxAge time.Duration
	if cacheControl := response.Header.Get("Cache-Control"); cacheControl != "" {
		if cc, err := cacheobject.ParseResponseCacheControl(cacheControl); err == nil {
			if !cc.NoCachePresent && cc.MaxAge > 0 {
				maxAge = time.Duration(cc.MaxAge) * time.Second
			}
			e.mustRevalidate = cc.MustRevalidate
		}
	}
	if maxAge < minCapabilitiesCacheDuration {
		maxAge = minCapabilitiesCacheDuration
	}
	e.nextUpdate = now.Add(maxAge)

	if response.StatusCode == http.StatusNotModified {
		logger.Printf("Capabilities %+v from %s have not changed", e.capabilities, url)
		return false, nil
	} else if response.StatusCode != http.StatusOK {
		logger.Printf("Received unexpected HTTP status from %s: %s", url, response.Status)
		return e.errorIfMustRevalidate(ErrUnexpectedHttpStatus)
	}

	ct := response.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "application/json") {
		logger.Printf("Received unsupported content-type from %s: %s (%s)", url, ct, response.Status)
		return e.errorIfMustRevalidate(ErrUnsupportedContentType)
	}

	body, err := readResponseBody(&e.c.buffers, response)
	if errors.Is(err, ErrResponseTooLarge) {
		logger.Printf("Response body from %s is too large", url)
		return e.errorIfMustRevalidate(err)
	} else if err != nil {
		logger.Printf("Could not read response body from %s: %s", url, err)
		return e.errorIfMustRevalidate(err)
	}

	defer e.c.buffers.Put(body)

	var ocs OcsResponse
	if err := json.Unmarshal(body.Bytes(), &ocs); err != nil {
		logger.Printf("Could not decode OCS response %s from %s: %s", bodyForLog(body.Bytes()), url, err)
		return e.errorIfMustRevalidate(err)
	} else if ocs.Ocs == nil || len(ocs.Ocs.Data) == 0 {
		logger.Printf("Incomplete OCS response %s from %s", bodyForLog(body.Bytes()), url)
		return e.errorIfMustRevalidate(ErrIncompleteResponse)
	}

	var capaResponse CapabilitiesResponse
	if err := json.Unmarshal(ocs.Ocs.Data, &capaResponse); err != nil {
		logger.Printf("Could not decode OCS response body %s from %s: %s", bodyForLog(ocs.Ocs.Data), url, err)
		return e.errorIfMustRevalidate(err)
	}

	capaObj, found := capaResponse.Capabilities[AppNameSpreed]
	if !found || len(capaObj) == 0 {
		logger.Printf("No capabilities received for app spreed from %s: %s", url, bodyForLog(ocs.Ocs.Data))
		e.capabilities = nil
		return false, nil
	}

	var capa api.StringMap
	if err := json.Unmarshal(capaObj, &capa); err != nil {
		logger.Printf("Unsupported capabilities received for app spreed from %s: %s", url, bodyForLog(capaObj))
		e.capabilities = nil
		return false, nil
	}

	logger.Printf("Received capabilities %+v from %s", capa, url)
	e.capabilities = capa
	return true, nil
}

func (e *capabilitiesEntry) GetCapabilities() api.StringMap {
	e.mu.RLock()
	defer e.mu.RUnlock()

	return e.capabilities
}

type Capabilities struct {
	mu sync.RWMutex

	// Can be overwritten by tests.
	getNow func() time.Time

	version string
	pool    *pool.HttpClientPool
	// +checklocks:mu
	entries map[string]*capabilitiesEntry
	// +checklocks:mu
	nextInvalidate map[string]time.Time
	// +checklocks:mu
	maxEntries int
	// +checklocks:mu
	nextCleanup time.Time

	buffers pool.BufferPool
}

func NewCapabilities(version string, pool *pool.HttpClientPool) (*Capabilities, error) {
	result := &Capabilities{
		getNow: time.Now,

		version:        version,
		pool:           pool,
		entries:        make(map[string]*capabilitiesEntry),
		nextInvalidate: make(map[string]time.Time),
		maxEntries:     defaultMaxCapabilitiesEntries,
	}

	return result, nil
}

type CapabilitiesVersion struct {
	Major           int    `json:"major"`
	Minor           int    `json:"minor"`
	Micro           int    `json:"micro"`
	String          string `json:"string"`
	Edition         string `json:"edition"`
	ExtendedSupport bool   `json:"extendedSupport"`
}

type CapabilitiesResponse struct {
	Version      CapabilitiesVersion        `json:"version"`
	Capabilities map[string]json.RawMessage `json:"capabilities"`
}

func (c *Capabilities) getCapabilities(key string) (*capabilitiesEntry, bool) {
	c.mu.RLock()
	now := c.getNow()
	entry, found := c.entries[key]
	c.mu.RUnlock()
	if !found {
		entry = c.newCapabilitiesEntry(key, now)
	}

	entry.lastUsed.Store(now.UnixNano())
	return entry, entry.valid(now)
}

func (c *Capabilities) invalidateCapabilities(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.getNow()
	if entry, found := c.nextInvalidate[key]; found && entry.After(now) {
		return
	}

	entry, found := c.entries[key]
	if !found {
		// Nothing to invalidate.
		return
	}

	entry.invalidate()
	c.nextInvalidate[key] = now.Add(maxInvalidateInterval)
}

func (c *Capabilities) newCapabilitiesEntry(key string, now time.Time) *capabilitiesEntry {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, found := c.entries[key]
	if !found {
		c.cleanupEntriesLocked(now)

		entry = newCapabilitiesEntry(c)
		entry.lastUsed.Store(now.UnixNano())
		c.entries[key] = entry
	}

	return entry
}

// cleanupEntriesLocked removes unused entries and makes sure there is space
// for a new entry in the cache.
// +checklocks:c.mu
func (c *Capabilities) cleanupEntriesLocked(now time.Time) {
	if !c.nextCleanup.After(now) {
		c.nextCleanup = now.Add(capabilitiesCleanupInterval)

		idle := now.Add(-maxCapabilitiesIdleTime).UnixNano()
		for key, entry := range c.entries {
			if entry.lastUsed.Load() < idle {
				delete(c.entries, key)
				delete(c.nextInvalidate, key)
			}
		}
		for key, next := range c.nextInvalidate {
			if !next.After(now) {
				delete(c.nextInvalidate, key)
			}
		}
	}

	for c.maxEntries > 0 && len(c.entries) >= c.maxEntries {
		var oldestKey string
		oldest := int64(math.MaxInt64)
		for key, entry := range c.entries {
			if lastUsed := entry.lastUsed.Load(); lastUsed < oldest {
				oldest = lastUsed
				oldestKey = key
			}
		}

		delete(c.entries, oldestKey)
		delete(c.nextInvalidate, oldestKey)
	}
}

// getBaseUrl returns the base url of the Nextcloud instance that serves the
// given url. Parts that don't identify the instance (userinfo, query, fragment,
// path below the OCS endpoint) are removed, so all urls of an instance share
// the same capabilities and clients can't create arbitrary cache entries.
func getBaseUrl(u *url.URL) *url.URL {
	p := u.Path
	if pos := strings.Index(p+"/", ocsBasePath); pos >= 0 {
		p = p[:pos]
	}
	p = path.Clean("/" + p)
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}

	result := &url.URL{
		Scheme: strings.ToLower(u.Scheme),
		Host:   strings.ToLower(u.Host),
		Path:   p,
	}
	result, _ = internal.CanonicalizeUrl(result)
	return result
}

func (c *Capabilities) loadCapabilities(ctx context.Context, u *url.URL) (api.StringMap, bool, error) {
	baseUrl := getBaseUrl(u)
	entry, valid := c.getCapabilities(baseUrl.String())
	if valid {
		return entry.GetCapabilities(), true, nil
	}

	updated, err := entry.update(ctx, baseUrl, c.getNow())
	if err != nil {
		return nil, false, err
	}

	return entry.GetCapabilities(), !updated, nil
}

func (c *Capabilities) HasCapabilityFeature(ctx context.Context, u *url.URL, feature string) bool {
	found, err := c.CheckCapabilityFeature(ctx, u, feature)
	if err != nil {
		if !errors.Is(err, ErrNoCapabilities) {
			logger := log.LoggerFromContext(ctx)
			logger.Printf("Could not get capabilities for %s: %s", u, err)
		}
		return false
	}

	return found
}

// CheckCapabilityFeature returns whether the backend at the given url supports
// the given feature. Unlike "HasCapabilityFeature", an error is returned if the
// capabilities could not be loaded (or are not available), so callers can
// distinguish between a missing feature and unknown capabilities.
func (c *Capabilities) CheckCapabilityFeature(ctx context.Context, u *url.URL, feature string) (bool, error) {
	caps, _, err := c.loadCapabilities(ctx, u)
	if err != nil {
		return false, err
	} else if caps == nil {
		return false, ErrNoCapabilities
	}

	featuresInterface := caps["features"]
	if featuresInterface == nil {
		return false, nil
	}

	features, ok := featuresInterface.([]any)
	if !ok {
		logger := log.LoggerFromContext(ctx)
		logger.Printf("Invalid features list received for %s: %+v", u, featuresInterface)
		return false, nil
	}

	for _, entry := range features {
		if entry == feature {
			return true, nil
		}
	}
	return false, nil
}

func (c *Capabilities) getConfigGroup(ctx context.Context, u *url.URL, group string) (api.StringMap, bool, bool) {
	logger := log.LoggerFromContext(ctx)
	caps, cached, err := c.loadCapabilities(ctx, u)
	if err != nil {
		logger.Printf("Could not get capabilities for %s: %s", u, err)
		return nil, cached, false
	}

	configInterface := caps["config"]
	if configInterface == nil {
		return nil, cached, false
	}

	config, ok := api.ConvertStringMap(configInterface)
	if !ok {
		logger.Printf("Invalid config mapping received from %s: %+v", u, configInterface)
		return nil, cached, false
	}

	groupInterface := config[group]
	if groupInterface == nil {
		return nil, cached, false
	}

	groupConfig, ok := api.ConvertStringMap(groupInterface)
	if !ok {
		logger.Printf("Invalid group mapping \"%s\" received from %s: %+v", group, u, groupInterface)
		return nil, cached, false
	}

	return groupConfig, cached, true
}

func (c *Capabilities) GetIntegerConfig(ctx context.Context, u *url.URL, group, key string) (int, bool, bool) {
	groupConfig, cached, found := c.getConfigGroup(ctx, u, group)
	if !found {
		return 0, cached, false
	}

	value, found := groupConfig[key]
	if !found {
		return 0, cached, false
	}

	switch value := value.(type) {
	case int:
		return value, cached, true
	case float32:
		return int(value), cached, true
	case float64:
		return int(value), cached, true
	default:
		logger := log.LoggerFromContext(ctx)
		logger.Printf("Invalid config value for \"%s\" received from %s: %+v", key, u, value)
	}

	return 0, cached, false
}

func (c *Capabilities) GetStringConfig(ctx context.Context, u *url.URL, group, key string) (string, bool, bool) {
	groupConfig, cached, found := c.getConfigGroup(ctx, u, group)
	if !found {
		return "", cached, false
	}

	value, found := groupConfig[key]
	if !found {
		return "", cached, false
	}

	switch value := value.(type) {
	case string:
		return value, cached, true
	default:
		logger := log.LoggerFromContext(ctx)
		logger.Printf("Invalid config value for \"%s\" received from %s: %+v", key, u, value)
	}

	return "", cached, false
}

func (c *Capabilities) InvalidateCapabilities(u *url.URL) {
	baseUrl := getBaseUrl(u)
	c.invalidateCapabilities(baseUrl.String())
}
