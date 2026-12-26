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
	"reflect"
	"regexp"
	"slices"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"

	"github.com/bpg/terraform-provider-proxmox/proxmox/nodes/vms"
)

var trayISO = regexp.MustCompile(`^[a-zA-Z0-9_.-]+:iso/[^/,=:\s]+\.[iI][sS][oO]$`)

func strictTrayProfile(d *schema.ResourceData) bool {
	return strictShutdown(d) && strictStart(d) && slices.Equal(d.Get(mkBootOrder).([]any), []any{"scsi0"})
}

func validateTrayPolicy(d *schema.ResourceData) error {
	if d.Get(mkReconcileCDBoot) != true {
		return nil
	}

	if !strictTrayProfile(d) || d.Get(mkStrictStart) != true || d.Get(mkStrictShutdown) != true ||
		d.Get(mkRebootAfterCreation) == true || d.Get(mkRebootAfterUpdate) == true || d.Get(mkStopOnDestroy) == true || !explicitDiskBoot(d) {
		return errors.New("reconcile_cdrom_boot_order requires strict_start, strict_shutdown, boot_order=[scsi0] and no automatic reboot or stop")
	}

	return nil
}

// A computed or refreshed order is not authorization to write boot.
func explicitDiskBoot(d *schema.ResourceData) bool {
	raw := d.GetRawConfig()
	if raw.IsNull() || !raw.IsKnown() {
		return false
	}

	order := raw.GetAttr(mkBootOrder)
	if order.IsNull() || !order.IsWhollyKnown() || order.LengthInt() != 1 {
		return false
	}

	first := order.AsValueSlice()[0]

	return !first.IsNull() && first.AsString() == "scsi0"
}

// Intercept the whole plan, including a mixed power or hardware change, before
// the general offline path has a chance to shut down or start a VM.
func strictTrayChange(d *schema.ResourceData) bool {
	if !d.HasChange(mkCDROM) || !strictStart(d) || !strictShutdown(d) {
		return false
	}

	if d.Get(mkReconcileCDBoot) == true {
		return true
	}

	old, next := d.GetChange(mkCDROM)
	before, _ := cdromFiles(old.([]any))
	after, _ := cdromFiles(next.([]any))
	_, had := before["ide3"]
	_, has := after["ide3"]

	prior, _ := d.GetChange(mkBootOrder)
	fromInstaller := slices.Equal(prior.([]any), []any{"ide2"})
	// Catch partial, live and mixed changes as well. A three-drive
	// installer has no ide3 to trigger the data tray guard below.
	if len(old.([]any)) == 3 && (fromInstaller || len(after) == 0 && strictTrayProfile(d)) {
		return true
	}

	if installerMedia(before) && len(after) == 0 && fromInstaller {
		return true
	}

	return (had || has) && (strictTrayProfile(d) || slices.Equal(prior.([]any), []any{"scsi0"})) &&
		(len(before) <= 1 || len(after) <= 1)
}

// Live replacement requires an existing fourth drive on ide3.
func installerMedia(files map[string]string) bool {
	return len(files) == 4 && offlineInstallerMedia(files)
}

func offlineInstallerMedia(files map[string]string) bool {
	return (len(files) == 3 || len(files) == 4 && trayISO.MatchString(files["ide3"])) &&
		trayISO.MatchString(files["ide0"]) && trayISO.MatchString(files["ide1"]) && trayISO.MatchString(files["ide2"])
}

func validTrayChange(d *schema.ResourceData, before, after map[string]string) bool {
	if !explicitDiskBoot(d) || !strictTrayProfile(d) {
		return false
	}

	// One offline request removes the complete installer set and pins the
	// OS disk. The guest must already have stopped before planning.
	if offlineInstallerMedia(before) && len(after) == 0 {
		prior, _ := d.GetChange(mkBootOrder)

		return d.Get(mkStarted) == false && d.Get(mkReconcileCDBoot) != true &&
			slices.Equal(prior.([]any), []any{"ide2"}) && d.HasChange(mkBootOrder) && onlyChanged(d, mkCDROM, mkBootOrder)
	}

	if !onlyMediaChanged(d) || len(before) > 1 || len(after) > 1 ||
		d.Get(mkRebootAfterCreation) == true || d.Get(mkRebootAfterUpdate) == true {
		return false
	}

	if d.Get(mkStarted) == false {
		return (len(before) == 0 && after["ide3"] == "none") || (before["ide3"] == "none" && len(after) == 0)
	}

	return (before["ide3"] == "none" || trayISO.MatchString(before["ide3"])) &&
		(after["ide3"] == "none" || trayISO.MatchString(after["ide3"]))
}

