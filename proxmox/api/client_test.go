/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/require"
)

// RoundTripFunc .
type RoundTripFunc func(req *http.Request) *http.Response

// RoundTrip .
func (f RoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req), nil
}

// NewTestClient returns *http.Client with Transport replaced to avoid making real calls.
func newTestClient(fn RoundTripFunc) *http.Client {
	return &http.Client{
		Transport: fn,
	}
}

type dummyAuthenticator struct{}

func (dummyAuthenticator) IsRoot(_ context.Context) bool {
	return false
}

func (dummyAuthenticator) IsRootTicket(context.Context) bool {
	return false
}

func (dummyAuthenticator) AuthenticateRequest(_ context.Context, _ *http.Request) error {
	return nil
}

func TestClientDoRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  string
		body    string
		wantErr error
	}{
		{name: "no error", status: "200 OK", wantErr: nil},
		{name: "not exists - 404 status", status: "404 missing", wantErr: ErrResourceDoesNotExist},
		{name: "not exists - 500 status", status: "500 This thing does not exist", wantErr: ErrResourceDoesNotExist},
		{name: "500 status", status: "500 Internal Server Error", wantErr: &HTTPError{
			Code:    500,
			Message: "Internal Server Error",
		}},
		{
			name:   "500 status with body",
			status: "500 create sdn zone object failed: 400 Parameter verification failed.",
			body:   `{"message":"create sdn zone object failed: 400 Parameter verification failed.\nipam: ipam-simple not existing\n","data":null}`,
			wantErr: &HTTPError{
				Code:    500,
				Message: "create sdn zone object failed: 400 Parameter verification failed. (ipam: ipam-simple not existing)",
			},
		},
		{
			name:    "not exists - 500 status with rbd ENOENT",
			status:  "500 rbd error: rbd: error opening image vm-97854-disk-0: (2) No such file or directory",
			wantErr: ErrResourceDoesNotExist,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := client{
				conn: &Connection{
					endpoint: "http://localhost",
					httpClient: newTestClient(func(_ *http.Request) *http.Response {
						sc, err := strconv.Atoi(strings.Fields(tt.status)[0])
						require.NoError(t, err)

						return &http.Response{
							Status:     tt.status,
							StatusCode: sc,
							Body:       io.NopCloser(strings.NewReader(tt.body)),
						}
					}),
				},
				auth: dummyAuthenticator{},
			}

			err := c.DoRequest(t.Context(), "POST", "any", nil, nil)
			fail := false

			switch {
			case err == nil && tt.wantErr == nil:
				return
			case err != nil && tt.wantErr == nil:
				fallthrough
			case err == nil && tt.wantErr != nil:
				fail = true
			default:
				var he, we *HTTPError
				if errors.As(err, &he) && errors.As(tt.wantErr, &we) {
					fail = !reflect.DeepEqual(he, we)
				} else {
					fail = !errors.Is(err, tt.wantErr)
				}
			}

			if fail {
				t.Errorf("DoRequest() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestNewConnectionExpiresIdleConnectionsBeforePveproxy(t *testing.T) {
	t.Parallel()

	conn, err := NewConnection("https://pve.example.com", true, "", nil)
	require.NoError(t, err)

	transport, ok := conn.httpClient.Transport.(*http.Transport)
	require.True(t, ok)
	require.Positive(t, transport.IdleConnTimeout)
	require.Less(t, transport.IdleConnTimeout, 5*time.Second)
}

func TestStrictShutdownTaskSubject(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		creds Credentials
		want  string
	}{
		{Credentials{UserCredentials: &UserCredentials{Username: "sample@pve"}}, "sample@pve"},
		{Credentials{UserCredentials: &UserCredentials{Username: "sample@pve!worker"}}, ""},
		{Credentials{TicketCredentials: &TicketCredentials{AuthTicket: "PVE:sample@pve!worker:0::"}}, ""},
		{Credentials{TicketCredentials: &TicketCredentials{AuthTicket: "PVE:sample@pve:0::"}}, "sample@pve"},
		{Credentials{TokenCredentials: &TokenCredentials{APIToken: "sample@pve!worker="}}, "sample@pve!worker"},
	} {
		c, err := NewClient(tc.creds, &Connection{})
		require.NoError(t, err)
		require.Equal(t, tc.want, c.(*client).TaskSubject())
	}
}

func TestStrictShutdownReadFailureIsTerminal(t *testing.T) {
	t.Parallel()

	calls := 0
	c := &client{auth: dummyAuthenticator{}, conn: &Connection{endpoint: "https://example.invalid", httpClient: newTestClient(func(req *http.Request) *http.Response {
		calls++
		return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader("{}")), Request: req}
	})}}
	require.Error(t, c.DoRequest(WithoutReadRetries(t.Context()), http.MethodGet, "status", nil, nil))
	require.Equal(t, 1, calls)
}

func TestScopedDeleteAuditDiagnostic(t *testing.T) {
	t.Parallel()

	const denial = "Permission check failed (/vms/101, VM.Audit)"
	for _, tc := range []struct{ status, message string }{
		{"403 Forbidden", "Forbidden (" + denial + ")"},
		{"403 " + denial, denial},
	} {
		response := &http.Response{
			StatusCode: http.StatusForbidden, Status: tc.status,
			Body: io.NopCloser(strings.NewReader(`{"data":null,"message":"Permission check failed (/vms/101, VM.Audit)\n"}`)),
		}
		err := validateResponseCode(response)
		var failure *HTTPError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, http.StatusForbidden, failure.Code)
		require.Equal(t, tc.message, failure.Message)
	}
}

func TestStrictShutdownAcknowledgement(t *testing.T) {
	t.Parallel()

	const ok = `{"data":{"result":{}}}`

	for _, tc := range []struct {
		name   string
		status int
		body   string
		accept bool
	}{
		{"wrapped", 200, ok, true},
		{"whitespace", 200, " \n { \"data\" : { \"result\" : { } } }\t\r\n", true},
		{"empty", 200, "", false},
		{"incomplete", 200, ok[:len(ok)-1], false},
		{"trailing", 200, ok + "!", false},
		{"multiple", 200, ok + "\n" + ok, false},
		{"read-failed-after-object", 200, ok, false},
		{"oversized", 200, ok + strings.Repeat(" ", 4096), false},
		{"accepted", 202, ok, false},
		{"no-content", 204, "", false},
		{"partial", 206, ok, false},
		{"denied", 403, ok, false},
		{"failed", 500, ok, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			calls := 0
			c := &client{auth: dummyAuthenticator{}, conn: &Connection{endpoint: "https://example.invalid", httpClient: newTestClient(func(req *http.Request) *http.Response {
				calls++

				var body io.Reader = strings.NewReader(tc.body)
				if tc.name == "read-failed-after-object" {
					body = io.MultiReader(body, iotest.ErrReader(io.ErrUnexpectedEOF))
				}

				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(body), Request: req}
			})}}

			var ack JSONAcknowledgement

			err := c.DoRequest(t.Context(), http.MethodPost, "agent/ping", nil, &ack)
			if tc.accept {
				require.NoError(t, err)
				// Exact spelling matters. Decoding into a map loses duplicate keys.
				if ack != ok {
					t.Fatal("expected the exact compact ping response")
				}
			} else {
				require.Error(t, err)
			}

			require.Equal(t, 1, calls)
		})
	}
}
