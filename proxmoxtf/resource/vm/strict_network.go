/*
 * This Source Code Form is subject to the terms of the Mozilla Public
 * License, v. 2.0. If a copy of the MPL was not distributed with this
 * file, You can obtain one at https://mozilla.org/MPL/2.0/.
 */

package resource

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"

	"github.com/bpg/terraform-provider-proxmox/proxmox/nodes/vms"
	"github.com/bpg/terraform-provider-proxmox/proxmox/types"
	"github.com/bpg/terraform-provider-proxmox/proxmoxtf/resource/vm/network"
)

const directNet0Env = "PROXMOX_VE_DIRECT_NET0"

var bridgeName = regexp.MustCompile("^[a-zA-Z][a-zA-Z0-9_.-]{0,14}$")

// An empty value means the entire network inventory is empty.
type strictNIC struct {
	Bridge   string
	MAC      string
	Firewall bool
}

func (n strictNIC) firewallOption() string {
	if n.Firewall {
		return "firewall=1"
	}

	return "firewall=0"
}

func (n strictNIC) value() string {
	if n == (strictNIC{}) {
		return "absent"
	}

	return "virtio=" + n.MAC + ",bridge=" + n.Bridge + "," + n.firewallOption()
}

func (n strictNIC) device() vms.CustomNetworkDevice {
	return vms.CustomNetworkDevice{
		Enabled: true, Model: "virtio", MACAddress: &n.MAC, Bridge: &n.Bridge, Firewall: types.CustomBool(n.Firewall).Pointer(),
	}
}

func networkBinding(blocks []any) (strictNIC, bool) {
	if len(blocks) == 0 {
		return strictNIC{}, true
	}

	if len(blocks) != 1 {
		return strictNIC{}, false
	}

	block, ok := blocks[0].(map[string]any)
	if !ok || block["model"] != "virtio" || block["enabled"] != true || block["disconnected"] == true ||
		block["mtu"] != 0 || block["queues"] != 0 || block["rate_limit"] != float64(0) || block["trunks"] != "" || block["vlan_id"] != 0 {
		return strictNIC{}, false
	}

	firewall, ok := block["firewall"].(bool)
	if !ok {
		return strictNIC{}, false
	}

	bridge, _ := block["bridge"].(string)
	mac, _ := block["mac_address"].(string)

	addr, err := net.ParseMAC(mac)
	if !bridgeName.MatchString(bridge) || err != nil || len(addr) != 6 || addr[0]&1 != 0 || mac == "00:00:00:00:00:00" ||
		!strings.EqualFold(addr.String(), mac) {
		return strictNIC{}, false
	}

	return strictNIC{Bridge: bridge, MAC: mac, Firewall: firewall}, true
}

// A default bridge or computed MAC is not permission to attach a NIC.
// Inspect the raw configuration before SDK defaults and expansion.
func explicitNetwork(d *schema.ResourceData, target strictNIC) bool {
	raw := d.GetRawConfig()
	if raw.IsNull() || !raw.IsKnown() || !raw.Type().HasAttribute(network.MkNetworkDevice) {
		return false
	}

	list := raw.GetAttr(network.MkNetworkDevice)
	if list.IsNull() || !list.IsKnown() {
		return false
	}

	if target == (strictNIC{}) {
		return list.LengthInt() == 0
	}

	if list.LengthInt() != 1 {
		return false
	}

	block := list.AsValueSlice()[0]
	if block.IsNull() || !block.IsKnown() {
		return false
	}

	bridge, mac, firewall := block.GetAttr("bridge"), block.GetAttr("mac_address"), block.GetAttr("firewall")

	return bridge.IsKnown() && !bridge.IsNull() && bridge.AsString() == target.Bridge &&
		mac.IsKnown() && !mac.IsNull() && mac.AsString() == target.MAC && firewall.IsKnown() && !firewall.IsNull() && firewall.True() == target.Firewall
}

func directNet0Requested() bool {
	_, set := os.LookupEnv(directNet0Env)
	return set
}

