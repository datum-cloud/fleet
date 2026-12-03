#!/usr/bin/python3 -I
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import time


def command(*arguments):
    result = subprocess.run(arguments, check=True, capture_output=True, text=True, timeout=3)
    if len(result.stdout) > 65536:
        raise ValueError("observation too large")
    return result.stdout.strip()


def challenge(original):
    match = re.fullmatch(r"fleet-runtime-proof ([0-9a-f]{64})", original)
    if not match:
        raise ValueError("invalid challenge")
    return match[1]


def read_lease(path):
    data = path.read_text()
    if len(data) > 16384:
        raise ValueError("lease too large")
    return dict(line.split("=", 1) for line in data.splitlines() if "=" in line and not line.startswith("#"))


def remaining_lifetime(address, lease, lease_path):
    remaining = address.get("valid_life_time")
    configured = int(lease["LIFETIME"])
    age = time.time() - lease_path.stat().st_mtime
    if type(remaining) is not int or remaining <= 0 or remaining >= 4294967295:
        raise ValueError("address has no finite remaining DHCP lifetime")
    if configured <= 0 or remaining > configured or age < -5 or age >= configured:
        raise ValueError("stale DHCP lease")
    return str(remaining)


def observe(nonce):
    config_bytes = Path("/etc/fleet-runtime-proof/config.json").read_bytes()
    config = json.loads(config_bytes)
    identity = json.loads(Path("/etc/fleet-runtime-proof/identity.json").read_text())
    interfaces = json.loads(command("/usr/sbin/ip", "-j", "link", "show"))
    matches = [entry for entry in interfaces if entry.get("address", "").lower() == config["nicMAC"]]
    if len(matches) != 1:
        raise ValueError("selected NIC is not unique")
    interface = matches[0]
    lease_path = Path("/run/systemd/netif/leases") / str(interface["ifindex"])
    lease = read_lease(lease_path)
    lease_address = str(ipaddress.IPv4Address(lease["ADDRESS"]))
    addresses = json.loads(command("/usr/sbin/ip", "-j", "-4", "address", "show", "dev", interface["ifname"]))[0]["addr_info"]
    selected = [address for address in addresses if address["local"] == lease_address and address.get("scope") == "global"]
    if len(selected) != 1:
        raise ValueError("DHCP address not currently configured")
    lifetime = remaining_lifetime(selected[0], lease, lease_path)
    connection = os.environ["SSH_CONNECTION"].split()
    if len(connection) != 4 or str(ipaddress.ip_address(connection[2])) != lease_address:
        raise ValueError("SSH did not arrive at selected DHCP address")
    routes = json.loads(command("/usr/sbin/ip", "-j", "-4", "route", "show", "dev", interface["ifname"]))
    root = json.loads(command("/usr/bin/findmnt", "-J", "-o", "SOURCE,UUID,FSTYPE,OPTIONS", "/"))["filesystems"][0]
    if root["uuid"] != identity["rootUUID"] or root["fstype"] != "ext4":
        raise ValueError("unexpected root filesystem")
    parent = command("/usr/bin/lsblk", "-ndo", "PKNAME", root["source"])
    if not parent or Path("/dev", parent).resolve() != Path(identity["disk"]).resolve(strict=True):
        raise ValueError("unexpected root disk")
    return {
        "schema": "fleet-runtime-proof/v1", "nonce": nonce,
        "installationIncarnation": config["installationIncarnation"],
        "imageDigest": config["imageDigest"],
        "configDigest": "sha256:" + hashlib.sha256(config_bytes).hexdigest(),
        "bootID": Path("/proc/sys/kernel/random/boot_id").read_text().strip(),
        "root": root, "installedDisk": identity["disk"],
        "nic": {"name": interface["ifname"], "mac": interface["address"], "ifindex": interface["ifindex"]},
        "dhcp": {"address": lease_address, "prefixLength": selected[0]["prefixlen"],
                 "serverAddress": lease.get("SERVER_ADDRESS"), "lifetimeSeconds": lifetime},
        "routes": routes, "localConnectionAddress": connection[2],
    }


def main():
    signal.alarm(8)
    try:
        response = json.dumps(observe(challenge(os.environ.get("SSH_ORIGINAL_COMMAND", ""))), separators=(",", ":"))
        if len(response.encode()) + 1 > 16384:
            raise ValueError("response too large")
        print(response)
    except Exception:
        print('{"error":"proof-unavailable"}')
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
