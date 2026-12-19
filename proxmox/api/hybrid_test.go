/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package api

import (
	"crypto/tls"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHybridAPIHandshake(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name            string
		version         uint16
		group           tls.CurveID
		strict, success bool
	}{
		{"hybrid", tls.VersionTLS13, tls.X25519MLKEM768, true, true},
		{"classical", tls.VersionTLS13, tls.X25519, true, false},
		{"older", tls.VersionTLS12, tls.X25519, true, false},
		{"default classical", tls.VersionTLS13, tls.X25519, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)

				if r.TLS.Version != tc.version || r.TLS.CurveID != tc.group {
					t.Error("unexpected negotiation")
				}

				w.WriteHeader(http.StatusNoContent)
			}))
			srv.TLS = &tls.Config{MinVersion: tc.version, MaxVersion: tc.version, CurvePreferences: []tls.CurveID{tc.group}}

			srv.StartTLS()
			defer srv.Close()

			path := filepath.Join(t.TempDir(), "ca.pem")
			cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
			require.NoError(t, os.WriteFile(path, cert, 0o600))
			conn, err := NewConnectionWithTLS(srv.URL, false, "", nil, path, tc.strict)
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
			require.NoError(t, err)

			resp, err := conn.httpClient.Do(req)
			if resp != nil {
				defer resp.Body.Close()
			}

			if tc.success {
				require.NoError(t, err)
				require.EqualValues(t, 1, requests.Load())
			} else {
				require.Error(t, err)
				require.Zero(t, requests.Load())
			}
		})
	}
}

func TestHybridAPIRejectsConflicts(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		insecure bool
		minimum  string
	}{{true, "1.3"}, {false, "1.2"}} {
		_, err := NewConnectionWithTLS("https://example.invalid", tc.insecure, tc.minimum, nil, "", true)
		require.ErrorContains(t, err, "require_x25519mlkem768")
	}
}
