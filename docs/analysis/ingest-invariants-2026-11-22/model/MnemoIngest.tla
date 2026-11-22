---------------------------- MODULE MnemoIngest ----------------------------
\* Copyright 2026 Marcelo Cantos
\* SPDX-License-Identifier: Apache-2.0
\*
\* One transcript file, the mnemo ingest protocol at master 61357ee.
\*
\* A line is one unit; an offset is a line count. A record id (rid) is the
\* identity of a line's content; the same rid in two file generations is the
\* same record. Code mapping (internal/store):
\*
\*   Decide(a)        jsonlResume                    jsonl_lines.go:143
\*   Parse(a)         scanJSONL (bounded by size)    jsonl_lines.go:255
\*   Write(a)         checkJSONLResume, replay,      jsonl_lines.go:336,552,634
\*                    insertEntry / OR IGNORE,       store.go:4537
\*                    appendOffsetCollision,         jsonl_lines.go:678
\*                    tagSourceStatus,               sourcetier.go
\*                    putIngestCursor (+check),      jsonl_lines.go:412,354
\*                    commitIngest (publish mem)     store.go:4416
\*   "W" actors       Watch -> debouncer -> ingestFile (one in flight per key)
\*   Poll(k)          safetyPoll / PollTracker: known keys, size > offset
\*   "B"              IngestAll walk + worker parse + runWriter savepoint
\*   Crash/Restart    process death; New() reloads ingest_state, inode unknown
\*
\* Every write runs on the single writer connection (SetMaxOpenConns(1)), so
\* a write is one atomic step here. For the Claude family the watcher parses
\* inside its transaction (ingestClaudeOnce) and skips lines at or below the
\* published cursor read after BEGIN; other families parse first and write
\* later (ingestParsedOnce). IngestAll always writes through writeParsedFile.
\*
\* Alias = TRUE models a project root whose configured path contains a
\* symlink: IngestAll and the poll use key "P2" (the walk spelling); the
\* watcher canonicalises event paths with EvalSymlinks and uses key "P1".

EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
    Family,        \* "claude" | "offset"   (offset = Codex/Grok/Cursor/Omp-no-id)
    MaxRids,       \* bound on distinct records ever written
    MaxMuts,       \* bound on file mutations
    MaxCrashes,    \* bound on daemon crashes
    PW,            \* prefix window in lines (64 KiB in the code)
    Anon,          \* rids that carry no native uuid (Claude only)
    DropEvents,    \* TRUE: a mutation may produce no watcher event
    AllowRotate,   \* rename a new file over the path
    AllowTruncate, \* truncate in place
    AllowRewrite,  \* same-size in-place rewrite of one line
    KeepMtime,     \* TRUE: a rewrite may leave mtime unchanged (known gap)
    Alias,         \* see header
    Fixes          \* candidate fixes applied to the model, to look past a finding:
                   \*   "stale"   after taking the writer connection, a resume
                   \*             decision is re-validated against the cursor
                   \*             published since: it must start at or below it,
                   \*             the file must not be shorter than it, and inode
                   \*             and prefix must match, with no shortcut for a
                   \*             read that started at byte 0. Every writer then
                   \*             re-anchors at that cursor: lines at or below it
                   \*             are skipped (as ingestClaudeOnce already does)
                   \*             and appendOffsetCollision compares the cursor
                   \*             with the re-anchored start
                   \*   "regress" a restarted write does not move the cursor back
                   \*             when the published generation is still the file
                   \*             (inode, and prefix of the file at the published
                   \*             offset)
                   \*   "collide" appendOffsetCollision first consumes a stored
                   \*             record with the same content

Keys    == IF Alias THEN {"P1", "P2"} ELSE {"P1"}
BKey    == IF Alias THEN "P2" ELSE "P1"
WOf(k)  == IF k = "P1" THEN "W1" ELSE "W2"
KeyOfW(w) == IF w = "W1" THEN "P1" ELSE "P2"
WActors == {WOf(k) : k \in Keys}
Actors  == WActors \cup {"B"}

Min(a, b) == IF a < b THEN a ELSE b
Max(a, b) == IF a > b THEN a ELSE b
Prefix(c, n) == SubSeq(c, 1, Min(n, Len(c)))
Sig(c, off) == Prefix(c, Min(off, PW))

