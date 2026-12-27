/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package resource

import (
	"context"
	"errors"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"

	"github.com/bpg/terraform-provider-proxmox/proxmox"
	"github.com/bpg/terraform-provider-proxmox/proxmox/nodes/vms"
)

const mediaRecoveryEnv = "PROXMOX_VE_MEDIA_RECOVERY"

var mediaConfigDigest = regexp.MustCompile(`^[0-9a-f]{40}$`)

func mediaRecoveryEnabled() bool {
	_, enabled := os.LookupEnv(mediaRecoveryEnv)
	return enabled
}

// Derive the expected layout from the prior binding and the independently
// verified ide3 target, never from the newly observed devices. An empty
// boot slot means that this transition cannot be recovered.
func recoveryTransition(d *schema.ResourceData, target string) (string, []any) {
	blocks := d.Get(mkCDROM).([]any)

	before, slots := cdromFiles(blocks)
	if len(before) != len(blocks) {
		return "", nil
	}

	order := d.Get(mkBootOrder).([]any)
	running := d.Get(mkStarted) == true
	prior := before["ide3"]

	if !running && target == "absent" && slices.Equal(order, []any{"ide2"}) && offlineInstallerMedia(before) {
		return "scsi0", nil
	}

	if running && installerMedia(before) && slices.Equal(order, []any{"ide2"}) {
		if target == prior || !trayISO.MatchString(target) {
			return "", nil
		}

		// Keep all four positions, including a noncanonical HCL list order.
		// Do not mutate a shared map in the prior state on a failed read.
		next := slices.Clone(blocks)
		next[slices.Index(slots, "ide3")] = map[string]any{mkCDROMInterface: "ide3", mkCDROMFileID: target}

		return "ide2", next
	}

	if !slices.Equal(order, []any{"scsi0"}) || len(before) > 1 {
		return "", nil
	}

	switch {
	case !running && prior == "none" && target == "absent":
		return "scsi0", nil
	case !running && len(before) == 0 && target == "none",
		running && prior == "none" && trayISO.MatchString(target),
		running && trayISO.MatchString(prior) && target == "none":
		return "scsi0", []any{map[string]any{mkCDROMInterface: "ide3", mkCDROMFileID: target}}
	default:
		return "", nil
	}
}

func recoveryPower(status *vms.GetStatusResponseData, id int, running bool) bool {
	if status == nil || status.VMID == nil || *status.VMID != id {
		return false
	}

	if !running {
		return requireOffline(status) == nil
	}

	return status.Status == "running" && status.PID != nil && *status.PID > 0 && status.Uptime != nil && *status.Uptime >= 0 &&
		(status.QMPStatus == nil || *status.QMPStatus == "running") && (status.Lock == nil || *status.Lock == "") &&
		(status.HA == nil || !bool(status.HA.Managed))
}

// Compare every supplied field, including the exact volume names that older
// SDK state cannot distinguish within a datastore. Reject missing, repeated
// and unknown keys. Inputs and configuration must stay out of diagnostics.
func verifyRecoveryInventory(d *schema.ResourceData, expected url.Values, snap mediaSnapshot) error {
	cfg := snap.config
	if err := checkManagedFirmware(cfg, d.Get(mkEFIDisk), d.Get(mkTPMState)); err != nil {
		return err
	}

	pid := 0
	if snap.status.PID != nil {
		pid = *snap.status.PID
	}

	drives, _ := cdromFiles(snap.state)

	medium := drives["ide3"]
	if len(drives) == 0 {
		medium = "absent"
	}

	actual := url.Values{
		"node": {d.Get(mkNodeName).(string)}, "vmid": {d.Id()}, "vmgenid": {d.Get(mkGenerationID).(string)},
		"pid": {strconv.Itoa(pid)}, "digest": {snap.digest}, "ide3": {medium},
	}

	if cfg.SMBIOS != nil && cfg.SMBIOS.UUID != nil {
		actual.Set("uuid", *cfg.SMBIOS.UUID)
	}

	if uuid, ok := d.GetOk(mkSMBIOS + ".0." + mkSMBIOSUUID); ok && uuid != actual.Get("uuid") {
		return errors.New("SMBIOS UUID changed during media recovery")
	}

	if cfg.EFIDisk != nil {
		actual.Set("efidisk0", cfg.EFIDisk.FileVolume)
	}

	if cfg.TPMState != nil {
		actual.Set("tpmstate0", cfg.TPMState.FileVolume)
	}

	for slot, device := range cfg.StorageDevices {
		if device != nil {
			actual.Set(slot, device.FileVolume)
		}
	}

	for key := range snap.other {
		if strings.HasPrefix(key, "ide") && cfg.StorageDevices[key] == nil {
			return errors.New("unexpected IDE device in pending configuration")
		}
	}

	if !reflect.DeepEqual(expected, actual) {
		return errors.New("VM or configuration does not match the verified media recovery inputs")
	}

	return nil
}

