# File snapshots

*Status: first slice built, 2026-12-26 (🎯T299). Off until the config
names roots.*

## Why

On 24 December 2026 a stray `rm -rf` took a home folder. The audit that
followed asked mnemo to rebuild 1,524 text files whose content at a known
commit was on record. From transcripts alone it returned 20 of them
exactly (1.3%); given each file's previous content to start from, 12 of
1,342 (0.9%). A transcript records that a script ran, not what it wrote,
and agents write mostly through scripts. No better parser changes that.

So mnemo looks at the disk. When a tool call names a path, it scans the
work tree around it and keeps each changed file's bytes.

## What is captured

- **Trigger.** Every tool call and result that arrives in the index,
  whichever agent made it. The worker reads new rows from the database;
  ingest does not wait for it.
- **Unit.** The git work tree around any path the call names, its working
  directory included. A script's command rarely says what it writes, so
  naming one path gets the whole tree looked at: files git reports changed
  or untracked, files in commits made since the last scan, and every file
  recorded before. Outside a repository only files a call names are kept.
- **When.** About 5 s after the call, then every minute for half an hour,
  because a command left running goes on writing. A tree that is slow to
  scan is scanned less often: 10 times its last scan's cost apart after a
  call, 30 times otherwise.
- **State, not events.** A record says these bytes were on disk from the
  inode's change time, which programs cannot set back, to the last scan
  that found them unchanged. So a restore can ask for any moment in
  between, including one before the bytes were read. Deletions are
  recorded too: they date a loss. A missing root is an error, never a
  deletion.

### What a record may claim

`complete` rests on these intervals, so one rule covers them all: **an
interval is claimed only as far as the path was proved to lead to the same
unchanged file at both ends.**

- A file is looked at by path before it is read and again after the time
  the record gives. If a rename put another file there meanwhile, the read
  is thrown away.
- A file's change time says how long its bytes have held, not how long the
  file has been at this path: `mv gen.new gen` leaves the times of the
  files in it alone. So an interval also starts no earlier than its
  directories arrived, which their own change times tell.
- A scan vouches, by record, for the files it looked at and found
  unchanged. The end of every other record in the tree is fixed where it
  stood: the file was excluded, or its root went away, or it went over to
  another tree.
- Where the disk keeps no such times (Windows, FAT, anything in whole
  seconds) each sighting stands for itself. The same bytes seen twice are
  two records, with no claim about the time between.

## Where it lives

`file_snapshots.dir`, a SQLite database of its own holding each distinct
content once, zstd-compressed. It is not in `mnemo.db`, for two reasons:
that file is under the home folder this is meant to restore, and it is
69 GB, which makes it slow to copy to safety.

On this machine the place is `/Volumes/Storage/mnemo/file-snapshots`: a
separate disk, which `rm -rf ~` does not reach. When that volume is away
mnemo writes to `~/.mnemo/file-snapshots`, `files.snapshots` in the doctor
warns, and mnemo moves back by itself within a minute of its return.
Restore reads both. mnemo never creates the parent of `dir`: on an
unmounted volume that would silently put the store on the home disk.

This guards against losing a home folder. It does not guard against a
program that deletes `/Volumes/Storage`, or losing both disks. The store
is small enough to add to the hourly off-site backup.

## Budget and retention

Defaults: 20 GB in all (`max_gb`), 30 days for a version that a later one
replaced (`keep_days`), 1 MB for one file (`max_file_mb`). A file's newest
version never expires by age, since it may be the last copy; it goes only
when space runs out, after every replaced version. The size counts the
write-ahead log, which is emptied after each prune. Scans stop while the
volume has less than 10 GB free, and the doctor says so at once.

Measured beside the live daemon on 26 December, a busy evening with about
25 trees active: 4 MB for the first look, then about 10 MB in 67
minutes, which is 210 MB for a day that is busy throughout, or 95 days
in 20 GB.
That is over the 100 MB a day 🎯T299 asked for. CPU was 4% of one core,
nearly all of it git.

## Restore

`mnemo replay-files` uses the snapshots by itself. They join the timeline
as full, exact evidence. Later recorded edits are applied on top, and
transcripts still cover what no scan saw.

| Verdict | Meaning |
|---|---|
| `complete` | The bytes, and nothing recorded could have changed them since. |
| `snapshot` | The exact bytes as of the time shown. Something ran later. |
| others | As before: see [transcript-file-replay.md](transcript-file-replay.md). |

After losing a home folder:

