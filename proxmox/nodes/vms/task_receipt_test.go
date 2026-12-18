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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const receiptID = "UPID:node-a:00000001:00000002:6300ABCD:qmcreate:100:test@pve!test:"

func TestTaskReceipt(t *testing.T) {
	t.Parallel()

	c := &Client{NodeName: "node-a", VMID: 0}
	ctx := WithTaskResource(t.Context(), "proxmox_vm")
	r := c.receipt(ctx, "create", &CreateRequestBody{VMID: 100, Description: new("not for logs")})
	require.Equal(t, 100, r.VMID)
	require.Equal(t, "proxmox_vm", r.ResourceType)
	require.Equal(t, "pending", r.Status)
	dir := t.TempDir()
	f, err := r.begin(dir)
	require.NoError(t, err)
	require.NoError(t, r.response(new(receiptID), nil))
	require.NoError(t, r.save(f))
	require.NoError(t, f.Close())

	file := filepath.Join(dir, r.RequestID+".jsonl")
	content, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.NotContains(t, string(content), "not for logs")

	info, err := os.Stat(file)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	var first, last taskReceipt
	parts := bytes.Split(bytes.TrimSpace(content), []byte("\n"))
	require.Len(t, parts, 2)
	require.NoError(t, json.Unmarshal(parts[0], &first))
	require.NoError(t, json.Unmarshal(parts[1], &last))
	require.Nil(t, first.UPID)
	assert.Equal(t, "pending", first.Status)
	assert.Equal(t, r, last)
	assert.Equal(t, "accepted", last.Status)
	assert.Equal(t, receiptID, *last.UPID)

	_, err = r.begin(dir)
	require.ErrorIs(t, err, os.ErrExist)
}

func TestTaskReceiptUncertainty(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		op     string
		id     *string
		err    error
		want   string
		failed bool
	}{
		{"create", new(receiptID), context.DeadlineExceeded, "unknown", true},
		{"create", nil, nil, "unknown", false},
		{"create", new(""), nil, "unknown", false},
		{"update", nil, nil, "no_upid", false},
		{"create", new("untrusted data"), nil, "unknown", true},
		{"create", new(receiptID + "\nextra:"), nil, "unknown", true},
	} {
		r := taskReceipt{Operation: tt.op}
		err := r.response(tt.id, tt.err)
		assert.Equal(t, tt.failed, err != nil)
		assert.Equal(t, tt.want, r.Status)
		assert.Nil(t, r.UPID)
	}
}

func TestCloneReceipt(t *testing.T) {
	t.Parallel()

	c := &Client{NodeName: "node-a", VMID: 100}
	r := c.receipt(t.Context(), "clone", &CloneRequestBody{VMIDNew: 102, TargetNodeName: new("node-b")})
	assert.Equal(t, "node-a", r.SourceNode)
	assert.Equal(t, 100, r.SourceVMID)
	assert.Equal(t, 102, r.VMID)
	assert.Equal(t, "node-b", r.Node)
}

func TestTaskReceiptDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "symlink")
	require.NoError(t, os.Symlink(dir, link))

	r := taskReceipt{RequestID: "test"}
	for _, path := range []string{"", ".", link, filepath.Join(dir, "missing")} {
		_, err := r.begin(path)
		require.Error(t, err)
	}

	require.NoError(t, os.Chmod(dir, 0o750))
	_, err := r.begin(dir)
	require.Error(t, err)
}

func TestConcurrentTaskReceipts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := &Client{NodeName: "node-a", VMID: 100}

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			r := c.receipt(t.Context(), "stop", nil)

			f, err := r.begin(dir)
			if assert.NoError(t, err) {
				assert.NoError(t, f.Close())
			}
		})
	}

	wg.Wait()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 20)

	for _, e := range entries {
		var r taskReceipt
		content, err := os.ReadFile(filepath.Join(dir, e.Name()))
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(content, &r))
		assert.Equal(t, "pending", r.Status)
		assert.Equal(t, r.RequestID+".jsonl", e.Name())
	}
}

func TestTaskReceiptIdentity(t *testing.T) {
	t.Parallel()

	for _, other := range []string{
		strings.Replace(receiptID, ":100:", ":101:", 1),
		strings.Replace(receiptID, "qmcreate", "qmstart", 1),
		strings.Replace(receiptID, "node-a", "node-b", 1),
	} {
		r := taskReceipt{Operation: "create", Node: "node-a", VMID: 100}
		require.Error(t, r.response(&other, nil))
		require.Equal(t, "mismatch", r.Status)
		require.Equal(t, &other, r.UPID)
	}

	clone := taskReceipt{Operation: "clone", Node: "node-b", VMID: 101, SourceNode: "node-a", SourceVMID: 100}
	id := strings.Replace(receiptID, "qmcreate", "qmclone", 1)
	require.NoError(t, clone.response(&id, nil))
	require.Equal(t, "accepted", clone.Status)
}