// The original guard must stay in place throughout this read and when
// OpenTofu commits the refresh. The provider never retires it on this path.
func recoverMedia(ctx context.Context, d *schema.ResourceData, client proxmox.Client, id int) diag.Diagnostics {
	expected, err := url.ParseQuery(os.Getenv(mediaRecoveryEnv))

	boot, blocks := recoveryTransition(d, expected.Get("ide3"))
	if err != nil || id <= 0 || d.Get(mkVMID) != id || expected.Get("vmid") != d.Id() ||
		expected.Get("node") != d.Get(mkNodeName) || expected.Get("vmgenid") != d.Get(mkGenerationID) ||
		!mediaConfigDigest.MatchString(expected.Get("digest")) || d.IsNewResource() || d.Get(mkStrictStart) != true ||
		d.Get(mkStrictShutdown) != true || d.Get(mkReconcileCDBoot) == true || d.Get(mkTemplate) == true ||
		d.Get(mkRebootAfterCreation) == true || d.Get(mkRebootAfterUpdate) == true || boot == "" {
		return diag.Errorf("media recovery requires the previous strict VM binding and a supported media transition")
	}

	if _, err = privateShutdownDir(shutdownDir); err != nil {
		return diag.FromErr(err)
	}

	// Hold the directory open so its inode cannot be reused during verification.
	guard, err := os.OpenRoot(mediaFence(id))
	if err != nil {
		return diag.Errorf("media recovery requires the original private media guard")
	}
	defer guard.Close()

	marker, err := guard.Stat(".")
	if err != nil || !marker.IsDir() || marker.Mode().Perm() != 0o700 {
		return diag.Errorf("media recovery requires the original private media guard")
	}

	if err = checkVMFences(d, id, marker, nil); err != nil {
		return diag.FromErr(err)
	}

	node, err := client.Cluster().GetVMNodeName(ctx, id)
	if err != nil || node == nil || *node == "" || *node != d.Get(mkNodeName) {
		return diag.Errorf("cannot confirm the original VM node for media recovery")
	}

	vm := client.Node(*node).VM(id)
	running := d.Get(mkStarted) == true

	status, err := vm.GetVMStatus(ctx)
	if err != nil || !recoveryPower(status, id, running) {
		return diag.Errorf("cannot confirm the original VM power state for media recovery")
	}

	if running {
		// A PID by itself can be reused. Check the uptime floor recorded
		// before the original request, then verify monotonicity across reads.
		values := expected["min_uptime"]

		floor, parseErr := strconv.Atoi(expected.Get("min_uptime"))
		if len(values) != 1 || parseErr != nil || floor <= 0 || floor > *status.Uptime || strconv.Itoa(floor) != values[0] {
			return diag.Errorf("cannot establish continuous VM uptime for media recovery")
		}

		expected.Del("min_uptime")
	}

	files, _ := cdromFiles(blocks)

	snap, err := readMediaSnapshot(ctx, vm, d.Get(mkGenerationID).(string), []string{boot}, blocks, files, status, true)
	if err != nil {
		return diag.FromErr(err)
	}

	if snap.pending != "" || snap.active != "order="+boot || !recoveryPower(snap.status, id, running) {
		return diag.Errorf("unexpected power or boot state during media recovery")
	}

	if err = verifyRecoveryInventory(d, expected, snap); err != nil {
		return diag.FromErr(err)
	}

	if err = checkVMFences(d, id, marker, nil); err != nil {
		return diag.FromErr(err)
	}

	if err = ctx.Err(); err != nil {
		return diag.FromErr(err)
	}

	// Keep the rest of the binding intact. A subsequent ordinary refresh
	// must be reviewed for unrelated drift after reconciliation.
	if err = d.Set(mkCDROM, snap.state); err != nil {
		return diag.FromErr(err)
	}

	if err = d.Set(mkBootOrder, []string{boot}); err != nil {
		return diag.FromErr(err)
	}

	return diag.Diagnostics{{
		Severity: diag.Warning, Summary: "Verified media state only. The media guard remains active",
		Detail: "Use refresh-only. Check the saved binding and live VM independently before retiring the guard.",
	}}
}
