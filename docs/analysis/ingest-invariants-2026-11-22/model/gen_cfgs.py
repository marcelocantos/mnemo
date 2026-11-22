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
    dict(name="ClaudeS", why="Claude, stale decision re-validated", family="claude",
         fixes=fixes("stale")),
    dict(name="OffsetS", why="offset, stale decision re-validated", family="offset",
         fixes=fixes("stale")),
    dict(name="ClaudeSR", why="Claude, stale + regress fixed", family="claude",
         fixes=fixes("stale", "regress")),
    dict(name="OffsetSR", why="offset, stale + regress fixed", family="offset",
         fixes=fixes("stale", "regress")),
    dict(name="OffsetSRC", why="offset, stale + regress + collide fixed", family="offset",
         fixes=fixes("stale", "regress", "collide")),
    dict(name="ClaudeAnonSR", why="Claude with anonymous records, stale + regress fixed",
         family="claude", anon="{1, 2, 3}", fixes=fixes("stale", "regress")),
    # Path aliasing (a symlinked root).
    dict(name="OffsetAlias", why="offset family, symlinked root, all fixes",
         family="offset", alias="TRUE", fixes=fixes("stale", "regress", "collide"),
         muts=2),
    dict(name="ClaudeAnonAlias", why="Claude anonymous, symlinked root, all fixes",
         family="claude", anon="{1, 2, 3}", alias="TRUE",
         fixes=fixes("stale", "regress", "collide"), muts=2),
    # Loss without events: what the safety poll cannot recover.
    dict(name="DropEvents", why="events may be lost, all fixes", family="offset",
         drop="TRUE", fixes=fixes("stale", "regress", "collide")),
    # The documented gaps, to confirm the model sees them.
    dict(name="KeepMtime", why="same-size rewrite keeping mtime (T204 gap)",
         family="claude", keep="TRUE", fixes=fixes("stale", "regress", "collide")),
    dict(name="PrefixWindow", why="rewrite past the prefix window", family="claude",
         pw=1, rotate="FALSE", truncate="FALSE",
         fixes=fixes("stale", "regress", "collide")),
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
