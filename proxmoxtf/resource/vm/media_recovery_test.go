/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package resource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-querystring/query"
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
	installer     bool
	pid           int
	pendingReads  int
	digest        string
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
	if a.digest != "" {
		cfg["digest"] = a.digest
	}

	if a.installer {
		cfg["boot"] = "order=ide2"
		for i := range 3 {
			cfg[fmt.Sprintf("ide%d", i)] = fmt.Sprintf("local:iso/part%d.iso,media=cdrom", i)
		}
	}

	if a.target != "absent" {
		cfg["ide3"] = a.target + ",media=cdrom"
	}

	switch a.fault {
	case "pending":
		if path == base+"config" {
			cfg["boot"] = cfg["boot"].(string) + ";ide3"
		}
	case "virtio", "virtio-row":
		cfg["virtio0"] = cfg["scsi0"]
		delete(cfg, "scsi0")
	case "other-iso":
		cfg["ide0"] = "local:iso/changed.iso,media=cdrom"
	case "other-slot":
		delete(cfg, "ide1")
	case "disk-boot":
		cfg["boot"] = "order=scsi0"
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

		if a.fault == "off" || (a.fault == "late-off" && a.pendingReads > 0) {
			status = "stopped"
			pid = 0
		}

		if a.fault == "pid" || (a.fault == "late-pid" && a.pendingReads > 0) {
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
				item["pending"] = cfg["boot"].(string) + ";ide3"
			}

			if k == "virtio0" && a.fault == "virtio-row" {
				item["value"] = "local-lvm:vm-101-disk-1,size=8G"
			}

			if k == "ide2" && a.fault == "pending-value" {
				item["value"] = "local:iso/other.iso,media=cdrom"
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

func recoveryBinding(t *testing.T, prior string, running bool, diff *terraform.InstanceDiff) *schema.ResourceData {
	t.Helper()

	attrs := map[string]string{
		"id": "101", mkVMID: "101", mkNodeName: "node", mkGenerationID: "generation",
		mkStrictStart: "true", mkStrictShutdown: "true", mkStarted: strconv.FormatBool(running),
		mkRebootAfterUpdate: "false", mkReconcileCDBoot: "false", mkPurgeOnDestroy: "false", mkDeleteUnreferencedDisksOnDestroy: "false",
		"boot_order.#": "1", "boot_order.0": "scsi0", "cdrom.#": "0",
	}

	switch prior {
	case "installer", "shutdown-only", "three":
		attrs[mkStrictStart] = strconv.FormatBool(prior != "shutdown-only")
		attrs["boot_order.0"] = "ide2"

		slots := []int{0, 3, 2, 1}
		if prior == "three" {
			slots = []int{2, 0, 1}
		}

		attrs["cdrom.#"] = strconv.Itoa(len(slots))
		// The changed slot is deliberately not the last list element.
		for i, slot := range slots {
			attrs[fmt.Sprintf("cdrom.%d.interface", i)] = fmt.Sprintf("ide%d", slot)
			attrs[fmt.Sprintf("cdrom.%d.file_id", i)] = fmt.Sprintf("local:iso/part%d.iso", slot)
		}
	case "absent":
	default:
		attrs["cdrom.#"] = "1"
		attrs["cdrom.0.interface"] = "ide3"
		attrs["cdrom.0.file_id"] = prior
	}

	d, err := schema.InternalMap(VM().Schema).Data(&terraform.InstanceState{ID: "101", Attributes: attrs}, diff)
	require.NoError(t, err)

	return d
}

func TestStrictThreeISORejectsLiveSwap(t *testing.T) {
	t.Setenv(shutdownDir, privateGuardDir(t))
	t.Setenv("PROXMOX_VE_TASK_DIR", privateGuardDir(t))
	// This fixture fails the test on any request other than a read.
	client := &mediaReadAPI{t: t, installer: true, pid: 333, target: "absent"}
	config, err := proxmoxtf.NewProviderConfiguration(client, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
	require.NoError(t, err)

	diff := &terraform.InstanceDiff{Attributes: map[string]*terraform.ResourceAttrDiff{
		"cdrom.1.file_id": {Old: "local:iso/part0.iso", New: recoveredISO},
	}}
	d := recoveryBinding(t, "three", true, diff)
	require.True(t, strictTrayChange(d))
	require.True(t, vmUpdate(t.Context(), d, config).HasError())
	require.NoDirExists(t, mediaFence(101))
}

func TestStrictThreeISORecoveryScope(t *testing.T) {
	t.Parallel()

	for _, running := range []bool{true, false} {
		d := recoveryBinding(t, "three", running, nil)
		for _, target := range []string{recoveredISO, "none", "absent"} {
			boot, next := recoveryTransition(d, target)
			if !running && target == "absent" {
				require.Equal(t, "scsi0", boot)
			} else {
				require.Empty(t, boot)
			}

			require.Empty(t, next)
		}
	}
}

func TestStrictMediaRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, prior, target string
		pid                 int
	}{
		{"installer", "installer", "absent", 0},
		{"three", "three", "absent", 0},
		{"swap", "installer", recoveredISO, 333},
		{"add", "absent", "none", 0},
		{"attach", "none", recoveredISO, 333},
		{"eject", recoveredISO, "none", 333},
		{"remove", "none", "absent", 0},
	} {
		faults := []string{"ok", "missing", "duplicate", "foreign", "occupied", "extra", "generation", "boot", "pending", "volume", "effective", "delete", "pid", "start"}

		swap := tc.name == "swap"
		if swap {
			faults = append(faults, "virtio", "virtio-row", "other-iso", "other-slot", "disk-boot", "pending-value", "off", "late-off", "late-pid", "no-change", "not-iso", "empty", "absent")
		}

		for _, fault := range faults {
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

				switch fault {
				case "virtio", "virtio-row":
					values.Set("virtio0", values.Get("scsi0"))
					values.Del("scsi0")
				case "no-change":
					values.Set("ide3", "local:iso/part3.iso")
				case "not-iso":
					values.Set("ide3", "local:iso/disk.raw")
				case "empty":
					values.Set("ide3", "none")
				case "absent":
					values.Set("ide3", "absent")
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
				a := &mediaReadAPI{t: t, pid: tc.pid, target: values.Get("ide3"), fault: fault, installer: swap}
				cfg, err := proxmoxtf.NewProviderConfiguration(a, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
				require.NoError(t, err)
				d := recoveryBinding(t, tc.prior, tc.pid > 0, nil)
				before := d.Get(mkCDROM)
				boot := d.Get(mkBootOrder)
				diags := vmRead(t.Context(), d, cfg)
				ok := fault == "ok" || fault == "virtio"
				require.Equal(t, !ok, diags.HasError(), "%v", diags)

				if fault != "missing" {
					require.DirExists(t, mediaFence(101))
				}

				if !ok {
					require.Equal(t, before, d.Get(mkCDROM))
					require.Equal(t, boot, d.Get(mkBootOrder))

					return
				}

				require.Positive(t, a.pendingReads)

				if swap {
					require.Equal(t, []any{"ide2"}, d.Get(mkBootOrder))
				} else {
					require.Equal(t, []any{"scsi0"}, d.Get(mkBootOrder))
				}

				files, order := cdromFiles(d.Get(mkCDROM).([]any))

				switch {
				case swap:
					require.Equal(t, []string{"ide0", "ide3", "ide2", "ide1"}, order)
					require.Equal(t, map[string]string{"ide0": "local:iso/part0.iso", "ide1": "local:iso/part1.iso", "ide2": "local:iso/part2.iso", "ide3": recoveredISO}, files)
				case tc.target == "absent":
					require.Empty(t, files)
				default:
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
	d := recoveryBinding(t, "none", true, nil)
	require.True(t, vmCreate(t.Context(), d, nil).HasError())
	require.True(t, vmUpdate(t.Context(), d, nil).HasError())
	require.True(t, vmDelete(t.Context(), d, nil).HasError())
}

type installerUpdateAPI struct {
	*mediaReadAPI

	failure       string
	writes, polls int
}

func (*installerUpdateAPI) TaskSubject() string { return "fixture@local!test" }

func (a *installerUpdateAPI) DoRequest(ctx context.Context, method, path string, body, response any) error {
	a.t.Helper()
	const worker = "UPID:node:0000000%d:00000002:00000003:qmconfig:101:fixture@local!test:"
	var data any

	switch {
	case method == "POST":
		require.Equal(a.t, "nodes/node/qemu/101/config", path)
		require.DirExists(a.t, mediaFence(101))

		form, err := query.Values(body)
		require.NoError(a.t, err)

		a.writes++
		switch a.writes {
		case 1:
			require.Equal(a.t, url.Values{"ide3": {"file=" + recoveredISO + ",media=cdrom,"}, "digest": {verifiedDigest}}, form)
			a.target = recoveredISO
			a.fault = "pending"
			a.digest = "second"
		case 2:
			require.Equal(a.t, url.Values{"revert": {"boot"}, "digest": {"second"}}, form)
			a.fault = ""
			a.digest = "final"
		default:
			a.t.Fatal("duplicate dispatch")
		}

		if (a.writes == 1 && a.failure == "lost") || (a.writes == 2 && a.failure == "lost-fix") {
			return errors.New("lost response")
		}

		data = fmt.Sprintf(worker, a.writes)
		switch {
		case a.failure == "reused":
			data = fmt.Sprintf(worker, 1)
		case a.failure == "null" && a.writes == 1, a.failure == "fix-null" && a.writes == 2:
			data = nil
		case a.failure == "empty" && a.writes == 1, a.failure == "fix-empty" && a.writes == 2:
			data = ""
		case a.failure == "foreign" && a.writes == 1, a.failure == "fix-foreign" && a.writes == 2:
			data = strings.Replace(fmt.Sprintf(worker, a.writes), "!test", "!other", 1)
		}
	case strings.HasPrefix(path, "nodes/node/tasks/"):
		require.Equal(a.t, "GET", method)
		upid := fmt.Sprintf(worker, a.writes)
		require.Equal(a.t, "nodes/node/tasks/"+url.PathEscape(upid)+"/status", path)
		a.polls++

		token := "test"
		if (a.failure == "token" && a.writes == 1) || (a.failure == "fix-token" && a.writes == 2) {
			token = "other"
		}

		data = map[string]any{"upid": upid, "node": "node", "id": "101", "type": "qmconfig", "user": "fixture@local", "tokenid": token, "status": "stopped", "exitstatus": "OK"}
	default:
		return a.mediaReadAPI.DoRequest(ctx, method, path, body, response)
	}

	raw, err := json.Marshal(map[string]any{"data": data})
	require.NoError(a.t, err)
	require.NoError(a.t, json.Unmarshal(raw, response))

	return nil
}

func TestStrictInstallerSwapWorkers(t *testing.T) {
	for _, tc := range []struct {
		fault         string
		writes, polls int
	}{
		{"ok", 2, 2},
		{"lost", 1, 0},
		{"lost-fix", 2, 1},
		{"token", 1, 1},
		{"fix-token", 2, 2},
		{"reused", 2, 1},
		{"null", 1, 0},
		{"fix-null", 2, 1},
		{"empty", 1, 0},
		{"fix-empty", 2, 1},
		{"foreign", 1, 0},
		{"fix-foreign", 2, 1},
	} {
		for _, binding := range []string{"installer", "shutdown-only"} {
			t.Run(binding+"/"+tc.fault, func(t *testing.T) {
				t.Setenv(shutdownDir, privateGuardDir(t))
				t.Setenv("PROXMOX_VE_TASK_DIR", privateGuardDir(t))
				const prior = "local:iso/part3.iso"
				client := &installerUpdateAPI{mediaReadAPI: &mediaReadAPI{t: t, installer: true, pid: 333, target: prior}, failure: tc.fault}
				config, err := proxmoxtf.NewProviderConfiguration(client, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
				require.NoError(t, err)

				diff := &terraform.InstanceDiff{Attributes: map[string]*terraform.ResourceAttrDiff{
					"cdrom.1.file_id": {Old: prior, New: recoveredISO},
				}}
				d := recoveryBinding(t, binding, true, diff)
				diags := vmUpdate(t.Context(), d, config)
				require.Equal(t, tc.fault != "ok", diags.HasError(), "%v", diags)
				require.Equal(t, tc.writes, client.writes)
				require.Equal(t, tc.polls, client.polls)

				if tc.fault == "ok" {
					require.NoDirExists(t, mediaFence(101))
					return
				}

				require.DirExists(t, mediaFence(101))
				t.Setenv("PROXMOX_VE_TASK_DIR", privateGuardDir(t))
				require.True(t, vmUpdate(t.Context(), recoveryBinding(t, binding, true, diff), config).HasError())
				require.Equal(t, tc.writes, client.writes)
				require.Equal(t, tc.polls, client.polls)
			})
		}
	}
}
