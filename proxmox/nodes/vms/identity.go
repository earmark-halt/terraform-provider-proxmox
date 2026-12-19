/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package vms

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/bpg/terraform-provider-proxmox/proxmox/api"
	"github.com/bpg/terraform-provider-proxmox/proxmox/nodes/tasks"
)

// UnverifiedGeneration marks a partial create. The engine can mark an ID returned with an error as tainted. A later
// apply must not replace a VM before the operator has checked the binding.
// PVE generation IDs are UUIDs, so this value cannot be a valid generation.
const UnverifiedGeneration = "unverified"

// CheckGeneration detects an ID reused by another VM or restored from a
// snapshot. Import and the first refresh of legacy state have no prior ID.
func (v *GetResponseData) CheckGeneration(expected string) error {
	if expected == UnverifiedGeneration {
		return errors.New("unverified VM after a partial create. Verify ownership before recovering state through import")
	}

	if expected != "" && (v.VMGenerationID == nil || *v.VMGenerationID != expected) {
		return errors.New("VM generation no longer matches state. Verify ownership and any restore before re-importing")
	}

	return nil
}

// GetVMForWrite rejects changed and locked guests, even without a refresh.
func (c *Client) GetVMForWrite(ctx context.Context, generation string) (*GetResponseData, error) {
	cfg, err := c.GetVM(ctx)
	if err != nil {
		return nil, err
	}

	if err = cfg.CheckGeneration(generation); err != nil {
		return nil, err
	}

	if generation == "" && cfg.VMGenerationID != nil && *cfg.VMGenerationID != "" {
		return nil, errors.New("missing VM generation in state. Verify the VM and refresh the binding before modifying it")
	}

	if cfg.Lock != nil && *cfg.Lock != "" {
		return nil, fmt.Errorf("VM %d is locked, check the outstanding operation", c.VMID)
	}

	return cfg, nil
}

// IsAbsent distinguishes a missing VM config from a missing disk, task,
// route or storage. PVE can return HTTP 500 for all of them.
func (c *Client) IsAbsent(err error) bool {
	e, ok := errors.AsType[*api.HTTPError](err)
	if !ok || (e.Code != http.StatusInternalServerError && e.Code != http.StatusNotFound) {
		return false
	}

	path := fmt.Sprintf("nodes/%s/qemu-server/%d.conf", c.NodeName, c.VMID)

	return strings.Contains(e.Message, "Configuration file '"+path+"' does not exist")
}

// ConfirmDeletion independently checks the VM configuration after a completed
// delete. An ambiguous response leaves the state binding for reconciliation.
func (c *Client) ConfirmDeletion(ctx context.Context) error {
	_, err := c.GetVM(ctx)
	if c.IsAbsent(err) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("could not confirm deletion of VM %d: %w", c.VMID, err)
	}

	return fmt.Errorf("configuration still exists after deleting VM %d", c.VMID)
}

// DeleteStoppedVM checks the binding again after power operations. A failed
// confirmation is not an invitation to submit another DELETE.
func (c *Client) DeleteStoppedVM(ctx context.Context, generation string, purge, unreferenced bool) tasks.TaskResult {
	if err := c.checkStoppedVM(ctx, generation, nil); err != nil {
		return tasks.TaskFailed(err)
	}

	res := c.DeleteVM(ctx, purge, unreferenced)
	if res.Err() != nil {
		return res
	}

	return res.WithError(c.ConfirmDeletion(ctx))
}

func (c *Client) checkStoppedVM(ctx context.Context, generation string, check func(*GetStatusResponseData) error) error {
	if _, err := c.GetVMForWrite(ctx, generation); err != nil {
		return err
	}

	status, err := c.GetVMStatus(ctx)
	if err != nil {
		return err
	}

	if status.Status != "stopped" || (status.Lock != nil && *status.Lock != "") {
		return fmt.Errorf("VM %d was not confirmed stopped", c.VMID)
	}

	if check != nil {
		if err := check(status); err != nil {
			return err
		}
	}

	return nil
}

// DeleteStoppedVMChecked is the SDKv2 single-dispatch path. PVE may remove
// VM-specific ACLs during qmdestroy even when purge is false.
func (c *Client) DeleteStoppedVMChecked(
	ctx context.Context, generation string, purge, unreferenced bool, subject string,
	check func(*GetStatusResponseData) error,
) tasks.TaskResult {
	ctx = api.WithoutReadRetries(ctx)

	if !validWorkerSubject(subject) {
		return tasks.TaskFailed(errors.New("cannot verify VM delete principal"))
	}

	if err := c.checkStoppedVM(ctx, generation, check); err != nil {
		return tasks.TaskFailed(err)
	}

	upid, err := c.deleteVMOnce(ctx, purge, unreferenced)
	if err != nil {
		return tasks.TaskFailed(fmt.Errorf("delete outcome unconfirmed, reconcile before retrying: %w", err))
	}

	result := tasks.TaskOK().WithUPID(*upid)
	// Check the response even when optional receipt recording is disabled.
	receipt := taskReceipt{Operation: "delete", Node: c.NodeName, VMID: c.VMID}
	if err := receipt.response(upid, nil); err != nil {
		return result.WithError(err)
	}

	if err := c.waitForVMWorker(ctx, *upid, subject, "qmdestroy"); err != nil {
		return result.WithError(err)
	}

	err = c.ConfirmDeletion(ctx)
	if ctx.Err() != nil {
		return result.WithError(ctx.Err())
	}

	if c.auditDeniedAfterDestroy(err) {
		return tasks.TaskOKWithWarnings([]string{
			"Verified qmdestroy completed with OK. The final configuration read was denied VM.Audit on this VM. " +
				"Current absence and storage cleanup were not independently verified.",
		}).WithUPID(*upid)
	}

	return result.WithError(err)
}

// Only a postcondition read for this VM can take this path. Never use this
// predicate in refresh, import, preflight or general absence detection.
func (c *Client) auditDeniedAfterDestroy(err error) bool {
	e, ok := errors.AsType[*api.HTTPError](err)
	if !ok || e.Code != http.StatusForbidden {
		return false
	}

	want := fmt.Sprintf("Permission check failed (/vms/%d, VM.Audit)", c.VMID)
	msg := strings.TrimSpace(e.Message)

	return msg == want || msg == "Forbidden ("+want+")"
}
