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
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"

	"github.com/bpg/terraform-provider-proxmox/proxmox/nodes/vms"
)

func mediaFence(id int) string {
	return filepath.Join(os.Getenv(shutdownDir), fmt.Sprintf("media-%d.pending", id))
}

type mediaSnapshot struct {
	status  *vms.GetStatusResponseData
	active  string
	config  *vms.GetResponseData
	digest  string
	pending string
	state   []any
	other   map[string]any
}

func readMediaSnapshot(ctx context.Context, vm *vms.Client,
	generation string, order []string, blocks []any, expected map[string]string,
	initial *vms.GetStatusResponseData, verifyDrives bool,
) (mediaSnapshot, error) {
	var snap mediaSnapshot

	offline := verifyDrives && initial.Status == "stopped"
	if generation == "" || len(order) == 0 || (!offline && (initial.PID == nil || *initial.PID <= 0 || initial.Uptime == nil || *initial.Uptime < 0)) {
		return snap, errors.New("missing installer identity or boot order")
	}

	cfg, err := vm.GetVMForWrite(ctx, generation)
	if err != nil {
		return snap, err
	}

	if cfg.Digest == nil || *cfg.Digest == "" {
		return snap, errors.New("missing configuration digest")
	}

	snap.digest = *cfg.Digest

	current, err := strictActiveConfig(ctx, vm, generation)
	if err != nil {
		return snap, err
	}

	if current.BootOrder == nil || current.BootOrder.Order == nil {
		return snap, errors.New("missing active boot order")
	}

	snap.active = "order=" + strings.Join(*current.BootOrder.Order, ";")
	if !slices.Equal(*current.BootOrder.Order, order) && (!offline || snap.active != "order=scsi0;ide3") {
		return snap, errors.New("unexpected active boot order")
	}

	for _, c := range []*vms.GetResponseData{cfg, current} {
		snap.state = cdromState(c.StorageDevices, vm.VMID, blocks, false)

		actual, _ := cdromFiles(snap.state)
		if !maps.Equal(actual, expected) {
			return snap, errors.New("unexpected CD-ROM media")
		}
	}

	items, err := vm.GetVMPendingConfig(ctx)
	if err != nil {
		return snap, err
	}

	snap.other = make(map[string]any)

	// A running installer boots from ide2. Its data disk need not be
	// scsi0. Check every storage slot against the pending view instead.
	liveInstaller := verifyDrives && !offline && installerMedia(expected) && slices.Equal(order, []string{"ide2"})

	seen := map[string]bool{}
	for _, item := range items {
		if item.Key == "" || seen[item.Key] || (item.Delete != nil && *item.Delete != 0) {
			return snap, errors.New("ambiguous pending configuration")
		}

		seen[item.Key] = true

		_, managed := expected[item.Key]
		bus := strings.TrimRight(item.Key, "0123456789")

		storage := liveInstaller && bus != item.Key && slices.Contains(vms.StorageInterfaces, bus)
		if verifyDrives && (managed || item.Key == "ide3" || item.Key == "scsi0" || storage) && !samePendingDrive(item, current) {
			return snap, errors.New("device conflicts with pending view")
		}

		if !managed && item.Key != "digest" && item.Key != "boot" {
			snap.other[item.Key] = item.Value
		}

		if item.Key == "boot" {
			if item.Value != snap.active {
				return snap, errors.New("conflicting current boot value")
			}

			if item.Pending != nil {
				snap.pending, _ = item.Pending.(string)
				if snap.pending == "" {
					return snap, errors.New("invalid pending boot order")
				}
			}
		} else if item.Pending != nil {
			return snap, errors.New("unrelated pending VM change")
		}
	}

	if !seen["boot"] {
		return snap, errors.New("missing boot in pending view")
	}

	if verifyDrives {
		for slot := range expected {
			if !seen[slot] {
				return snap, errors.New("missing optical drive in pending view")
			}
		}

		if liveInstaller {
			for slot := range current.StorageDevices {
				if !seen[slot] {
					return snap, errors.New("missing installer drive in pending view")
				}
			}
		}

		if (!liveInstaller && !seen["scsi0"]) || snap.other["vmgenid"] != generation || !sameTrayConfig(cfg, current, expected, vm.VMID, !liveInstaller) {
			return snap, errors.New("inconsistent current, effective or pending CD-ROM configuration")
		}
		// Compare every other decoded setting across the operation, including
		// devices which the pending endpoint may not enumerate.
		rest := *current
		rest.Digest = nil
		rest.BootOrder = nil

		rest.StorageDevices = maps.Clone(current.StorageDevices)
		for slot := range expected {
			delete(rest.StorageDevices, slot)
		}

		snap.config = &rest
	}

	effective := snap.active
	if snap.pending != "" {
		effective = snap.pending
	}

	if cfg.BootOrder == nil || cfg.BootOrder.Order == nil || "order="+strings.Join(*cfg.BootOrder.Order, ";") != effective {
		return snap, errors.New("inconsistent effective boot order")
	}

	last, err := vm.GetVMForWrite(ctx, generation)
	if err != nil {
		return snap, err
	}

	if last.Digest == nil || *last.Digest != snap.digest || (verifyDrives && !reflect.DeepEqual(cfg, last)) {
		return snap, errors.New("configuration changed during media verification")
	}

	status, err := vm.GetVMStatus(ctx)
	if err != nil {
		return snap, err
	}

	snap.status = status
	if offline {
		return snap, requireOffline(status)
	}

	if status.Status != "running" || status.PID == nil || *status.PID != *initial.PID ||
		status.Uptime == nil || *status.Uptime < *initial.Uptime || (status.Lock != nil && *status.Lock != "") ||
		(status.HA != nil && bool(status.HA.Managed)) || (status.QMPStatus != nil && *status.QMPStatus != "running") {
		return snap, errors.New("installer identity or power state changed")
	}

	return snap, nil
}

