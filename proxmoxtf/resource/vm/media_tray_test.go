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
	"testing"

	"github.com/google/go-querystring/query"
	"github.com/hashicorp/go-cty/cty"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/stretchr/testify/require"

	"github.com/bpg/terraform-provider-proxmox/proxmox/api"
	"github.com/bpg/terraform-provider-proxmox/proxmox/cluster"
	"github.com/bpg/terraform-provider-proxmox/proxmoxtf"
)

const fixtureTray = "none"

type trayAPI struct {
	api.Client

	t         *testing.T
	attached  bool
	installer int
	running   bool
	pings     int
	fault     string
	writes    int
}

func (*trayAPI) TaskSubject() string { return "fixture@local" }

func (a *trayAPI) DoRequest(_ context.Context, method, path string, body, response any) error {
	a.t.Helper()
	const base = "nodes/node/qemu/101/"
	const worker = "UPID:node:00000001:00000002:00000003:qmconfig:101:fixture@local:"
	const scsi = "local-lvm:vm-101-disk-0,size=8G"
	cfg := map[string]any{"digest": "before", "vmgenid": "generation", "boot": "order=scsi0", "scsi0": scsi}

	memoryPending := a.fault == "memory" || a.pings > 0
	if a.fault == "memory" || a.fault == "after-ping" {
		cfg["agent"] = "1"

		cfg["memory"] = 4096
		if memoryPending {
			cfg["digest"] = "changed"
			if path == base+"config" {
				cfg["memory"] = 8192
			}
		}
	}

	if a.attached && a.installer > 0 {
		cfg["boot"] = "order=ide2"
		for i := range a.installer {
			cfg[fmt.Sprintf("ide%d", i)] = fmt.Sprintf("local:iso/part%d.iso,media=cdrom", i)
		}
	} else if a.attached {
		cfg["ide3"] = fixtureTray + ",media=cdrom"
	}

	if a.fault == "foreign" {
		cfg["ide0"] = "local:iso/other.iso,media=cdrom"
	}

	if a.fault == "occupied" {
		cfg["ide3"] = "local-lvm:vm-101-disk-1,size=2G"
	}

	pid := 0

	if a.writes > 0 {
		cfg["digest"] = "after"

		switch a.fault {
		case "pid":
			pid++
		case "generation":
			cfg["vmgenid"] = "other"
		case "boot":
			cfg["boot"] = "order=scsi0;ide3"
		}
	}
	var data any

	switch method + " " + path {
	case "GET " + base + "status/current":
		data = map[string]any{"status": "stopped", "vmid": 101, "pid": pid, "uptime": 0}
		if a.fault == "wrong-id" || a.fault == "post-id" && a.writes > 0 {
			data.(map[string]any)["vmid"] = 102
		}

		if a.running {
			data = map[string]any{"status": "running", "vmid": 101, "pid": 333, "uptime": 90}
		}
	case "POST " + base + "agent/ping":
		a.pings++
		data = map[string]any{"result": map[string]any{}}
	case "GET " + base + "config", "GET " + base + "config?current=1":
		if a.fault == "pending" && a.writes > 0 && path == base+"config" {
			cfg["boot"] = "order=scsi0;ide3"
		}

		data = cfg
	case "GET " + base + "pending":
		items := make([]map[string]any, 0, len(cfg))

		for k, v := range cfg {
			item := map[string]any{"key": k, "value": v}
			if k == "boot" && a.writes > 0 && a.fault == "pending" {
				item["pending"] = "order=scsi0;ide3"
			}

			if k == "memory" && memoryPending {
				item["value"] = "4096"
				item["pending"] = "8192"
			}

			items = append(items, item)
		}

		data = items
	case "POST " + base + "config":
		require.DirExists(a.t, mediaFence(101))
		a.writes++
		require.Equal(a.t, 1, a.writes)

		got, err := query.Values(body)
		require.NoError(a.t, err)

		want := url.Values{"digest": {"before"}}

		switch {
		case a.installer > 0:
			want.Set("delete", "ide0,ide1,ide2,ide3")

			if a.installer == 3 {
				want.Set("delete", "ide0,ide1,ide2")
			}

			want.Set("boot", "order=scsi0")
		case a.attached:
			want.Set("delete", "ide3")
		default:
			want.Set("ide3", "file="+fixtureTray+",media=cdrom,")
		}

		require.Equal(a.t, want, got)

		a.attached = !a.attached
		if a.fault == "lost" {
			return errors.New("lost config response")
		}

		if a.fault != "null" {
			data = worker
		}
	case "GET nodes/node/tasks/" + url.PathEscape(worker) + "/status":
		data = map[string]any{"upid": worker, "node": "node", "id": "101", "type": "qmconfig", "user": "fixture@local", "status": "stopped", "exitstatus": "OK"}
	default:
		a.t.Fatalf("unexpected request %s %s", method, path)
	}

	raw, err := json.Marshal(map[string]any{"data": data})
	require.NoError(a.t, err)
	require.NoError(a.t, json.Unmarshal(raw, response))

	return nil
}

