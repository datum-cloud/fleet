#!/usr/bin/env python3
"""Partial, offline evidence checks and isolated client capture; never a proof runner."""
import argparse
import datetime as dt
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


class Refused(Exception):
    pass


def require(ok, message):
    if not ok:
        raise Refused(message)


def read(path):
    require(Path(path).stat().st_size <= 8 * 1024 * 1024, "input exceeds size limit")
    return json.loads(Path(path).read_text())


def stamp(value):
    value = dt.datetime.fromisoformat(value.replace("Z", "+00:00"))
    require(value.tzinfo is not None and value.year > 2000, "invalid evidence timestamp")
    return value


def preflight(path):
    c = read(path)
    require(c["schema"] == 1, "unsupported manifest schema")
    excluded = c["excludedSites"]
    require(isinstance(excluded, list) and excluded, "reviewed site exclusions required")
    require(all(isinstance(site, str) and re.fullmatch(r"[a-zA-Z0-9_.:-]+", site) for site in excluded), "invalid site exclusion")
    for key in ("context", "namespace", "site", "emulator", "runtime", "netns", "interface", "ipamClass"):
        require(isinstance(c[key], str) and re.fullmatch(r"[a-zA-Z0-9_.:-]+", c[key]), "missing or invalid runtime identity")
        require(not any(site.lower() in c[key].lower() for site in excluded), "excluded site identity")
    require(isinstance(c["ipamScope"], dict) and c["ipamScope"], "complete IPAM scope required")
    for role, reference in c["ipamScope"].items():
        require(re.fullmatch(r"[a-zA-Z0-9_.:-]+", role), "invalid scope role")
        require(isinstance(reference, dict) and set(reference) == {"apiGroup", "kind", "name"}, "complete scope reference required")
        for field, value in reference.items():
            require(isinstance(value, str) and (value == "" and field == "apiGroup" or re.fullmatch(r"[a-zA-Z0-9_.:-]+", value)), "invalid scope reference")
            require(not any(site.lower() in value.lower() for site in excluded), "excluded site identity")
    require(c["netns"].startswith("fleet-proof-"), "client requires a dedicated fleet-proof namespace")
    require(c["interface"] != "lo", "client interface cannot be loopback")
    require(c["runtime"] == "linux-netns-relay", "a prepared isolated Linux relay runtime is required")
    for key in ("isolated", "syntheticEmulator", "noPhysicalHosts", "noPublicDHCP", "relayReturnRouteReviewed", "directRenewalRouteReviewed"):
        require(c[key] is True, "isolation and return-path review is incomplete")
    require(re.fullmatch(r"[0-9a-f]{40}", c["reviewedCommit"]), "reviewed commit pin required")
    require(type(c["seconds"]) is int and 1 <= c["seconds"] <= 120, "probe duration must be an integer 1..120 seconds")
    require(re.fullmatch(r"[0-9a-f]{2}(:[0-9a-f]{2}){5}", c["mac"]), "canonical client MAC required")
    require(int(c["mac"][:2], 16) & 3 == 2, "client MAC must be local unicast")
    require(set(c["images"]) == {"worker", "emulator", "kea", "synchronizer", "client"}, "all runtime images need reviewed pins")
    for value in c["images"].values():
        require(re.fullmatch(r"[^\s]+@sha256:[0-9a-f]{64}", value), "immutable image digest required")
    require(set(c["artifacts"]) == {"topology", "emulatorConfig", "keaConfig", "enrollment"}, "reviewed runtime artifacts required")
    for artifact in c["artifacts"].values():
        p = Path(path).resolve().parent / artifact["path"]
        require(p.is_file() and p.stat().st_size <= 8 * 1024 * 1024, "reviewed artifact unavailable")
        require(hashlib.sha256(p.read_bytes()).hexdigest() == artifact["sha256"], "reviewed artifact digest mismatch")
    require(c["expectedInstances"] and len(set(c["expectedInstances"])) == len(c["expectedInstances"]), "expected DHCP instance set required")
    for instance in c["expectedInstances"]:
        require(re.fullmatch(r"[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?", instance), "invalid DHCP instance")
    return c