func verifiedMediaSwap(ctx context.Context, vm *vms.Client, d *schema.ResourceData,
	initial *vms.GetStatusResponseData, before, after map[string]string, originalDigest *string, subject string,
) ([]any, error) {
	generation := d.Get(mkGenerationID).(string)

	order := make([]string, 0, len(d.Get(mkBootOrder).([]any)))
	for _, key := range d.Get(mkBootOrder).([]any) {
		order = append(order, key.(string))
	}

	tray := strictTrayChange(d)
	// An installer swap keeps ide2 boot and its existing pending-only
	// correction rule. Check the full inventory and both workers just as
	// strictly as for a data tray.
	installer := strictStart(d) && slices.Equal(order, []string{"ide2"}) &&
		installerMedia(before) && installerMedia(after) && before["ide3"] != after["ide3"] &&
		before["ide0"] == after["ide0"] && before["ide1"] == after["ide1"] && before["ide2"] == after["ide2"]
	checked := tray || installer

	old, requested := d.GetChange(mkCDROM)
	next := requested.([]any)

	// validTrayChange permits a boot change only on complete installer removal.
	installExit := tray && d.HasChange(mkBootOrder)

	priorOrder := order
	if installExit {
		priorOrder = []string{"ide2"}
	}

	pre, err := readMediaSnapshot(ctx, vm, generation, priorOrder, old.([]any), before, initial, checked)
	if err != nil {
		return nil, err
	}

	if pre.pending != "" || pre.active != "order="+strings.Join(priorOrder, ";") {
		return nil, errors.New("existing boot order conflict")
	}

	if checked && (originalDigest == nil || pre.digest != *originalDigest) {
		return nil, errors.New("configuration changed before CD-ROM update")
	}

	if maps.Equal(before, after) {
		return pre.state, nil
	}

	path := mediaFence(vm.VMID)
	if err := os.Mkdir(path, 0o700); err != nil {
		return nil, fmt.Errorf("claim media guard: %w", err)
	}

	if err := syncShutdownDir(); err != nil {
		return nil, err
	}

	body := &vms.UpdateRequestBody{Digest: &pre.digest}

	body.Delete = updateCDROMs(body, before, after)
	if installExit {
		body.Boot = &vms.CustomBoot{Order: &order}
	}

	var worker string

	dispatch := func(req *vms.UpdateRequestBody) error {
		if !checked {
			return dispatchMediaOnce(ctx, vm, req)
		}

		var err error
		worker, err = vm.StrictMediaUpdateAfter(ctx, req, subject, worker)

		return err
	}

	if err := dispatch(body); err != nil {
		return nil, err
	}

	post, err := readMediaSnapshot(ctx, vm, generation, order, next, after, pre.status, checked)
	if err != nil {
		return nil, err
	}

	if !reflect.DeepEqual(pre.other, post.other) || !reflect.DeepEqual(pre.config, post.config) || (checked && pre.digest == post.digest) {
		return nil, errors.New("unexpected configuration or unchanged digest after media update")
	}

	if installExit {
		if post.pending != "" || post.active != "order=scsi0" {
			return nil, errors.New("unconfirmed boot order after installer removal")
		}
	} else if post.pending != "" || post.active != pre.active {
		// Only one changed drive and exactly that one appended entry can qualify.
		var changed []string

		for slot, file := range after {
			if before[slot] != file {
				changed = append(changed, slot)
			}
		}

		if len(changed) != 1 || slices.Contains(order, changed[0]) || post.digest == pre.digest ||
			(tray && d.Get(mkReconcileCDBoot) != true) {
			return nil, errors.New("CD-ROM boot change not authorized. Reconcile current and pending configuration")
		}

		appended := pre.active + ";" + changed[0]

		fix := &vms.UpdateRequestBody{Digest: &post.digest}
		switch {
		case post.active == pre.active && post.pending == appended:
			fix.Revert = new("boot")
		case tray && initial.Status == "stopped" && len(before) == 0 && post.active == appended && post.pending == "":
			// On a stopped VM an added empty tray can immediately alter boot.
			// Revert only affects pending keys, so restore the pinned order.
			fix.Boot = &vms.CustomBoot{Order: &order}
		default:
			return nil, errors.New("unattributed boot change")
		}

		if err := dispatch(fix); err != nil {
			return nil, err
		}

		final, err := readMediaSnapshot(ctx, vm, generation, order, next, after, post.status, checked)
		if err != nil {
			return nil, err
		}

		if final.pending != "" || final.active != pre.active || !reflect.DeepEqual(pre.other, final.other) ||
			!reflect.DeepEqual(pre.config, final.config) || (checked && final.digest == post.digest) {
			return nil, errors.New("boot correction not confirmed")
		}

		post = final
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("verify media: %w", err)
	}

	if err := os.Remove(path); err != nil {
		return nil, fmt.Errorf("retire media guard: %w", err)
	}

	return post.state, syncShutdownDir()
}

// A failed request might have applied the media change. Never redispatch it.
func dispatchMediaOnce(ctx context.Context, vm *vms.Client, body *vms.UpdateRequestBody) error {
	id, err := vm.UpdateVMAsync(ctx, body)
	if err != nil || id == nil || *id == "" {
		return err
	}

	return vm.Tasks().WaitForTask(ctx, *id).Err()
}
