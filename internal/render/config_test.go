/*
SPDX-License-Identifier: Apache-2.0
Copyright 2026 Gluesys Co., Ltd.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package render

import (
	"fmt"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestServerRendersParsableYAML(t *testing.T) {
	numa := int32(1)
	out, err := Server(ServerConfig{
		SystemName: "daos_server", MsReplicas: []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}, Port: 10001,
		Provider: "ofi+verbs;ofi_rxm", NrHugepages: 8192, AllowInsecure: true, TelemetryPort: 9191,
		Engines: []Engine{{Index: 0, Targets: 8, Helpers: 2, FabricIface: "ens2", FabricPort: 31316, PinnedNuma: &numa,
			ScmSizeGiB: 32, Bdevs: []string{"0000:03:00.0", "0000:04:00.0"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("not YAML: %v\n%s", err, out)
	}
	for _, k := range []string{"name", "mgmt_svc_replicas", "provider", "engines", "control_metadata"} {
		if _, ok := doc[k]; !ok {
			t.Errorf("missing key %s", k)
		}
	}
	if _, legacy := doc["access_points"]; legacy {
		t.Errorf("server config must use mgmt_svc_replicas, not access_points")
	}
	engines := doc["engines"].([]any)
	st := engines[0].(map[string]any)["storage"].([]any)
	if len(st) != 2 || st[1].(map[string]any)["class"] != "nvme" {
		t.Errorf("unexpected storage tiers: %v", st)
	}
	// test-bed shapes: no SPDK, lowered reservation, data tier on files
	tb, err := Server(ServerConfig{SystemName: "daos_k8s", MsReplicas: []string{"10.0.0.9"}, Port: 10101, Provider: "ofi+tcp",
		NrHugepages: 0, SystemRamReservedGiB: 2, AllowInsecure: true,
		Engines: []Engine{{Index: 0, Targets: 2, FabricIface: "ens18", FabricPort: 31516, ScmSizeGiB: 4,
			BdevClass: "file", BdevSizeGiB: 20, Bdevs: []string{"/var/daos/bdev0"}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"port: 10101", "nr_hugepages: 0", "system_ram_reserved: 2", "class: file", "bdev_size: 20", "fabric_iface_port: 31516"} {
		if !strings.Contains(tb, want) {
			t.Errorf("missing %q in:\n%s", want, tb)
		}
	}
	if strings.Contains(out, "system_ram_reserved") {
		t.Error("system_ram_reserved must be omitted when unset (DAOS default applies)")
	}
	if !strings.Contains(out, "class: nvme") {
		t.Error("nvme must stay the default class")
	}
	if !strings.Contains(out, "telemetry_port: 9191") {
		t.Errorf("telemetry_port missing:\n%s", out)
	}
	if off, _ := Server(ServerConfig{SystemName: "daos_server", MsReplicas: []string{"a"}, Engines: []Engine{{FabricIface: "e", Bdevs: []string{"b"}}}}); strings.Contains(off, "telemetry_port") {
		t.Errorf("telemetry_port must be absent when 0")
	}
	if !strings.Contains(out, "pinned_numa_node: 1") {
		t.Errorf("pinned numa missing")
	}
}

func TestServerRejectsIncompleteEngine(t *testing.T) {
	_, err := Server(ServerConfig{SystemName: "s", MsReplicas: []string{"a"}, Engines: []Engine{{Targets: 8}}})
	if err == nil {
		t.Fatal("expected error for engine without fabric_iface/bdev_list")
	}
}

func TestAgentAndControl(t *testing.T) {
	var a, c map[string]any
	if err := yaml.Unmarshal([]byte(Agent("daos_server", []string{"10.0.0.1"}, 10001, false, []string{"ens18"})), &a); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(Control("daos_server", []string{"n1", "n2"}, 10001, false)), &c); err != nil {
		t.Fatal(err)
	}
	if _, ok := a["access_points"]; !ok {
		t.Error("agent needs access_points")
	}
	if len(c["hostlist"].([]any)) != 2 {
		t.Error("control hostlist wrong")
	}
	// without this the agent's scan on a Kubernetes node also offers cni0/flannel.1
	if got, ok := a["include_fabric_ifaces"].([]any); !ok || len(got) != 1 || got[0] != "ens18" {
		t.Errorf("include_fabric_ifaces = %v, want [ens18]", a["include_fabric_ifaces"])
	}
	var noIfaces map[string]any
	if err := yaml.Unmarshal([]byte(Agent("s", []string{"10.0.0.1"}, 10001, false, nil)), &noIfaces); err != nil {
		t.Fatal(err)
	}
	if _, ok := noIfaces["include_fabric_ifaces"]; ok {
		t.Error("empty iface list must not emit include_fabric_ifaces")
	}
}

// An external system restarts out of our sight; its agents must not cache its
// attach info forever (DER_BAD_TARGET until restart, cxl2 2026-11-21).
func TestAgentExternalExpiresCache(t *testing.T) {
	var a, plain map[string]any
	if err := yaml.Unmarshal([]byte(AgentExternal("s", []string{"10.0.0.1:10401"}, 10401, true, []string{"ib0"})), &a); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(a["cache_expiration"]); got != fmt.Sprint(ExternalAgentCacheMinutes) {
		t.Errorf("cache_expiration = %v, want %d", got, ExternalAgentCacheMinutes)
	}
	if a["name"] != "s" || fmt.Sprint(a["port"]) != "10401" {
		t.Errorf("external agent lost the base fields: %v", a)
	}
	if err := yaml.Unmarshal([]byte(Agent("s", []string{"10.0.0.1"}, 10001, false, nil)), &plain); err != nil {
		t.Fatal(err)
	}
	if _, ok := plain["cache_expiration"]; ok {
		t.Error("an operator-run system keeps the default (no expiry)")
	}
}

func TestServerRendersBdevTiersWithTheirOwnRoles(t *testing.T) {
	yml, err := Server(ServerConfig{SystemName: "s", MsReplicas: []string{"10.0.0.1"}, Port: 10001,
		Engines: []Engine{{Index: 0, Targets: 8, FabricIface: "ib0", FabricPort: 31316, ScmSizeGiB: 34,
			Tiers: []Tier{
				{Class: "kdev", Roles: []string{"wal", "meta"}, Bdevs: []string{"/dev/disk/by-id/nvme-X"}},
				{Class: "kdev", Roles: []string{"data"}, Bdevs: []string{"/dev/disk/by-id/wwn-1", "/dev/disk/by-id/wwn-2"}},
			}}}})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, want := range []string{
		"bdev_roles: [wal, meta]",
		"bdev_roles: [data]",
		`- "/dev/disk/by-id/nvme-X"`,
		`- "/dev/disk/by-id/wwn-2"`,
	} {
		if !strings.Contains(yml, want) {
			t.Errorf("rendered config is missing %q:\n%s", want, yml)
		}
	}
	if strings.Contains(yml, "bdev_roles: [wal, meta, data]") {
		t.Error("tiers must replace the single all-roles tier")
	}
}

func TestServerRefusesTierConfigsDaosWouldOnlyRejectAtFormat(t *testing.T) {
	base := func(tiers []Tier) ServerConfig {
		return ServerConfig{SystemName: "s", MsReplicas: []string{"10.0.0.1"}, Port: 10001,
			Engines: []Engine{{Index: 0, FabricIface: "ib0", ScmSizeGiB: 34, Tiers: tiers}}}
	}
	cases := map[string][]Tier{
		"role in two tiers": {
			{Class: "kdev", Roles: []string{"wal", "meta"}, Bdevs: []string{"a"}},
			{Class: "kdev", Roles: []string{"meta", "data"}, Bdevs: []string{"b"}},
		},
		"no tier carries data": {
			{Class: "kdev", Roles: []string{"wal", "meta"}, Bdevs: []string{"a"}},
		},
		"unknown role": {
			{Class: "kdev", Roles: []string{"wal", "meta", "data"}, Bdevs: []string{"a"}},
			{Class: "kdev", Roles: []string{"cache"}, Bdevs: []string{"b"}},
		},
		"tier without devices": {
			{Class: "kdev", Roles: []string{"wal", "meta"}, Bdevs: []string{"a"}},
			{Class: "kdev", Roles: []string{"data"}},
		},
	}
	for name, tiers := range cases {
		if _, err := Server(base(tiers)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestServerKeepsTheSingleTierShapeWhenNoTiersAreGiven(t *testing.T) {
	yml, err := Server(ServerConfig{SystemName: "s", MsReplicas: []string{"10.0.0.1"}, Port: 10001,
		Engines: []Engine{{Index: 0, FabricIface: "ens2", ScmSizeGiB: 32, Bdevs: []string{"0000:03:00.0"}}}})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(yml, "bdev_roles: [wal, meta, data]") || !strings.Contains(yml, "class: nvme") {
		t.Errorf("single-tier default changed:\n%s", yml)
	}
}

// An agent container cannot resolve the cluster's account UIDs; the map gives
// those callers a name (#40). The output must parse as DAOS reads it and be
// stable, because its hash rolls the client agents.
func TestAgentCredentials(t *testing.T) {
	if s, err := AgentCredentials(nil); err != nil || s != "" {
		t.Fatalf("empty map = %q, %v; want no block", s, err)
	}
	m := map[string]MappedUser{
		"default": {User: "nobody", Group: "nobody"},
		"1001":    {User: "alice", Group: "hpc", Groups: []string{"proj-a", "proj b"}},
	}
	s, err := AgentCredentials(m)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if again, _ := AgentCredentials(m); again != s {
			t.Fatalf("output not stable:\n%s\nvs\n%s", s, again)
		}
	}
	var a struct {
		Name       string `json:"name"`
		Credential struct {
			Map map[string]struct {
				User   string   `json:"user"`
				Group  string   `json:"group"`
				Groups []string `json:"groups"`
			} `json:"client_user_map"`
		} `json:"credential_config"`
	}
	if err := yaml.Unmarshal([]byte(Agent("s", []string{"10.0.0.1"}, 10001, false, nil)+s), &a); err != nil {
		t.Fatalf("%v\n%s", err, s)
	}
	if a.Name != "s" {
		t.Errorf("base fields lost: %+v", a)
	}
	if u := a.Credential.Map["1001"]; u.User != "alice" || u.Group != "hpc" || strings.Join(u.Groups, ",") != "proj-a,proj b" {
		t.Errorf("1001 = %+v", u)
	}
	if u := a.Credential.Map["default"]; u.User != "nobody" || u.Group != "nobody" || u.Groups != nil {
		t.Errorf("default = %+v", u)
	}
	for _, bad := range []map[string]MappedUser{
		{"alice": {User: "a", Group: "g"}},
		{"-1": {User: "a", Group: "g"}},
		{"4294967296": {User: "a", Group: "g"}},
		{"4294967295": {User: "a", Group: "g"}}, // the agent's own key for "default"
		{"1000": {User: "a"}},
	} {
		if _, err := AgentCredentials(bad); err == nil {
			t.Errorf("%v: want error", bad)
		}
	}
}

func TestServerRefusesADeviceGivenToTwoEngines(t *testing.T) {
	cfg := func(e0, e1 Engine) ServerConfig {
		e0.Index, e0.FabricIface, e1.Index, e1.FabricIface = 0, "ib0", 1, "ib1"
		return ServerConfig{SystemName: "daos", MsReplicas: []string{"10.0.0.1"}, Engines: []Engine{e0, e1}}
	}
	tier := func(d string) []Tier {
		return []Tier{{Class: "nvme", Roles: []string{"wal", "meta", "data"}, Bdevs: []string{d}}}
	}
	for name, tc := range map[string]struct {
		c    ServerConfig
		want string
	}{
		"both engines got every discovered device": {cfg(Engine{Bdevs: []string{"0000:03:00.0", "0000:04:00.0"}},
			Engine{Bdevs: []string{"0000:03:00.0", "0000:04:00.0"}}), "engines 0 and 1 both get device 0000:03:00.0"},
		"tier against single tier, other case": {cfg(Engine{Tiers: tier("0000:AF:00.0")},
			Engine{Bdevs: []string{"0000:af:00.0"}}), "engines 0 and 1 both get device 0000:af:00.0"},
		"same file": {cfg(Engine{BdevClass: "file", Bdevs: []string{"/data/Disk0"}},
			Engine{BdevClass: "file", Bdevs: []string{"/data/Disk0"}}), "engines 0 and 1 both get device /data/Disk0"},
		"file paths that differ in case only": {cfg(Engine{BdevClass: "file", Bdevs: []string{"/data/Disk0"}},
			Engine{BdevClass: "file", Bdevs: []string{"/data/disk0"}}), ""},
		"own devices": {cfg(Engine{Bdevs: []string{"0000:03:00.0"}}, Engine{Bdevs: []string{"0000:04:00.0"}}), ""},
		"own tiers":   {cfg(Engine{Tiers: tier("0000:03:00.0")}, Engine{Tiers: tier("0000:04:00.0")}), ""},
	} {
		_, err := Server(tc.c)
		if tc.want == "" && err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "bdevList")) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
}