def verify_feed(feed):
    rows = feed["reservations"]
    require(isinstance(rows, list), "invalid feed reservations")
    canonical = []
    for row in rows:
        require(re.fullmatch(r"[0-9a-f]{2}(:[0-9a-f]{2}){5}", row["mac"]), "noncanonical feed MAC")
        address = ipaddress.ip_address(row["address"])
        require(str(address) == row["address"] and not address.is_unspecified, "noncanonical feed address")
        expires = stamp(row["expires"])
        require(expires.strftime("%Y-%m-%dT%H:%M:%SZ") == row["expires"], "noncanonical feed expiry")
        canonical.append({"mac": row["mac"], "address": row["address"], "expires": row["expires"]})
    require(canonical == sorted(canonical, key=lambda r: r["mac"]), "unordered feed")
    require(len({r["mac"] for r in rows}) == len(rows) == len({r["address"] for r in rows}), "duplicate reservation")
    digest = hashlib.sha256(json.dumps(canonical, separators=(",", ":")).encode()).hexdigest()
    require(feed["revision"] == digest, "feed revision mismatch")
    issued = stamp(feed["issued"])
    require(issued.strftime("%Y-%m-%dT%H:%M:%SZ") == feed["issued"], "noncanonical feed issue time")
    return issued


def verify(c, root):
    """Verify captured IPAM and feed consistency, not custody or packet delivery."""
    root = Path(root)
    op, claim, allocation, boot = [read(root / p) for p in ("operation.json", "claim.json", "allocation.json", "boot-summary.json")]
    name = op["metadata"]["name"]
    require(op["kind"] == "DeviceInstallation", "expected a real installation object")
    require(op["metadata"]["uid"] and claim["metadata"]["uid"] and allocation["metadata"]["uid"], "API object UIDs required")
    require(op["metadata"]["namespace"] == claim["metadata"]["namespace"] == allocation["metadata"]["namespace"] == c["namespace"], "IPAM namespace mismatch")
    require(claim["metadata"]["name"] == name + "-boot", "claim is not operation-derived")
    require(claim["metadata"]["labels"]["fleet.datumapis.com/operation"] == name, "claim operation label mismatch")
    require(claim["spec"]["className"] == c["ipamClass"] and claim["spec"]["scope"] == c["ipamScope"], "claim class or scope mismatch")
    require(claim["spec"]["reclaimPolicy"] == "Delete" and not claim["spec"].get("address"), "claim must use allocator-selected address and Fleet reclaim policy")
    require(stamp(claim["metadata"]["creationTimestamp"]) <= stamp(op["metadata"]["creationTimestamp"]), "claim postdates operation")
    status = claim["status"]
    require(status["phase"] == "Bound", "claim is not Bound")
    address = ipaddress.IPv4Address(status["address"])
    require(status["allocatedCIDR"] == str(address) + "/32", "claim must hold exact /32")
    require(status["boundAllocationRef"]["name"] == allocation["metadata"]["name"], "allocation reference mismatch")
    require(allocation["spec"]["claimRef"]["name"] == claim["metadata"]["name"], "allocation back-reference mismatch")
    require(allocation["spec"]["purpose"] == "Claim" and allocation["status"]["phase"] == "Ready", "allocation is not a ready claim allocation")
    require(allocation["spec"]["poolRef"] == status["poolRef"], "allocation pool mismatch")
    require(allocation["status"]["address"] == str(address) and allocation["status"]["allocatedCIDR"] == status["allocatedCIDR"], "allocation address mismatch")
    network = op["spec"]["bootNetwork"]
    require(network["addressClaim"] == {"apiGroup": "ipam.miloapis.com", "kind": "IPClaim", "name": name + "-boot"}, "operation claim reference mismatch")
    require(network["address"] == boot["address"] == str(address), "operation/admission/IPAM address mismatch")
    fence = boot["fence"]
    require(type(fence) is int and fence > 0, "invalid admission fence")
    operation_key = f"deviceinstallation.{name}.{fence}"
    if len(operation_key) > 128:
        operation_key = f"deviceinstallation.{hashlib.sha256(name.encode()).hexdigest()[:32]}.{fence}"
    require(boot["operation"] == operation_key and boot["mac"] == c["mac"], "boot admission identity mismatch")
    require(op["status"]["admission"]["fence"] == boot["fence"], "operation admission fence mismatch")
    require(set(boot) == {"operation", "fence", "mac", "address", "created", "published", "expires"}, "boot summary must use only allowlisted fields and omit secrets")
    created, published, expires = [stamp(boot[k]) for k in ("created", "published", "expires")]
    require(created <= published < expires, "invalid admission window")
    reports = root / "dhcp-applied.log"
    require(reports.stat().st_size <= 8 * 1024 * 1024, "report log exceeds size limit")
    served, latest = set(), {}
    previous = None
    for line in reports.read_text().splitlines():
        r = json.loads(line)
        at = stamp(r["at"])
        require(previous is None or at >= previous, "out-of-order report log")
        previous = at
        if r.get("retired") or r.get("rejected"):
            continue
        issued = verify_feed(r["feed"])
        require(issued <= at, "report precedes feed issuance")
        instance = r["instance"]
        require(instance in c["expectedInstances"], "unexpected applied DHCP instance")
        rows = r["feed"]["reservations"]
        matching = [v for v in rows if v["mac"] == boot["mac"] and v["address"] == str(address)]
        if published < issued < expires and at < expires and matching:
            require(stamp(matching[0]["expires"]) == expires.replace(microsecond=0), "feed admission expiry mismatch")
            served.add(instance)
        latest[instance] = (issued, rows)
    require(served, "no applied admission feed")
    for instance in c["expectedInstances"]:
        require(instance in latest, "missing expected instance report")
        issued, rows = latest[instance]
        require(issued > published and not any(v["mac"] == boot["mac"] or v["address"] == str(address) for v in rows), "withdrawal unproven")
    return {"status": "PARTIAL_EVIDENCE_ONLY", "operation": name, "claim": claim["metadata"]["name"], "address": str(address), "checks": ["IPAM binding", "admission feed applied", "latest expected feeds withdrawn"], "notProven": ["custody and handoff provenance", "TLS/authenticated collection", "Kea state", "unknown MAC denial", "exact client lease", "T1 direct renewal", "relayed rebind", "fresh grant denied after withdrawal"], "existingLeaseRevoked": False}


