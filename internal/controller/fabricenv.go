// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 Gluesys Co., Ltd.

package controller

import (
	daosv1alpha1 "github.com/gluesys/daos-operator/api/v1alpha1"
	"github.com/gluesys/daos-operator/internal/dmg"
)

// fabricEnvScript prints "<address> <domain>" for this node's one IPv4 address in
// the subnet (argv[1]), or fails saying why. It runs in the client images (python3,
// no iproute) on the host network and lists addresses with their own interfaces
// through libc getifaddrs. The domain is argv[3] when set (then nothing else is
// looked up), else the interface for tcp and, for a verbs provider (argv[2]), the
// interface's RDMA device. It prints data only: the shell exports it without eval.
// FABRIC_ADDRS ("ib0=172.22.94.40,ens18=192.168.35.22") and FABRIC_SYS stand in for
// getifaddrs and /sys/class/net in tests. daos-csi's --fabric-subnet does the same in
// Go (driver.ResolveFabric).
const fabricEnvScript = `import ctypes, ctypes.util, ipaddress, os, re, socket, sys
net = ipaddress.ip_network(sys.argv[1], strict=False)
prov, dom = sys.argv[2], sys.argv[3]
name_ok = re.compile(r"^[A-Za-z0-9_.:-]+$")
if dom and not name_ok.match(dom):
    sys.exit("fabric domain %r is not a device name" % dom)
def addrs():
    if "FABRIC_ADDRS" in os.environ:
        for kv in filter(None, os.environ["FABRIC_ADDRS"].split(",")):
            n, a = kv.split("=")
            yield n, ipaddress.ip_address(a)
        return
    class sockaddr(ctypes.Structure):
        _fields_ = [("family", ctypes.c_ushort), ("port", ctypes.c_uint16), ("addr", ctypes.c_ubyte * 4)]
    class ifaddrs(ctypes.Structure):
        pass
    ifaddrs._fields_ = [("next", ctypes.POINTER(ifaddrs)), ("name", ctypes.c_char_p), ("flags", ctypes.c_uint), ("addr", ctypes.POINTER(sockaddr))]
    libc = ctypes.CDLL(ctypes.util.find_library("c") or "libc.so.6", use_errno=True)
    head = ctypes.POINTER(ifaddrs)()
    if libc.getifaddrs(ctypes.byref(head)) != 0:
        sys.exit("getifaddrs: %s" % os.strerror(ctypes.get_errno()))
    try:
        p = head
        while p:
            a = p.contents
            if a.addr and a.flags & 1 and a.addr.contents.family == socket.AF_INET:
                yield a.name.decode(), ipaddress.ip_address(bytes(a.addr.contents.addr))
            p = a.next
    finally:
        libc.freeifaddrs(head)
# an IPv4 alias comes back under its label (ib0:1); the kernel makes every label start
# with the link name and a colon, and link names have no colon: the link is the part before
found = sorted({(n.split(":")[0], ip) for n, ip in addrs() if ip in net})
if len(found) != 1:
    sys.exit("fabric subnet %s: %s on this node" % (net, "no address" if not found else "more than one address (" + ", ".join("%s on %s" % (ip, n) for n, ip in found) + "); narrow the subnet"))
iface, ip = found[0]
if not dom:
    dom = iface
    if "verbs" in prov:
        p = os.path.join(os.environ.get("FABRIC_SYS", "/sys/class/net"), iface, "device", "infiniband")
        devs = sorted(os.listdir(p)) if os.path.isdir(p) else []
        if not devs:
            sys.exit("fabric subnet %s: no RDMA device behind %s for a verbs provider; set spec.client.fabricDomain" % (net, iface))
        dom = devs[0]
    if not name_ok.match(dom):
        sys.exit("fabric domain %r is not a device name" % dom)
print(ip, dom)
`

// fabricPrelude is the shell that pins a client's fabric address before it runs,
// or "" without spec.client.fabricSubnet. See daosv1alpha1.ClientSpec.FabricSubnet.
func fabricPrelude(sys *daosv1alpha1.DaosSystem) string {
	return fabricPreludeOr(sys, "exit 1")
}

// fabricPreludeOr is fabricPrelude with onFail run when no address is found (the
// script's reason goes to stderr): a script with its own way to report, such as the
// restore Job's envelope, passes it here.
func fabricPreludeOr(sys *daosv1alpha1.DaosSystem, onFail string) string {
	c := sys.Spec.Client
	if c.FabricSubnet == "" {
		return ""
	}
	// the script's output is data ("<address> <domain>", both checked there): split, never eval
	return "fabric_env=$(python3 -c " + dmg.ShellQuote(fabricEnvScript) + " " + dmg.ShellQuote(c.FabricSubnet) + " " +
		dmg.ShellQuote(sys.Spec.Provider) + " " + dmg.ShellQuote(c.FabricDomain) + ") || " + onFail + "; " +
		"export D_INTERFACE=\"${fabric_env%% *}\" D_DOMAIN=\"${fabric_env#* }\"; "
}
