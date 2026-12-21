/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package resource

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-querystring/query"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/stretchr/testify/require"

	"github.com/bpg/terraform-provider-proxmox/proxmox/api"
	"github.com/bpg/terraform-provider-proxmox/proxmox/cluster"
	"github.com/bpg/terraform-provider-proxmox/proxmox/nodes/vms"
	"github.com/bpg/terraform-provider-proxmox/proxmox/ssh"
	"github.com/bpg/terraform-provider-proxmox/proxmoxtf"
)

const strictWorker = "UPID:node:00000001:00000002:00000003:qmshutdown:101:fixture@local:"

type strictFakeSSH struct{ ssh.Client }

// No listener, credentials or host configuration. All request paths are
// evaluated here. Any unanticipated write fails the test, including a retry.
type strictFake struct {
	api.Client

	subject         string
	worker          string
	statusFields    string
	reportedWorker  string
	polls           int
	t               *testing.T
	agentConfigured bool
	pendingBoot     string
	reverted        bool
	fault           string
	writes          []string
	taskOK          bool
	stopped         bool
	deleted         bool
}

func (f *strictFake) TaskSubject() string {
	if f.fault == "no-subject" {
		return ""
	}

	if f.subject != "" {
		return f.subject
	}

	return "fixture@local"
}

