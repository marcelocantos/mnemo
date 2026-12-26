// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/marcelocantos/mnemo/internal/filesnap"
	"github.com/marcelocantos/mnemo/internal/replay"
	"github.com/marcelocantos/mnemo/internal/store"
	_ "github.com/mattn/go-sqlite3"
)

func cmdReplayFiles(args []string) {
	fs := flag.NewFlagSet("replay-files", flag.ExitOnError)
	session := fs.String("session", "", "session id (exact or prefix-resolved via DB)")
	since := fs.String("since", "", "RFC3339 lower bound (inclusive)")
	until := fs.String("until", "", "RFC3339 upper bound (inclusive)")
	repo := fs.String("repo", "", "filter session_meta.repo")
	source := fs.String("source", "", "filter source: claude|codex|grok|cursor")
	out := fs.String("out", "", "quarantine output directory (default ~/.mnemo/replay/<run-id>)")
	dryRun := fs.Bool("dry-run", false, "plan ops without writing files")
	allowLive := fs.Bool("allow-live-tree", false, "allow writing inside a git work tree")
	seedFrom := fs.String("seed-from", "", "pre-image dir, git rev, or stash ref (tried first per path)")
	noSeed := fs.Bool("no-seed", false, "disable all forensics pre-image sources (Write/patch timeline only)")
	jsonOut := fs.Bool("json", false, "emit machine-readable report JSON")
	var paths multiFlag
	fs.Var(&paths, "path", "absolute file path to rebuild (repeatable; default: every file written in scope)")
	seedTime := fs.String("seed-time", "", "RFC3339 time the --seed-from tree is a copy of (e.g. the backup time)")
	var snapDirs multiFlag
	fs.Var(&snapDirs, "snapshots", "directory of a file snapshot store (repeatable; default: file_snapshots in the config)")
	legacy := fs.Bool("legacy", false, "use the op-timeline engine, which gives no per-file verdict")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `usage: mnemo replay-files [flags]

Rebuild files from what the transcripts record, into a quarantine tree,
and say for each file how far the result can be trusted:

  complete  a structured Claude Write create or your --seed-from copy
            establishes the file's bytes.
            Every subsequent change is confirmed through the time shown.
  complete-text
            as complete, with a text base from a Write update, whole-file
            Read or verified Edit pre-image. Encoding, a byte-order mark
            and line endings may differ from the original file.
  snapshot  the exact bytes mnemo read from the disk, as of the time
            shown (needs file_snapshots in the config). Something ran
            after that time and may have changed the file.
  partial   compare before use. The copy may contain proposed changes
            that never ran. Shell commands, including quoted heredocs,
            and unstructured results cannot certify file content.
  seed-only your --seed-from copy, with nothing recorded about the file
            after it. Not evidence it stayed the same: formatters,
            generators and tools change files without naming them.
  none      the transcripts mention the file but hold no full image.

Partial reads, Grok reads, other spellings of the path and other sessions
(with --session) can lower a verdict. They never raise one or add content.

Use an empty --out directory. Read <out>/manifest.tsv first.
Verdicts cover indexed activity only. Unresolved commands can lower
confidence for any path, even across sessions and worktrees. While other
sessions run commands, expect partial for most files and complete for few.

  --since / --until    time window (required unless --session)
  --session <id>       use images from one session, check concurrent activity
  --path <abs>         rebuild only this file (repeatable)
  --seed-from <dir>    a tree holding earlier copies at their absolute
                       paths: "/" for the live disk after a restore, or
                       the root of a mounted backup
  --seed-time <t>      when that tree was captured (required with
                       --seed-from); edits after it are replayed onto it
  --snapshots <dir>    a file snapshot store (repeatable). Name it when the
                       config was lost. Without an index, snapshots alone
                       are used.
  --out <dir>          quarantine root (default ~/.mnemo/replay/<run-id>)
  --dry-run            judge without writing files
  --json               print the report as JSON
  --allow-live-tree    allow an empty output directory inside a git work tree
  --legacy             op-timeline engine with git/stash/rewind seeding
                       and no verdicts. Supports --repo --source --no-seed

Examples:
  mnemo replay-files --since 2026-12-23T08:45:00Z --until 2026-12-24T08:12:00Z \
      --seed-from / --seed-time 2026-12-23T08:45:00Z
  mnemo replay-files --since 2026-12-01T00:00:00Z --path ~/.config/app/settings.json
  mnemo replay-files --since 2026-12-23T00:00:00Z --snapshots /Volumes/Other/mnemo/file-snapshots
`)
	}
	_ = fs.Parse(args)

	if (*legacy && (len(paths) > 0 || *seedTime != "" || len(snapDirs) > 0)) || (!*legacy && *noSeed) || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "replay-files: unexpected arguments or flags for the selected engine")
		os.Exit(2)
	}
	if *session == "" && *since == "" && *until == "" {
		fmt.Fprintln(os.Stderr, "replay-files: specify --session and/or --since/--until")
		os.Exit(2)
	}

	home, err := store.EffectiveHome()
	if err != nil {
		fmt.Fprintf(os.Stderr, "replay-files: home: %v\n", err)
		os.Exit(1)
	}
	dbPath := filepath.Join(home, ".mnemo", "mnemo.db")
	var snaps []*filesnap.DB
	if !*legacy {
		if snaps, err = openSnapshots(home, snapDirs); err != nil {
			fmt.Fprintf(os.Stderr, "replay-files: %v\n", err)
			os.Exit(1)
		}
	}
	var db *sql.DB
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) && len(snaps) > 0 && *session == "" {
		fmt.Fprintf(os.Stderr, "replay-files: there is no index at %s; using file snapshots alone\n", dbPath)
	} else if db, err = replay.OpenReadOnly(dbPath); err != nil {
		fmt.Fprintf(os.Stderr, "replay-files: open db: %v\n", err)
		os.Exit(1)
	} else {
		defer db.Close()
	}

	scope := replay.Scope{SessionID: *session, Repo: *repo, Source: *source}
	if *since != "" {
		t, err := time.Parse(time.RFC3339, *since)
		if err != nil {
			fmt.Fprintf(os.Stderr, "replay-files: --since: %v\n", err)
			os.Exit(2)
		}
		scope.Since = &t
	}
	if *until != "" {
		t, err := time.Parse(time.RFC3339, *until)
		if err != nil {
			fmt.Fprintf(os.Stderr, "replay-files: --until: %v\n", err)
			os.Exit(2)
		}
		scope.Until = &t
	}

	var rdb *replay.DB
	if db != nil {
		rdb = replay.NewDB(db)
	}
	if !*legacy {
		status := runJudgedReplay(rdb, judgedOpts{
			scope: scope, paths: paths, seedFrom: *seedFrom, seedTime: *seedTime,
			out: *out, home: home, dryRun: *dryRun, allowLive: *allowLive, jsonOut: *jsonOut, snaps: snaps,
		})
		for _, d := range snaps {
			d.Close()
		}
		if db != nil {
			if err := db.Close(); err != nil {
				fmt.Fprintln(os.Stderr, err)
				status = 1
			}
		}
		os.Exit(status)
	}
	ops, warns, err := rdb.CollectOps(scope)
	if err != nil {
		fmt.Fprintf(os.Stderr, "replay-files: collect: %v\n", err)
		os.Exit(1)
	}

	storeCfg, _ := store.LoadConfig()
	seedCfg := replay.SeedConfig{
		DisableAll:  *noSeed,
		SeedFrom:    *seedFrom,
		ClaudeHome:  replay.ClaudeHome(),
		ClaudeHomes: storeCfg.ResolvedClaudeHomes(home),
	}
	seeds, seedWarns := replay.ResolveSeeds(db, ops, seedCfg)
	warns = append(warns, seedWarns...)

	outDir := *out
	if outDir == "" {
		runID := time.Now().UTC().Format("20060102T150405Z")
		outDir = filepath.Join(home, ".mnemo", "replay", runID)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil && !*dryRun {
		fmt.Fprintf(os.Stderr, "replay-files: mkdir out: %v\n", err)
		os.Exit(1)
	}

	cfg := replay.DefaultConfig()
	cfg.DryRun = *dryRun
	cfg.AllowLiveTree = *allowLive
	eng := replay.NewEngine(cfg)
	report, err := eng.Run(outDir, ops, seeds...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "replay-files: %v\n", err)
		os.Exit(1)
	}
	report.RunID = filepath.Base(outDir)
	report.Warnings = append(report.Warnings, warns...)

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	} else {
		fmt.Printf("replay-files: quarantine=%s dry_run=%v seeds=%d\n",
			report.QuarantineRoot, report.DryRun, len(report.Seeds))
		fmt.Printf("  planned=%d applied=%d skipped=%d failed=%d files=%d\n",
			report.OpsPlanned, report.OpsApplied, report.OpsSkipped, report.OpsFailed, len(report.FilesWritten))
		bySrc := map[replay.SeedSource]int{}
		for _, s := range report.Seeds {
			bySrc[s.Source]++
			fmt.Printf("  seed %s %s (%d bytes) %s\n", s.Source, s.AbsPath, len(s.Body), s.Detail)
		}
		for _, w := range report.Warnings {
			fmt.Printf("  warn: %s\n", w)
		}
	}
	if report.OpsFailed > 0 {
		os.Exit(1)
	}
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

