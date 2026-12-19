//go:build acceptance || all

//testacc:tier=light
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
	"strconv"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/stretchr/testify/require"
)

// The operator supplies an unused disposable ID with VM-specific access.
// The fixture never grants permissions or attempts administrative cleanup.
// Run once per allocation because deleting the VM also removes its direct ACL.
func TestAccResourceVMScopedDelete(t *testing.T) {
	raw := os.Getenv("PROXMOX_VE_ACC_SCOPED_DELETE_ID")
	if raw == "" {
		t.Skip("requires an explicitly reserved disposable VMID with VM-specific access")
	}
	id, err := strconv.Atoi(raw)
	require.NoError(t, err)
	require.GreaterOrEqual(t, id, 100)
	require.NotEmpty(t, os.Getenv("PROXMOX_VE_SHUTDOWN_DIR"))
	require.NotEmpty(t, os.Getenv("PROXMOX_VE_TASK_DIR"))
	te := InitEnvironment(t)
	const name = "proxmox_virtual_environment_vm.scoped"
	cfg := fmt.Sprintf(`
provider "proxmox" {
  insecure = false
}
resource "proxmox_virtual_environment_vm" "scoped" {
  node_name = %q
  vm_id = %d
  started = false
  on_boot = false
  stop_on_destroy = false
  purge_on_destroy = false
  delete_unreferenced_disks_on_destroy = false
}`, te.NodeName, id)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: te.AccProviders,
		Steps: []resource.TestStep{
			{Config: cfg, Check: resource.ComposeTestCheckFunc(resource.TestCheckResourceAttr(name, "vm_id", raw), resource.TestCheckResourceAttr(name, "started", "false"))},
			{Config: cfg, PlanOnly: true},
			{Config: cfg, Destroy: true},
		},
	})
}
