# Copyright 2026 Marcelo Cantos
# SPDX-License-Identifier: Apache-2.0
"""Print a TLC counterexample as per-step changes.

Usage: python3 -I trace_diff.py < tlc-output.txt

Reads TLC's textual trace ("State N: <Action ...>" followed by
"/\\ var = value" conjuncts) and prints, for each step, the action name
and only the variables whose value changed from the previous state.
"""

import re
import sys


def parse(lines):
    states = []
    cur = None
    var = None
    for line in lines:
        m = re.match(r"^State (\d+): (.*)$", line)
        if m:
            cur = {"n": int(m.group(1)), "action": m.group(2), "vars": {}}
            states.append(cur)
            var = None
            continue
        if cur is None:
            continue
        m = re.match(r"^/\\ (\w+) = (.*)$", line)
        if m:
            var = m.group(1)
            cur["vars"][var] = m.group(2).strip()
            continue
        if var is not None and line.strip() and not line.startswith("State "):
            if re.match(r"^\d+ states generated", line) or line.startswith("Error"):
                cur = None
                var = None
                continue
            cur["vars"][var] += " " + line.strip()
    return states


def main():
    states = parse(sys.stdin.read().splitlines())
    prev = {}
    for s in states:
        action = re.sub(r" line \d+, col \d+ to line \d+, col \d+ of module \w+", "", s["action"])
        print(f"--- {s['n']}: {action}")
        for k, v in s["vars"].items():
            if prev.get(k) != v:
                print(f"    {k} = {re.sub(r'  +', ' ', v)}")
        prev = s["vars"]


if __name__ == "__main__":
    main()
