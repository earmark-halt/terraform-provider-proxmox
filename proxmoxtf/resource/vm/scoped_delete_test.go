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
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/stretchr/testify/require"

	"github.com/bpg/terraform-provider-proxmox/proxmox/api"
	"github.com/bpg/terraform-provider-proxmox/proxmox/cluster"
	"github.com/bpg/terraform-provider-proxmox/proxmoxtf"
)

const auditDenied = "Permission check failed (/vms/101, VM.Audit)"

type scopedDeleteFake struct {
	*strictFake

	deletes, polls, after int
}

func (f *scopedDeleteFake) DoRequest(ctx context.Context, method, path string, body, response any) error {
	const prefix = "nodes/node/qemu/101/"
	worker := strings.Replace(strictWorker, "qmshutdown:101:fixture@local", "qmdestroy:101:"+f.subject, 1)
	denied := func(message string) error { return &api.HTTPError{Code: 403, Message: message} }
	var data any

	switch {
	case method == http.MethodDelete:
		f.deletes++
		require.Equal(f.t, 1, f.deletes)
		require.Equal(f.t, prefix+"?destroy-unreferenced-disks=0&purge=0", path)

		switch f.fault {
		case "lock-refused":
			return &api.HTTPError{Code: 500, Message: "can't lock file - got timeout"}
		case "lost":
			return errors.New("response lost")
		case "refused":
			return denied("Permission check failed (/vms/101, VM.Allocate)")
		case "missing":
			data = nil
		case "dispatch-type":
			data = strings.Replace(worker, "qmdestroy", "qmstop", 1)
		case "dispatch-token":
			data = strings.Replace(worker, "!t1", "!t2", 1)
		default:
			data = worker
		}
	case strings.HasPrefix(path, "nodes/node/tasks/"):
		require.Equal(f.t, http.MethodGet, method)
		require.Equal(f.t, "nodes/node/tasks/"+url.PathEscape(worker)+"/status", path)
		f.polls++
		require.Equal(f.t, 1, f.polls)
		user, token, hasToken := strings.Cut(f.subject, "!")

		st := map[string]any{"upid": worker, "node": "node", "type": "qmdestroy", "id": "101", "user": user, "status": "stopped", "exitstatus": "OK"}
		if hasToken {
			st["tokenid"] = token
		}

		switch f.fault {
		case "status-denied":
			return denied(auditDenied)
		case "timeout":
			return context.DeadlineExceeded
		case "status-lost":
			return errors.New("lost task status")
		case "no-node":
			delete(st, "node")
		case "no-id":
			delete(st, "id")
		case "no-type":
			delete(st, "type")
		case "missing-upid":
			delete(st, "upid")
		case "wrong-upid":
			st["upid"] = strings.Replace(worker, "00000001", "00000004", 1)
		case "wrong-node":
			st["node"] = "other"
		case "wrong-id":
			st["id"] = "102"
		case "wrong-type":
			st["type"] = "qmshutdown"
		case "wrong-user":
			st["user"] = "other@pve"
		case "wrong-token":
			st["tokenid"] = "t2"
		case "missing-token":
			delete(st, "tokenid")
		case "password-token":
			st["tokenid"] = "t1"
		case "combined":
			st["user"] = f.subject
		case "bad-status":
			st["status"] = "unknown"
		case "failed":
			st["exitstatus"] = "ERROR"
		case "warning":
			st["exitstatus"] = "WARNINGS: 1"
		case "no-exit":
			delete(st, "exitstatus")
		}

		data = st
	case path == prefix+"config" && f.deletes > 0:
		require.Equal(f.t, http.MethodGet, method)

		f.after++
		switch f.fault {
		case "visible-absence":
			return &api.HTTPError{Code: 500, Message: "Configuration file 'nodes/node/qemu-server/101.conf' does not exist"}
		case "visible-guest":
			data = map[string]any{"vmgenid": "replacement"}
		case "generic":
			return denied("Forbidden")
		case "wrong-path":
			return denied("Permission check failed (/vms/1010, VM.Audit)")
		case "wrong-permission":
			return denied("Permission check failed (/vms/101, VM.Allocate)")
		case "other-code":
			return &api.HTTPError{Code: 500, Message: auditDenied}
		case "post-lost":
			return errors.New("lost config read")
		case "token":
			return denied("Forbidden (" + auditDenied + ")")
		default:
			return denied(auditDenied)
		}
	case path == prefix+"config" && f.fault == "pre-denied":
		return denied(auditDenied)
	default:
		return f.strictFake.DoRequest(ctx, method, path, body, response)
	}

	raw, err := json.Marshal(map[string]any{"data": data})
	require.NoError(f.t, err)

	if err := json.Unmarshal(raw, response); err != nil {
		return fmt.Errorf("decode test response: %w", err)
	}

	return nil
}