NoCursor == [off |-> 0, sig |-> <<>>, rsize |-> 0, rmtime |-> 0, have |-> FALSE,
             gino |-> 0, gepoch |-> 0, gcontent |-> <<>>, exists |-> FALSE]
NoMem    == [off |-> 0, sig |-> <<>>, ino |-> 0, rsize |-> 0, rmtime |-> 0,
             have |-> FALSE, known |-> FALSE]
NoSnap   == [ino |-> 0, size |-> 0, mtime |-> 0, content |-> <<>>, epoch |-> 0,
             start |-> 0, end |-> 0, restarted |-> FALSE]
NoDec    == [off |-> 0, restarted |-> FALSE]

VARIABLES
    content, ino, mtime, nextRid, nextIno, muts,  \* the file
    epoch,                                        \* ghost: bumps on every non-append change
    rows, nextKey, dbC, tag,                      \* durable (SQLite)
    mem, up, crashes,                             \* process memory
    st, dec, snap, tries, dirty, evt, retry,      \* actors
    skipped                                       \* ghost: rids B/W chose not to insert

fileVars  == <<content, ino, mtime, nextRid, nextIno, muts, epoch>>
dbVars    == <<rows, nextKey, dbC, tag>>
actorVars == <<st, dec, snap, tries, dirty, evt, retry>>
vars == <<content, ino, mtime, nextRid, nextIno, muts, epoch, rows, nextKey, dbC, tag,
          mem, up, crashes, st, dec, snap, tries, dirty, evt, retry, skipped>>

Init ==
    /\ content = <<1>> /\ ino = 1 /\ mtime = 1 /\ nextRid = 2 /\ nextIno = 2
    /\ muts = 0 /\ epoch = 0
    /\ rows = {} /\ nextKey = 1 /\ dbC = [k \in Keys |-> NoCursor] /\ tag = FALSE
    /\ mem = [k \in Keys |-> NoMem] /\ up = TRUE /\ crashes = 0
    /\ st = [a \in Actors |-> IF a = "B" THEN "start" ELSE "idle"]
    /\ dec = [a \in Actors |-> NoDec]
    /\ snap = [a \in Actors |-> NoSnap]
    /\ tries = [a \in Actors |-> 0]
    /\ dirty = [w \in WActors |-> FALSE]
    /\ evt = FALSE
    /\ retry = [k \in Keys |-> FALSE]
    /\ skipped = {}

KeyOfA(a) == IF a = "B" THEN BKey ELSE KeyOfW(a)

-----------------------------------------------------------------------------
\* File mutations by the transcript's producer.

Event == IF up THEN (IF DropEvents THEN evt' \in BOOLEAN ELSE evt' = TRUE)
         ELSE evt' = evt

AppendLine ==
    /\ muts < MaxMuts /\ nextRid <= MaxRids
    /\ content' = Append(content, nextRid)
    /\ nextRid' = nextRid + 1 /\ mtime' = mtime + 1 /\ muts' = muts + 1
    /\ Event
    /\ UNCHANGED <<ino, nextIno, epoch, rows, nextKey, dbC, tag, mem, up, crashes,
                   st, dec, snap, tries, dirty, retry, skipped>>