// The caller must verify external isolation before this operation. This
// assertion grants access to a single transition, never to a whole bridge.
// Recovery checks the original assertion against the pre-write digest.
func authorizeNetworkChange(vm *vms.Client, generation, digest string, before, after strictNIC) error {
	nic, action := after, "attach"
	if after == (strictNIC{}) {
		nic, action = before, "detach"
	}

	raw, set := os.LookupEnv(directNet0Env)
	if nic.Firewall {
		if set {
			return errors.New("unset PROXMOX_VE_DIRECT_NET0 for a firewalled interface")
		}

		return nil
	}

	expected := url.Values{
		"node": {vm.NodeName}, "vmid": {strconv.Itoa(vm.VMID)}, "vmgenid": {generation},
		"bridge": {nic.Bridge}, "mac": {nic.MAC}, "action": {action}, "digest": {digest}, "isolation": {"verified"},
	}

	pin, err := url.ParseQuery(raw)
	if err != nil || !reflect.DeepEqual(pin, expected) {
		return errors.New("direct net0 requires verified isolation and exact PROXMOX_VE_DIRECT_NET0 for this VM, port, action and digest")
	}

	return nil
}

func strictNetworkChange(d *schema.ResourceData) bool {
	return strictStart(d) && strictShutdown(d) && d.HasChange(network.MkNetworkDevice)
}

func guardNetworkBinding(d *schema.ResourceData) bool {
	if d.IsNewResource() || !strictTrayProfile(d) || len(d.Get(mkCDROM).([]any)) != 0 {
		return false
	}

	_, ok := networkBinding(d.Get(network.MkNetworkDevice).([]any))

	return ok
}

func verifyNetworkBinding(ctx context.Context, vm *vms.Client, d *schema.ResourceData, cfg *vms.GetResponseData) error {
	n, ok := networkBinding(d.Get(network.MkNetworkDevice).([]any))
	if !ok || !n.presentIn(cfg) {
		return errors.New("network devices changed outside the provider. Verify the original network binding")
	}

	// The generic decoder treats any value other than "1" as false.
	// A direct interface must still have exactly one explicit zero.
	if n != (strictNIC{}) && !n.Firewall {
		_, err := readNetworkViews(ctx, vm, cfg, d.Get(mkGenerationID).(string), n)
		return err
	}

	return nil
}

func (n strictNIC) presentIn(cfg *vms.GetResponseData) bool {
	if n == (strictNIC{}) {
		return len(cfg.NetworkDevices) == 0
	}

	dev := n.device()

	return len(cfg.NetworkDevices) == 1 && reflect.DeepEqual(cfg.NetworkDevices["net0"], &dev)
}

func networkPolicy(d *schema.ResourceData) bool {
	return d.Get(mkStrictStart) == true && d.Get(mkStrictShutdown) == true && d.Get(mkStarted) == false &&
		d.Get(mkStopOnDestroy) != true && d.Get(mkRebootAfterCreation) != true && d.Get(mkRebootAfterUpdate) != true &&
		d.Get(mkReconcileCDBoot) != true && d.Get(mkTemplate) != true && strictTrayProfile(d) &&
		len(d.Get(mkCDROM).([]any)) == 0 && d.Get(mkGenerationID) != ""
}

// Compare the original option strings too. The general decoder accepts
// additional options and last-wins duplicates, which are ambiguous here.
func (n strictNIC) matches(raw any) bool {
	value, ok := raw.(string)
	if !ok || n == (strictNIC{}) {
		return false
	}

	fields := strings.Split(value, ",")
	slices.Sort(fields)

	expected := []string{"bridge=" + n.Bridge, n.firewallOption(), "virtio=" + n.MAC}

	return slices.Equal(fields, expected) || slices.Equal(fields, []string{expected[0], expected[1], "macaddr=" + n.MAC, "model=virtio"})
}

// Network updates compare all config fields, including unmodeled ones.
// Refuse ambiguous duplicate slots instead of accepting the last value.
type networkConfig map[string]any

