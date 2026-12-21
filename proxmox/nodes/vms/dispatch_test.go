/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package vms

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bpg/terraform-provider-proxmox/proxmox/api"
)

func dispatchClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()

	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	conn, err := api.NewConnection(server.URL, true, "", nil)
	require.NoError(t, err)
	creds, err := api.NewCredentials("", "", "", "user@pve!token=test", "", "")
	require.NoError(t, err)
	client, err := api.NewClient(creds, conn)
	require.NoError(t, err)

	return &Client{Client: client, VMID: 100, NodeName: "node-a"}
}

// These responses exercise ambiguous proxy failures which cannot be
// produced deterministically by a live PVE server.
func TestVMNoReplay(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		code     int
		dispatch func(*Client) error
	}{
		{"update", 500, func(c *Client) error { return c.UpdateVM(t.Context(), &UpdateRequestBody{}) }},
		{"resize", 500, func(c *Client) error {
			return c.ResizeVMDisk(t.Context(), &ResizeDiskRequestBody{Disk: "scsi0"}).Err()
		}},
		{"start", 596, func(c *Client) error { return c.StartVM(t.Context(), 30).Err() }},
		{"clone", 596, func(c *Client) error { return c.CloneVM(t.Context(), 2, &CloneRequestBody{VMIDNew: 101}).Err() }},
		{"delete", 596, func(c *Client) error { return c.DeleteVM(t.Context(), false, false).Err() }},
		{"create", 403, func(c *Client) error { return c.CreateVM(t.Context(), &CreateRequestBody{VMID: 100}).Err() }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var writes atomic.Int32
			c := dispatchClient(t, func(w http.ResponseWriter, _ *http.Request) {
				n := writes.Add(1)

				msg := "got timeout while waiting for existing worker"
				if tt.code != 500 {
					msg = "can't lock file - got timeout: got no worker upid"
				}

				if n > 1 {
					w.WriteHeader(http.StatusBadRequest)
				} else {
					w.WriteHeader(tt.code)
				}

				assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"message": msg}))
			})
			require.Error(t, tt.dispatch(c))
			assert.EqualValues(t, 1, writes.Load())
		})
	}
}

func TestTaskReadFailuresNeverRepeatCreate(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		code      int
		wantReads int32
		failed    bool
	}{
		{"gateway", http.StatusBadGateway, 2, false},
		{"disconnected", 596, 2, false},
		{"denied", http.StatusForbidden, 1, true},
		{"expired", http.StatusUnauthorized, 1, true},
		{"poll error mentioning lock", 500, 1, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var writes, reads atomic.Int32
			c := dispatchClient(t, func(w http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodPost {
					writes.Add(1)
					assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"data": receiptID}))

					return
				}

				if reads.Add(1) == 1 {
					w.WriteHeader(tt.code)
					assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"message": "can't lock file - got timeout"}))

					return
				}

				assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"upid": receiptID, "status": "stopped", "exitstatus": "OK"}}))
			})
			result := c.CreateVM(t.Context(), &CreateRequestBody{VMID: 100})
			assert.Equal(t, tt.failed, result.Err() != nil)
			assert.EqualValues(t, 1, writes.Load())
			assert.Equal(t, tt.wantReads, reads.Load())
			assert.Equal(t, receiptID, result.UPID())
		})
	}
}

func TestWorkerMismatchDoesNotChangeTaskID(t *testing.T) {
	t.Parallel()
	var writes atomic.Int32
	c := dispatchClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writes.Add(1)
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"data": receiptID}))

			return
		}

		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"upid": "another worker", "status": "stopped", "exitstatus": "OK"}}))
	})
	result := c.CreateVM(t.Context(), &CreateRequestBody{VMID: 100})
	require.ErrorContains(t, result.Err(), "different worker ID")
	assert.Equal(t, receiptID, result.UPID())
	assert.EqualValues(t, 1, writes.Load())
}

// A quick worker may finish during background_delay and produce a null
// response. Only ordinary updates may accept that acknowledgement.
func TestMediaUpdateDispatch(t *testing.T) {
	t.Setenv("PROXMOX_VE_TASK_DIR", t.TempDir())

	for _, strict := range []bool{false, true} {
		var calls atomic.Int32
		c := dispatchClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/api2/json/qemu/100/config", r.URL.Path)
			assert.NoError(t, r.ParseForm())
			assert.Equal(t, "boot", r.PostForm.Get("revert"))
			assert.Equal(t, "next", r.PostForm.Get("digest"))

			if strict {
				assert.False(t, r.Form.Has("background_delay"))
			} else {
				assert.Equal(t, []string{"5"}, r.Form["background_delay"])
			}

			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": nil}))
		})

		body := &UpdateRequestBody{Revert: new("boot"), Digest: new("next")}
		if strict {
			require.Error(t, c.StrictMediaUpdate(t.Context(), body, "user@pve!token"))
		} else {
			id, err := c.UpdateVMAsync(t.Context(), body)
			require.NoError(t, err)
			require.Nil(t, id)
		}

		require.EqualValues(t, 1, calls.Load())
	}
}