\* Rename a new file over the path. The new file is the same records (a
\* copy, e.g. an editor's atomic save), the same plus one new, or the same
\* with its first record replaced by a new one.
Rotate ==
    /\ AllowRotate /\ muts < MaxMuts
    /\ \E kind \in {"copy", "extend", "replace"} :
         /\ kind # "copy" => nextRid <= MaxRids
         /\ kind = "replace" => Len(content) > 0
         /\ content' = CASE kind = "copy"   -> content
                          [] kind = "extend" -> Append(content, nextRid)
                          [] kind = "replace" -> [content EXCEPT ![1] = nextRid]
         /\ nextRid' = IF kind = "copy" THEN nextRid ELSE nextRid + 1
    /\ ino' = nextIno /\ nextIno' = nextIno + 1
    /\ mtime' = mtime + 1 /\ muts' = muts + 1 /\ epoch' = epoch + 1
    /\ Event
    /\ UNCHANGED <<rows, nextKey, dbC, tag, mem, up, crashes,
                   st, dec, snap, tries, dirty, retry, skipped>>

Truncate ==
    /\ AllowTruncate /\ muts < MaxMuts /\ Len(content) > 0
    /\ \E n \in 0..(Len(content) - 1) : content' = SubSeq(content, 1, n)
    /\ mtime' = mtime + 1 /\ muts' = muts + 1 /\ epoch' = epoch + 1
    /\ Event
    /\ UNCHANGED <<ino, nextIno, nextRid, rows, nextKey, dbC, tag, mem, up,
                   crashes, st, dec, snap, tries, dirty, retry, skipped>>

\* Same-size in-place rewrite of one line with a new record.
Rewrite ==
    /\ AllowRewrite /\ muts < MaxMuts /\ Len(content) > 0 /\ nextRid <= MaxRids
    /\ \E p \in 1..Len(content) : content' = [content EXCEPT ![p] = nextRid]
    /\ nextRid' = nextRid + 1
    /\ IF KeepMtime THEN mtime' \in {mtime, mtime + 1} ELSE mtime' = mtime + 1
    /\ muts' = muts + 1 /\ epoch' = epoch + 1
    /\ Event
    /\ UNCHANGED <<ino, nextIno, rows, nextKey, dbC, tag, mem, up, crashes,
                   st, dec, snap, tries, dirty, retry, skipped>>

-----------------------------------------------------------------------------
\* Triggers: watcher event (key P1 only), safety poll, retry queue.

StartW(w) == IF st[w] = "idle"
             THEN /\ st' = [st EXCEPT ![w] = "start"]
                  /\ tries' = [tries EXCEPT ![w] = 0]
                  /\ UNCHANGED dirty
             ELSE /\ dirty' = [dirty EXCEPT ![w] = TRUE]
                  /\ UNCHANGED <<st, tries>>

Deliver ==
    /\ up /\ evt
    /\ evt' = FALSE
    /\ StartW("W1")
    /\ UNCHANGED <<fileVars, dbVars, mem, up, crashes, dec, snap, retry, skipped>>

\* Poll probes known keys only; a JSONL path is nominated when it grew past
\* its cursor, or when it is in the retry queue.
Poll(k) ==
    /\ up
    /\ \/ retry[k]
       \/ mem[k].known /\ Len(content) > mem[k].off
    /\ st[WOf(k)] = "idle"
    /\ retry' = [retry EXCEPT ![k] = FALSE]
    /\ StartW(WOf(k))
    /\ UNCHANGED <<fileVars, dbVars, mem, up, crashes, dec, snap, evt, skipped>>

-----------------------------------------------------------------------------
\* jsonlResume on the current stat and the published generation.
Resume(k) ==
    LET m == mem[k] IN
    IF m.ino # 0 /\ m.ino # ino THEN [kind |-> "restart"]
    ELSE IF Len(content) < m.off THEN [kind |-> "restart"]
    ELSE IF m.off = Len(content) /\ m.have /\ m.rsize = Len(content)
            /\ m.rmtime = mtime THEN [kind |-> "caughtup"]
    ELSE IF Min(m.off, PW) > 0 /\ m.sig # Sig(content, m.off)
         THEN [kind |-> "restart"]
    ELSE IF m.off >= Len(content) THEN [kind |-> "caughtup"]
    ELSE [kind |-> "resume", off |-> m.off]

\* jsonlResume stamps the inode it saw when the generation had none, in the
\* fingerprint and prefix branches only, which a zero cursor never reaches.
StampIno(k, r) ==
    IF r.kind # "restart" /\ mem[k].ino = 0 /\ mem[k].off > 0
    THEN mem' = [mem EXCEPT ![k].ino = ino]
    ELSE UNCHANGED mem

ClaudeW(a) == Family = "claude" /\ a # "B"

Decide(a) ==
    /\ up /\ st[a] = "start"
    /\ LET k == KeyOfA(a)
           r == Resume(k) IN
       /\ StampIno(k, r)
       /\ IF r.kind = "caughtup"
          THEN /\ st' = [st EXCEPT ![a] = "end"]
               /\ UNCHANGED dec
          ELSE /\ dec' = [dec EXCEPT ![a] =
                    IF r.kind = "restart" THEN [off |-> 0, restarted |-> TRUE]
                    ELSE [off |-> r.off, restarted |-> FALSE]]
               /\ st' = [st EXCEPT ![a] = IF ClaudeW(a) THEN "parsed" ELSE "decided"]
               \* The Claude watcher parses inside its transaction: its
               \* snapshot is taken in Write.
    /\ UNCHANGED <<fileVars, dbVars, up, crashes, snap, tries, dirty, evt, retry, skipped>>