func (c *networkConfig) UnmarshalJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	start, err := dec.Token()
	if err != nil || start != json.Delim('{') {
		return errors.New("invalid VM config object")
	}

	fields := make(networkConfig)

	for dec.More() {
		token, err := dec.Token()

		key, ok := token.(string)
		if err != nil || !ok || key == "" {
			return errors.New("invalid VM config key")
		}

		if _, duplicate := fields[key]; duplicate {
			return errors.New("duplicate VM config key")
		}

		var value any
		if err := dec.Decode(&value); err != nil {
			return fmt.Errorf("decode VM config value: %w", err)
		}

		fields[key] = value
	}

	*c = fields

	return nil
}

type networkSnapshot struct {
	digest string
	rest   [sha256.Size]byte
	cfg    *vms.GetResponseData
}

func verifyNetworkRows(rows []vms.PendingConfigItem, current map[string]any) error {
	seen := make(map[string]bool)

	for _, row := range rows {
		v, ok := current[row.Key]
		if row.Key == "" || seen[row.Key] || row.Pending != nil || (row.Delete != nil && *row.Delete != 0) ||
			!ok || row.Value == nil || fmt.Sprint(v) != fmt.Sprint(row.Value) {
			return errors.New("unexpected pending or conflicting VM configuration")
		}

		seen[row.Key] = true
	}

	for _, key := range []string{"scsi0", "boot", "vmgenid", "net0", "efidisk0", "tpmstate0"} {
		if _, present := current[key]; present != seen[key] {
			return errors.New("incomplete pending VM configuration")
		}
	}

	return nil
}

func readNetworkViews(ctx context.Context, vm *vms.Client, cfg *vms.GetResponseData, generation string, n strictNIC) (networkConfig, error) {
	if cfg.Digest == nil || !mediaConfigDigest.MatchString(*cfg.Digest) || generation == "" {
		return nil, errors.New("missing network configuration identity")
	}

	var current, effective struct {
		Data networkConfig `json:"data"`
	}
	if err := vm.DoRequest(ctx, http.MethodGet, vm.ExpandPath("config?current=1"), nil, &current); err != nil {
		return nil, err
	}

	c := current.Data
	if c["boot"] != "order=scsi0" || c["scsi0"] == nil || c["vmgenid"] != generation || c["digest"] != *cfg.Digest {
		return nil, errors.New("active VM generation, boot or digest changed")
	}

	_, hasNIC := c["net0"]
	if hasNIC != (n != (strictNIC{})) || hasNIC && !n.matches(c["net0"]) {
		return nil, errors.New("unexpected net0 binding")
	}

	for k := range c {
		if strings.HasPrefix(k, "net") && k != "net0" || k == "args" || strings.HasPrefix(k, "hostpci") {
			return nil, errors.New("unexpected network device or unverified passthrough configuration")
		}
	}

	rows, err := vm.GetVMPendingConfig(ctx)
	if err != nil {
		return nil, err
	}

	if err = verifyNetworkRows(rows, c); err != nil {
		return nil, err
	}

	if err := vm.DoRequest(ctx, http.MethodGet, vm.ExpandPath("config"), nil, &effective); err != nil {
		return nil, err
	}

	if !reflect.DeepEqual(c, effective.Data) {
		return nil, errors.New("active and effective VM configurations differ")
	}

	return c, nil
}

