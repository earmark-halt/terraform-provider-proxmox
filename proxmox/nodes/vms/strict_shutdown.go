/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package vms

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bpg/terraform-provider-proxmox/proxmox/api"
	"github.com/bpg/terraform-provider-proxmox/proxmox/nodes/tasks"
)

// CreateVMChecked binds direct SDKv2 creates to the exact worker before
// allowing the VM to be started or modified. Never repeat an ambiguous POST.
func (c *Client) CreateVMChecked(ctx context.Context, body *CreateRequestBody, subject string) tasks.TaskResult {
	if !validWorkerSubject(subject) || c.VMID != body.VMID {
		return tasks.TaskFailed(errors.New("cannot verify VM create identity"))
	}

	ctx = api.WithoutReadRetries(ctx)

	upid, err := c.CreateVMAsync(ctx, body)
	if err != nil {
		return tasks.TaskFailed(fmt.Errorf("creation unconfirmed, reconcile before retrying: %w", err))
	}

	result := tasks.TaskOK().WithUPID(*upid)

	receipt := taskReceipt{Operation: "create", Node: c.NodeName, VMID: c.VMID}
	if err := receipt.response(upid, nil); err != nil {
		return result.WithError(err)
	}

	return result.WithError(c.waitForVMWorker(ctx, *upid, subject, "qmcreate"))
}

// StrictShutdown dispatches at most one shutdown. The caller must fence the
// operation, bound its context and independently verify the stopped guest.
func (c *Client) StrictShutdown(ctx context.Context, seconds int, subject string) error {
	if !validWorkerSubject(subject) {
		return errors.New("strict shutdown requires a known task subject")
	}

	var ping struct {
		Data json.RawMessage `json:"data"`
	}
	if err := c.DoRequest(ctx, http.MethodPost, c.ExpandPath("agent/ping"), nil, &ping); err != nil ||
		(string(ping.Data) != "null" && string(ping.Data) != "{}") {
		return errors.New("strict shutdown requires a responsive QEMU guest agent")
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("before shutdown: %w", err)
	}

	// Use an unconditional integer field so zero cannot be omitted.
	body := &struct {
		ForceStop int `url:"forceStop"`
		Timeout   int `url:"timeout"`
	}{ForceStop: 0, Timeout: seconds}

	response := &ShutdownResponseBody{}
	if err := c.requestTask(ctx, "shutdown", http.MethodPost, c.ExpandPath("status/shutdown"), body, response, &response.Data); err != nil {
		return errors.New("strict shutdown dispatch failed or response unknown. Check the private receipt")
	}

	if response.Data == nil {
		return errors.New("strict shutdown returned no worker identifier")
	}

	return c.waitForVMWorker(ctx, *response.Data, subject, "qmshutdown")
}

func validWorkerSubject(subject string) bool {
	user, token, hasToken := strings.Cut(subject, "!")
	return user != "" && (!hasToken || (token != "" && !strings.Contains(token, "!")))
}

// Poll the original worker only. Validate the principal on every response.
func (c *Client) waitForVMWorker(ctx context.Context, upid, subject, kind string) error {
	user, token, hasToken := strings.Cut(subject, "!")

	id, err := tasks.ParseTaskID(upid)
	if err != nil || id.NodeName != c.NodeName || id.ID != strconv.Itoa(c.VMID) || id.Type != kind || id.User != subject {
		return errors.New("unexpected VM worker identity")
	}

	path, err := c.Tasks().BuildPath(upid, "status")
	if err != nil {
		return err
	}

	for {
		var result struct {
			Data workerStatus `json:"data"`
		}
		if err := c.DoRequest(ctx, http.MethodGet, path, nil, &result); err != nil {
			return errors.New("cannot read the original VM task")
		}

		task := result.Data
		// The UPID contains the full principal. PVE reports its two parts
		// separately in task status. Password and ticket logins have no tokenid.
		reported, present := task["tokenid"]
		if task["upid"] != upid || task["user"] != user || present != hasToken || reported != token {
			return errors.New("cannot verify the original VM task")
		}

		if kind != "qmshutdown" && (task["node"] != id.NodeName || task["type"] != kind || task["id"] != id.ID) {
			return errors.New("cannot verify the VM target in task status")
		}

		if task["status"] == "stopped" && task["exitstatus"] == "OK" {
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("verify VM worker: %w", err)
			}

			return nil
		}

		if task["status"] != "running" || task["exitstatus"] != "" {
			return errors.New("VM task did not finish with OK")
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for VM worker: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// Keep strict decoding local to verified VM operations. The standard struct decoder accepts
// duplicate keys and treats null as an absent string, losing evidence about
// whether the worker ran under a token.
type workerStatus map[string]string

func (s *workerStatus) UnmarshalJSON(raw []byte) error {
	if *s != nil {
		return errors.New("duplicate VM task data")
	}

	dec := json.NewDecoder(bytes.NewReader(raw))

	open, err := dec.Token()
	if err != nil || open != json.Delim('{') {
		return errors.New("invalid VM task status")
	}

	fields := make(workerStatus)

	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return fmt.Errorf("read VM task key: %w", err)
		}

		name, ok := key.(string)
		if !ok {
			return errors.New("invalid VM task field")
		}

		switch strings.ToLower(name) {
		case "user", "tokenid", "upid", "status", "exitstatus", "node", "id", "type":
			if _, seen := fields[name]; seen || name != strings.ToLower(name) {
				return errors.New("ambiguous VM task field")
			}

			var value *string
			if err := dec.Decode(&value); err != nil || value == nil {
				return errors.New("invalid VM task value")
			}

			fields[name] = *value
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return fmt.Errorf("skip VM task field: %w", err)
			}
		}
	}

	*s = fields

	return nil
}