func trayUpdate(t *testing.T, detach bool, fault string) *schema.ResourceData {
	t.Helper()

	state := &terraform.InstanceState{ID: "101", Attributes: map[string]string{
		"id": "101", mkVMID: "101", mkNodeName: "node", mkGenerationID: "generation", mkStarted: "false",
		mkStrictStart: "true", mkStrictShutdown: "true", mkRebootAfterUpdate: "false", mkRebootAfterCreation: "false", mkStopOnDestroy: "false",
		"boot_order.#": "1", "boot_order.0": "scsi0", "cdrom.#": "0",
	}}
	slot, file := "ide3", fixtureTray

	switch fault {
	case "running":
		state.Attributes[mkStarted] = "true"
	case "loaded":
		file = "local:iso/data.iso"
	case "disk":
		file = "local:vm-101-disk-0"
	case "reboot":
		state.Attributes[mkRebootAfterUpdate] = "true"
	case "mixed":
		state.Attributes[mkStarted] = "true"
	}

	diff := &terraform.InstanceDiff{Attributes: map[string]*terraform.ResourceAttrDiff{
		"cdrom.#": {Old: "0", New: "1"}, "cdrom.0.interface": {New: slot}, "cdrom.0.file_id": {New: file},
	}}
	if fault == "mixed" {
		diff.Attributes[mkStarted] = &terraform.ResourceAttrDiff{Old: "true", New: "false"}
	}

	if detach {
		for key, change := range diff.Attributes {
			state.Attributes[key] = change.New
			change.Old, change.New = change.New, change.Old
			change.NewRemoved = key != "cdrom.#"
		}
	}

	if fault != "computed" {
		diff.RawConfig = cty.ObjectVal(map[string]cty.Value{mkBootOrder: cty.ListVal([]cty.Value{cty.StringVal("scsi0")})})
	}

	d, err := schema.InternalMap(VM().Schema).Data(state, diff)
	require.NoError(t, err)

	return d
}

