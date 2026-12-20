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
	"os"
	"path/filepath"
	"time"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"

	"github.com/bpg/terraform-provider-proxmox/proxmox/api"
	"github.com/bpg/terraform-provider-proxmox/proxmox/nodes/vms"
)

func strictStart(d *schema.ResourceData) bool {
	old, _ := d.GetChange(mkStrictStart)
	return old == true || d.Get(mkStrictStart) == true
}

func startFence(id int) string {
	return filepath.Join(os.Getenv(shutdownDir), fmt.Sprintf("start-%d.pending", id))
}

func (t *vmPowerTracker) startOnce(ctx context.Context, vm *vms.Client, d *schema.ResourceData) error {
	seconds := d.Get(mkTimeoutStartVM).(int)
	if seconds <= 0 || int64(seconds) > (1<<63-1)/int64(time.Second) || t.startSubject == "" {
		return errors.New("strict_start requires a positive, representable timeout and a known subject")
	}

	ctx, cancel := context.WithTimeout(api.WithoutReadRetries(ctx), time.Duration(seconds)*time.Second)
	defer cancel()

	t.startDeadline, _ = ctx.Deadline()
	generation := d.Get(mkGenerationID).(string)

	cfg, err := vm.GetVM(ctx)
	if err != nil {
		return err
	}

	if cfg.VMGenerationID == nil || *cfg.VMGenerationID == "" || (cfg.Lock != nil && *cfg.Lock != "") {
		return errors.New("strict_start requires a known VM generation and an unlocked VM")
	}
	if generation == "" && d.IsNewResource() {
		generation = *cfg.VMGenerationID
	}

	if generation == "" || cfg.CheckGeneration(generation) != nil {
		return errors.New("strict_start requires a verified VM generation")
	}

	if err := checkManagedFirmware(cfg, d.Get(mkEFIDisk), d.Get(mkTPMState)); err != nil {
		return err
	}

	status, err := vm.GetVMStatus(ctx)
	if err != nil {
		return err
	}

	if requireOffline(status) != nil {
		return errors.New("strict_start requires a confirmed stopped, unlocked, unmanaged VM")
	}

	if err := t.tray.matches(cfg); err != nil {
		return err
	}

	if err := t.tray.verify(ctx, vm, d, status); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("before strict start: %w", err)
	}
	// Survive process loss between sending the request and saving the UPID.
	// Only readAfterPower can retire this marker after confirming the VM.
	if err := os.Mkdir(startFence(vm.VMID), 0o700); err != nil {
		return errors.New("cannot claim strict start guard")
	}

	if err := syncShutdownDir(); err != nil {
		return err
	}

	if err := vm.StartVMChecked(ctx, seconds, t.startSubject); err != nil {
		return err
	}

	t.startGeneration = generation

	return nil
}

// Read the same VM without bypassing the guard on any subsequent invocation.
// No independent refresh may accept "running" while this marker exists.
func (t *vmPowerTracker) readAfterPower(ctx context.Context, vm *vms.Client, d *schema.ResourceData, m any) diag.Diagnostics {
	if t.startGeneration == "" {
		return vmRead(ctx, d, m)
	}

	ctx, cancel := context.WithDeadline(api.WithoutReadRetries(ctx), t.startDeadline)
	defer cancel()

	cfg, err := vm.GetVMForWrite(ctx, t.startGeneration)
	if err != nil {
		return diag.FromErr(err)
	}

	if err := checkManagedFirmware(cfg, d.Get(mkEFIDisk), d.Get(mkTPMState)); err != nil {
		return diag.FromErr(err)
	}

	status, err := vm.GetVMStatus(ctx)
	if err != nil {
		return diag.FromErr(err)
	}

	if status.Status != "running" || (status.PID != nil && *status.PID <= 0) || (status.QMPStatus != nil && *status.QMPStatus != "running") ||
		(status.Lock != nil && *status.Lock != "") || (status.HA != nil && bool(status.HA.Managed)) {
		return diag.Errorf("strict_start could not independently confirm the running VM")
	}
	if err := t.tray.matches(cfg); err != nil {
		return diag.FromErr(err)
	}

	if err := t.tray.verify(ctx, vm, d, status); err != nil {
		return diag.FromErr(err)
	}

	if err := d.Set(mkGenerationID, t.startGeneration); err != nil {
		return diag.FromErr(err)
	}

	diags := vmReadCustom(ctx, d, m, vm.VMID, cfg, status)
	if diags.HasError() {
		return diags
	}

	if err := ctx.Err(); err != nil {
		return append(diags, diag.FromErr(err)...)
	}

	if err := os.Remove(startFence(vm.VMID)); err != nil {
		return append(diags, diag.FromErr(err)...)
	}

	return append(diags, diag.FromErr(syncShutdownDir())...)
}