type judgedOpts struct {
	scope     replay.Scope
	paths     []string
	seedFrom  string
	seedTime  string
	out       string
	home      string
	dryRun    bool
	allowLive bool
	jsonOut   bool
	snaps     []*filesnap.DB
}

// openSnapshots opens the named stores, or those the config has. A named
// store must exist; a configured one may not have been written yet.
func openSnapshots(home string, dirs []string) ([]*filesnap.DB, error) {
	named := len(dirs) > 0
	if !named {
		cfg, err := store.LoadConfig()
		if err != nil {
			return nil, fmt.Errorf("config: %w (name the store with --snapshots)", err)
		}
		dir, fallback := cfg.FileSnapshots.EffectiveDirs(home)
		dirs = []string{dir}
		if fallback != "" {
			dirs = append(dirs, fallback)
		}
	}
	var out []*filesnap.DB
	for _, d := range dirs {
		db, err := filesnap.OpenRead(d)
		if errors.Is(err, os.ErrNotExist) && !named {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("file snapshots in %s: %w", d, err)
		}
		out = append(out, db)
	}
	return out, nil
}

// judgedFile is one row of the report.
type judgedFile struct {
	Verdict  replay.Verdict `json:"verdict"`
	Path     string         `json:"path"`
	Bytes    int            `json:"bytes"`
	Lines    int            `json:"lines"`
	AsOf     string         `json:"as_of"`
	Base     string         `json:"base,omitempty"`
	BaseTime string         `json:"base_time,omitempty"`
	Edits    int            `json:"edits_applied"`
	Checks   int            `json:"checks_passed"`
	Staged   string         `json:"staged,omitempty"`
	Reasons  []string       `json:"reasons,omitempty"`
	Notes    []string       `json:"notes,omitempty"`
}

