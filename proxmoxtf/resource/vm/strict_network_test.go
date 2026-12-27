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
	"strings"
	"testing"

	"github.com/google/go-querystring/query"
	"github.com/hashicorp/go-cty/cty"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/stretchr/testify/require"

	"github.com/bpg/terraform-provider-proxmox/proxmox/api"
	"github.com/bpg/terraform-provider-proxmox/proxmox/cluster"
	"github.com/bpg/terraform-provider-proxmox/proxmoxtf"
	"github.com/bpg/terraform-provider-proxmox/proxmoxtf/resource/vm/network"
)

const (
	testNetMAC    = "02:00:00:00:01:01"
	testNetCard   = "virtio=" + testNetMAC + ",bridge=br-test,firewall=1"
	testNetTask   = "UPID:node:00000001:00000002:00000003:qmconfig:101:fixture@local!test:"
	testNetBefore = "1111111111111111111111111111111111111111"
	testNetAfter  = "2222222222222222222222222222222222222222"
)

type strictNetworkAPI struct {
	api.Client

	t             *testing.T
	remove        bool
	fault         string
	writes, polls int
}

func (*strictNetworkAPI) TaskSubject() string { return "fixture@local!test" }

func (a *strictNetworkAPI) DoRequest(_ context.Context, method, path string, body, response any) error {
	t := a.t
	t.Helper()
	const base = "nodes/node/qemu/101/"

	cfg := map[string]any{"digest": testNetBefore, "vmgenid": "generation", "boot": "order=scsi0", "scsi0": "local-lvm:vm-101-disk-0,size=8G"}
	if a.remove == (a.writes == 0) {
		cfg["net0"] = testNetCard
	}

	if a.writes > 0 {
		cfg["digest"] = testNetAfter

		switch a.fault {
		case "boot":
			cfg["boot"] = "order=scsi0;net0"
		case "disk":
			cfg["scsi0"] = "local-lvm:vm-101-disk-2,size=8G"
		case "other":
			cfg["net1"] = testNetCard
		}
	}

	switch a.fault {
	case "foreign":
		cfg["net0"] = strings.Replace(testNetCard, "br-test", "other", 1)
	case "second":
		cfg["net1"] = testNetCard
	case "tag":
		cfg["net0"] = testNetCard + ",tag=2"
	case "ambiguous":
		cfg["net0"] = testNetCard + ",bridge=br-test"
	case "generation":
		cfg["vmgenid"] = "other"
	}
	var data any

	switch method + " " + path {
	case "GET cluster/resources":
		data = []any{map[string]any{"vmid": 101, "node": "node", "type": "qemu"}}
	case "GET " + base + "config", "GET " + base + "config?current=1":
		if a.fault == "current" && path == base+"config?current=1" {
			cfg["memory"] = 4096
		}

		data = cfg
	case "GET " + base + "status/current":
		data = map[string]any{"vmid": 101, "status": "stopped", "pid": 0}
		if a.fault == "running" || a.fault == "restart" && a.writes > 0 {
			data = map[string]any{"vmid": 101, "status": "running", "pid": 123}
		}
	case "GET " + base + "pending":
		rows := make([]map[string]any, 0, len(cfg))
		for k, v := range cfg {
			if k == "digest" {
				continue
			}

			row := map[string]any{"key": k, "value": v}
			if k == "boot" && (a.fault == "pending" || a.fault == "deferred" && a.writes > 0) {
				row["pending"] = "order=scsi0;net0"
			}

			rows = append(rows, row)
		}

		data = rows
	case "POST " + base + "config":
		require.FileExists(t, networkFence(101))

		a.writes++
		require.Equal(t, 1, a.writes)

		got, err := query.Values(body)
		require.NoError(t, err)

		want := url.Values{"digest": {testNetBefore}}
		if a.remove {
			want.Set("delete", "net0")
		} else {
			want.Set("net0", "model=virtio,bridge=br-test,firewall=1,macaddr="+testNetMAC)
		}

		require.Equal(t, want, got)

		if a.fault == "lost" {
			return errors.New("lost response")
		}

		if a.fault != "null" {
			data = testNetTask
		}
	case "GET nodes/node/tasks/" + url.PathEscape(testNetTask) + "/status":
		a.polls++

		result := map[string]any{
			"upid": testNetTask, "node": "node", "id": "101", "type": "qmconfig",
			"user": "fixture@local", "tokenid": "test", "status": "stopped", "exitstatus": "OK",
		}
		if a.fault == "token" {
			result["tokenid"] = "other"
		}

		if a.fault == "failed" {
			result["exitstatus"] = "failed"
		}

		data = result
	default:
		t.Fatalf("unexpected request %s %s", method, path)
	}

	raw, err := json.Marshal(map[string]any{"data": data})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, response))

	return nil
}