TakeSnap(off, restarted) ==
    [ino |-> ino, size |-> Len(content), mtime |-> mtime, content |-> content, epoch |-> epoch,
     start |-> off, end |-> Max(off, Len(content)), restarted |-> restarted]

Parse(a) ==
    /\ up /\ st[a] = "decided"
    /\ Len(content) >= dec[a].off   \* else scanJSONL: errTranscriptTruncated
    /\ snap' = [snap EXCEPT ![a] = TakeSnap(dec[a].off, dec[a].restarted)]
    /\ st' = [st EXCEPT ![a] = "parsed"]
    /\ UNCHANGED <<fileVars, dbVars, mem, up, crashes, dec, tries, dirty, evt, retry, skipped>>

Fail(a) ==
    \* ingestParsed retries once from byte 0; then queueIngestRetry.
    /\ IF a # "B" /\ tries[a] = 0
       THEN /\ st' = [st EXCEPT ![a] = IF ClaudeW(a) THEN "parsed" ELSE "decided"]
            /\ dec' = [dec EXCEPT ![a] = [off |-> 0, restarted |-> TRUE]]
            /\ tries' = [tries EXCEPT ![a] = 1]
            /\ UNCHANGED retry
       ELSE /\ st' = [st EXCEPT ![a] = "end"]
            /\ retry' = [retry EXCEPT ![KeyOfA(a)] = TRUE]
            /\ UNCHANGED <<dec, tries>>
    /\ UNCHANGED <<fileVars, dbVars, mem, up, crashes, snap, dirty, evt, skipped>>

\* scanJSONL refuses a file already shorter than the chosen offset. The
\* IngestAll worker re-parses at once from 0 as restarted (store.go:4016);
\* the watcher's ingestParsed retries once from 0, then queues.
ParseTruncated(a) ==
    /\ up /\ st[a] = "decided"
    /\ Len(content) < dec[a].off
    /\ IF a = "B" /\ ~dec[a].restarted
       THEN /\ dec' = [dec EXCEPT ![a] = [off |-> 0, restarted |-> TRUE]]
            /\ UNCHANGED <<fileVars, dbVars, mem, up, crashes, st, snap, tries, dirty,
                           evt, retry, skipped>>
       ELSE Fail(a)

-----------------------------------------------------------------------------
\* The write transaction.

\* snapshot.check: same inode, not shorter, same mtime at the same size,
\* the same first min(size at open, PW) lines, and (when grown) the
\* consumed range unchanged.
SnapOK(s) ==
    /\ s.ino = ino
    /\ Len(content) >= s.size
    /\ (Len(content) = s.size => mtime = s.mtime)
    /\ Prefix(content, Min(s.size, PW)) = Prefix(s.content, PW)
    /\ (Len(content) > s.size =>
          SubSeq(content, s.start + 1, s.end) = SubSeq(s.content, s.start + 1, s.end))