func (f *strictFake) DoRequest(ctx context.Context, method, path string, body, response any) error {
	f.t.Helper()

	if method != http.MethodGet {
		f.writes = append(f.writes, method+" "+strings.Split(path, "?")[0])
	}

	var data any
	var pingBody string
	const prefix = "nodes/node/qemu/101/"

	worker := strictWorker
	if f.worker != "" {
		worker = f.worker
	}

	destroy := strings.Replace(worker, "qmshutdown", "qmdestroy", 1)
	const swap = "UPID:node:00000001:00000002:00000003:qmconfig:101:fixture@local:"
	const correction = "UPID:node:00000004:00000002:00000003:qmconfig:101:fixture@local:"

	switch {
	case path == "pools" && method == http.MethodGet:
		data = []any{}
	case path == "cluster/resources":
		data = []map[string]any{{"vmid": 101, "node": "node", "type": "qemu"}}
	case path == prefix+"config" && method == http.MethodPost:
		if f.fault == "hardware" {
			require.True(f.t, f.stopped && f.taskOK)

			values, err := query.Values(body)
			require.NoError(f.t, err)
			require.Contains(f.t, values.Get("memory"), "4096")
			f.fault = "updated"

			break
		}

		if f.fault == "swapped" {
			values, err := query.Values(body)
			require.NoError(f.t, err)
			require.Equal(f.t, "boot", values.Get("revert"))
			require.Equal(f.t, "after", values.Get("digest"))
			require.Empty(f.t, values.Get("boot"))
			require.Empty(f.t, values.Get("ide3"))
			require.False(f.t, values.Has("background_delay"))
			f.reverted = true
			data = correction

			break
		}

		require.Equal(f.t, "media", f.fault)

		values, err := query.Values(body)
		require.NoError(f.t, err)
		require.Equal(f.t, "snapshot", values.Get("digest"))
		require.Contains(f.t, values.Get("ide3"), "local:iso/next.iso")
		require.Empty(f.t, values.Get("delete"))
		require.False(f.t, values.Has("background_delay"))
		f.fault = "swapped"
		data = swap
	case path == "nodes/node/tasks/"+url.PathEscape(swap)+"/status" || path == "nodes/node/tasks/"+url.PathEscape(correction)+"/status":
		require.Equal(f.t, http.MethodGet, method)

		id := swap
		if f.reverted {
			id = correction
		}

		require.Equal(f.t, "nodes/node/tasks/"+url.PathEscape(id)+"/status", path)
		data = map[string]any{"upid": id, "node": "node", "id": "101", "type": "qmconfig", "user": "fixture@local", "status": "stopped", "exitstatus": "OK"}
	case path == prefix+"pending":
		item := map[string]any{"key": "boot", "value": "order=scsi0"}
		if f.fault == "swapped" && !f.reverted && f.pendingBoot != "" {
			item["pending"] = f.pendingBoot
		}

		data = []map[string]any{item}
	case path == prefix+"config" || path == prefix+"config?current=1":
		require.Equal(f.t, http.MethodGet, method)

		if f.deleted {
			return &api.HTTPError{Code: 404, Message: "Configuration file 'nodes/node/qemu-server/101.conf' does not exist"}
		}

		agent := "1"
		if f.fault == "disabled" || (f.fault == "pending" && strings.Contains(path, "?")) {
			agent = "0"
		}

		cfg := map[string]any{"agent": agent}
		if f.fault == "updated" {
			cfg["memory"] = 4096
		}

		if f.fault == "media" || f.fault == "swapped" {
			if !f.agentConfigured {
				cfg["agent"] = "0"
			}

			cfg["boot"] = "order=scsi0"
			cfg["digest"] = "snapshot"
			cfg["vmgenid"] = "generation"

			cfg["ide3"] = "local:iso/first.iso,media=cdrom"
			if f.fault == "swapped" {
				cfg["digest"] = "after"
				if f.pendingBoot != "" && !f.reverted && !strings.Contains(path, "?") {
					cfg["boot"] = f.pendingBoot
				}

				cfg["ide3"] = "local:iso/next.iso,media=cdrom"
			}
		}

		if f.taskOK && f.fault == "changed" {
			cfg["vmgenid"] = "different"
		}

		data = cfg
	case path == prefix+"status/current":
		require.Equal(f.t, http.MethodGet, method)

		state := map[string]any{"status": "running", "vmid": 101}
		if f.fault == "media" || f.fault == "swapped" {
			state["pid"] = 456
			state["uptime"] = 60
		}

		if f.taskOK || f.stopped {
			state["status"] = "stopped"

			switch f.fault {
			case "running":
				state["status"] = "running"
			case "unreadable":
				return errors.New("lost status")
			case "late-pid":
				if f.stopped {
					state["pid"] = 123
				}

				f.stopped = true
			case "pid":
				state["pid"] = 123
			case "qmp":
				state["qmpstatus"] = "running"
			case "locked":
				state["lock"] = "backup"
			case "wrong-vm":
				state["vmid"] = 102
			default:
				f.stopped = true
			}
		}

		data = state
	case path == prefix+"agent/ping":
		require.Equal(f.t, http.MethodPost, method)

		switch f.fault {
		case "ping":
			return errors.New("agent unavailable")
		case "bad-ping":
			data = false
		case "ping-null":
			data = nil
		case "ping-empty":
			data = map[string]any{}
		case "ping-null-result":
			data = map[string]any{"result": nil}
		case "ping-error":
			data = map[string]any{"result": map[string]any{"error": "failed"}}
		case "ping-foreign":
			data = map[string]any{"result": map[string]any{"version": "other"}}
		case "ping-conflict":
			data = map[string]any{"result": map[string]any{}, "error": "failed"}
		case "ping-duplicate":
			pingBody = `{"data":{"result":null,"result":{}}}`
		case "ping-duplicate-data":
			pingBody = `{"data":null,"data":{"result":{}}}`
		case "ping-envelope":
			pingBody = `{"data":{"result":{}},"errors":{}}`
		case "ping-missing":
			pingBody = `{}`
		case "ping-case":
			pingBody = `{"Data":{"result":{}}}`
		case "ping-scalar":
			data = map[string]any{"result": true}
		case "ping-array":
			data = map[string]any{"result": []any{}}
		default:
			data = map[string]any{"result": map[string]any{}}
		}
	case path == prefix+"status/shutdown":
		require.Equal(f.t, http.MethodPost, method)

		values, err := query.Values(body)
		require.NoError(f.t, err)
		require.Equal(f.t, "forceStop=0&timeout=10", values.Encode())

		switch f.fault {
		case "lost":
			return errors.New("response lost")
		case "missing":
			data = nil
		case "wrong-user":
			data = strings.Replace(strictWorker, "fixture@local", "fixture@local!other", 1)
		case "foreign":
			data = strings.Replace(strictWorker, "101", "102", 1)
		case "ha":
			data = strings.Replace(strictWorker, "qmshutdown", "hastop", 1)
		default:
			data = worker
		}
	case path == "nodes/node/tasks/"+url.PathEscape(worker)+"/status":
		f.polls++
		if f.statusFields != "" {
			require.Equal(f.t, http.MethodGet, method)
			f.taskOK = true

			reported := worker
			if f.reportedWorker != "" {
				reported = f.reportedWorker
			}

			raw := `{"data":{"upid":"` + reported + `","node":"node","type":"qmshutdown","id":"101",` +
				`"status":"stopped","exitstatus":"OK",` + f.statusFields + `}}`

			if err := json.Unmarshal([]byte(raw), response); err != nil {
				return fmt.Errorf("decode test task: %w", err)
			}

			return nil
		}

		require.Equal(f.t, http.MethodGet, method)

		status := map[string]any{"user": "fixture@local", "upid": strictWorker, "status": "stopped", "exitstatus": "OK"}

		switch f.fault {
		case "timeout":
			<-ctx.Done()
			return fmt.Errorf("test timeout: %w", ctx.Err())
		case "lost-task":
			return errors.New("task lookup failed")
		case "status-user":
			status["user"] = "other@local"
		case "no-user":
			delete(status, "user")
		case "empty":
			delete(status, "upid")
		case "mismatch":
			status["upid"] = destroy
		case "warnings":
			status["exitstatus"] = "WARNINGS: 1"
		case "failed":
			status["exitstatus"] = "ERROR"
		case "unknown":
			status["status"] = "unknown"
		default:
			f.taskOK = true
		}

		data = status
	case method == http.MethodDelete && strings.HasPrefix(path, prefix+"?"):
		require.True(f.t, f.stopped)
		f.deleted = true
		data = destroy
	case path == "nodes/node/tasks/"+url.PathEscape(destroy)+"/status":
		require.True(f.t, f.deleted)
		user, token, hasToken := strings.Cut(f.TaskSubject(), "!")

		st := map[string]any{"upid": destroy, "status": "stopped", "exitstatus": "OK", "user": user, "node": "node", "type": "qmdestroy", "id": "101"}
		if hasToken {
			st["tokenid"] = token
		}

		data = st
	default:
		f.t.Fatalf("unexpected request %s %s", method, path)
	}

	raw, err := json.Marshal(map[string]any{"data": data})
	require.NoError(f.t, err)

	if pingBody != "" {
		raw = []byte(pingBody)
	}

	if err := json.Unmarshal(raw, response); err != nil {
		return fmt.Errorf("decode test response: %w", err)
	}

	return nil
}