// A new pending change can appear between two otherwise independent applies.
// Never apply it implicitly by starting or shutting down the guest.
func trayPowerChange(d *schema.ResourceData) bool {
	if !d.HasChange(mkStarted) || !strictTrayProfile(d) {
		return false
	}

	blocks := d.Get(mkCDROM).([]any)
	files, _ := cdromFiles(blocks)

	return len(blocks) == 0 || d.Get(mkReconcileCDBoot) == true || (len(files) == 1 && files["ide3"] == "none")
}

// Pin the first configuration observed during this apply. Neither the
// presence of a drive nor permission to correct boot is needed for reads.
type trayPowerGuard struct {
	cfg     *vms.GetResponseData
	initial *vms.GetStatusResponseData
}

func (g *trayPowerGuard) matches(cfg *vms.GetResponseData) error {
	if g != nil && !reflect.DeepEqual(g.cfg, cfg) {
		return errors.New("VM configuration changed during the power transition")
	}

	return nil
}

// Repeat the current/effective/pending checks at the dispatch boundary and
// after the original task. Bracket the final status read with configuration
// reads because the power endpoints do not accept a config digest.
func (g *trayPowerGuard) verify(ctx context.Context, vm *vms.Client, d *schema.ResourceData, status *vms.GetStatusResponseData) error {
	if g == nil {
		return nil
	}

	if err := checkTraySnapshot(ctx, vm, d, g.cfg, status, "scsi0"); err != nil {
		return err
	}

	last, err := vm.GetVMForWrite(ctx, d.Get(mkGenerationID).(string))
	if err != nil {
		return err
	}

	return g.matches(last)
}

func (t *vmPowerTracker) checkTrayPower(ctx context.Context, vm *vms.Client, d *schema.ResourceData, cfg *vms.GetResponseData) error {
	blocks := d.Get(mkCDROM).([]any)

	files, _ := cdromFiles(blocks)
	if !onlyChanged(d, mkStarted) || (len(blocks) != 0 && (len(blocks) != 1 || files["ide3"] != "none")) {
		return errors.New("apply only started with an empty or absent ide3")
	}

	status, err := vm.GetVMStatus(ctx)
	if err != nil {
		return err
	}

	if (d.Get(mkStarted) == true && requireOffline(status) != nil) || (d.Get(mkStarted) == false && status.Status != "running") {
		return errors.New("unexpected VM power state before a separate power change")
	}

	t.tray = &trayPowerGuard{cfg: cfg, initial: status}

	return checkTraySnapshot(ctx, vm, d, cfg, status, "scsi0")
}

// Do not turn a pre-existing boot conflict into a regular boot_order diff.
func checkTraySnapshot(ctx context.Context, vm *vms.Client, d *schema.ResourceData,
	cfg *vms.GetResponseData, status *vms.GetStatusResponseData, boot string,
) error {
	blocks := d.Get(mkCDROM).([]any)
	files, _ := cdromFiles(blocks)

	snap, err := readMediaSnapshot(ctx, vm, d.Get(mkGenerationID).(string), []string{boot}, blocks, files, status, true)
	if err != nil {
		return err
	}

	if snap.pending != "" || snap.active != "order="+boot || cfg.Digest == nil || snap.digest != *cfg.Digest {
		return errors.New("unexpected active or pending configuration for the data CD-ROM")
	}

	return nil
}

// Ordinary refresh ignores unmanaged slots. Here the absence of ide3 must
// also be verified. Keep the rest of the device inventory intact.
func sameTrayConfig(cfg, current *vms.GetResponseData, files map[string]string, id int, requireSCSI0 bool) bool {
	effective := *cfg

	effective.BootOrder = current.BootOrder // checked separately against /pending
	if !reflect.DeepEqual(&effective, current) || cfg.CDROM != nil {
		return false
	}

	disk := cfg.StorageDevices["scsi0"]
	if disk == nil && requireSCSI0 {
		return false
	}

	if disk != nil && (disk.FileVolume == "" || disk.IsCloudInitDrive(id) || (disk.Media != nil && *disk.Media != "disk")) {
		return false
	}

	for slot, file := range files {
		if dev := cfg.StorageDevices[slot]; !isOpticalDrive(dev, id) || dev.FileVolume != file {
			return false
		}
	}

	for slot, dev := range cfg.StorageDevices {
		if _, managed := files[slot]; !managed && dev != nil && (slot == "ide3" || (dev.Media != nil && *dev.Media == "cdrom")) {
			return false
		}
	}

	return true
}

func samePendingDrive(item vms.PendingConfigItem, cfg *vms.GetResponseData) bool {
	value, ok := item.Value.(string)
	if !ok || value == "" {
		return false
	}

	raw, err := json.Marshal(value)
	if err != nil {
		return false
	}
	var dev vms.CustomStorageDevice

	return json.Unmarshal(raw, &dev) == nil && reflect.DeepEqual(cfg.StorageDevices[item.Key], &dev)
}
