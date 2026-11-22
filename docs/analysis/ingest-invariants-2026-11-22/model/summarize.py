# Copyright 2026 Marcelo Cantos
# SPDX-License-Identifier: Apache-2.0
"""Summarise TLC output files as a Markdown table.

Usage: python3 -I summarize.py OUT_DIR NAME...

For each NAME, reads OUT_DIR/NAME.out and prints one row: the result
(the violated property, or "no error"), distinct states, depth of the
search (or the trace length for a violation) and wall time.
"""

import os
import re
import sys


def summarise(path):
    try:
        text = open(path).read()
    except OSError:
        return ("not run", "", "", "")
    m = re.search(r"Error: (Invariant|Temporal property|Action property) (\w+) is violated", text)
    if m:
        result = f"{m.group(2)} violated"
    elif "Model checking completed. No error has been found." in text:
        result = "no error"
    elif "Error:" in text:
        result = "TLC error: " + re.search(r"Error: (.*)", text).group(1)[:60]
    else:
        result = "incomplete"
    distinct = re.findall(r"([\d,]+) distinct states found", text)
    depth = re.search(r"The depth of the complete state graph search is (\d+)", text)
    steps = len(re.findall(r"^State \d+:", text, re.M))
    wall = re.search(r"Finished in (.*?) at", text)
    return (
        result,
        distinct[-1] if distinct else "",
        (depth.group(1) if depth else "") if not m else f"trace {steps}",
        wall.group(1) if wall else "",
    )


def main():
    out_dir, names = sys.argv[1], sys.argv[2:]
    print("| Config | Result | Distinct states | Depth | Time |")
    print("|---|---|---|---|---|")
    for n in names:
        r = summarise(os.path.join(out_dir, n + ".out"))
        print(f"| `{n}` | {r[0]} | {r[1]} | {r[2]} | {r[3]} |")


if __name__ == "__main__":
    main()
