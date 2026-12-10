#!/usr/bin/env bash
# Fail on an address literal in a tracked file that is not listed in
# hack/ip-literals.allow and is either an IPv4 address other than a
# documentation, loopback or unspecified one, or a global or unique local IPv6
# address outside the documentation ranges. This repository is public: a real
# address must never be committed.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
exec python3 -I - <<'EOF'
import ipaddress, re, subprocess, sys

allow = "hack/ip-literals.allow"
always = [ipaddress.ip_network(n) for n in
          ("192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24", "127.0.0.0/8", "0.0.0.0/32",
           "2001:db8::/32", "3fff::/20")]
# IPv6 is checked only where a real deployment address would fall. Loopback,
# unspecified, link-local and multicast addresses are outside these ranges.
checked_ipv6 = [ipaddress.ip_network(n) for n in ("2000::/3", "fc00::/7")]
rules = []
with open(allow) as f:
    for number, line in enumerate(f, 1):
        fields = line.split("#", 1)[0].split()
        if not fields:
            continue
        if len(fields) > 2:
            sys.exit(f"{allow}:{number}: want CIDR [path-prefix]")
        rules.append((ipaddress.ip_network(fields[0]), fields[1] if len(fields) == 2 else ""))

ipv4 = re.compile(r"(?<![0-9])(?<![0-9]\.)(?:\d{1,3}\.){3}\d{1,3}(?![0-9]|\.[0-9])")
ipv6_run = re.compile(r"[0-9A-Fa-f:.]+")


def addresses(line):
    for text in ipv4.findall(line):
        # A leading zero does not hide an address. An octet over 255 does not
        # make one.
        octets = [int(part) for part in text.split(".")]
        if max(octets) <= 255:
            yield text, ipaddress.IPv4Address(".".join(map(str, octets)))
    for text in ipv6_run.findall(line):
        if text.count(":") < 2:
            continue
        # Drop the punctuation around an address, but keep a "::".
        while text.endswith(".") or (text.endswith(":") and not text.endswith("::")):
            text = text[:-1]
        while text.startswith(".") or (text.startswith(":") and not text.startswith("::")):
            text = text[1:]
        try:
            address = ipaddress.IPv6Address(text)
        except ValueError:
            continue
        if any(address in n for n in checked_ipv6):
            yield text, address


files = subprocess.run(["git", "ls-files", "-z"], check=True, capture_output=True).stdout.decode().split("\0")
failed = False
for path in files:
    if not path or path == allow or path.endswith(("pnpm-lock.yaml", "go.sum")):
        continue
    try:
        with open(path, encoding="utf-8") as f:
            lines = f.readlines()
    except (UnicodeDecodeError, FileNotFoundError, IsADirectoryError):
        continue
    for number, line in enumerate(lines, 1):
        for text, address in addresses(line):
            if any(address in n for n in always):
                continue
            if any(address in n and path.startswith(prefix) for n, prefix in rules):
                continue
            print(f"{path}:{number}: {text} is not a documentation address", file=sys.stderr)
            failed = True
if failed:
    print("Use a documentation address: 192.0.2.0/24, 198.51.100.0/24 or 203.0.113.0/24, "
          "or 2001:db8::/32 for IPv6.\n"
          f"A synthetic lab or classification value that must stay goes in {allow} as\n"
          "'CIDR [path-prefix]', as narrow as the files need. Never list a real address there.",
          file=sys.stderr)
    sys.exit(1)
EOF
