//go:build acceptance || all

//testacc:tier=heavy
//testacc:resource=vm

/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/stretchr/testify/require"

	"github.com/bpg/terraform-provider-proxmox/utils"
)

func TestAccResourceVMCloneDoesNotReplayFailedWorker(t *testing.T) {
	const template = `
	resource "proxmox_virtual_environment_vm" "template" {
		node_name = "{{.NodeName}}"
		name      = "test-clone-lock-template"
		started   = false
		template  = true

		disk {
			datastore_id = "{{.DatastoreID}}"
			interface    = "scsi0"
			size         = 1
		}
	}
	`

	tests := []struct {
		name  string
		clone string
	}{
		{
			name: "sdk vm",
			clone: `
			resource "proxmox_virtual_environment_vm" "clone" {
				node_name = "{{.NodeName}}"
				name      = "test-clone-lock"
				started   = false

				clone {
					vm_id   = proxmox_virtual_environment_vm.template.vm_id
					full    = true
					retries = 3
				}
			}`,
		},
		{
			name: "framework cloned vm",
			clone: `
			resource "proxmox_cloned_vm" "clone" {
				node_name = "{{.NodeName}}"
				name      = "test-clone-lock"
				started   = false

				clone = {
					source_vm_id = proxmox_virtual_environment_vm.template.vm_id
					full         = true
					retries      = 3
				}
			}`,
		},
	}

	// Non-shared storage is locked with lock_file, shared storage with a cluster-wide cfs_lock. Each lock is held longer
	// than PVE's 10s lock timeout. The clone worker has started, so the client must not submit a second clone.
	storages := []struct {
		name        string
		datastoreID string
		holdLock    string
	}{
		{
			name:        "local storage",
			datastoreID: "local-lvm",
			holdLock:    "flock /var/lock/pve-manager/pve-storage-local-lvm sleep 15",
		},
		{
			name:        "shared storage",
			datastoreID: utils.GetAnyStringEnv("PROXMOX_VE_ACC_NFS_DATASTORE_ID"),
			holdLock: fmt.Sprintf("perl -MPVE::Cluster -e 'PVE::Cluster::cfs_lock_storage(q(%s), 10, sub { sleep 15 })'",
				utils.GetAnyStringEnv("PROXMOX_VE_ACC_NFS_DATASTORE_ID")),
		},
	}

	for _, st := range storages {
		for _, tt := range tests {
			t.Run(st.name+" "+tt.name, func(t *testing.T) {
				if st.datastoreID == "" {
					t.Skip("NFS storage is not available")
				}

				te := InitEnvironment(t)
				receipts := t.TempDir()
				require.NoError(t, os.Chmod(receipts, 0o700))
				t.Setenv("PROXMOX_VE_TASK_DIR", receipts)
				te.AddTemplateVars(map[string]any{"DatastoreID": st.datastoreID})

				resource.Test(t, resource.TestCase{
					ProtoV6ProviderFactories: te.AccProviders,
					Steps: []resource.TestStep{
						{
							Config: te.RenderConfig(template),
						},
						{
							PreConfig: func() {
								te.ExecuteNodeCommands([]string{
									"(nohup " + st.holdLock + " >/dev/null 2>&1 </dev/null &)",
									"sleep 1",
								})
							},
							Config:      te.RenderConfig(template + tt.clone),
							ExpectError: regexp.MustCompile(`(?is)lock.*timeout|timeout.*lock`),
						},
						{Config: te.RenderConfig(template), PlanOnly: true},
					},
				})

				entries, err := os.ReadDir(receipts)
				require.NoError(t, err)

				clones := 0

				for _, entry := range entries {
					data, err := os.ReadFile(filepath.Join(receipts, entry.Name()))
					require.NoError(t, err)

					var result struct {
						Operation string `json:"operation"`
						UPID      string `json:"upid"`
					}

					parts := strings.Split(strings.TrimSpace(string(data)), "\n")
					require.Len(t, parts, 2)
					require.NoError(t, json.Unmarshal([]byte(parts[1]), &result))

					if result.Operation == "clone" {
						clones++

						require.Contains(t, result.UPID, ":qmclone:")

						status, err := te.NodeClient().Tasks().GetTaskStatus(t.Context(), result.UPID)
						require.NoError(t, err)
						require.Equal(t, "stopped", status.Status)
						require.NotEqual(t, "OK", status.ExitCode)
					}
				}

				require.Equal(t, 1, clones)
			})
		}
	}
}
