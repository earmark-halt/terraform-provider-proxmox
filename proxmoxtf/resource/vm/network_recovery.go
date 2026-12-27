/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package resource

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"

	"github.com/bpg/terraform-provider-proxmox/proxmox"
	"github.com/bpg/terraform-provider-proxmox/proxmox/nodes/vms"
	"github.com/bpg/terraform-provider-proxmox/proxmoxtf/resource/vm/network"
)

const networkRecoveryEnv = "PROXMOX_VE_NETWORK_RECOVERY"

func networkRecoveryEnabled() bool {
	_, ok := os.LookupEnv(networkRecoveryEnv)
	return ok
}

func networkFence(id int) string {
	return filepath.Join(os.Getenv(shutdownDir), fmt.Sprintf("network-%d.pending", id))
}

// Bind the intent to both network inventories and the rest of the original
// configuration. Keep the configuration itself out of the persistent guard.
func networkProof(vm *vms.Client, from, to strictNIC, digest string, rest [sha256.Size]byte) string {
	input := fmt.Sprintf("%q:%d:%q:%q:%s:%x", vm.NodeName, vm.VMID, from.value(), to.value(), digest, rest)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(input)))
}

func claimNetworkGuard(id int, proof string) (os.FileInfo, error) {
	f, err := os.OpenFile(networkFence(id), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("persist private network guard: %w", err)
	}

	marker, err := f.Stat()
	if err == nil {
		_, err = f.WriteString(proof)
	}

	if err == nil {
		err = f.Sync()
	}

	if err = errors.Join(err, f.Close()); err != nil {
		return nil, fmt.Errorf("persist private network guard: %w", err)
	}

	return marker, syncShutdownDir()
}

func verifyNetworkGuard(d *schema.ResourceData, id int, marker os.FileInfo, proof string) error {
	if err := checkVMFences(d, id, nil, marker); err != nil {
		return err
	}

	stored, err := os.ReadFile(networkFence(id))
	if err != nil || string(stored) != proof {
		return errors.New("network guard does not match the original request and VM configuration")
	}

	return nil
}

// Only refresh the prior binding after independent reconciliation. The
// original guard must survive the refresh, even when all checks succeed.
func recoverNetwork(ctx context.Context, d *schema.ResourceData, client proxmox.Client, id int) diag.Diagnostics {
	pin, err := url.ParseQuery(os.Getenv(networkRecoveryEnv))
	before, ok := networkBinding(d.Get(network.MkNetworkDevice).([]any))

	priorDigest := pin.Get("before")
	if err != nil || mediaRecoveryEnabled() || !ok || !networkPolicy(d) || d.IsNewResource() || id <= 0 || d.Get(mkVMID) != id ||
		pin.Get("node") != d.Get(mkNodeName) || pin.Get("vmid") != d.Id() || pin.Get("vmgenid") != d.Get(mkGenerationID) ||
		!mediaConfigDigest.MatchString(priorDigest) || !mediaConfigDigest.MatchString(pin.Get("digest")) || priorDigest == pin.Get("digest") {
		return diag.Errorf("Network recovery requires the original strict binding and independently verified identity and digests")
	}

	if _, err = privateShutdownDir(shutdownDir); err != nil {
		return diag.FromErr(err)
	}

	marker, err := os.Lstat(networkFence(id))
	if err != nil {
		return diag.Errorf("Network recovery requires the original private guard")
	}

	if err = checkVMFences(d, id, nil, marker); err != nil {
		return diag.FromErr(err)
	}

	node, err := client.Cluster().GetVMNodeName(ctx, id)
	if err != nil || node == nil || *node != pin.Get("node") {
		return diag.Errorf("Cannot verify the original network recovery node")
	}

	vm := client.Node(*node).VM(id)

	cfg, err := vm.GetVMForWrite(ctx, pin.Get("vmgenid"))
	if err != nil {
		return diag.FromErr(err)
	}

	after := strictNIC{}

	if before == (strictNIC{}) {
		device := cfg.NetworkDevices["net0"]
		if device == nil || device.Bridge == nil || device.MACAddress == nil || device.Firewall == nil {
			return diag.Errorf("Missing target net0 during recovery")
		}

		after = strictNIC{Bridge: *device.Bridge, MAC: *device.MACAddress, Firewall: bool(*device.Firewall)}
	}

	if err = authorizeNetworkChange(vm, pin.Get("vmgenid"), priorDigest, before, after); err != nil {
		return diag.FromErr(err)
	}

	snap, err := readNetworkSnapshot(ctx, vm, d, cfg, after)
	if err != nil {
		return diag.FromErr(err)
	}

	expected := url.Values{
		"node": {vm.NodeName}, "vmid": {strconv.Itoa(id)}, "vmgenid": {d.Get(mkGenerationID).(string)}, "pid": {"0"},
		"before": {priorDigest}, "digest": {snap.digest}, "net0": {after.value()},
	}
	if !reflect.DeepEqual(pin, expected) {
		return diag.Errorf("Network result disagrees with independent evidence")
	}

	if err = verifyNetworkGuard(d, id, marker, networkProof(vm, before, after, priorDigest, snap.rest)); err != nil {
		return diag.FromErr(err)
	}

	if err = ctx.Err(); err != nil {
		return diag.FromErr(err)
	}

	if diags := network.ReadNetworkDeviceObjects(d, snap.cfg); diags.HasError() {
		return diags
	}

	return diag.Diagnostics{{
		Severity: diag.Warning,
		Summary:  "Verified network binding only. The original network guard remains active",
		Detail:   "Use refresh-only and verify the saved binding and VM independently before retiring the guard.",
	}}
}