1. Restore the newest backup (Time Machine, or the hourly off-site one).
   It has everything, up to an hour or more old.
2. `mnemo replay-files --since <backup time> --until <loss>` with
   `--snapshots <dir>`, as the config is gone. This gives what changed
   after the backup. It works without `mnemo.db`; with it, edits made
   after the last scan are added.
3. Copy files from the quarantine folder by verdict. `replay-files` never
   writes into a live tree by itself.

## Privacy

- **Allowlist.** Nothing outside `roots` is read. A root that holds the
  home folder is refused, because that has keys, mail and browser profiles
  in it. That is judged on the disk, so a link or another spelling does not
  get round it.
- **Real paths only.** Each file is reached from its root one directory at
  a time, and a link at any step is refused, so the path the rules judged
  is the file that is read. A directory that becomes a link counts as
  deleted. Excluded directories, the store among them, are recognised by
  what they are on the disk as well as by name.
- **`.gitignore` holds.** In a repository the file list comes from git, so
  ignored files are never opened by a scan.
- **Credential files are refused** by name (`.env*`, `id_*`, `*.pem`,
  `.netrc`, cloud and CLI credential files), and by content for private
  keys. The record says a file was withheld and why, never what it held.
- The store is readable by its owner only (0600, in a 0700 folder), also
  when the folder and files were there before. A folder that holds other
  things keeps its mode. Nothing sends the store anywhere.

A token pasted into an ordinary source file is kept, as it already is in
the transcript and in git. Treat the store like `mnemo.db`.

## Does it work

**The 24 December set again.** Each work tree was rebuilt in a sandbox,
every commit made at its recorded second with its recorded bytes, and the
scanner run when the worker would have run after the recorded tool calls.
How long the bytes stayed on disk afterwards is not on record, so two runs
bracket it: in the worst case the very next call in that tree overwrites
the file, in the best it stays until its next commit.

| Exact files | Transcripts only | With snapshots, worst case | Best case |
|---|---|---|---|
| Nothing supplied (1,524) | 20 (1.3%) | 1,285 (84.3%) | 1,518 (99.6%) |
| Previous content supplied (1,342) | 12 (0.9%) | 1,123 (83.7%) | 1,341 (99.9%) |

No file was wrongly called `complete`. Six files are missed even in the
best case: their work tree was first named more than an hour after the
commit.

**Live.** The same worker followed real agent work for 67 minutes, on a
machine at a load average of 300 to 700. Of 451 files in 54 commits made
meanwhile, 444 were held exactly as committed. Five of the others were
over 1 MB. One is a Git LFS picture, where git holds a pointer and the
store holds the picture. The last was captured, then edited again within
the second the commit time is rounded to.

**A loss, end to end.** `TestRestoreAfterHomeIsDeleted` has a script write
files, deletes the home folder with mnemo's index in it, and gets every
file back to the byte. It runs in a sandbox that refuses writes outside
its own temporary folder.

To repeat the 24 December measurement, see `TestSimulatePastWork` (build
tag `simulate`) and `cmd/replay-eval --snapshots`. To watch live work
beside an installed daemon, `cmd/snapshot-watch`.

## Limits

- Bytes that exist for less than about 5 s between two scans are missed.
- A script that changes a work tree no call names is not seen.
- Files over the size limit are recorded as too large, not kept. A file
  that is appended to all day costs its full compressed size each time,
  which is why the limit is low. Storing files in chunks would fix both.
- Only macOS and Linux have a change time to rely on. On Windows a version
  is known to hold only at the moments it was read. Every recorded file is
  also read again on each scan there, and counts towards the size limit of
  one scan. In a tree whose recorded files are together over that limit,
  the ones changed longest ago can go on waiting.
- A directory moved away and back between two scans, with another in its
  place meanwhile, is not noticed.
- A program that writes through a memory map changes bytes before the
  change time shows it.

## Considered and not chosen

- **Snapshot only the paths a call names.** The earlier proposal. It misses
  what a script writes, which is most of what was lost.
- **Watching the file system.** It reports every build product, says
  nothing of what was missed while the daemon was down, and tens of
  thousands of watches are a cost mnemo has already had to cut
  ([fd-bounded-watching.md](fd-bounded-watching.md)).
- **Commits on hidden git refs.** They live in the repository's `.git`,
  which the same `rm` takes, and they make work for the user's own git.
- **More frequent Time Machine or off-site runs.** Worth having, and the
  first step of a restore. Hourly copies still lose an hour's work.
