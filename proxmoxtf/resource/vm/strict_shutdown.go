/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package resource

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"

	"github.com/bpg/terraform-provider-proxmox/proxmox/api"
	"github.com/bpg/terraform-provider-proxmox/proxmox/nodes/vms"
)

// Keep the previous policy for the operation that removes it. In particular,
// destroy reads the prior state and cannot rely on the new configuration.
func strictShutdown(d *schema.ResourceData) bool {
	old, _ := d.GetChange(mkStrictShutdown)
	return old == true || d.Get(mkStrictShutdown) == true
}

func onlyShutdownPolicyChanged(d *schema.ResourceData) bool {
	if !d.HasChanges(mkStrictShutdown, mkStrictStart, mkTimeoutShutdownVM, mkStopOnDestroy, mkRebootAfterUpdate, mkReconcileCDBoot) {
		return false
	}

	for key := range VM().Schema {
		switch key {
		case mkStrictShutdown, mkStrictStart, mkTimeoutShutdownVM, mkStopOnDestroy, mkRebootAfterUpdate, mkReconcileCDBoot:
			continue
		default:
			if d.HasChange(key) {
				return false
			}
		}
	}

	return true
}

const shutdownDir = "PROXMOX_VE_SHUTDOWN_DIR"

func shutdownFence(id int) string {
	return filepath.Join(os.Getenv(shutdownDir), fmt.Sprintf("shutdown-%d.pending", id))
}

func deleteFence(id int) string {
	return filepath.Join(os.Getenv(shutdownDir), fmt.Sprintf("delete-%d.pending", id))
}

func privateShutdownDir(key string) (string, error) {
	path := os.Getenv(key)
	if path != filepath.Clean(path) && path != filepath.Clean(path)+string(filepath.Separator) {
		return "", fmt.Errorf("invalid %s directory path", key)
	}

	info, err := os.Lstat(filepath.Clean(path))
	if !filepath.IsAbs(path) || err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return "", fmt.Errorf("strict power operations require a private %s directory (absolute, 0700)", key)
	}

	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", key, err)
	}

	return resolved, nil
}

// Receipts rotate per run. The exclusion directory must survive those rotations.
func checkShutdownFence(d *schema.ResourceData, id int) error {
	return checkVMFences(d, id, nil, nil)
}

