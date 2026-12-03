// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Gluesys Co., Ltd.

package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	daosv1alpha1 "github.com/gluesys/daos-operator/api/v1alpha1"
)

// /proc/net of the node of 2026-11-29: ib0 holds its own 10.10.36.22 first and the
// alias 172.22.94.40 that reaches the other system second.
const (
	fibTrie = `Main:
  +-- 0.0.0.0/0 3 0 5
     |-- 0.0.0.0
        /0 universe UNICAST
     +-- 10.10.36.0/24 2 0 2
        |-- 10.10.36.0
           /24 link UNICAST
        |-- 10.10.36.22
           /32 host LOCAL
     +-- 172.22.94.0/24 2 0 2
        |-- 172.22.94.0
           /24 link UNICAST
        |-- 172.22.94.40
           /32 host LOCAL
     |-- 192.168.35.22
        /32 host LOCAL
Local:
  +-- 0.0.0.0/0 3 0 5
     |-- 10.10.36.22
        /32 host LOCAL
     |-- 172.22.94.40
        /32 host LOCAL
`
	routes = "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"ens18\t00000000\t0100A8C0\t0003\t0\t0\t100\t00000000\t0\t0\t0\n" +
		"ens18\t0000A8C0\t00000000\t0001\t0\t0\t100\t00C0FFFF\t0\t0\t0\n" +
		"ib0\t00240A0A\t00000000\t0001\t0\t0\t150\t00FFFFFF\t0\t0\t0\n" +
		"ib0\t005E16AC\t00000000\t0001\t0\t0\t150\t00FFFFFF\t0\t0\t0\n"
)

func runPrelude(t *testing.T, sys *daosv1alpha1.DaosSystem, withDevice bool) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not here; the client images have it")
	}
	dir := t.TempDir()
	proc, sysNet := filepath.Join(dir, "proc"), filepath.Join(dir, "sys")
	for p, body := range map[string]string{filepath.Join(proc, "fib_trie"): fibTrie, filepath.Join(proc, "route"): routes} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if withDevice {
		if err := os.MkdirAll(filepath.Join(sysNet, "ib0", "device", "infiniband", "mlx5_1"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "-c", fabricPrelude(sys)+`echo "$D_INTERFACE $D_DOMAIN"`)
	cmd.Env = append(os.Environ(), "FABRIC_PROC="+proc, "FABRIC_SYS="+sysNet)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func TestFabricPreludePinsTheAddressInTheSubnet(t *testing.T) {
	sys := &daosv1alpha1.DaosSystem{}
	if fabricPrelude(sys) != "" {
		t.Fatal("no subnet, no prelude")
	}
	sys.Spec.Provider = "ofi+tcp"
	sys.Spec.Client.FabricSubnet = "172.22.94.0/24"
	if out, err := runPrelude(t, sys, false); err != nil || out != "172.22.94.40 ib0" {
		t.Fatalf("tcp: %q %v", out, err)
	}
	sys.Spec.Provider = "ofi+verbs;ofi_rxm"
	if out, err := runPrelude(t, sys, true); err != nil || out != "172.22.94.40 mlx5_1" {
		t.Fatalf("verbs: %q %v", out, err)
	}
	sys.Spec.Client.FabricDomain = "mlx5_0"
	if out, err := runPrelude(t, sys, false); err != nil || out != "172.22.94.40 mlx5_0" {
		t.Fatalf("explicit domain: %q %v", out, err)
	}
	// the command stops before the client runs, saying why
	sys.Spec.Client.FabricDomain = ""
	for subnet, want := range map[string]string{
		"10.99.0.0/16":   "no address",
		"0.0.0.0/0":      "more than one address",
		"172.22.94.0/24": "no RDMA device behind ib0", // verbs, no device in sys
	} {
		sys.Spec.Client.FabricSubnet = subnet
		out, err := runPrelude(t, sys, false)
		if err == nil || !strings.Contains(out, want) || strings.Contains(out, "D_INTERFACE") {
			t.Errorf("%s: %q %v, want failure %q", subnet, out, err, want)
		}
	}
}

func TestClientsCarryThePrelude(t *testing.T) {
	sys := &daosv1alpha1.DaosSystem{}
	sys.Spec.Client.FabricSubnet = "172.22.94.0/24"
	cmd := clientCommand(sys, nil, "cont", "query", "p", "c")
	body := cmd[len(cmd)-1]
	if i, j := strings.Index(body, "fabric_env="), strings.Index(body, "exec daos"); i < 0 || j < i {
		t.Fatalf("prelude missing or after daos: %s", body)
	}
	sys.Spec.Client.FabricSubnet = ""
	if body := clientCommand(sys, nil, "cont", "query", "p", "c"); strings.Contains(body[len(body)-1], "fabric_env") {
		t.Fatal("prelude without a subnet")
	}
}
