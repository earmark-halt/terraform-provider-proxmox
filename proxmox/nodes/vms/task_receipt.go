/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package vms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/bpg/terraform-provider-proxmox/proxmox/nodes/tasks"
)

type resourceKey struct{}

// WithTaskResource associates a VM request with its provider resource type.
// The protocol does not send the HCL instance address to the provider.
func WithTaskResource(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, resourceKey{}, name)
}

// A single file per attempt avoids shared offsets across plugin processes.
// Deliberately exclude configuration, HTTP headers, bodies and error text.
type taskReceipt struct {
	Version      int     `json:"version"`
	RequestID    string  `json:"request_id"`
	ResourceType string  `json:"resource_type"`
	Operation    string  `json:"operation"`
	Node         string  `json:"node"`
	VMID         int     `json:"vmid"`
	SourceNode   string  `json:"source_node,omitempty"`
	SourceVMID   int     `json:"source_vmid,omitempty"`
	Status       string  `json:"status"`
	UPID         *string `json:"upid"`
}

func (c *Client) receipt(ctx context.Context, operation string, body any) taskReceipt {
	typ, _ := ctx.Value(resourceKey{}).(string)
	if typ == "" {
		typ = "qemu"
	}

	r := taskReceipt{Version: 1, RequestID: uuid.NewString(), ResourceType: typ, Operation: operation, Node: c.NodeName, VMID: c.VMID, Status: "pending"}

	switch req := body.(type) {
	case *CreateRequestBody:
		// Strict config POSTs also use this type because UpdateRequestBody aliases CreateRequestBody.
		if operation == "create" {
			r.VMID = req.VMID
		}
	case *CloneRequestBody:
		r.SourceNode, r.SourceVMID = c.NodeName, c.VMID

		r.VMID = req.VMIDNew
		if req.TargetNodeName != nil && *req.TargetNodeName != "" {
			r.Node = *req.TargetNodeName
		}
	case *MigrateRequestBody:
		r.SourceNode, r.SourceVMID = c.NodeName, c.VMID
		r.Node = req.TargetNode
	}

	return r
}

func (r *taskReceipt) save(f *os.File) error {
	if err := json.NewEncoder(f).Encode(r); err != nil {
		return fmt.Errorf("write task receipt: %w", err)
	}

	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync task receipt: %w", err)
	}

	return nil
}

func (r *taskReceipt) begin(dir string) (*os.File, error) {
	info, err := os.Lstat(dir)
	if !filepath.IsAbs(dir) || err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return nil, errors.New("PROXMOX_VE_TASK_DIR must be an existing private absolute directory (0700)")
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open task receipt directory: %w", err)
	}
	defer root.Close()

	actual, err := root.Stat(".")
	if err != nil || !os.SameFile(info, actual) || actual.Mode().Perm() != 0o700 {
		return nil, errors.New("VM task directory changed before dispatch")
	}

	f, err := root.OpenFile(r.RequestID+".jsonl", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open new VM task receipt: %w", err)
	}

	if err = r.save(f); err != nil {
		_ = f.Close()
		return nil, err
	}

	return f, nil
}

// A clone or migration runs on the source. For HA-managed guests PVE
// may return a high-availability worker instead of the local QEMU worker.
func (r *taskReceipt) matches(id tasks.TaskID) bool {
	node, vmid := r.Node, r.VMID
	if r.SourceVMID != 0 {
		node, vmid = r.SourceNode, r.SourceVMID
	}

	kinds := map[string][]string{
		"create":   {"qmcreate", "qmrestore"},
		"clone":    {"qmclone"},
		"update":   {"qmconfig"},
		"start":    {"qmstart", "hastart"},
		"shutdown": {"qmshutdown", "hastop"},
		"stop":     {"qmstop", "hastop"},
		"reboot":   {"qmreboot"},
		"delete":   {"qmdestroy"},
		"template": {"qmtemplate"},
		"migrate":  {"qmigrate", "hamigrate"},
	}

	allowed, known := kinds[r.Operation]
	if !known {
		// Disk operations can have a compound worker ID.
		return id.NodeName == node
	}

	return id.NodeName == node && id.ID == strconv.Itoa(vmid) && slices.Contains(allowed, id.Type)
}

func (r *taskReceipt) response(id *string, requestErr error) error {
	r.Status = "unknown"

	if requestErr != nil {
		return requestErr
	}

	if id == nil || *id == "" {
		if r.Operation == "update" || r.Operation == "template" {
			r.Status = "no_upid"
		}

		return nil
	}

	parsed, err := tasks.ParseTaskID(*id)
	if err != nil || !strings.HasSuffix(*id, ":") || strings.ContainsAny(*id, "\r\n\t /") ||
		strings.Count(*id, ":") != 8 || !strings.Contains(parsed.User, "@") || strings.Contains(parsed.User, "=") {
		return errors.New("invalid VM task identifier in response, verify the target before retrying")
	}

	r.UPID = id
	if !r.matches(parsed) {
		r.Status = "mismatch"
		return errors.New("VM task response does not match the request. Verify the original worker and the target")
	}

	r.Status = "accepted"

	return nil
}

// requestTask records the original response before the first status read.
// If interrupted after the first sync, the pending receipt remains ambiguous.
func (c *Client) requestTask(ctx context.Context, operation, method, path string, body, response any, id **string) error {
	return c.recordTask(ctx, operation, body, id, func() error {
		return c.DoRequest(ctx, method, path, body, response)
	})
}

func (c *Client) recordTask(ctx context.Context, operation string, body any, id **string, dispatch func() error) error {
	dir := os.Getenv("PROXMOX_VE_TASK_DIR")
	if dir == "" {
		return dispatch()
	}

	receipt := c.receipt(ctx, operation, body)

	f, err := receipt.begin(dir)
	if err != nil {
		return err
	}

	*id = nil
	requestErr := dispatch()
	err = receipt.response(*id, requestErr)
	saveErr := receipt.save(f)

	closeErr := f.Close()
	if saveErr != nil || closeErr != nil {
		return fmt.Errorf("receipt %s failed after dispatch, verify the VM first: %w", receipt.RequestID, errors.Join(saveErr, closeErr))
	}

	tflog.Debug(ctx, "Recorded VM task response", map[string]any{"pve_request_id": receipt.RequestID, "operation": operation, "status": receipt.Status})

	return err
}
