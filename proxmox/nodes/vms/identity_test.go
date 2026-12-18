/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package vms

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bpg/terraform-provider-proxmox/proxmox/api"
)

func TestVMGeneration(t *testing.T) {
	t.Parallel()

	cfg := &GetResponseData{VMGenerationID: new("original")}
	require.NoError(t, cfg.CheckGeneration(""))
	require.ErrorContains(t, cfg.CheckGeneration(UnverifiedGeneration), "unverified")
	require.NoError(t, cfg.CheckGeneration("original"))
	require.Error(t, cfg.CheckGeneration("different"))
	cfg.VMGenerationID = nil
	require.Error(t, cfg.CheckGeneration("original"))
}

func TestAbsenceRequiresThisVM(t *testing.T) {
	t.Parallel()

	c := &Client{NodeName: "node-a", VMID: 100}

	for _, tt := range []struct {
		msg     string
		missing bool
	}{
		{"Configuration file 'nodes/node-a/qemu-server/100.conf' does not exist", true},
		{"Configuration file 'nodes/node-a/qemu-server/101.conf' does not exist", false},
		{"Configuration file 'nodes/node-b/qemu-server/100.conf' does not exist", false},
		{"storage 'missing' does not exist", false},
		{"configuration unavailable", false},
		{"No such file or directory", false},
	} {
		err := errors.Join(api.ErrResourceDoesNotExist, &api.HTTPError{Code: 500, Message: tt.msg})
		require.Equal(t, tt.missing, c.IsAbsent(err))
	}
}

func TestDeleteRequiresStoppedBoundVM(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		expected string
		config   map[string]any
		status   map[string]any
	}{
		{"reused", "old", map[string]any{"vmgenid": "new"}, nil},
		{"unverified", "", map[string]any{"vmgenid": "new"}, nil},
		{"missing generation", "old", map[string]any{}, nil},
		{"locked", "old", map[string]any{"vmgenid": "old", "lock": "create"}, nil},
		{"running", "old", nil, map[string]any{"vmid": 100, "status": "running"}},
		{"wrong id", "old", nil, map[string]any{"vmid": 101, "status": "stopped"}},
		{"no id", "old", nil, map[string]any{"status": "stopped"}},
		{"late lock", "old", nil, map[string]any{"vmid": 100, "status": "stopped", "lock": "backup"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var mutations atomic.Int32
			c := dispatchClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					mutations.Add(1)
					w.WriteHeader(http.StatusForbidden)

					return
				}

				data := tt.config
				if data == nil {
					data = map[string]any{"vmgenid": "old"}
				}

				if strings.HasSuffix(r.URL.Path, "/status/current") {
					data = tt.status
				}

				assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": data}))
			})
			require.Error(t, c.DeleteStoppedVM(t.Context(), tt.expected, false, false).Err())
			require.Zero(t, mutations.Load())
		})
	}
}

func TestDeleteRequiresConfirmation(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name    string
		code    int
		missing bool
	}{
		{"verified", http.StatusInternalServerError, true},
		{"access lost", http.StatusForbidden, false},
		{"bare 404", http.StatusNotFound, false},
		{"still present", http.StatusOK, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			const id = "UPID:node-a:00000001:00000002:6300ABCD:qmdestroy:100:test@pve!test:"
			var mutations atomic.Int32
			c := dispatchClient(t, func(w http.ResponseWriter, r *http.Request) {
				result := map[string]any{"data": map[string]string{"vmgenid": "old"}}

				switch {
				case r.Method == http.MethodDelete:
					mutations.Add(1)
					assert.Equal(t, "0", r.URL.Query().Get("purge"))
					assert.Equal(t, "0", r.URL.Query().Get("destroy-unreferenced-disks"))

					result["data"] = id
				case strings.HasSuffix(r.URL.Path, "/status/current"):
					result["data"] = map[string]any{"vmid": 100, "status": "stopped"}
				case strings.Contains(r.URL.Path, "/tasks/"):
					result["data"] = map[string]string{"upid": id, "status": "stopped", "exitstatus": "OK"}
				case mutations.Load() == 1 && tt.code != http.StatusOK:
					w.WriteHeader(tt.code)

					result = map[string]any{"message": "access unavailable"}
					if tt.missing {
						result["message"] = "Configuration file 'nodes/node-a/qemu-server/100.conf' does not exist"
					}
				}

				assert.NoError(t, json.NewEncoder(w).Encode(result))
			})
			result := c.DeleteStoppedVM(t.Context(), "old", false, false)
			require.Equal(t, id, result.UPID())
			require.EqualValues(t, 1, mutations.Load())
			require.Equal(t, tt.missing, result.Err() == nil, "%v", result.Err())
		})
	}
}
