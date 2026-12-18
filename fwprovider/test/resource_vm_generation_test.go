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
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

func TestAccResourceVMGeneration(t *testing.T) {
	t.Parallel()

	for _, typ := range []string{"proxmox_virtual_environment_vm", "proxmox_vm"} {
		t.Run(typ, func(t *testing.T) {
			t.Parallel()
			te := InitEnvironment(t)
			name := typ + ".test"

			extra := ""
			if typ == "proxmox_virtual_environment_vm" {
				extra = "started = false\non_boot = false"
			}

			config := func(text string) string {
				return te.RenderConfig(fmt.Sprintf(`
          resource "%s" "test" {
            node_name = "{{.NodeName}}"
            name = "test-generation"
            description = %q
            %s
          }
        `, typ, text, extra))
			}
			var generation string
			check := resource.TestCheckResourceAttrWith(name, "vm_generation_id", func(v string) error {
				if v == "" {
					return fmt.Errorf("missing VM generation ID")
				}

				if generation != "" && v != generation {
					return fmt.Errorf("unexpected VM generation change")
				}

				generation = v

				return nil
			})
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: te.AccProviders,
				Steps: []resource.TestStep{
					{Config: config("initial"), Check: check},
					{RefreshState: true, Check: check},
					{Config: config("updated"), Check: check},
					{Config: config("updated"), PlanOnly: true},
					{
						ResourceName: name, ImportState: true, ImportStateIdFunc: func(s *terraform.State) (string, error) {
							rs := s.RootModule().Resources[name]
							if rs == nil {
								return "", fmt.Errorf("missing VM binding")
							}

							key := "id"
							if typ == "proxmox_virtual_environment_vm" {
								key = "vm_id"
							}

							return rs.Primary.Attributes["node_name"] + "/" + rs.Primary.Attributes[key], nil
						},
						ImportStateCheck: func(res []*terraform.InstanceState) error {
							if len(res) != 1 || res[0].Attributes["vm_generation_id"] != generation {
								return fmt.Errorf("import lost the generation ID")
							}

							return nil
						},
					},
				},
			})
		})
	}
}