\* checkJSONLResume against the published generation.
ResumeOK(k, s) ==
    IF "stale" \in Fixes
    THEN /\ s.start <= mem[k].off
         /\ Len(s.content) >= mem[k].off
         /\ ~(mem[k].ino # 0 /\ s.ino # mem[k].ino)
         /\ mem[k].sig = Sig(s.content, mem[k].off)
    ELSE \* checkJSONLResume as shipped (jsonl_lines.go:336)
         \/ s.start = 0
         \/ /\ ~(mem[k].ino # 0 /\ s.ino # mem[k].ino)
            /\ ~(Min(mem[k].off, PW) > 0 /\ Min(mem[k].off, PW) <= Min(Len(s.content), PW)
                 /\ mem[k].sig # Sig(s.content, mem[k].off))

KeyFor(p, r) == IF Family = "offset" THEN <<"o", p>>
                ELSE IF r \in Anon THEN <<"none">> ELSE <<"n", r>>

Keyset(R) == {row.key : row \in R}
CountRid(R, r) == Cardinality({row \in R : row.rid = r})

\* Insert lines s.content[from+1 .. s.end] one by one. st = [rows, nk, cnt,
\* skip] where cnt is the replay multiset (restarted) and skip the ghost.
RECURSIVE InsLoop(_, _, _, _, _)
InsLoop(s, p, collide, replay, acc) ==
    IF p > s.end THEN acc
    ELSE
    LET r == s.content[p]
        k == KeyFor(p, r)
        fresh == <<"x", acc.nk>>
        occupied == k # <<"none">> /\ k \in Keyset(acc.rows)
        next ==
          IF replay THEN
            IF acc.cnt[r] > 0
            THEN [acc EXCEPT !.cnt[r] = @ - 1]
            ELSE IF occupied
                 THEN [acc EXCEPT !.rows = @ \cup {[rid |-> r, key |-> fresh]}, !.nk = @ + 1]
                 ELSE [acc EXCEPT !.rows = @ \cup {[rid |-> r, key |-> IF k = <<"none">> THEN fresh ELSE k]},
                                  !.nk = @ + 1]
          ELSE IF k = <<"none">>
            THEN [acc EXCEPT !.rows = @ \cup {[rid |-> r, key |-> fresh]}, !.nk = @ + 1]
          ELSE IF ~occupied
            THEN [acc EXCEPT !.rows = @ \cup {[rid |-> r, key |-> k]}]
          ELSE IF collide /\ "collide" \in Fixes /\ CountRid(acc.rows, r) > 0
            THEN [acc EXCEPT !.skip = @ \cup {r}]
          ELSE IF collide
            \* appendOffsetCollision: allocate a fresh uuid, no content check.
            THEN [acc EXCEPT !.rows = @ \cup {[rid |-> r, key |-> fresh]}, !.nk = @ + 1]
          ELSE [acc EXCEPT !.skip = @ \cup {r}]
    IN InsLoop(s, p + 1, collide, replay, next)

Write(a) ==
    /\ up /\ st[a] = "parsed"
    /\ LET k  == KeyOfA(a)
           s  == IF ClaudeW(a) THEN TakeSnap(dec[a].off, dec[a].restarted) ELSE snap[a]
           \* ingestClaudeOnce: skip lines at or below the published cursor
           \* read after BEGIN (not on a restarted read).
           from == IF (ClaudeW(a) \/ "stale" \in Fixes) /\ ~s.restarted
                   THEN Max(s.start, mem[k].off) ELSE s.start
           collide == /\ Family = "offset" /\ ~s.restarted
                      /\ dbC[k].exists /\ tag
                      /\ dbC[k].off = IF "stale" \in Fixes THEN from ELSE s.start
           acc0 == [rows |-> rows, nk |-> nextKey,
                    cnt  |-> [r \in 1..MaxRids |-> CountRid(rows, r)],
                    skip |-> {}]
           acc == InsLoop(s, from + 1, collide, s.restarted, acc0)
           c == dbC[k]
           \* The published generation is the file now (and SnapOK shows the
           \* snapshot is a prefix of the file now): an absolute write would
           \* only move the cursor back over it.
           \* As fixes/fix-d2-regress.patch: prefix only (the inode is not
           \* persisted).
           sameGen == c.exists /\ c.off <= Len(content)
                      /\ c.sig = Sig(content, c.off)
           absolute == s.restarted /\ ~("regress" \in Fixes /\ sameGen)
           newOff == IF absolute THEN s.end ELSE Max(c.off, s.end)
           adv == absolute \/ s.end >= c.off
       IN
       IF ~(s.restarted \/ ResumeOK(k, s)) \/ ~SnapOK(s) \/ Len(content) < s.start
       THEN Fail(a)
       ELSE
         /\ rows' = acc.rows /\ nextKey' = acc.nk
         /\ skipped' = skipped \cup acc.skip
         /\ tag' = (tag \/ s.restarted)
         /\ dbC' = [dbC EXCEPT ![k] =
               [off |-> newOff,
                sig |-> IF adv THEN Sig(s.content, s.end) ELSE c.sig,
                rsize |-> IF adv THEN s.size ELSE c.rsize,
                rmtime |-> IF adv THEN s.mtime ELSE c.rmtime,
                have |-> TRUE,
                gino |-> IF adv THEN s.ino ELSE c.gino,
                gepoch |-> IF adv THEN s.epoch ELSE c.gepoch,
                gcontent |-> IF adv THEN s.content ELSE c.gcontent,
                exists |-> TRUE]]
         \* commitIngest: publish when absolute or not behind.
         /\ mem' = [mem EXCEPT ![k] =
               IF absolute \/ s.end >= mem[k].off
               THEN [off |-> s.end, sig |-> Sig(s.content, s.end), ino |-> s.ino,
                     rsize |-> s.size, rmtime |-> s.mtime, have |-> TRUE, known |-> TRUE]
               ELSE [mem[k] EXCEPT !.known = TRUE]]
         /\ st' = [st EXCEPT ![a] = "end"]
         /\ UNCHANGED <<fileVars, up, crashes, dec, snap, tries, dirty, evt, retry>>

\* A watcher callback returns; a dirty key runs once more.
Finish(a) ==
    /\ up /\ st[a] = "end"
    /\ IF a # "B" /\ dirty[a]
       THEN /\ st' = [st EXCEPT ![a] = "start"]
            /\ dirty' = [dirty EXCEPT ![a] = FALSE]
            /\ tries' = [tries EXCEPT ![a] = 0]
       ELSE /\ st' = [st EXCEPT ![a] = IF a = "B" THEN "done" ELSE "idle"]
            /\ UNCHANGED <<dirty, tries>>
    /\ UNCHANGED <<fileVars, dbVars, mem, up, crashes, dec, snap, evt, retry, skipped>>

-----------------------------------------------------------------------------
Crash ==
    /\ up /\ crashes < MaxCrashes
    /\ up' = FALSE /\ crashes' = crashes + 1
    /\ st' = [a \in Actors |-> "idle"]
    /\ dec' = [a \in Actors |-> NoDec] /\ snap' = [a \in Actors |-> NoSnap]
    /\ tries' = [a \in Actors |-> 0] /\ dirty' = [w \in WActors |-> FALSE]
    /\ evt' = FALSE /\ retry' = [k \in Keys |-> FALSE]
    /\ mem' = [k \in Keys |-> NoMem]
    /\ UNCHANGED <<fileVars, dbVars, skipped>>

\* New(): offsets and gens from ingest_state; the inode is not persisted.
Restart ==
    /\ ~up
    /\ up' = TRUE
    /\ mem' = [k \in Keys |-> IF dbC[k].exists
                 THEN [off |-> dbC[k].off, sig |-> dbC[k].sig, ino |-> 0,
                       rsize |-> dbC[k].rsize, rmtime |-> dbC[k].rmtime,
                       have |-> dbC[k].have, known |-> TRUE]
                 ELSE NoMem]
    /\ st' = [a \in Actors |-> IF a = "B" THEN "start" ELSE "idle"]
    /\ UNCHANGED <<fileVars, dbVars, crashes, dec, snap, tries, dirty, evt, retry, skipped>>

