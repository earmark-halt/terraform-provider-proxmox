/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package resource

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/stretchr/testify/require"

	"github.com/bpg/terraform-provider-proxmox/proxmox/api"
	"github.com/bpg/terraform-provider-proxmox/proxmox/cluster"
	"github.com/bpg/terraform-provider-proxmox/proxmoxtf"
)

const (
	recoveredISO   = "local:iso/data.iso"
	verifiedDigest = "0123456789abcdef0123456789abcdef01234567"
)

type mediaReadAPI struct {
	api.Client

	t             *testing.T
	target, fault string
	pid           int
	pendingReads  int
}

func (*mediaReadAPI) TaskSubject() string { return "fixture@local" }

func (a *mediaReadAPI) DoRequest(_ context.Context, method, path string, _, response any) error {
	a.t.Helper()
	require.Equal(a.t, "GET", method)
	const base = "nodes/node/qemu/101/"

	cfg := map[string]any{
		"digest": verifiedDigest, "vmgenid": "generation", "boot": "order=scsi0",
		"scsi0": "local-lvm:vm-101-disk-0,size=8G",
	}
	if a.target != "absent" {
		cfg["ide3"] = a.target + ",media=cdrom"
	}

	switch a.fault {
	case "foreign":
		cfg["ide3"] = "local:iso/other.iso,media=cdrom"
	case "occupied":
		cfg["ide3"] = "local-lvm:vm-101-disk-1,size=4G"
	case "extra":
		cfg["ide2"] = "none,media=cdrom"
	case "generation":
		cfg["vmgenid"] = "other"
	case "boot":
		cfg["boot"] = "order=scsi0;ide3"
	case "volume":
		cfg["scsi0"] = "local-lvm:vm-101-disk-2,size=8G"
	case "effective":
		if path == base+"config" {
			cfg["memory"] = 8192
		}
	}

	var data any

	switch path {
	case "cluster/resources":
		data = []any{map[string]any{"vmid": 101, "node": "node", "type": "qemu"}}
	case base + "status/current":
		status := "stopped"

		pid := a.pid
		if pid > 0 {
			status = "running"
		}

		if a.fault == "pid" {
			pid++
		}

		data = map[string]any{"status": status, "pid": pid, "uptime": 100, "vmid": 101}
	case base + "config", base + "config?current=1":
		data = cfg
	case base + "pending":
		a.pendingReads++

		rows := make([]map[string]any, 0, len(cfg))
		for k, v := range cfg {
			item := map[string]any{"key": k, "value": v}
			if k == "boot" && a.fault == "pending" {
				item["pending"] = "order=scsi0;ide3"
			}

			if k == "scsi0" && a.fault == "delete" {
				item["delete"] = 1
			}

			rows = append(rows, item)
		}

		data = rows
	default:
		a.t.Fatalf("unexpected read %s", path)
	}

	raw, err := json.Marshal(map[string]any{"data": data})
	require.NoError(a.t, err)

	require.NoError(a.t, json.Unmarshal(raw, response))

	return nil
}

func recoveryBinding(t *testing.T, prior string, running bool) *schema.ResourceData {
	t.Helper()

	attrs := map[string]string{
		"id": "101", mkVMID: "101", mkNodeName: "node", mkGenerationID: "generation",
		mkStrictStart: "true", mkStrictShutdown: "true", mkStarted: strconv.FormatBool(running),
		mkRebootAfterUpdate: "false", mkReconcileCDBoot: "false", mkPurgeOnDestroy: "false", mkDeleteUnreferencedDisksOnDestroy: "false",
		"boot_order.#": "1", "boot_order.0": "scsi0", "cdrom.#": "0",
	}

	switch prior {
	case "installer":
		attrs["boot_order.0"] = "ide2"

		attrs["cdrom.#"] = "4"
		for i := range 4 {
			attrs[fmt.Sprintf("cdrom.%d.interface", i)] = fmt.Sprintf("ide%d", i)
			attrs[fmt.Sprintf("cdrom.%d.file_id", i)] = fmt.Sprintf("local:iso/part%d.iso", i)
		}
	case "absent":
	default:
		attrs["cdrom.#"] = "1"
		attrs["cdrom.0.interface"] = "ide3"
		attrs["cdrom.0.file_id"] = prior
	}

	d, err := schema.InternalMap(VM().Schema).Data(&terraform.InstanceState{ID: "101", Attributes: attrs}, nil)
	require.NoError(t, err)

	return d
}

func TestStrictMediaRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, prior, target string
		pid                 int
	}{
		{"installer", "installer", "absent", 0},
		{"add", "absent", "none", 0},
		{"attach", "none", recoveredISO, 333},
		{"eject", recoveredISO, "none", 333},
		{"remove", "none", "absent", 0},
	} {
		for _, fault := range []string{"ok", "missing", "duplicate", "foreign", "occupied", "extra", "generation", "boot", "pending", "volume", "effective", "delete", "pid", "start"} {
			t.Run(tc.name+"/"+fault, func(t *testing.T) {
				t.Setenv(shutdownDir, privateGuardDir(t))
				t.Setenv("PROXMOX_VE_TASK_DIR", privateGuardDir(t))

				values := url.Values{
					"node": {"node"}, "vmid": {"101"}, "vmgenid": {"generation"}, "digest": {verifiedDigest},
					"scsi0": {"local-lvm:vm-101-disk-0"}, "pid": {strconv.Itoa(tc.pid)}, "ide3": {tc.target},
				}
				if tc.pid != 0 {
					values.Set("min_uptime", "90")
				}

				if fault == "duplicate" {
					values.Add("ide3", tc.target)
				}

				if fault == "start" {
					require.NoError(t, os.Mkdir(startFence(101), 0o700))
				}

				if fault != "missing" {
					require.NoError(t, os.Mkdir(mediaFence(101), 0o700))
				}

				t.Setenv(mediaRecoveryEnv, values.Encode())
				a := &mediaReadAPI{t: t, pid: tc.pid, target: tc.target, fault: fault}
				cfg, err := proxmoxtf.NewProviderConfiguration(a, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
				require.NoError(t, err)
				d := recoveryBinding(t, tc.prior, tc.pid > 0)
				before := d.Get(mkCDROM)
				diags := vmRead(t.Context(), d, cfg)
				require.Equal(t, fault != "ok", diags.HasError(), "%v", diags)

				if fault != "missing" {
					require.DirExists(t, mediaFence(101))
				}

				if fault != "ok" {
					require.Equal(t, before, d.Get(mkCDROM))
					return
				}

				require.Positive(t, a.pendingReads)
				require.Equal(t, []any{"scsi0"}, d.Get(mkBootOrder))

				files, _ := cdromFiles(d.Get(mkCDROM).([]any))
				if tc.target == "absent" {
					require.Empty(t, files)
				} else {
					require.Equal(t, map[string]string{"ide3": tc.target}, files)
				}

				require.Equal(t, tc.pid > 0, d.Get(mkStarted))
				require.Equal(t, true, d.Get(mkStrictStart))
				require.Equal(t, true, d.Get(mkStrictShutdown))
				require.Equal(t, false, d.Get(mkPurgeOnDestroy))
				require.Equal(t, false, d.Get(mkDeleteUnreferencedDisksOnDestroy))
				require.Error(t, checkShutdownFence(d, 101))
			})
		}
	}
}

func TestStrictMediaRecoveryBlocksWrites(t *testing.T) {
	t.Setenv(mediaRecoveryEnv, "")
	d := recoveryBinding(t, "none", true)
	require.True(t, vmCreate(t.Context(), d, nil).HasError())
	require.True(t, vmUpdate(t.Context(), d, nil).HasError())
	require.True(t, vmDelete(t.Context(), d, nil).HasError())
}
