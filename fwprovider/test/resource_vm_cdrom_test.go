//go:build acceptance || all

//testacc:tier=heavy
//testacc:resource=vm

/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package test

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

func TestAccResourceVMCDROM(t *testing.T) {
	t.Parallel()

	te := InitEnvironment(t)

	tests := []struct {
		name  string
		steps []resource.TestStep
	}{
		{"default no cdrom", []resource.TestStep{{
			Config: te.RenderConfig(`
				resource "proxmox_virtual_environment_vm" "test_cdrom" {
					node_name = "{{.NodeName}}"
					started   = false
					name 	  = "test-cdrom"
				}`),
			Check: NoResourceAttributesSet("proxmox_virtual_environment_vm.test_cdrom", []string{"cdrom.#"}),
		}}},
		{"none cdrom", []resource.TestStep{
			{
				Config: te.RenderConfig(`
				resource "proxmox_virtual_environment_vm" "test_cdrom" {
					node_name = "{{.NodeName}}"
					started   = false
					name 	  = "test-cdrom"
					cdrom {
						file_id   = "none"
					}
				}`),
				Check: ResourceAttributes("proxmox_virtual_environment_vm.test_cdrom", map[string]string{
					"cdrom.0.file_id": "none",
				}),
			},
			{
				RefreshState: true,
			},
		}},
		{"sata cdrom", []resource.TestStep{
			{
				Config: te.RenderConfig(`
				resource "proxmox_virtual_environment_vm" "test_cdrom" {
					node_name = "{{.NodeName}}"
					started   = false
					name 	  = "test-cdrom"
					cdrom {
						file_id   = "none"
						interface = "sata3"	
					}
				}`),
				Check: ResourceAttributes("proxmox_virtual_environment_vm.test_cdrom", map[string]string{
					"cdrom.0.interface": "sata3",
				}),
			},
			{
				RefreshState: true,
			},
		}},
		{"scsi cdrom", []resource.TestStep{
			{
				Config: te.RenderConfig(`
				resource "proxmox_virtual_environment_vm" "test_cdrom" {
					node_name = "{{.NodeName}}"
					started   = false
					name 	  = "test-cdrom"
					cdrom {
						file_id   = "none"
						interface = "scsi5"	
					}
				}`),
				Check: ResourceAttributes("proxmox_virtual_environment_vm.test_cdrom", map[string]string{
					"cdrom.0.interface": "scsi5",
				}),
			},
			{
				RefreshState: true,
			},
		}},
		{"enable cdrom", []resource.TestStep{
			{
				Config: te.RenderConfig(`
				resource "proxmox_virtual_environment_vm" "test_cdrom" {
					node_name = "{{.NodeName}}"
					started   = false
					name 	  = "test-cdrom"
					cdrom {
						file_id   = "none"
					}
				}`),
				Check: ResourceAttributes("proxmox_virtual_environment_vm.test_cdrom", map[string]string{
					"cdrom.0.file_id": "none",
				}),
			},
			{
				Config: te.RenderConfig(`
				resource "proxmox_virtual_environment_vm" "test_cdrom" {
					node_name = "{{.NodeName}}"
					started   = false
					name 	  = "test-cdrom"
					cdrom {
						file_id   = "cdrom"
					}
				}`),
				Check: ResourceAttributes("proxmox_virtual_environment_vm.test_cdrom", map[string]string{
					"cdrom.0.file_id": "cdrom",
				}),
			},
		}},
		{"remove cdrom block on the default interface", removeCDROMSteps(te, "", "ide3")},
		{"remove cdrom block on sata", removeCDROMSteps(te, `interface = "sata3"`, "sata3")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: te.AccProviders,
				Steps:                    tt.steps,
			})
		})
	}
}