// Only a verified read may present the matching configuration guard. All power
// and delete guards still apply, including those created during the read.
func checkVMFences(d *schema.ResourceData, id int, media, nic os.FileInfo) error {
	strict := strictShutdown(d) || strictStart(d)
	if !strict && os.Getenv(shutdownDir) == "" {
		return nil
	}

	if strictShutdown(d) && d.Get(mkStopOnDestroy) == true {
		return errors.New("strict_shutdown conflicts with stop_on_destroy")
	}

	dir, err := privateShutdownDir(shutdownDir)
	if err != nil {
		return err
	}

	if strict {
		receipts, err := privateShutdownDir("PROXMOX_VE_TASK_DIR")
		if err != nil {
			return err
		}

		sep := string(filepath.Separator)
		if dir == receipts || strings.HasPrefix(dir, receipts+sep) || strings.HasPrefix(receipts, dir+sep) {
			return errors.New("power guards and task receipts require separate, non-nested directories")
		}
	}

	if _, err := os.Lstat(startFence(id)); !errors.Is(err, os.ErrNotExist) {
		return errors.New("unresolved strict start. Reconcile the original task and VM before any further operation")
	}

	current, statErr := os.Lstat(mediaFence(id))
	if media != nil {
		if statErr != nil || !os.SameFile(media, current) || current.Mode().Perm() != 0o700 {
			return errors.New("media guard changed during recovery")
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return errors.New("unresolved media change. Reconcile current and pending configuration before continuing")
	}

	current, statErr = os.Lstat(networkFence(id))
	if nic != nil {
		if statErr != nil || !os.SameFile(nic, current) || !current.Mode().IsRegular() || current.Mode().Perm() != 0o600 {
			return errors.New("network guard changed during verification")
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return errors.New("unresolved network change. Verify the original task and configuration before continuing")
	}

	if _, err := os.Lstat(deleteFence(id)); !errors.Is(err, os.ErrNotExist) {
		return errors.New("unresolved VM delete. Reconcile the original worker and VM before any further operation")
	}

	if _, err := os.Lstat(shutdownFence(id)); !errors.Is(err, os.ErrNotExist) {
		return errors.New("unresolved strict shutdown. Reconcile the original receipt and VM before any further operation")
	}

	return nil
}

func syncShutdownDir() error {
	dir, err := os.Open(os.Getenv(shutdownDir))
	if err != nil {
		return fmt.Errorf("open guard directory: %w", err)
	}
	defer dir.Close()

	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync guard directory: %w", err)
	}

	return nil
}

func requireOffline(status *vms.GetStatusResponseData) error {
	if status == nil || status.Status != "stopped" || (status.Lock != nil && *status.Lock != "") ||
		(status.HA != nil && bool(status.HA.Managed)) || (status.PID != nil && *status.PID != 0) ||
		(status.QMPStatus != nil && *status.QMPStatus != "stopped") {
		return errors.New("strict shutdown requires a confirmed stopped, unlocked, unmanaged VM")
	}

	return nil
}

func prepareStrictShutdown(ctx context.Context, vm *vms.Client, d *schema.ResourceData, deleting bool, subject string, guard *trayPowerGuard) error {
	seconds := d.Get(mkTimeoutShutdownVM).(int)
	if seconds <= 0 || int64(seconds) > (1<<63-1)/int64(time.Second) {
		return errors.New("strict shutdown requires a positive, representable timeout")
	}

	ctx, cancel := context.WithTimeout(api.WithoutReadRetries(ctx), time.Duration(seconds)*time.Second)
	defer cancel()

	status, err := vm.GetVMStatus(ctx)
	if err != nil {
		return err
	}

	if status.Status == "stopped" {
		if guard != nil && guard.initial.Status != "stopped" {
			return errors.New("VM stopped before strict shutdown")
		}

		return requireOffline(status)
	}

	if status.Status != "running" || (status.Lock != nil && *status.Lock != "") ||
		(status.HA != nil && bool(status.HA.Managed)) ||
		(status.QMPStatus != nil && *status.QMPStatus != "running") {
		return errors.New("strict shutdown refused an unexpected power state, lock or HA-managed guest")
	}

	// Never turn an ordinary live edit into an unplanned power cycle.
	if !deleting && d.Get(mkStarted) == true {
		return errors.New("strict_shutdown requires started=false for changes to a running VM. Start it in a separate apply")
	}

	path := shutdownFence(vm.VMID)
	if err := os.Mkdir(path, 0o700); err != nil {
		return errors.New("cannot claim strict shutdown. Check for an unresolved attempt")
	}

	if err := syncShutdownDir(); err != nil {
		return err
	}

	generation := d.Get(mkGenerationID).(string)

	cfg, err := vm.GetVMForWrite(ctx, generation)
	if err != nil {
		return err
	}
	// The default config can contain pending values. Check the active
	// configuration too, so enabling the agent in this plan cannot authorize ACPI.
	current, err := strictActiveConfig(ctx, vm, generation)
	if err != nil {
		return err
	}

	if err := guard.matches(cfg); err != nil {
		return err
	}

	if err := guard.matches(current); err != nil {
		return err
	}

	if !isAgentConfigEnabled(cfg) || !isAgentConfigEnabled(current) ||
		(status.AgentEnabled != nil && !bool(*status.AgentEnabled)) {
		return errors.New("strict shutdown requires an enabled QEMU guest agent")
	}

	// Deliberately no deferred removal. An interrupted or ambiguous request
	// must fence later updates, starts, replacements and deletes as well.
	var preflight func() error
	if guard != nil {
		preflight = func() error { return guard.verify(ctx, vm, d, guard.initial) }
	}

	if err := vm.StrictShutdownChecked(ctx, seconds, subject, preflight); err != nil {
		return err
	}

	cfg, err = vm.GetVMForWrite(ctx, generation)
	if err != nil {
		return err
	}

	if err := guard.matches(cfg); err != nil {
		return err
	}

	status, err = vm.GetVMStatus(ctx)
	if err != nil {
		return err
	}

	if err := requireOffline(status); err != nil {
		return err
	}

	if err := guard.verify(ctx, vm, d, status); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("verify shutdown: %w", err)
	}

	if err := os.Remove(path); err != nil {
		return fmt.Errorf("cannot retire strict shutdown guard: %w", err)
	}

	return syncShutdownDir()
}