func privateGuardDir(t *testing.T) string {
	t.Helper()
	path := t.TempDir()
	require.NoError(t, os.Chmod(path, 0o700))

	return path
}

func strictFixture(t *testing.T, fault, op string) (*strictFake, *schema.ResourceData, proxmoxtf.ProviderConfiguration) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	t.Setenv("PROXMOX_VE_TASK_DIR", dir)

	f := &strictFake{t: t, fault: fault}
	cfg, err := proxmoxtf.NewProviderConfiguration(f, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
	require.NoError(t, err)

	state := &terraform.InstanceState{ID: "101", Attributes: map[string]string{
		"id": "101", mkVMID: "101", mkNodeName: "node", mkStrictShutdown: "true",
		mkStopOnDestroy: "false", mkStarted: "true", mkRebootAfterUpdate: "false",
		mkTimeoutShutdownVM: "10", mkTimeoutStopVM: "10",
		"memory.#": "1", "memory.0.dedicated": "2048",
	}}

	diff := &terraform.InstanceDiff{Attributes: map[string]*terraform.ResourceAttrDiff{}}

	if op == "media" || op == "mixed" {
		if op == "media" {
			state.Attributes[mkGenerationID] = "generation"
			state.Attributes["boot_order.#"] = "1"
			state.Attributes["boot_order.0"] = "scsi0"
		}

		state.Attributes["cdrom.#"] = "1"
		state.Attributes["cdrom.0.interface"] = "ide3"
		state.Attributes["cdrom.0.file_id"] = "local:iso/first.iso"
		diff.Attributes["cdrom.0.file_id"] = &terraform.ResourceAttrDiff{Old: "local:iso/first.iso", New: "local:iso/next.iso"}
	}

	if op == "hardware" || op == "power" {
		diff.Attributes[mkStarted] = &terraform.ResourceAttrDiff{Old: "true", New: "false"}
	}

	if op == "hardware" || op == "live" || op == "mixed" {
		diff.Attributes["memory.0.dedicated"] = &terraform.ResourceAttrDiff{Old: "2048", New: "4096"}
	}

	d, err := schema.InternalMap(VM().Schema).Data(state, diff)
	require.NoError(t, err)
	require.False(t, d.HasChange(mkNodeName))
	require.Equal(t, op == "power" || op == "hardware", d.HasChange(mkStarted))
	require.Equal(t, op == "hardware" || op == "live" || op == "mixed", d.HasChange(mkMemory))

	return f, d, cfg
}