func removeCDROMSteps(te *Environment, interfaceAttr, iface string) []resource.TestStep {
	const name = "proxmox_virtual_environment_vm.test_cdrom"

	checkDrives := func(attached bool) resource.TestCheckFunc {
		return func(s *terraform.State) error {
			rs, ok := s.RootModule().Resources[name]
			if !ok {
				return fmt.Errorf("%s not found in state", name)
			}

			vmID, err := strconv.Atoi(rs.Primary.Attributes["vm_id"])
			if err != nil {
				return fmt.Errorf("failed to parse vm_id: %w", err)
			}

			vmConfig, err := te.NodeClient().VM(vmID).GetVM(context.Background())
			if err != nil {
				return fmt.Errorf("failed to get VM config: %w", err)
			}

			if attached {
				if _, exists := vmConfig.StorageDevices[iface]; !exists {
					return fmt.Errorf("%s is missing in Proxmox", iface)
				}

				return nil
			}

			for device, drive := range vmConfig.StorageDevices {
				if drive != nil {
					return fmt.Errorf("%s (%s) is still attached in Proxmox after the cdrom block was removed", device, drive.FileVolume)
				}
			}

			return nil
		}
	}

	return []resource.TestStep{
		{
			Config: te.RenderConfig(`
			resource "proxmox_virtual_environment_vm" "test_cdrom" {
				node_name = "{{.NodeName}}"
				started   = false
				name 	  = "test-cdrom"
				cdrom {
					file_id = "none"
					` + interfaceAttr + `
				}
			}`),
			Check: resource.ComposeTestCheckFunc(
				ResourceAttributes(name, map[string]string{"cdrom.0.interface": iface}),
				checkDrives(true),
			),
		},
		{
			Config: te.RenderConfig(`
			resource "proxmox_virtual_environment_vm" "test_cdrom" {
				node_name = "{{.NodeName}}"
				started   = false
				name 	  = "test-cdrom"
			}`),
			Check: resource.ComposeTestCheckFunc(
				NoResourceAttributesSet(name, []string{"cdrom.#"}),
				checkDrives(false),
			),
		},
	}
}

func TestAccResourceVMMultipleCDROM(t *testing.T) {
	t.Parallel()
	te := InitEnvironment(t)
	const name = "proxmox_virtual_environment_vm.test"

	config := func(blocks string) string {
		return te.RenderConfig(`
   resource "proxmox_virtual_environment_vm" "test" {
    node_name = "{{.NodeName}}"
    started = false
    on_boot = false
    name = "test-multiple-cdrom"
    ` + blocks + `
   }
  `)
	}

	const first = `cdrom { file_id = "none" }`
	const second = `cdrom {
    file_id = "none"
    interface = "sata1"
   }`
	const third = `cdrom {
    file_id = "none"
    interface = "ide2"
   }`

	tests := []struct {
		name  string
		steps []resource.TestStep
	}{
		{"defaults and sparse removal", []resource.TestStep{
			{Config: config(first + "\n" + second + "\n" + third), Check: ResourceAttributes(name, map[string]string{
				"cdrom.#": "3", "cdrom.0.interface": "ide3", "cdrom.1.interface": "sata1", "cdrom.2.interface": "ide2",
			})},
			{RefreshState: true},
			{ResourceName: name, ImportState: true, ImportStateIdFunc: vmImportID(name), ImportStateCheck: func(states []*terraform.InstanceState) error {
				if len(states) != 1 {
					return fmt.Errorf("expected one VM, got %d", len(states))
				}

				a := states[0].Attributes
				if a["cdrom.#"] != "3" || a["cdrom.0.interface"] != "ide2" || a["cdrom.1.interface"] != "ide3" || a["cdrom.2.interface"] != "sata1" {
					return fmt.Errorf("expected three CD-ROMs sorted by interface on import")
				}

				return nil
			}},
			{Config: config(third + "\n" + second + "\n" + first), PlanOnly: true},
			{Config: config(first + "\n" + third), Check: ResourceAttributes(name, map[string]string{"cdrom.#": "2", "cdrom.1.interface": "ide2"})},
			{Config: config(""), Check: NoResourceAttributesSet(name, []string{"cdrom.#"})},
		}},
		{"explicit boot order", []resource.TestStep{
			{Config: config(first + "\n" + `boot_order = ["ide3"]`)},
			{
				Config: config(first + "\n" + second + "\n" + `boot_order = ["ide3"]`),
				Check:  ResourceAttributes(name, map[string]string{"boot_order.#": "1", "boot_order.0": "ide3"}),
			},
		}},
		{"duplicate default", []resource.TestStep{
			{Config: config(first + "\n" + first), PlanOnly: true, ExpectError: regexp.MustCompile("collides with cdrom")},
		}},
		{"cloud-init default", []resource.TestStep{
			{Config: config(third + "\ninitialization {}"), PlanOnly: true, ExpectError: regexp.MustCompile("collides with initialization")},
		}},
		{"disk collision", []resource.TestStep{
			{Config: config(second + "\n" + `disk { interface = "sata1" }`), PlanOnly: true, ExpectError: regexp.MustCompile("collides with disk")},
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resource.ParallelTest(t, resource.TestCase{ProtoV6ProviderFactories: te.AccProviders, Steps: tt.steps})
		})
	}
}