func strictActiveConfig(ctx context.Context, vm *vms.Client, generation string) (*vms.GetResponseData, error) {
	current := &vms.GetResponseBody{}
	if err := vm.DoRequest(ctx, http.MethodGet, vm.ExpandPath("config?current=1"), nil, current); err != nil || current.Data == nil {
		return nil, errors.New("cannot verify active VM configuration")
	}

	if err := current.Data.CheckGeneration(generation); err != nil {
		return nil, err
	}

	if generation == "" && current.Data.VMGenerationID != nil && *current.Data.VMGenerationID != "" {
		return nil, errors.New("missing VM generation in state")
	}

	if current.Data.Lock != nil && *current.Data.Lock != "" {
		return nil, errors.New("strict operation refused a locked guest")
	}

	return current.Data, nil
}

// An isolated media edit cannot carry a power transition or another update.
func onlyMediaChanged(d *schema.ResourceData) bool {
	return onlyChanged(d, mkCDROM)
}

func onlyChanged(d *schema.ResourceData, fields ...string) bool {
	if !d.HasChanges(fields...) {
		return false
	}

	for key, field := range VM().Schema {
		if !slices.Contains(fields, key) && (!field.Computed || field.Optional) && d.HasChange(key) {
			return false
		}
	}

	return true
}

func swapStrictMedia(ctx context.Context, vm *vms.Client, d *schema.ResourceData, cfg *vms.GetResponseData, subject string) error {
	old, next := d.GetChange(mkCDROM)
	before, _ := cdromFiles(old.([]any))

	after, _ := cdromFiles(next.([]any))
	tray := strictTrayChange(d)

	if len(before) != len(old.([]any)) || len(after) != len(next.([]any)) {
		return errors.New("ambiguous CD-ROM interfaces")
	}

	if tray && !validTrayChange(d, before, after) {
		if len(before) > 1 {
			return errors.New("remove the complete set of three or four installer ISOs and change boot from ide2 to scsi0 in a separate stopped update")
		}

		return errors.New("change only ide3. Add or remove the empty drive while stopped, swap ISO media while running")
	}

	if !tray && len(before) != len(after) {
		return errors.New("strict live media changes require unchanged CD-ROM interfaces")
	}

	status, err := vm.GetVMStatus(ctx)
	if err != nil {
		return err
	}

	if d.Get(mkStarted) == false {
		if err := requireOffline(status); err != nil {
			return err
		}
	} else if status.Status != "running" || (status.Lock != nil && *status.Lock != "") ||
		(status.HA != nil && bool(status.HA.Managed)) || (status.QMPStatus != nil && *status.QMPStatus != "running") {
		return errors.New("expected a running unmanaged installer")
	}
	generation := d.Get(mkGenerationID).(string)

	active, err := strictActiveConfig(ctx, vm, generation)
	if err != nil {
		return err
	}

	if tray {
		if !sameTrayConfig(cfg, active, before, vm.VMID, true) || cfg.Digest == nil || *cfg.Digest == "" || subject == "" {
			return errors.New("unverified current or effective CD-ROM configuration, digest or task subject")
		}
	} else {
		for slot := range after {
			if _, ok := before[slot]; !ok || !isOpticalDrive(cfg.StorageDevices[slot], vm.VMID) ||
				!isOpticalDrive(active.StorageDevices[slot], vm.VMID) {
				return errors.New("strict live media changes require existing optical drives")
			}
		}
	}

	state, err := verifiedMediaSwap(ctx, vm, d, status, before, after, cfg.Digest, subject)
	if err != nil {
		return err
	}

	if err := d.Set(mkCDROM, state); err != nil {
		return fmt.Errorf("store CD-ROM state: %w", err)
	}

	return nil
}

// Reserve the VMID immediately before dispatch. A lost response leaves the
// marker in the existing persistent guard directory across receipt rotation.
func prepareVMDelete(d *schema.ResourceData, id int, status *vms.GetStatusResponseData) error {
	if strictShutdown(d) {
		if err := requireOffline(status); err != nil {
			return err
		}
	}

	if err := checkShutdownFence(d, id); err != nil {
		return err
	}

	if os.Getenv(shutdownDir) == "" {
		return nil
	}

	if err := os.Mkdir(deleteFence(id), 0o700); err != nil {
		return errors.New("cannot reserve VM delete")
	}

	return syncShutdownDir()
}

func finishVMDelete(id int) error {
	if os.Getenv(shutdownDir) == "" {
		return nil
	}

	if err := os.Remove(deleteFence(id)); err != nil {
		return fmt.Errorf("retire VM delete guard: %w", err)
	}

	return syncShutdownDir()
}