func netBindingFixture(t *testing.T, remove, plan bool) *schema.ResourceData {
	t.Helper()

	attrs := map[string]string{
		"id": "101", mkVMID: "101", mkNodeName: "node", mkGenerationID: "generation", mkStarted: "false", mkStrictStart: "true", mkStrictShutdown: "true",
		mkRebootAfterUpdate: "false", mkRebootAfterCreation: "false", mkStopOnDestroy: "false",
		"boot_order.#": "1", "boot_order.0": "scsi0", "cdrom.#": "0", "network_device.#": "0",
	}
	block := cty.ObjectVal(map[string]cty.Value{"bridge": cty.StringVal("br-test"), "mac_address": cty.StringVal(testNetMAC), "firewall": cty.True})
	raw := cty.ListVal([]cty.Value{block})
	diff := &terraform.InstanceDiff{Attributes: map[string]*terraform.ResourceAttrDiff{"network_device.#": {Old: "0", New: "1"}}}

	if remove {
		attrs["network_device.#"] = "1"
		raw = cty.ListValEmpty(block.Type())
		diff.Attributes["network_device.#"] = &terraform.ResourceAttrDiff{Old: "1", New: "0"}
	}

	for field, value := range map[string]string{
		"model": "virtio", "bridge": "br-test", "mac_address": testNetMAC, "firewall": "true", "enabled": "true",
		"queues": "0", "mtu": "0", "rate_limit": "0", "vlan_id": "0",
	} {
		name := "network_device.0." + field
		if remove {
			attrs[name] = value
			diff.Attributes[name] = &terraform.ResourceAttrDiff{Old: value, NewRemoved: true}
		} else {
			diff.Attributes[name] = &terraform.ResourceAttrDiff{New: value}
		}
	}

	diff.RawConfig = cty.ObjectVal(map[string]cty.Value{network.MkNetworkDevice: raw, mkBootOrder: cty.ListVal([]cty.Value{cty.StringVal("scsi0")})})
	if !plan {
		diff = nil
	}

	d, err := schema.InternalMap(VM().Schema).Data(&terraform.InstanceState{ID: "101", Attributes: attrs}, diff)
	require.NoError(t, err)

	return d
}

func TestStrictNetworkUpdate(t *testing.T) {
	for _, remove := range []bool{false, true} {
		for _, fault := range []string{
			"ok", "foreign", "tag", "ambiguous", "second", "current", "generation", "pending", "running",
			"lost", "null", "token", "failed", "boot", "deferred", "other", "disk", "restart",
		} {
			t.Run(fmt.Sprintf("remove=%t/%s", remove, fault), func(t *testing.T) {
				t.Setenv(shutdownDir, privateGuardDir(t))
				t.Setenv("PROXMOX_VE_TASK_DIR", privateGuardDir(t))
				a := &strictNetworkAPI{t: t, remove: remove, fault: fault}
				cfg, err := proxmoxtf.NewProviderConfiguration(a, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
				require.NoError(t, err)
				d := netBindingFixture(t, remove, true)
				diags := vmUpdate(t.Context(), d, cfg)
				require.Equal(t, fault != "ok", diags.HasError(), "%v", diags)

				switch fault {
				case "ok":
					require.Equal(t, 1, a.writes)
					require.Equal(t, 1, a.polls)
					require.NoFileExists(t, networkFence(101))
				case "foreign", "tag", "ambiguous", "second", "current", "generation", "pending", "running":
					require.Zero(t, a.writes)
					require.NoFileExists(t, networkFence(101))
				default:
					require.Equal(t, 1, a.writes)
					require.FileExists(t, networkFence(101))
					t.Setenv("PROXMOX_VE_TASK_DIR", privateGuardDir(t))
					require.True(t, vmUpdate(t.Context(), netBindingFixture(t, remove, true), cfg).HasError())
					require.Equal(t, 1, a.writes)
				}

				if fault != "lost" {
					return
				}

				require.Zero(t, a.polls)

				proof, err := os.ReadFile(networkFence(101))
				require.NoError(t, err)

				target := testNetCard
				if remove {
					target = "absent"
				}

				pin := url.Values{"node": {"node"}, "vmid": {"101"}, "vmgenid": {"generation"}, "before": {testNetBefore}, "digest": {testNetAfter}, "pid": {"0"}, "net0": {target}}
				t.Setenv(networkRecoveryEnv, pin.Encode())

				for _, bad := range []string{"disk", "boot", "other", "pending", "running", "ok"} {
					a.fault = bad
					prior := netBindingFixture(t, remove, false)
					read := vmRead(t.Context(), prior, cfg)
					require.Equal(t, bad != "ok", read.HasError(), "%s: %v", bad, read)
					require.Equal(t, remove == (bad == "ok"), len(prior.Get(network.MkNetworkDevice).([]any)) == 0)

					kept, err := os.ReadFile(networkFence(101))
					require.NoError(t, err)
					require.Equal(t, proof, kept)
				}

				require.Equal(t, 1, a.writes)
				require.Zero(t, a.polls)
			})
		}
	}
}