def stop(process):
    if process and process.poll() is None:
        os.killpg(process.pid, signal.SIGTERM)
        try:
            process.wait(timeout=3)
        except subprocess.TimeoutExpired:
            os.killpg(process.pid, signal.SIGKILL)
            process.wait(timeout=3)


def probe(c, destination):
    require(sys.platform == "linux", "probe requires Linux and a prepared isolated netns")
    require(Path("/run/netns", c["netns"]).exists(), "reviewed network namespace is missing")
    base = ["ip", "netns", "exec", c["netns"]]
    target = subprocess.run(base + ["readlink", "/proc/self/ns/net"], capture_output=True, timeout=5, check=True).stdout.decode().strip()
    require(target != os.readlink("/proc/self/ns/net"), "client namespace aliases host networking")
    link = json.loads(subprocess.run(base + ["ip", "-j", "link", "show", "dev", c["interface"]], capture_output=True, timeout=5, check=True).stdout)
    require(len(link) == 1 and link[0]["address"] == c["mac"] and "UP" in link[0]["flags"], "client interface identity or state mismatch")
    dest = Path(destination).resolve()
    dest.mkdir(mode=0o700)
    capture = client = None
    try:
        with (dest / "capture.log").open("xb") as caplog, (dest / "client.log").open("xb") as clientlog, (dest / "client.pcap").open("xb") as pcap:
            capture = subprocess.Popen(base + ["tcpdump", "-U", "-n", "-i", c["interface"], "-w", "-", "udp and (port 67 or port 68)"], stdout=pcap, stderr=caplog, start_new_session=True)
            time.sleep(0.5)
            require(capture.poll() is None, "packet capture failed to start")
            client = subprocess.Popen(base + ["udhcpc", "-i", c["interface"], "-n", "-q", "-f", "-t", "4", "-T", "2", "-s", "/bin/true"], stdout=clientlog, stderr=clientlog, start_new_session=True)
            try:
                code = client.wait(timeout=c["seconds"])
            except subprocess.TimeoutExpired:
                code = None
            require(capture.poll() is None, "packet capture ended during probe")
            (dest / "probe.json").write_text(json.dumps({"status": "RAW_EVIDENCE_ONLY", "mac": c["mac"], "netns": c["netns"], "clientExit": code, "seconds": c["seconds"], "renewalTested": False}) + "\n")
    finally:
        stop(client)
        stop(capture)
    return {"status": "RAW_EVIDENCE_ONLY", "renewalTested": False}


def main():
    os.umask(0o077)
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("command", choices=("preflight", "verify", "probe"))
    p.add_argument("--manifest", required=True)
    p.add_argument("--evidence", help="existing captured evidence for verify; NEW private directory for probe")
    args = p.parse_args()
    try:
        c = preflight(args.manifest)
        if args.command == "preflight":
            result = {"status": "INPUTS_CHECKED_ONLY", "liveIsolationVerified": False, "orchestrationImplemented": False}
        else:
            require(args.evidence, "--evidence is required")
            result = verify(c, args.evidence) if args.command == "verify" else probe(c, args.evidence)
        print(json.dumps(result, sort_keys=True))
    except Refused as e:
        print("REFUSED: " + str(e), file=sys.stderr)
        return 1
    except (OSError, ValueError, KeyError, TypeError, AttributeError, IndexError, OverflowError, subprocess.SubprocessError):
        print("REFUSED: missing, malformed or unavailable input/runtime (contents suppressed)", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
