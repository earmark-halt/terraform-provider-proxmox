/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package resource

import (
	"context"
	"errors"
	"strings"

	"github.com/hashicorp/go-cty/cty"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"

	"github.com/bpg/terraform-provider-proxmox/proxmox/nodes/vms"
)

// Only the create path may consume import_from. Read raw configuration because
// the SDK intentionally omits write-only values from the plan and state.
func efiConfigValue(raw cty.Value, key string) cty.Value {
	value, err := cty.GetAttrPath(mkEFIDisk).IndexInt(0).GetAttr(key).Apply(raw)
	if err != nil {
		return cty.NullVal(cty.String)
	}

	value, _ = value.Unmark()

	return value
}

func initializeEFIDisk(disk *vms.CustomEFIDisk, raw cty.Value) error {
	source := efiConfigValue(raw, mkEFIDiskImportFrom)
	marker := efiConfigValue(raw, mkEFIDiskMSCert)

	if !source.IsKnown() || !marker.IsKnown() {
		return errors.New("EFI initialization parameters must be known at create time")
	}

	if !source.IsNull() {
		disk.FileVolume = strings.TrimSuffix(disk.FileVolume, ":1") + ":0"
		disk.ImportFrom = new(source.AsString())
	}

	if !marker.IsNull() {
		disk.MSCert = new(marker.AsString())
	}

	return nil
}

// A write-only source is absent after import. A caller can also omit the
// optional certificate marker. Keep the guard for an existing marked disk
// and for guests with a TPM, without changing legacy unmarked EFI-only VMs.
func protectExistingEFI(before, after, tpm any) bool {
	oldDisks, _ := before.([]any)
	newDisks, _ := after.([]any)
	devices, _ := tpm.([]any)

	if len(oldDisks) == 0 || len(newDisks) == 0 {
		return false
	}

	disk, _ := oldDisks[0].(map[string]any)
	marker, _ := disk[mkEFIDiskMSCert].(string)

	return marker != "" || len(devices) > 0
}

func efiInitializationDiff(_ context.Context, d *schema.ResourceDiff, _ any) error {
	raw := d.GetRawConfig()
	source := efiConfigValue(raw, mkEFIDiskImportFrom)
	marker := efiConfigValue(raw, mkEFIDiskMSCert)
	initializing := !source.IsNull() || !marker.IsNull()

	if initializing && len(d.Get(mkClone).([]any)) != 0 {
		return errors.New("efi_disk.import_from and ms_cert cannot be used with clone")
	}

	if d.Id() == "" {
		return nil
	}

	before, after := d.GetChange(mkEFIDisk)

	oldTPM, _ := d.GetChange(mkTPMState)
	if !initializing && !protectExistingEFI(before, after, oldTPM) {
		return nil
	}

	if len(before.([]any)) == 0 {
		return errors.New("efi_disk.import_from and ms_cert can only initialize a new VM")
	}

	// Reallocating an EFI disk would discard firmware changes made in the guest.
	if d.HasChanges(mkEFIDisk+".0."+mkEFIDiskMSCert, mkEFIDisk+".0."+mkEFIDiskPreEnrolledKeys,
		mkEFIDisk+".0."+mkEFIDiskFileFormat, mkEFIDisk+".0."+mkEFIDiskType) {
		return errors.New("cannot reinitialize an existing EFI disk in place: use an explicit VM replacement or update the keys in the guest")
	}

	return nil
}

// Never keep stale device state or silently allocate fresh firmware for an
// existing binding. Import starts without a prior hardware configuration.
func checkManagedFirmware(cfg *vms.GetResponseData, efi, tpm any) error {
	priorEFI, _ := efi.([]any)
	priorTPM, _ := tpm.([]any)

	if len(priorEFI) > 0 && (cfg.EFIDisk == nil || cfg.EFIDisk.FileVolume == "") {
		return errors.New("previously managed EFI disk is missing. Verify the VM and recover its variable store before proceeding")
	}

	if len(priorTPM) > 0 && (cfg.TPMState == nil || cfg.TPMState.FileVolume == "") {
		return errors.New("previously managed TPM state is missing. Verify the VM and recover the original TPM before proceeding")
	}

	return nil
}