// TestAccResourceVMStrictMedia checks an installer with no guest agent.
// Supply a disposable bootable ISO that stays running at the boot menu.
func TestAccResourceVMStrictMedia(t *testing.T) {
	iso := os.Getenv("TEST_INSTALLER_ISO")
	if iso == "" {
		t.Skip("requires TEST_INSTALLER_ISO")
	}
	for _, key := range []string{"PROXMOX_VE_TASK_DIR", "PROXMOX_VE_SHUTDOWN_DIR"} {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, dir)
	}
	te := InitEnvironment(t)
	const name = "proxmox_virtual_environment_vm.installer"
	config := func(file string, strict bool) string {
		return te.RenderConfig(fmt.Sprintf(`
resource "proxmox_virtual_environment_vm" "installer" {
  node_name = "{{.NodeName}}"
  started = true
  strict_shutdown = %t
  agent { enabled = false }
  boot_order = ["ide3"]
  cdrom {
    interface = "ide3"
    file_id = %q
  }
}`, strict, file))
	}
	var pid int
	since := time.Now().Unix()
	check := func(file string) resource.TestCheckFunc {
		return func(state *terraform.State) error {
			id := state.RootModule().Resources[name].Primary.ID
			n, err := strconv.Atoi(id)
			if err != nil {
				return err
			}
			vm := te.NodeClient().VM(n)
			st, err := vm.GetVMStatus(t.Context())
			if err != nil {
				return err
			}
			if st.Status != "running" || st.PID == nil || *st.PID <= 0 || (pid != 0 && *st.PID != pid) {
				return fmt.Errorf("installer process changed")
			}
			pid = *st.PID
			cfg, err := vm.GetVM(t.Context())
			if err != nil {
				return err
			}
			if cd := cfg.StorageDevices["ide3"]; cd == nil || cd.FileVolume != file {
				return fmt.Errorf("unexpected installer medium")
			}
			counts, err := vmTaskCounts(te, id, since)
			if err != nil {
				return err
			}
			if counts["qmstart"] != 1 || counts["qmshutdown"]+counts["qmstop"]+counts["qmreboot"] != 0 {
				return fmt.Errorf("unexpected power tasks %v", counts)
			}
			return nil
		}
	}
	resource.Test(t, resource.TestCase{ProtoV6ProviderFactories: te.AccProviders, Steps: []resource.TestStep{
		{Config: config(iso, true), Check: check(iso)},
		{Config: config("none", true), Check: check("none")},
		{Config: config(iso, true), Check: check(iso)},
		// Restore the fixture's normal teardown policy explicitly.
		{Config: config(iso, false), Check: check(iso)},
	}})
}
