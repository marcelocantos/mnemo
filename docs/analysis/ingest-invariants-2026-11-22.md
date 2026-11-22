# Ingest invariants, 2026-11-22

Deep read-only analysis of the mnemo transcript ingest path at master
`61357ee`. Question: is every transcript line indexed exactly once, in
order, with the right session and timestamp, across file events, polling,
rotation, truncation, rewrites in place, concurrent writers, daemon
restarts and crashes mid-transaction? And on the query side: can a search
return a line from a session that was removed, or miss one that is
committed?

Status: in progress. Sections are filled and committed as they are done.

## 1. What the system is

(pending)

## 2. Invariants

(pending)

## 3. Models and checks

(pending)

## 4. Confirmed defects

(pending)

## 5. Design findings

(pending)

## 6. Query side

(pending)

## 7. Unconfirmed suspicions

(pending)

## 8. Prior partial work (Codex, 2026-11-21)

(pending)

## 9. Coverage

(pending)