func runJudgedReplay(rdb *replay.DB, o judgedOpts) int {
	fail := func(format string, args ...any) int {
		fmt.Fprintf(os.Stderr, "replay-files: "+format+"\n", args...)
		return 1
	}
	if o.scope.Repo != "" || o.scope.Source != "" {
		return fail("--repo and --source apply only with --legacy")
	}
	es := replay.EvidenceScope{Since: o.scope.Since, Until: o.scope.Until, SessionID: o.scope.SessionID, Snapshots: o.snaps}
	for _, p := range o.paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			return fail("--path %s: %v", p, err)
		}
		es.Paths = append(es.Paths, abs)
	}
	if es.Since != nil && es.Until != nil && es.Since.After(*es.Until) {
		return fail("--since is after --until")
	}
	if o.seedFrom == "" && o.seedTime != "" {
		return fail("--seed-time requires --seed-from")
	}
	var seedAt time.Time
	if o.seedFrom != "" {
		fi, err := os.Stat(o.seedFrom)
		if err != nil || !fi.IsDir() {
			return fail("--seed-from %s: not a directory (git revisions need --legacy)", o.seedFrom)
		}
		if o.seedTime == "" {
			return fail("--seed-from needs --seed-time: without knowing when the copy was taken, edits cannot be placed after it")
		}
		if seedAt, err = time.Parse(time.RFC3339, o.seedTime); err != nil {
			return fail("--seed-time: %v", err)
		}
		if es.Until != nil && seedAt.After(*es.Until) {
			return fail("--seed-time is after --until")
		}
		if es.Since != nil && seedAt.Before(*es.Since) {
			return fail("--seed-time precedes --since, leaving a gap")
		}
		if es.Since == nil && es.SessionID != "" {
			es.Since = &seedAt
		}
	}

	var byPath map[string][]replay.Evidence
	var err error
	if rdb != nil {
		byPath, err = rdb.CollectEvidence(es)
	} else {
		byPath, err = replay.SnapshotTimeline(es)
	}
	if err != nil {
		return fail("collect: %v", err)
	}
	if o.seedFrom != "" {
		root, err := os.OpenRoot(o.seedFrom)
		if err != nil {
			return fail("seed: %v", err)
		}
		defer root.Close()
		for p := range byPath {
			key := replayKey(p)
			info, err := root.Stat(key)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return fail("seed %s: %v", p, err)
			}
			if !info.Mode().IsRegular() {
				return fail("seed %s is not a regular file", p)
			}
			body, err := root.ReadFile(key)
			if err != nil {
				return fail("seed %s: %v", p, err)
			}
			byPath[p] = append(byPath[p], replay.SeedEvidence(p, body, seedAt, o.seedFrom+" as of "+o.seedTime))
		}
	}
	results := replay.RebuildAll(byPath)

	outDir := o.out
	if outDir == "" {
		outDir = filepath.Join(o.home, ".mnemo", "replay", time.Now().UTC().Format("20060102T150405Z"))
	}
	var root *os.Root
	if !o.dryRun {
		if err := os.MkdirAll(outDir, 0o700); err != nil {
			return fail("mkdir out: %v", err)
		}
		resolved, err := filepath.EvalSymlinks(outDir)
		if err != nil {
			return fail("out: %v", err)
		}
		resolved, err = filepath.Abs(resolved)
		if err != nil {
			return fail("out: %v", err)
		}
		if entries, err := os.ReadDir(resolved); err != nil || len(entries) != 0 {
			return fail("--out must be an empty directory: %s", outDir)
		}
		root, err = os.OpenRoot(resolved)
		if err != nil {
			return fail("out: %v", err)
		}
		defer root.Close()
		if inside, root := replay.IsInsideGitWorkTree(resolved); inside && !o.allowLive {
			return fail("%s is inside the git work tree %s; choose another --out", outDir, root)
		}
	}

	status := 0
	counts := map[replay.Verdict]int{}
	var files []judgedFile
	for _, r := range results {
		f := judgedFile{Verdict: r.Verdict, Path: r.Path, Bytes: len(r.Content), Base: r.Base,
			Edits: r.DeltasApplied, Checks: r.ChecksPassed, Reasons: r.Reasons, Notes: r.Notes}
		if len(r.Content) > 0 {
			f.Lines = strings.Count(string(r.Content), "\n")
			if r.Content[len(r.Content)-1] != '\n' {
				f.Lines++
			}
		}
		if !r.AsOf.IsZero() {
			f.AsOf = r.AsOf.UTC().Format(time.RFC3339Nano)
		}
		if !r.BaseTime.IsZero() {
			f.BaseTime = r.BaseTime.UTC().Format(time.RFC3339Nano)
		}
		if r.Content != nil && !o.dryRun {
			key := filepath.Join("files", replayKey(r.Path))
			err := root.MkdirAll(filepath.Dir(key), 0o700)
			if err == nil {
				err = stageNew(root, key, r.Content)
			}
			if err != nil {
				// Two recorded paths can collide here (letter case, or a file
				// later replaced by a directory). Keep the other files.
				status = fail("stage %s: %v", r.Path, err)
				f.Verdict = replay.VerdictPartial
				f.Reasons = append([]string{"content was rebuilt but could not be staged: " + err.Error()}, f.Reasons...)
			} else {
				f.Staged = filepath.Join(outDir, key)
			}
		}
		counts[f.Verdict]++
		files = append(files, f)
	}

	if !o.dryRun {
		var tsv strings.Builder
		cell := strings.NewReplacer("\t", "\\t", "\n", "\\n", "\r", "\\r", "\\", "\\\\")
		tsv.WriteString("verdict\tpath\tbytes\tlines\tas_of\tbase\tedits_applied\tchecks_passed\tfirst_reason\n")
		for _, f := range files {
			first := ""
			if len(f.Reasons) > 0 {
				first = fmt.Sprintf("%s (%d in all)", f.Reasons[0], len(f.Reasons))
			}
			fmt.Fprintf(&tsv, "%s\t%s\t%d\t%d\t%s\t%s\t%d\t%d\t%s\n", f.Verdict, cell.Replace(f.Path), f.Bytes, f.Lines,
				f.AsOf, cell.Replace(f.Base), f.Edits, f.Checks, cell.Replace(first))
		}
		if err := stageNew(root, "manifest.tsv", []byte(tsv.String())); err != nil {
			return fail("manifest: %v", err)
		}
		enc, _ := json.MarshalIndent(files, "", "  ")
		if err := stageNew(root, "report.json", enc); err != nil {
			return fail("report: %v", err)
		}
	}

	if o.jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(files); err != nil {
			return fail("report: %v", err)
		}
		return status
	}
	// Every verdict is named here, so the counts add up to the total.
	var tally []string
	for _, v := range replay.Verdicts {
		tally = append(tally, fmt.Sprintf("%d %s", counts[v], v))
	}
	fmt.Printf("replay-files: %d files: %s\n", len(files), strings.Join(tally, ", "))
	if o.dryRun {
		fmt.Println("  dry run: nothing written")
	} else {
		fmt.Printf("  staged under %s\n  read %s first\n", filepath.Join(outDir, "files"), filepath.Join(outDir, "manifest.tsv"))
	}
	for _, f := range files {
		fmt.Printf("  %-8s %s", f.Verdict, f.Path)
		if f.AsOf != "" {
			fmt.Printf("  (as of %s)", f.AsOf)
		}
		fmt.Println()
		for i, why := range f.Reasons {
			if i == 3 {
				fmt.Printf("             … %d more in report.json\n", len(f.Reasons)-3)
				break
			}
			fmt.Printf("             %s\n", why)
		}
	}
	if counts[replay.VerdictComplete] > 0 {
		fmt.Println("  complete files carry certified bytes.")
	}
	if counts[replay.VerdictCompleteText] > 0 {
		fmt.Println("  complete-text files are right line by line: check their encoding, byte-order mark and line endings.")
	}
	if counts[replay.VerdictSnapshot] > 0 {
		fmt.Println("  snapshot files are exact as of the time shown: check for work done after it.")
	}
	if counts[replay.VerdictSeedOnly] > 0 {
		fmt.Println("  seed-only files are your seed unchanged: nothing recorded says they stayed that way.")
	}
	if counts[replay.VerdictPartial] > 0 {
		fmt.Println("  partial files are not accounted for in full: compare them before use, never apply them blind.")
	}
	return status
}

func replayKey(path string) string {
	return strings.TrimLeft(strings.TrimPrefix(path, filepath.VolumeName(path)), string(filepath.Separator))
}

func stageNew(root *os.Root, key string, data []byte) error {
	f, err := root.OpenFile(key, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
