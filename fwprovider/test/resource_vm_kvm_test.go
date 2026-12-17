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
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestAccResourceVMKVM(t *testing.T) {
	t.Parallel()

	te := InitEnvironment(t)

	const name = "proxmox_virtual_environment_vm.test"

	var id string

	config := func(started bool) string {
		return te.RenderConfig(fmt.Sprintf(`
			resource "proxmox_virtual_environment_vm" "test" {
				node_name = "{{.NodeName}}"
				name      = "test-kvm"
				kvm       = true
				started   = %t
				on_boot   = false
			}`, started))
	}

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: te.AccProviders,
		Steps: []resource.TestStep{
			{Config: config(false), Check: resource.ComposeTestCheckFunc(
				captureVMID(name, &id), checkVMStatus(te, &id, "stopped"),
				ResourceAttributes(name, map[string]string{"kvm": "true", "on_boot": "false"}),
			)},
			{RefreshState: true},
			{Config: config(true), Check: checkVMStatus(te, &id, "running")},
			{Config: config(false), Check: checkVMStatus(te, &id, "stopped")},
		},
	})
}
