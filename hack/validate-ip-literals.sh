#!/usr/bin/env bash
# Fail on an IPv4 literal in a tracked file that is not a documentation,
# loopback or unspecified address and is not listed in
# hack/ip-literals.allow. This repository is public: a real address must
# never be committed. IPv6 literals are not checked.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
exec python3 -I - <<'EOF'
import ipaddress, re, subprocess, sys

allow = "hack/ip-literals.allow"
always = [ipaddress.ip_network(n) for n in
          ("192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24", "127.0.0.0/8", "0.0.0.0/32")]
rules = []
with open(allow) as f:
    for number, line in enumerate(f, 1):
        fields = line.split("#", 1)[0].split()
        if not fields:
            continue
        if len(fields) > 2:
            sys.exit(f"{allow}:{number}: want CIDR [path-prefix]")
        rules.append((ipaddress.ip_network(fields[0]), fields[1] if len(fields) == 2 else ""))

literal = re.compile(r"(?<![0-9])(?<![0-9]\.)(?:\d{1,3}\.){3}\d{1,3}(?![0-9]|\.[0-9])")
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
        for text in literal.findall(line):
            try:
                address = ipaddress.ip_address(text)
            except ValueError:
                continue
            if any(address in n for n in always):
                continue
            if any(address in n and path.startswith(prefix) for n, prefix in rules):
                continue
            print(f"{path}:{number}: {text} is not a documentation address", file=sys.stderr)
            failed = True
if failed:
    print("Use 192.0.2.0/24, 198.51.100.0/24 or 203.0.113.0/24. For a synthetic lab or "
          f"classification value, add it to {allow}.", file=sys.stderr)
    sys.exit(1)
EOF
