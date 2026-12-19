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
	digest  string
	pending string
	state   []any
	other   map[string]any
}

func readMediaSnapshot(ctx context.Context, vm *vms.Client,
	generation string, order []string, blocks []any, expected map[string]string,
	initial *vms.GetStatusResponseData,
) (mediaSnapshot, error) {
	var snap mediaSnapshot
	if generation == "" || len(order) == 0 || initial.PID == nil || *initial.PID <= 0 || initial.Uptime == nil {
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

	if current.BootOrder == nil || current.BootOrder.Order == nil || !slices.Equal(*current.BootOrder.Order, order) {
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

	seen := map[string]bool{}
	for _, item := range items {
		if item.Key == "" || seen[item.Key] || (item.Delete != nil && *item.Delete != 0) {
			return snap, errors.New("ambiguous pending configuration")
		}

		seen[item.Key] = true
		if _, managed := expected[item.Key]; !managed && item.Key != "digest" {
			snap.other[item.Key] = item.Value
		}

		if item.Key == "boot" {
			if item.Value != "order="+strings.Join(order, ";") {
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

	effective := "order=" + strings.Join(order, ";")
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

	if last.Digest == nil || *last.Digest != snap.digest {
		return snap, errors.New("configuration changed during media verification")
	}

	status, err := vm.GetVMStatus(ctx)
	if err != nil {
		return snap, err
	}

	if status.Status != "running" || status.PID == nil || *status.PID != *initial.PID ||
		status.Uptime == nil || *status.Uptime < *initial.Uptime || (status.Lock != nil && *status.Lock != "") ||
		(status.HA != nil && bool(status.HA.Managed)) || (status.QMPStatus != nil && *status.QMPStatus != "running") {
		return snap, errors.New("installer identity or power state changed")
	}

	return snap, nil
}

func verifiedMediaSwap(ctx context.Context, vm *vms.Client, d *schema.ResourceData,
	initial *vms.GetStatusResponseData, before, after map[string]string, next []any,
) ([]any, error) {
	generation := d.Get(mkGenerationID).(string)

	order := make([]string, 0, len(d.Get(mkBootOrder).([]any)))
	for _, key := range d.Get(mkBootOrder).([]any) {
		order = append(order, key.(string))
	}

	old, _ := d.GetChange(mkCDROM)

	pre, err := readMediaSnapshot(ctx, vm, generation, order, old.([]any), before, initial)
	if err != nil {
		return nil, err
	}

	if pre.pending != "" {
		return nil, errors.New("existing pending boot change")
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
	updateCDROMs(body, before, after)

	if err := dispatchMediaOnce(ctx, vm, body); err != nil {
		return nil, err
	}

	post, err := readMediaSnapshot(ctx, vm, generation, order, next, after, initial)
	if err != nil {
		return nil, err
	}

	if !reflect.DeepEqual(pre.other, post.other) {
		return nil, errors.New("unrelated active VM change")
	}

	if post.pending != "" {
		// Only one changed drive and exactly that one appended entry can qualify.
		var changed []string

		for slot, file := range after {
			if before[slot] != file {
				changed = append(changed, slot)
			}
		}

		if len(changed) != 1 || slices.Contains(order, changed[0]) ||
			post.pending != "order="+strings.Join(order, ";")+";"+changed[0] || post.digest == pre.digest {
			return nil, errors.New("unattributed pending boot change")
		}

		if err := dispatchMediaOnce(ctx, vm, &vms.UpdateRequestBody{Digest: &post.digest, Revert: new("boot")}); err != nil {
			return nil, err
		}

		post, err = readMediaSnapshot(ctx, vm, generation, order, next, after, initial)
		if err != nil {
			return nil, err
		}

		if post.pending != "" || !reflect.DeepEqual(pre.other, post.other) {
			return nil, errors.New("boot revert not confirmed")
		}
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
