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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/dlintw/goconf"
	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/log"
	logtest "github.com/strukturag/nextcloud-spreed-signaling/v2/log/test"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/pool"
)

func returnOCS(t *testing.T, w http.ResponseWriter, body []byte) {
	response := OcsResponse{
		Ocs: &OcsBody{
			Meta: OcsMeta{
				Status:     "OK",
				StatusCode: http.StatusOK,
				Message:    "OK",
			},
			Data: body,
		},
	}
	if strings.Contains(t.Name(), "Throttled") {
		response.Ocs.Meta = OcsMeta{
			Status:     "failure",
			StatusCode: 429,
			Message:    "Reached maximum delay",
		}
	}

	data, err := json.Marshal(response)
	require.NoError(t, err)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(data)
	assert.NoError(t, err)
}

func TestPostOnRedirect(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	r := mux.NewRouter()
	r.HandleFunc("/ocs/v2.php/one", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ocs/v2.php/two", http.StatusTemporaryRedirect)
	})
	r.HandleFunc("/ocs/v2.php/two", func(w http.ResponseWriter, r *http.Request) {
		assert := assert.New(t)
		body, err := io.ReadAll(r.Body)
		assert.NoError(err)

		var request map[string]string
		err = json.Unmarshal(body, &request)
		assert.NoError(err)

		returnOCS(t, w, body)
	})

	server := httptest.NewServer(r)
	defer server.Close()

	u, err := url.Parse(server.URL + "/ocs/v2.php/one")
	require.NoError(err)

	config := goconf.NewConfigFile()
	config.AddOption("backend", "allowed", u.Host)
	config.AddOption("backend", "secret", string(testBackendSecret))
	if u.Scheme == "http" {
		config.AddOption("backend", "allowhttp", "true")
	}
	client, err := NewBackendClient(ctx, config, 1, "0.0", nil)
	require.NoError(err)

	request := map[string]string{
		"foo": "bar",
	}
	var response map[string]string
	err = client.PerformJSONRequest(ctx, u, request, &response)
	require.NoError(err)

	if assert.NotNil(t, response) {
		assert.Equal(t, request, response)
	}
}

func TestPostOnRedirectDifferentHost(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	r := mux.NewRouter()
	r.HandleFunc("/ocs/v2.php/one", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://domain.invalid/ocs/v2.php/two", http.StatusTemporaryRedirect)
	})
	server := httptest.NewServer(r)
	defer server.Close()

	u, err := url.Parse(server.URL + "/ocs/v2.php/one")
	require.NoError(err)

	config := goconf.NewConfigFile()
	config.AddOption("backend", "allowed", u.Host)
	config.AddOption("backend", "secret", string(testBackendSecret))
	if u.Scheme == "http" {
		config.AddOption("backend", "allowhttp", "true")
	}
	client, err := NewBackendClient(ctx, config, 1, "0.0", nil)
	require.NoError(err)

	request := map[string]string{
		"foo": "bar",
	}
	var response map[string]string
	err = client.PerformJSONRequest(ctx, u, request, &response)
	if err != nil {
		// The redirect to a different host should have failed.
		require.ErrorIs(err, pool.ErrNotRedirecting)
	} else {
		require.Fail("The redirect should have failed")
	}
}

func TestPostOnRedirectStatusFound(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)
	r := mux.NewRouter()
	r.HandleFunc("/ocs/v2.php/one", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ocs/v2.php/two", http.StatusFound)
	})
	r.HandleFunc("/ocs/v2.php/two", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if assert.NoError(err) {
			assert.Empty(string(body), "Should not have received any body, got %s", string(body))
		}

		returnOCS(t, w, []byte("{}"))
	})
	server := httptest.NewServer(r)
	defer server.Close()

	u, err := url.Parse(server.URL + "/ocs/v2.php/one")
	require.NoError(err)

	config := goconf.NewConfigFile()
	config.AddOption("backend", "allowed", u.Host)
	config.AddOption("backend", "secret", string(testBackendSecret))
	if u.Scheme == "http" {
		config.AddOption("backend", "allowhttp", "true")
	}
	client, err := NewBackendClient(ctx, config, 1, "0.0", nil)
	require.NoError(err)

	request := map[string]string{
		"foo": "bar",
	}
	var response map[string]string
	err = client.PerformJSONRequest(ctx, u, request, &response)
	if assert.NoError(err) {
		assert.Empty(response, "Expected empty response, got %+v", response)
	}
}

func TestHandleThrottled(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)
	r := mux.NewRouter()
	r.HandleFunc("/ocs/v2.php/one", func(w http.ResponseWriter, r *http.Request) {
		returnOCS(t, w, []byte("[]"))
	})
	server := httptest.NewServer(r)
	defer server.Close()

	u, err := url.Parse(server.URL + "/ocs/v2.php/one")
	require.NoError(err)

	config := goconf.NewConfigFile()
	config.AddOption("backend", "allowed", u.Host)
	config.AddOption("backend", "secret", string(testBackendSecret))
	if u.Scheme == "http" {
		config.AddOption("backend", "allowhttp", "true")
	}
	client, err := NewBackendClient(ctx, config, 1, "0.0", nil)
	require.NoError(err)

	request := map[string]string{
		"foo": "bar",
	}
	var response map[string]string
	err = client.PerformJSONRequest(ctx, u, request, &response)
	if assert.Error(err) {
		assert.ErrorIs(err, ErrThrottledResponse)
	}
}