func TestScopedDelete(t *testing.T) {
	for _, fault := range []string{
		"token", "password", "visible-absence", "pre-denied", "refused", "lost", "lock-refused",
		"missing", "dispatch-type", "dispatch-token", "status-denied", "status-lost", "timeout",
		"missing-upid", "wrong-upid", "wrong-node", "wrong-id", "wrong-type", "no-node", "no-id", "no-type",
		"wrong-user", "wrong-token", "missing-token", "password-token", "combined", "bad-status",
		"failed", "warning", "no-exit", "visible-guest", "generic", "wrong-path", "wrong-permission", "other-code", "post-lost",
	} {
		t.Run(fault, func(t *testing.T) {
			t.Setenv(shutdownDir, privateGuardDir(t))
			base, d, _ := strictFixture(t, fault, "delete")
			base.stopped = true

			base.subject = "fixture@pve!t1"
			if strings.HasPrefix(fault, "password") {
				base.subject = "fixture@pve"
			}

			require.NoError(t, d.Set(mkPurgeOnDestroy, false))
			require.NoError(t, d.Set(mkDeleteUnreferencedDisksOnDestroy, false))

			f := &scopedDeleteFake{strictFake: base}
			cfg, err := proxmoxtf.NewProviderConfiguration(f, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
			require.NoError(t, err)
			diags := vmDelete(t.Context(), d, cfg)
			success := fault == "token" || fault == "password" || fault == "visible-absence"
			require.Equal(t, success, !diags.HasError(), "%v", diags)
			require.Empty(t, f.writes)

			if fault == "pre-denied" {
				require.Zero(t, f.deletes)
			} else {
				require.Equal(t, 1, f.deletes)
			}

			if success {
				require.Empty(t, d.Id())
				require.Equal(t, 1, f.polls)
				require.Equal(t, 1, f.after)

				if fault == "visible-absence" {
					require.Empty(t, diags)
				} else {
					require.Len(t, diags, 1)
					require.Contains(t, diags[0].Detail, "VM.Audit")
				}

				return
			}

			require.Equal(t, "101", d.Id())

			switch fault {
			case "pre-denied", "lock-refused", "lost", "missing", "refused", "dispatch-type", "dispatch-token":
				require.Zero(t, f.polls)
				require.Zero(t, f.after)
			case "generic", "wrong-path", "wrong-permission", "visible-guest", "other-code", "post-lost":
				require.Equal(t, 1, f.after)
			default:
				require.Zero(t, f.after)
			}

			if f.deletes == 1 {
				next := t.TempDir()
				require.NoError(t, os.Chmod(next, 0o700))
				t.Setenv("PROXMOX_VE_TASK_DIR", next)
				require.True(t, vmDelete(t.Context(), d, cfg).HasError())
				require.Equal(t, 1, f.deletes)

				entries, err := filepath.Glob(filepath.Join(next, "*.jsonl"))
				require.NoError(t, err)
				require.Empty(t, entries)
			}
		})
	}
}

// Exercise SDK destroy semantics with old state (no strict_shutdown attribute).
// Roles below describe the visibility provided by the simulated API.
func TestScopedDeleteSDKState(t *testing.T) {
	for _, tc := range []struct {
		role, fault string
		success     bool
	}{
		{"per-VM token loses audit", "token", true},
		{"inherited audit sees missing configuration", "visible-absence", true},
		{"no VM.Audit before delete", "pre-denied", false},
		{"audit without allocate", "refused", false},
		{"cannot read task", "status-denied", false},
		{"no response", "lost", false},
		{"task of another token", "wrong-token", false},
		{"unexplained access loss", "generic", false},
		{"replacement visible", "visible-guest", false},
	} {
		t.Run(tc.role, func(t *testing.T) {
			t.Setenv(shutdownDir, privateGuardDir(t))
			base, _, _ := strictFixture(t, tc.fault, "delete")
			base.stopped = true
			base.subject = "fixture@pve!t1"
			f := &scopedDeleteFake{strictFake: base}
			cfg, err := proxmoxtf.NewProviderConfiguration(f, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
			require.NoError(t, err)

			state := &terraform.InstanceState{ID: "101", Attributes: map[string]string{
				"id": "101", mkVMID: "101", mkNodeName: "node", mkStarted: "false", mkStopOnDestroy: "false",
				mkPurgeOnDestroy: "false", mkDeleteUnreferencedDisksOnDestroy: "false", mkTimeoutStopVM: "10", mkTimeoutShutdownVM: "10",
			}}
			next, diags := VM().Apply(t.Context(), state, &terraform.InstanceDiff{Destroy: true}, cfg)
			require.Equal(t, tc.success, !diags.HasError(), "%v", diags)

			if tc.success {
				require.Nil(t, next)
				require.NoDirExists(t, deleteFence(101))
			} else {
				require.NotNil(t, next)
				require.Equal(t, "101", next.ID)
			}

			if tc.fault == "pre-denied" {
				require.Zero(t, f.deletes)
				require.NoDirExists(t, deleteFence(101))

				return
			}

			require.Equal(t, 1, f.deletes)

			files, err := filepath.Glob(filepath.Join(os.Getenv("PROXMOX_VE_TASK_DIR"), "*.jsonl"))
			require.NoError(t, err)
			require.Len(t, files, 1)
			raw, err := os.ReadFile(files[0])
			require.NoError(t, err)

			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			require.Len(t, lines, 2)

			for i, line := range lines {
				var event struct {
					Status    string  `json:"status"`
					Operation string  `json:"operation"`
					UPID      *string `json:"upid"`
				}
				require.NoError(t, json.Unmarshal([]byte(line), &event))
				require.Equal(t, "delete", event.Operation)

				switch {
				case i == 0:
					require.Equal(t, "pending", event.Status)
					require.Nil(t, event.UPID)
				case tc.fault == "lost" || tc.fault == "refused":
					require.Equal(t, "unknown", event.Status)
					require.Nil(t, event.UPID)
				default:
					require.Equal(t, "accepted", event.Status)
					require.NotNil(t, event.UPID)
					require.Equal(t, "UPID:node:00000001:00000002:00000003:qmdestroy:101:fixture@pve!t1:", *event.UPID)
				}
			}
		})
	}
}

func TestScopedDeleteNoGeneralAbsence(t *testing.T) {
	t.Setenv(shutdownDir, privateGuardDir(t))
	f, d, _ := strictFixture(t, "pre-denied", "delete")
	access := &scopedDeleteFake{strictFake: f}
	cfg, err := proxmoxtf.NewProviderConfiguration(access, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
	require.NoError(t, err)
	require.True(t, vmRead(t.Context(), d, cfg).HasError())
	require.Equal(t, "101", d.Id())

	client, err := cfg.GetClient()
	require.NoError(t, err)

	vm := client.Node("node").VM(101)
	require.False(t, vm.IsAbsent(&api.HTTPError{Code: 403, Message: auditDenied}))
	require.Error(t, vm.ConfirmDeletion(t.Context()))
	require.Zero(t, access.deletes)
}

// A caller without local receipts still has to prove the complete identity
// from the response to this request. The original UPID survives follow-up errors.
func TestScopedDeleteWithoutReceiptDirectory(t *testing.T) {
	for _, fault := range []string{"token", "wrong-token", "generic", "missing", "dispatch-type", "lost"} {
		t.Run(fault, func(t *testing.T) {
			t.Setenv(shutdownDir, privateGuardDir(t))
			base, _, _ := strictFixture(t, fault, "delete")
			base.stopped = true
			base.subject = "fixture@pve!t1"

			t.Setenv("PROXMOX_VE_TASK_DIR", "")
			t.Setenv(shutdownDir, "")

			f := &scopedDeleteFake{strictFake: base}
			cfg, err := proxmoxtf.NewProviderConfiguration(f, strictFakeSSH{}, "", cluster.IDGeneratorConfig{})
			require.NoError(t, err)
			client, err := cfg.GetClient()
			require.NoError(t, err)
			result := client.Node("node").VM(101).DeleteStoppedVMChecked(t.Context(), "", false, false, cfg.TaskSubject(), nil)
			require.Equal(t, 1, f.deletes)
			require.Equal(t, fault == "token", result.Err() == nil)
			require.Equal(t, fault == "token", result.HasWarnings())

			switch fault {
			case "lost", "missing":
				require.Empty(t, result.UPID())
			case "dispatch-type":
				require.Zero(t, f.polls)
			default:
				require.Equal(t, "UPID:node:00000001:00000002:00000003:qmdestroy:101:fixture@pve!t1:", result.UPID())
			}
		})
	}
}
