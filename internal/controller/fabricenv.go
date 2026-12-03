// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Gluesys Co., Ltd.

package controller

import (
	daosv1alpha1 "github.com/gluesys/daos-operator/api/v1alpha1"
	"github.com/gluesys/daos-operator/internal/dmg"
)

// fabricEnvScript prints `export D_INTERFACE=<address> D_DOMAIN=<domain>` for this
// node's one IPv4 address in the subnet (argv[1]), or fails saying why. It runs in
// the client images (python3, no iproute) on the host network: local addresses come
// from /proc/net/fib_trie, the interface from the connected route covering the
// address in /proc/net/route, and for a verbs provider (argv[2]) the domain is the
// interface's RDMA device unless argv[3] names one. FABRIC_PROC and FABRIC_SYS move
// /proc/net and /sys/class/net for tests. daos-csi's --fabric-subnet does the same
// in Go (driver.ResolveFabric).
const fabricEnvScript = `import ipaddress, os, sys
net = ipaddress.ip_network(sys.argv[1], strict=False)
prov, dom = sys.argv[2], sys.argv[3]
proc = os.environ.get("FABRIC_PROC", "/proc/net")
sysnet = os.environ.get("FABRIC_SYS", "/sys/class/net")
ips, prev = [], None
for line in open(proc + "/fib_trie"):
    s = line.strip()
    if s.startswith("|--"):
        prev = s[3:].strip()
    elif s.startswith("/32 host LOCAL") and prev:
        ip = ipaddress.ip_address(prev)
        if ip in net and ip not in ips:
            ips.append(ip)
if len(ips) != 1:
    sys.exit("fabric subnet %s: %s on this node" % (net, "no address" if not ips else "more than one address (" + ", ".join(map(str, ips)) + "); narrow the subnet"))
ip, best = ips[0], None
for line in open(proc + "/route").readlines()[1:]:
    f = line.split()
    if int(f[2], 16):
        continue
    route = ipaddress.ip_network("%s/%d" % (ipaddress.ip_address(int(f[1], 16).to_bytes(4, "little")), bin(int(f[7], 16)).count("1")), strict=False)
    if ip in route and (best is None or route.prefixlen > best[1]):
        best = (f[0], route.prefixlen)
if best is None:
    sys.exit("fabric subnet %s: no interface routes %s" % (net, ip))
iface = best[0]
if not dom:
    dom = iface
    if "verbs" in prov:
        p = os.path.join(sysnet, iface, "device", "infiniband")
        devs = sorted(os.listdir(p)) if os.path.isdir(p) else []
        if not devs:
            sys.exit("fabric subnet %s: no RDMA device behind %s for a verbs provider; set spec.client.fabricDomain" % (net, iface))
        dom = devs[0]
print("export D_INTERFACE=%s D_DOMAIN=%s" % (ip, dom))
`

// fabricPrelude is the shell that pins a client's fabric address before it runs,
// or "" without spec.client.fabricSubnet. See daosv1alpha1.ClientSpec.FabricSubnet.
func fabricPrelude(sys *daosv1alpha1.DaosSystem) string {
	c := sys.Spec.Client
	if c.FabricSubnet == "" {
		return ""
	}
	return "fabric_env=$(python3 -c " + dmg.ShellQuote(fabricEnvScript) + " " + dmg.ShellQuote(c.FabricSubnet) + " " +
		dmg.ShellQuote(sys.Spec.Provider) + " " + dmg.ShellQuote(c.FabricDomain) + ") || exit 1; eval \"$fabric_env\"; "
}
