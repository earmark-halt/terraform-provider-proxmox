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
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/stretchr/testify/require"

	"github.com/bpg/terraform-provider-proxmox/proxmox/api"
	"github.com/bpg/terraform-provider-proxmox/proxmox/cluster"
	"github.com/bpg/terraform-provider-proxmox/proxmox/nodes/vms"
	"github.com/bpg/terraform-provider-proxmox/proxmoxtf"
)

type startAPI struct {
	api.Client

	t     *testing.T
	fault string
	posts int
	polls int
}

func (a *startAPI) TaskSubject() string {
	if a.fault == "password" || a.fault == "unexpected-token" {
		return "fixture@local"
	}

	if a.fault == "no-subject" {
		return ""
	}

	return "fixture@local!test"
}

func (a *startAPI) DoRequest(_ context.Context, method, path string, body, response any) error {
	const base = "nodes/node/qemu/101/"
	worker := "UPID:node:00000001:00000002:00000003:qmstart:101:" + a.TaskSubject() + ":"
	var data any

	switch method + " " + path {
	case "GET pools":
		data = []any{}
	case "GET " + base + "config":
		cfg := map[string]any{"vmgenid": "generation"}
		if a.fault == "generation" && a.posts > 0 {
			cfg["vmgenid"] = "changed"
		}

		data = cfg
	case "GET " + base + "status/current":
		st := map[string]any{"vmid": 101, "status": "stopped"}
		if a.fault == "before" || (a.posts > 0 && a.fault != "stopped") {
			st["status"] = "running"
			st["pid"] = 123
		}

		if a.fault == "ha" {
			st["ha"] = map[string]any{"managed": 1}
		}

		data = st
	case "POST " + base + "status/start":
		a.posts++
		require.Equal(a.t, 1, a.posts)
		require.DirExists(a.t, startFence(101))
		require.Equal(a.t, 5, *body.(*vms.StartRequestBody).TimeoutSeconds)

		files, err := os.ReadDir(os.Getenv("PROXMOX_VE_TASK_DIR"))
		require.NoError(a.t, err)
		require.Len(a.t, files, 1)

		data = worker

		switch a.fault {
		case "lost":
			return errors.New("response lost")
		case "already":
			return errors.New("VM 101 already running")
		case "no-worker":
			return &api.HTTPError{Code: http.StatusInternalServerError, Message: "got no worker upid - start worker failed"}
		case "missing":
			data = nil
		case "other-vm":
			data = strings.Replace(worker, ":101:", ":102:", 1)
		case "other-worker":
			data = strings.Replace(worker, "qmstart", "hastart", 1)
		case "other-subject":
			data = strings.Replace(worker, "!test", "!other", 1)
		}
	case "GET nodes/node/tasks/" + url.PathEscape(worker) + "/status":
		a.polls++
		st := map[string]any{"upid": worker, "node": "node", "type": "qmstart", "id": "101", "status": "stopped", "exitstatus": "OK", "user": "fixture@local", "tokenid": "test"}

		switch a.fault {
		case "wrong-token":
			st["tokenid"] = "other"
		case "wrong-user":
			st["user"] = "other@local"
		case "missing-token", "password":
			delete(st, "tokenid")
		case "wrong-upid":
			st["upid"] = strings.Replace(worker, "00000001", "00000004", 1)
		case "wrong-type":
			st["type"] = "qmstop"
		case "wrong-id":
			st["id"] = "102"
		case "failed":
			st["exitstatus"] = "ERROR"
		case "lost-poll":
			return errors.New("lost task status")
		}

		data = st
	default:
		a.t.Fatalf("unexpected %s %s", method, path)
	}

	raw, err := json.Marshal(map[string]any{"data": data})
	require.NoError(a.t, err)

	if err := json.Unmarshal(raw, response); err != nil {
		return fmt.Errorf("decode start fixture: %w", err)
	}

	return nil
}

func startFixture(t *testing.T, fault string) (*startAPI, *schema.ResourceData, proxmoxtf.ProviderConfiguration) {
	t.Helper()
	t.Setenv("PROXMOX_VE_TASK_DIR", privateGuardDir(t))
	a := &startAPI{t: t, fault: fault}
	cfg, err := proxmoxtf.NewProviderConfiguration(a, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
	require.NoError(t, err)

	state := &terraform.InstanceState{ID: "101", Attributes: map[string]string{
		"id": "101", mkVMID: "101", mkNodeName: "node", mkGenerationID: "generation", mkStrictStart: "true", mkTimeoutStartVM: "5", mkStarted: "false",
	}}
	diff := &terraform.InstanceDiff{Attributes: map[string]*terraform.ResourceAttrDiff{
		mkStarted: {Old: "false", New: "true"},
	}}
	d, err := schema.InternalMap(VM().Schema).Data(state, diff)
	require.NoError(t, err)

	return a, d, cfg
}

func TestStrictStart(t *testing.T) {
	for _, fault := range []string{
		"success", "password", "before", "ha", "no-subject", "lost", "already", "no-worker", "missing",
		"other-vm", "other-worker", "other-subject", "wrong-token", "wrong-user", "missing-token", "unexpected-token", "wrong-upid", "wrong-id", "wrong-type",
		"failed", "lost-poll", "stopped", "generation",
	} {
		t.Run(fault, func(t *testing.T) {
			t.Setenv(shutdownDir, privateGuardDir(t))
			a, d, cfg := startFixture(t, fault)
			result := vmUpdate(t.Context(), d, cfg)

			switch fault {
			case "success", "password":
				require.False(t, result.HasError(), "%v", result)
				require.Equal(t, 1, a.posts)
				require.Equal(t, 1, a.polls)
				require.NoDirExists(t, startFence(101))
			case "before", "ha", "no-subject":
				require.True(t, result.HasError())
				require.Zero(t, a.posts)
			default:
				require.True(t, result.HasError())
				require.Equal(t, 1, a.posts)
				require.DirExists(t, startFence(101))
				// A new client observes a stopped VM with no error and empty receipts.
				// It still cannot read through the marker, start again, or destroy it.
				fresh, next, client := startFixture(t, "success")
				require.True(t, vmRead(t.Context(), next, client).HasError())
				require.True(t, vmUpdate(t.Context(), next, client).HasError())
				require.True(t, vmDelete(t.Context(), next, client).HasError())
				require.Zero(t, fresh.posts)
			}
		})
	}
}

func TestStrictStartPrivateDirectories(t *testing.T) {
	for _, fault := range []string{"missing", "shared", "no-receipts"} {
		t.Run(fault, func(t *testing.T) {
			a, d, cfg := startFixture(t, "success")
			t.Setenv(shutdownDir, privateGuardDir(t))

			switch fault {
			case "missing":
				t.Setenv(shutdownDir, "")
			case "shared":
				t.Setenv(shutdownDir, os.Getenv("PROXMOX_VE_TASK_DIR"))
			case "no-receipts":
				t.Setenv("PROXMOX_VE_TASK_DIR", "")
			}

			require.True(t, vmUpdate(t.Context(), d, cfg).HasError())
			require.Zero(t, a.posts)
		})
	}
}
