//go:build acceptance || all

//testacc:tier=light
//testacc:resource=vm

/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/stretchr/testify/require"
)

// Each create and destroy receipt must identify a task on the owner node,
// including when no provider logs are enabled.
func TestAccResourceVMTaskReceipts(t *testing.T) {
	for _, typ := range []string{"proxmox_virtual_environment_vm", "proxmox_vm"} {
		t.Run(typ, func(t *testing.T) {
			te := InitEnvironment(t)
			dir := t.TempDir()
			require.NoError(t, os.Chmod(dir, 0o700))
			t.Setenv("PROXMOX_VE_TASK_DIR", dir)

			arguments := ""
			if typ == "proxmox_virtual_environment_vm" {
				arguments = "started = false\n on_boot = false"
			}

			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: te.AccProviders,
				Steps: []resource.TestStep{{
					Config: te.RenderConfig(`
             resource "` + typ + `" "test" {
               node_name = "{{.NodeName}}"
               name = "test-receipts"
               ` + arguments + `
             }`),
				}},
			})

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)

			operations := map[string]int{}
			ids := map[int]bool{}

			for _, entry := range entries {
				var record struct {
					RequestID    string `json:"request_id"`
					Operation    string `json:"operation"`
					Status       string `json:"status"`
					ResourceType string `json:"resource_type"`
					VMID         int    `json:"vmid"`
					Node         string `json:"node"`
					UPID         string `json:"upid"`
				}

				body, err := os.ReadFile(filepath.Join(dir, entry.Name()))
				require.NoError(t, err)

				lines := strings.Split(strings.TrimSpace(string(body)), "\n")
				require.Len(t, lines, 2)
				require.NoError(t, json.Unmarshal([]byte(lines[0]), &record))
				require.Equal(t, "pending", record.Status)
				require.Empty(t, record.UPID)

				id := record.RequestID
				require.NoError(t, json.Unmarshal([]byte(lines[1]), &record))
				require.Equal(t, id, record.RequestID)
				require.Equal(t, typ, record.ResourceType)
				require.Equal(t, te.NodeClient().NodeName, record.Node)

				ids[record.VMID] = true
				operations[record.Operation]++

				if record.Operation == "create" || record.Operation == "delete" {
					require.Equal(t, "accepted", record.Status)
					require.NotEmpty(t, record.UPID)

					status, err := te.NodeClient().Tasks().GetTaskStatus(t.Context(), record.UPID)
					require.NoError(t, err)
					require.Equal(t, "OK", status.ExitCode)
				}
			}

			require.Equal(t, 1, operations["create"])
			require.Equal(t, 1, operations["delete"])
			require.Zero(t, operations["start"])
			require.Len(t, ids, 1)
		})
	}
}
