# Correlate a VM request with its Proxmox task

For local runs, set `PROXMOX_VE_TASK_DIR` to an absolute directory on a private filesystem before invoking Terraform or OpenTofu. This is optional. The provider creates one file per dispatch attempt. It adds no fields to resource state. You can leave `TF_LOG` and `TF_LOG_PROVIDER` unset.

```sh
umask 077
export PROXMOX_VE_TASK_DIR="$(mktemp -d "$PWD/receipts.XXXXXXXX")"
terraform apply saved.plan
```

Use a fresh directory for each apply, outside version control, with mode `0700`. Keep the directory and its parents under the control of the user running the provider. The directory must exist on the **plugin host**. A remote runner needs its own protected storage. Do not publish the files. A UPID contains a node name and an authentication principal.

## Read the response

Each `<request_id>.jsonl` file has mode `0600`. Each line is a JSON object. The first line is synced before sending the request. The second line records the dispatch result before any status poll. A process exit can leave only the first line, or an incomplete file. Treat missing, malformed, partial or contradictory records as an unknown outcome. An error opening or writing the initial record prevents dispatch. A failure writing the response can occur after PVE received the request.

| Field                        | Meaning                                                                                                                      |
| ---------------------------- | ---------------------------------------------------------------------------------------------------------------------------- |
| `version`                    | Format version 1                                                                                                             |
| `request_id`                 | Unique attempt, also available as `pve_request_id` in plugin debug events                                                    |
| `resource_type`              | SDK or Framework resource type, or `qemu` for a direct VM client                                                             |
| `node`, `vmid`               | Target VM                                                                                                                    |
| `source_node`, `source_vmid` | Source of a clone or migration                                                                                               |
| `operation`                  | `create`, `clone`, `update`, `start`, `shutdown`, `stop`, `reboot`, `delete`, `template`, `resize`, `move_disk` or `migrate` |
| `status`                     | `pending`, `accepted`, `mismatch`, `no_upid` or `unknown`                                                                    |
| `upid`                       | Original task identifier from response `data`, or JSON null                                                                  |

A resource may dispatch several operations. Match its type, node and explicit VM ID to the saved plan. The provider protocol does not supply the full HCL instance address. Keep each directory specific to one cluster and run. For clones, match the task against the **source** and verify the destination independently.

- `pending` records intent. It cannot establish whether the write reached PVE.
- `accepted` identifies a worker. Look up that exact identifier on its node and check the task identity, principal, final status and exit code. Verify the target configuration independently, including pending changes. A failed worker still has its original identifier.
- `mismatch` preserves a well-formed response for a different worker and stops the operation before polling. When receipts are enabled, the provider checks the worker type, node and VM ID for VM operations. For disk moves and resizes it checks only the node because the worker ID can include disk addresses. Check the authenticated principal and full target independently.
- `no_upid` records a successful response with no worker ID. A worker can finish within `background_delay` and return a synchronous null response. This can occur on ordinary updates and on guarded media updates in older versions. It does not establish which worker ran.
- `unknown` gives no evidence of acceptance. A failed dispatch or a missing required ID can leave this result even when a VM exists.

Guarded media updates now omit `background_delay`. Each POST requires its own original `qmconfig` UPID, including a separate boot correction. A null or empty response leaves an `unknown` receipt. The provider will not send a correction after an unconfirmed media change. Keep the original guard and [verify the completed change independently](../resources/virtual_environment_vm.md#recover-a-completed-media-change-after-a-lost-response). A history entry with the same principal and start second cannot identify a request.

Never substitute the latest entry from task history. After an interruption, stop writes, preserve the original state and plan, and verify ownership, locks and configuration independently. Use refresh for an existing binding. Only import an independently verified, unbound VM into a single owner. Review the next plan before any further writes. A receipt alone grants no authority to import, unlock or delete a guest.