func TestStrictShutdownFailureStopsSDK(t *testing.T) {
	for _, op := range []string{"power", "hardware", "delete"} {
		for _, fault := range []string{
			"disabled", "pending", "ping", "bad-ping", "ping-null", "ping-empty", "ping-null-result",
			"ping-error", "ping-foreign", "ping-conflict", "ping-duplicate", "ping-duplicate-data", "ping-envelope",
			"ping-missing", "ping-case", "ping-scalar", "ping-array", "lost", "missing", "foreign", "ha", "wrong-user", "status-user", "no-user",
			"timeout", "lost-task", "empty", "mismatch", "warnings", "failed",
			"unknown", "changed", "running", "unreadable", "pid", "qmp", "locked", "wrong-vm",
		} {
			t.Run(op+"/"+fault, func(t *testing.T) {
				t.Setenv(shutdownDir, privateGuardDir(t))
				f, d, cfg := strictFixture(t, fault, op)

				ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
				defer cancel()

				if op == "delete" {
					require.True(t, vmDelete(ctx, d, cfg).HasError())
				} else {
					require.True(t, vmUpdate(ctx, d, cfg).HasError())
				}

				require.Equal(t, "101", d.Id())

				want := []string{"POST nodes/node/qemu/101/agent/ping", "POST nodes/node/qemu/101/status/shutdown"}

				switch {
				case fault == "disabled" || fault == "pending":
					want = nil
				case fault == "ping" || fault == "bad-ping" || strings.HasPrefix(fault, "ping-"):
					want = want[:1]
				}

				require.Equal(t, want, f.writes)
				require.DirExists(t, shutdownFence(101))
				// Simulate a late stop and a new request. The prior attempt
				// remains unresolved even if the guest now appears stopped.
				next := t.TempDir()
				require.NoError(t, os.Chmod(next, 0o700))
				t.Setenv("PROXMOX_VE_TASK_DIR", next)
				require.DirExists(t, shutdownFence(101))

				f.fault, f.stopped = "", true
				fresh, err := proxmoxtf.NewProviderConfiguration(f, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
				require.NoError(t, err)

				cfg = fresh
				require.True(t, vmDelete(t.Context(), d, cfg).HasError())
				require.True(t, vmRead(t.Context(), d, cfg).HasError())
				require.True(t, vmUpdate(t.Context(), d, cfg).HasError())
				client, err := cfg.GetClient()
				require.NoError(t, err)
				require.True(t, (&vmPowerTracker{}).EnsureRunning(t.Context(), client.Node("node").VM(101), d).HasError())
				require.Equal(t, want, f.writes)

				legacy, err := schema.InternalMap(VM().Schema).Data(&terraform.InstanceState{ID: "101", Attributes: map[string]string{mkNodeName: "node"}}, nil)
				require.NoError(t, err)
				require.Error(t, checkShutdownFence(legacy, 101))

				files, err := os.ReadDir(next)
				require.NoError(t, err)
				require.Empty(t, files)
			})
		}
	}
}

func TestStrictShutdownSuccess(t *testing.T) {
	t.Setenv(shutdownDir, privateGuardDir(t))
	f, d, cfg := strictFixture(t, "", "power")
	client, err := cfg.GetClient()
	require.NoError(t, err)

	vm := client.Node("node").VM(101)
	ctx := vms.WithTaskResource(t.Context(), "proxmox_virtual_environment_vm")
	require.NoError(t, prepareStrictShutdown(ctx, vm, d, false, cfg.TaskSubject(), nil))
	require.True(t, f.taskOK && f.stopped)
	require.NoDirExists(t, shutdownFence(101))
	require.Equal(t, []string{"POST nodes/node/qemu/101/agent/ping", "POST nodes/node/qemu/101/status/shutdown"}, f.writes)

	files, err := filepath.Glob(filepath.Join(os.Getenv("PROXMOX_VE_TASK_DIR"), "*.jsonl"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	file, err := os.Open(files[0])
	require.NoError(t, err)

	defer file.Close()

	lines := bufio.NewScanner(file)
	for _, status := range []string{"pending", "accepted"} {
		require.True(t, lines.Scan())
		var event map[string]any
		require.NoError(t, json.Unmarshal(lines.Bytes(), &event))
		require.Equal(t, status, event["status"])
		require.Equal(t, "shutdown", event["operation"])

		if status == "accepted" {
			require.Equal(t, strictWorker, event["upid"])
		}
	}

	require.False(t, lines.Scan())
	require.NoError(t, lines.Err())
}

func TestStrictShutdownDestroy(t *testing.T) {
	t.Setenv(shutdownDir, privateGuardDir(t))

	for _, stopped := range []bool{true, false} {
		f, d, cfg := strictFixture(t, "", "delete")
		f.stopped = stopped
		diags := vmDelete(t.Context(), d, cfg)
		require.False(t, diags.HasError(), "%v", diags)
		require.Empty(t, d.Id())

		want := []string{"DELETE nodes/node/qemu/101/"}
		if !stopped {
			want = append([]string{"POST nodes/node/qemu/101/agent/ping", "POST nodes/node/qemu/101/status/shutdown"}, want...)
		}

		require.Equal(t, want, f.writes)
	}
}

func TestStrictShutdownRechecksBeforeDelete(t *testing.T) {
	t.Setenv(shutdownDir, privateGuardDir(t))
	f, d, cfg := strictFixture(t, "late-pid", "delete")
	require.True(t, vmDelete(t.Context(), d, cfg).HasError())
	require.True(t, f.taskOK && f.stopped)
	require.False(t, f.deleted)
	require.Equal(t, "101", d.Id())
	require.Equal(t, []string{"POST nodes/node/qemu/101/agent/ping", "POST nodes/node/qemu/101/status/shutdown"}, f.writes)
}

func TestStrictShutdownRefusesImplicitCycle(t *testing.T) {
	t.Setenv(shutdownDir, privateGuardDir(t))
	f, d, cfg := strictFixture(t, "", "live")
	require.True(t, vmUpdate(t.Context(), d, cfg).HasError())
	require.Empty(t, f.writes)

	require.NoError(t, d.Set(mkStopOnDestroy, true))
	require.True(t, vmDelete(t.Context(), d, cfg).HasError())
	require.Empty(t, f.writes)
}

func TestStrictShutdownLegacyDefault(t *testing.T) {
	t.Parallel()

	d, err := schema.InternalMap(VM().Schema).Data(&terraform.InstanceState{
		ID: "101", Attributes: map[string]string{mkNodeName: "node"},
	}, nil)
	require.NoError(t, err)
	require.False(t, strictShutdown(d))
	require.False(t, VM().Schema[mkStrictShutdown].ForceNew)
}

func TestStrictShutdownMedia(t *testing.T) {
	t.Setenv(shutdownDir, privateGuardDir(t))

	for _, configured := range []bool{false, true} {
		f, d, cfg := strictFixture(t, "media", "media")
		f.agentConfigured = configured
		diags := vmUpdate(t.Context(), d, cfg)
		require.False(t, diags.HasError(), "%v", diags)
		require.Equal(t, []string{"POST nodes/node/qemu/101/config"}, f.writes)
		require.NoDirExists(t, shutdownFence(101))
	}
}

func TestStrictShutdownProtection(t *testing.T) {
	for _, fault := range []string{"missing", "relative", "shared", "nested", "mode", "link", "no-receipts", "no-subject"} {
		t.Run(fault, func(t *testing.T) {
			t.Setenv(shutdownDir, privateGuardDir(t))
			f, d, cfg := strictFixture(t, fault, "power")
			const key = "PROXMOX_VE_SHUTDOWN_DIR"
			dir := os.Getenv(key)

			switch fault {
			case "missing":
				t.Setenv(key, "")
			case "relative":
				t.Setenv(key, ".")
			case "shared":
				t.Setenv(key, os.Getenv("PROXMOX_VE_TASK_DIR"))
			case "nested":
				n := filepath.Join(os.Getenv("PROXMOX_VE_TASK_DIR"), "guard")
				require.NoError(t, os.Mkdir(n, 0o700))
				t.Setenv(key, n)
			case "mode":
				require.NoError(t, os.Chmod(dir, 0o750))
			case "link":
				link := filepath.Join(t.TempDir(), "link")
				require.NoError(t, os.Symlink(dir, link))
				t.Setenv(key, link)
			case "no-receipts":
				t.Setenv("PROXMOX_VE_TASK_DIR", "")
			}

			require.True(t, vmUpdate(t.Context(), d, cfg).HasError())
			require.Empty(t, f.writes)
		})
	}
}

func TestStrictShutdownMediaCannotHideHardwareChange(t *testing.T) {
	t.Setenv(shutdownDir, privateGuardDir(t))
	f, d, cfg := strictFixture(t, "media", "mixed")
	require.True(t, vmUpdate(t.Context(), d, cfg).HasError())
	require.Empty(t, f.writes)
}

func TestStrictShutdownUpdate(t *testing.T) {
	for _, op := range []string{"power", "hardware"} {
		t.Run(op, func(t *testing.T) {
			t.Setenv(shutdownDir, privateGuardDir(t))
			f, d, cfg := strictFixture(t, op, op)
			diags := vmUpdate(t.Context(), d, cfg)
			require.False(t, diags.HasError(), "%v", diags)
			require.True(t, f.taskOK && f.stopped)

			want := []string{"POST nodes/node/qemu/101/agent/ping", "POST nodes/node/qemu/101/status/shutdown"}
			if op == "hardware" {
				want = append(want, "POST nodes/node/qemu/101/config")
			}

			require.Equal(t, want, f.writes)
			require.NoDirExists(t, shutdownFence(101))
		})
	}
}

func TestStrictShutdownPrincipal(t *testing.T) {
	const user = "fixture@pve"
	const token = user + "!t1"
	const passwordFields = `"user":"fixture@pve"`

	const tokenFields = passwordFields + `,"tokenid":"t1"`
	for _, tc := range []struct {
		name, expected, dispatched, fields string
		ok                                 bool
	}{
		{"token", token, token, tokenFields, true},
		{"password", user, user, passwordFields, true},
		{"other-token", token, token, passwordFields + `,"tokenid":"t2"`, false},
		{"token-case", token, token, passwordFields + `,"tokenid":"T1"`, false},
		{"missing-token", token, token, passwordFields, false},
		{"empty-token", token, token, passwordFields + `,"tokenid":""`, false},
		{"null-token", token, token, passwordFields + `,"tokenid":null`, false},
		{"other-user", token, token, `"user":"other@pve","tokenid":"t1"`, false},
		{"other-realm", token, token, `"user":"fixture@pam","tokenid":"t1"`, false},
		{"combined", token, token, `"user":"fixture@pve!t1"`, false},
		{"combined-and-split", token, token, `"user":"fixture@pve!t1","tokenid":"t1"`, false},
		{"duplicate-token", token, token, `"tokenid":"t2",` + tokenFields, false},
		{"duplicate-user", user, user, `"user":"other@pve",` + passwordFields, false},
		{"password-with-token", user, user, tokenFields, false},
		{"password-with-empty-token", user, user, passwordFields + `,"tokenid":""`, false},
		{"password-with-null-token", user, user, passwordFields + `,"tokenid":null`, false},
		{"password-with-wrong-user", user, user, `"user":"other@pve"`, false},
		{"password-with-token-upid", user, token, passwordFields, false},
		{"token-with-password-upid", token, user, tokenFields, false},
		{"other-token-upid", token, user + "!t2", tokenFields, false},
		{"duplicate-upid", token, token, `"upid":"other",` + tokenFields, false},
		{"changed-status-upid", token, token, tokenFields, false},
		{"token-wrong-type", token, token, passwordFields + `,"tokenid":1`, false},
		{"token-case-alias", user, user, passwordFields + `,"TokenID":"t1"`, false},
		{"token-only", token, token, `"tokenid":"t1"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(shutdownDir, privateGuardDir(t))
			f, d, cfg := strictFixture(t, "", "delete")
			f.subject = tc.expected
			f.worker = strings.Replace(strictWorker, "fixture@local", tc.dispatched, 1)

			f.statusFields = tc.fields
			if tc.name == "changed-status-upid" {
				f.reportedWorker = strings.Replace(f.worker, "00000001", "00000005", 1)
			}

			diags := vmDelete(t.Context(), d, cfg)
			require.Equal(t, tc.ok, !diags.HasError(), "%v", diags)
			require.Equal(t, tc.ok, f.deleted)

			if tc.expected != tc.dispatched {
				require.Zero(t, f.polls)
			} else {
				require.Equal(t, 1, f.polls)
			}

			if tc.ok {
				require.True(t, f.stopped)
				require.NoDirExists(t, shutdownFence(101))

				return
			}

			require.DirExists(t, shutdownFence(101))
			require.Equal(t, "101", d.Id())
			require.Equal(t, []string{"POST nodes/node/qemu/101/agent/ping", "POST nodes/node/qemu/101/status/shutdown"}, f.writes)
		})
	}
}

func TestStrictShutdownMediaPendingBoot(t *testing.T) {
	for _, tc := range []struct {
		pending string
		own     bool
	}{
		{"order=scsi0;ide3", true},
		{"order=scsi0;ide2", false},
		{"order=ide3;scsi0", false},
		{"order=scsi0;ide3;net0", false},
	} {
		t.Run(tc.pending, func(t *testing.T) {
			t.Setenv(shutdownDir, privateGuardDir(t))
			f, d, cfg := strictFixture(t, "media", "media")
			f.pendingBoot = tc.pending
			diags := vmUpdate(t.Context(), d, cfg)
			require.Equal(t, tc.own, !diags.HasError(), "%v", diags)
			require.Equal(t, tc.own, f.reverted)

			if tc.own {
				require.Len(t, f.writes, 2)
				require.NoDirExists(t, mediaFence(101))

				return
			}

			require.DirExists(t, mediaFence(101))
			t.Setenv("PROXMOX_VE_TASK_DIR", privateGuardDir(t))
			require.Error(t, checkShutdownFence(d, 101))
			require.Len(t, f.writes, 1)
		})
	}
}