func TestStrictShutdownEmptyTray(t *testing.T) {
	for _, direction := range []string{"add", "remove"} {
		detach := direction == "remove"
		for _, fault := range []string{"ok", "lost", "boot", "pending", "pid", "generation", "occupied", "running", "loaded", "disk", "computed", "mixed", "reboot"} {
			t.Run(direction+"/"+fault, func(t *testing.T) {
				t.Setenv(shutdownDir, privateGuardDir(t))
				t.Setenv("PROXMOX_VE_TASK_DIR", privateGuardDir(t))
				a := &trayAPI{t: t, attached: detach, fault: fault}
				cfg, err := proxmoxtf.NewProviderConfiguration(a, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
				require.NoError(t, err)
				d := trayUpdate(t, detach, fault)
				diags := vmUpdate(t.Context(), d, cfg)
				require.Equal(t, fault == "ok", !diags.HasError(), "%v", diags)

				switch fault {
				case "ok":
					require.Equal(t, 1, a.writes)
					require.Equal(t, !detach, a.attached)
					require.NoDirExists(t, mediaFence(101))

					files, _ := cdromFiles(d.Get(mkCDROM).([]any))
					require.Equal(t, !detach, files["ide3"] == fixtureTray)
				case "lost", "boot", "pending", "pid", "generation":
					require.DirExists(t, mediaFence(101))
					t.Setenv("PROXMOX_VE_TASK_DIR", privateGuardDir(t))
					require.True(t, vmUpdate(t.Context(), trayUpdate(t, detach, fault), cfg).HasError())
					require.Equal(t, 1, a.writes)
				default:
					require.Zero(t, a.writes)
					require.NoDirExists(t, mediaFence(101))
				}
			})
		}
	}
}

func TestStrictInstallerRemoval(t *testing.T) {
	for _, count := range []int{3, 4} {
		for _, fault := range []string{
			"ok", "lost", "boot", "pending", "null", "wrong-id", "post-id", "foreign", "duplicate",
			"wrong-slot", "wrong-order", "empty", "occupied", "start", "shutdown", "other", "default-reboot-policy",
		} {
			t.Run(fmt.Sprintf("%d/%s", count, fault), func(t *testing.T) {
				t.Setenv(shutdownDir, privateGuardDir(t))
				t.Setenv("PROXMOX_VE_TASK_DIR", privateGuardDir(t))
				a := &trayAPI{t: t, attached: true, installer: count, fault: fault}
				cfg, err := proxmoxtf.NewProviderConfiguration(a, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
				require.NoError(t, err)

				attrs := map[string]string{
					"id": "101", mkVMID: "101", mkNodeName: "node", mkGenerationID: "generation", mkStarted: "false",
					mkStrictStart: "true", mkStrictShutdown: "true", mkRebootAfterUpdate: "false",
					"boot_order.#": "1", "boot_order.0": "ide2", "cdrom.#": fmt.Sprint(count),
				}
				diff := &terraform.InstanceDiff{
					RawConfig: cty.ObjectVal(map[string]cty.Value{mkBootOrder: cty.ListVal([]cty.Value{cty.StringVal("scsi0")})}),
					Attributes: map[string]*terraform.ResourceAttrDiff{
						"cdrom.#": {Old: fmt.Sprint(count), New: "0"}, "boot_order.0": {Old: "ide2", New: "scsi0"},
					},
				}

				for i := range count {
					for key, value := range map[string]string{"interface": fmt.Sprintf("ide%d", i), "file_id": fmt.Sprintf("local:iso/part%d.iso", i)} {
						path := fmt.Sprintf("cdrom.%d.%s", i, key)
						attrs[path] = value
						diff.Attributes[path] = &terraform.ResourceAttrDiff{Old: value, NewRemoved: true}
					}
				}

				switch fault {
				case "duplicate":
					attrs["cdrom.0.interface"] = "ide1"
				case "wrong-slot":
					attrs["cdrom.0.interface"] = "sata0"
				case "empty":
					attrs["cdrom.0.file_id"] = "none"
				case "wrong-order":
					attrs["boot_order.0"] = "ide1"
					diff.Attributes["boot_order.0"].Old = "ide1"
				case "start":
					diff.Attributes[mkStarted] = &terraform.ResourceAttrDiff{Old: "false", New: "true"}
				case "shutdown":
					attrs[mkStarted] = "true"
					diff.Attributes[mkStarted] = &terraform.ResourceAttrDiff{Old: "true", New: "false"}
				case "other":
					diff.Attributes[mkName] = &terraform.ResourceAttrDiff{New: "other"}
				case "default-reboot-policy":
					attrs[mkRebootAfterUpdate] = "true"
				}

				d, err := schema.InternalMap(VM().Schema).Data(&terraform.InstanceState{ID: "101", Attributes: attrs}, diff)
				require.NoError(t, err)
				require.True(t, strictTrayChange(d))

				diags := vmUpdate(t.Context(), d, cfg)

				switch fault {
				case "ok", "default-reboot-policy":
					require.False(t, diags.HasError(), "%v", diags)
					require.Equal(t, 1, a.writes)
					require.Empty(t, d.Get(mkCDROM))
					require.NoDirExists(t, mediaFence(101))
				case "lost", "boot", "pending", "null", "post-id":
					require.True(t, diags.HasError())
					require.Equal(t, 1, a.writes)
					require.DirExists(t, mediaFence(101))
				default:
					require.True(t, diags.HasError())
					require.Zero(t, a.writes)
				}
			})
		}
	}
}

func TestStrictPowerPendingMemory(t *testing.T) {
	for _, tc := range []struct {
		name      string
		running   bool
		afterPing bool
	}{
		{"start", false, false},
		{"shutdown", true, false},
		{"shutdown-after-ping", true, true},
	} {
		for _, attached := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ide3=%t", tc.name, attached), func(t *testing.T) {
				t.Setenv(shutdownDir, privateGuardDir(t))
				t.Setenv("PROXMOX_VE_TASK_DIR", privateGuardDir(t))

				a := &trayAPI{t: t, attached: attached, running: tc.running, fault: "memory"}
				if tc.afterPing {
					a.fault = "after-ping"
				}

				cfg, err := proxmoxtf.NewProviderConfiguration(a, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
				require.NoError(t, err)

				attrs := map[string]string{
					"id": "101", mkVMID: "101", mkNodeName: "node", mkGenerationID: "generation", mkStarted: fmt.Sprint(tc.running),
					mkStrictStart: "true", mkStrictShutdown: "true", mkReconcileCDBoot: "false", mkRebootAfterUpdate: "false",
					mkTimeoutStartVM: "10", mkTimeoutShutdownVM: "10", "boot_order.#": "1", "boot_order.0": "scsi0", "cdrom.#": "0",
				}
				if attached {
					attrs["cdrom.#"] = "1"
					attrs["cdrom.0.interface"] = "ide3"
					attrs["cdrom.0.file_id"] = "none"
				}

				diff := &terraform.InstanceDiff{Attributes: map[string]*terraform.ResourceAttrDiff{
					mkStarted: {Old: attrs[mkStarted], New: fmt.Sprint(!tc.running)},
				}}
				d, err := schema.InternalMap(VM().Schema).Data(&terraform.InstanceState{ID: "101", Attributes: attrs}, diff)
				require.NoError(t, err)
				diags := vmUpdate(t.Context(), d, cfg)
				require.True(t, diags.HasError())
				require.Contains(t, diags[0].Summary, "unrelated pending VM change")
				require.Zero(t, a.writes)

				if tc.afterPing {
					require.Equal(t, 1, a.pings)
					require.DirExists(t, shutdownFence(101))
				} else {
					require.Zero(t, a.pings)
					require.NoDirExists(t, shutdownFence(101))
				}

				require.NoDirExists(t, startFence(101))
			})
		}
	}
}
