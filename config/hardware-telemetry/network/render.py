"""Render a single-port collector fragment from a reviewed non-secret assignment."""

import json
from pathlib import Path
import re
import sys


def render(assignment):
    template = Path(__file__).with_name("collector.json.template").read_text()
    pattern = r"@@([A-Z_]+)@@"
    if set(assignment) != set(re.findall(pattern, template)):
        raise ValueError("assignment keys must exactly match the template")
    for value in assignment.values():
        if not isinstance(value, str) or not re.fullmatch(r"[a-zA-Z0-9./:_-]+", value):
            raise ValueError("invalid assignment value")
    if not re.fullmatch(r"[1-9][0-9]*", assignment["IFINDEX"]) or int(assignment["IFINDEX"]) > 2147483647:
        raise ValueError("invalid IF-MIB interface index")
    return json.loads(re.sub(pattern, lambda match: assignment[match[1]], template))


if __name__ == "__main__":
    print(json.dumps(render(json.loads(Path(sys.argv[1]).read_text())), indent=2))
