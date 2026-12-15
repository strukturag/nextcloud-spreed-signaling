/**
 * Standalone signaling server for the Nextcloud Spreed app.
 * Copyright (C) 2017 struktur AG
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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dlintw/goconf"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/etcd"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/log"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/pool"
)

var (
	ErrUnsupportedContentType = errors.New("unsupported_content_type")

	ErrIncompleteResponse = errors.New("incomplete OCS response")
	ErrThrottledResponse  = errors.New("throttled OCS response")
	ErrResponseTooLarge   = errors.New("response too large")
)

const (
	// maxBackendResponseSize is the maximum size of a response body received
	// from a backend (e.g. for signaling or capabilities requests).
	maxBackendResponseSize = 1024 * 1024

	// maxLoggedBodySize is the maximum number of bytes of a body to include in
	// log messages.
	maxLoggedBodySize = 1024
)

// readResponseBody reads the body of the given response, ErrResponseTooLarge
// is returned if the body is larger than maxBackendResponseSize.
func readResponseBody(buffers *pool.BufferPool, resp *http.Response) (*bytes.Buffer, error) {
	if resp.ContentLength > maxBackendResponseSize {
		return nil, ErrResponseTooLarge
	}

	body, err := buffers.ReadAllLimit(resp.Body, maxBackendResponseSize)
	if errors.Is(err, pool.ErrBodyTooLarge) {
		return nil, ErrResponseTooLarge
	}

	return body, err
}

// bodyForLog returns the given data, shortened to be included in log messages.
func bodyForLog(data []byte) string {
	if len(data) <= maxLoggedBodySize {
		return string(data)
	}

	return fmt.Sprintf("%s... (%d bytes total)", string(data[:maxLoggedBodySize]), len(data))
}

func init() {
	RegisterBackendClientStats()
}

type FeaturesFunc = func() []string

var (
	emptyFeaturesFunc = func() []string {
		return nil
	}
)

type BackendClient struct {
	logger   log.Logger
	version  string
	features FeaturesFunc
	backends *BackendConfiguration

	pool         *pool.HttpClientPool
	skipVerify   atomic.Bool
	capabilities *Capabilities
	buffers      pool.BufferPool
}

func NewBackendClient(ctx context.Context, config *goconf.ConfigFile, maxConcurrentRequestsPerHost int, version string, etcdClient etcd.Client) (*BackendClient, error) {
	logger := log.LoggerFromContext(ctx)
	backends, err := NewBackendConfiguration(logger, config, etcdClient)
	if err != nil {
		return nil, err
	}

	skipverify, _ := config.GetBool("backend", "skipverify")
	if skipverify {
		logger.Println("WARNING: Backend verification is disabled!")
	}

	pool, err := pool.NewHttpClientPool(maxConcurrentRequestsPerHost, skipverify)
	if err != nil {
		return nil, err
	}

	capabilities, err := NewCapabilities(version, pool)
	if err != nil {
		return nil, err
	}

	result := &BackendClient{
		logger:   logger,
		version:  version,
		features: emptyFeaturesFunc,
		backends: backends,

		pool:         pool,
		capabilities: capabilities,
	}
	result.skipVerify.Store(skipverify)
	return result, nil
}

func (b *BackendClient) Close() {
	b.backends.Close()
}

func (b *BackendClient) Reload(config *goconf.ConfigFile) {
	b.backends.Reload(config)

	skipVerify, _ := config.GetBool("backend", "skipverify")
	if prev := b.skipVerify.Swap(skipVerify); prev != skipVerify {
		if skipVerify {
			b.logger.Println("WARNING: Backend verification is disabled!")
		} else {
			b.logger.Println("Backend verification is enabled")
		}
		b.pool.SetSkipVerify(skipVerify)
	}
}

// SetMaxConcurrentRequestsPerHost changes the maximum number of concurrent
// requests per backend host. Returns true if the value was changed.
func (b *BackendClient) SetMaxConcurrentRequestsPerHost(maxConcurrentRequestsPerHost int) (bool, error) {
	return b.pool.SetMaxConcurrentRequestsPerHost(maxConcurrentRequestsPerHost)
}

func (b *BackendClient) GetCompatBackend() *Backend {
	return b.backends.GetCompatBackend()
}

func (b *BackendClient) GetBackend(u *url.URL) *Backend {
	return b.backends.GetBackend(u)
}

func (b *BackendClient) GetBackends() []*Backend {
	return b.backends.GetBackends()
}

func (b *BackendClient) IsUrlAllowed(u *url.URL) bool {
	return b.backends.IsUrlAllowed(u)
}

func (b *BackendClient) HasCapabilityFeature(ctx context.Context, u *url.URL, feature string) bool {
	return b.capabilities.HasCapabilityFeature(ctx, u, feature)
}

func (b *BackendClient) CheckCapabilityFeature(ctx context.Context, u *url.URL, feature string) (bool, error) {
	return b.capabilities.CheckCapabilityFeature(ctx, u, feature)
}

func (b *BackendClient) GetStringConfig(ctx context.Context, u *url.URL, group, key string) (string, bool, bool) {
	return b.capabilities.GetStringConfig(ctx, u, group, key)
}

func (b *BackendClient) GetIntegerConfig(ctx context.Context, u *url.URL, group, key string) (int, bool, bool) {
	return b.capabilities.GetIntegerConfig(ctx, u, group, key)
}

func (b *BackendClient) InvalidateCapabilities(u *url.URL) {
	b.capabilities.InvalidateCapabilities(u)
}

func (b *BackendClient) SetFeaturesFunc(f func() []string) {
	if f == nil {
		f = emptyFeaturesFunc
	}

	b.features = f
}

// PerformJSONRequest sends a JSON POST request to the given url and decodes
// the result into "response".
func (b *BackendClient) PerformJSONRequest(ctx context.Context, u *url.URL, request any, response any) error {
	logger := log.LoggerFromContext(ctx)
	if u == nil {
		return fmt.Errorf("no url passed to perform JSON request %+v", request)
	}

	backend := b.backends.GetBackend(u)
	if backend == nil {
		return fmt.Errorf("no backend configured for %s", u)
	}

	var requestUrl *url.URL
	if b.capabilities.HasCapabilityFeature(ctx, u, FeatureSignalingV3Api) {
		newUrl := *u
		newUrl.Path = strings.ReplaceAll(newUrl.Path, "/spreed/api/v1/signaling/", "/spreed/api/v3/signaling/")
		newUrl.Path = strings.ReplaceAll(newUrl.Path, "/spreed/api/v2/signaling/", "/spreed/api/v3/signaling/")
		requestUrl = &newUrl
	} else {
		requestUrl = u
	}

	c, pool, err := b.pool.Get(ctx, u)
	if err != nil {
		logger.Printf("Could not get client for host %s: %s", u.Host, err)
		return err
	}
	defer pool.Put(c)

	data, err := b.buffers.MarshalAsJSON(request)
	if err != nil {
		logger.Printf("Could not marshal request %+v: %s", request, err)
		return err
	}

	defer b.buffers.Put(data)
	req, err := http.NewRequestWithContext(ctx, "POST", requestUrl.String(), data)
	if err != nil {
		logger.Printf("Could not create request to %s: %s", requestUrl, err)
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("OCS-APIRequest", "true")
	req.Header.Set("User-Agent", "nextcloud-spreed-signaling/"+b.version)
	if features := b.features(); len(features) > 0 {
		req.Header.Set("X-Spreed-Signaling-Features", strings.Join(features, ", "))
	}

	// Add checksum so the backend can validate the request.
	AddBackendChecksum(req, data.Bytes(), backend.Secret())

	start := time.Now()
	resp, err := c.Do(req)
	end := time.Now()
	duration := end.Sub(start)
	statsBackendClientRequests.WithLabelValues(backend.Id()).Inc()
	statsBackendClientDuration.WithLabelValues(backend.Id()).Observe(duration.Seconds())
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			statsBackendClientError.WithLabelValues(backend.Id(), "timeout").Inc()
		} else if errors.Is(err, context.Canceled) {
			statsBackendClientError.WithLabelValues(backend.Id(), "canceled").Inc()
		} else {
			statsBackendClientError.WithLabelValues(backend.Id(), "unknown").Inc()
		}
		logger.Printf("Could not send request %s to %s: %s", data.String(), req.URL, err)
		return err
	}
	defer resp.Body.Close()

	ct := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "application/json") {
		logger.Printf("Received unsupported content-type from %s for %s: %s (%s)", req.URL, data.String(), ct, resp.Status)
		statsBackendClientError.WithLabelValues(backend.Id(), "invalid_content_type").Inc()
		return ErrUnsupportedContentType
	}

	body, err := readResponseBody(&b.buffers, resp)
	if errors.Is(err, ErrResponseTooLarge) {
		logger.Printf("Response body from %s for %s is too large", req.URL, data.String())
		statsBackendClientError.WithLabelValues(backend.Id(), "body_too_large").Inc()
		return err
	} else if err != nil {
		logger.Printf("Could not read response body from %s for %s: %s", req.URL, data.String(), err)
		statsBackendClientError.WithLabelValues(backend.Id(), "error_reading_body").Inc()
		return err
	}

	defer b.buffers.Put(body)

	if IsOcsRequest(u) || req.Header.Get("OCS-APIRequest") != "" {
		// OCS response are wrapped in an OCS container that needs to be parsed
		// to get the actual contents:
		// {
		//   "ocs": {
		//     "meta": { ... },
		//     "data": { ... }
		//   }
		// }
		var ocs OcsResponse
		if err := json.Unmarshal(body.Bytes(), &ocs); err != nil {
			logger.Printf("Could not decode OCS response %s from %s: %s", bodyForLog(body.Bytes()), req.URL, err)
			statsBackendClientError.WithLabelValues(backend.Id(), "error_decoding_ocs").Inc()
			return err
		} else if ocs.Ocs == nil || len(ocs.Ocs.Data) == 0 {
			logger.Printf("Incomplete OCS response %s from %s", bodyForLog(body.Bytes()), req.URL)
			statsBackendClientError.WithLabelValues(backend.Id(), "error_incomplete_ocs").Inc()
			return ErrIncompleteResponse
		}

		switch ocs.Ocs.Meta.StatusCode {
		case http.StatusTooManyRequests:
			logger.Printf("Throttled OCS response %s from %s", bodyForLog(body.Bytes()), req.URL)
			statsBackendClientError.WithLabelValues(backend.Id(), "throttled").Inc()
			return ErrThrottledResponse
		}

		if err := json.Unmarshal(ocs.Ocs.Data, response); err != nil {
			logger.Printf("Could not decode OCS response body %s from %s: %s", bodyForLog(ocs.Ocs.Data), req.URL, err)
			statsBackendClientError.WithLabelValues(backend.Id(), "error_decoding_ocs_data").Inc()
			return err
		}
	} else if err := json.Unmarshal(body.Bytes(), response); err != nil {
		logger.Printf("Could not decode response body %s from %s: %s", bodyForLog(body.Bytes()), req.URL, err)
		statsBackendClientError.WithLabelValues(backend.Id(), "error_decoding_body").Inc()
		return err
	}
	return nil
}