Next ==
    \/ AppendLine \/ Rotate \/ Truncate \/ Rewrite
    \/ Deliver \/ \E k \in Keys : Poll(k)
    \/ \E a \in Actors : Decide(a) \/ Parse(a) \/ ParseTruncated(a) \/ Write(a) \/ Finish(a)
    \/ Crash \/ Restart

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Properties.

StoredRids == {row.rid : row \in rows}

\* I4/I5: a record is stored at most once.
NoDuplicate == \A r \in 1..MaxRids : CountRid(rows, r) <= 1

\* I6: every line below a committed cursor, in the content that cursor was
\* taken from, is stored.
CursorSound == \A k \in Keys : dbC[k].exists =>
                 \A p \in 1..Min(dbC[k].off, Len(dbC[k].gcontent)) :
                   dbC[k].gcontent[p] \in StoredRids

\* I8: published memory equals the durable cursor while the process runs.
MemMirrorsDb == up => \A k \in Keys : mem[k].known =>
                  mem[k].off = dbC[k].off /\ mem[k].sig = dbC[k].sig

\* I2/I3: once nothing is pending, every line of the file is stored.
Quiescent ==
    /\ up
    /\ \A a \in Actors : st[a] \in {"idle", "done"}
    /\ ~evt
    /\ \A k \in Keys : ~retry[k] /\ ~(mem[k].known /\ Len(content) > mem[k].off)
NoLossWhenQuiet == Quiescent => \A p \in 1..Len(content) : content[p] \in StoredRids

\* I5 (action property): while the stored and the new cursor both belong to
\* the file's current generation (ghost epoch), the cursor never moves back. A stale write that lands after the file moved on is not counted
\* here; its effect is checked by the other properties.
CursorMonotonic ==
    [][\A k \in Keys : (dbC[k].exists /\ dbC[k].gepoch = epoch /\ dbC'[k].gepoch = epoch)
                       => dbC'[k].off >= dbC[k].off]_vars

=============================================================================
