/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package resource

import (
	"testing"

	"github.com/hashicorp/go-cty/cty"
	"github.com/stretchr/testify/require"

	"github.com/bpg/terraform-provider-proxmox/proxmox/nodes/vms"
)

func TestInitializeEFIDisk(t *testing.T) {
	t.Parallel()

	config := func(source, marker cty.Value) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			mkEFIDisk: cty.ListVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
				mkEFIDiskImportFrom: source, mkEFIDiskMSCert: marker,
			})}),
		})
	}
	disk := &vms.CustomEFIDisk{FileVolume: "local-lvm:1"}
	omitted := cty.NullVal(cty.String)
	require.NoError(t, initializeEFIDisk(disk, config(omitted, omitted)))
	require.Equal(t, "local-lvm:1", disk.FileVolume)
	require.Nil(t, disk.ImportFrom)
	require.Nil(t, disk.MSCert)
	require.Error(t, initializeEFIDisk(disk, config(cty.UnknownVal(cty.String), omitted)))
	require.NoError(t, initializeEFIDisk(disk, config(cty.StringVal("/tmp/vars.raw"), cty.StringVal("2023k"))))
	require.Equal(t, "local-lvm:0", disk.FileVolume)
	require.Equal(t, "/tmp/vars.raw", *disk.ImportFrom)
	require.Equal(t, "2023k", *disk.MSCert)
}

func TestCheckManagedFirmware(t *testing.T) {
	t.Parallel()

	cfg := &vms.GetResponseData{}
	existing := []any{map[string]any{"datastore_id": "local-lvm"}}

	require.NoError(t, checkManagedFirmware(cfg, nil, nil))
	require.ErrorContains(t, checkManagedFirmware(cfg, existing, nil), "EFI disk is missing")
	require.ErrorContains(t, checkManagedFirmware(cfg, nil, existing), "TPM state is missing")
	cfg.EFIDisk = &vms.CustomEFIDisk{FileVolume: "local-lvm:vm-100-disk-0"}
	require.ErrorContains(t, checkManagedFirmware(cfg, existing, existing), "TPM state is missing")
	cfg.TPMState = &vms.CustomTPMState{FileVolume: "local-lvm:vm-100-disk-1"}
	require.NoError(t, checkManagedFirmware(cfg, existing, existing))
}

func TestProtectExistingEFI(t *testing.T) {
	t.Parallel()

	unmarked := []any{map[string]any{mkEFIDiskType: "4m"}}
	marked := []any{map[string]any{mkEFIDiskMSCert: "2023k"}}
	tpm := []any{map[string]any{mkTPMStateVersion: "v2.0"}}

	require.True(t, protectExistingEFI(marked, unmarked, nil))
	require.True(t, protectExistingEFI(unmarked, unmarked, tpm))
	require.False(t, protectExistingEFI(unmarked, unmarked, nil))
	require.False(t, protectExistingEFI(nil, marked, tpm))
	require.False(t, protectExistingEFI(marked, nil, tpm))
}
