//go:build acceptance || all

//testacc:tier=medium
//testacc:resource=vm

/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package test

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

func TestAccResourceVMEFIImport(t *testing.T) {
	t.Parallel()

	source := os.Getenv("PROXMOX_VE_ACC_EFI_VARS")
	if source == "" {
		t.Skip("PROXMOX_VE_ACC_EFI_VARS must identify a disposable 4m EFI VARS image on the node")
	}

	te := InitEnvironment(t)

	const name = "proxmox_virtual_environment_vm.test"

	config := func(image, description, marker string) string {
		return te.RenderConfig(fmt.Sprintf(`
			resource "proxmox_virtual_environment_vm" "test" {
				node_name   = "{{.NodeName}}"
				name        = "test-efi-import"
				description = %q
				started     = false
				on_boot     = false
				machine     = "q35"
				bios        = "ovmf"

				efi_disk {
					datastore_id      = "local-lvm"
					file_format       = "raw"
					type              = "4m"
					pre_enrolled_keys = true
					import_from       = %q
					ms_cert           = %q
				}

				tpm_state {
					datastore_id = "local-lvm"
					version      = "v2.0"
				}
			}`, description, image, marker))
	}

	// Import does not recover the source. Drop both initialization options
	// from HCL and check that a later enrollment edit still fails closed.
	inherited := strings.ReplaceAll(config(source, "updated", "2023k"), fmt.Sprintf("import_from       = %q", source), "")
	inherited = strings.ReplaceAll(inherited, `ms_cert           = "2023k"`, "")

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: te.AccProviders,
		Steps: []resource.TestStep{
			{
				Config: config(source, "initial", "2023k"),
				Check: resource.ComposeTestCheckFunc(
					ResourceAttributes(name, map[string]string{
						"efi_disk.0.type": "4m", "efi_disk.0.ms_cert": "2023k", "tpm_state.0.version": "v2.0", "started": "false",
					}),
					resource.TestCheckNoResourceAttr(name, "efi_disk.0.import_from"),
				),
			},
			{RefreshState: true},
			{Config: config("local:import/unavailable.raw", "initial", "2023k"), PlanOnly: true},
			{
				Config: config("local:import/unavailable.raw", "updated", "2023k"),
				Check:  resource.TestCheckResourceAttr(name, "description", "updated"),
			},
			{
				ResourceName: name, ImportState: true, ImportStateIdFunc: vmImportID(name),
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					if len(states) != 1 || states[0].Attributes["efi_disk.0.ms_cert"] != "2023k" ||
						states[0].Attributes["efi_disk.0.import_from"] != "" || states[0].Attributes["tpm_state.0.version"] != "v2.0" {
						return fmt.Errorf("expected EFI and TPM metadata without an EFI import source")
					}

					return nil
				},
			},
			{Config: inherited, PlanOnly: true},
			{
				Config:   strings.ReplaceAll(inherited, "pre_enrolled_keys = true", "pre_enrolled_keys = false"),
				PlanOnly: true, ExpectError: regexp.MustCompile("cannot reinitialize"),
			},
			{Config: config(source, "updated", "2011"), PlanOnly: true, ExpectError: regexp.MustCompile("cannot reinitialize")},
		},
	})
}
