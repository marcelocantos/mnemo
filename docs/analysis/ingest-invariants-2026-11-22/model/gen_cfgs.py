# Copyright 2026 Marcelo Cantos
# SPDX-License-Identifier: Apache-2.0
"""Write the TLC configurations for MnemoIngest.tla.

Usage: python3 -I gen_cfgs.py   (run in this directory)

Each configuration is one row of CONFIGS. The name says what it checks;
the report's model section lists the result of each.
"""

TEMPLATE = """\\* {name}: {why}
SPECIFICATION Spec
CONSTANTS
    Family = "{family}"
    MaxRids = {rids}
    MaxMuts = {muts}
    MaxCrashes = {crashes}
    PW = {pw}
    Anon = {anon}
    DropEvents = {drop}
    AllowRotate = {rotate}
    AllowTruncate = {truncate}
    AllowRewrite = {rewrite}
    KeepMtime = {keep}
    Alias = {alias}
    Fixes = {fixes}
INVARIANTS
{invariants}
PROPERTIES
    CursorMonotonic
CHECK_DEADLOCK FALSE
"""

ALL = ["NoDuplicate", "CursorSound", "MemMirrorsDb", "NoLossWhenQuiet"]

DEFAULTS = dict(
    rids=3, muts=3, crashes=1, pw=9, anon="{}", drop="FALSE", rotate="TRUE",
    truncate="TRUE", rewrite="TRUE", keep="FALSE", alias="FALSE", fixes="{}",
    invariants=ALL,
)


def fixes(*names):
    return "{" + ", ".join(f'"{n}"' for n in names) + "}"


CONFIGS = [
    # As shipped.
    dict(name="Claude", why="Claude family as shipped", family="claude"),
    dict(name="Offset", why="offset-keyed family as shipped", family="offset"),
    # Each finding patched out in turn, to look past it.
    dict(name="ClaudeZ", why="Claude, zero-offset check fixed", family="claude",
         fixes=fixes("zero")),
    dict(name="OffsetZ", why="offset, zero-offset check fixed", family="offset",
         fixes=fixes("zero")),
    dict(name="ClaudeZR", why="Claude, zero + regress fixed", family="claude",
         fixes=fixes("zero", "regress")),
    dict(name="OffsetZR", why="offset, zero + regress fixed", family="offset",
         fixes=fixes("zero", "regress")),
    dict(name="OffsetZRC", why="offset, zero + regress + collide fixed", family="offset",
         fixes=fixes("zero", "regress", "collide")),
    dict(name="ClaudeAnonZR", why="Claude with anonymous records, zero + regress fixed",
         family="claude", anon="{1, 2, 3}", fixes=fixes("zero", "regress")),
    dict(name="ClaudeAnonZRS", why="Claude anonymous, zero + regress + skip fixed",
         family="claude", anon="{1, 2, 3}", fixes=fixes("zero", "regress", "skip")),
    # Path aliasing (a symlinked root).
    dict(name="OffsetAlias", why="offset family, symlinked root, all fixes",
         family="offset", alias="TRUE", fixes=fixes("zero", "regress", "collide", "skip"),
         muts=2),
    dict(name="ClaudeAnonAlias", why="Claude anonymous, symlinked root, all fixes",
         family="claude", anon="{1, 2, 3}", alias="TRUE",
         fixes=fixes("zero", "regress", "collide", "skip"), muts=2),
    # Loss without events: what the safety poll cannot recover.
    dict(name="DropEvents", why="events may be lost, all fixes", family="offset",
         drop="TRUE", fixes=fixes("zero", "regress", "collide", "skip")),
    # The documented gaps, to confirm the model sees them.
    dict(name="KeepMtime", why="same-size rewrite keeping mtime (T204 gap)",
         family="claude", keep="TRUE", fixes=fixes("zero", "regress", "collide", "skip")),
    dict(name="PrefixWindow", why="rewrite past the prefix window", family="claude",
         pw=1, rotate="FALSE", truncate="FALSE",
         fixes=fixes("zero", "regress", "collide", "skip")),
]


def main():
    for c in CONFIGS:
        cfg = dict(DEFAULTS)
        cfg.update(c)
        cfg["invariants"] = "\n".join("    " + i for i in cfg["invariants"])
        with open(cfg["name"] + ".cfg", "w") as f:
            f.write(TEMPLATE.format(**cfg))


if __name__ == "__main__":
    main()