func TestBackendClientReloadSkipVerify(t *testing.T) {
	t.Parallel()
	logger := logtest.NewLoggerForTest(t)
	ctx := log.NewLoggerContext(t.Context(), logger)
	require := require.New(t)
	assert := assert.New(t)

	r := mux.NewRouter()
	r.HandleFunc("/ocs/v2.php/one", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(err)
		returnOCS(t, w, body)
	})
	server := httptest.NewTLSServer(r)
	defer server.Close()

	u, err := url.Parse(server.URL + "/ocs/v2.php/one")
	require.NoError(err)

	config := goconf.NewConfigFile()
	config.AddOption("backend", "allowed", u.Host)
	config.AddOption("backend", "secret", string(testBackendSecret))
	client, err := NewBackendClient(ctx, config, 1, "0.0", nil)
	require.NoError(err)

	request := map[string]string{
		"foo": "bar",
	}
	var response map[string]string
	// The test server uses a self-signed certificate.
	assert.Error(client.PerformJSONRequest(ctx, u, request, &response))

	config.AddOption("backend", "skipverify", "true")
	client.Reload(config)
	if assert.NoError(client.PerformJSONRequest(ctx, u, request, &response)) {
		assert.Equal(request, response)
	}

	config.RemoveOption("backend", "skipverify")
	client.Reload(config)
	assert.Error(client.PerformJSONRequest(ctx, u, request, &response))
}

func TestBackendClientResponseSize(t *testing.T) {
	t.Parallel()

	writeResponse := func(t *testing.T, w http.ResponseWriter, size int, chunked bool) {
		data, err := json.Marshal(OcsResponse{
			Ocs: &OcsBody{
				Meta: OcsMeta{
					Status:     "OK",
					StatusCode: http.StatusOK,
					Message:    "OK",
				},
				Data: []byte(`{"foo":"bar"}`),
			},
		})
		require.NoError(t, err)
		require.LessOrEqual(t, len(data), size)
		// Trailing whitespace is valid JSON.
		data = append(data, bytes.Repeat([]byte(" "), size-len(data))...)

		w.Header().Set("Content-Type", "application/json")
		if !chunked {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		}
		w.WriteHeader(http.StatusOK)
		if chunked {
			// Flush headers without the body, so no Content-Length is sent.
			w.(http.Flusher).Flush()
		}
		// Writing could fail if the client stops reading a too large body.
		w.Write(data) // nolint
	}

	for _, tc := range []struct {
		name    string
		size    int
		chunked bool
		err     error
	}{
		{"maximum", maxBackendResponseSize, false, nil},
		{"maximum chunked", maxBackendResponseSize, true, nil},
		{"too large", maxBackendResponseSize + 1, false, ErrResponseTooLarge},
		{"too large chunked", maxBackendResponseSize + 1, true, ErrResponseTooLarge},
		{"huge chunked", 16 * maxBackendResponseSize, true, ErrResponseTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger := logtest.NewLoggerForTest(t)
			ctx := log.NewLoggerContext(t.Context(), logger)
			require := require.New(t)
			assert := assert.New(t)

			r := mux.NewRouter()
			r.HandleFunc("/ocs/v2.php/one", func(w http.ResponseWriter, r *http.Request) {
				writeResponse(t, w, tc.size, tc.chunked)
			})
			server := httptest.NewServer(r)
			defer server.Close()

			u, err := url.Parse(server.URL + "/ocs/v2.php/one")
			require.NoError(err)

			config := goconf.NewConfigFile()
			config.AddOption("backend", "allowed", u.Host)
			config.AddOption("backend", "secret", string(testBackendSecret))
			if u.Scheme == "http" {
				config.AddOption("backend", "allowhttp", "true")
			}
			client, err := NewBackendClient(ctx, config, 1, "0.0", nil)
			require.NoError(err)

			var response map[string]string
			err = client.PerformJSONRequest(ctx, u, map[string]string{"foo": "bar"}, &response)
			if tc.err != nil {
				assert.ErrorIs(err, tc.err)
			} else if assert.NoError(err) {
				assert.Equal(map[string]string{"foo": "bar"}, response)
			}
		})
	}
}

func TestBodyForLog(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	assert.Empty(bodyForLog(nil))
	short := bytes.Repeat([]byte("a"), maxLoggedBodySize)
	assert.Equal(string(short), bodyForLog(short))

	long := bytes.Repeat([]byte("a"), maxLoggedBodySize+10)
	assert.Equal(string(short)+fmt.Sprintf("... (%d bytes total)", len(long)), bodyForLog(long))
}