// Read all fields, including devices the SDK does not model. A digest
// protects the config write, but cannot lock guest power or external writers.
func readNetworkSnapshot(ctx context.Context, vm *vms.Client, d *schema.ResourceData,
	cfg *vms.GetResponseData, n strictNIC,
) (networkSnapshot, error) {
	var snap networkSnapshot

	generation := d.Get(mkGenerationID).(string)
	if vm.VMID <= 0 || vm.VMID != d.Get(mkVMID) || vm.NodeName != d.Get(mkNodeName) || generation == "" ||
		cfg.CheckGeneration(generation) != nil || cfg.Digest == nil || !mediaConfigDigest.MatchString(*cfg.Digest) ||
		cfg.Lock != nil || cfg.Template != nil && bool(*cfg.Template) || !n.presentIn(cfg) ||
		cfg.BootOrder == nil || cfg.BootOrder.Order == nil || !slices.Equal(*cfg.BootOrder.Order, []string{"scsi0"}) ||
		!sameTrayConfig(cfg, cfg, nil, vm.VMID, true) {
		return snap, errors.New("unverified VM binding or disk-only configuration")
	}
	if uuid, ok := d.GetOk(mkSMBIOS + ".0." + mkSMBIOSUUID); ok && (cfg.SMBIOS == nil || cfg.SMBIOS.UUID == nil || *cfg.SMBIOS.UUID != uuid) {
		return snap, errors.New("unexpected VM UUID")
	}

	if err := checkManagedFirmware(cfg, d.Get(mkEFIDisk), d.Get(mkTPMState)); err != nil {
		return snap, err
	}

	first, err := vm.GetVMStatus(ctx)
	if err != nil || requireOffline(first) != nil {
		return snap, errors.New("strict network changes require a stopped, unlocked VM without HA")
	}

	c, err := readNetworkViews(ctx, vm, cfg, generation, n)
	if err != nil {
		return snap, err
	}

	last, err := vm.GetVMStatus(ctx)
	if err != nil || requireOffline(last) != nil {
		return snap, errors.New("VM power or lock changed during network verification")
	}

	delete(c, "digest")
	delete(c, "net0")

	raw, err := json.Marshal(c)
	if err != nil {
		return snap, fmt.Errorf("encode verified VM inventory: %w", err)
	}

	return networkSnapshot{digest: *cfg.Digest, rest: sha256.Sum256(raw), cfg: cfg}, nil
}

func updateStrictNetwork(ctx context.Context, d *schema.ResourceData, vm *vms.Client, cfg *vms.GetResponseData, subject string) diag.Diagnostics {
	old, next := d.GetChange(network.MkNetworkDevice)
	before, ok := networkBinding(old.([]any))

	after, valid := networkBinding(next.([]any))
	if !ok || !valid || (before == (strictNIC{})) == (after == (strictNIC{})) || !networkPolicy(d) || !explicitDiskBoot(d) ||
		!explicitNetwork(d, after) || !onlyChanged(d, network.MkNetworkDevice) || subject == "" {
		return diag.Errorf("Strict network changes require a separate stopped VM update between an explicit empty list and " +
			"one virtio net0 with explicit firewall, bridge and unicast MAC, disk-only boot, no CD-ROM and no automatic reboot")
	}

	pre, err := readNetworkSnapshot(ctx, vm, d, cfg, before)
	if err != nil {
		return diag.FromErr(err)
	}

	if err = authorizeNetworkChange(vm, d.Get(mkGenerationID).(string), pre.digest, before, after); err != nil {
		return diag.FromErr(err)
	}

	body := &vms.UpdateRequestBody{Digest: &pre.digest}
	if after == (strictNIC{}) {
		body.Delete = []string{"net0"}
	} else {
		body.NetworkDevices = vms.CustomNetworkDevices{after.device()}
	}

	proof := networkProof(vm, before, after, pre.digest, pre.rest)

	marker, err := claimNetworkGuard(vm.VMID, proof)
	if err != nil {
		return diag.FromErr(err)
	}

	if err = verifyNetworkGuard(d, vm.VMID, marker, proof); err != nil {
		return diag.FromErr(err)
	}

	if err = vm.StrictNetworkUpdate(ctx, body, subject); err != nil {
		return diag.FromErr(err)
	}

	final, err := vm.GetVMForWrite(ctx, d.Get(mkGenerationID).(string))
	if err != nil {
		return diag.FromErr(err)
	}

	post, err := readNetworkSnapshot(ctx, vm, d, final, after)
	if err != nil {
		return diag.FromErr(err)
	}

	if pre.digest == post.digest || pre.rest != post.rest {
		return diag.Errorf("Unverified network result or unrelated VM configuration change")
	}

	if err = verifyNetworkGuard(d, vm.VMID, marker, proof); err != nil {
		return diag.FromErr(err)
	}

	if diags := network.ReadNetworkDeviceObjects(d, post.cfg); diags.HasError() {
		return diags
	}

	// Resolve the computed guest fields exactly as a stopped refresh would.
	if diags := network.ReadNetworkValues(ctx, d, vm, false, post.cfg, 0, nil); diags.HasError() {
		return diags
	}

	if err = os.Remove(networkFence(vm.VMID)); err != nil {
		return diag.FromErr(err)
	}

	return diag.FromErr(syncShutdownDir())
}
