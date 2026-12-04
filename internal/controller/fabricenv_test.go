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

// the node of 2026-11-29: ib0 holds its own 10.10.36.22 and the alias 172.22.94.40
// that reaches the other system; ens18 is the management network
const nodeAddrs = "ib0=10.10.36.22,ib0=172.22.94.40,ens18=192.168.35.22"

func runPrelude(t *testing.T, sys *daosv1alpha1.DaosSystem, addrs string, withDevice bool) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not here; the client images have it")
	}
	sysNet := filepath.Join(t.TempDir(), "sys")
	if withDevice {
		if err := os.MkdirAll(filepath.Join(sysNet, "ib0", "device", "infiniband", "mlx5_1"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "-c", fabricPrelude(sys)+`echo "$D_INTERFACE|$D_DOMAIN"`)
	cmd.Env = append(os.Environ(), "FABRIC_ADDRS="+addrs, "FABRIC_SYS="+sysNet)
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
	if out, err := runPrelude(t, sys, nodeAddrs, false); err != nil || out != "172.22.94.40|ib0" {
		t.Fatalf("tcp: %q %v", out, err)
	}
	sys.Spec.Provider = "ofi+verbs;ofi_rxm"
	if out, err := runPrelude(t, sys, nodeAddrs, true); err != nil || out != "172.22.94.40|mlx5_1" {
		t.Fatalf("verbs: %q %v", out, err)
	}
	// the interface is the one holding the address, whatever else shares its subnet's
	// routes: ens19 carries no address in the subnet, so it is not considered
	if out, err := runPrelude(t, sys, "ens19=10.10.35.22,ib0=172.22.94.40", true); err != nil || out != "172.22.94.40|mlx5_1" {
		t.Fatalf("verbs, other NIC: %q %v", out, err)
	}
	// an alias reported under its label (ib0:1) is the link ib0: its device and its domain
	if out, err := runPrelude(t, sys, "ib0=10.10.36.22,ib0:1=172.22.94.40", true); err != nil || out != "172.22.94.40|mlx5_1" {
		t.Fatalf("verbs, alias label: %q %v", out, err)
	}
	sys.Spec.Provider = "ofi+tcp"
	if out, err := runPrelude(t, sys, "ib0=10.10.36.22,ib0:1=172.22.94.40", false); err != nil || out != "172.22.94.40|ib0" {
		t.Fatalf("tcp, alias label: %q %v", out, err)
	}
	sys.Spec.Provider = "ofi+verbs;ofi_rxm"
	// an explicit domain is used as is: no device lookup that could fail
	sys.Spec.Client.FabricDomain = "mlx5_0"
	if out, err := runPrelude(t, sys, nodeAddrs, false); err != nil || out != "172.22.94.40|mlx5_0" {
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
		out, err := runPrelude(t, sys, nodeAddrs, false)
		if err == nil || !strings.Contains(out, want) || strings.Contains(out, "|") {
			t.Errorf("%s: %q %v, want failure %q", subnet, out, err, want)
		}
	}
}

// fabricDomain is data: a value that is no device name is refused before the client
// runs, and nothing in it is executed.
func TestFabricDomainIsNeverRun(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	sys := &daosv1alpha1.DaosSystem{}
	sys.Spec.Provider = "ofi+tcp"
	sys.Spec.Client.FabricSubnet = "172.22.94.0/24"
	for _, dom := range []string{"mlx5_0; touch " + marker, "$(touch " + marker + ")", "`touch " + marker + "`", "a b"} {
		sys.Spec.Client.FabricDomain = dom
		out, err := runPrelude(t, sys, nodeAddrs, false)
		if err == nil || !strings.Contains(out, "is not a device name") {
			t.Errorf("%q: %q %v, want a refusal", dom, out, err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%q was executed", dom)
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

// The restore Job runs two dfuse of its own: the pin comes before both, and a node
// without an address reports through the Job's one envelope instead of exiting bare.
func TestRestoreJobCarriesThePrelude(t *testing.T) {
	sys := &daosv1alpha1.DaosSystem{}
	sys.Spec.Provider = "ofi+tcp"
	plain := restoreCommand(sys, "p-uuid", "c-uuid", "123", "dp", "dc")
	if strings.Contains(plain[2], "fabric_env") {
		t.Fatal("prelude without a subnet")
	}
	sys.Spec.Client.FabricSubnet = "172.22.94.0/24"
	body := restoreCommand(sys, "p-uuid", "c-uuid", "123", "dp", "dc")[2]
	pin, first := strings.Index(body, "fabric_env="), strings.Index(body, "dfuse --sys-name")
	if pin < 0 || first < pin || strings.Index(body, "fail()") > pin {
		t.Fatalf("prelude missing, after dfuse, or before fail() is defined: %s", body)
	}
	if !strings.Contains(body, `|| fail "no fabric address"`) || strings.Contains(body, "|| exit 1") {
		t.Fatalf("restore prelude must fail through the envelope: %s", body)
	}
	// run the real prelude part of it: the same exports as for the other clients
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not here")
	}
	log := filepath.Join(t.TempDir(), "log")
	part := body[pin:strings.Index(body, "dfuse --sys-name")]
	part = strings.ReplaceAll(part, "'/tmp/daos-restore.log'", log)
	cmd := exec.Command("bash", "-c", `fail() { echo "FAIL $1: $(cat `+log+`)"; exit 0; }; `+part+`echo "$D_INTERFACE|$D_DOMAIN"`)
	cmd.Env = append(os.Environ(), "FABRIC_ADDRS="+nodeAddrs)
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "172.22.94.40|ib0" {
		t.Fatalf("pin: %q %v", out, err)
	}
	cmd = exec.Command("bash", "-c", `fail() { echo "FAIL $1: $(cat `+log+`)"; exit 0; }; `+part+`echo "$D_INTERFACE|$D_DOMAIN"`)
	cmd.Env = append(os.Environ(), "FABRIC_ADDRS=ens18=192.168.35.22")
	if out, _ := cmd.CombinedOutput(); !strings.Contains(string(out), "FAIL no fabric address: fabric subnet 172.22.94.0/24: no address") {
		t.Fatalf("no address: %q", out)
	}
}
