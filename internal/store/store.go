// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package store provides a searchable transcript index across all
// Claude Code sessions. It ingests JSONL files from ~/.claude/projects/
// and maintains a realtime FTS5 index in SQLite.
package store

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/marcelocantos/mnemo/internal/backgroundcmd"
	"github.com/marcelocantos/mnemo/internal/backup"
	"github.com/marcelocantos/mnemo/internal/boot"
	"github.com/marcelocantos/mnemo/internal/store/fswatch"
	"github.com/marcelocantos/sqldeep/go/sqldeep"
	"github.com/marcelocantos/sqlift/go/sqlift"
	_ "github.com/mattn/go-sqlite3"
)

//go:embed schema.sql
var schemaSQL string

// CompactorMarker prefixes the prompt of every claudia-spawned
// compaction run (🎯T72). It lands verbatim as the first user message
// in the spawned session's transcript, so ingest can flag the session
// (session_meta.compactor_internal = 1) and the candidate query excludes
// it. This is the precise recursion guard: unlike the old excludeCWD
// prefix check it never false-excludes a genuine dev session that
// happens to share the mnemo repo cwd — only sessions whose first
// message literally carries the marker are skipped.
const CompactorMarker = "[mnemo:compactor:v1]"

// SummariserDisallowedTools are the tools removed from every agent mnemo
// spawns to summarise ingested text.
//
// Such an agent is running UNTRUSTED INPUT through a live model. A
// transcript is data, but the model cannot tell data from instructions,
// so an imperative sentence inside it may be executed rather than
// described. A real incident: a summariser handed a transcript containing
// "research X and Y. go deep with fanout" obeyed it, opened with "I'll
// research X and Y, fanning out across multiple angles", and spawned
// ~33,000 subagents over two hours — ~4.3 billion tokens, many failing on
// blocked tools and retrying rather than aborting.
//
// Framing the text as data helps and is not sufficient: in that incident
// the summariser ignored its wrapper prompt entirely. Removing the tools
// is what makes the misfire harmless, because a summariser reads text and
// emits text and needs nothing else. claudia's own baseline already
// removes Agent and friends (BaseDisallowedTools); this removes the
// shell, filesystem and network on top.
var SummariserDisallowedTools = []string{
	"Bash", "Edit", "Write", "Read", "NotebookEdit",
	"Glob", "Grep", "WebFetch", "WebSearch",
}

// LegacyCompactorSignature is the leading text of pre-🎯T72 compaction
// prompts, which had no explicit marker (the summariser SystemPrompt
// began with this sentence). Detecting it lets ingest flag the large
// backlog of historical compactor sessions so they are not swept into
// the candidate set the instant the excludeCWD prefix check is removed.
const LegacyCompactorSignature = "You are a session compactor."

// IsCompactorMarker reports whether a message's text marks it as the
// opening prompt of a mnemo compaction run — either the current marker
// or the legacy signature. Used at ingest to set compactor_internal.
func IsCompactorMarker(text string) bool {
	return strings.HasPrefix(text, CompactorMarker) ||
		strings.HasPrefix(text, LegacyCompactorSignature)
}

// Store is a searchable index of Claude Code transcripts.
type Store struct {
	credentialCheck func() error
	imgQ            imageQueue // session-image scans, bounded (image_queue.go)

	writeDB    *sql.DB // SetMaxOpenConns(1) — Go-pool serialises writers
	readDB     *sql.DB // default pool — many concurrent readers
	dbPath     string
	projectDir string

	// insertShapeModern caches whether the schema carries every column
	// the modern insert statements bind (🎯T170 + usage/length columns).
	// See modernInsertShape.
	insertShapeOnce   sync.Once
	insertShapeModern bool

	// codec packs large text columns for storage (🎯T151); backfill
	// tracks the historical-row GC. Both have their own locking. bgCtx
	// is cancelled by Close so background codec work (auto-train) stops
	// before the handles go away.
	codec    *textCodec
	backfill backfillState
	// A failed scan or committed preview without an output needs a repair pass.
	toolOutputRepairNeeded atomic.Bool
	// stemMu guards stemRunning. stemSnapMu guards the snapshot /health
	// reads; the worker publishes it, the check does no SQL (🎯T197).
	stemMu      sync.Mutex
	stemRunning bool
	stemSnapMu  sync.Mutex
	stemSnap    StemSnapshot
	// callerCache maps a tool-use id to the transcript session resolved
	// for it (🎯T195). Positive hits only; a miss stays uncached so a
	// later ingest or a newly appended JSONL line can still match.
	callerCacheMu sync.Mutex
	callerCache   map[string]string
	bgCtx         context.Context
	bgCancel      context.CancelFunc
	// startup is the capability graph and background-work supervisor
	// (🎯T154). Every background goroutine this package starts goes
	// through it, so AwaitStartup is a complete answer to "is the store
	// quiescent?" and Close can cancel and drain in one place.
	startup *startupGraph

	mu      sync.Mutex
	offsets map[string]int64 // file path → last read offset
	// pollOffsets is the transcript subset of offsets, reused across
	// safetyPoll ticks so a tick does not allocate a map the size of
	// the corpus (🎯T296). Written under mu. The poll reads it only
	// after mu is released, and only until the next tick.
	pollOffsets map[string]int64
	// gens is the identity the offset was taken from (prefix hash and,
	// while this process is up, inode). Guarded by mu.
	gens map[string]ingestGen
	// Paths that failed ingest and must be retried even if they have
	// no cursor or their size has not grown. Guarded by mu.
	pendingIngestRetries map[string]struct{}

	// watchTel is live 🎯T142 tree-watch telemetry (backend, FDs, poll).
	// Own mutex; not guarded by mu.
	watchTel watchTelemetryState
	// lastFDSample is the UnixNano of the last FD probe, rate-limiting a
	// measurement that is a subprocess in the worst case. Atomic so the
	// probe can run without watchTel.mu (🎯T153).
	lastFDSample atomic.Int64

	// queryTimeoutOverride, when > 0, replaces DefaultQueryTimeout for
	// Store.Query (tests inject a short budget). Zero means default (🎯T74).
	queryTimeoutOverride time.Duration

	// reconTracker records per-stream pass completion for doctor overdue
	// checks (🎯T145). Own mutex.
	reconTracker reconcilerTracker

	// vaultPath is the configured vault root, mirrored from
	// registry/config (🎯T68.6) so the vault divergence gatherer and
	// the vault GC can find it without re-reading config. "" when the
	// user has not configured a vault. Guarded by mu.
	vaultPath string

	// backupDir is where snapshots go: the configured `backup.dir`,
	// mirrored from registry/config by SetBackupDir so every backup path
	// (worker, backup_now, backup_status, /health) reads one value. ""
	// means the default directory beside the database. Guarded by mu.
	backupDir string
	// backupStagingDir is where snapshots wait while backupDir does not
	// answer (🎯T201); "" disables staging. Guarded by mu.
	backupStagingDir string

	rootsMu sync.RWMutex // protects in-memory state: workspaceRoots, extraProjectDirs, synthesisRoots

	// workspaceRoots is the set of filesystem roots under which repo-level
	// streams discover repos. Mutated only via SetWorkspaceRoots, read
	// under rootsMu.RLock by the repoRoots walker.
	workspaceRoots []string

	// extraProjectDirs are additional Claude Code project directories
	// to ingest beyond projectDir. Used for cross-platform transcript
	// ingest (🎯T15) — e.g. a Windows VM's Claude projects exposed via
	// SMB mount. Mutated only via SetExtraProjectDirs.
	extraProjectDirs []string

	// claudeHomes are the configured Claude Code home directories
	// (default ~/.claude plus any additional homes from Config.ClaudeHomes
	// such as ~/.claude_canticode). Each home contributes projects, skills,
	// global CLAUDE.md, file-history, and per-project memory, and stamps
	// claude_home / account_email on sessions. Mutated only via SetClaudeHomes.
	claudeHomes []string

	// claudeEmailCache caches account emails parsed from each Claude home's
	// .claude.json keyed by profile path, mtime, and size. Guarded by rootsMu.
	claudeEmailCache map[string]cachedClaudeEmail

	// synthesisRoots are filesystem roots walked by IngestSynthesis to
	// index taxonomy-tagged synthesis docs (🎯T34). Unlike
	// workspaceRoots, entries here do not require a .git marker — suits
	// non-repo planning spaces. Mutated only via SetSynthesisRoots.
	synthesisRoots []string

	// codexRoots are the candidate Codex rollout roots (~/.codex/sessions,
	// ~/.codex/archived_sessions) ingested alongside the Claude project
	// dirs (🎯T99). Configured at construction (registry.ForUser) rather
	// than discovered globally, so New-based tests stay hermetic and
	// don't pull in the developer's real ~/.codex. Mutated only via
	// SetCodexRoots; existence is checked lazily in codexDirs.
	codexRoots []string

	// grokRoots are the candidate Grok session roots (~/.grok/sessions)
	// ingested alongside Claude/Codex (🎯T110). Only updates.jsonl under
	// these roots is indexed. Mutated only via SetGrokRoots; existence
	// is checked lazily in grokDirs.
	grokRoots []string

	// cursorRoots are the candidate Cursor project roots (~/.cursor/projects)
	// ingested alongside Claude/Codex/Grok (🎯T149). Only
	// agent-transcripts/<id>/<id>.jsonl under these roots is indexed.
	// Mutated only via SetCursorRoots; existence is checked lazily in
	// cursorDirs.
	cursorRoots []string
	// cursorChatRoots are Agent CLI chat roots (~/.cursor/chats) for
	// store.db fidelity (🎯T149.1). Set via SetCursorChatRoots.
	cursorChatRoots []string

	// ompRoots are Oh My Pi session roots (~/.omp/agent/sessions, plus
	// profile trees). Only sessions/<encoded>/<timestamp>_<uuid>.jsonl
	// under these roots is indexed. Mutated only via SetOmpRoots;
	// existence is checked lazily in ompDirs.
	ompRoots []string

	// liveness cache
	liveMu        sync.Mutex
	liveCache     map[string]int // sessionID → PID
	liveCacheTime time.Time
	// Transcript cwd facts retained even when a file is intentionally not
	// indexed, so diagnostics do not count that file as owed. Guarded by mu.
	transcriptCwds map[string]string

	// notCheckout memoises repo roots the commits stream has established
	// are not git checkouts, so it stops re-shelling `git` at them every
	// pass (🎯T124). The gh streams got this via 🎯T116/🎯T117 identity
	// resolution plus 🎯T91 backoff; the local stream got the session
	// scoping but not the "stop asking" half.
	//
	// Deliberately in-memory rather than persisted: a directory CAN
	// become a checkout later (`git init`), and process lifetime is a
	// reasonable re-check interval for something this cheap. Persisting
	// it would make a one-off observation permanent.
	notCheckoutMu sync.Mutex
	notCheckout   map[string]bool

	// imageSem caps the total number of image-sidecar goroutines
	// (OCR + description + embedding, across all images) running at
	// once. Sized at runtime.NumCPU(). A burst of images fans out
	// goroutines freely; the semaphore absorbs them without overrunning
	// the machine with concurrent claude-p / Python subprocesses.
	imageSem chan struct{}

	// exclusions are directory subtrees that ingest walkers must skip
	// — currently used to keep the configured vault_path out of the
	// docs / synthesis / workspace walkers, which would otherwise
	// re-ingest mnemo's own generated output and grow the index
	// without bound on every Sync cycle. Populated via
	// RegisterExcludedPath, queried via IsExcluded.
	exclusions *exclusionRegistry

	// lastWriteAt is the unix-nano timestamp of the most recent ingest
	// or backfill that committed rows. Updated by NoteActivity; read
	// by the backup worker via LastWriteAt() to detect a quiescent
	// window before taking a snapshot. Tracked in-memory only — a
	// daemon restart resets it to startup time, which is conservative
	// (worker will wait the full quiescence period before its first
	// backup attempt). Atomic so reads and writes don't need rootsMu.
	lastWriteAt atomic.Int64

	// schemaMu is held for the DDL apply itself, not for the
	// pre-migration backup. newWriterState takes it before BEGIN so an
	// ingest transaction cannot start across CREATE INDEX. The backup
	// stays outside the lock: that window is when the store is supposed
	// to keep serving on the old schema.
	schemaMu sync.Mutex

	// upgradeDone is closed when any deferred schema upgrade (pre-
	// migration backup + sqlift.Apply) has finished, or immediately when
	// no upgrade was pending. Close waits on it so we do not tear down
	// DB handles mid-VACUUM / mid-Apply. 🎯T114.1
	upgradeDone <-chan struct{}

	// lastWALSize is the -wal size at the previous db.wal diagnostic, so
	// the check can report growth rather than raw size. Atomic: read from
	// the diagnostic scheduler, not under any lock.
	lastWALSize atomic.Int64

	// Checkpoint progress (🎯T172). walCkptAttemptUnix is when a
	// checkpoint was last ATTEMPTED; walCkptStuckSinceUnix is when
	// checkpoints last STOPPED copying frames — set by the first attempt
	// that advances nothing, and cleared by any attempt that does.
	//
	// Storing "stuck since" rather than "last advanced" is what lets the
	// diagnostic judge a daemon that has never advanced a checkpoint at
	// all: with only a last-advance clock, a zero value is
	// indistinguishable from a fresh boot and the fault is invisible.
	walCkptAttemptUnix    atomic.Int64
	walCkptStuckSinceUnix atomic.Int64

	// hoursT3AfterBatch is an optional test hook invoked after each
	// intermediate T3 hours batch commits, before the next batch runs
	// (🎯T279). Nil in production.
	hoursT3AfterBatch func(cursor int64)

	// sourceStateStat overrides os.Stat in ReconcileSourceStateContext
	// (tests only; nil uses os.Stat).
	sourceStateStat func(string) (os.FileInfo, error)
}

// ReconcilerTracker returns the store's stream-pass tracker for the
// registry worker and doctor (🎯T145).
func (s *Store) ReconcilerTracker() *reconcilerTracker {
	return &s.reconTracker
}

// NoteActivity records that a write happened just now. The backup worker
// reads this via LastWriteAt to detect a quiescent window before snapshotting.
// Call from any ingest / backfill path that commits rows. Cheap (atomic
// store of an int64).
func (s *Store) NoteActivity() {
	s.lastWriteAt.Store(time.Now().UnixNano())
}

// LastWriteAt returns the wall-clock time of the most recent NoteActivity
// call, or the zero Time if nothing has been recorded since startup.
func (s *Store) LastWriteAt() time.Time {
	ns := s.lastWriteAt.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// DBPath returns the filesystem path of the underlying SQLite database.
// Used by the backup worker to point sqlift / VACUUM INTO at the right
// file without re-deriving the path.
func (s *Store) DBPath() string {
	return s.dbPath
}

// SetBackupDir records the resolved `backup.dir` for this store. The
// registry calls it once, before starting the backup worker, with the
// same value it hands the worker.
func (s *Store) SetBackupDir(dir string) {
	s.mu.Lock()
	s.backupDir = dir
	s.mu.Unlock()
}

// SetBackupStagingDir records where snapshots wait while BackupDir does
// not answer (🎯T201). Empty disables staging.
func (s *Store) SetBackupStagingDir(dir string) {
	s.mu.Lock()
	s.backupStagingDir = dir
	s.mu.Unlock()
}

// BackupStagingDir is where snapshots wait while BackupDir does not
// answer; "" when staging is off (BackupDir is the default directory).
func (s *Store) BackupStagingDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.backupStagingDir
}

// BackupDir is the directory snapshots are written to and listed from:
// the configured `backup.dir`, or the default directory beside the
// database. backup_now, backup_status and the backup health checks used
// to hardcode the default, so with a custom directory they reported on,
// and wrote to, a folder the nightly worker no longer used (🎯T199).
//
// The record of the last attempt is not here when the directory is
// custom: it stays in backup.DefaultDir(DBPath()).
func (s *Store) BackupDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.backupDir != "" {
		return s.backupDir
	}
	return backup.DefaultDir(s.dbPath)
}

// SetWorkspaceRoots configures the filesystem roots under which repo-
// level ingest streams discover repositories. Call this once after
// Store.New and before any Ingest* call. Tests inject a temp directory;
// production loads from ~/.mnemo/config.json.
func (s *Store) SetWorkspaceRoots(roots []string) {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	// Copy to detach from caller slice.
	if len(roots) == 0 {
		s.workspaceRoots = nil
		return
	}
	s.workspaceRoots = append(s.workspaceRoots[:0:0], roots...)
}

// SetExtraProjectDirs configures additional Claude Code project
// directories beyond the primary projectDir. These are walked at
// IngestAll and Watch time alongside the primary dir. Missing or
// unavailable extras (e.g. an unmounted SMB share) are skipped with
// a warn rather than failing. Call once after Store.New.
func (s *Store) SetExtraProjectDirs(dirs []string) {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	if len(dirs) == 0 {
		s.extraProjectDirs = nil
		return
	}
	s.extraProjectDirs = append(s.extraProjectDirs[:0:0], dirs...)
}

// SetCodexRoots configures the Codex rollout roots ingested alongside
// the Claude project dirs (🎯T99). Pass the candidate directories
// (CodexRootsFor); existence is checked lazily by codexDirs so roots
// created after startup (Codex installed later) are still picked up.
// Call once after Store.New.
func (s *Store) SetCodexRoots(roots []string) {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	if len(roots) == 0 {
		s.codexRoots = nil
		return
	}
	s.codexRoots = append(s.codexRoots[:0:0], roots...)
}

// codexDirs returns the configured Codex rollout roots that currently
// exist on disk. Empty when Codex roots weren't configured (e.g. New-
// based tests) or ~/.codex isn't present, making the feature a no-op.
func (s *Store) codexDirs() []string {
	s.rootsMu.RLock()
	roots := append([]string(nil), s.codexRoots...)
	s.rootsMu.RUnlock()
	var out []string
	for _, d := range roots {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

// SetGrokRoots configures the Grok session roots ingested alongside
// the Claude project dirs (🎯T110). Pass the candidate directories
// (GrokRootsFor); existence is checked lazily by grokDirs so roots
// created after startup are still picked up. Call once after Store.New.
func (s *Store) SetGrokRoots(roots []string) {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	if len(roots) == 0 {
		s.grokRoots = nil
		return
	}
	s.grokRoots = append(s.grokRoots[:0:0], roots...)
}

// grokDirs returns the configured Grok session roots that currently
// exist on disk. Empty when not configured or ~/.grok isn't present.
func (s *Store) grokDirs() []string {
	s.rootsMu.RLock()
	roots := append([]string(nil), s.grokRoots...)
	s.rootsMu.RUnlock()
	var out []string
	for _, d := range roots {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

// SetCursorRoots configures the Cursor project roots ingested alongside
// the Claude/Codex/Grok dirs (🎯T149). Pass the candidate directories
// (CursorRootsFor); existence is checked lazily by cursorDirs so roots
// created after startup are still picked up. Call once after Store.New.
func (s *Store) SetCursorRoots(roots []string) {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	if len(roots) == 0 {
		s.cursorRoots = nil
		return
	}
	s.cursorRoots = append(s.cursorRoots[:0:0], roots...)
}

// SetCursorChatRoots configures the Cursor Agent CLI chat roots whose
// store.db files supply tool_result / cwd / title / model fidelity
// (🎯T149.1). Pass CursorChatRootsFor; existence is checked lazily.
func (s *Store) SetCursorChatRoots(roots []string) {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	if len(roots) == 0 {
		s.cursorChatRoots = nil
		return
	}
	s.cursorChatRoots = append(s.cursorChatRoots[:0:0], roots...)
}

// cursorDirs returns the configured Cursor project roots that currently
// exist on disk. Empty when not configured or ~/.cursor isn't present.
func (s *Store) cursorDirs() []string {
	s.rootsMu.RLock()
	roots := append([]string(nil), s.cursorRoots...)
	s.rootsMu.RUnlock()
	var out []string
	for _, d := range roots {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

// cursorChatDirs returns configured Cursor chat roots that exist on disk.
func (s *Store) cursorChatDirs() []string {
	s.rootsMu.RLock()
	roots := append([]string(nil), s.cursorChatRoots...)
	s.rootsMu.RUnlock()
	var out []string
	for _, d := range roots {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

// SetOmpRoots configures the Oh My Pi session roots ingested alongside
// the other agent dirs. Pass the candidate directories (OmpRootsFor);
// existence is checked lazily by ompDirs so a later install is still
// picked up. Call once after Store.New.
func (s *Store) SetOmpRoots(roots []string) {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	if len(roots) == 0 {
		s.ompRoots = nil
		return
	}
	s.ompRoots = append(s.ompRoots[:0:0], roots...)
}

// ompDirs returns the configured Oh My Pi session roots that currently
// exist on disk. Empty when not configured or ~/.omp isn't present.
func (s *Store) ompDirs() []string {
	s.rootsMu.RLock()
	roots := append([]string(nil), s.ompRoots...)
	s.rootsMu.RUnlock()
	var out []string
	for _, d := range roots {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

// SetSynthesisRoots configures the filesystem roots walked by
// IngestSynthesis to index taxonomy-tagged synthesis docs (🎯T34).
// Unlike SetWorkspaceRoots, these roots are walked without a .git
// requirement, so they may point at non-repo planning spaces such as
// ~/think. Call once after Store.New.
func (s *Store) SetSynthesisRoots(roots []string) {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	if len(roots) == 0 {
		s.synthesisRoots = nil
		return
	}
	s.synthesisRoots = append(s.synthesisRoots[:0:0], roots...)
}

// transcriptRoots is every directory whose transcript files are keyed
// in ingest_state. Cursor spellings are resolved against this list.
func (s *Store) transcriptRoots() []string {
	roots := s.projectDirs()
	roots = append(roots, s.codexDirs()...)
	roots = append(roots, s.grokDirs()...)
	roots = append(roots, s.cursorDirs()...)
	roots = append(roots, s.cursorChatDirs()...)
	roots = append(roots, s.ompDirs()...)
	return roots
}

// projectDirs returns the full list of project directories to scan:
// every local Claude home's projects/ directory (starting with the primary
// projectDir) followed by any extras configured via SetExtraProjectDirs.
// The returned slice is a defensive copy, deduplicated in order.
func (s *Store) projectDirs() []string {
	claudeDirs := s.claudeProjectDirs()
	s.rootsMu.RLock()
	extras := append([]string(nil), s.extraProjectDirs...)
	s.rootsMu.RUnlock()

	dirs := make([]string, 0, len(claudeDirs)+len(extras))
	seen := make(map[string]bool, len(claudeDirs)+len(extras))
	for _, d := range claudeDirs {
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		dirs = append(dirs, d)
	}
	for _, d := range extras {
		if d == "" {
			continue
		}
		c := filepath.Clean(d)
		if seen[c] {
			continue
		}
		seen[c] = true
		dirs = append(dirs, c)
	}
	return dirs
}

// rootSpelling pairs a transcript root's configured spelling with the
// path it resolves to through symlinks.
type rootSpelling struct{ resolved, configured string }

// transcriptRootSpellings returns, for each root whose configured
// spelling differs from its resolved one, the pair, longest resolved path
// first so a nested root wins over its parent.
func transcriptRootSpellings(roots []string) []rootSpelling {
	var out []rootSpelling
	for _, r := range roots {
		resolved, err := filepath.EvalSymlinks(r)
		if err != nil || resolved == r {
			continue
		}
		out = append(out, rootSpelling{resolved: resolved, configured: r})
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i].resolved) > len(out[j].resolved) })
	return out
}

// respellUnderRoot rewrites a resolved path under one of the roots in
// spellings to that root's configured spelling. Other paths are returned
// unchanged.
func respellUnderRoot(path string, spellings []rootSpelling) string {
	for _, sp := range spellings {
		if path == sp.resolved {
			return sp.configured
		}
		if strings.HasPrefix(path, sp.resolved+string(filepath.Separator)) {
			return sp.configured + path[len(sp.resolved):]
		}
	}
	return path
}

// watchPathKey returns the watcher's event-path canonicaliser for the
// given transcript roots: symlinks resolved, then a resolved root
// replaced by its configured spelling.
func watchPathKey(transcriptRoots []string) func(string) string {
	spellings := transcriptRootSpellings(transcriptRoots)
	return func(name string) string {
		if resolved, err := filepath.EvalSymlinks(name); err == nil {
			name = resolved
		}
		return respellUnderRoot(name, spellings)
	}
}

// rescanTranscripts walks the part of each transcript root that dir
// covers — dir itself when it lies inside a root, the whole root when dir
// is above it — and nominates every transcript the watcher would accept
// whose size differs from its cursor, or that has none. It returns the
// number nominated. The watcher calls it when FSEvents reports dropped
// events under dir (MustScanSubDirs): without it, a transcript created
// during the overflow waited for the next start, because the safety poll
// probes only paths that already have a cursor (ingest-invariants-
// 2026-11-22 D12). Paths are reported in the roots' configured spelling.
func (s *Store) rescanTranscripts(dir string, transcriptRoots []string, nominate func(path string)) int {
	under := func(p, root string) bool {
		return p == root || strings.HasPrefix(p, root+string(filepath.Separator))
	}
	n := 0
	seen := map[string]bool{}
	for _, root := range transcriptRoots {
		var walkDir string
		switch {
		case under(dir, root):
			walkDir = dir
		case under(root, dir):
			walkDir = root
		default:
			continue
		}
		if seen[walkDir] {
			continue
		}
		seen[walkDir] = true
		_ = walkTranscriptRoot(walkDir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !fswatch.Interest(path, fswatch.ModeTranscript) {
				return nil
			}
			if !strings.HasSuffix(path, ".jsonl") && !isCursorStore(path) {
				return nil
			}
			if isCursorStore(path) {
				if s.cursorStoreCaughtUp(path, info.Size()) {
					return nil
				}
			} else {
				s.mu.Lock()
				off, known := s.offsets[path]
				s.mu.Unlock()
				if known && off == info.Size() {
					return nil
				}
			}
			nominate(path)
			n++
			return nil
		})
	}
	return n
}

// adoptSiblingCursors copies a resolved-spelling cursor onto the
// configured spelling when the resolved one is further along and its
// prefix still matches the file, then forgets the resolved key in
// memory. The row stays in ingest_state: the next start adopts it
// again. An empty prefix is not adopted, because the bytes it covered
// cannot be checked. Roots with no symlink spelling return before any
// path is examined.
func (s *Store) adoptSiblingCursors(roots []string) {
	spellings := transcriptRootSpellings(roots)
	if len(spellings) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var drop []string
	for path, off := range s.offsets {
		configured := respellUnderRoot(path, spellings)
		if configured == path {
			continue
		}
		gen := s.gens[path]
		if !cursorMatchesFile(configured, off, gen.prefix) {
			continue
		}
		if cur, ok := s.offsets[configured]; !ok || off > cur {
			s.offsets[configured] = off
			s.gens[configured] = gen
		}
		drop = append(drop, path)
	}
	for _, path := range drop {
		delete(s.offsets, path)
		delete(s.gens, path)
	}
}

// cursorMatchesFile reports whether path is at least off bytes long and
// the hash of its prefix equals prefix. An empty prefix does not match.
func cursorMatchesFile(path string, off int64, prefix string) bool {
	if prefix == "" || off < 0 {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() < off {
		return false
	}
	n := prefixLen(off)
	if n == 0 {
		return false
	}
	b, err := prefixSample(path, n)
	if err != nil {
		return false
	}
	return prefixHash(b) == prefix
}

// walkTranscriptRoot walks a configured transcript root and reports every
// path under the root's configured spelling, the key ingest cursors use.
//
// filepath.Walk lstats its root and does not descend into a symlink, so a
// root that is itself a symlink was never walked at startup; it now walks
// the resolved directory. The configured spelling is kept as the key,
// rather than the resolved one, so cursors already stored under it stay
// valid, and the watcher maps its resolved event paths back to it
// (ingest-invariants-2026-11-22 D3).
func walkTranscriptRoot(dir string, fn filepath.WalkFunc) error {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil || resolved == dir {
		return filepath.Walk(dir, fn)
	}
	sp := []rootSpelling{{resolved: resolved, configured: dir}}
	return filepath.Walk(resolved, func(path string, info os.FileInfo, err error) error {
		return fn(respellUnderRoot(path, sp), info, err)
	})
}

// ContextMessage is a message surrounding a search hit.
type ContextMessage struct {
	ID        int    `json:"id"`
	Role      string `json:"role"`
	Text      string `json:"text"`
	Timestamp string `json:"timestamp"`
}

// SearchResult is a single search hit with optional surrounding context.
type SearchResult struct {
	MessageID int     `json:"message_id"`
	SessionID string  `json:"session_id"`
	Project   string  `json:"project"`
	Role      string  `json:"role"`
	Text      string  `json:"text"`
	Timestamp string  `json:"timestamp"`
	Rank      float64 `json:"rank"`
	// UseFairScore is set while a corpus is mid-migration and Rank is a
	// BM25 value from one of two indexes. FairScore is the per-side
	// calibrated quantile those ranks were merged on. Finished stores
	// leave both zero and keep ranking by Rank.
	UseFairScore bool              `json:"-"`
	FairScore    float64           `json:"-"`
	Before       []ContextMessage  `json:"before,omitempty"`
	After        []ContextMessage  `json:"after,omitempty"`
	Segment      *SegmentExpandHit `json:"segment,omitempty"` // 🎯T64.10 expand=
}

// SessionInfo is a summary of a transcript session.
type SessionInfo struct {
	SessionID       string `json:"session_id"`
	Project         string `json:"project"`
	SessionType     string `json:"session_type"`
	Repo            string `json:"repo,omitempty"`
	GitBranch       string `json:"git_branch,omitempty"`
	WorkType        string `json:"work_type,omitempty"`
	Topic           string `json:"topic,omitempty"`
	ClaudeHome      string `json:"claude_home,omitempty"`
	AccountEmail    string `json:"account_email,omitempty"`
	TotalMsgs       int    `json:"total_msgs"`
	SubstantiveMsgs int    `json:"substantive_msgs"`
	FirstMsg        string `json:"first_msg"`
	LastMsg         string `json:"last_msg"`
}

// RepoInfo holds summary information about a repository.
type RepoInfo struct {
	Repo         string `json:"repo"`
	Path         string `json:"path"`
	Sessions     int    `json:"sessions"`
	LastActivity string `json:"last_activity"`
	// Summary is the first non-blank, non-heading sentence of the
	// repo's root CLAUDE.md, capped at ~120 chars. Empty when the
	// repo has no indexed CLAUDE.md. Auto-refreshes on next ingest
	// when the file changes.
	Summary string `json:"summary,omitempty"`
	// LastCommit is the timestamp of the most recent commit on any
	// branch indexed for this repo, in the same format as
	// LastActivity (UTC, second-precision). Empty when git history
	// hasn't been indexed for this repo.
	LastCommit string `json:"last_commit,omitempty"`
	// SummaryVerdict is the latest LLM-review verdict for this
	// repo's CLAUDE.md summary (🎯T41). One of "current", "stale",
	// "rewritten", or empty when no review has run. Populated by
	// the reviewer worker when its cheap-signal trigger fires.
	SummaryVerdict string `json:"summary_verdict,omitempty"`
	// SummaryReviewedAt is the timestamp of SummaryVerdict.
	SummaryReviewedAt string `json:"summary_reviewed_at,omitempty"`
}

// RecentActivityInfo summarises recent session activity for a single repo.
type RecentActivityInfo struct {
	Repo         string   `json:"repo"`
	Path         string   `json:"path"`
	Sessions     int      `json:"sessions"`
	Messages     int      `json:"messages"`
	LastActivity string   `json:"last_activity"`
	WorkTypes    []string `json:"work_types,omitempty"`
	Topics       []string `json:"topics,omitempty"`
}

// StatusResult is the top-level response from Status.
type StatusResult struct {
	Days int `json:"days"`
	// Diagnostics is the transcript-ingest freshness/lag block (🎯T75):
	// now_utc, freshness lag, per-stream divergence, per-source coverage,
	// and (when a repo filter is supplied) a repo-specific section.
	// Additive — existing consumers can ignore it.
	Diagnostics *IngestDiagnostics `json:"diagnostics,omitempty"`
	Repos       []RepoStatus       `json:"repos"`
	Streams     []BackfillStatus   `json:"streams,omitempty"`
}

// RepoStatus summarises recent activity for a single repo.
type RepoStatus struct {
	Repo         string          `json:"repo"`
	Path         string          `json:"path"`
	LastActivity string          `json:"last_activity"`
	Sessions     []SessionStatus `json:"sessions"`
}

// SessionStatus summarises a single session with conversation excerpts.
type SessionStatus struct {
	SessionID string           `json:"session_id"`
	LastMsg   string           `json:"last_msg"`
	Messages  int              `json:"messages"`
	WorkType  string           `json:"work_type,omitempty"`
	Topic     string           `json:"topic,omitempty"`
	Excerpts  []MessageExcerpt `json:"excerpts"`
}

// MessageExcerpt is a possibly-truncated message with its database ID for drill-down.
type MessageExcerpt struct {
	ID        int    `json:"id"`
	Role      string `json:"role"`
	Text      string `json:"text"`
	Timestamp string `json:"timestamp"`
	Truncated bool   `json:"truncated,omitempty"`
}

// TypeStats holds per-session-type statistics.
type TypeStats struct {
	SessionType     string `json:"session_type"`
	Sessions        int    `json:"sessions"`
	TotalMsgs       int    `json:"total_msgs"`
	SubstantiveMsgs int    `json:"substantive_msgs"`
	NoiseMsgs       int    `json:"noise_msgs"`
}

// StatsResult holds full memory statistics.
type StatsResult struct {
	TotalSessions int              `json:"total_sessions"`
	TotalMessages int              `json:"total_messages"`
	ByType        []TypeStats      `json:"by_type"`
	Streams       []BackfillStatus `json:"streams,omitempty"`
	// Watch is live tree-watch telemetry (🎯T142).
	Watch *WatchTelemetry `json:"watch,omitempty"`
}

// UsageRow holds aggregated token usage for a single group (date, model, repo, session, or block).
type UsageRow struct {
	Period              string  `json:"period"`
	Model               string  `json:"model,omitempty"`
	Repo                string  `json:"repo,omitempty"`
	SessionID           string  `json:"session_id,omitempty"`
	InputTokens         int64   `json:"input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	Messages            int     `json:"messages"`
	CostUSD             float64 `json:"cost_usd"`
	// Source indicates how cost was determined: "estimated" (from token
	// counts), "reconciled" (from Anthropic Admin API), or "mixed" (both
	// within this aggregation window).
	Source string `json:"source"`
}

// HourlyRate shows token and cost velocity over the queried period.
type HourlyRate struct {
	ActiveHours     float64 `json:"active_hours"`
	InputPerHour    float64 `json:"input_per_hour"`
	OutputPerHour   float64 `json:"output_per_hour"`
	CostPerHour     float64 `json:"cost_per_hour"`
	MessagesPerHour float64 `json:"messages_per_hour"`
}

// WhatsupTranscript holds metadata about a candidate transcript file for a live session.
type WhatsupTranscript struct {
	Path  string    `json:"path"`
	MTime time.Time `json:"mtime"`
	Size  int64     `json:"size"`
}

// WhatsupSession holds per-session process metrics alongside session metadata.
type WhatsupSession struct {
	SessionID   string              `json:"session_id"`
	PID         int                 `json:"pid"`
	Cwd         string              `json:"cwd,omitempty"`
	Transcripts []WhatsupTranscript `json:"transcripts,omitempty"`
	Repo        string              `json:"repo,omitempty"`
	Topic       string              `json:"topic,omitempty"`
	WorkType    string              `json:"work_type,omitempty"`
	CPUPct      float64             `json:"cpu_pct"`
	RSSBytes    int64               `json:"rss_bytes"`
	CPUTime     string              `json:"cpu_time"`
}

// WhatsupPostmortemEntry is a cwd that had recent claude activity but no live process.
type WhatsupPostmortemEntry struct {
	Cwd         string              `json:"cwd"`
	Transcripts []WhatsupTranscript `json:"transcripts"`
}

// SystemMetrics holds system-wide resource metrics.
type SystemMetrics struct {
	MemPagesFree     int64   `json:"mem_pages_free"`
	MemPagesActive   int64   `json:"mem_pages_active"`
	MemPagesInactive int64   `json:"mem_pages_inactive"`
	MemPagesWired    int64   `json:"mem_pages_wired"`
	MemPressurePct   float64 `json:"mem_pressure_pct"` // (active+wired)/(active+inactive+wired+free)
}

// WhatsupResult holds the combined per-session and system metrics.
type WhatsupResult struct {
	Sessions   []WhatsupSession         `json:"sessions"`
	Postmortem []WhatsupPostmortemEntry `json:"postmortem,omitempty"`
	System     SystemMetrics            `json:"system"`
}

// UsageResult holds aggregated token usage with totals.
type UsageResult struct {
	Days       int         `json:"days,omitempty"`
	Since      string      `json:"since,omitempty"`
	Until      string      `json:"until,omitempty"`
	Rows       []UsageRow  `json:"rows"`
	Total      UsageRow    `json:"total"`
	HourlyRate *HourlyRate `json:"hourly_rate,omitempty"`
	// Freshness is the timestamp of the most-recently ingested assistant
	// message (in RFC3339). Consumers polling for near-realtime data can
	// use this to bound indexer lag.
	Freshness string `json:"freshness,omitempty"`
	// UnpricedModels names models whose tokens are counted but NOT costed,
	// because the rate card has no entry for them (🎯T135). Surfaced rather
	// than silently omitted: a model missing from the card is usually a
	// newly released one, which is exactly the spend worth seeing. Costs in
	// this result exclude them.
	UnpricedModels []string `json:"unpriced_models,omitempty"`
	// RateCardFetchedAt dates the prices used. Per-bucket pricing selects
	// the card in force at the time of the records (🎯T135); this reports
	// the current card, which is the one applied to anything recent.
	RateCardFetchedAt string `json:"rate_card_fetched_at,omitempty"`
	// Uncounted reports volume that was deliberately EXCLUDED from Rows,
	// Total and every cost above, because its records carry no
	// deduplication key (🎯T135). Reported rather than dropped: an
	// exclusion nobody can see is indistinguishable from an absence.
	Uncounted []UncountedVolume `json:"uncounted,omitempty"`
}

// UncountedVolume is one source's quarantined volume.
//
// The quarantine rule is a property of the records, not a list of
// providers: a record with no message id cannot be shown to duplicate
// anything, and duplication is the largest error in this whole
// calculation. A source that supplies no key therefore cannot be
// deduplicated, and its totals cannot be trusted to within the 1.95x-2.83x
// that deduplication is worth on a source that does.
//
// This is not hypothetical caution. Over one month of this corpus, Codex
// contributed 733,879 assistant records with zero message ids, zero
// request ids and no cache accounting — carrying 62.9 BILLION input tokens
// against Claude's 64.8 million from records that are fully keyed. Nine
// hundred times the volume from a third of the rows. Pricing that at any
// provider's rates produces a number with no relationship to money.
//
// Stating it this way rather than naming providers means a source starts
// counting the day its ingest supplies keys, with no code change here.
type UncountedVolume struct {
	Source              string `json:"source"`
	Reason              string `json:"reason"`
	Records             int    `json:"records"`
	InputTokens         int64  `json:"input_tokens"`
	OutputTokens        int64  `json:"output_tokens"`
	CacheReadTokens     int64  `json:"cache_read_tokens"`
	CacheCreationTokens int64  `json:"cache_creation_tokens"`
}

// The billable-call identity and the cache-write TTL split. These live
// in real *_m columns (append-only ADD COLUMN), not generated columns
// and not json_extract(raw): a generated column forces a table rebuild
// that sqlift AllowNone refuses (🎯T135), and extracting from raw
// through entries_v forces mnemo_raw on every assistant row.
const (
	sqlMessageID    = `e.message_id_m`
	sqlRequestID    = `e.request_id_m`
	sqlCacheWrite5m = `e.cache_write_5m_m`
	sqlCacheWrite1h = `e.cache_write_1h_m`
)

// effectiveDedupKey reads the configured deduplication key, falling back
// to the default when config is unreadable. An unreadable config must not
// silently disable deduplication — that direction inflates every figure.
func effectiveDedupKey() string {
	cfg, err := LoadConfig()
	if err != nil {
		return DedupKeyMessageRequest
	}
	return cfg.EffectiveDedupKey()
}

// dedupGroupSQL renders the GROUP BY that collapses duplicate billable
// records, for the configured key (🎯T135).
//
// Every variant falls back to the row's own identity when the chosen
// identifier is absent, never to NULL. A record that carries no id cannot
// be shown to duplicate anything, so it must be counted ONCE — whereas
// grouping on a NULL key collapses every such record into a single row,
// silently discarding an entire provider's corpus and looking exactly like
// "you used it less".
func dedupGroupSQL(key string) string {
	own := "CASE WHEN COALESCE(" + sqlMessageID + ", '') = '' THEN 'row:' || e.id ELSE " + sqlMessageID + " END"
	switch key {
	case DedupKeyNone:
		return "e.id"
	case DedupKeyMessage:
		return own
	default:
		return own + ", COALESCE(" + sqlRequestID + ", '')"
	}
}

// uncountedReason explains, per source, why its volume is quarantined.
//
// The generic reason is the operative one and applies to every source: no
// key, no deduplication. Codex earns an additional sentence because it has
// a second, independent defect that would keep its numbers meaningless
// even if ingest started recording ids tomorrow.
func uncountedReason(source string) string {
	const noKey = "records carry no message id, so duplicate billable calls cannot be " +
		"collapsed; deduplication is worth 1.95x-2.83x on a source that supplies one"
	switch source {
	case "codex":
		return noKey + ". Separately, ingest maps rollout sub-events one-to-one onto " +
			"assistant records — one session shows 460,329 records across 13 days, " +
			"peaking at 19,647 in a single second — so the record count is not a turn " +
			"count and the token sums inherit that inflation"
	default:
		return noKey
	}
}

// UsageParams gathers all filter and grouping parameters for Usage queries.
type UsageParams struct {
	Days       int    // Recency window in days (default 30). Ignored when Since/Until are set.
	Since      string // RFC3339 lower bound (inclusive). Overrides Days when set.
	Until      string // RFC3339 upper bound (inclusive). Defaults to now when only Since is set.
	RepoFilter string
	Model      string
	GroupBy    string // "day" | "model" | "repo" | "session" | "block"
}

// Pricing lives in pricing.go (🎯T135). What stood here was a hardcoded
// four-entry table matched by PREFIX, which gave every claude-opus-4-* the
// opus-4 rate — a 3x overcharge on opus-4-5, which prices at $5/M input
// rather than $15/M — and fell back to Sonnet's rates for anything it did
// not recognise, pricing an entire foreign provider's corpus at Anthropic's.

// fts5Operators matches explicit FTS5 syntax that should not be rewritten.
var fts5Operators = regexp.MustCompile(`(?i)\b(OR|NOT|AND|NEAR)\b|"`)

// relaxQuery rewrites a plain word list into an OR query so that partial
// matches surface instead of requiring every term. Queries that already
// contain explicit FTS5 operators (OR, NOT, AND, NEAR) are returned
// unchanged, except that a top-level quoted phrase becomes a prefix
// phrase (see prefixPhrases).
func relaxQuery(q string) string {
	q = strings.TrimSpace(q)
	if q == "" {
		return q
	}
	// If the query uses any explicit FTS5 operators, leave it alone.
	if fts5Operators.MatchString(q) {
		return prefixPhrases(q)
	}
	words := strings.Fields(q)
	if len(words) <= 1 {
		return q
	}
	return strings.Join(words, " OR ")
}

// phrasePrefixMinLen is the shortest last word a quoted phrase may end
// in and still be made a prefix. Below it a prefix matches far too much
// ("db"* is every word starting with db) for the plural it was after.
const phrasePrefixMinLen = 3

// prefixPhrases rewrites each top-level quoted phrase `"a b"` to the
// FTS5 prefix phrase `"a b"*`, so the last word also matches its plural
// and other inflections (🎯T191). messages_fts has no stemming
// tokenizer: a reindex of the whole store is what adding one would
// cost, whereas this is a query-side change with the same effect on the
// case that was reported — a phrase missing every row where its last
// word is pluralised.
//
// Left alone: a phrase already starred, a phrase inside NEAR(...) or any
// other parenthesised group, a phrase qualified by a column filter
// (`role:"user"` is an exact value, not a word to inflect), and a
// phrase whose last word is shorter than phrasePrefixMinLen.
func prefixPhrases(q string) string {
	var out strings.Builder
	depth := 0
	for i := 0; i < len(q); i++ {
		c := q[i]
		switch c {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case '"':
			// Find the closing quote; FTS5 escapes a quote inside a
			// phrase by doubling it.
			end := -1
			for j := i + 1; j < len(q); j++ {
				if q[j] != '"' {
					continue
				}
				if j+1 < len(q) && q[j+1] == '"' {
					j++
					continue
				}
				end = j
				break
			}
			if end < 0 {
				// Unbalanced: pass the rest through untouched.
				out.WriteString(q[i:])
				return out.String()
			}
			start := i
			phrase := q[start : end+1]
			out.WriteString(phrase)
			i = end
			if depth > 0 || (end+1 < len(q) && q[end+1] == '*') {
				continue
			}
			if before := strings.TrimRight(q[:start], " \t"); strings.HasSuffix(before, ":") {
				continue
			}
			words := strings.FieldsFunc(strings.ReplaceAll(phrase[1:len(phrase)-1], `""`, `"`), func(r rune) bool {
				return !unicode.IsLetter(r) && !unicode.IsDigit(r)
			})
			if len(words) == 0 || utf8.RuneCountInString(words[len(words)-1]) < phrasePrefixMinLen {
				continue
			}
			out.WriteByte('*')
			continue
		}
		out.WriteByte(c)
	}
	return out.String()
}

// backgroundDrainGrace bounds how long Close waits for supervised
// long-lived workers after cancelling them.
const backgroundDrainGrace = 3 * time.Second

// planIsMetadataOnly reports whether every operation in a migration plan
// changes only schema metadata — views, triggers and indexes — and so
// cannot alter or lose a row of table data (🎯T155).
//
// The pre-migration backup exists to insure table data against a botched
// apply. For a plan that only redefines a view it insures nothing, while
// costing the single largest delay in the startup path: redefining
// entries_v on an 18.9 GB index spent ~18 minutes in VACUUM INTO, compression
// and integrity check, with every startup capability pending throughout.
//
// Conservative by construction: any operation type not on the list —
// including ALTER TABLE ADD COLUMN, which SQLite implements as metadata
// but which changes the table's own definition — keeps the backup, as
// does anything sqlift flags destructive, rebuilding or data-dependent.
// The second return value names why a backup is required, for the log.
func planIsMetadataOnly(plan sqlift.MigrationPlan) (bool, string) {
	ops := plan.Operations()
	if len(ops) == 0 {
		return false, ""
	}
	for _, op := range ops {
		switch {
		case op.Destructive:
			return false, "destructive op on " + op.ObjectName
		case op.RequiresRebuild:
			return false, "table rebuild of " + op.ObjectName
		case op.DataDependent:
			return false, "data-dependent op on " + op.ObjectName
		}
		switch op.Type {
		case sqlift.CreateView, sqlift.DropView,
			sqlift.CreateTrigger, sqlift.DropTrigger,
			sqlift.CreateIndex, sqlift.DropIndex:
			// Metadata only: no table row is read or rewritten.
		default:
			return false, op.Type.String() + " on " + op.ObjectName
		}
	}
	return true, ""
}

func openDB(dbPath string, writer bool) (*sql.DB, error) {
	// The read pool uses a driver that installs a read-only authorizer
	// (see rodriver.go): mnemo_query runs arbitrary client SQL, and
	// PRAGMA query_only=1 alone is bypassable (🎯T103) and does not gate
	// ATTACH (🎯T106). The writer keeps the stock driver.
	driver := writerDriverName
	if !writer {
		driver = readOnlyDriverName
	}
	db, err := sql.Open(driver, dbPath)
	if err != nil {
		return nil, err
	}
	if writer {
		db.SetMaxOpenConns(1)
	}
	for _, pragma := range []string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA cache_size = -64000",
		"PRAGMA mmap_size = 268435456",
		// busy_timeout bounds LOCK ACQUISITION waits only (how long a
		// connection waits for another writer/reader to release a lock).
		// It does NOT cap statement execution time. Agent-reachable
		// ad-hoc reads (Store.Query / mnemo_query) use a separate
		// context deadline — DefaultQueryTimeout — for that (🎯T74).
		"PRAGMA busy_timeout = 5000",
		// Trim the -wal back to this bound whenever a checkpoint resets
		// it. Without a limit SQLite reuses the WAL from offset zero but
		// never shrinks the file, so it is parked at its high-water mark
		// forever — 2.3 GB here, set during backfill bursts. Note this
		// bounds the file at REST, not its growth: a long reader still
		// pins the WAL and lets it balloon (see StartWALMaintenance).
		fmt.Sprintf("PRAGMA journal_size_limit = %d", walSizeLimitBytes),
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("%s: %w", pragma, err)
		}
	}
	return db, nil
}

// preMigrationBackup runs the pre-migration snapshot. Overridden in tests
// to prove store.New returns while a multi-minute VACUUM+compress would block
// the old synchronous path (🎯T114.1).
var preMigrationBackup = func(srcPath, destPath string, args *backup.BackupArgs) (backup.Result, error) {
	return backup.BackupWith(srcPath, destPath, args)
}

// backupRetentionFromConfig resolves the retention policy for backups
// taken outside the worker. Reading config here rather than threading it
// down keeps the migration path independent of daemon wiring; an
// unreadable config falls back to the same defaults the worker would use.
func backupRetentionFromConfig() backup.Retention {
	cfg, err := LoadConfig()
	if err != nil {
		cfg = Config{}
	}
	return cfg.Backup.Retention()
}

// Retention is the backup.Retention policy this config describes.
func (b BackupConfig) Retention() backup.Retention {
	return backup.Retention{Keep: b.EffectiveKeepDailies(), KeepManual: b.EffectiveKeepManual()}
}

// backupDirFromConfig resolves the snapshot and staging directories for
// the pre-migration backup, which runs inside New before the registry can
// call SetBackupDir.
//
// config.json applies only to the database it sits beside
// (<home>/.mnemo/mnemo.db). Any other database — a test fixture, a copy
// opened with a different path — gets the default directory beside
// itself: honouring the daemon's `backup.dir` there would write a
// stranger's snapshot into the owner's backup volume and run retention
// over the owner's real snapshots.
func backupDirFromConfig(dbPath string) (dir, staging string) {
	def := backup.DefaultDir(dbPath)
	home, err := EffectiveHome()
	if err != nil || filepath.Clean(dbPath) != filepath.Join(home, ".mnemo", "mnemo.db") {
		return def, ""
	}
	cfg, err := LoadConfig()
	if err != nil {
		return def, ""
	}
	return cfg.Backup.EffectiveDir(home), cfg.Backup.EffectiveStagingDir(home)
}

// schemaPrep is the cheap result of prepareSchema: either the DB is at the
// desired shape, or an upgrade (backup + apply) is still required.
type schemaPrep struct {
	// pendingUpgrade is true when sqlift.Diff is non-empty. The store may
	// open and serve on the current schema immediately; upgradeSchema then
	// runs backup → apply (insurance order) in the background.
	pendingUpgrade bool
}

// prepareSchema creates a fresh schema when the DB is empty, or reports
// whether an additive upgrade is still required. It does not take a
// pre-migration backup and does not apply migrations — that is upgradeSchema.
func prepareSchema(dbPath string) (schemaPrep, error) {
	// Fast path: brand-new / empty database (🎯T90).
	if created, err := applyFreshSchema(dbPath); err != nil {
		return schemaPrep{}, err
	} else if created {
		return schemaPrep{}, nil
	}

	sdb, err := sqlift.Open(dbPath)
	if err != nil {
		return schemaPrep{}, fmt.Errorf("sqlift open: %w", err)
	}
	defer sdb.Close()

	current, err := sqlift.Extract(sdb)
	if err != nil {
		return schemaPrep{}, fmt.Errorf("sqlift extract: %w", err)
	}
	desired, err := sqlift.Parse(schemaSQL)
	if err != nil {
		return schemaPrep{}, fmt.Errorf("sqlift parse schema.sql: %w", err)
	}
	plan, err := sqlift.Diff(current, desired)
	if err != nil {
		return schemaPrep{}, fmt.Errorf("sqlift diff: %w", err)
	}
	if plan.Empty() {
		return schemaPrep{}, nil
	}
	return schemaPrep{pendingUpgrade: true}, nil
}

// upgradeSchema takes the pre-migration backup (when tables exist), then
// applies the additive sqlift plan, then ANALYZE. Safe to run while the
// store already holds long-lived read/write pools: VACUUM INTO uses its own
// read-only connection (SQLite shared lock / snapshot), and AllowNone DDL is
// additive. Insurance order is preserved: backup completes before Apply.
//
// Used synchronously by applySchema (tests / tools) and asynchronously by
// store.New when a pending upgrade is deferred off the open path (🎯T114.1).
func upgradeSchema(dbPath string) error {
	return upgradeSchemaWith(dbPath, schemaSQL)
}

// upgradeSchemaWith is upgradeSchema against a caller-supplied desired
// schema. Only tests pass anything other than the embedded schemaSQL —
// it exists so the backup-skip decision (🎯T155) can be driven against
// real sqlift plans rather than asserted from the classifier alone.
func upgradeSchemaWith(dbPath, desiredSQL string) error {
	return upgradeSchemaWithGate(dbPath, desiredSQL, nil)
}

// upgradeSchemaWithGate is upgradeSchemaWith. applyMu, when non-nil, is
// held across the DDL apply and the post-migration ANALYZE, and not
// across the pre-migration backup.
func upgradeSchemaWithGate(dbPath, desiredSQL string, applyMu *sync.Mutex) error {
	defer boot.ClearUpgrade()

	sdb, err := sqlift.Open(dbPath)
	if err != nil {
		return fmt.Errorf("sqlift open: %w", err)
	}
	defer sdb.Close()

	current, err := sqlift.Extract(sdb)
	if err != nil {
		return fmt.Errorf("sqlift extract: %w", err)
	}
	desired, err := sqlift.Parse(desiredSQL)
	if err != nil {
		return fmt.Errorf("sqlift parse schema.sql: %w", err)
	}
	plan, err := sqlift.Diff(current, desired)
	if err != nil {
		return fmt.Errorf("sqlift diff: %w", err)
	}
	if plan.Empty() {
		return nil
	}

	// Pre-migration backup — insurance before Apply (🎯T61). Skipped when
	// there are no tables (nothing to protect), and when the plan cannot
	// touch table data (🎯T155). VACUUM INTO is concurrent-safe with live
	// mnemo readers/writers.
	metadataOnly, why := planIsMetadataOnly(plan)
	if metadataOnly {
		slog.Info("pre-migration backup skipped: metadata-only migration",
			"db", dbPath, "ops", len(plan.Operations()))
	} else if why != "" {
		slog.Info("pre-migration backup required", "db", dbPath, "reason", why)
	}
	if len(current.Tables) > 0 && !metadataOnly {
		// The configured `backup.dir`, like every other backup path
		// (🎯T199). The record of the attempt stays beside the database.
		backupDir, stagingDir := backupDirFromConfig(dbPath)
		statusDir := backup.DefaultDir(dbPath)
		// The destination when it answers; otherwise staging beside the
		// database (🎯T201), whose free-space precheck still applies.
		// Without staging there is no fallback to the directory beside
		// the database: a custom destination usually exists because that
		// volume has no room for a second copy of the store.
		pl, perr := backup.Place(backupDir, stagingDir, dbPath)
		if perr != nil {
			if errors.Is(perr, backup.ErrInsufficientSpace) {
				slog.Warn("pre-migration backup skipped: insufficient space; "+
					"proceeding with migration without it", "err", perr)
				_ = backup.RecordAttempt(statusDir, backup.Attempt{
					At: time.Now(), Tag: backup.TagPreMigration, Skipped: true, Error: perr.Error()})
			} else {
				slog.Warn("pre-migration backup skipped: destination not available; "+
					"proceeding with migration without it", "err", perr)
				backup.RecordUnavailable(statusDir, backup.TagPreMigration, perr)
			}
		} else {
			destPath := filepath.Join(pl.Dir,
				backup.Filename(backup.TagPreMigration, time.Now()))
			reportUpgrade(boot.PhasePreMigrationBackup,
				fmt.Sprintf("pre-migration snapshot of %s", filepath.Base(dbPath)))
			bargs := &backup.BackupArgs{
				OnStep: func(step string) {
					reportUpgrade(boot.PhasePreMigrationBackup, step)
				},
				StatusDir: statusDir,
			}
			if pl.Staged {
				bargs.StagedBecause = pl.Cause
				if errors.Is(pl.Cause, backup.ErrInsufficientSpace) {
					slog.Warn("pre-migration backup: destination lacks working space; staging the snapshot",
						"staging", pl.Dir, "cause", pl.Cause)
				} else {
					slog.Warn("pre-migration backup: destination not answering; staging the snapshot",
						"staging", pl.Dir, "cause", pl.Cause)
				}
			}
			res, berr := preMigrationBackup(dbPath, destPath, bargs)
			if berr != nil {
				slog.Warn("pre-migration backup failed; proceeding with migration anyway",
					"err", berr)
			} else {
				slog.Info("pre-migration backup written",
					"path", res.Path,
					"staged", pl.Staged,
					"raw_mb", res.RawSize/(1<<20),
					"compressed_mb", res.CompressedSize/(1<<20),
					"elapsed", res.Elapsed.Round(time.Second))
				// Prune here too. This path took a snapshot and pruned
				// nothing, so a day with three migrations added three
				// snapshots and removed none until the next successful
				// nightly run — and if backups were disabled or failing,
				// never (🎯T158). The snapshot just written is the
				// newest, so retention cannot discard the insurance it
				// was taken for. A staged snapshot replaces the older
				// staged one of its tag instead.
				keep := backupRetentionFromConfig()
				if removed, gcErr := backup.RetainPlaced(pl, backup.TagPreMigration, res.Path, keep); gcErr != nil {
					slog.Warn("pre-migration retention failed; old backups may accumulate",
						"dir", pl.Dir, "err", gcErr)
				} else if len(removed) > 0 {
					slog.Info("pre-migration retention removed old snapshots",
						"count", len(removed), "keep", keep)
				}
				// Space-staged build: copy the finished archive to the
				// destination now (same path CreateAndRetain takes).
				_ = backup.FinishSpaceStaged(pl, backupDir, keep, res, backup.TagPreMigration, statusDir)
			}
		}
	}

	if applyMu != nil {
		// Held through ANALYZE, which is the last writer this function
		// starts. newWriterState must not be called on this goroutine
		// while the lock is held: it takes the same mutex.
		applyMu.Lock()
		defer applyMu.Unlock()
	}

	reportUpgrade(boot.PhaseApplyingSchema, "applying additive schema migration (sqlift AllowNone)")
	if err := setSchemaBusyTimeout(sdb); err != nil {
		return err
	}
	if err := applyMigration(sdb, plan, desired); err != nil {
		return err
	}

	// 🎯T93: planner stats after real migration only.
	reportUpgrade(boot.PhaseApplyingSchema, "post-migration ANALYZE (planner statistics)")
	analyzeForPlanner(dbPath)
	return nil
}

// reportUpgrade surfaces upgrade progress on /health. When the store is
// already PhaseReady (deferred upgrade), only the Upgrade overlay is set so
// tools stay "ready" while backup/apply run. Before Ready, the boot phase
// itself moves so early /health still explains the stall.
func reportUpgrade(phase boot.Phase, detail string) {
	boot.SetUpgrade(detail)
	if !boot.Ready() {
		boot.Set(phase, detail)
	}
}

// applySchema brings the live DB at dbPath to the shape declared in
// schema.sql synchronously (prepare + upgrade). Used by tests and any
// caller that needs the schema fully applied before continuing. Production
// store.New defers upgradeSchema onto a background goroutine (🎯T114.1).
//
// Uses sqlift under ApplyOptions{} (= AllowNone): only pure additive
// changes are permitted. The sqlift handle is closed before return.
func applySchema(dbPath string) error {
	prep, err := prepareSchema(dbPath)
	if err != nil {
		return err
	}
	if !prep.pendingUpgrade {
		return nil
	}
	return upgradeSchema(dbPath)
}

// Optimize runs `PRAGMA optimize`, SQLite's lightweight, self-tuning
// statistics maintenance (🎯T93). It analyses only the tables whose
// statistics have drifted enough to matter (including tables that have
// never been analysed), so it is cheap to call periodically and on a
// long-running daemon keeps the planner's index choices correct as the
// DB grows. Complements the one-shot post-migration ANALYZE: that gives a
// newly-added index immediate stats; this keeps them fresh over time and
// covers fresh installs (which take the no-migration schema path). Runs on
// the writer connection (PRAGMA optimize records analysis results).
// Best-effort: a failure only affects planner quality.
func (s *Store) Optimize() {
	if s.writeDB == nil {
		return
	}
	if _, err := s.writeDB.Exec("PRAGMA optimize"); err != nil {
		slog.Warn("PRAGMA optimize failed; planner stats may drift", "err", err)
	}
}

// analyzeForPlanner runs ANALYZE so the query planner has up-to-date
// index statistics. Opens its own short-lived connection (mirroring the
// backup hook) and is best-effort. Called after a schema migration adds
// or changes indexes (🎯T93).
func analyzeForPlanner(dbPath string) {
	db, err := sql.Open(writerDriverName, dbPath)
	if err != nil {
		slog.Warn("post-migration ANALYZE: open failed; planner stats may be stale", "err", err)
		return
	}
	defer db.Close()
	if _, err := db.Exec("ANALYZE"); err != nil {
		slog.Warn("post-migration ANALYZE failed; planner stats may be stale", "err", err)
		return
	}
	slog.Info("post-migration ANALYZE complete (planner statistics refreshed)")
}

// applyFreshSchema creates the full schema by executing schema.sql
// directly when dbPath has no user-defined objects yet, bypassing
// sqlift entirely (🎯T90). Returns (true, nil) when it created the
// schema, (false, nil) when the DB already has objects (the caller then
// runs the sqlift-mediated migration), or an error.
//
// schema.sql is pure additive DDL ordered so each CREATE's dependencies
// precede it (base tables before their FTS mirrors and triggers), so a
// single multi-statement Exec in file order reproduces exactly what
// sqlift would build for a fresh DB. The emptiness guard means we only
// take this path when nothing exists, so the absence of IF NOT EXISTS in
// schema.sql is not a problem. Existing DBs fall through to sqlift, which
// keeps owning the upgrade contract under AllowNone.
//
// One short-lived connection does both the probe and the create, to
// avoid the close-then-reopen file-lock churn that mattn/go-sqlite3
// exhibits on Windows (see the pre-migration backup note above).
func applyFreshSchema(dbPath string) (bool, error) {
	db, err := sql.Open(writerDriverName, dbPath)
	if err != nil {
		return false, fmt.Errorf("open for fresh-schema check: %w", err)
	}
	defer db.Close()

	var n int
	if err := db.QueryRow(
		`SELECT count(*) FROM sqlite_master
		 WHERE type IN ('table', 'view', 'trigger', 'index')
		   AND name NOT LIKE 'sqlite_%'`,
	).Scan(&n); err != nil {
		return false, fmt.Errorf("inspect existing schema: %w", err)
	}
	if n > 0 {
		return false, nil // existing schema — defer to sqlift's migration
	}

	// One transaction for the whole schema, not 221 of them (🎯T130).
	//
	// schema.sql holds 221 CREATE statements. Executed bare, each runs in
	// its own implicit transaction, and each of those ends in an fsync
	// under SQLite's default synchronous=FULL. The test suites build 183
	// fresh stores, so that is ~40,000 fsyncs per CI run.
	//
	// Where the disk makes fsync nearly free — APFS on the dev Mac, the
	// Parallels VM's NVMe — this is invisible. On the GitHub runner's
	// virtual disk it is milliseconds each, and the arithmetic lands
	// squarely on the observed cost: internal/store took 1055s there
	// against 23s locally, a 45x gap that no amount of CPU difference
	// explains.
	//
	// Batching costs no durability: one transaction is atomic where 221
	// were not, so a crash mid-create now leaves no half-built schema for
	// sqlift to misread as an existing one. synchronous is deliberately
	// left alone — the fsync COUNT was the problem, not fsync itself.
	tx, err := db.Begin()
	if err != nil {
		return false, fmt.Errorf("begin fresh-schema apply: %w", err)
	}
	if _, err := tx.Exec(schemaSQL); err != nil {
		tx.Rollback()
		return false, fmt.Errorf("apply schema.sql directly: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit fresh schema: %w", err)
	}
	return true, nil
}

// New creates or opens a transcript store.
//
// Schema policy (🎯T114.1): prepareSchema runs synchronously (fresh create
// or "is an upgrade pending?"). The long-lived pools open immediately so
// tools can serve. When an upgrade is pending, pre-migration VACUUM+compress
// and sqlift.Apply run in a background goroutine — SQLite is designed for
// concurrent VACUUM INTO against a live DB. Insurance order is preserved
// inside that goroutine (backup finishes before Apply).
func New(dbPath, projectDir string) (*Store, error) {
	boot.Set(boot.PhaseOpeningStore, "opening store and checking schema: "+filepath.Base(dbPath))
	prep, prepErr := prepareSchema(dbPath)
	if prepErr != nil {
		// Acceptance criterion 6 of 🎯T49: an older binary against a
		// newer mnemo.db must read without crashing. sqlift rejects the
		// implied destructive/rebuild ops; we log and proceed. Writes
		// against unknown schema will fail at SQLite level, which is
		// the expected degraded-mode signal — reads continue to work.
		slog.Warn("schema prepare rejected; continuing without migration (older binary vs newer DB?)",
			"db", dbPath, "err", prepErr)
		prep = schemaPrep{}
	}
	boot.Set(boot.PhaseOpeningStore, "opening long-lived DB handles")

	writeDB, err := openDB(dbPath, true)
	if err != nil {
		return nil, err
	}
	readDB, err := openDB(dbPath, false)
	if err != nil {
		writeDB.Close()
		return nil, err
	}

	// Backfill session_meta for sessions without metadata by
	// re-reading the first entry of each JSONL file.
	backfillSessionMeta(writeDB, projectDir)

	// 🎯T72: populate compactions_fts for compaction rows that predate
	// the FTS table (the compactions_ai trigger only fires on new
	// inserts). Idempotent — a no-op once the index and table counts
	// agree, so steady-state boots pay only two COUNT(*) queries.
	healCompactionsFTS(writeDB)

	n := runtime.NumCPU()
	if n < 1 {
		n = 1
	}
	done := make(chan struct{})
	bgCtx, bgCancel := context.WithCancel(context.Background())
	s := &Store{
		writeDB:     writeDB,
		readDB:      readDB,
		dbPath:      dbPath,
		projectDir:  projectDir,
		offsets:     make(map[string]int64),
		gens:        make(map[string]ingestGen),
		codec:       newTextCodec(),
		bgCtx:       bgCtx,
		bgCancel:    bgCancel,
		startup:     newStartupGraph(),
		imageSem:    make(chan struct{}, n),
		exclusions:  &exclusionRegistry{},
		upgradeDone: done,
	}
	// 🎯T145: close cluster_runs left open by a killed daemon so the
	// in-flight guard cannot confuse "still running" with "dead".
	if nOrphans, err := s.ResolveOrphanClusterRuns(time.Now()); err != nil {
		slog.Warn("resolve orphan cluster_runs failed", "err", err)
	} else if nOrphans > 0 {
		slog.Info("closed orphan cluster_runs from prior daemon", "count", nOrphans)
	}

	// prefix_sha256 and the size/mtime fingerprint arrive with schema
	// upgrades, which may still be queued. A missing column falls back
	// to whatever the live table has. The fingerprint is what lets a
	// restart decide "unchanged" without reading the file.
	rows, err := readDB.Query(`SELECT path, offset, prefix_sha256, recorded_size, recorded_mtime FROM ingest_state`)
	if err != nil {
		// The source-drift fingerprint predates prefix hashing.
		rows, err = readDB.Query(`SELECT path, offset, NULL, recorded_size, recorded_mtime FROM ingest_state`)
	}
	if err != nil {
		rows, err = readDB.Query(`SELECT path, offset, prefix_sha256, NULL, NULL FROM ingest_state`)
	}
	if err != nil {
		rows, err = readDB.Query(`SELECT path, offset, NULL, NULL, NULL FROM ingest_state`)
	}
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var path string
			var offset int64
			var prefix sql.NullString
			var recordedSize sql.NullInt64
			var recordedMtime sql.NullString
			if err := rows.Scan(&path, &offset, &prefix, &recordedSize, &recordedMtime); err != nil {
				continue
			}
			s.offsets[path] = offset
			gen := ingestGen{}
			if prefix.Valid && prefix.String != "" {
				gen.prefix = prefix.String
			}
			if recordedSize.Valid && recordedMtime.Valid && recordedMtime.String != "" {
				gen.recordedSize = recordedSize.Int64
				gen.recordedMtime = recordedMtime.String
				gen.haveRecorded = true
			}
			if gen.prefix != "" || gen.haveRecorded {
				s.gens[path] = gen
			}
		}
	}

	// Startup phases (🎯T154). Declared here, in one place, with their
	// requirements; the runner starts each when its requirements resolve
	// and AwaitStartup covers all of them. Nothing else in this package
	// may start background work with a bare `go` — see startup.go.
	if prep.pendingUpgrade {
		slog.Info("schema upgrade deferred to background (store serving on current schema)",
			"db", dbPath)
		boot.SetUpgrade("queued: pre-migration backup + schema apply")
		s.startPhase(bgCtx, phase{
			name:     "schema-upgrade",
			provides: []Capability{CapSchemaCurrent},
			run: func(context.Context) error {
				defer close(done)
				// upgradeSchema takes no context: it runs a VACUUM INTO
				// backup and sqlift.Apply, neither of which is safe to
				// abandon midway. schemaMu is held only for the DDL, so
				// ingest cannot begin a write in the middle of it.
				if err := upgradeSchemaWithGate(dbPath, schemaSQL, &s.schemaMu); err != nil {
					// Degrade rather than fail the store: keep serving on
					// the old schema. CapSchemaCurrent resolves
					// unavailable, so dependent phases skip and dependent
					// consumers log one reason instead of erroring per
					// statement.
					slog.Warn("background schema upgrade failed; continuing on current schema",
						"db", dbPath, "err", err)
					return err
				}
				slog.Info("background schema upgrade complete", "db", dbPath)
				return nil
			},
		})
	} else {
		close(done)
		s.startPhase(bgCtx, phase{
			name:     "schema-current",
			provides: []Capability{CapSchemaCurrent},
			run:      func(context.Context) error { return nil },
		})
	}

	// Decode first, and behind nothing: a dictionary-compressed row must
	// be readable immediately, including throughout a migration that has
	// not landed yet.
	s.startPhase(bgCtx, phase{
		name:     "codec-decode",
		provides: []Capability{CapCodecDecode},
		run: func(context.Context) error {
			return s.loadDicts()
		},
	})
	// Reads are served from the moment New returns; loadDicts is a small
	// table scan, so waiting for it costs nothing and removes a window in
	// which a compressed row would fail to decode.
	s.Await(CapCodecDecode)

	s.startPhase(bgCtx, phase{
		name:     "codec-write",
		requires: []Capability{CapSchemaCurrent, CapCodecDecode},
		provides: []Capability{CapCodecReady},
		run: func(ctx context.Context) error {
			s.codec.ready.Store(true)
			s.autoTrainDictionaries(ctx)
			return nil
		},
	})

	// On a boot with no migration the codec phase is only a dictionary
	// load, and callers reasonably expect the first ingest to write
	// packed rows. Wait for it here so that guarantee survives the move
	// to phases; on an upgrade boot we must not wait, because the codec
	// sits behind a migration that takes minutes.
	if !prep.pendingUpgrade {
		s.Await(CapCodecReady)
	}

	s.startPhase(bgCtx, phase{
		name:     "entries-materialise",
		requires: []Capability{CapCodecReady},
		provides: []Capability{CapEntriesMaterialised},
		run:      s.runEntriesMaterialisePhase,
	})

	// Rows of mnemo's own tool traffic written before 🎯T190 are still
	// in the index; flip them. Behind the schema only because it reads
	// messages_v, which an old store gains in the upgrade. Idempotent
	// and index-driven, so a converged store pays two indexed probes.
	s.startPhase(bgCtx, phase{
		name:     "self-noise-backfill",
		requires: []Capability{CapSchemaCurrent},
		run: func(ctx context.Context) error {
			_, err := s.SelfNoiseBackfill(ctx)
			return err
		},
	})

	// Persisted tool outputs for previews written before tool_outputs
	// existed (🎯T192). Behind the schema because the table arrives with
	// it; the writer skips the insert until then and this catches up.
	// Also behind the codec so the bodies are stored packed.
	s.startPhase(bgCtx, phase{
		name:     "tool-output-backfill",
		requires: []Capability{CapSchemaCurrent, CapCodecReady},
		run: func(ctx context.Context) error {
			_, err := s.ToolOutputBackfill(ctx)
			if err != nil {
				s.toolOutputRepairNeeded.Store(true)
			}
			return err
		},
	})

	// Porter backfill (🎯T197). Finite, so a test's AwaitStartup sees a
	// settled frontier, but it yields between batches and does not gate
	// serving: an empty store finishes immediately, and a multi-million-row
	// store keeps answering search from the split indexes while it runs.
	// A test hook that pauses the pass is not a failure.
	s.startPhase(bgCtx, phase{
		name:     "stem-backfill",
		requires: []Capability{CapSchemaCurrent, CapCodecReady},
		run: func(ctx context.Context) error {
			err := s.stemBackfill(ctx)
			if errors.Is(err, errStemPause) {
				return nil
			}
			return err
		},
	})

	return s, nil
}

// AwaitSchemaUpgrade blocks until any deferred schema upgrade has
// finished (🎯T114.1 defers it so the daemon can serve during the
// pre-migration backup, which takes minutes on a large index).
//
// Background workers that read columns a pending migration adds must
// wait for this: until it returns, the store is deliberately serving on
// the OLD schema, and touching a new column fails with "no such
// column". Workers that only read long-standing columns need not.
func (s *Store) AwaitSchemaUpgrade() {
	_ = s.AwaitSchemaUpgradeContext(context.Background())
}

// AwaitSchemaUpgradeContext is AwaitSchemaUpgrade for a worker that can be
// told to stop: it gives up when ctx ends, and returns ctx's error.
func (s *Store) AwaitSchemaUpgradeContext(ctx context.Context) error {
	if s.upgradeDone != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.upgradeDone:
		}
	}
	return nil
}

// Close closes the store.
func (s *Store) Close() error {
	// Wait for a deferred schema upgrade so we do not close handles under
	// an in-flight VACUUM INTO or sqlift.Apply (🎯T114.1).
	// Cancel background codec work first: the 🎯T152 boot-time field
	// materialisation runs inside the upgrade goroutine after the schema
	// applies, and can take minutes on a large index. sqlift.Apply itself
	// does not observe the context, so the wait below still covers it.
	if s.bgCancel != nil {
		s.bgCancel()
	}
	// Drain supervised long-lived workers (🎯T154). Bounded: a worker
	// wedged in a syscall must not hold Close open, and the checkpoint
	// below is what actually needs to run.
	if s.startup != nil && !s.awaitLoops(backgroundDrainGrace) {
		slog.Warn("background workers did not stop within grace; closing anyway",
			"grace", backgroundDrainGrace)
	}
	if s.upgradeDone != nil {
		<-s.upgradeDone
	}

	// Drain order matters (🎯T97.1): quiesce the read pool first, then
	// checkpoint the writer, then close the writer. TRUNCATE only fully
	// resets the -wal when no other connection holds a WAL read lock, so
	// closing readDB before checkpointing gives the truncate the best
	// chance to leave a zero-length -wal behind. A busy or failed
	// checkpoint is logged but never fails Close — the DB still closes
	// cleanly and crash-only recovery replays any residual frames.
	rerr := s.readDB.Close()

	if res, err := s.Checkpoint(); err != nil {
		slog.Warn("wal checkpoint on close failed", "db", s.dbPath, "err", err)
	} else if res.Busy != 0 {
		slog.Warn("wal checkpoint on close busy; -wal left for crash recovery",
			"db", s.dbPath, "busy", res.Busy, "log", res.Log, "checkpointed", res.Checkpointed)
	} else {
		slog.Info("wal checkpoint on close",
			"db", s.dbPath, "busy", res.Busy, "log", res.Log, "checkpointed", res.Checkpointed)
	}

	werr := s.writeDB.Close()
	if rerr != nil {
		return rerr
	}
	return werr
}

// CheckpointResult holds the three integers PRAGMA wal_checkpoint returns.
// Busy is 1 when the checkpoint could not run to completion because another
// connection held a read lock on the WAL; Log is the number of frames in the
// write-ahead log; Checkpointed is the number of frames moved back into the
// main database. After a successful TRUNCATE (Busy == 0) the -wal file has
// been flushed into the db and truncated to zero bytes.
type CheckpointResult struct {
	Busy         int
	Log          int
	Checkpointed int
}

// Checkpoint runs PRAGMA wal_checkpoint(TRUNCATE) on the writer connection,
// flushing the write-ahead log into the main database file and truncating the
// -wal to zero. It is the durable-shutdown primitive for 🎯T97.1: after a
// clean drain the next startup replays no WAL. Because TRUNCATE only resets
// the WAL when no other connection holds a read lock, callers that want a
// zero-length -wal should quiesce the read pool (close readDB) first; a
// non-zero Busy signals the reset was blocked and the WAL was left in place
// for crash recovery.
func (s *Store) Checkpoint() (CheckpointResult, error) {
	var r CheckpointResult
	if s.writeDB == nil {
		return r, nil
	}
	s.walCkptAttemptUnix.Store(time.Now().Unix())
	row := s.writeDB.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)")
	if err := row.Scan(&r.Busy, &r.Log, &r.Checkpointed); err != nil {
		return r, fmt.Errorf("wal_checkpoint(TRUNCATE): %w", err)
	}
	s.noteCheckpointResult(r.Checkpointed)
	return r, nil
}

// MemoryInfo holds a single memory record from the index.
type MemoryInfo struct {
	ID          int    `json:"id"`
	Project     string `json:"project"`
	FilePath    string `json:"file_path"`
	Name        string `json:"name"`
	Description string `json:"description"`
	MemoryType  string `json:"memory_type"`
	Content     string `json:"content"`
	UpdatedAt   string `json:"updated_at"`
}

// IngestMemories scans all memory directories under every configured Claude
// home's projects/ directory and ingests them.
func (s *Store) IngestMemories() error {
	count := 0
	for _, pdir := range s.claudeProjectDirs() {
		memDirs, err := filepath.Glob(filepath.Join(pdir, "*/memory"))
		if err != nil {
			continue
		}
		for _, dir := range memDirs {
			files, err := filepath.Glob(filepath.Join(dir, "*.md"))
			if err != nil {
				continue
			}
			project := filepath.Base(filepath.Dir(dir))
			for _, f := range files {
				if err := s.ingestMemoryFileImpl(f, project); err != nil {
					slog.Error("ingest memory failed", "file", f, "err", err)
					continue
				}
				count++
			}
		}
	}
	slog.Info("ingested memories", "count", count)
	return nil
}

// ingestMemoryFile ingests a single memory file.
func (s *Store) ingestMemoryFile(path string) error {

	// Derive project from path: .../projects/<project>/memory/<file>.md
	dir := filepath.Dir(path)
	project := filepath.Base(filepath.Dir(dir))
	return s.ingestMemoryFileImpl(path, project)
}

// ingestMemoryFileImpl ingests a single memory file by path and project name.
func (s *Store) ingestMemoryFileImpl(path, project string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// File was deleted — remove from index.
			s.writeDB.Exec("DELETE FROM memories WHERE file_path = ?", path)
			return nil
		}
		return err
	}

	content := string(data)
	name, description, memType, body := parseMemoryFrontmatter(content)
	now := time.Now().Format(time.RFC3339)

	// Use body (content after frontmatter) for the stored content,
	// but if there's no frontmatter, use the whole file.
	if body == "" {
		body = content
	}

	_, err = s.writeDB.Exec(`
		INSERT INTO memories (project, file_path, name, description, memory_type, content, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(file_path) DO UPDATE SET
			project = excluded.project,
			name = excluded.name,
			description = excluded.description,
			memory_type = excluded.memory_type,
			content = excluded.content,
			updated_at = excluded.updated_at
	`, project, path, name, description, memType, body, now)
	return err
}

// parseMemoryFrontmatter extracts YAML frontmatter fields from a memory file.
func parseMemoryFrontmatter(content string) (name, description, memType, body string) {
	if !strings.HasPrefix(content, "---\n") {
		return "", "", "", content
	}
	end := strings.Index(content[4:], "\n---")
	if end < 0 {
		return "", "", "", content
	}
	frontmatter := content[4 : 4+end]
	body = strings.TrimSpace(content[4+end+4:])

	for _, line := range strings.Split(frontmatter, "\n") {
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])
		switch key {
		case "name":
			name = val
		case "description":
			description = val
		case "type":
			memType = val
		}
	}
	return
}

// deleteMemoryFile removes a memory file from the index.
func (s *Store) deleteMemoryFile(path string) {
	s.writeDB.Exec("DELETE FROM memories WHERE file_path = ?", path)
}

// SearchMemories searches across all indexed memory files.
func (s *Store) SearchMemories(query string, memType string, project string, limit int) ([]MemoryInfo, error) {

	if limit <= 0 {
		limit = 20
	}

	if query == "" && memType == "" && project == "" {
		// List all memories.
		where := []string{"1=1"}
		var args []any
		if memType != "" {
			where = append(where, "memory_type = ?")
			args = append(args, memType)
		}
		if project != "" {
			where = append(where, "project LIKE ?")
			args = append(args, "%"+project+"%")
		}
		q := `SELECT id, project, file_path, name, description, memory_type, content, updated_at
			FROM memories WHERE ` + strings.Join(where, " AND ") + ` ORDER BY updated_at DESC LIMIT ?`
		args = append(args, limit)
		return s.queryMemories(q, args...)
	}

	if query != "" {
		ftsQuery := relaxQuery(query)
		// FTS search with optional filters.
		q := `SELECT m.id, m.project, m.file_path, m.name, m.description, m.memory_type, m.content, m.updated_at
			FROM memories m
			JOIN memories_fts f ON f.rowid = m.id
			WHERE memories_fts MATCH ?`
		args := []any{ftsQuery}
		if memType != "" {
			q += " AND m.memory_type = ?"
			args = append(args, memType)
		}
		if project != "" {
			q += " AND m.project LIKE ?"
			args = append(args, "%"+project+"%")
		}
		q += " ORDER BY rank LIMIT ?"
		args = append(args, limit)
		return s.queryMemories(q, args...)
	}

	// No query, just filters.
	where := []string{"1=1"}
	var args []any
	if memType != "" {
		where = append(where, "memory_type = ?")
		args = append(args, memType)
	}
	if project != "" {
		where = append(where, "project LIKE ?")
		args = append(args, "%"+project+"%")
	}
	q := `SELECT id, project, file_path, name, description, memory_type, content, updated_at
		FROM memories WHERE ` + strings.Join(where, " AND ") + ` ORDER BY updated_at DESC LIMIT ?`
	args = append(args, limit)
	return s.queryMemories(q, args...)
}

func (s *Store) queryMemories(q string, args ...any) ([]MemoryInfo, error) {
	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []MemoryInfo
	for rows.Next() {
		var m MemoryInfo
		if err := rows.Scan(&m.ID, &m.Project, &m.FilePath, &m.Name, &m.Description,
			&m.MemoryType, &m.Content, &m.UpdatedAt); err != nil {
			continue
		}
		results = append(results, m)
	}
	return results, nil
}

// GetMemory retrieves a single named memory file for a project.
// project is matched as a substring of the stored project value (consistent
// with SearchMemories). name is matched case-insensitively as a substring
// of either the frontmatter name field or the file base name (without .md).
// Returns nil without error when the project or memory is not found.
func (s *Store) GetMemory(project, name string) (*MemoryInfo, error) {

	if project == "" {
		return nil, fmt.Errorf("project is required")
	}
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}

	// Retrieve all memories for the project, then match name in Go.
	q := `SELECT id, project, file_path, name, description, memory_type, content, updated_at
		FROM memories
		WHERE project LIKE ?
		ORDER BY updated_at DESC`
	candidates, err := s.queryMemories(q, "%"+project+"%")
	if err != nil {
		return nil, err
	}

	nameLower := strings.ToLower(name)
	for i := range candidates {
		m := &candidates[i]
		// Match against frontmatter name or file base name (stem).
		stem := strings.TrimSuffix(filepath.Base(m.FilePath), ".md")
		if strings.Contains(strings.ToLower(m.Name), nameLower) ||
			strings.Contains(strings.ToLower(stem), nameLower) {
			return m, nil
		}
	}
	return nil, nil
}

// SkillInfo holds a single skill record from the index.
type SkillInfo struct {
	ID          int    `json:"id"`
	FilePath    string `json:"file_path"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Content     string `json:"content"`
	UpdatedAt   string `json:"updated_at"`
}

// IngestSkills scans skills directories across all configured Claude homes
// (top-level *.md and nested <skill>/SKILL.md, skipping hidden directories
// such as .trash) and ingests them.
func (s *Store) IngestSkills() error {
	count := 0
	for _, dir := range s.skillsDirs() {
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if path != dir && strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
				return nil
			}
			if err := s.ingestSkillFile(path); err != nil {
				slog.Error("ingest skill failed", "file", path, "err", err)
				return nil
			}
			count++
			return nil
		})
	}
	slog.Info("ingested skills", "count", count)
	return nil
}

// ingestSkillFile ingests a single skill file.
func (s *Store) ingestSkillFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			s.writeDB.Exec("DELETE FROM skills WHERE file_path = ?", path)
			return nil
		}
		return err
	}

	content := string(data)
	name, description, _, body := parseMemoryFrontmatter(content)

	// If no frontmatter, derive name from filename (or parent dir for SKILL.md)
	// and use first non-blank line as description.
	if name == "" {
		base := filepath.Base(path)
		var stem string
		if strings.EqualFold(base, "SKILL.md") {
			stem = filepath.Base(filepath.Dir(path))
		} else {
			stem = strings.TrimSuffix(base, filepath.Ext(base))
		}
		name = strings.NewReplacer("-", " ", "_", " ").Replace(stem)
	}
	if description == "" {
		for _, line := range strings.Split(content, "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				description = line
				break
			}
		}
	}
	if body == "" {
		body = content
	}

	now := time.Now().Format(time.RFC3339)
	_, err = s.writeDB.Exec(`
		INSERT INTO skills (file_path, name, description, content, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(file_path) DO UPDATE SET
			name = excluded.name,
			description = excluded.description,
			content = excluded.content,
			updated_at = excluded.updated_at
	`, path, name, description, body, now)
	return err
}

// deleteSkillFile removes a skill file from the index.
func (s *Store) deleteSkillFile(path string) {
	s.writeDB.Exec("DELETE FROM skills WHERE file_path = ?", path)
}

// SearchSkills searches across all indexed skill files.
func (s *Store) SearchSkills(query string, limit int) ([]SkillInfo, error) {

	if limit <= 0 {
		limit = 20
	}

	if query == "" {
		return s.querySkills(`SELECT id, file_path, name, description, content, updated_at
			FROM skills ORDER BY name ASC LIMIT ?`, limit)
	}

	ftsQuery := relaxQuery(query)
	return s.querySkills(`SELECT s.id, s.file_path, s.name, s.description, s.content, s.updated_at
		FROM skills s
		JOIN skills_fts f ON f.rowid = s.id
		WHERE skills_fts MATCH ?
		ORDER BY rank LIMIT ?`, ftsQuery, limit)
}

func (s *Store) querySkills(q string, args ...any) ([]SkillInfo, error) {
	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []SkillInfo
	for rows.Next() {
		var sk SkillInfo
		if err := rows.Scan(&sk.ID, &sk.FilePath, &sk.Name, &sk.Description, &sk.Content, &sk.UpdatedAt); err != nil {
			continue
		}
		results = append(results, sk)
	}
	return results, nil
}

// ClaudeConfigInfo holds a single CLAUDE.md record from the index.
type ClaudeConfigInfo struct {
	ID        int    `json:"id"`
	Repo      string `json:"repo"`
	FilePath  string `json:"file_path"`
	Content   string `json:"content"`
	UpdatedAt string `json:"updated_at"`
}

// IngestClaudeConfigs discovers every repo under the configured
// workspace roots (and session_meta) and ingests its CLAUDE.md file.
// Also checks ~/.claude/CLAUDE.md and ~/CLAUDE.md.
func (s *Store) IngestClaudeConfigs() error {

	roots := s.knownRepoRootsLocked()
	indexed, onDisk := 0, 0
	for _, rr := range roots {
		claudePath := filepath.Join(rr.root, "CLAUDE.md")
		if _, err := os.Stat(claudePath); err != nil {
			continue
		}
		onDisk++
		if err := s.ingestClaudeConfigFile(claudePath, rr.repo); err != nil && !os.IsNotExist(err) {
			slog.Error("ingest claude config failed", "file", claudePath, "err", err)
			continue
		}
		indexed++
	}

	// Also check global CLAUDE.md in every configured Claude home plus ~/CLAUDE.md.
	var defaultClaudeHome string
	var extras []struct{ path, repo string }
	seenExtra := map[string]bool{}
	addExtra := func(path, repo string) {
		c := filepath.Clean(path)
		if seenExtra[c] {
			return
		}
		seenExtra[c] = true
		extras = append(extras, struct{ path, repo string }{c, repo})
	}
	if homeDir, err := EffectiveHome(); err == nil && homeDir != "" {
		defaultClaudeHome = filepath.Join(homeDir, ".claude")
	}
	for _, ch := range s.claudeHomesList() {
		addExtra(filepath.Join(ch, "CLAUDE.md"), claudeConfigRepoLabel(ch, defaultClaudeHome))
	}
	if homeDir, err := EffectiveHome(); err == nil && homeDir != "" {
		addExtra(filepath.Join(homeDir, "CLAUDE.md"), "home")
	}
	for _, extra := range extras {
		if _, err := os.Stat(extra.path); err != nil {
			continue
		}
		onDisk++
		if err := s.ingestClaudeConfigFile(extra.path, extra.repo); err != nil && !os.IsNotExist(err) {
			slog.Error("ingest claude config failed", "file", extra.path, "err", err)
			continue
		}
		indexed++
	}

	s.recordBackfillStatus("claude_configs", indexed, onDisk)
	slog.Info("ingested claude configs", "indexed", indexed, "on_disk", onDisk)
	return nil
}

type repoRoot struct {
	root string
	repo string
}

// BackfillStatus summarises the most recent backfill pass for a single
// repo-level stream. files_on_disk counts artefacts discovered on disk
// across all workspace roots; files_indexed counts how many of those
// actually landed in the index. A non-zero drift (on_disk - indexed)
// indicates partial coverage — typically an unreadable file, a parse
// error, or an empty source.
type BackfillStatus struct {
	Stream       string `json:"stream"`
	LastBackfill string `json:"last_backfill"`
	FilesIndexed int    `json:"files_indexed"`
	FilesOnDisk  int    `json:"files_on_disk"`
}

// Drift returns files_on_disk - files_indexed. Zero means full coverage.
func (b BackfillStatus) Drift() int { return b.FilesOnDisk - b.FilesIndexed }

// recordBackfillStatus upserts a row into ingest_status.
func (s *Store) recordBackfillStatus(stream string, indexed, onDisk int) {
	_, err := s.writeDB.Exec(`
		INSERT INTO ingest_status (stream, last_backfill, files_indexed, files_on_disk)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(stream) DO UPDATE SET
			last_backfill = excluded.last_backfill,
			files_indexed = excluded.files_indexed,
			files_on_disk = excluded.files_on_disk
	`, stream, time.Now().UTC().Format(time.RFC3339), indexed, onDisk)
	if err != nil {
		slog.Warn("record backfill status failed", "stream", stream, "err", err)
	}
}

// BackfillStatuses returns the latest backfill status for every
// repo-level stream, ordered by stream name. Streams that have never
// run a backfill are omitted.
func (s *Store) BackfillStatuses() []BackfillStatus {

	rows, err := s.readDB.Query(`
		SELECT stream, last_backfill, files_indexed, files_on_disk
		FROM ingest_status
		ORDER BY stream
	`)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []BackfillStatus
	for rows.Next() {
		var b BackfillStatus
		if err := rows.Scan(&b.Stream, &b.LastBackfill, &b.FilesIndexed, &b.FilesOnDisk); err == nil {
			out = append(out, b)
		}
	}
	return out
}

// knownRepoRoots returns deduplicated repo roots from the union of
// (a) the configured workspace roots walked for .git entries, and
// (b) session_meta.cwd resolved via findRepoRoot. Either source alone
// would be incomplete: workspace-walk misses repos that live outside
// the configured roots, session_meta misses repos that haven't been
// touched by a Claude Code session. The union self-heals both.
//
// This is the single choke point for repo-level ingest discovery —
// every repo-level stream (targets, audit logs, plans, CLAUDE.md, CI
// watchers) flows through here, so extending coverage cascades to
// every stream at once.
func (s *Store) knownRepoRoots() []repoRoot {
	s.rootsMu.RLock()
	defer s.rootsMu.RUnlock()
	return s.knownRepoRootsLocked()
}

// knownRepoRootsLocked is the shared implementation. Caller must hold
// s.rootsMu for read or write.
func (s *Store) knownRepoRootsLocked() []repoRoot {
	seen := map[string]bool{}
	var roots []repoRoot

	// 1. Workspace-root discovery via filesystem walk. Workspace roots
	// must be configured explicitly via SetWorkspaceRoots (production
	// does this from ~/.mnemo/config.json with a sensible default);
	// no implicit walk, so tests stay isolated.
	for _, root := range discoverRepos(s.workspaceRoots, s.IsExcluded) {
		if seen[root] {
			continue
		}
		seen[root] = true
		repo := extractRepo(root)
		if repo == "" {
			repo = repoNameFromPath(root)
		}
		roots = append(roots, repoRoot{root: root, repo: repo})
	}

	// 2. session_meta.cwd → findRepoRoot. Captures repos outside any
	// configured workspace root (e.g., transient clones in /tmp).
	rows, err := s.readDB.Query("SELECT DISTINCT cwd FROM session_meta WHERE cwd != ''")
	if err != nil {
		return roots
	}
	defer rows.Close()

	for rows.Next() {
		var cwd string
		if rows.Scan(&cwd) != nil {
			continue
		}
		root := findRepoRoot(cwd)
		if root == "" || seen[root] {
			continue
		}
		seen[root] = true
		repo := extractRepo(cwd)
		if repo == "" {
			repo = repoNameFromPath(root)
		}
		roots = append(roots, repoRoot{root: root, repo: repo})
	}
	return roots
}

// findRepoRoot walks up from dir to find the nearest directory containing .git.
// Returns "" if no .git ancestor is found.
func findRepoRoot(dir string) string {
	dir = filepath.Clean(dir)
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

// ingestClaudeConfigFile ingests a single CLAUDE.md file.
func (s *Store) ingestClaudeConfigFile(path, repo string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			s.writeDB.Exec("DELETE FROM claude_configs WHERE file_path = ?", path)
			return nil
		}
		return err
	}

	content := string(data)
	now := time.Now().Format(time.RFC3339)

	_, err = s.writeDB.Exec(`
		INSERT INTO claude_configs (repo, file_path, content, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(file_path) DO UPDATE SET
			repo = excluded.repo,
			content = excluded.content,
			updated_at = excluded.updated_at
	`, repo, path, content, now)
	return err
}

// SearchClaudeConfigs searches across all indexed CLAUDE.md files.
func (s *Store) SearchClaudeConfigs(query string, repo string, limit int) ([]ClaudeConfigInfo, error) {

	if limit <= 0 {
		limit = 20
	}

	var q string
	var args []any

	if query != "" {
		ftsQuery := relaxQuery(query)
		q = `SELECT c.id, c.repo, c.file_path, c.content, c.updated_at
			FROM claude_configs c
			JOIN claude_configs_fts f ON f.rowid = c.id
			WHERE claude_configs_fts MATCH ?`
		args = []any{ftsQuery}
		if repo != "" {
			q += " AND c.repo LIKE ?"
			args = append(args, "%"+repo+"%")
		}
		q += " ORDER BY rank LIMIT ?"
		args = append(args, limit)
	} else {
		q = `SELECT id, repo, file_path, content, updated_at FROM claude_configs`
		if repo != "" {
			q += " WHERE repo LIKE ?"
			args = append(args, "%"+repo+"%")
		}
		q += " ORDER BY updated_at DESC LIMIT ?"
		args = append(args, limit)
	}

	return s.queryClaudeConfigs(q, args...)
}

func (s *Store) queryClaudeConfigs(q string, args ...any) ([]ClaudeConfigInfo, error) {
	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []ClaudeConfigInfo
	for rows.Next() {
		var c ClaudeConfigInfo
		if err := rows.Scan(&c.ID, &c.Repo, &c.FilePath, &c.Content, &c.UpdatedAt); err != nil {
			continue
		}
		results = append(results, c)
	}
	return results, nil
}

// AuditEntryInfo holds a single audit log entry from the index.
type AuditEntryInfo struct {
	ID       int    `json:"id"`
	Repo     string `json:"repo"`
	FilePath string `json:"file_path"`
	Date     string `json:"date"`
	Skill    string `json:"skill"`
	Version  string `json:"version"`
	Summary  string `json:"summary"`
	RawText  string `json:"raw_text"`
}

// TargetInfo holds a single convergence target from a docs/targets.md file.
type TargetInfo struct {
	ID          int     `json:"id"`
	Repo        string  `json:"repo"`
	FilePath    string  `json:"file_path"`
	TargetID    string  `json:"target_id"`
	Name        string  `json:"name"`
	Status      string  `json:"status"`
	Weight      float64 `json:"weight"`
	Description string  `json:"description"`
	RawText     string  `json:"raw_text"`
}

// PlanInfo holds a single indexed plan file.
type PlanInfo struct {
	ID        int    `json:"id"`
	Repo      string `json:"repo"`
	FilePath  string `json:"file_path"`
	Phase     string `json:"phase"`
	Content   string `json:"content"`
	UpdatedAt string `json:"updated_at"`
}

// versionPattern matches version strings like v1.2.3.
var versionPattern = regexp.MustCompile(`v\d+\.\d+\.\d+`)

// parseAuditLogEntries parses a docs/audit-log.md file into individual entries.
// Each ## heading starts a new entry. The first word after ## is the date;
// skill follows a — or / separator; version matches vN.N.N.
func parseAuditLogEntries(content string) []AuditEntryInfo {
	var entries []AuditEntryInfo
	lines := strings.Split(content, "\n")

	var current *AuditEntryInfo
	var rawLines []string

	flush := func() {
		if current != nil {
			current.RawText = strings.TrimSpace(strings.Join(rawLines, "\n"))
			// Use the heading line as summary if no body lines.
			if current.Summary == "" {
				current.Summary = current.RawText
			}
			entries = append(entries, *current)
			current = nil
			rawLines = nil
		}
	}

	for _, line := range lines {
		if strings.HasPrefix(line, "## ") {
			flush()
			heading := strings.TrimPrefix(line, "## ")
			entry := AuditEntryInfo{}

			// Parse date: first word.
			fields := strings.Fields(heading)
			if len(fields) > 0 {
				entry.Date = fields[0]
			}

			// Parse skill: look for — or / after the date.
			// Format: "DATE — /skill vN.N.N" or "DATE — skill description"
			rest := strings.TrimSpace(strings.TrimPrefix(heading, entry.Date))
			rest = strings.TrimPrefix(rest, "—")
			rest = strings.TrimSpace(rest)
			// Strip leading slash if present (skill name indicator).
			if strings.HasPrefix(rest, "/") {
				rest = rest[1:]
				// First word after / is the skill.
				skillFields := strings.Fields(rest)
				if len(skillFields) > 0 {
					entry.Skill = skillFields[0]
				}
			} else if rest != "" {
				// No slash — use first word as skill.
				skillFields := strings.Fields(rest)
				if len(skillFields) > 0 {
					entry.Skill = skillFields[0]
				}
			}

			// Parse version: find vN.N.N in the heading.
			if m := versionPattern.FindString(heading); m != "" {
				entry.Version = m
			}

			// Use the full heading (after ##) as the initial summary.
			entry.Summary = heading

			current = &entry
			rawLines = []string{line}
		} else if current != nil {
			rawLines = append(rawLines, line)
		}
	}
	flush()
	return entries
}

// IngestAuditLogs scans all repo roots discovered from session_meta and
// ingests any docs/audit-log.md files found. Audit logs change rarely so
// startup-only ingest is sufficient; no file watcher is set up.
func (s *Store) IngestAuditLogs() error {

	roots := s.knownRepoRootsLocked()
	indexed, onDisk := 0, 0
	for _, rr := range roots {
		auditPath := filepath.Join(rr.root, "docs", "audit-log.md")
		if _, err := os.Stat(auditPath); err != nil {
			continue
		}
		onDisk++

		// Prefer the two-segment repoNameFromPath for audit logs — the
		// existing audit_entries schema uses "org/repo" rather than the
		// bare basename that extractRepo returns.
		repo := repoNameFromPath(rr.root)
		if err := s.ingestAuditLogFile(auditPath, repo); err != nil {
			slog.Error("ingest audit log failed", "file", auditPath, "err", err)
			continue
		}
		indexed++
	}
	s.recordBackfillStatus("audit", indexed, onDisk)
	slog.Info("ingested audit logs", "indexed", indexed, "on_disk", onDisk)
	return nil
}

// repoNameFromPath returns a "org/repo" style name from a filesystem path,
// taking the last two non-empty path components.
func repoNameFromPath(path string) string {
	parts := strings.Split(filepath.Clean(path), string(filepath.Separator))
	// Remove empty segments.
	var nonempty []string
	for _, p := range parts {
		if p != "" {
			nonempty = append(nonempty, p)
		}
	}
	if len(nonempty) >= 2 {
		return nonempty[len(nonempty)-2] + "/" + nonempty[len(nonempty)-1]
	}
	if len(nonempty) == 1 {
		return nonempty[0]
	}
	return path
}

// ingestAuditLogFile ingests a single audit log file.
func (s *Store) ingestAuditLogFile(path, repo string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			_, _ = s.writeDB.Exec("DELETE FROM audit_entries WHERE file_path = ?", path)
			return nil
		}
		return err
	}

	entries := parseAuditLogEntries(string(data))

	// Full replace: delete existing entries for this file, then insert fresh.
	if _, err := s.writeDB.Exec("DELETE FROM audit_entries WHERE file_path = ?", path); err != nil {
		return fmt.Errorf("delete old audit entries: %w", err)
	}

	for _, e := range entries {
		_, err := s.writeDB.Exec(`
			INSERT OR IGNORE INTO audit_entries (repo, file_path, date, skill, version, summary, raw_text)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`, repo, path, e.Date, e.Skill, e.Version, e.Summary, e.RawText)
		if err != nil {
			slog.Error("insert audit entry failed", "file", path, "date", e.Date, "err", err)
		}
	}
	return nil
}

// SearchAuditLogs searches across all indexed audit log entries.
func (s *Store) SearchAuditLogs(query string, repo string, skill string, limit int) ([]AuditEntryInfo, error) {

	if limit <= 0 {
		limit = 20
	}

	if query != "" {
		ftsQuery := relaxQuery(query)
		q := `SELECT ae.id, ae.repo, ae.file_path, ae.date, ae.skill, ae.version, ae.summary, ae.raw_text
			FROM audit_entries ae
			JOIN audit_entries_fts f ON f.rowid = ae.id
			WHERE audit_entries_fts MATCH ?`
		args := []any{ftsQuery}
		if repo != "" {
			q += " AND ae.repo LIKE ?"
			args = append(args, "%"+repo+"%")
		}
		if skill != "" {
			q += " AND ae.skill = ?"
			args = append(args, skill)
		}
		q += " ORDER BY rank LIMIT ?"
		args = append(args, limit)
		return s.queryAuditEntries(q, args...)
	}

	// No query — list with optional filters.
	where := []string{"1=1"}
	var args []any
	if repo != "" {
		where = append(where, "repo LIKE ?")
		args = append(args, "%"+repo+"%")
	}
	if skill != "" {
		where = append(where, "skill = ?")
		args = append(args, skill)
	}
	q := `SELECT id, repo, file_path, date, skill, version, summary, raw_text
		FROM audit_entries WHERE ` + strings.Join(where, " AND ") + ` ORDER BY date DESC LIMIT ?`
	args = append(args, limit)
	return s.queryAuditEntries(q, args...)
}

func (s *Store) queryAuditEntries(q string, args ...any) ([]AuditEntryInfo, error) {
	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []AuditEntryInfo
	for rows.Next() {
		var e AuditEntryInfo
		if err := rows.Scan(&e.ID, &e.Repo, &e.FilePath, &e.Date, &e.Skill,
			&e.Version, &e.Summary, &e.RawText); err != nil {
			continue
		}
		results = append(results, e)
	}
	return results, nil
}

// targetHeading matches a ### 🎯TN or ### 🎯TN.N heading line.
var targetHeading = regexp.MustCompile(`^### (🎯T[\d]+(?:\.[\d]+)*)\s*(.*)$`)

// parseTargetsFile parses a docs/targets.md file and returns all targets found.
func parseTargetsFile(repo, filePath string, data []byte) []TargetInfo {
	lines := strings.Split(string(data), "\n")
	var targets []TargetInfo
	var cur *TargetInfo
	var rawLines []string

	flush := func() {
		if cur == nil {
			return
		}
		cur.RawText = strings.TrimSpace(strings.Join(rawLines, "\n"))
		targets = append(targets, *cur)
		cur = nil
		rawLines = nil
	}

	for _, line := range lines {
		if m := targetHeading.FindStringSubmatch(line); m != nil {
			flush()
			cur = &TargetInfo{
				Repo:     repo,
				FilePath: filePath,
				TargetID: m[1],
				Name:     strings.TrimSpace(m[2]),
			}
			rawLines = []string{line}
			continue
		}
		if cur != nil {
			// Check for next ### heading (non-target) to end the block.
			if strings.HasPrefix(line, "### ") {
				flush()
				continue
			}
			rawLines = append(rawLines, line)
			// Parse metadata lines.
			if strings.HasPrefix(line, "- **Status**:") {
				cur.Status = strings.TrimSpace(strings.TrimPrefix(line, "- **Status**:"))
			} else if strings.HasPrefix(line, "- **Weight**:") {
				wStr := strings.TrimSpace(strings.TrimPrefix(line, "- **Weight**:"))
				var w float64
				fmt.Sscanf(wStr, "%f", &w)
				cur.Weight = w
			}
		}
	}
	flush()

	// Extract description: first non-empty, non-metadata paragraph after the metadata lines.
	for i := range targets {
		t := &targets[i]
		bodyLines := strings.Split(t.RawText, "\n")
		// Skip the heading line and metadata lines.
		inMeta := true
		var descLines []string
		for _, l := range bodyLines[1:] {
			trimmed := strings.TrimSpace(l)
			if inMeta {
				if strings.HasPrefix(trimmed, "- **") || trimmed == "" {
					continue
				}
				inMeta = false
			}
			if trimmed == "" && len(descLines) > 0 {
				break
			}
			if trimmed != "" {
				descLines = append(descLines, trimmed)
			}
		}
		t.Description = strings.Join(descLines, " ")
	}

	return targets
}

// IngestTargets discovers every repo under the configured workspace
// roots (and session_meta) and ingests its docs/targets.md file. Runs
// at startup; realtime updates flow through Watch().
func (s *Store) IngestTargets() error {

	roots := s.knownRepoRootsLocked()
	indexed, onDisk, targetCount := 0, 0, 0
	for _, rr := range roots {
		targetsPath := filepath.Join(rr.root, "docs", "targets.md")
		data, err := os.ReadFile(targetsPath)
		if err != nil {
			if !os.IsNotExist(err) {
				slog.Warn("cannot read targets.md", "path", targetsPath, "err", err)
			}
			continue
		}
		onDisk++

		repo := rr.repo
		if repo == "" {
			repo = filepath.Base(rr.root)
		}

		parsed := parseTargetsFile(repo, targetsPath, data)
		if len(parsed) == 0 {
			continue
		}

		// Delete existing targets for this file and re-insert.
		if _, err := s.writeDB.Exec("DELETE FROM targets WHERE file_path = ?", targetsPath); err != nil {
			slog.Warn("delete targets failed", "path", targetsPath, "err", err)
			continue
		}
		inserted := false
		for _, t := range parsed {
			_, err := s.writeDB.Exec(`
				INSERT INTO targets (repo, file_path, target_id, name, status, weight, description, raw_text)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(file_path, target_id) DO UPDATE SET
					repo = excluded.repo,
					name = excluded.name,
					status = excluded.status,
					weight = excluded.weight,
					description = excluded.description,
					raw_text = excluded.raw_text
			`, t.Repo, t.FilePath, t.TargetID, t.Name, t.Status, t.Weight, t.Description, t.RawText)
			if err != nil {
				slog.Warn("insert target failed", "target_id", t.TargetID, "err", err)
				continue
			}
			targetCount++
			inserted = true
		}
		if inserted {
			indexed++
		}
	}
	s.recordBackfillStatus("targets", indexed, onDisk)
	slog.Info("ingested targets", "files", indexed, "on_disk", onDisk, "rows", targetCount)
	return nil
}

// ingestTargetFile ingests a single targets.md file (acquires write lock).
func (s *Store) ingestTargetFile(path, repo string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			s.writeDB.Exec("DELETE FROM targets WHERE file_path = ?", path)
			return nil
		}
		return err
	}

	parsed := parseTargetsFile(repo, path, data)

	if _, err := s.writeDB.Exec("DELETE FROM targets WHERE file_path = ?", path); err != nil {
		return fmt.Errorf("delete targets: %w", err)
	}
	for _, t := range parsed {
		if _, err := s.writeDB.Exec(`
			INSERT INTO targets (repo, file_path, target_id, name, status, weight, description, raw_text)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(file_path, target_id) DO UPDATE SET
				repo = excluded.repo,
				name = excluded.name,
				status = excluded.status,
				weight = excluded.weight,
				description = excluded.description,
				raw_text = excluded.raw_text
		`, t.Repo, t.FilePath, t.TargetID, t.Name, t.Status, t.Weight, t.Description, t.RawText); err != nil {
			slog.Warn("insert target failed", "target_id", t.TargetID, "err", err)
		}
	}
	return nil
}

// SearchTargets searches across indexed convergence targets.
func (s *Store) SearchTargets(query string, repo string, status string, limit int) ([]TargetInfo, error) {

	if limit <= 0 {
		limit = 20
	}

	var q string
	var args []any

	if query != "" {
		ftsQuery := relaxQuery(query)
		q = `SELECT t.id, t.repo, t.file_path, t.target_id, t.name, t.status, t.weight, t.description, t.raw_text
			FROM targets t
			JOIN targets_fts f ON f.rowid = t.id
			WHERE targets_fts MATCH ?`
		args = []any{ftsQuery}
		if repo != "" {
			q += " AND t.repo LIKE ?"
			args = append(args, "%"+repo+"%")
		}
		if status != "" {
			q += " AND t.status = ?"
			args = append(args, status)
		}
		q += " ORDER BY rank LIMIT ?"
		args = append(args, limit)
	} else {
		where := []string{"1=1"}
		if repo != "" {
			where = append(where, "repo LIKE ?")
			args = append(args, "%"+repo+"%")
		}
		if status != "" {
			where = append(where, "status = ?")
			args = append(args, status)
		}
		q = `SELECT id, repo, file_path, target_id, name, status, weight, description, raw_text
			FROM targets WHERE ` + strings.Join(where, " AND ") + ` ORDER BY weight DESC, target_id LIMIT ?`
		args = append(args, limit)
	}

	return s.queryTargets(q, args...)
}

func (s *Store) queryTargets(q string, args ...any) ([]TargetInfo, error) {
	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []TargetInfo
	for rows.Next() {
		var t TargetInfo
		if err := rows.Scan(&t.ID, &t.Repo, &t.FilePath, &t.TargetID, &t.Name,
			&t.Status, &t.Weight, &t.Description, &t.RawText); err != nil {
			continue
		}
		results = append(results, t)
	}
	return results, nil
}

// IngestPlans scans .planning/ directories in all known repos and indexes them.
// Plans change during active GSD work but are read-heavy, so startup-only
// ingestion is sufficient — no realtime watch is registered.
func (s *Store) IngestPlans() error {

	roots := s.knownRepoRootsLocked()
	indexed, onDisk := 0, 0
	reposWithPlans := 0
	for _, rr := range roots {
		planningDir := filepath.Join(rr.root, ".planning")
		if _, err := os.Stat(planningDir); err != nil {
			continue
		}
		reposWithPlans++
		repo := rr.repo
		if repo == "" {
			repo = extractRepo(rr.root)
		}

		// Walk all .md files under .planning/
		if err := filepath.Walk(planningDir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			if strings.ToLower(filepath.Ext(path)) != ".md" {
				return nil
			}
			onDisk++
			if err2 := s.ingestPlanFile(path, repo, planningDir); err2 != nil {
				slog.Error("ingest plan failed", "file", path, "err", err2)
				return nil
			}
			indexed++
			return nil
		}); err != nil {
			slog.Error("walk planning dir failed", "dir", planningDir, "err", err)
		}
	}
	s.recordBackfillStatus("plans", indexed, onDisk)
	slog.Info("ingested plans", "files", indexed, "on_disk", onDisk, "repos", reposWithPlans)
	return nil
}

// ingestPlanFile ingests a single plan file.
func (s *Store) ingestPlanFile(path, repo, planningDir string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			s.writeDB.Exec("DELETE FROM plans WHERE file_path = ?", path)
			return nil
		}
		return err
	}

	// Derive phase from the relative path under .planning/.
	// e.g. .planning/phase-3/PLAN.md → "3"
	//      .planning/milestone-v2/phase-1/PLAN.md → "v2/1"
	//      .planning/PLAN.md → ""
	rel, err := filepath.Rel(planningDir, path)
	if err != nil {
		rel = ""
	}
	phase := extractPlanPhase(rel)

	now := time.Now().Format(time.RFC3339)
	_, err = s.writeDB.Exec(`
		INSERT INTO plans (repo, file_path, phase, content, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(file_path) DO UPDATE SET
			repo = excluded.repo,
			phase = excluded.phase,
			content = excluded.content,
			updated_at = excluded.updated_at
	`, repo, path, phase, string(data), now)
	return err
}

// extractPlanPhase derives a short phase identifier from a path relative to .planning/.
// Examples:
//
//	"PLAN.md"                        → ""
//	"phase-3/PLAN.md"                → "3"
//	"milestone-v2/phase-1/PLAN.md"   → "v2/1"
//	"codebase/overview.md"           → "codebase"
func extractPlanPhase(rel string) string {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	// Drop the filename component.
	if len(parts) <= 1 {
		return ""
	}
	dirs := parts[:len(parts)-1]

	var segments []string
	for _, d := range dirs {
		// Strip common prefixes: "phase-", "milestone-" to get the identifier.
		lower := strings.ToLower(d)
		for _, prefix := range []string{"phase-", "milestone-"} {
			if strings.HasPrefix(lower, prefix) {
				d = d[len(prefix):]
				break
			}
		}
		segments = append(segments, d)
	}
	return strings.Join(segments, "/")
}

// SearchPlans searches across all indexed plan files.
func (s *Store) SearchPlans(query string, repo string, limit int) ([]PlanInfo, error) {

	if limit <= 0 {
		limit = 20
	}

	if query == "" {
		q := `SELECT id, repo, file_path, phase, content, updated_at FROM plans`
		var args []any
		if repo != "" {
			q += ` WHERE repo LIKE ?`
			args = append(args, "%"+repo+"%")
		}
		q += ` ORDER BY updated_at DESC LIMIT ?`
		args = append(args, limit)
		return s.queryPlans(q, args...)
	}

	ftsQuery := relaxQuery(query)
	q := `SELECT p.id, p.repo, p.file_path, p.phase, p.content, p.updated_at
		FROM plans p
		JOIN plans_fts f ON f.rowid = p.id
		WHERE plans_fts MATCH ?`
	args := []any{ftsQuery}
	if repo != "" {
		q += ` AND p.repo LIKE ?`
		args = append(args, "%"+repo+"%")
	}
	q += ` ORDER BY rank LIMIT ?`
	args = append(args, limit)
	return s.queryPlans(q, args...)
}

func (s *Store) queryPlans(q string, args ...any) ([]PlanInfo, error) {
	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []PlanInfo
	for rows.Next() {
		var p PlanInfo
		if err := rows.Scan(&p.ID, &p.Repo, &p.FilePath, &p.Phase, &p.Content, &p.UpdatedAt); err != nil {
			continue
		}
		results = append(results, p)
	}
	return results, nil
}

// CIRun holds a single CI run record from the index.
type CIRun struct {
	ID          int    `json:"id"`
	Repo        string `json:"repo"`
	RunID       int64  `json:"run_id"`
	Workflow    string `json:"workflow"`
	Branch      string `json:"branch,omitempty"`
	CommitSHA   string `json:"commit_sha,omitempty"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion,omitempty"`
	StartedAt   string `json:"started_at,omitempty"`
	CompletedAt string `json:"completed_at,omitempty"`
	LogSummary  string `json:"log_summary,omitempty"`
	URL         string `json:"url,omitempty"`
}

// ChainLink holds a single entry in a session chain.
type ChainLink struct {
	SessionID  string `json:"session_id"`
	Project    string `json:"project"`
	FirstMsg   string `json:"first_msg"`
	LastMsg    string `json:"last_msg"`
	Topic      string `json:"topic,omitempty"`
	Repo       string `json:"repo,omitempty"`
	Confidence string `json:"confidence,omitempty"` // "high", "medium", or "" for the tail
	GapMs      int64  `json:"gap_ms,omitempty"`
}

// DecisionInfo holds a single detected decision record.
type DecisionInfo struct {
	ID               int    `json:"id"`
	SessionID        string `json:"session_id"`
	ProposalText     string `json:"proposal_text"`
	ConfirmationText string `json:"confirmation_text"`
	Repo             string `json:"repo,omitempty"`
	Timestamp        string `json:"timestamp"`
}

// SearchDecisions searches the decisions table by keyword with optional repo and days filters.
func (s *Store) SearchDecisions(query string, repo string, days int, limit int) ([]DecisionInfo, error) {

	if limit <= 0 {
		limit = 20
	}
	if days <= 0 {
		days = 30
	}

	var q string
	var args []any
	cutoff := fmt.Sprintf("datetime('now', '-%d days')", days)

	if query != "" {
		ftsQuery := relaxQuery(query)
		q = `SELECT d.id, d.session_id, d.proposal_text, d.confirmation_text, d.repo, d.timestamp
			FROM decisions d
			JOIN decisions_fts f ON f.rowid = d.id
			WHERE decisions_fts MATCH ?`
		args = append(args, ftsQuery)
		q += ` AND d.timestamp >= ` + cutoff
		if repo != "" {
			q += ` AND d.repo LIKE ?`
			args = append(args, "%"+repo+"%")
		}
		q += ` ORDER BY rank LIMIT ?`
	} else {
		q = `SELECT id, session_id, proposal_text, confirmation_text, repo, timestamp
			FROM decisions WHERE timestamp >= ` + cutoff
		if repo != "" {
			q += ` AND repo LIKE ?`
			args = append(args, "%"+repo+"%")
		}
		q += ` ORDER BY timestamp DESC LIMIT ?`
	}
	args = append(args, limit)

	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []DecisionInfo
	for rows.Next() {
		var d DecisionInfo
		if err := rows.Scan(&d.ID, &d.SessionID, &d.ProposalText, &d.ConfirmationText, &d.Repo, &d.Timestamp); err != nil {
			continue
		}
		results = append(results, d)
	}
	return results, nil
}

// ReworkAttempt is one compaction span that touched a given target,
// indicating a prior work or rework cycle. Returned by ReworkHistory.
type ReworkAttempt struct {
	SessionID   string `json:"session_id"`
	GeneratedAt string `json:"generated_at"`
	Repo        string `json:"repo,omitempty"`
	// Progress is the targets_progressed note for this target, if present.
	Progress string `json:"progress,omitempty"`
	// Summary is the compaction's prose abstract.
	Summary string `json:"summary,omitempty"`
	// OpenThreads lists unresolved items recorded in the span.
	OpenThreads []string `json:"open_threads,omitempty"`
}

// ReworkHistory returns compaction spans that actively worked on targetID,
// ordered most-recent first. A span qualifies when targetID appears in
// targets_active or targets_progressed. Optional repo filter is a substring
// match against session_meta.repo.
func (s *Store) ReworkHistory(targetID string, repo string, limit int) ([]ReworkAttempt, error) {

	if limit <= 0 {
		limit = 20
	}

	// Use a LIKE pre-filter on payload_json for speed (target IDs are
	// short alphanumeric tokens), then verify membership precisely via
	// json_each in a CASE expression to avoid false positives from
	// substring collisions (e.g. "T1" matching "T10").
	like := `%"` + targetID + `"%`
	q := `
		SELECT c.session_id, c.generated_at, COALESCE(sm.repo, ''), c.payload_json, c.summary
		FROM compactions c
		LEFT JOIN session_meta sm ON sm.session_id = c.session_id
		WHERE c.payload_json LIKE ?`
	args := []any{like}
	if repo != "" {
		q += ` AND sm.repo LIKE ?`
		args = append(args, "%"+repo+"%")
	}
	q += ` ORDER BY c.generated_at DESC, c.id DESC LIMIT ?`
	args = append(args, limit*5) // over-fetch to allow post-filter

	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("rework history query: %w", err)
	}
	defer rows.Close()

	var out []ReworkAttempt
	for rows.Next() && len(out) < limit {
		var sessionID, generatedAt, repoVal, payloadJSON, summary string
		if err := rows.Scan(&sessionID, &generatedAt, &repoVal, &payloadJSON, &summary); err != nil {
			continue
		}
		// Decode payload to verify precise membership and extract fields.
		var payload struct {
			TargetsActive     []string          `json:"targets_active"`
			Targets           []string          `json:"targets"`
			TargetsProgressed map[string]string `json:"targets_progressed"`
			OpenThreads       []string          `json:"open_threads"`
		}
		if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
			continue
		}
		active := payload.TargetsActive
		if len(active) == 0 {
			active = payload.Targets
		}
		found := false
		for _, id := range active {
			if id == targetID {
				found = true
				break
			}
		}
		if !found {
			if _, ok := payload.TargetsProgressed[targetID]; ok {
				found = true
			}
		}
		if !found {
			continue
		}
		attempt := ReworkAttempt{
			SessionID:   sessionID,
			GeneratedAt: generatedAt,
			Repo:        repoVal,
			Summary:     summary,
			OpenThreads: payload.OpenThreads,
		}
		if note, ok := payload.TargetsProgressed[targetID]; ok {
			attempt.Progress = note
		}
		out = append(out, attempt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rework history scan: %w", err)
	}
	return out, nil
}

// proposalPhrases are patterns that indicate an assistant is proposing a course of action.
var proposalPhrases = []string{
	"i'll ", "i will ", "let me ", "i propose ", "i suggest ", "should we ",
	"i recommend ", "the approach is ", "i'm going to ", "i am going to ",
	"my plan is ", "here's what i'll ", "here's my plan", "the plan is ",
	"i intend to ", "we should ", "i'd like to ",
}

// confirmationPhrases are patterns that indicate a user is confirming a proposal.
var confirmationPhrases = []string{
	"yes", "yeah", "yep", "go ahead", "sounds good", "perfect", "do it",
	"approved", "lgtm", "looks good", "that works", "correct", "right",
	"exactly", "proceed", "ship it", "merge it", "ok", "okay", "sure",
	"great", "good", "please do", "please proceed", "make it so",
	"sounds right", "agreed", "agree", "done", "let's do it", "let's go",
}

// isProposal returns true if the assistant text contains a substantive proposal phrase.
func isProposal(text string) bool {
	lower := strings.ToLower(text)
	// Must be reasonably long to be substantive (not just a greeting).
	if len(text) < 50 {
		return false
	}
	for _, phrase := range proposalPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// isConfirmation returns true if the user text is a clear confirmation.
// Conservative: require the confirmation to be short and match closely.
func isConfirmation(text string) bool {
	// Strip common punctuation and whitespace for matching.
	trimmed := strings.TrimRight(strings.TrimSpace(strings.ToLower(text)), ".!?,")
	// Confirmation messages should be short (under 60 chars after trim).
	if len(trimmed) > 60 {
		return false
	}
	for _, phrase := range confirmationPhrases {
		if trimmed == phrase || strings.HasPrefix(trimmed, phrase+" ") || strings.HasSuffix(trimmed, " "+phrase) {
			return true
		}
	}
	return false
}

// detectDecisions scans consecutive assistant→user message pairs in a session
// and inserts detected proposal+confirmation pairs into the decisions table.
// Uses INSERT OR IGNORE so re-running on the same session is safe.
func detectDecisions(db *sql.DB, sessionID string, repo string) {
	// 🎯T92 incremental scan: the watcher calls this on every transcript
	// append, so re-scanning the whole session each time is O(all history)
	// per append — a multi-core busy-loop across many active sessions on a
	// large DB. Instead, resume from the per-session watermark and scan
	// only new messages. The watermark is the highest message id already
	// scanned; we start from it (inclusive) so a proposal that sat at the
	// boundary can still pair with a confirmation that just arrived. A
	// missing row (watermark 0) means "never scanned" → full first scan.
	var fromID int64
	_ = db.QueryRow(
		`SELECT scanned_through_id FROM decision_scan_state WHERE session_id = ?`,
		sessionID).Scan(&fromID)

	rows, err := db.Query(`
		SELECT id, role, mnemo_text(text, text_z), timestamp
		FROM messages
		WHERE session_id = ?
		  AND content_type = 'text'
		  AND is_noise = 0
		  AND id >= ?
		ORDER BY id ASC`, sessionID, fromID)
	if err != nil {
		return
	}
	defer rows.Close()

	type msg struct {
		id        int
		role      string
		text      string
		timestamp string
	}

	var msgs []msg
	var maxID int64
	for rows.Next() {
		var m msg
		if err := rows.Scan(&m.id, &m.role, &m.text, &m.timestamp); err != nil {
			continue
		}
		msgs = append(msgs, m)
		if int64(m.id) > maxID {
			maxID = int64(m.id)
		}
	}
	rows.Close()

	// Scan for assistant→user consecutive pairs.
	for i := 0; i+1 < len(msgs); i++ {
		a := msgs[i]
		u := msgs[i+1]
		if a.role != "assistant" || u.role != "user" {
			continue
		}
		if !isProposal(a.text) || !isConfirmation(u.text) {
			continue
		}
		// Truncate proposal text to avoid huge rows.
		proposal := a.text
		if len(proposal) > 2000 {
			proposal = proposal[:1997] + "..."
		}
		db.Exec(`
			INSERT OR IGNORE INTO decisions
				(session_id, proposal_msg_id, confirmation_msg_id, proposal_text, confirmation_text, repo, timestamp)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			sessionID, a.id, u.id, proposal, u.text, repo, u.timestamp)
	}

	// Advance the watermark so the next append rescans only new messages.
	// Record even when no pair was found — that is exactly the case the old
	// code mis-handled (a decision-less session was rescanned forever). We
	// store the last message id seen; the next scan resumes inclusively
	// from it (one-message overlap) to catch a pair spanning the boundary.
	if maxID >= fromID && len(msgs) > 0 {
		db.Exec(`
			INSERT INTO decision_scan_state (session_id, scanned_through_id, scanned_at)
			VALUES (?, ?, ?)
			ON CONFLICT(session_id) DO UPDATE SET
				scanned_through_id = excluded.scanned_through_id,
				scanned_at = excluded.scanned_at`,
			sessionID, maxID, time.Now().UTC().Format(time.RFC3339Nano))
	}
}

// ciRepos returns the "org/repo" identifiers the mirror streams may
// collect data for.
//
// The set is driven by agent-session discovery (🎯T117): mnemo is a
// session tracking tool, so it indexes the repos its sessions were
// actually connected to and never goes looking for repos on its own. A
// checkout mnemo has never seen a session in is not fetched, however
// plausibly it is laid out. This retires 🎯T17, which walked the
// workspace so an untouched project could still be polled — on a real
// machine that meant 70 of 147 repos were contacted purely because a
// directory existed.
//
// Within that set, identity comes from each checkout's origin remote,
// never from its path (🎯T116). session_meta.repo is itself derived by
// path regex, so it needs the same correction: a session in a worktree
// resolves to the parent repo, and a session in a directory that is not
// a GitHub checkout resolves to nothing and is dropped.
//
// Each checkout's remote is read through boundedFS (see fsbound.go): a
// .git/config that blocks in open(2) costs this pass its deadline, not
// the rest of the daemon's life, and the root is skipped while that
// read stays parked.
func (s *Store) ciRepos(ctx context.Context) ([]string, error) {
	sessionNames, err := s.sessionRepoNames()
	if err != nil || len(sessionNames) == 0 {
		return nil, nil
	}

	seen := map[string]bool{}
	var repos []string

	// Resolve the session-connected checkouts we can find on disk.
	// knownRepoRoots acquires rootsMu.RLock to read workspaceRoots; it
	// is used here only to locate roots, not to widen the set — the
	// sessionNames gate above is what bounds collection.
	resolved := map[string]bool{}
	for _, rr := range s.knownRepoRoots() {
		pathName := extractRepo(rr.root)
		if pathName == "" || !sessionNames[pathName] {
			continue
		}
		resolved[pathName] = true
		repo, err := boundedFS(ctx, "git-remote:"+rr.root, func() string {
			return resolveGitHubRepo(rr.root)
		})
		if err != nil {
			if errors.Is(err, errFSStillBlocked) {
				slog.Debug("mirror: skipping checkout whose remote read is still blocked",
					"root", rr.root)
				continue
			}
			return repos, err
		}
		if repo == "" || !strings.Contains(repo, "/") || seen[repo] {
			continue
		}
		seen[repo] = true
		repos = append(repos, repo)
	}

	// Session-connected repos with no checkout to inspect — a clone that
	// has since been deleted, or a directory that was never a git repo.
	// They stay in scope because a session did happen there, and there
	// is no local evidence to resolve them by; the 🎯T116 failure
	// backoff is what stops an impossible one being retried.
	for name := range sessionNames {
		if resolved[name] || seen[name] {
			continue
		}
		seen[name] = true
		repos = append(repos, name)
	}
	return repos, nil
}

// sessionRepoNames returns the distinct path-derived "org/repo" names
// mnemo has observed agent sessions in. This is the discovery signal
// that bounds all mirror collection (🎯T117).
func (s *Store) sessionRepoNames() (map[string]bool, error) {
	rows, err := s.readDB.Query(
		`SELECT DISTINCT repo FROM session_meta WHERE repo != '' AND repo LIKE '%/%'`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[string]bool{}
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			continue
		}
		names[r] = true
	}
	return names, rows.Err()
}

// SearchCI searches CI runs with optional FTS query, repo filter, conclusion filter, and recency window.
func (s *Store) SearchCI(query string, repo string, conclusion string, days int, limit int) ([]CIRun, error) {

	if limit <= 0 {
		limit = 20
	}
	if days <= 0 {
		days = 30
	}

	var q string
	var args []any

	if query == "" {
		q = `SELECT id, repo, run_id, workflow, COALESCE(branch,''), COALESCE(commit_sha,''),
		            status, COALESCE(conclusion,''), COALESCE(started_at,''), COALESCE(completed_at,''),
		            COALESCE(log_summary,''), COALESCE(url,'')
		     FROM ci_runs WHERE 1=1`
	} else {
		ftsQuery := relaxQuery(query)
		q = `SELECT c.id, c.repo, c.run_id, c.workflow, COALESCE(c.branch,''), COALESCE(c.commit_sha,''),
		            c.status, COALESCE(c.conclusion,''), COALESCE(c.started_at,''), COALESCE(c.completed_at,''),
		            COALESCE(c.log_summary,''), COALESCE(c.url,'')
		     FROM ci_runs c JOIN ci_runs_fts f ON f.rowid = c.id
		     WHERE ci_runs_fts MATCH ?`
		args = append(args, ftsQuery)
	}

	if repo != "" {
		if query == "" {
			q += ` AND repo LIKE ?`
		} else {
			q += ` AND c.repo LIKE ?`
		}
		args = append(args, "%"+repo+"%")
	}
	if conclusion != "" {
		if query == "" {
			q += ` AND conclusion = ?`
		} else {
			q += ` AND c.conclusion = ?`
		}
		args = append(args, conclusion)
	}
	if days > 0 {
		cutoff := fmt.Sprintf("datetime('now', '-%d days')", days)
		if query == "" {
			q += ` AND (started_at IS NULL OR started_at >= ` + cutoff + `)`
		} else {
			q += ` AND (c.started_at IS NULL OR c.started_at >= ` + cutoff + `)`
		}
	}
	if query == "" {
		q += ` ORDER BY started_at DESC LIMIT ?`
	} else {
		q += ` ORDER BY rank LIMIT ?`
	}
	args = append(args, limit)

	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []CIRun
	for rows.Next() {
		var r CIRun
		if err := rows.Scan(&r.ID, &r.Repo, &r.RunID, &r.Workflow, &r.Branch, &r.CommitSHA,
			&r.Status, &r.Conclusion, &r.StartedAt, &r.CompletedAt, &r.LogSummary, &r.URL); err != nil {
			continue
		}
		results = append(results, r)
	}
	return results, nil
}

// ghRunJSON matches the JSON output of `gh run list`.
type ghRunJSON struct {
	DatabaseID   int64  `json:"databaseId"`
	WorkflowName string `json:"workflowName"`
	HeadBranch   string `json:"headBranch"`
	HeadSHA      string `json:"headSha"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	CreatedAt    string `json:"createdAt"`
	UpdatedAt    string `json:"updatedAt"`
	URL          string `json:"url"`
}

// pollCIForRepo fetches and upserts CI runs for a single repo.
//
// 🎯T67: the gh subprocess calls (both `gh run list` and the per-
// failed-run `gh run view --log`) happen before the DB upsert section.
// Previously the function took a write lock before iterating runs
// and called fetchRunLog inside the loop, holding the lock across
// seconds of subprocess + HTTP latency per repo. Now logs are
// fetched first, then a short upsert-only section completes per repo.
func (s *Store) pollCIForRepo(ctx context.Context, ghPath, repo string) error {
	out, err := s.ghOutput(ctx, ghPath, "run", "list",
		"--repo", repo,
		"--json", "databaseId,workflowName,headBranch,headSha,status,conclusion,createdAt,updatedAt,url",
		"--limit", "20",
	)
	if err != nil {
		return fmt.Errorf("gh run list: %w", err)
	}

	var runs []ghRunJSON
	if err := json.Unmarshal(out, &runs); err != nil {
		return fmt.Errorf("parse gh output: %w", err)
	}

	// Fetch logs for failed runs BEFORE taking the write lock so the
	// compactor (and other readers) can make progress while we wait on
	// the gh subprocess. Order preserved so the subsequent upsert loop
	// keeps the runs/logSummaries arrays in step.
	logSummaries := make([]string, len(runs))
	for i, run := range runs {
		if run.Conclusion == "failure" {
			logSummaries[i], err = s.fetchRunLog(ctx, ghPath, repo, run.DatabaseID)
			if err != nil {
				return err
			}
		}
	}

	for i, run := range runs {
		_, err := s.writeDB.Exec(`
			INSERT INTO ci_runs (repo, run_id, workflow, branch, commit_sha, status, conclusion, started_at, completed_at, log_summary, url)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(run_id) DO UPDATE SET
				status = excluded.status,
				conclusion = excluded.conclusion,
				completed_at = excluded.completed_at,
				log_summary = COALESCE(excluded.log_summary, ci_runs.log_summary),
				updated_at = datetime('now')
		`, repo, run.DatabaseID, run.WorkflowName, run.HeadBranch, run.HeadSHA,
			run.Status, run.Conclusion, run.CreatedAt, run.UpdatedAt, logSummaries[i], run.URL)
		if err != nil {
			slog.Warn("upsert ci_run failed", "run_id", run.DatabaseID, "err", err)
		}
	}
	return nil
}

// fetchRunLog retrieves the last 50 lines of a failed run's log.
func (s *Store) fetchRunLog(ctx context.Context, ghPath, repo string, runID int64) (string, error) {
	cmd, err := backgroundcmd.GH(ctx, s.checkCredentialStore, ghPath, "run", "view",
		fmt.Sprintf("%d", runID),
		"--repo", repo,
		"--log",
	)
	if err != nil {
		return "", err
	}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	err = backgroundcmd.Run(ctx, cmd)
	if errors.Is(err, backgroundcmd.ErrAbandoned) {
		return "", err
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil && output.Len() == 0 {
		return "", nil
	}
	// Keep last 50 lines.
	lines := strings.Split(strings.TrimRight(output.String(), "\n"), "\n")
	if len(lines) > 50 {
		lines = lines[len(lines)-50:]
	}
	return strings.Join(lines, "\n"), nil
}

// parsedMessage is a single content block ready for insertion.
type parsedMessage struct {
	entryIdx    int // index into parsedFile.entries
	role        string
	text        string
	timestamp   string
	typ         string
	isNoise     int
	contentType string
	toolName    string
	toolUseID   string
	toolInput   []byte // raw JSON, nil if not tool_use
	isError     int
	// output is the resolved body of a persisted-output preview, or nil
	// for every other block (🎯T192).
	output *toolOutputText
}

// parsedRawEntry is a raw JSONL line ready for insertion into the entries table.
type parsedRawEntry struct {
	entryType string
	timestamp string
	raw       []byte // full JSONL line
	refresh   bool   // mutable sidecar projection, without changing its row identity
	// end is the byte offset just past this line. Zero means the parser
	// did not record one (every family except Claude). writeParsedFile
	// skips a non-restarted line whose end is at or below the published
	// cursor: a uuid-less line would otherwise be stored again when a
	// batch parsed from byte 0 overlaps a commit of the same generation
	// (ingest-invariants-2026-11-22 I7).
	end int64
}

// parsedFile is the result of parsing a single JSONL file.
type parsedFile struct {
	path      string
	sessionID string
	project   string
	entries   []parsedRawEntry
	messages  []parsedMessage
	cwd       string
	branch    string
	topic     string
	newOffset int64
	snapshot  *jsonlSnapshot
	// Version observed before reading a Cursor store.db snapshot.
	cursorStoreVersion string
	// source is the producing agent ('claude', 'codex', 'grok', 'cursor', or 'omp').
	// Empty means 'claude' (the default for ~/.claude/projects transcripts).
	source string
	// parentSessionID + chainMechanism, when set, cause writeParsedFile
	// to record a session_chains edge (Grok forks/subagents, 🎯T111).
	parentSessionID string
	chainMechanism  string
	// model is the primary model stamp (Grok summary / signals); also
	// embedded in entry raw for generated columns.
	model string
	// restarted means this file is not the one the stored offset was
	// taken from. writeParsedFile keeps the rows already indexed, inserts
	// only newly observed record occurrences, and sets the offset absolutely.
	restarted bool
	// sourceClass is the 🎯T68.6 tag written when restarted is set:
	// "truncated_at" or "rewritten_at".
	sourceClass string
}

// IngestAll scans the project directory and ingests all JSONL files
// using a parallel pipeline: collector → N workers → 1 writer.
func (s *Store) IngestAll() error {
	// Startup ingest used to run alongside the deferred schema upgrade.
	// CREATE INDEX on messages then lost the write lock to that ingest,
	// the migration aborted having already committed the earlier
	// statements, and the store was wedged on schema drift. Ingest waits
	// the upgrade out. Queries do not: the daemon still serves on the
	// old schema during the pre-migration backup.
	s.AwaitSchemaUpgrade()
	// A database written when the watcher keyed by EvalSymlinks can hold
	// that spelling ahead of the configured one. Resume from the further
	// cursor, and drop the resolved key from the poll set, before this
	// walk reads anything (ingest-invariants-2026-11-22 D3).
	s.adoptSiblingCursors(s.transcriptRoots())

	// Stage 1: Collector — gather paths, sort newest-first, filter already-done.
	type fileEntry struct {
		path        string
		mtime       time.Time
		size        int64
		offset      int64 // already-ingested offset; 0 when restarted
		restarted   bool  // file is not the one offset was taken from
		sourceClass string
	}
	var files []fileEntry
	// consider queues a JSONL transcript. A caught-up file is left alone.
	// A file that was replaced, rotated, or truncated under its cursor is
	// queued from byte 0 so new lines are indexed. Rows already stored stay.
	consider := func(path string, info os.FileInfo) {
		d := s.jsonlResume(path, info)
		if d.caughtUp {
			return
		}
		off := d.offset
		if d.restarted {
			off = 0
		}
		files = append(files, fileEntry{
			path:        path,
			mtime:       info.ModTime(),
			size:        info.Size(),
			offset:      off,
			restarted:   d.restarted,
			sourceClass: d.statusClass,
		})
	}
	// Codex rollout roots (~/.codex/sessions, archived_sessions) are
	// walked alongside the Claude project dirs; the worker routes each
	// file to the right parser by path (🎯T99).
	for _, dir := range append(s.projectDirs(), s.codexDirs()...) {
		if _, err := os.Stat(dir); err != nil {
			if os.IsNotExist(err) {
				slog.Warn("project dir unavailable, skipping", "dir", dir)
			} else {
				slog.Warn("project dir stat failed, skipping", "dir", dir, "err", err)
			}
			continue
		}
		walkTranscriptRoot(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(path, ".jsonl") {
				return nil
			}
			consider(path, info)
			return nil
		})
	}
	// Grok session roots (🎯T110): only updates.jsonl — siblings
	// (events/chat_history/rewind_points) must not hit the Claude parser.
	for _, dir := range s.grokDirs() {
		if _, err := os.Stat(dir); err != nil {
			if os.IsNotExist(err) {
				slog.Warn("grok dir unavailable, skipping", "dir", dir)
			} else {
				slog.Warn("grok dir stat failed, skipping", "dir", dir, "err", err)
			}
			continue
		}
		walkTranscriptRoot(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !isGrokUpdates(path) {
				return nil
			}
			consider(path, info)
			return nil
		})
	}
	// Cursor project roots (🎯T149): only agent-transcripts/<id>/<id>.jsonl.
	for _, dir := range s.cursorDirs() {
		if _, err := os.Stat(dir); err != nil {
			if os.IsNotExist(err) {
				slog.Warn("cursor dir unavailable, skipping", "dir", dir)
			} else {
				slog.Warn("cursor dir stat failed, skipping", "dir", dir, "err", err)
			}
			continue
		}
		walkTranscriptRoot(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !isCursorTranscript(path) {
				return nil
			}
			consider(path, info)
			return nil
		})
	}
	// Cursor Agent CLI chats (🎯T149.1): store.db tool_result + meta fidelity.
	for _, dir := range s.cursorChatDirs() {
		if _, err := os.Stat(dir); err != nil {
			if os.IsNotExist(err) {
				slog.Warn("cursor chats dir unavailable, skipping", "dir", dir)
			} else {
				slog.Warn("cursor chats dir stat failed, skipping", "dir", dir, "err", err)
			}
			continue
		}
		walkTranscriptRoot(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !isCursorStore(path) {
				return nil
			}
			if s.cursorStoreCaughtUp(path, info.Size()) {
				return nil
			}
			s.mu.Lock()
			offset := s.offsets[path]
			s.mu.Unlock()
			files = append(files, fileEntry{
				path:   path,
				mtime:  info.ModTime(),
				size:   info.Size(),
				offset: offset,
			})
			return nil
		})
	}
	// Oh My Pi session roots: only sessions/<encoded>/<timestamp>_<uuid>.jsonl.
	for _, dir := range s.ompDirs() {
		if _, err := os.Stat(dir); err != nil {
			if os.IsNotExist(err) {
				slog.Warn("omp dir unavailable, skipping", "dir", dir)
			} else {
				slog.Warn("omp dir stat failed, skipping", "dir", dir, "err", err)
			}
			continue
		}
		walkTranscriptRoot(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !isOmpSession(path) {
				return nil
			}
			consider(path, info)
			return nil
		})
	}

	if len(files) == 0 {
		return nil
	}

	// Sort newest first so recent sessions are available quickly.
	sort.Slice(files, func(i, j int) bool {
		return files[i].mtime.After(files[j].mtime)
	})

	ingestStart := time.Now()
	numWorkers := min(runtime.GOMAXPROCS(0), len(files))
	slog.Info("ingest starting", "files", len(files), "workers", numWorkers)

	// Stage 2: Workers — parse JSONL files in parallel.
	pathCh := make(chan fileEntry, numWorkers)
	parsedCh := make(chan parsedFile, numWorkers*2)
	done := make(chan struct{})

	var wg sync.WaitGroup
	for range numWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for fe := range pathCh {
				parse := parseFile
				switch {
				case isCodexRollout(fe.path):
					parse = parseCodexFile
				case isGrokUpdates(fe.path):
					parse = parseGrokFile
				case isCursorTranscript(fe.path):
					parse = parseCursorFile
				case isCursorStore(fe.path):
					parse = parseCursorStoreFile
				case isOmpSession(fe.path):
					parse = parseOmpFile
				}
				pf, err := parse(fe.path, fe.offset)
				if errors.Is(err, errTranscriptReplaced) && !fe.restarted {
					fe.restarted = true
					fe.sourceClass = s.jsonlRestartClass(fe.path, err)
					pf, err = parse(fe.path, 0)
				}
				if err != nil {
					s.queueIngestRetry(fe.path)
					slog.Warn("parse failed; queued for retry", "file", fe.path, "err", err)
					continue
				}
				pf.restarted = fe.restarted
				pf.sourceClass = fe.sourceClass
				select {
				case parsedCh <- pf:
				case <-done:
					return
				}
			}
		}()
	}

	// Feed the workers.
	go func() {
		defer close(pathCh)
		for _, fe := range files {
			select {
			case pathCh <- fe:
			case <-done:
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(parsedCh)
	}()

	// Stage 3: Writer — single goroutine, batched transactions.
	err := s.runWriter(parsedCh, len(files))
	close(done)
	wg.Wait()
	if err != nil {
		return err
	}
	slog.Info("ingest duration", "files", len(files), "elapsed", time.Since(ingestStart).Round(time.Millisecond))

	// Detect decision pairs (proposal + confirmation) in sessions that
	// haven't been scanned yet (e.g. sessions ingested before decisions
	// table existed).
	backfillDecisions(s.writeDB)

	// 🎯T64.10 structural segmentation and full-corpus image extract are
	// NOT run inline here. Both can take many minutes on a multi-GB DB
	// and used to block every subsequent startup stream
	// (docs/todos/plans/…), so ingest_status never got a post-boot
	// last_backfill stamp and ingest.backfill falsely failed after the
	// 10‑minute grace. The registry schedules SegmentAllSessions after
	// IngestAll returns; image backfill runs in a goroutine below.
	// Per-session SegmentSession / targeted image extract still run on
	// live Watch appends.

	// Full-corpus image extract (inline base64 + path refs). No API
	// calls, but the LIKE scans over a large entries/messages table
	// still dominate cold start — keep it off the critical path so
	// stream backfills can stamp last_backfill promptly.
	s.goOnce("image-backfill", func(ctx context.Context) error {
		// Reads entries_v. On an upgrade boot that view may not exist
		// yet, and this pass is one-shot — before 🎯T154 it logged one
		// warning and skipped the whole corpus for the life of the
		// process. Declaring the requirement makes the skip explicit and
		// deferred rather than silent and permanent.
		if !s.Requires(CapSchemaCurrent, "image backfill") {
			s.Await(CapSchemaCurrent)
			if !s.Have(CapSchemaCurrent) {
				return nil
			}
		}
		backfillImages(s)
		return nil
	})

	// Git commits and GitHub PRs/issues are no longer backfilled at
	// boot: the "commits" and "github" mirror streams are
	// divergence-driven (🎯T68.5). On a fresh start each repo's cursor
	// is missing → reconciled on the first mirror-reconcile tick,
	// equivalent to the old boot backfill but self-healing afterwards.

	// FTS5 optimize (segment merging) is skipped intentionally.
	// On a fresh 577k-message database it takes 10+ minutes of solid
	// CPU at 100%, blocking all reads. FTS5 works fine with multiple
	// segments — search performance is slightly suboptimal but queries
	// complete in milliseconds regardless. Segments merge naturally as
	// new data trickles in via the watcher.
	return nil
}

const (
	// entryInsertSQL writes the JSON line as JSONB (plain) or as a zstd
	// frame (?6, 🎯T152), and materialises the sixteen hot fields from
	// the bound text so entries_v never depends on the generated columns.
	// Numbered parameters let the same bound JSON feed every expression.
	entryInsertSQL = `INSERT OR IGNORE INTO entries
		(session_id, project, type, timestamp, raw, raw_z,
		 uuid_m, model_m, stop_reason_m, input_tokens_m, output_tokens_m,
		 cache_read_tokens_m, cache_creation_tokens_m, agent_id_m, version_m, slug_m,
		 is_sidechain_m, data_type_m, data_command_m, data_hook_event_m,
		 top_tool_use_id_m, parent_tool_use_id_m,
		 message_id_m, request_id_m, cache_write_5m_m, cache_write_1h_m,
		 source_tool_assistant_uuid_m, attribution_skill_m, attribution_agent_m,
		 spawn_agent_id_m, spawn_tool_use_id_m, plain_len, z_len)
		VALUES (?1, ?2, ?3, ?4, CASE WHEN ?6 IS NULL THEN jsonb(?5) END, ?6,
		 COALESCE(?5->>'$.uuid', ?5->>'$.messageId'),
		 ?5->>'$.message.model',
		 ?5->>'$.message.stop_reason',
		 json_extract(?5, '$.message.usage.input_tokens'),
		 json_extract(?5, '$.message.usage.output_tokens'),
		 json_extract(?5, '$.message.usage.cache_read_input_tokens'),
		 json_extract(?5, '$.message.usage.cache_creation_input_tokens'),
		 ?5->>'$.agentId',
		 ?5->>'$.version',
		 ?5->>'$.slug',
		 CASE WHEN json_extract(?5, '$.isSidechain') THEN 1 ELSE 0 END,
		 ?5->>'$.data.type',
		 ?5->>'$.data.command',
		 ?5->>'$.data.hookEvent',
		 ?5->>'$.toolUseID',
		 ?5->>'$.parentToolUseID',
		 json_extract(?5, '$.message.id'),
		 ?5->>'$.requestId',
		 json_extract(?5, '$.message.usage.cache_creation.ephemeral_5m_input_tokens'),
		 json_extract(?5, '$.message.usage.cache_creation.ephemeral_1h_input_tokens'),
		 ?5->>'$.sourceToolAssistantUUID',
		 ?5->>'$.attributionSkill',
		 ?5->>'$.attributionAgent',
		 ?5->>'$.toolUseResult.agentId',
		 ?5->>'$.message.content[0].tool_use_id',
		 -- BYTES, not characters: length() counts characters on TEXT, and
		 -- every other writer of plain_len (Go's len(), fillLengths) means
		 -- bytes. z_len needs no cast — ?6 is already a BLOB.
		 length(CAST(?5 AS BLOB)), length(?6))`
	// entryInsertLegacySQL is used while a deferred schema upgrade has
	// not yet added the *_m columns (🎯T114.1 serves on the old schema).
	entryInsertLegacySQL = `INSERT OR IGNORE INTO entries
		(session_id, project, type, timestamp, raw)
		VALUES (?, ?, ?, ?, jsonb(?))`
	messageInsertSQL = `INSERT INTO messages
		(entry_id, session_id, project, role, text, timestamp, type, is_noise,
		 content_type, tool_name, tool_use_id, tool_input, is_error, text_z,
		 plain_len, z_len)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, jsonb(?), ?, ?, ?, ?)`
	// messageInsertLegacySQL is used while a deferred schema upgrade has
	// not yet added text_z (🎯T114.1 serves on the old schema meanwhile).
	messageInsertLegacySQL = `INSERT INTO messages
		(entry_id, session_id, project, role, text, timestamp, type, is_noise,
		 content_type, tool_name, tool_use_id, tool_input, is_error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, jsonb(?), ?)`
)

// writerState holds prepared statements for the two-table insert.
type writerState struct {
	missedToolOutput bool
	tx               *sql.Tx
	entryStmt        *sql.Stmt
	msgStmt          *sql.Stmt
	codec            *textCodec
	packed           bool // msgStmt / entryStmt carry the *_z parameters
	packRaw          bool // entries.raw may be written compressed (fields materialised)
	// selfToolUses holds the tool_use ids of mnemo's own tool calls
	// written in this transaction, so their tool_results can be flagged
	// without a lookup (🎯T190; see selfnoise.go).
	selfToolUses map[string]struct{}
	cursors      []pendingIngestCursor
}

func (s *Store) newWriterState() (*writerState, error) {
	// Block until a schema DDL apply releases schemaMu, then drop it
	// before BEGIN. An in-flight transaction is waited out by the
	// migration connection's busy_timeout; this stops the next one
	// from starting until CREATE INDEX has committed. Do not call this
	// from the schema-upgrade goroutine while it holds schemaMu.
	s.schemaMu.Lock()
	s.schemaMu.Unlock()

	tx, err := s.writeDB.Begin()
	if err != nil {
		return nil, err
	}
	// Statement shape follows the SCHEMA, not the codec (🎯T170).
	//
	// These statements differ in two ways: the modern pair binds the _z
	// columns, and the modern entry insert materialises uuid_m. Only the
	// first needs the codec — codec.pack returns the text unchanged with
	// a nil frame when it is not ready, so the modern statements write
	// plain rows perfectly well before then.
	//
	// Keying the choice on codec readiness therefore dropped uuid_m for
	// every row ingested between store open and CapCodecReady, and that
	// is the window duplicates entered through: once any row is packed
	// its raw is NULL, so its generated uuid is NULL and it leaves
	// idx_entries_session_uuid (partial, WHERE uuid IS NOT NULL). A
	// legacy insert of the same entry then conflicts with neither index —
	// uuid_m is NULL on both sides — and the AFTER INSERT trigger that
	// would have set uuid_m is swallowed by the statement's own OR
	// IGNORE. The row lands twice.
	//
	// The honest condition is whether the columns exist. Before they do,
	// the legacy statements are not a fallback but the only valid SQL.
	packed := s.modernInsertShape()
	entrySQL := entryInsertSQL
	if !packed {
		entrySQL = entryInsertLegacySQL
	}
	entryStmt, err := tx.Prepare(entrySQL)
	if err != nil {
		tx.Rollback()
		return nil, err
	}
	insertSQL := messageInsertSQL
	if !packed {
		insertSQL = messageInsertLegacySQL
	}
	msgStmt, err := tx.Prepare(insertSQL)
	if err != nil {
		entryStmt.Close()
		tx.Rollback()
		return nil, err
	}
	return &writerState{tx: tx, entryStmt: entryStmt, msgStmt: msgStmt, codec: s.codec, packed: packed,
		packRaw:      packed && s.entriesRawPackable(),
		selfToolUses: map[string]struct{}{}}, nil
}

// insertEntry runs entryStmt with the JSON line packed for storage
// (🎯T152). While the boot-time field materialisation is still running,
// raw stays JSONB so INSERT OR IGNORE keeps its (session_id, uuid) key
// against rows that have no uuid_m yet.
func (ws *writerState) insertEntry(sessionID, project, typ string, timestamp any, raw string) (sql.Result, error) {
	if !ws.packed {
		return ws.entryStmt.Exec(sessionID, project, typ, timestamp, raw)
	}
	var z []byte
	if ws.packRaw {
		_, z = ws.codec.pack(FamilyEntriesRaw, raw)
	}
	return ws.entryStmt.Exec(sessionID, project, typ, timestamp, raw, z)
}

// Refresh the Grok usage snapshot or a Cursor blob's tool-result
// projection. Neither is a JSONL record. Their producer-defined IDs
// denote mutable slots, and downstream rows depend on our stable IDs.
func (ws *writerState) refreshSidecarEntry(sessionID, raw string) (int64, error) {
	var id int64
	var changed bool
	err := ws.tx.QueryRow(`
		SELECT id, json(raw) IS NOT json(?2)
		FROM entries_v
		WHERE session_id = ?1 AND uuid = ?2->>'$.uuid'`, sessionID, raw).Scan(&id, &changed)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil || !changed {
		return id, err
	}
	if !ws.packed {
		_, err = ws.tx.Exec(`UPDATE entries SET raw = jsonb(?) WHERE id = ?`, raw, id)
		return id, err
	}
	var z []byte
	if ws.packRaw {
		_, z = ws.codec.pack(FamilyEntriesRaw, raw)
	}
	_, err = ws.tx.Exec(`
		UPDATE entries SET
			raw = CASE WHEN ?3 IS NULL THEN jsonb(?2) END,
			raw_z = ?3, plain_len = length(CAST(?2 AS BLOB)), z_len = length(?3),
			model_m = ?2->>'$.message.model',
			input_tokens_m = ?2->>'$.message.usage.input_tokens',
			output_tokens_m = ?2->>'$.message.usage.output_tokens',
			spawn_tool_use_id_m = ?2->>'$.message.content[0].tool_use_id'
		WHERE id = ?1`, id, raw, z)
	return id, err
}

func (ws *writerState) refreshSidecarMessage(entryID int64, m parsedMessage) (bool, error) {
	if m.contentType == "tool_result" && (isSelfTool(m.toolName) || ws.pairedSelfToolResult(m.toolUseID)) {
		m.isNoise = 1
	}
	var id int64
	var changed bool
	err := ws.tx.QueryRow(`
		SELECT id, text IS NOT ?2 OR tool_name IS NOT ?3 OR tool_use_id IS NOT ?4 OR is_noise IS NOT ?5
		FROM messages_v
		WHERE entry_id = ?1`, entryID, m.text, m.toolName, m.toolUseID, m.isNoise).Scan(&id, &changed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || !changed {
		return true, err
	}
	// The indexes are external-content FTS tables. Remove exactly the
	// terms they currently contain, then add the revised text at the
	// same row ID. The durable message and its dependents stay in place.
	if _, err := ws.tx.Exec(`
		INSERT INTO messages_fts(messages_fts, rowid, text, role, project, session_id)
		SELECT 'delete', id, text, role, project, session_id
		FROM messages_v WHERE id = ? AND is_noise = 0`, id); err != nil {
		return true, err
	}
	if _, err := ws.tx.Exec(`
		INSERT INTO messages_fts_stem(messages_fts_stem, rowid, text, role, project, session_id)
		SELECT 'delete', m.id, m.text, m.role, m.project, m.session_id
		FROM messages_v m
		WHERE m.id = ? AND m.is_noise = 0
		  AND EXISTS (SELECT 1 FROM messages_fts_stem_docsize ds WHERE ds.id = m.id)`, id); err != nil {
		return true, err
	}
	if ws.packed {
		plain, z := ws.codec.pack(FamilyMessagesText, m.text)
		_, err = ws.tx.Exec(`
			UPDATE messages SET text = ?, text_z = ?, plain_len = ?, z_len = length(?),
				tool_name = ?, tool_use_id = ?, is_noise = ?
			WHERE id = ?`, plain, z, len(m.text), z, m.toolName, m.toolUseID, m.isNoise, id)
	} else {
		_, err = ws.tx.Exec(`
			UPDATE messages SET text = ?, tool_name = ?, tool_use_id = ?, is_noise = ?
			WHERE id = ?`, m.text, m.toolName, m.toolUseID, m.isNoise, id)
	}
	if err != nil {
		return true, err
	}
	if _, err := ws.tx.Exec(`
		INSERT INTO messages_fts(rowid, text, role, project, session_id)
		SELECT id, text, role, project, session_id FROM messages_v WHERE id = ? AND is_noise = 0`, id); err != nil {
		return true, err
	}
	_, err = ws.tx.Exec(`
		INSERT INTO messages_fts_stem(rowid, text, role, project, session_id)
		SELECT id, text, role, project, session_id FROM messages_v WHERE id = ? AND is_noise = 0`, id)
	return true, err
}

// insertMessage runs msgStmt with text packed for storage (🎯T151).
//
// Every parser's rows pass through here, so this is also where mnemo's
// own tool traffic is kept out of the index (🎯T190): a tool_use naming
// one of mnemo's tools, and the tool_result paired with it, are written
// with is_noise=1 whatever the caller decided.
//
// It returns the new row's id and the noise flag actually written, so a
// caller can hang dependent rows off the message without a second lookup
// (🎯T192). A statement error is returned: swallowing it let the caller
// commit an offset past a line that was never stored (defect hunt finding 6).
func (ws *writerState) insertMessage(entryID any, sessionID, project, role, text string, timestamp, typ any,
	isNoise int, contentType, toolName, toolUseID string, toolInput any, isError any) (int64, int, error) {
	switch contentType {
	case "tool_use":
		if isSelfTool(toolName) {
			isNoise = 1
			if toolUseID != "" {
				ws.selfToolUses[toolUseID] = struct{}{}
			}
		}
	case "tool_result":
		if isSelfTool(toolName) || ws.pairedSelfToolResult(toolUseID) {
			isNoise = 1
		}
	}
	var res sql.Result
	var err error
	if !ws.packed {
		res, err = ws.msgStmt.Exec(entryID, sessionID, project, role, text, timestamp, typ, isNoise,
			contentType, toolName, toolUseID, toolInput, isError)
	} else {
		plain, z := ws.codec.pack(FamilyMessagesText, text)
		var zLen any
		if z != nil {
			zLen = len(z)
		}
		res, err = ws.msgStmt.Exec(entryID, sessionID, project, role, plain, timestamp, typ, isNoise,
			contentType, toolName, toolUseID, toolInput, isError, z, len(text), zLen)
	}
	if err != nil || res == nil {
		if err == nil {
			err = fmt.Errorf("insert message: no result")
		}
		return 0, isNoise, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, isNoise, err
	}
	return id, isNoise, nil
}

func (ws *writerState) Close() {
	ws.entryStmt.Close()
	ws.msgStmt.Close()
}

// Publish resume positions only after their rows and cursor have committed.
// Hold mu across Commit so a later writer cannot publish before this one.
func (s *Store) commitIngest(ws *writerState) error {
	ws.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ws.tx.Commit(); err != nil {
		return err
	}
	if ws.missedToolOutput {
		s.toolOutputRepairNeeded.Store(true)
	}
	for _, cursor := range ws.cursors {
		if cursor.absolute || cursor.offset >= s.offsets[cursor.path] {
			s.offsets[cursor.path] = cursor.offset
			gen := cursor.gen
			if !cursor.absolute && gen.prefix == "" {
				gen.prefix = s.gens[cursor.path].prefix
			}
			s.gens[cursor.path] = gen
		}
	}
	return nil
}

// runWriter is the single-goroutine writer for the parallel ingest pipeline.
// It consumes parsed files from the channel and inserts them in batched
// transactions with periodic commits.
func (s *Store) runWriter(parsedCh <-chan parsedFile, totalFiles int) error {
	const commitInterval = 200 * time.Millisecond

	ws, err := s.newWriterState()
	if err != nil {
		return err
	}
	defer func() {
		ws.Close()
		_ = ws.tx.Rollback()
	}()

	lastCommit := time.Now()
	writeStart := time.Now()
	var processed int
	var failed []error
	const progressEvery = 100

	commitBatch := func() error {
		if err := s.commitIngest(ws); err != nil {
			return err
		}
		next, err := s.newWriterState()
		if err != nil {
			return err
		}
		ws = next
		lastCommit = time.Now()
		return nil
	}

	for pf := range parsedCh {
		processed++
		slog.Info("ingest file",
			"n", processed, "of", totalFiles,
			"session", pf.sessionID,
			"entries", len(pf.entries), "messages", len(pf.messages))
		if totalFiles > 0 && progressEvery > 0 && processed%progressEvery == 0 {
			elapsed := time.Since(writeStart)
			rate := float64(processed) / elapsed.Seconds()
			var eta time.Duration
			if rate > 0 {
				eta = time.Duration(float64(totalFiles-processed)/rate) * time.Second
			}
			slog.Info("ingest progress",
				"processed", processed, "of", totalFiles,
				"rate", fmt.Sprintf("%.1f files/s", rate),
				"eta", eta.Round(time.Second))
		}
		if testBeforeParsedWrite != nil {
			testBeforeParsedWrite(pf)
		}
		// One file's failure stays inside its savepoint. The rest of this
		// transaction, and files still queued, keep going. The cursor is
		// not recorded, so the next pass tries the file again.
		if _, err := ws.tx.Exec(`SAVEPOINT ingest_file`); err != nil {
			return err
		}
		if err := s.writeParsedFile(ws, pf); err != nil {
			if _, rbErr := ws.tx.Exec(`ROLLBACK TO SAVEPOINT ingest_file`); rbErr != nil {
				return fmt.Errorf("ingest %s: %w (savepoint rollback: %v)", pf.path, err, rbErr)
			}
			if _, relErr := ws.tx.Exec(`RELEASE SAVEPOINT ingest_file`); relErr != nil {
				return fmt.Errorf("ingest %s: %w (savepoint release: %v)", pf.path, err, relErr)
			}
			// The savepoint rolled back the rows but cannot roll back
			// this cache. Earlier good tool uses are still in SQLite.
			clear(ws.selfToolUses)
			failed = append(failed, fmt.Errorf("ingest %s: %w", pf.path, err))
			s.queueIngestRetry(pf.path)
			slog.Warn("ingest file failed; queued for retry", "file", pf.path, "err", err)
		} else if _, err := ws.tx.Exec(`RELEASE SAVEPOINT ingest_file`); err != nil {
			return err
		}

		// Commit periodically.
		if time.Since(lastCommit) >= commitInterval {
			if err := commitBatch(); err != nil {
				return err
			}
		}
	}

	// Final commit.
	if err := s.commitIngest(ws); err != nil {
		return errors.Join(append(failed, err)...)
	}
	return errors.Join(failed...)
}

// writeParsedFile inserts one parsed transcript file (entries, content
// messages, session metadata, and the ingest offset) into the open
// writer transaction. Shared by the parallel batch writer (runWriter)
// and the single-file Codex path (ingestCodexFile), so both sources go
// through identical insert logic. An entry or message insert error is
// returned so the caller rolls the transaction back and does not commit
// an offset past that line. A failed cursor write is returned for the
// same reason.
func (s *Store) writeParsedFile(ws *writerState, pf parsedFile) error {
	matcher, err := loadTranscriptExclusions()
	if err != nil {
		return fmt.Errorf("read transcript exclusions: %w", err)
	}
	if len(matcher.rules) > 0 {
		cwd := pf.cwd
		if cwd == "" {
			if err := ws.tx.QueryRow(`SELECT COALESCE(cwd, '') FROM session_meta WHERE session_id = ?`, pf.sessionID).Scan(&cwd); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("read transcript cwd: %w", err)
			}
		}
		cwd = s.noteTranscriptCWD(pf.path, cwd)
		if matcher.Match(pf.path, cwd) {
			return nil
		}
	}
	if pf.snapshot != nil && !pf.restarted {
		if err := s.checkJSONLResume(pf.path, pf.snapshot); err != nil {
			return err
		}
	}
	var replay *transcriptReplay
	if pf.restarted {
		var err error
		replay, err = loadTranscriptReplay(ws.tx, pf.sessionID, pf.source)
		if err != nil {
			return err
		}
	}

	// Insert all raw entries and build entryIdx→entryID map.
	// INSERT OR IGNORE skips duplicate (session_id, uuid) pairs, so
	// only record the entry ID when a row was actually inserted.
	entryIDs := make(map[int]int64, len(pf.entries))
	refreshed := make(map[int]bool)
	var appendReplay *transcriptReplay
	// Published after this write's transaction began. A restarted read
	// overlaps the previous generation's offsets on purpose and must not
	// skip. end == 0 means this parser does not know line offsets.
	var published int64
	if !pf.restarted {
		s.mu.Lock()
		published = s.offsets[pf.path]
		s.mu.Unlock()
	}
	for i, e := range pf.entries {
		if !pf.restarted && e.end > 0 && e.end <= published {
			continue
		}
		raw := string(e.raw)
		if e.refresh {
			id, err := ws.refreshSidecarEntry(pf.sessionID, raw)
			if err != nil {
				return err
			}
			if id != 0 {
				entryIDs[i] = id
				refreshed[i] = true
				continue
			}
		} else if replay != nil {
			var insert bool
			var err error
			raw, insert, err = replay.next(raw)
			if err != nil {
				return err
			}
			if !insert {
				continue
			}
		}
		result, err := ws.insertEntry(pf.sessionID, pf.project, e.entryType, e.timestamp, raw)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 && replay == nil {
			collision, err := appendOffsetCollision(ws.tx, pf, raw)
			if err != nil {
				return err
			}
			if collision {
				if appendReplay == nil {
					appendReplay, err = loadTranscriptReplay(ws.tx, pf.sessionID, pf.source)
					if err != nil {
						return err
					}
				}
				key, uuid, originalUUID, err := replayRecord(raw, pf.source)
				if err != nil {
					return err
				}
				raw, err = appendReplay.allocate(raw, key, uuid, originalUUID)
				if err != nil {
					return err
				}
				result, err = ws.insertEntry(pf.sessionID, pf.project, e.entryType, e.timestamp, raw)
				if err != nil {
					return err
				}
				n, err = result.RowsAffected()
				if err != nil {
					return err
				}
			}
		}
		if n > 0 {
			if id, err := result.LastInsertId(); err == nil {
				entryIDs[i] = id
			} else {
				return err
			}
		}
	}

	// Insert content block messages linked to their entries.
	// Skip messages whose entry was a duplicate (INSERT OR IGNORE, entryID == 0).
	compactorInternal := 0
	for _, m := range pf.messages {
		entryID := entryIDs[m.entryIdx]
		if entryID == 0 {
			continue // entry was duplicate — skip associated messages
		}
		if refreshed[m.entryIdx] {
			done, err := ws.refreshSidecarMessage(entryID, m)
			if err != nil {
				return err
			}
			if done {
				continue
			}
		}
		var toolInput any
		if m.toolInput != nil {
			toolInput = string(m.toolInput)
		}
		msgID, noise, err := ws.insertMessage(entryID, pf.sessionID, pf.project, m.role, m.text, m.timestamp, m.typ, m.isNoise,
			m.contentType, m.toolName, m.toolUseID, toolInput, m.isError)
		if err != nil {
			return err
		}
		if m.output != nil && noise == 0 && msgID != 0 && s.toolOutputsWritable() {
			if err := ws.insertToolOutput(msgID, pf.sessionID, pf.project, m.toolUseID, m.output); err != nil {
				ws.missedToolOutput = true
				slog.Warn("tool output insert failed", "session", pf.sessionID, "err", err)
			}
		}

		// 🎯T72 recursion guard: flag claudia-spawned compaction runs
		// by the marker on their opening prompt.
		if m.contentType == "text" && IsCompactorMarker(m.text) {
			compactorInternal = 1
		}
	}

	// Upsert session metadata.
	var claudeHome, accountEmail string
	if pf.source == "" || pf.source == "claude" {
		claudeHome, accountEmail = s.claudeHomeForTranscript(pf.path)
	}
	if pf.cwd != "" || pf.branch != "" || pf.topic != "" || compactorInternal == 1 || pf.source != "" || claudeHome != "" || accountEmail != "" {
		repo := extractRepo(pf.cwd)
		// Grok may set project to org/repo from git remotes when cwd is opaque.
		if repo == "" && pf.project != "" && pf.project != "subagents" &&
			pf.project != "grok" && strings.Contains(pf.project, "/") {
			repo = pf.project
		}
		workType := classifyWorkType(pf.branch)
		source := pf.source
		if source == "" {
			source = "claude"
		}
		ws.tx.Exec(`INSERT INTO session_meta (session_id, repo, cwd, git_branch, work_type, topic, compactor_internal, source, claude_home, account_email)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(session_id) DO UPDATE SET
				repo = CASE WHEN excluded.repo != '' THEN excluded.repo ELSE session_meta.repo END,
				cwd = CASE WHEN excluded.cwd != '' THEN excluded.cwd ELSE session_meta.cwd END,
				git_branch = CASE WHEN excluded.git_branch != '' THEN excluded.git_branch ELSE session_meta.git_branch END,
				work_type = CASE WHEN excluded.work_type != '' THEN excluded.work_type ELSE session_meta.work_type END,
				topic = CASE WHEN excluded.topic != '' AND session_meta.topic = '' THEN excluded.topic ELSE session_meta.topic END,
				compactor_internal = MAX(session_meta.compactor_internal, excluded.compactor_internal),
				source = CASE WHEN excluded.source != '' THEN excluded.source ELSE session_meta.source END,
				claude_home = CASE WHEN excluded.claude_home != '' AND session_meta.claude_home = '' THEN excluded.claude_home ELSE session_meta.claude_home END,
				account_email = CASE WHEN excluded.account_email != '' AND session_meta.account_email = '' THEN excluded.account_email ELSE session_meta.account_email END`,
			pf.sessionID, repo, pf.cwd, pf.branch, workType, pf.topic, compactorInternal, source, claudeHome, accountEmail)

		// Parent/fork and subagent edges (Grok 🎯T111, Codex 🎯T112).
		if pf.parentSessionID != "" && pf.sessionID != "" {
			mech := pf.chainMechanism
			if mech == "" {
				mech = "parent"
			}
			_, _ = ws.tx.Exec(`
			INSERT OR IGNORE INTO session_chains
				(successor_id, predecessor_id, boundary, gap_ms, confidence, mechanism)
			VALUES (?, ?, 'fork', 0, 'high', ?)`,
				pf.sessionID, pf.parentSessionID, mech)
		}
		for _, m := range pf.messages {
			if m.contentType != "text" || !strings.HasPrefix(m.text, "[grok subagent spawned]") {
				continue
			}
			child := fieldAfter(m.text, "child=")
			if child == "" || pf.sessionID == "" {
				continue
			}
			_, _ = ws.tx.Exec(`
			INSERT OR IGNORE INTO session_chains
				(successor_id, predecessor_id, boundary, gap_ms, confidence, mechanism)
			VALUES (?, ?, 'subagent', 0, 'high', 'grok_subagent')`,
				child, pf.sessionID)
		}
	}

	// Tag after the metadata upsert. A fresh session_meta INSERT defaults
	// source_status to live, which would hide a tag written earlier in
	// this transaction. Moving the offset to the new, smaller size also
	// hides the truncation from a later SourceDrift pass.
	if pf.restarted {
		if _, err := tagSourceStatus(ws.tx, pf.sessionID, pf.sourceClass, time.Now()); err != nil {
			return err
		}
	}

	// Update ingest offset + fingerprint (🎯T68.6 same-size
	// rewrite detection). A restarted read sets the offset absolutely:
	// MAX would keep the old, larger cursor and skip the replacement's
	// later appends. recordedSize/Mtime is nullable; an os.Stat error
	// just records NULL — detection falls back to offset-vs-size.
	return ws.putIngestCursor(pf.path, pf.newOffset, pf.restarted || isCursorStore(pf.path), pf.snapshot, pf.cursorStoreVersion)
}

// trimLineEnding strips a single trailing "\n" (and a preceding "\r"),
// matching bufio.ScanLines semantics for a line read via
// bufio.Reader.ReadBytes('\n').
func trimLineEnding(b []byte) []byte {
	if n := len(b); n > 0 && b[n-1] == '\n' {
		b = b[:n-1]
		if n = len(b); n > 0 && b[n-1] == '\r' {
			b = b[:n-1]
		}
	}
	return b
}

// parseFile reads and parses a JSONL transcript file, returning all
// extracted messages and metadata. Pure computation — no DB access.
func parseFile(path string, offset int64) (parsedFile, error) {
	sessionID := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	project := filepath.Base(filepath.Dir(path))

	pf := parsedFile{
		path:      path,
		sessionID: sessionID,
		project:   project,
	}

	// handleLine extracts one JSONL line into pf. Its guard clauses skip a
	// line by returning, which — unlike a bare loop `continue` — cannot
	// bypass the read-error / EOF handling in the read loop below.
	handleLine := func(line []byte, end int64) {
		var entry jsonlEntry
		if json.Unmarshal(line, &entry) != nil {
			return
		}

		if entry.Cwd != "" && pf.cwd == "" {
			pf.cwd = entry.Cwd
		}
		if entry.GitBranch != "" && pf.branch == "" {
			pf.branch = entry.GitBranch
		}

		ts := entry.Timestamp
		if ts == "" {
			ts = time.Now().Format(time.RFC3339)
		}

		// Store every JSONL line in the entries table.
		rawCopy := make([]byte, len(line))
		copy(rawCopy, line)
		entryIdx := len(pf.entries)
		pf.entries = append(pf.entries, parsedRawEntry{
			entryType: entry.Type,
			timestamp: ts,
			raw:       rawCopy,
			end:       end,
		})

		// Only extract content blocks for user/assistant messages.
		if entry.Type != "user" && entry.Type != "assistant" {
			return
		}

		blocks := extractBlocks(entry.Message)
		if len(blocks) == 0 {
			return
		}

		for _, b := range blocks {
			noise := 0
			if b.ContentType == "text" && isNoise(b.Text) {
				noise = 1
			}
			if pf.topic == "" && entry.Type == "user" && b.ContentType == "text" && noise == 0 && len(b.Text) >= 10 && !isBoilerplate(b.Text) {
				pf.topic = b.Text
				if len(pf.topic) > 200 {
					pf.topic = pf.topic[:197] + "..."
				}
			}

			isErr := 0
			if b.IsError {
				isErr = 1
			}

			var output *toolOutputText
			if b.ContentType == "tool_result" || (b.ContentType == "text" && entry.Type == "user") {
				output = resolveToolOutput(b.Text, entry.ToolUseResult)
			}

			pf.messages = append(pf.messages, parsedMessage{
				entryIdx:    entryIdx,
				role:        entry.Type,
				text:        b.Text,
				timestamp:   ts,
				typ:         entry.Type,
				isNoise:     noise,
				contentType: b.ContentType,
				toolName:    b.ToolName,
				toolUseID:   b.ToolUseID,
				toolInput:   b.ToolInput,
				isError:     isErr,
				output:      output,
			})
		}
	}

	// scanJSONL counts only complete lines (🎯T104 still holds: ReadBytes
	// has no per-line size cap). A partial tail is left for the next open,
	// and a file that changes identity mid-read is returned uncommitted.
	consumed, snapshot, err := scanJSONL(path, offset, func(line []byte, _, end int64, _ *jsonlSnapshot) error {
		handleLine(line, end)
		return nil
	})
	if err != nil {
		return parsedFile{}, err
	}
	pf.newOffset = consumed
	pf.snapshot = snapshot

	return pf, nil
}

// Watch watches transcript and context trees for new/modified files and
// ingests them in realtime (🎯T142). It uses platform tree watching
// (FSEvents on Darwin; fsnotify dir watches on Windows) plus a
// bounded safety poll — never recursive kqueue open-every-file.
//
// It runs until ctx is cancelled (graceful drain, 🎯T97.1). Returning
// promptly on cancellation lets Registry.Close finish stopping workers
// and reach the WAL checkpoint.
func (s *Store) Watch(ctx context.Context) error {
	// Same reason as IngestAll: a watcher that ingests during CREATE
	// INDEX is another writer on the lock the migration needs. Honour
	// cancellation so Close is not stuck behind a long upgrade.
	if err := s.AwaitSchemaUpgradeContext(ctx); err != nil {
		return err
	}

	projectDirs := s.projectDirs()
	var roots []string
	for _, dir := range projectDirs {
		if _, err := os.Stat(dir); err != nil {
			if os.IsNotExist(err) {
				slog.Warn("project dir unavailable, skipping watch", "dir", dir)
			} else {
				slog.Warn("project dir stat failed, skipping watch", "dir", dir, "err", err)
			}
			continue
		}
		roots = append(roots, dir)
	}
	roots = append(roots, s.codexDirs()...)
	roots = append(roots, s.grokDirs()...)
	roots = append(roots, s.cursorDirs()...)
	roots = append(roots, s.cursorChatDirs()...)
	roots = append(roots, s.ompDirs()...)
	transcriptRoots := append([]string(nil), roots...)
	s.adoptSiblingCursors(transcriptRoots)
	skillsDirs := s.skillsDirs()
	var activeSkillsDirs []string
	for _, sdir := range skillsDirs {
		if _, err := os.Stat(sdir); err == nil {
			roots = append(roots, sdir)
			activeSkillsDirs = append(activeSkillsDirs, sdir)
		}
	}

	// Repo map is for event dispatch (which repo a CLAUDE.md belongs to).
	// Do NOT add every known repo as its own watch root: on Darwin FSEvents
	// that multiplies open DIR FDs (~1 per path). Subscribe to workspace
	// roots instead; nested checkouts are covered by the tree stream (🎯T142).
	repoRoots := s.knownRepoRoots()
	repoForRoot := map[string]string{}
	for _, rr := range repoRoots {
		repoForRoot[rr.root] = rr.repo
	}
	s.rootsMu.RLock()
	for _, wr := range s.workspaceRoots {
		if wr != "" {
			roots = append(roots, wr)
		}
	}
	s.rootsMu.RUnlock()

	watcher, err := fswatch.New(fswatch.Config{
		Roots: roots,
		Mode:  fswatch.ModeTranscript,
	})
	if err != nil {
		return err
	}
	defer watcher.Close()
	defer s.noteWatchStopped()

	s.noteWatchStarted(watcher.Backend(), len(watcher.Roots()), watcher.DirWatchCount(), watcher.CapHit())

	slog.Info("watching for changes",
		"backend", watcher.Backend(),
		"roots", len(watcher.Roots()),
		"dir_watches", watcher.DirWatchCount(),
		"cap_hit", watcher.CapHit(),
		"open_fds", s.WatchTelemetrySnapshot().ProcessOpenFDs,
		"transcripts", projectDirs,
		"repos", len(repoRoots),
	)
	if watcher.CapHit() {
		slog.Warn("fswatch directory watch cap hit; safety poll covers remaining paths",
			"cap", fswatch.MaxDirWatches)
	}

	// debounce coalesces burst events into a single re-index after 300ms.
	db := newDebouncerWithConcurrency(300*time.Millisecond, 4)
	defer db.stop()

	poller := fswatch.NewPollTracker(2*time.Minute, fswatch.DefaultPollMaxPerTick)
	pollTick := time.NewTicker(watchPollInterval)
	defer pollTick.Stop()
	toolOutputTick := time.NewTicker(toolOutputRetryInterval)
	defer toolOutputTick.Stop()

	// canonPath gives an event path the spelling IngestAll and the safety
	// poll key it by: symlinks resolved (FSEvents reports /private/var for
	// /var), then the resolved transcript root replaced by its configured
	// spelling (ingest-invariants-2026-11-22 D3).
	canonRoots := append(append([]string(nil), transcriptRoots...), activeSkillsDirs...)
	canonPath := watchPathKey(canonRoots)

	handlePath := func(name string, writeOrCreate bool, removeOrRename bool) {
		if store := strings.TrimSuffix(name, "-wal"); store != name && isCursorStore(store) {
			name = store
			writeOrCreate = writeOrCreate || removeOrRename
		}
		name = canonPath(name)
		if writeOrCreate && (strings.HasSuffix(name, ".jsonl") || isCursorStore(name)) {
			poller.NoteEvent(name, time.Now())
			db.enqueue(name, func() {
				s.ingestJSONLPath(name)
			})
		}
		if strings.HasSuffix(name, ".md") && strings.Contains(filepath.ToSlash(name), "/memory/") {
			if writeOrCreate {
				poller.NoteEvent(name, time.Now())
				db.enqueue(name, func() {
					if err := s.ingestMemoryFile(name); err != nil {
						slog.Error("ingest memory failed", "file", name, "err", err)
					}
				})
			}
			if removeOrRename {
				s.deleteMemoryFile(name)
			}
		}
		if writeOrCreate {
			base := filepath.Base(name)
			dir := filepath.Dir(name)
			if base == "CLAUDE.md" {
				if repo, ok := repoForRoot[dir]; ok {
					db.enqueue(name, func() {
						if err := s.ingestClaudeConfigFile(name, repo); err != nil {
							slog.Error("ingest claude config failed", "file", name, "err", err)
						}
					})
				}
			}
			if base == "audit-log.md" && filepath.Base(dir) == "docs" {
				repoRoot := filepath.Dir(dir)
				if repo, ok := repoForRoot[repoRoot]; ok {
					db.enqueue(name, func() {
						if err := s.ingestAuditLogFile(name, repo); err != nil {
							slog.Error("ingest audit log failed", "file", name, "err", err)
						}
					})
				}
			}
			if base == "targets.md" && filepath.Base(dir) == "docs" {
				repoRoot := filepath.Dir(dir)
				if repo, ok := repoForRoot[repoRoot]; ok {
					db.enqueue(name, func() {
						if err := s.ingestTargetFile(name, repo); err != nil {
							slog.Error("ingest targets failed", "file", name, "err", err)
						}
					})
				}
			}
			if strings.HasSuffix(name, ".md") && strings.Contains(name, "/.planning/") {
				for root, repo := range repoForRoot {
					planDir := filepath.Join(root, ".planning")
					if strings.HasPrefix(name, planDir+string(filepath.Separator)) || strings.HasPrefix(name, planDir+"/") {
						capturedRepo := repo
						capturedPlanDir := planDir
						db.enqueue(name, func() {
							if err := s.ingestPlanFile(name, capturedRepo, capturedPlanDir); err != nil {
								slog.Error("ingest plan failed", "file", name, "err", err)
							}
						})
						break
					}
				}
			}
			if strings.HasSuffix(strings.ToLower(name), ".md") && isUnderAnyDir(name, skillsDirs) {
				db.enqueue(name, func() {
					if err := s.ingestSkillFile(name); err != nil {
						slog.Error("ingest skill failed", "file", name, "err", err)
					}
				})
			}
		}
		if removeOrRename && strings.HasSuffix(strings.ToLower(name), ".md") && isUnderAnyDir(name, skillsDirs) {
			s.deleteSkillFile(name)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-watcher.Events():
			if !ok {
				return nil
			}
			s.noteWatchEvent()
			if ev.Op.Has(fswatch.OpRescan) {
				dir := canonPath(ev.Path)
				db.enqueue("rescan:"+dir, func() {
					n := s.rescanTranscripts(dir, transcriptRoots, func(path string) {
						db.enqueue(path, func() {
							s.ingestJSONLPath(path)
						})
					})
					slog.Info("fswatch: rescanned after dropped events", "dir", dir, "nominated", n)
				})
				continue
			}
			writeOrCreate := ev.Op.Has(fswatch.OpWrite) || ev.Op.Has(fswatch.OpCreate)
			removeOrRename := ev.Op.Has(fswatch.OpRemove) || ev.Op.Has(fswatch.OpRename)
			handlePath(ev.Path, writeOrCreate, removeOrRename)
		case err, ok := <-watcher.Errors():
			if !ok {
				return nil
			}
			slog.Error("watcher error", "err", err)
		case <-toolOutputTick.C:
			// Sidecars can appear after the JSONL cursor has advanced.
			// Retry unresolved previews even when the transcript is idle.
			if s.Have(CapSchemaCurrent) && s.CompressionReady() {
				db.enqueue("tool-output-retry", func() {
					if err := s.retryToolOutputs(ctx); err != nil && ctx.Err() == nil {
						slog.Warn("tool output retry failed", "err", err)
					}
				})
			}
		case <-pollTick.C:
			var candN int
			s.safetyPoll(poller, func(path string) {
				candN++
				db.enqueue(path, func() {
					s.ingestJSONLPath(path)
				})
			})
			s.noteWatchPoll(candN, poller)
		}
	}
}

// watchPollInterval is the safety-poll period used by Store.Watch (tests may shorten it).
var watchPollInterval = 5 * time.Second

func (s *Store) queueIngestRetry(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingIngestRetries == nil {
		s.pendingIngestRetries = make(map[string]struct{})
	}
	s.pendingIngestRetries[path] = struct{}{}
}

// safetyPollPath reports whether safetyPoll rotates through path.
// Docs, plans and skills stay out of the ring so they do not spend
// the stat budget.
func safetyPollPath(p string) bool {
	return strings.HasSuffix(p, ".jsonl") || isCursorStore(p)
}

// snapshotPollOffsets refreshes s.pollOffsets to the transcript subset
// of s.offsets and returns it. The map is allocated once and then
// updated in place (🎯T296). Caller holds s.mu. Steady state, when the
// key set has not changed, is one walk; a removed path takes a second
// walk to drop the stale key. The caller must not write the map again
// until the poll that reads it has returned.
func (s *Store) snapshotPollOffsets() map[string]int64 {
	if s.pollOffsets == nil {
		n := 0
		for p := range s.offsets {
			if safetyPollPath(p) {
				n++
			}
		}
		s.pollOffsets = make(map[string]int64, n)
	}
	dst := s.pollOffsets
	n := 0
	for p, off := range s.offsets {
		if !safetyPollPath(p) {
			continue
		}
		dst[p] = off
		n++
	}
	if len(dst) != n {
		for p := range dst {
			if _, ok := s.offsets[p]; !ok || !safetyPollPath(p) {
				delete(dst, p)
			}
		}
	}
	return dst
}

// safetyPoll runs one bounded poll cycle using the shipped PollTracker and
// invokes onNeed for queued retries, JSONL files that grew past their
// cursor, and Cursor stores whose database or WAL changed.
// This is the production recovery path for open/write/close writers when tree
// events are missed (🎯T142.5).
func (s *Store) safetyPoll(poller *fswatch.PollTracker, onNeed func(path string)) {
	if poller == nil || onNeed == nil {
		return
	}
	s.mu.Lock()
	// Snapshot under the lock, then stat outside it. The snapshot is
	// the reused map, not a per-tick copy (🎯T296).
	offsets := s.snapshotPollOffsets()
	// Failed files may have no cursor at all, or a new generation
	// shorter than their cursor. Give them a bounded retry without
	// relying on size growth or another filesystem event.
	retries := make(map[string]struct{}, min(len(s.pendingIngestRetries), fswatch.DefaultPollMaxPerTick))
	for p := range s.pendingIngestRetries {
		retries[p] = struct{}{}
		delete(s.pendingIngestRetries, p)
		if len(retries) == fswatch.DefaultPollMaxPerTick {
			break
		}
	}
	s.mu.Unlock()

	for p := range retries {
		onNeed(p)
	}

	// Use only a warm LiveSessions cache — never force a synchronous
	// lsof +D of ~/.claude/projects on the poll path (that walk can take
	// seconds and starve the Watch select loop). Rotation still covers
	// silent appends without live signals.
	var live []string
	if liveMap := s.cachedLiveSessions(); len(liveMap) > 0 {
		for p := range offsets {
			base := strings.TrimSuffix(filepath.Base(p), ".jsonl")
			if _, ok := liveMap[base]; ok {
				live = append(live, p)
			}
		}
	}

	cands := poller.Candidates(fswatch.CandidatesArgs{
		Offsets: offsets,
		Live:    live,
		Now:     time.Now(),
		NeedsIngest: func(path string, offset int64) (bool, error) {
			info, err := os.Stat(path)
			if err != nil {
				return false, err
			}
			if isCursorStore(path) {
				if info.Size() != offset {
					return true, nil
				}
				s.mu.Lock()
				previous := s.gens[path].prefix
				s.mu.Unlock()
				current := cursorStoreFingerprint(path)
				return current != "" && current != previous, nil
			}
			return strings.HasSuffix(path, ".jsonl") && info.Size() > offset, nil
		},
	})
	for _, name := range cands {
		if _, retry := retries[name]; retry {
			continue
		}
		onNeed(name)
	}
}

// ingestJSONLPath dispatches a transcript path to the correct ingest implementation.
func (s *Store) ingestJSONLPath(path string) {
	if store := strings.TrimSuffix(path, "-wal"); store != path && isCursorStore(store) {
		path = store
	}
	if err := s.ingestFile(path); err != nil {
		s.queueIngestRetry(path)
		slog.Error("watch ingest failed; queued for retry", "file", path, "err", err)
	}
}

// SessionForToolUse returns the transcript session that contains a tool
// call id. The index is checked first, with a short retry, because
// ingest often commits the assistant line within a few milliseconds.
// When that misses, the newest session JSONLs under the configured
// Claude project dirs are tailed: Claude Code writes the tool_use line
// before it issues the MCP call, so the file already has the id.
// A miss is an empty id, not an error, and search then excludes
// nothing (🎯T195).
func (s *Store) SessionForToolUse(toolUseID string) (string, error) {
	return s.resolveToolUseSession(toolUseID)
}

// Search performs a full-text search and returns matching messages
// with optional surrounding context messages.
func (s *Store) Search(query string, limit int, sessionType, repoFilter string, contextBefore, contextAfter int, substantiveOnly bool) ([]SearchResult, error) {
	return s.SearchExcluding(query, limit, sessionType, repoFilter, contextBefore, contextAfter, substantiveOnly, "")
}

// SearchExcluding is Search with the caller's own session left out of
// the candidate set (🎯T195). excludeSession is applied inside the FTS
// query, before LIMIT. An empty excludeSession keeps every session.
func (s *Store) SearchExcluding(query string, limit int, sessionType, repoFilter string, contextBefore, contextAfter int, substantiveOnly bool, excludeSession string) ([]SearchResult, error) {

	if limit <= 0 {
		limit = 20
	}
	if sessionType == "" {
		sessionType = "interactive"
	}

	// Session type, repo and the caller's session are constraints on the
	// FTS query itself (🎯T196). Filtering after a fixed over-fetch dropped
	// the rows the caller asked for once the window filled with other
	// session types.
	filt := hitFilter{
		sessionType:    sessionType,
		repo:           repoFilter,
		excludeSession: excludeSession,
		shape:          "message",
	}
	if sessionType == "all" {
		filt.sessionType = ""
	}
	hits, err := s.searchCorpus("message", "messages_fts", "messages_fts_stem", query, limit, filt)
	if err != nil {
		return nil, err
	}

	var results []SearchResult
	for _, h := range hits {
		if len(results) >= limit {
			break
		}

		row := s.readDB.QueryRow(`
			SELECT m.id, m.session_id, m.project, m.role, mnemo_text(m.text, m.text_z), m.timestamp
			FROM messages m
			WHERE m.id = ?
		`, h.rowid)

		var r SearchResult
		if err := row.Scan(&r.MessageID, &r.SessionID, &r.Project, &r.Role, &r.Text, &r.Timestamp); err != nil {
			continue
		}
		r.Rank = h.rank
		r.UseFairScore = h.useFair
		r.FairScore = h.fair

		if len(r.Text) > 500 {
			r.Text = r.Text[:497] + "..."
		}
		results = append(results, r)
	}

	// Phase 2.5 (🎯T72): compaction summaries — the dense, durable layer.
	// They are weighted above raw message hits, and any raw hit a matched
	// compaction covers is suppressed so the summary stands in for it
	// (raw addenda hits, past every cursor, are never covered and flow
	// through unchanged). entry_id_from/entry_id_to bound the covered
	// span in messages.id space.
	type matchedSpan struct{ from, to int }
	coveredBy := map[string][]matchedSpan{}
	var compactionResults []SearchResult
	cfilt := filt
	cfilt.shape = "compaction"
	chits, compErr := s.searchCorpus("compaction", "compactions_fts", "compactions_fts_stem", query, limit, cfilt)
	if compErr != nil {
		slog.Warn("compaction FTS query failed", "err", compErr)
	} else {
		for _, h := range chits {
			var sid, summary string
			var from, to int
			if err := s.readDB.QueryRow(
				`SELECT session_id, summary, entry_id_from, entry_id_to FROM compactions WHERE id = ?`, h.rowid,
			).Scan(&sid, &summary, &from, &to); err != nil {
				continue
			}
			coveredBy[sid] = append(coveredBy[sid], matchedSpan{from: from, to: to})
			if len(summary) > 500 {
				summary = summary[:497] + "..."
			}
			compactionResults = append(compactionResults, SearchResult{
				MessageID:    int(h.rowid), // compaction id; Role distinguishes it
				SessionID:    sid,
				Role:         "compaction",
				Text:         summary,
				Rank:         h.rank,
				UseFairScore: h.useFair,
				FairScore:    h.fair,
			})
			if len(compactionResults) >= limit {
				break
			}
		}
	}
	// Suppress transcript hits covered by a matched compaction span.
	if len(coveredBy) > 0 {
		kept := results[:0]
		for _, r := range results {
			covered := false
			for _, sp := range coveredBy[r.SessionID] {
				if r.MessageID > sp.from && r.MessageID <= sp.to {
					covered = true
					break
				}
			}
			if !covered {
				kept = append(kept, r)
			}
		}
		results = kept
	}

	// Phase 3: vault annotation hits (human content below the generated fence).
	// Vault annotations live in the docs table (kind='vault') and are indexed
	// alongside transcript messages so search surfaces both at once.
	// repoFilter and sessionType are not applied — annotations are cross-repo.
	// The kind constraint is inside the FTS query, and the corpus follows the
	// docs stem boundary so a finished migration stems vault text too.
	vhits, vaultErr := s.searchCorpus("doc", "docs_fts", "docs_fts_stem", query, limit, hitFilter{shape: "vault"})
	if vaultErr != nil {
		slog.Warn("vault FTS query failed", "err", vaultErr)
	} else {
		for _, h := range vhits {
			var docID int64
			var filePath, content string
			if err := s.readDB.QueryRow(
				`SELECT d.id, d.file_path, mnemo_text(d.content, d.content_z) FROM docs d WHERE d.id = ? AND d.kind = 'vault'`,
				h.rowid,
			).Scan(&docID, &filePath, &content); err != nil {
				continue
			}
			if len(content) > 500 {
				content = content[:497] + "..."
			}
			results = append(results, SearchResult{
				MessageID:    int(-docID), // negative distinguishes from message row IDs
				SessionID:    filePath,
				Role:         "vault",
				Text:         content,
				Rank:         h.rank,
				UseFairScore: h.useFair,
				FairScore:    h.fair,
			})
		}
	}

	results = mergeBySourcePercentile(results)
	// Compaction summaries rank above transcript/vault hits (🎯T72):
	// prepend them best-rank-first so the dense layer wins, then let the
	// shared limit truncate the long tail.
	if len(compactionResults) > 0 {
		sort.SliceStable(compactionResults, func(i, j int) bool {
			return betterHit(compactionResults[i], compactionResults[j])
		})
		results = append(compactionResults, results...)
	}
	if len(results) > limit {
		results = results[:limit]
	}
	if len(results) == 0 {
		return nil, nil
	}

	// Fetch context messages for each transcript hit (skip vault and
	// compaction entries — neither has surrounding message context).
	if contextBefore > 0 || contextAfter > 0 {
		for i := range results {
			r := &results[i]
			if r.Role == "vault" || r.Role == "compaction" {
				continue
			}
			if contextBefore > 0 {
				r.Before = s.fetchContext(r.SessionID, r.MessageID, contextBefore, true, substantiveOnly)
			}
			if contextAfter > 0 {
				r.After = s.fetchContext(r.SessionID, r.MessageID, contextAfter, false, substantiveOnly)
			}
		}
	}

	return results, nil
}

// betterHit reports whether a should rank above b. During a stem
// migration FairScore is the comparable value (higher is better); a
// finished index still orders by FTS rank (more negative is better).
func betterHit(a, b SearchResult) bool {
	if a.UseFairScore || b.UseFairScore {
		if a.FairScore != b.FairScore {
			return a.FairScore > b.FairScore
		}
	}
	return a.Rank < b.Rank
}

// mergeBySourcePercentile re-orders a mixed slice of transcript and vault
// search hits so that BM25 ranks are compared on a source-relative scale
// rather than as raw scores.
//
// SQLite FTS5 BM25 scores from messages_fts and docs_fts are NOT directly
// comparable: BM25 calibrates against the corpus (doc-length distribution
// and IDF), so a rank of -3.5 from one corpus and -3.5 from the other were
// computed against different denominators. Sorting by raw rank tends to
// clump one source above the other regardless of true relevance.
//
// Fix: rank each hit by its position within its own source (best=0.0,
// worst=1.0) and sort the merged slice by that percentile. Raw rank is
// the tiebreaker so within-source order is preserved. The "vault" role
// distinguishes vault hits; everything else is treated as a transcript
// hit.
func mergeBySourcePercentile(results []SearchResult) []SearchResult {
	if len(results) <= 1 {
		return results
	}
	percentile := make([]float64, len(results))
	assignPercentiles := func(matches func(SearchResult) bool) {
		idxs := make([]int, 0, len(results))
		for i, r := range results {
			if matches(r) {
				idxs = append(idxs, i)
			}
		}
		sort.SliceStable(idxs, func(a, b int) bool {
			return betterHit(results[idxs[a]], results[idxs[b]])
		})
		n := len(idxs)
		for pos, i := range idxs {
			if n <= 1 {
				percentile[i] = 0
				continue
			}
			percentile[i] = float64(pos) / float64(n-1)
		}
	}
	assignPercentiles(func(r SearchResult) bool { return r.Role == "vault" })
	assignPercentiles(func(r SearchResult) bool { return r.Role != "vault" })

	order := make([]int, len(results))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		if percentile[order[a]] != percentile[order[b]] {
			return percentile[order[a]] < percentile[order[b]]
		}
		return betterHit(results[order[a]], results[order[b]])
	})
	sorted := make([]SearchResult, len(results))
	for i, idx := range order {
		sorted[i] = results[idx]
	}
	return sorted
}

// fetchContext retrieves messages before or after a given message ID within the same session.
// If substantiveOnly is true, only non-noise user/assistant messages are included.
func (s *Store) fetchContext(sessionID string, messageID int, count int, before, substantiveOnly bool) []ContextMessage {
	filter := ""
	if substantiveOnly {
		filter = " AND is_noise = 0 AND role IN ('user', 'assistant')"
	}
	var q string
	if before {
		q = `SELECT id, role, mnemo_text(text, text_z), timestamp FROM messages
			WHERE session_id = ? AND id < ?` + filter + ` ORDER BY id DESC LIMIT ?`
	} else {
		q = `SELECT id, role, mnemo_text(text, text_z), timestamp FROM messages
			WHERE session_id = ? AND id > ?` + filter + ` ORDER BY id ASC LIMIT ?`
	}

	rows, err := s.readDB.Query(q, sessionID, messageID, count)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var msgs []ContextMessage
	for rows.Next() {
		var m ContextMessage
		if err := rows.Scan(&m.ID, &m.Role, &m.Text, &m.Timestamp); err != nil {
			continue
		}
		if len(m.Text) > 500 {
			m.Text = m.Text[:497] + "..."
		}
		msgs = append(msgs, m)
	}

	// Reverse "before" results so they're in chronological order.
	if before {
		for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
			msgs[i], msgs[j] = msgs[j], msgs[i]
		}
	}
	return msgs
}

// ListSessions returns session summaries, filtered and sorted.
func (s *Store) ListSessions(sessionType string, minMessages int, limit int, projectFilter, repoFilter, workTypeFilter string) ([]SessionInfo, error) {

	if sessionType == "" {
		sessionType = "interactive"
	}
	if minMessages <= 0 {
		minMessages = 6
	}
	if limit <= 0 {
		limit = 30
	}

	where := []string{"substantive_msgs >= ?"}
	args := []any{minMessages}

	if sessionType != "all" {
		where = append(where, "session_type = ?")
		args = append(args, sessionType)
	}
	if projectFilter != "" {
		where = append(where, "project LIKE ?")
		args = append(args, "%"+projectFilter+"%")
	}
	if repoFilter != "" {
		where = append(where, "repo LIKE ?")
		args = append(args, "%"+repoFilter+"%")
	}
	if workTypeFilter != "" {
		where = append(where, "work_type = ?")
		args = append(args, workTypeFilter)
	}

	args = append(args, limit)

	withAccount := s.Have(CapSchemaCurrent)
	cols := `session_id, project, session_type, repo, git_branch, work_type, topic,
			total_msgs, substantive_msgs, first_msg, last_msg`
	if withAccount {
		cols = `session_id, project, session_type, repo, git_branch, work_type, topic,
			claude_home, account_email,
			total_msgs, substantive_msgs, first_msg, last_msg`
	}
	q := `SELECT ` + cols + `
		FROM sessions
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY last_msg DESC
		LIMIT ?`

	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []SessionInfo
	for rows.Next() {
		var si SessionInfo
		var scanErr error
		if withAccount {
			scanErr = rows.Scan(&si.SessionID, &si.Project, &si.SessionType,
				&si.Repo, &si.GitBranch, &si.WorkType, &si.Topic,
				&si.ClaudeHome, &si.AccountEmail,
				&si.TotalMsgs, &si.SubstantiveMsgs, &si.FirstMsg, &si.LastMsg)
		} else {
			scanErr = rows.Scan(&si.SessionID, &si.Project, &si.SessionType,
				&si.Repo, &si.GitBranch, &si.WorkType, &si.Topic,
				&si.TotalMsgs, &si.SubstantiveMsgs, &si.FirstMsg, &si.LastMsg)
		}
		if scanErr != nil {
			continue
		}
		results = append(results, si)
	}
	return results, nil
}

// Stats returns detailed index statistics broken down by session type.
func (s *Store) Stats() (*StatsResult, error) {

	rows, err := s.readDB.Query(`
		SELECT
			session_type,
			COUNT(*) AS sessions,
			SUM(total_msgs) AS total_msgs,
			SUM(substantive_msgs) AS substantive_msgs,
			SUM(total_msgs - substantive_msgs) AS noise_msgs
		FROM session_summary
		GROUP BY session_type
		ORDER BY sessions DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result StatsResult
	for rows.Next() {
		var ts TypeStats
		if err := rows.Scan(&ts.SessionType, &ts.Sessions, &ts.TotalMsgs,
			&ts.SubstantiveMsgs, &ts.NoiseMsgs); err != nil {
			continue
		}
		result.TotalSessions += ts.Sessions
		result.TotalMessages += ts.TotalMsgs
		result.ByType = append(result.ByType, ts)
	}

	// Per-stream backfill status.
	if strRows, strErr := s.readDB.Query(`
		SELECT stream, last_backfill, files_indexed, files_on_disk
		FROM ingest_status
		ORDER BY stream
	`); strErr == nil {
		for strRows.Next() {
			var b BackfillStatus
			if scanErr := strRows.Scan(&b.Stream, &b.LastBackfill, &b.FilesIndexed, &b.FilesOnDisk); scanErr == nil {
				result.Streams = append(result.Streams, b)
			}
		}
		strRows.Close()
	}

	wt := s.WatchTelemetrySnapshot()
	result.Watch = &wt

	return &result, nil
}

// ListRepos returns a list of repositories with session counts and last activity.
// The optional filter supports bare names ("mnemo"), org/repo paths
// ("marcelocantos/mnemo"), and globs ("marcelocantos/sql*").
func (s *Store) ListRepos(filter string) ([]RepoInfo, error) {

	// Convert glob-style filter to SQL LIKE pattern.
	var where string
	var args []any
	if filter != "" {
		pattern := strings.ReplaceAll(filter, "*", "%")
		if !strings.ContainsAny(pattern, "/%") {
			// Bare name: match anywhere in repo or cwd.
			pattern = "%" + pattern + "%"
		} else if !strings.Contains(pattern, "%") {
			// Exact org/repo or path fragment: substring match.
			pattern = "%" + pattern + "%"
		}
		where = "WHERE (sm.repo LIKE ? OR sm.cwd LIKE ?)"
		args = []any{pattern, pattern}
	}

	// CTE so the subselects below can reference display_repo.
	// SQLite does not propagate outer-SELECT aliases into inline
	// subqueries (unlike PostgreSQL), so a flat SELECT with inline
	// sub-selects against the alias fails with "no such column".
	//
	// Inner sub-selects pick:
	//   - the shortest CLAUDE.md path per repo as the canonical root
	//     (subdirectory CLAUDE.md files are usually scoped notes,
	//     not the project summary). LENGTH() ordering is cheap and
	//     deterministic.
	//   - MAX(commit_date) per repo for the last-commit signal.
	q := `
		WITH base AS (
			SELECT
				CASE WHEN sm.repo != '' THEN sm.repo ELSE sm.cwd END AS display_repo,
				MAX(sm.cwd) AS path,
				COUNT(DISTINCT sm.session_id) AS sessions,
				MAX(ss.last_msg) AS last_activity
			FROM session_meta sm
			JOIN session_summary ss ON ss.session_id = sm.session_id
			` + where + `
			GROUP BY display_repo
			HAVING display_repo != ''
		)
		SELECT
			base.display_repo,
			base.path,
			base.sessions,
			base.last_activity,
			(
				SELECT cc.content
				FROM claude_configs cc
				WHERE cc.repo = base.display_repo
				ORDER BY LENGTH(cc.file_path) ASC
				LIMIT 1
			) AS claude_md_content,
			(
				SELECT MAX(gc.commit_date)
				FROM git_commits gc
				WHERE gc.repo = base.display_repo
			) AS last_commit
		FROM base
		ORDER BY base.last_activity DESC
	`

	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []RepoInfo
	for rows.Next() {
		var r RepoInfo
		var claudeMD, lastCommit sql.NullString
		if err := rows.Scan(&r.Repo, &r.Path, &r.Sessions, &r.LastActivity,
			&claudeMD, &lastCommit); err != nil {
			continue
		}
		if claudeMD.Valid {
			r.Summary = extractClaudeMDSummary(claudeMD.String)
		}
		if lastCommit.Valid {
			r.LastCommit = lastCommit.String
			if len(r.LastCommit) > 19 {
				r.LastCommit = r.LastCommit[:19]
			}
		}
		results = append(results, r)
	}

	// Decorate with the latest CLAUDE.md review verdict (🎯T41).
	// Done in a second pass so the SQL above stays simple — the
	// number of repos is small (tens, not millions) and each
	// LatestReview is a single indexed lookup. Failures here are
	// non-fatal: a repo without a review just gets empty fields.
	for i := range results {
		rev, err := s.LatestReview(results[i].Repo)
		if err != nil || rev == nil {
			continue
		}
		results[i].SummaryVerdict = rev.Verdict
		results[i].SummaryReviewedAt = rev.ReviewedAt
	}
	return results, nil
}

// extractClaudeMDSummary pulls a one-line summary out of CLAUDE.md
// content: skip leading blank lines and top-level headings, take the
// first non-blank line of body prose, then the first sentence of that
// line. Capped at 120 chars so the at-a-glance view stays scannable.
//
// This is best-effort prose extraction, not Markdown parsing — bullet
// lists and code fences are rare as the FIRST body content of a
// CLAUDE.md, and falling through to "use the first non-empty line"
// gives a useful answer even on edge cases.
func extractClaudeMDSummary(content string) string {
	const maxLen = 120
	for line := range strings.Lines(content) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// First sentence: split on ". " (period + space) which
		// catches normal English; fall through to the whole line if
		// no sentence boundary is found.
		if idx := strings.Index(line, ". "); idx > 0 && idx < maxLen {
			line = line[:idx+1]
		}
		if len(line) > maxLen {
			line = line[:maxLen-1] + "…"
		}
		return line
	}
	return ""
}

// RecentActivity returns per-repo summaries of session activity within the
// given recency window. Only interactive sessions are included.
func (s *Store) RecentActivity(days int, repoFilter string) ([]RecentActivityInfo, error) {

	if days <= 0 {
		days = 7
	}

	where := []string{
		"ss.session_type = 'interactive'",
		"ss.last_msg >= datetime('now', ?)",
	}
	args := []any{fmt.Sprintf("-%d days", days)}

	if repoFilter != "" {
		where = append(where, "(sm.repo LIKE ? OR sm.cwd LIKE ?)")
		pattern := "%" + repoFilter + "%"
		args = append(args, pattern, pattern)
	}

	q := `
		SELECT
			CASE WHEN sm.repo != '' THEN sm.repo ELSE sm.cwd END AS display_repo,
			MAX(sm.cwd) AS path,
			COUNT(DISTINCT ss.session_id) AS sessions,
			SUM(ss.substantive_msgs) AS messages,
			MAX(ss.last_msg) AS last_activity,
			GROUP_CONCAT(DISTINCT NULLIF(sm.work_type, '')) AS work_types,
			GROUP_CONCAT(DISTINCT NULLIF(sm.topic, '')) AS topics
		FROM session_summary ss
		JOIN session_meta sm ON sm.session_id = ss.session_id
		WHERE ` + strings.Join(where, " AND ") + `
		GROUP BY display_repo
		HAVING display_repo != ''
		ORDER BY last_activity DESC
	`

	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []RecentActivityInfo
	for rows.Next() {
		var r RecentActivityInfo
		var workTypes, topics sql.NullString
		if err := rows.Scan(&r.Repo, &r.Path, &r.Sessions, &r.Messages,
			&r.LastActivity, &workTypes, &topics); err != nil {
			continue
		}
		if workTypes.Valid && workTypes.String != "" {
			r.WorkTypes = strings.Split(workTypes.String, ",")
		}
		if topics.Valid && topics.String != "" {
			r.Topics = strings.Split(topics.String, ",")
		}
		results = append(results, r)
	}
	return results, nil
}

// Usage returns aggregated token usage statistics from the entries table.
// Use UsageParams to specify the window, filters, and grouping.
//
// groupBy supports: "day" (default), "model", "repo", "session", "block".
//
// The 5-hour billing block algorithm (group_by="block") mirrors ccusage:
//   - Sort assistant messages by timestamp.
//   - Floor the first message's timestamp to the UTC hour → block start.
//   - Messages within 5 hours of the block start fall in the same block.
//   - When the gap from the previous message exceeds 5 hours, or the total
//     span from the block start exceeds 5 hours, close the current block and
//     open a new one (floored to the UTC hour of the new message).
//
// This produces billing-aligned blocks matching what /cost and ccusage report.
func (s *Store) Usage(p UsageParams) (*UsageResult, error) {

	groupBy := p.GroupBy
	if groupBy == "" {
		groupBy = "day"
	}

	// Resolve time window.
	var sinceExpr, untilExpr string
	result := &UsageResult{}
	if p.Since != "" || p.Until != "" {
		// Explicit since/until window overrides days.
		if p.Since != "" {
			sinceExpr = p.Since
			result.Since = p.Since
		} else {
			sinceExpr = "1970-01-01T00:00:00Z"
		}
		if p.Until != "" {
			untilExpr = p.Until
			result.Until = p.Until
		} else {
			untilExpr = time.Now().UTC().Format(time.RFC3339)
		}
	} else {
		days := p.Days
		if days <= 0 {
			days = 30
		}
		result.Days = days
		sinceExpr = time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour).Format(time.RFC3339)
		untilExpr = time.Now().UTC().Format(time.RFC3339)
	}

	// Build GROUP BY expression. Outer SELECT is FROM billable e — only
	// columns projected by the CTE are in scope. session_meta (sm) is joined
	// inside the CTE only; repo/cwd must be lifted as billable.repo_key
	// (dashboard Cost by Repo 500: "no such column: sm.repo").
	var groupExpr, periodExpr string
	switch groupBy {
	case "model":
		groupExpr = "e.model"
		periodExpr = "e.model"
	case "repo":
		groupExpr = "e.repo_key"
		periodExpr = "e.repo_key"
	case "session":
		groupExpr = "e.session_id"
		periodExpr = "e.session_id"
	case "block":
		// Block grouping is done in Go after fetching per-message rows.
		groupExpr = "" // handled below
		periodExpr = ""
	default: // "day"
		groupExpr = "date(e.timestamp)"
		periodExpr = "date(e.timestamp)"
	}

	where := []string{
		"e.type = 'assistant'",
		"e.timestamp >= ?",
		"e.timestamp <= ?",
	}
	args := []any{sinceExpr, untilExpr}

	if p.RepoFilter != "" {
		where = append(where, "(sm.repo LIKE ? OR sm.cwd LIKE ?)")
		pattern := "%" + p.RepoFilter + "%"
		args = append(args, pattern, pattern)
	}
	if p.Model != "" {
		where = append(where, "e.model_m LIKE ?")
		args = append(args, p.Model+"%")
	}

	// session_meta is joined unconditionally: the source is needed to
	// attribute quarantined volume (🎯T135), not just to filter by repo.
	joinClause := "LEFT JOIN session_meta sm ON sm.session_id = e.session_id"

	// For block grouping, fetch per-message rows and group in Go.
	if groupBy == "block" {
		return s.usageByBlock(result, where, args, joinClause, p.RepoFilter, p.Model)
	}

	// Always group by model too, so cost estimation is accurate.
	// Re-aggregate in Go when the requested groupBy isn't "model".
	//
	// For "day" grouping, LEFT JOIN reconciled_costs so we can surface
	// authoritative Anthropic Admin API costs alongside estimated costs
	// in a single round-trip (avoids a second concurrent DB connection
	// under the single-connection pool constraint).
	//
	// MAX(e.timestamp) is included to derive the freshness field without
	// a second query.
	reconcJoin := ""
	reconcCostCol := "NULL"
	if groupBy == "day" {
		reconcJoin = "LEFT JOIN reconciled_costs rc ON rc.date = date(e.timestamp)"
		reconcCostCol = "MIN(rc.cost_usd)" // MIN collapses the per-model GROUP
	}

	dedupKey := effectiveDedupKey()

	// Two corrections live in this query (🎯T135).
	//
	// DEDUPLICATION. The same billable call is recorded many times over —
	// more message ids appear twice in a real corpus than once, with the
	// usage block repeated verbatim. Summing the rows over-counts by 1.95x
	// to 2.83x depending on token class, and because the factor varies BY
	// CLASS no scalar correction exists. The inner query collapses to one
	// row per billable call first. Records with no message id (providers
	// that do not report one) fall back to their own uuid, so they are
	// counted once rather than dropped.
	//
	// PER-REQUEST TIERING. Long-context rates apply to a single request
	// that crosses the threshold, not to a day whose total does. Bucketing
	// on the per-record context size preserves that while still letting
	// SQL do the aggregation: a day of ordinary requests stays in the
	// under-threshold bucket where it belongs. Pricing the day's totals
	// instead inflates by nearly 2x.
	q := fmt.Sprintf(`
		WITH billable AS (
			SELECT
				e.timestamp AS timestamp,
				e.model_m AS model,
				e.session_id AS session_id,
				COALESCE(sm.source, 'unknown') AS source,
				MAX(CASE WHEN COALESCE(sm.repo, '') != '' THEN sm.repo ELSE COALESCE(sm.cwd, '') END) AS repo_key,
				CASE WHEN COALESCE(%s, '') = '' THEN 0 ELSE 1 END AS keyed,
				MAX(COALESCE(e.input_tokens_m, 0))          AS input_tokens,
				MAX(COALESCE(e.output_tokens_m, 0))         AS output_tokens,
				MAX(COALESCE(e.cache_read_tokens_m, 0))     AS cache_read_tokens,
				MAX(COALESCE(e.cache_creation_tokens_m, 0)) AS cache_creation_tokens,
				MAX(COALESCE(%s, 0)) AS cw5m,
				MAX(COALESCE(%s, 0)) AS cw1h
			FROM entries e
			%s
			WHERE %s
			GROUP BY %s
		)
		SELECT
			%s AS period,
			COALESCE(e.model, '') AS model,
			e.source AS source,
			e.keyed AS keyed,
			CASE WHEN (e.input_tokens + e.cache_read_tokens + e.cache_creation_tokens)
			          > %d THEN 1 ELSE 0 END AS over_threshold,
			COALESCE(SUM(e.input_tokens), 0) AS input_tokens,
			COALESCE(SUM(e.output_tokens), 0) AS output_tokens,
			COALESCE(SUM(e.cache_read_tokens), 0) AS cache_read_tokens,
			COALESCE(SUM(e.cache_creation_tokens), 0) AS cache_creation_tokens,
			COALESCE(SUM(e.cw5m), 0) AS cw5m,
			COALESCE(SUM(e.cw1h), 0) AS cw1h,
			COUNT(*) AS messages,
			%s AS reconciled_cost_usd,
			MAX(e.timestamp) AS max_ts
		FROM billable e
		%s
		GROUP BY %s, e.model, e.source, e.keyed, over_threshold
		ORDER BY period DESC
	`, sqlMessageID, sqlCacheWrite5m, sqlCacheWrite1h,
		joinClause, strings.Join(where, " AND "), dedupGroupSQL(dedupKey),
		periodExpr, LongContextThreshold, reconcCostCol, reconcJoin, groupExpr)

	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}

	// Accumulate per-(period, model) rows, computing accurate costs.
	// NOTE: rows.Close() is called explicitly after the loop so the DB
	// connection is released before the activeHours follow-on query.
	// With db.SetMaxOpenConns(1), holding rows open while issuing a
	// second Query() blocks indefinitely.
	merged := map[string]*UsageRow{} // period → aggregated row
	var order []string

	// Track per-period estimated/reconciled cost presence for "mixed" detection.
	// mergedEstimated[period] = true if any row in that period used estimated cost.
	// mergedReconciled[period] = true if any row used reconciled cost.
	mergedEstimated := map[string]bool{}
	mergedReconciled := map[string]bool{}

	totalEstimated := false
	totalReconciled := false
	unpricedModels := map[string]bool{}

	var maxTS string // track overall freshness
	uncounted := map[string]*UncountedVolume{}
	var uncountedOrder []string
	// Cards are selected per bucket by the bucket's own timestamp
	// (contemporaneous pricing, 🎯T135), memoised here because a day-
	// grouped month asks the same question thirty times.
	cards := map[string]*RateCard{}
	cardFor := func(ts string) *RateCard {
		day := ts
		if len(day) > 10 {
			day = day[:10]
		}
		if c, ok := cards[day]; ok {
			return c
		}
		at, err := parseTimestamp(ts)
		if err != nil {
			at = time.Now()
		}
		c := RateCardAsOf(at)
		cards[day] = c
		return c
	}
	for rows.Next() {
		var period, rowModel, rowSource string
		var keyed, overThreshold int
		var input, output, cacheRead, cacheCreate, cw5m, cw1h int64
		var msgs int
		var reconciledCost sql.NullFloat64
		var rowMaxTS string
		if err := rows.Scan(&period, &rowModel, &rowSource, &keyed, &overThreshold,
			&input, &output, &cacheRead, &cacheCreate, &cw5m, &cw1h, &msgs,
			&reconciledCost, &rowMaxTS); err != nil {
			continue
		}
		if rowMaxTS > maxTS {
			maxTS = rowMaxTS
		}
		if keyed == 0 {
			// No deduplication key, so this volume is not a quantity.
			// Quarantine it into its own report rather than adding it to
			// a total that claims to be deduplicated (🎯T135).
			u, ok := uncounted[rowSource]
			if !ok {
				u = &UncountedVolume{Source: rowSource, Reason: uncountedReason(rowSource)}
				uncounted[rowSource] = u
				uncountedOrder = append(uncountedOrder, rowSource)
			}
			u.Records += msgs
			u.InputTokens += input
			u.OutputTokens += output
			u.CacheReadTokens += cacheRead
			u.CacheCreationTokens += cacheCreate
			continue
		}
		// Every record in this bucket shares a tier, so the bucket can be
		// priced as one without losing per-request tiering (🎯T135).
		estimatedCost, priced := priceBucket(cardFor(rowMaxTS), rowModel, overThreshold == 1, TokenCounts{
			Input: input, Output: output, CacheRead: cacheRead,
			CacheWrite5m: cw5m, CacheWrite1h: cw1h,
			CacheWriteFlat: cacheCreate - cw5m - cw1h,
		})
		if !priced {
			// No rate for this model. Report the tokens and leave the cost
			// alone: an unpriced model must never read as free, and must
			// never borrow another model's rates — that is how 27 billion
			// Codex tokens came to be billed at Anthropic's.
			unpricedModels[rowModel] = true
		}

		// Use the reconciled cost (from Anthropic Admin API) when available;
		// fall back to the locally-computed estimate otherwise.
		var rowCost float64
		rowReconciled := false
		if reconciledCost.Valid {
			rowCost = reconciledCost.Float64
			rowReconciled = true
		} else {
			rowCost = estimatedCost
		}

		if groupBy == "model" {
			// Each model is its own row — no merging needed.
			src := "estimated"
			if rowReconciled {
				src = "reconciled"
			}
			result.Rows = append(result.Rows, UsageRow{
				Period: period, Model: period,
				InputTokens: input, OutputTokens: output,
				CacheReadTokens: cacheRead, CacheCreationTokens: cacheCreate,
				Messages: msgs, CostUSD: rowCost, Source: src,
			})
		} else {
			r, ok := merged[period]
			if !ok {
				r = &UsageRow{Period: period}
				if groupBy == "repo" {
					r.Repo = period
				}
				if groupBy == "session" {
					r.SessionID = period
				}
				merged[period] = r
				order = append(order, period)
			}
			r.InputTokens += input
			r.OutputTokens += output
			r.CacheReadTokens += cacheRead
			r.CacheCreationTokens += cacheCreate
			r.Messages += msgs
			if rowReconciled {
				// For day grouping, the reconciled cost covers all models in
				// that day; only add it once (first model hit sets the cost,
				// subsequent models in same day add 0 to avoid double-counting).
				if !mergedReconciled[period] {
					r.CostUSD += rowCost
					mergedReconciled[period] = true
				}
			} else {
				r.CostUSD += rowCost
				mergedEstimated[period] = true
			}
		}

		if rowReconciled {
			totalReconciled = true
		} else {
			totalEstimated = true
		}

		result.Total.InputTokens += input
		result.Total.OutputTokens += output
		result.Total.CacheReadTokens += cacheRead
		result.Total.CacheCreationTokens += cacheCreate
		result.Total.Messages += msgs
		result.Total.CostUSD += rowCost
	}

	// Release the DB connection before issuing any follow-on queries.
	rows.Close()

	for _, k := range uncountedOrder {
		result.Uncounted = append(result.Uncounted, *uncounted[k])
	}

	if groupBy != "model" {
		for _, k := range order {
			r := merged[k]
			// Set source per-row.
			if mergedReconciled[k] && mergedEstimated[k] {
				r.Source = "mixed"
			} else if mergedReconciled[k] {
				r.Source = "reconciled"
			} else {
				r.Source = "estimated"
			}
			result.Rows = append(result.Rows, *r)
		}
	}
	result.Total.Period = "total"
	if totalReconciled && totalEstimated {
		result.Total.Source = "mixed"
	} else if totalReconciled {
		result.Total.Source = "reconciled"
	} else {
		result.Total.Source = "estimated"
	}

	// The prices behind every figure above. Reported because a cost that
	// cannot be traced to a rate card and a date cannot be checked, and
	// checking is the point (🎯T135).
	if c := LoadRateCard(); c != nil && !c.FetchedAt.IsZero() {
		result.RateCardFetchedAt = c.FetchedAt.UTC().Format(time.RFC3339)
	}

	// Freshness: timestamp of most-recently ingested assistant message,
	// collected from MAX(e.timestamp) during the main iteration.
	if maxTS != "" {
		result.Freshness = maxTS
		for m := range unpricedModels {
			if m != "" {
				result.UnpricedModels = append(result.UnpricedModels, m)
			}
		}
		sort.Strings(result.UnpricedModels)
	}

	// Compute hourly rate from the actual time span of assistant messages.
	var activeHoursErr error
	var activeHoursVal float64
	if result.Days > 0 {
		activeHoursVal, activeHoursErr = s.activeHours(result.Days, p.RepoFilter, p.Model)
	} else {
		activeHoursVal, activeHoursErr = s.activeHoursRange(sinceExpr, untilExpr, p.RepoFilter, p.Model)
	}
	if activeHoursErr == nil && activeHoursVal > 0 {
		result.HourlyRate = &HourlyRate{
			ActiveHours:     activeHoursVal,
			InputPerHour:    float64(result.Total.InputTokens) / activeHoursVal,
			OutputPerHour:   float64(result.Total.OutputTokens) / activeHoursVal,
			CostPerHour:     result.Total.CostUSD / activeHoursVal,
			MessagesPerHour: float64(result.Total.Messages) / activeHoursVal,
		}
	}

	return result, nil
}

// usageByBlock groups assistant messages into 5-hour billing blocks.
// The block boundary algorithm mirrors ccusage/_session-blocks.ts:
//   - Floor the first message timestamp to the UTC hour → blockStart.
//   - Messages whose timestamp is within 5 hours of blockStart, AND whose
//     gap from the previous message is ≤ 5 hours, belong to the same block.
//   - Otherwise, close the block and open a new one.
func (s *Store) usageByBlock(
	result *UsageResult,
	where []string, args []any,
	joinClause, repoFilter, model string,
) (*UsageResult, error) {
	// Blocks get the same deduplication, TTL split and quarantine as every
	// other grouping (🎯T135). They previously got none of it: this path
	// summed raw rows, so it over-counted by the same 1.95x-2.83x, priced
	// unkeyed sources at Anthropic's rates, and flattened the cache-write
	// tiers. Being a different GROUP BY is not a reason to be a different
	// calculation.
	q := fmt.Sprintf(`
		WITH billable AS (
			SELECT
				e.timestamp AS timestamp,
				COALESCE(e.model_m, '') AS model,
				COALESCE(sm.source, 'unknown') AS source,
				CASE WHEN COALESCE(%s, '') = '' THEN 0 ELSE 1 END AS keyed,
				MAX(COALESCE(e.input_tokens_m, 0))             AS input_tokens,
				MAX(COALESCE(e.output_tokens_m, 0))            AS output_tokens,
				MAX(COALESCE(e.cache_read_tokens_m, 0))        AS cache_read_tokens,
				MAX(COALESCE(e.cache_creation_tokens_m, 0))    AS cache_creation_tokens,
				MAX(COALESCE(%s, 0)) AS cw5m,
				MAX(COALESCE(%s, 0)) AS cw1h
			FROM entries e
			%s
			WHERE %s
			GROUP BY %s
		)
		SELECT timestamp, model, source, keyed,
		       input_tokens, output_tokens, cache_read_tokens,
		       cache_creation_tokens, cw5m, cw1h
		FROM billable
		ORDER BY timestamp ASC
	`, sqlMessageID, sqlCacheWrite5m, sqlCacheWrite1h,
		joinClause, strings.Join(where, " AND "), dedupGroupSQL(effectiveDedupKey()))

	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type msgRow struct {
		ts          time.Time
		model       string
		input       int64
		output      int64
		cacheRead   int64
		cacheCreate int64
		cw5m        int64
		cw1h        int64
	}

	var msgs []msgRow
	var maxTS time.Time
	uncounted := map[string]*UncountedVolume{}
	var uncountedOrder []string
	for rows.Next() {
		var tsStr, mdl, src string
		var keyed int
		var inp, out, cr, cc, cw5m, cw1h int64
		if err := rows.Scan(&tsStr, &mdl, &src, &keyed,
			&inp, &out, &cr, &cc, &cw5m, &cw1h); err != nil {
			continue
		}
		ts, err := parseTimestamp(tsStr)
		if err != nil {
			continue
		}
		if ts.After(maxTS) {
			maxTS = ts
		}
		if keyed == 0 {
			u, ok := uncounted[src]
			if !ok {
				u = &UncountedVolume{Source: src, Reason: uncountedReason(src)}
				uncounted[src] = u
				uncountedOrder = append(uncountedOrder, src)
			}
			u.Records++
			u.InputTokens += inp
			u.OutputTokens += out
			u.CacheReadTokens += cr
			u.CacheCreationTokens += cc
			continue
		}
		msgs = append(msgs, msgRow{ts, mdl, inp, out, cr, cc, cw5m, cw1h})
	}
	for _, k := range uncountedOrder {
		result.Uncounted = append(result.Uncounted, *uncounted[k])
	}

	const blockDur = 5 * time.Hour

	type blockState struct {
		start       time.Time
		lastMsg     time.Time
		cost        float64
		input       int64
		output      int64
		cacheRead   int64
		cacheCreate int64
		messages    int
	}

	var blocks []blockState
	var cur *blockState

	for _, m := range msgs {
		// Unpriced models contribute zero to a block's cost; their tokens
		// still count. Surfacing that per block is 🎯T135's reporting job,
		// not this loop's.
		cost, _ := EstimateCost(m.model, TokenCounts{
			Input: m.input, Output: m.output, CacheRead: m.cacheRead,
			CacheWrite5m: m.cw5m, CacheWrite1h: m.cw1h,
			CacheWriteFlat: m.cacheCreate - m.cw5m - m.cw1h,
		})

		if cur == nil {
			// Floor to UTC hour.
			start := m.ts.UTC().Truncate(time.Hour)
			cur = &blockState{start: start, lastMsg: m.ts}
		} else {
			sinceStart := m.ts.Sub(cur.start)
			sinceLastMsg := m.ts.Sub(cur.lastMsg)
			if sinceStart > blockDur || sinceLastMsg > blockDur {
				// Close current block, start new one.
				blocks = append(blocks, *cur)
				start := m.ts.UTC().Truncate(time.Hour)
				cur = &blockState{start: start, lastMsg: m.ts}
			} else {
				cur.lastMsg = m.ts
			}
		}
		cur.cost += cost
		cur.input += m.input
		cur.output += m.output
		cur.cacheRead += m.cacheRead
		cur.cacheCreate += m.cacheCreate
		cur.messages++
		result.Total.InputTokens += m.input
		result.Total.OutputTokens += m.output
		result.Total.CacheReadTokens += m.cacheRead
		result.Total.CacheCreationTokens += m.cacheCreate
		result.Total.Messages++
		result.Total.CostUSD += cost
	}
	if cur != nil {
		blocks = append(blocks, *cur)
	}

	// Emit rows newest-first.
	for i := len(blocks) - 1; i >= 0; i-- {
		b := blocks[i]
		endTime := b.start.Add(blockDur)
		period := fmt.Sprintf("%s/%s", b.start.UTC().Format(time.RFC3339), endTime.UTC().Format(time.RFC3339))
		result.Rows = append(result.Rows, UsageRow{
			Period:              period,
			InputTokens:         b.input,
			OutputTokens:        b.output,
			CacheReadTokens:     b.cacheRead,
			CacheCreationTokens: b.cacheCreate,
			Messages:            b.messages,
			CostUSD:             b.cost,
			Source:              "estimated",
		})
	}
	result.Total.Period = "total"
	result.Total.Source = "estimated"
	if !maxTS.IsZero() {
		result.Freshness = maxTS.UTC().Format(time.RFC3339Nano)
	}

	return result, nil
}

// parseTimestamp parses a SQLite timestamp string in RFC3339 or datetime format.
func parseTimestamp(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("unparseable timestamp: %s", s)
}

// UpsertReconciledCost stores or updates an authoritative cost figure from the
// Anthropic Admin API for a given UTC calendar date.
func (s *Store) UpsertReconciledCost(date string, costUSD float64) error {
	_, err := s.writeDB.Exec(`
		INSERT INTO reconciled_costs(date, cost_usd, fetched_at)
		VALUES (?, ?, datetime('now'))
		ON CONFLICT(date) DO UPDATE SET cost_usd=excluded.cost_usd, fetched_at=excluded.fetched_at
	`, date, costUSD)
	return err
}

// activeHours estimates the number of active hours of assistant usage within
// the given period. It sums intra-session time spans, treating any gap between
// consecutive messages > 30 minutes as idle time.
func (s *Store) activeHours(days int, repoFilter, model string) (float64, error) {
	where := []string{
		"e.type = 'assistant'",
		"e.timestamp >= datetime('now', ?)",
	}
	args := []any{fmt.Sprintf("-%d days", days)}

	needJoin := repoFilter != ""
	if repoFilter != "" {
		where = append(where, "(sm.repo LIKE ? OR sm.cwd LIKE ?)")
		pattern := "%" + repoFilter + "%"
		args = append(args, pattern, pattern)
	}
	if model != "" {
		where = append(where, "e.model_m LIKE ?")
		args = append(args, model+"%")
	}

	joinClause := ""
	if needJoin {
		joinClause = "LEFT JOIN session_meta sm ON sm.session_id = e.session_id"
	}

	q := fmt.Sprintf(`
		SELECT e.session_id, e.timestamp
		FROM entries e
		%s
		WHERE %s
		ORDER BY e.session_id, e.timestamp
	`, joinClause, strings.Join(where, " AND "))

	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	const idleThreshold = 30 * time.Minute
	var totalActive time.Duration
	var prevSession string
	var prevTime time.Time

	for rows.Next() {
		var sessionID, ts string
		if err := rows.Scan(&sessionID, &ts); err != nil {
			continue
		}
		t, err := time.Parse("2006-01-02 15:04:05", ts)
		if err != nil {
			t, err = time.Parse(time.RFC3339, ts)
			if err != nil {
				continue
			}
		}

		if sessionID == prevSession && !prevTime.IsZero() {
			gap := t.Sub(prevTime)
			if gap > 0 && gap <= idleThreshold {
				totalActive += gap
			}
		}
		prevSession = sessionID
		prevTime = t
	}

	hours := totalActive.Hours()
	// If there's data but all within a single message per session, return a
	// minimum of the number of distinct sessions × 1 minute as a floor.
	if hours == 0 {
		return 0, nil
	}
	return hours, nil
}

// activeHoursRange is like activeHours but uses explicit since/until bounds.
func (s *Store) activeHoursRange(since, until, repoFilter, model string) (float64, error) {
	where := []string{
		"e.type = 'assistant'",
		"e.timestamp >= ?",
		"e.timestamp <= ?",
	}
	args := []any{since, until}

	needJoin := repoFilter != ""
	if repoFilter != "" {
		where = append(where, "(sm.repo LIKE ? OR sm.cwd LIKE ?)")
		pattern := "%" + repoFilter + "%"
		args = append(args, pattern, pattern)
	}
	if model != "" {
		where = append(where, "e.model_m LIKE ?")
		args = append(args, model+"%")
	}

	joinClause := ""
	if needJoin {
		joinClause = "LEFT JOIN session_meta sm ON sm.session_id = e.session_id"
	}

	q := fmt.Sprintf(`
		SELECT e.session_id, e.timestamp
		FROM entries e
		%s
		WHERE %s
		ORDER BY e.session_id, e.timestamp
	`, joinClause, strings.Join(where, " AND "))

	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	const idleThreshold = 30 * time.Minute
	var totalActive time.Duration
	var prevSession string
	var prevTime time.Time

	for rows.Next() {
		var sessionID, ts string
		if err := rows.Scan(&sessionID, &ts); err != nil {
			continue
		}
		t, err := parseTimestamp(ts)
		if err != nil {
			continue
		}
		if sessionID == prevSession && !prevTime.IsZero() {
			gap := t.Sub(prevTime)
			if gap > 0 && gap <= idleThreshold {
				totalActive += gap
			}
		}
		prevSession = sessionID
		prevTime = t
	}

	hours := totalActive.Hours()
	if hours == 0 {
		return 0, nil
	}
	return hours, nil
}

// PermissionSuggestion is a single tool or command pattern with usage count and allowedTools rule.
type PermissionSuggestion struct {
	ToolName   string `json:"tool_name"`
	Count      int    `json:"count"`
	Suggestion string `json:"suggestion"`
}

// PermissionsResult holds tool usage analysis with suggested allowedTools rules.
type PermissionsResult struct {
	Days         int                    `json:"days"`
	TopTools     []PermissionSuggestion `json:"top_tools"`
	BashCommands []PermissionSuggestion `json:"bash_commands,omitempty"`
}

// Permissions analyzes tool_use patterns to suggest allowedTools rules for settings.json.
func (s *Store) Permissions(days int, repoFilter string, limit int) (*PermissionsResult, error) {

	if days <= 0 {
		days = 30
	}
	if limit <= 0 {
		limit = 20
	}

	daysArg := fmt.Sprintf("-%d days", days)

	// Build optional repo filter clause.
	repoJoin := ""
	repoWhere := ""
	var repoArgs []any
	if repoFilter != "" {
		repoJoin = "JOIN session_meta sm ON sm.session_id = m.session_id"
		repoWhere = "AND (sm.repo LIKE ? OR sm.cwd LIKE ?)"
		pattern := "%" + repoFilter + "%"
		repoArgs = []any{pattern, pattern}
	}

	// Query 1: top tools by usage count.
	topQuery := fmt.Sprintf(`
		SELECT m.tool_name, COUNT(*) AS cnt
		FROM messages m
		JOIN entries_v e ON e.id = m.entry_id
		%s
		WHERE m.content_type = 'tool_use'
		  AND m.tool_name IS NOT NULL
		  AND e.timestamp >= datetime('now', ?)
		  %s
		GROUP BY m.tool_name
		ORDER BY cnt DESC
		LIMIT ?
	`, repoJoin, repoWhere)

	topArgs := append([]any{daysArg}, repoArgs...)
	topArgs = append(topArgs, limit)

	rows, err := s.readDB.Query(topQuery, topArgs...)
	if err != nil {
		return nil, fmt.Errorf("top tools query: %w", err)
	}
	defer rows.Close()

	result := &PermissionsResult{Days: days}
	for rows.Next() {
		var toolName string
		var cnt int
		if err := rows.Scan(&toolName, &cnt); err != nil {
			continue
		}
		result.TopTools = append(result.TopTools, PermissionSuggestion{
			ToolName:   toolName,
			Count:      cnt,
			Suggestion: toolName,
		})
	}
	rows.Close()

	// Query 2: Bash command prefix patterns.
	bashQuery := fmt.Sprintf(`
		SELECT
		  CASE
		    WHEN m.tool_command LIKE 'go %%' THEN 'go'
		    WHEN m.tool_command LIKE 'git %%' THEN 'git'
		    WHEN m.tool_command LIKE 'make%%' THEN 'make'
		    WHEN m.tool_command LIKE 'npm %%' THEN 'npm'
		    WHEN m.tool_command LIKE 'cargo %%' THEN 'cargo'
		    ELSE substr(m.tool_command, 1, instr(m.tool_command || ' ', ' ') - 1)
		  END AS cmd_prefix,
		  COUNT(*) AS cnt
		FROM messages m
		JOIN entries_v e ON e.id = m.entry_id
		%s
		WHERE m.content_type = 'tool_use'
		  AND m.tool_name = 'Bash'
		  AND m.tool_command IS NOT NULL
		  AND e.timestamp >= datetime('now', ?)
		  %s
		GROUP BY cmd_prefix
		ORDER BY cnt DESC
		LIMIT ?
	`, repoJoin, repoWhere)

	bashArgs := append([]any{daysArg}, repoArgs...)
	bashArgs = append(bashArgs, limit)

	bashRows, err := s.readDB.Query(bashQuery, bashArgs...)
	if err != nil {
		return nil, fmt.Errorf("bash commands query: %w", err)
	}
	defer bashRows.Close()

	for bashRows.Next() {
		var cmdPrefix string
		var cnt int
		if err := bashRows.Scan(&cmdPrefix, &cnt); err != nil {
			continue
		}
		if cmdPrefix == "" {
			continue
		}
		result.BashCommands = append(result.BashCommands, PermissionSuggestion{
			ToolName:   cmdPrefix,
			Count:      cnt,
			Suggestion: fmt.Sprintf("Bash(%s *)", cmdPrefix),
		})
	}

	return result, nil
}

// Status returns a rich status report: repos → sessions → truncated message excerpts.
func (s *Store) Status(days int, repoFilter string, maxSessions int, maxExcerpts int, truncateLen int) (*StatusResult, error) {

	if days <= 0 {
		days = 7
	}
	if maxSessions <= 0 {
		maxSessions = 3
	}
	if maxExcerpts <= 0 {
		maxExcerpts = 20
	}
	if truncateLen <= 0 {
		truncateLen = 200
	}

	// Fetch the repo → sessions → excerpts hierarchy in a single sqldeep
	// nested-projection query (🎯T94). The previous version ran 1 + R + R*S
	// queries (repos, then sessions per repo, then excerpts per session)
	// and stitched the tree in Go; this collapses them into one round-trip
	// whose result is the tree as JSON, one repo object per row.
	//
	// Mechanics worth knowing before editing this query:
	//   - Named params (:window etc.) are reused across nesting levels and
	//     are immune to sqldeep's clause reordering; positional `?` is not
	//     (sqldeep v0.23.0). repoFilter is optional via the :repoPat=''
	//     sentinel, so one query serves filtered and unfiltered calls.
	//   - A nested SELECT with a *direct* LIMIT transpiles to a singular
	//     object, not an array. So each level's LIMIT (maxSessions, and
	//     newest-maxExcerpts) is pushed into a wrapped subquery; the outer
	//     nested SELECT has no LIMIT and pluralises via json_group_array.
	//     The excerpts subquery takes id DESC LIMIT N to pick the newest N.
	//   - Array element order is NOT reliably controllable from SQL here:
	//     json_group_array follows the inner subquery's order, and an outer
	//     ORDER BY on the aggregate query is ignored. So the final ordering
	//     (sessions by recency desc, excerpts by id asc) and the byte-based
	//     truncation are done in the Go pass below. Excerpt truncation is
	//     byte-based + sets Truncated; SQLite substr is char-based and would
	//     diverge on multibyte text.
	const statusQuery = `
FROM (
  SELECT
    CASE WHEN sm.repo != '' THEN sm.repo ELSE sm.cwd END AS display_repo,
    MAX(sm.cwd) AS path,
    MAX(ss.last_msg) AS last_activity
  FROM session_summary ss
  JOIN session_meta sm ON sm.session_id = ss.session_id
  WHERE ss.session_type = 'interactive'
    AND ss.last_msg >= datetime('now', :window)
    AND (:repoPat = '' OR sm.repo LIKE :repoPat OR sm.cwd LIKE :repoPat)
  GROUP BY display_repo
  HAVING display_repo != ''
  ORDER BY last_activity DESC
) r
SELECT {
  repo: r.display_repo,
  path: r.path,
  last_activity: r.last_activity,
  sessions: SELECT {
    session_id: sess.session_id,
    last_msg: sess.last_msg,
    messages: sess.substantive_msgs,
    work_type: sess.work_type,
    topic: sess.topic,
    excerpts: SELECT { id: ex.id, role: ex.role, text: ex.text, timestamp: ex.timestamp }
      FROM (
        SELECT id, role, mnemo_text(text, text_z) AS text, timestamp FROM messages
        WHERE session_id = sess.session_id AND is_noise = 0 AND role IN ('user', 'assistant')
        ORDER BY id DESC LIMIT :maxExcerpts
      ) ex
  } FROM (
    SELECT ss.session_id AS session_id, ss.last_msg AS last_msg,
           ss.substantive_msgs AS substantive_msgs,
           COALESCE(sm.work_type, '') AS work_type, COALESCE(sm.topic, '') AS topic
    FROM session_summary ss
    JOIN session_meta sm ON sm.session_id = ss.session_id
    WHERE ss.session_type = 'interactive'
      AND ss.last_msg >= datetime('now', :window)
      AND (sm.repo = r.display_repo OR sm.cwd = r.path)
    ORDER BY ss.last_msg DESC LIMIT :maxSessions
  ) sess
}
`
	transpiled, err := sqldeep.Transpile(statusQuery)
	if err != nil {
		return nil, fmt.Errorf("status: transpile: %w", err)
	}

	repoPat := ""
	if repoFilter != "" {
		repoPat = "%" + repoFilter + "%"
	}

	repoRows, err := s.readDB.Query(transpiled,
		sql.Named("window", fmt.Sprintf("-%d days", days)),
		sql.Named("repoPat", repoPat),
		sql.Named("maxSessions", maxSessions),
		sql.Named("maxExcerpts", maxExcerpts),
	)
	if err != nil {
		return nil, fmt.Errorf("status: query: %w", err)
	}
	defer repoRows.Close()

	var repos []RepoStatus
	for repoRows.Next() {
		var blob []byte
		if err := repoRows.Scan(&blob); err != nil {
			continue
		}
		var r RepoStatus
		if err := json.Unmarshal(blob, &r); err != nil {
			continue
		}
		// Order the JSON arrays (json_group_array order is not reliable) and
		// truncate excerpts — all deterministic, on at most maxSessions ×
		// maxExcerpts rows. Sessions: most-recent first. Excerpts: oldest
		// first among the newest-N. Truncation is byte-based + sets the flag,
		// matching the pre-T94 behaviour (SQLite substr is char-based).
		sort.SliceStable(r.Sessions, func(a, b int) bool {
			return r.Sessions[a].LastMsg > r.Sessions[b].LastMsg
		})
		for si := range r.Sessions {
			exs := r.Sessions[si].Excerpts
			sort.SliceStable(exs, func(a, b int) bool { return exs[a].ID < exs[b].ID })
			for ei := range exs {
				if len(exs[ei].Text) > truncateLen {
					exs[ei].Text = exs[ei].Text[:truncateLen] + "..."
					exs[ei].Truncated = true
				}
			}
		}
		repos = append(repos, r)
	}
	if err := repoRows.Err(); err != nil {
		return nil, fmt.Errorf("status: scan: %w", err)
	}

	// Per-stream backfill status.
	var streams []BackfillStatus
	if strRows, strErr := s.readDB.Query(`
		SELECT stream, last_backfill, files_indexed, files_on_disk
		FROM ingest_status
		ORDER BY stream
	`); strErr == nil {
		for strRows.Next() {
			var b BackfillStatus
			if scanErr := strRows.Scan(&b.Stream, &b.LastBackfill, &b.FilesIndexed, &b.FilesOnDisk); scanErr == nil {
				streams = append(streams, b)
			}
		}
		strRows.Close()
	}

	// 🎯T75: attach the transcript-ingest freshness/lag diagnostics so a
	// stale or behind index is visible from mnemo_status itself.
	diag := s.IngestDiagnostics(repoFilter)

	return &StatusResult{Days: days, Diagnostics: diag, Repos: repos, Streams: streams}, nil
}

// SessionMessage is a single message from a session transcript.
type SessionMessage struct {
	ID        int    `json:"id"`
	Role      string `json:"role"`
	Text      string `json:"text"`
	Timestamp string `json:"timestamp"`
	IsNoise   bool   `json:"is_noise"`
}

// ReadSession returns messages from a specific session, ordered by ID.
func (s *Store) ReadSession(sessionID string, role string, offset int, limit int) ([]SessionMessage, error) {

	if limit <= 0 {
		limit = 50
	}

	// Resolve prefix: if exact match fails, try prefix.
	resolvedID, err := s.resolveSessionID(sessionID)
	if err != nil {
		return nil, err
	}

	where := []string{"session_id = ?"}
	args := []any{resolvedID}

	if role != "" {
		where = append(where, "role = ?")
		args = append(args, role)
	}

	args = append(args, limit, offset)

	q := `SELECT id, role, mnemo_text(text, text_z), timestamp, is_noise FROM messages
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY id ASC
		LIMIT ? OFFSET ?`

	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []SessionMessage
	for rows.Next() {
		var m SessionMessage
		var noise int
		if err := rows.Scan(&m.ID, &m.Role, &m.Text, &m.Timestamp, &noise); err != nil {
			continue
		}
		m.IsNoise = noise != 0
		results = append(results, m)
	}
	return results, nil
}

// ReadSessionAfter returns substantive (non-noise) messages for a
// session whose messages.id is strictly greater than afterID, ordered
// ascending and capped at limit (default 500). It is the cursor-based
// read the compactor uses to advance through a session window by
// window (🎯T68.2): unlike ReadSession's positional offset, passing
// the previous compaction's to-cursor as afterID yields the *next*
// span, so a session longer than one window fully converges across
// successive ticks instead of stalling on its first 500 messages.
//
// afterID is a messages.id (the value stored in compactions.entry_id_to
// — see the Compaction type for the key-space note). is_noise rows are
// excluded in SQL so the result matches the owed-predicate in
// SelectCompactionCandidates exactly: owed ⟺ this returns ≥1 row.
func (s *Store) ReadSessionAfter(sessionID string, afterID int64, limit int) ([]SessionMessage, error) {

	if limit <= 0 {
		limit = 500
	}

	resolvedID, err := s.resolveSessionID(sessionID)
	if err != nil {
		return nil, err
	}

	rows, err := s.readDB.Query(`
		SELECT id, role, mnemo_text(text, text_z), timestamp, is_noise FROM messages
		WHERE session_id = ? AND id > ? AND is_noise = 0
		ORDER BY id ASC
		LIMIT ?`, resolvedID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []SessionMessage
	for rows.Next() {
		var m SessionMessage
		var noise int
		if err := rows.Scan(&m.ID, &m.Role, &m.Text, &m.Timestamp, &noise); err != nil {
			continue
		}
		m.IsNoise = noise != 0
		results = append(results, m)
	}
	return results, rows.Err()
}

// resolveSessionID resolves a full or prefix session ID to an exact session ID.
func (s *Store) resolveSessionID(id string) (string, error) {
	// Try exact match first (session_summary has one row per session).
	var exists int
	err := s.readDB.QueryRow("SELECT 1 FROM session_summary WHERE session_id = ?", id).Scan(&exists)
	if err == nil {
		return id, nil
	}
	if err != sql.ErrNoRows {
		return "", err
	}

	// Try prefix match.
	rows, err := s.readDB.Query("SELECT session_id FROM session_summary WHERE session_id LIKE ? LIMIT 2", id+"%")
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var matches []string
	for rows.Next() {
		var sid string
		rows.Scan(&sid)
		matches = append(matches, sid)
	}

	switch len(matches) {
	case 0:
		return "", fmt.Errorf("no session found matching %q", id)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("ambiguous session prefix %q: matches %s and others", id, matches[0])
	}
}

// liveSessionsTTL is how long to cache lsof results.
const liveSessionsTTL = 5 * time.Second

// LiveSessions returns a map of session ID → PID for all Claude Code sessions
// that currently have their transcript JSONL file open. Uses lsof for liveness
// detection and caches results for liveSessionsTTL to avoid hammering the OS.
func (s *Store) LiveSessions() map[string]int {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if time.Since(s.liveCacheTime) < liveSessionsTTL {
		return s.liveCache
	}
	dirs := s.claudeProjectDirs()
	if len(dirs) == 0 {
		if home, err := EffectiveHome(); err == nil {
			dirs = []string{filepath.Join(home, ".claude", "projects")}
		}
	}
	result := make(map[string]int)
	for _, dir := range dirs {
		for sid, pid := range parseLsofOutput(runLsof(dir)) {
			result[sid] = pid
		}
	}
	s.liveCache = result
	s.liveCacheTime = time.Now()
	return result
}

// cachedLiveSessions returns the last LiveSessions result if still within
// liveSessionsTTL, otherwise nil. Does not run lsof — safe for the Watch poll path.
func (s *Store) cachedLiveSessions() map[string]int {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.liveCache == nil || time.Since(s.liveCacheTime) >= liveSessionsTTL {
		return nil
	}
	return s.liveCache
}

// SessionCWD returns the working directory recorded for the session in
// session_meta, or "" if not known. Used by the compaction watcher for
// self-exclusion (summariser sessions have the mnemo repo as their cwd).
func (s *Store) SessionCWD(sessionID string) string {
	var cwd string
	s.readDB.QueryRow("SELECT cwd FROM session_meta WHERE session_id = ? LIMIT 1", sessionID).Scan(&cwd)
	return cwd
}

// runLsof is platform-specific: see store_unix.go / store_windows.go. It runs
// whatever OS-native command discovers the Claude process's open JSONL files
// and returns raw bytes for parseLsofOutput to consume.

// parseLsofOutput parses lsof output into a sessionID → PID map.
// Each JSONL filename stem (without .jsonl) is treated as a session ID.
func parseLsofOutput(data []byte) map[string]int {
	result := make(map[string]int)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		// lsof output columns: COMMAND PID USER FD TYPE DEVICE SIZE/OFF NODE NAME
		// We need at least PID (index 1) and NAME (last field, index >= 8).
		if len(fields) < 9 {
			continue
		}
		name := fields[len(fields)-1]
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		pid := 0
		for _, ch := range fields[1] {
			if ch < '0' || ch > '9' {
				pid = -1
				break
			}
			pid = pid*10 + int(ch-'0')
		}
		if pid <= 0 {
			continue
		}
		base := filepath.Base(name)
		sessionID := strings.TrimSuffix(base, ".jsonl")
		if sessionID != "" {
			result[sessionID] = pid
		}
	}
	return result
}

// QueryRowCap is the most rows Query returns. A further row is not
// dropped silently: Query returns ErrQueryTruncated along with the
// capped rows (🎯T157).
const QueryRowCap = 100

// ErrQueryTruncated means the query produced a row past QueryRowCap.
// The returned slice is the first QueryRowCap rows, in the query's
// order. Callers that treat every error as failure must use
// IsQueryTruncated and still read the rows.
var ErrQueryTruncated = errors.New("result truncated at the row cap")

// IsQueryTruncated reports whether err is a row-cap truncation.
func IsQueryTruncated(err error) bool {
	return errors.Is(err, ErrQueryTruncated)
}

// Query runs a read-only SQL query and returns rows as maps. Input is
// unconditionally passed through sqldeep.Transpile — sqldeep is a strict
// superset of SQL, so plain SELECT/WITH round-trips unchanged. Read-only
// enforcement is delegated to SQLite via PRAGMA query_only on the
// dedicated connection used for the query; write statements are rejected
// by SQLite itself, not by a string-prefix sniff in Go.
//
// Execution is bounded by DefaultQueryTimeout (or a test override): the
// context cancels via the driver's interrupt path so a pathological
// mnemo_query cannot wedge the shared read pool indefinitely (🎯T74).
// This is distinct from PRAGMA busy_timeout (lock waits only).
//
// Callers and the cap (🎯T157):
//   - mnemo_query prints the rows and a [truncated] line, and documents OFFSET paging.
//   - the schema catalogue pages with LIMIT 50, under the cap.
//   - GET /api/context clamps its own LIMIT to QueryRowCap, so the cap cannot hide a row.
//   - GET /api/active is one row per live session; 100 is the declared bound, and a hit is logged while the rows are kept.
//   - GET /api/dbstats groups cost by model and sets cost_truncated when the cap hits.
func (s *Store) Query(query string, args ...any) ([]map[string]any, error) {
	execSQL, err := sqldeep.Transpile(strings.TrimSpace(query))
	if err != nil {
		return nil, fmt.Errorf("sqldeep transpile: %w", err)
	}

	timeout := s.effectiveQueryTimeout()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	conn, err := s.readDB.Conn(ctx)
	if err != nil {
		return nil, mapQueryTimeout(err, ctx, timeout)
	}
	defer conn.Close()
	// query_only=1 is the write boundary; the read pool's authorizer
	// (rodriver.go) both prevents this being turned back off and denies
	// ATTACH, so there is deliberately no reset to query_only=0 on
	// release — every read-pool connection stays read-only for its life.
	if _, err := conn.ExecContext(ctx, "PRAGMA query_only = 1"); err != nil {
		return nil, mapQueryTimeout(fmt.Errorf("set query_only: %w", err), ctx, timeout)
	}

	rows, err := conn.QueryContext(ctx, execSQL, args...)
	if err != nil {
		return nil, mapQueryTimeout(err, ctx, timeout)
	}
	defer rows.Close()

	cols, _ := rows.Columns()
	var results []map[string]any
	truncated := false
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, mapQueryTimeout(err, ctx, timeout)
		}
		// One row past the cap is how truncation is known. Scanning it
		// would make a full page of exactly QueryRowCap look truncated.
		if len(results) >= QueryRowCap {
			truncated = true
			break
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			continue
		}
		row := make(map[string]any, len(cols))
		for i, col := range cols {
			row[col] = vals[i]
		}
		results = append(results, row)
	}
	// SQLITE_READONLY from PRAGMA query_only fires at sqlite3_step time,
	// which surfaces as rows.Err() rather than the QueryContext result —
	// so write statements (DELETE/DROP/INSERT/UPDATE) reach this check
	// without an earlier prepare-time error.
	if err := rows.Err(); err != nil {
		return nil, mapQueryTimeout(err, ctx, timeout)
	}
	if truncated {
		return results, fmt.Errorf("result truncated at %d rows; page with LIMIT %d OFFSET <rows already read>: %w",
			QueryRowCap, QueryRowCap, ErrQueryTruncated)
	}
	return results, nil
}

// healCompactionsFTS rebuilds the compactions_fts external-content
// index when it has drifted from the compactions table — the one-time
// case being existing compaction rows that predate the FTS table
// (🎯T72). The compactions_ai trigger keeps the two in lockstep for
// every subsequent insert, so the row counts match in steady state and
// this returns after two cheap COUNT(*) reads without touching the
// index. If applySchema was rejected (older binary vs newer DB) the
// FTS table is absent and the count query errors — we return silently.
func healCompactionsFTS(db *sql.DB) {
	var nComp, nFTS int
	if err := db.QueryRow("SELECT COUNT(*) FROM compactions").Scan(&nComp); err != nil {
		return
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM compactions_fts").Scan(&nFTS); err != nil {
		return
	}
	if nComp == nFTS {
		return
	}
	if _, err := db.Exec("INSERT INTO compactions_fts(compactions_fts) VALUES('rebuild')"); err != nil {
		slog.Warn("compactions_fts rebuild failed", "err", err)
		return
	}
	slog.Info("compactions_fts backfilled", "compactions", nComp)
}

func backfillSessionMeta(db *sql.DB, projectDir string) {
	// Quick check: any sessions missing metadata?
	var missing int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM session_summary ss
		WHERE NOT EXISTS (SELECT 1 FROM session_meta sm WHERE sm.session_id = ss.session_id)
	`).Scan(&missing); err != nil || missing == 0 {
		return
	}

	// Find sessions without metadata.
	rows, err := db.Query(`
		SELECT ss.session_id, ss.project
		FROM session_summary ss
		WHERE NOT EXISTS (SELECT 1 FROM session_meta sm WHERE sm.session_id = ss.session_id)
	`)
	if err != nil {
		slog.Warn("backfill query failed", "err", err)
		return
	}
	defer rows.Close()

	type pending struct {
		sessionID, project string
	}
	var sessions []pending
	for rows.Next() {
		var p pending
		rows.Scan(&p.sessionID, &p.project)
		sessions = append(sessions, p)
	}
	if len(sessions) == 0 {
		return
	}

	slog.Info("backfilling session metadata", "sessions", len(sessions))

	tx, _ := db.Begin()
	defer tx.Rollback()

	stmt, _ := tx.Prepare(`INSERT OR IGNORE INTO session_meta
		(session_id, repo, cwd, git_branch, work_type, topic) VALUES (?, ?, ?, ?, ?, ?)`)
	defer stmt.Close()

	filled := 0
	for _, s := range sessions {
		path := filepath.Join(projectDir, s.project, s.sessionID+".jsonl")
		cwd, branch, topic := extractMetaFromFile(path)
		repo := extractRepo(cwd)
		workType := classifyWorkType(branch)
		stmt.Exec(s.sessionID, repo, cwd, branch, workType, topic)
		if repo != "" {
			filled++
		}
	}

	tx.Commit()
	slog.Info("backfill complete", "total", len(sessions), "with_repo", filled)
}

// extractMetaFromFile reads a JSONL file to extract cwd, gitBranch,
// and the first substantive user message as topic.
func extractMetaFromFile(path string) (cwd, branch, topic string) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", ""
	}
	defer f.Close()

	// ReadBytes, not bufio.Scanner. Scanner's 1 MiB token cap drops the
	// line, so a session whose opening record is a large payload loses
	// cwd, branch, and topic. Ingest already reads this way (🎯T104,
	// 🎯T148.9).
	reader := bufio.NewReader(f)
	for {
		raw, readErr := reader.ReadBytes('\n')
		if len(raw) > 0 {
			raw = bytes.TrimRight(raw, "\r\n")
			var entry jsonlEntry
			if json.Unmarshal(raw, &entry) == nil {
				if entry.Cwd != "" && cwd == "" {
					cwd = entry.Cwd
				}
				if entry.GitBranch != "" && branch == "" {
					branch = entry.GitBranch
				}
				if topic == "" && entry.Type == "user" {
					for _, b := range extractBlocks(entry.Message) {
						if b.ContentType == "text" && len(b.Text) >= 10 && !isNoise(b.Text) && !isBoilerplate(b.Text) {
							topic = b.Text
							if len(topic) > 200 {
								topic = topic[:197] + "..."
							}
							break
						}
					}
				}
			}
		}
		if cwd != "" && branch != "" && topic != "" {
			return
		}
		if readErr != nil {
			return
		}
	}
}

// repoPattern extracts org/repo from paths like /Users/.../github.com/org/repo/...
var repoPattern = regexp.MustCompile(`/work/github\.com/([^/]+/[^/]+)`)

// extractRepo derives an org/repo string from a working directory path.
// Windows paths (e.g. C:\Users\...\work\github.com\org\repo) are normalised
// to forward slashes before matching so the same regex works on every
// platform.
func extractRepo(cwd string) string {
	m := repoPattern.FindStringSubmatch(filepath.ToSlash(cwd))
	if m == nil {
		return ""
	}
	return m[1]
}

// classifyWorkType derives a work type from a git branch name.
func classifyWorkType(branch string) string {
	if branch == "" || branch == "HEAD" {
		return ""
	}

	b := strings.ToLower(branch)

	// Check prefix patterns.
	prefixes := map[string]string{
		"fix/":      "bugfix",
		"bugfix/":   "bugfix",
		"hotfix/":   "bugfix",
		"feature/":  "feature",
		"feat/":     "feature",
		"refactor/": "refactor",
		"chore/":    "chore",
		"docs/":     "docs",
		"test/":     "test",
		"ci/":       "ci",
		"release/":  "release",
		"review/":   "review",
	}
	for prefix, workType := range prefixes {
		if strings.HasPrefix(b, prefix) {
			return workType
		}
	}

	// Check if it contains common keywords.
	keywords := map[string]string{
		"fix":      "bugfix",
		"bug":      "bugfix",
		"feature":  "feature",
		"refactor": "refactor",
	}
	for kw, workType := range keywords {
		if strings.Contains(b, kw) {
			return workType
		}
	}

	// Default branch = general development.
	if b == "master" || b == "main" || b == "dev" || b == "develop" {
		return "development"
	}

	return "branch-work"
}

// isNoise returns true if a message text matches noise patterns.
func isNoise(text string) bool {
	if strings.Contains(text, "[Request interrupted") {
		return true
	}
	if strings.Contains(text, "Your task is to create a detailed summary") {
		return true
	}
	if text == "Tool loaded." || text == "Tool loaded" {
		return true
	}
	if strings.Contains(text, "<local-command-caveat>") {
		return true
	}
	if strings.Contains(text, "<command-name>") && len(text) < 200 {
		return true
	}
	return false
}

// jsonlEntry is the minimal structure of a JSONL transcript line.
type jsonlEntry struct {
	Type      string          `json:"type"`
	Subtype   string          `json:"subtype"`
	Timestamp string          `json:"timestamp"`
	Cwd       string          `json:"cwd"`
	GitBranch string          `json:"gitBranch"`
	Message   json.RawMessage `json:"message"`
	// ToolUseResult is Claude Code's own record of a tool result, kept
	// beside the message. For a persisted-output preview it carries the
	// sidecar path and, for most tools, the result body (🎯T192).
	ToolUseResult json.RawMessage `json:"toolUseResult"`
}

// jsonlMessage is the message field within a JSONL entry.
type jsonlMessage struct {
	Content json.RawMessage `json:"content"`
}

// contentBlock represents a parsed content block from a message.
type contentBlock struct {
	ContentType string // text, tool_use, tool_result, thinking
	Text        string // the displayable text
	ToolName    string // for tool_use
	ToolUseID   string // for tool_use and tool_result
	ToolInput   []byte // raw JSON for tool_use input
	IsError     bool   // for tool_result
}

// rawContentBlock is the JSON shape of a content block.
type rawContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Name      string          `json:"name"`
	ID        string          `json:"id"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// extractBlocks extracts all content blocks from a raw message JSON.
func extractBlocks(raw json.RawMessage) []contentBlock {
	var msg jsonlMessage
	if json.Unmarshal(raw, &msg) != nil || msg.Content == nil {
		return nil
	}

	// Try string content first (simple user messages).
	var s string
	if json.Unmarshal(msg.Content, &s) == nil {
		if s != "" {
			return []contentBlock{{ContentType: "text", Text: s}}
		}
		return nil
	}

	// Parse array of content blocks.
	var raws []rawContentBlock
	if json.Unmarshal(msg.Content, &raws) != nil {
		return nil
	}

	var blocks []contentBlock
	for _, r := range raws {
		switch r.Type {
		case "text":
			if r.Text != "" {
				blocks = append(blocks, contentBlock{ContentType: "text", Text: r.Text})
			}
		case "thinking":
			if r.Thinking != "" {
				blocks = append(blocks, contentBlock{ContentType: "thinking", Text: r.Thinking})
			}
		case "tool_use":
			text := r.Name
			if r.Input != nil {
				text = r.Name + " " + string(r.Input)
			}
			blocks = append(blocks, contentBlock{
				ContentType: "tool_use",
				Text:        text,
				ToolName:    r.Name,
				ToolUseID:   r.ID,
				ToolInput:   r.Input,
			})
		case "tool_result":
			// tool_result content can be string or array of blocks.
			var resultText string
			if r.Content != nil {
				// Try string.
				if json.Unmarshal(r.Content, &resultText) != nil {
					// Try array of text blocks.
					var parts []rawContentBlock
					if json.Unmarshal(r.Content, &parts) == nil {
						var texts []string
						for _, p := range parts {
							if p.Type == "text" && p.Text != "" {
								texts = append(texts, p.Text)
							}
						}
						resultText = strings.Join(texts, "\n")
					}
				}
			}
			blocks = append(blocks, contentBlock{
				ContentType: "tool_result",
				Text:        resultText,
				ToolUseID:   r.ToolUseID,
				IsError:     r.IsError,
			})
		}
	}
	return blocks
}

// isBoilerplate returns true if the text is system/skill boilerplate
// rather than genuine user input — unsuitable as a session topic.
func isBoilerplate(text string) bool {
	return strings.HasPrefix(text, "Base directory for this skill:") ||
		strings.HasPrefix(text, "Read and execute ~/") ||
		strings.HasPrefix(text, "Read and return the full contents") ||
		strings.HasPrefix(text, "<task-notification>") ||
		strings.HasPrefix(text, "<system-reminder>")
}

// Ingest commit cadence for the realtime watcher path (ingestFile).
// Vars, not consts, so a test can force a mid-stream commit.
var (
	ingestCommitInterval    = 200 * time.Millisecond
	ingestLineCheckInterval = 50
)

// testMidStreamCommitOffset, when non-nil, is invoked with the offset
// persisted at each mid-stream commit — a test seam for asserting that
// offset lands on a true line boundary (🎯T107).
var testMidStreamCommitOffset func(int64)

// testAfterJSONLLine, when non-nil, is called after each complete JSONL
// line is delivered to a reader. Tests use it to append, truncate,
// rotate, or rewrite the file between lines. Production leaves it nil.
var testAfterJSONLLine func(path string, lines int)

// testBeforeParsedWrite, when non-nil, runs on the batch writer after
// parse and before the file's rows are inserted. Tests use it to replace
// a file between those two steps. Production leaves it nil.
var testBeforeParsedWrite func(pf parsedFile)

func (s *Store) ingestFile(path string) error {
	// Route rather than mangle (🎯T127). This is the Claude-format parser:
	// it derives the session id from the FILENAME STEM and upserts
	// session_meta without a source, so a foreign transcript reaching it
	// produces a phantom session — stem-keyed, message-less, and tagged
	// 'claude' by schema default. Four such rows exist in the wild from
	// before Codex ingest landed.
	if isCodexRollout(path) {
		return s.ingestCodexFile(path)
	}
	if isGrokUpdates(path) {
		return s.ingestGrokFile(path)
	}
	if isCursorTranscript(path) {
		return s.ingestCursorFile(path)
	}
	if isCursorStore(path) {
		return s.ingestCursorStoreFile(path)
	}
	if isOmpSession(path) {
		return s.ingestOmpFile(path)
	}

	err := s.ingestClaudeOnce(path, "")
	if errors.Is(err, errTranscriptReplaced) {
		return s.ingestClaudeOnce(path, s.jsonlRestartClass(path, err))
	}
	return err
}

// ingestClaudeOnce reads one Claude transcript. A retry passes its known
// source status to restart from zero, retaining already indexed records.
func (s *Store) ingestClaudeOnce(path, statusClass string) error {
	matcher, matchErr := loadTranscriptExclusions()
	if matchErr != nil {
		return fmt.Errorf("read transcript exclusions: %w", matchErr)
	}
	if len(matcher.rules) > 0 {
		cwd, _, _ := extractMetaFromFile(path)
		cwd = s.noteTranscriptCWD(path, cwd)
		if matcher.Match(path, cwd) {
			return nil
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var offset int64
	restarted := statusClass != ""
	if !restarted {
		d := s.jsonlResume(path, info)
		if d.caughtUp {
			return nil
		}
		restarted = d.restarted
		statusClass = d.statusClass
		if !restarted {
			offset = d.offset
		}
	}
	sessionID := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	project := filepath.Base(filepath.Dir(path))

	count := 0
	var metaCwd, metaBranch, metaTopic string
	metaCompactorInternal := 0 // 🎯T72: set when a compactor-run marker is seen

	ws, err := s.newWriterState()
	if err != nil {
		return err
	}
	defer func() {
		ws.Close()
		_ = ws.tx.Rollback()
	}()

	var replay *transcriptReplay
	if restarted {
		replay, err = loadTranscriptReplay(ws.tx, sessionID, "claude")
		if err != nil {
			return err
		}
	}

	// The write pool serializes transactions. After obtaining its connection,
	// honor progress another writer made after this scan chose its offset.
	indexedThrough := func() int64 {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.offsets[path]
	}
	var alreadyIndexed int64
	if !restarted {
		alreadyIndexed = indexedThrough()
	}

	// handleLine writes one JSONL line into the current transaction. Its
	// guard clauses skip a line by returning nil rather than a loop
	// `continue`, so the periodic-commit and EOF handling in the read
	// loop always run. An insert error is returned before that commit:
	// the offset must not move past a line that was not stored. It
	// closes over ws, which is reassigned after each mid-stream commit.
	handleLine := func(line []byte) error {
		var entry jsonlEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			return nil
		}

		// Extract session metadata from any entry.
		if entry.Cwd != "" && metaCwd == "" {
			metaCwd = entry.Cwd
		}
		if entry.GitBranch != "" && metaBranch == "" {
			metaBranch = entry.GitBranch
		}

		ts := entry.Timestamp
		if ts == "" {
			ts = time.Now().Format(time.RFC3339)
		}

		raw := string(line)
		if replay != nil {
			var insert bool
			var err error
			raw, insert, err = replay.next(raw)
			if err != nil {
				return err
			}
			if !insert {
				return nil
			}
		}

		// Insert every JSONL line into entries table.
		// INSERT OR IGNORE skips duplicate (session_id, uuid) pairs, so
		// only record the entry ID when a row was actually inserted.
		var entryID int64
		result, entryErr := ws.insertEntry(sessionID, project, entry.Type, ts, raw)
		if entryErr != nil {
			return entryErr
		}
		n, _ := result.RowsAffected()
		if n > 0 {
			var idErr error
			entryID, idErr = result.LastInsertId()
			if idErr != nil {
				return idErr
			}
		}

		// Only extract content blocks for user/assistant messages.
		// Skip if the entry was a duplicate (INSERT OR IGNORE, entryID == 0).
		if entry.Type != "user" && entry.Type != "assistant" || entryID == 0 {
			return nil
		}

		blocks := extractBlocks(entry.Message)
		for _, b := range blocks {
			noise := 0
			if b.ContentType == "text" && isNoise(b.Text) {
				noise = 1
			}
			// Capture first substantive user text message as topic.
			if metaTopic == "" && entry.Type == "user" && b.ContentType == "text" && noise == 0 && len(b.Text) >= 10 && !isBoilerplate(b.Text) {
				metaTopic = b.Text
				if len(metaTopic) > 200 {
					metaTopic = metaTopic[:197] + "..."
				}
			}

			// tool_input: pass raw JSON or nil.
			var toolInput any
			if b.ToolInput != nil {
				toolInput = string(b.ToolInput)
			}

			isErr := 0
			if b.IsError {
				isErr = 1
			}

			msgID, effectiveNoise, err := ws.insertMessage(entryID, sessionID, project, entry.Type, b.Text, ts, entry.Type, noise,
				b.ContentType, b.ToolName, b.ToolUseID, toolInput, isErr)
			if err != nil {
				return err
			}
			count++
			if (b.ContentType == "tool_result" || (b.ContentType == "text" && entry.Type == "user")) &&
				effectiveNoise == 0 && msgID != 0 && s.toolOutputsWritable() {
				if out := resolveToolOutput(b.Text, entry.ToolUseResult); out != nil {
					if err := ws.insertToolOutput(msgID, sessionID, project, b.ToolUseID, out); err != nil {
						ws.missedToolOutput = true
						slog.Warn("tool output insert failed", "session", sessionID, "err", err)
					}
				}
			}

			// 🎯T72 recursion guard: flag claudia-spawned compaction
			// runs by the marker on their opening prompt.
			if b.ContentType == "text" && IsCompactorMarker(b.Text) {
				metaCompactorInternal = 1
			}
		}
		return nil
	}

	lastCommit := time.Now()
	linesSinceLockCheck := 0

	// The committed offset is the byte just past a complete line (🎯T107).
	// A partial tail is not counted. A restarted read replaces the
	// stored cursor so it cannot keep an offset from the old file.
	consumed, snapshot, err := scanJSONL(path, offset, func(line []byte, _, end int64, snapshot *jsonlSnapshot) error {
		if end <= alreadyIndexed {
			return nil
		}
		if linesSinceLockCheck == 0 && !restarted {
			if err := s.checkJSONLResume(path, snapshot); err != nil {
				return err
			}
		}
		if err := handleLine(line); err != nil {
			return err
		}

		linesSinceLockCheck++
		if linesSinceLockCheck < ingestLineCheckInterval {
			return nil
		}
		linesSinceLockCheck = 0
		if time.Since(lastCommit) < ingestCommitInterval {
			return nil
		}
		if restarted {
			if _, err := tagSourceStatus(ws.tx, sessionID, statusClass, time.Now()); err != nil {
				return err
			}
		}
		if err := ws.putIngestCursor(path, end, restarted, snapshot, ""); err != nil {
			return err
		}
		if err := s.commitIngest(ws); err != nil {
			return err
		}
		// Only the first commit of a replacement may reset the cursor.
		restarted = false
		if testMidStreamCommitOffset != nil {
			testMidStreamCommitOffset(end)
		}
		next, err := s.newWriterState()
		if err != nil {
			return err
		}
		ws = next
		alreadyIndexed = indexedThrough()
		lastCommit = time.Now()
		return nil
	})
	if err != nil {
		return err
	}
	if !restarted {
		if err := s.checkJSONLResume(path, snapshot); err != nil {
			return err
		}
	}

	// Upsert session metadata.
	claudeHome, accountEmail := s.claudeHomeForTranscript(path)
	if metaCwd != "" || metaBranch != "" || metaTopic != "" || metaCompactorInternal == 1 || claudeHome != "" || accountEmail != "" {
		repo := extractRepo(metaCwd)
		workType := classifyWorkType(metaBranch)
		// source is stated explicitly rather than left to the schema
		// default (🎯T127). Relying on the default made "produced by
		// Claude" indistinguishable from "nobody said", which is how
		// foreign sessions came to be tagged claude and stayed that way —
		// ingest is offset-based, so nothing ever re-reads a consumed file
		// to correct it.
		ws.tx.Exec(`INSERT INTO session_meta (session_id, repo, cwd, git_branch, work_type, topic, compactor_internal, source, claude_home, account_email)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'claude', ?, ?)
			ON CONFLICT(session_id) DO UPDATE SET
				repo = CASE WHEN excluded.repo != '' THEN excluded.repo ELSE session_meta.repo END,
				cwd = CASE WHEN excluded.cwd != '' THEN excluded.cwd ELSE session_meta.cwd END,
				git_branch = CASE WHEN excluded.git_branch != '' THEN excluded.git_branch ELSE session_meta.git_branch END,
				work_type = CASE WHEN excluded.work_type != '' THEN excluded.work_type ELSE session_meta.work_type END,
				topic = CASE WHEN excluded.topic != '' AND session_meta.topic = '' THEN excluded.topic ELSE session_meta.topic END,
				compactor_internal = MAX(session_meta.compactor_internal, excluded.compactor_internal),
				claude_home = CASE WHEN excluded.claude_home != '' AND session_meta.claude_home = '' THEN excluded.claude_home ELSE session_meta.claude_home END,
				account_email = CASE WHEN excluded.account_email != '' AND session_meta.account_email = '' THEN excluded.account_email ELSE session_meta.account_email END`,
			sessionID, repo, metaCwd, metaBranch, workType, metaTopic, metaCompactorInternal, claudeHome, accountEmail)
	}

	// After the metadata upsert: its INSERT defaults source_status to live.
	if restarted {
		if _, err := tagSourceStatus(ws.tx, sessionID, statusClass, time.Now()); err != nil {
			return err
		}
	}

	if err := ws.putIngestCursor(path, consumed, restarted, snapshot, ""); err != nil {
		return err
	}

	if err := s.commitIngest(ws); err != nil {
		return err
	}

	if count > 0 {
		slog.Debug("ingested", "file", filepath.Base(path), "messages", count)
		s.NoteActivity()
	}

	// Detect decision pairs (proposal + confirmation) in this session.
	repo := extractRepo(metaCwd)
	detectDecisions(s.writeDB, sessionID, repo)

	// 🎯T64.10: incremental structural segmentation for this session only.
	// Nothing clusters here (🎯T64.11) — this pass is bounded by the
	// session's own message count, so a transcript append costs one
	// segmentation, never a corpus-wide recompute.
	if err := s.SegmentSession(sessionID); err != nil {
		sid := sessionID
		if len(sid) > 8 {
			sid = sid[:8]
		}
		slog.Warn("segment session failed", "session", sid, "err", err)
	}

	// Extract and store any images from newly ingested entries.
	// Uses a targeted query so only new entries need scanning.
	// Bounded and coalesced per session; see image_queue.go.
	s.enqueueSessionImages(sessionID)

	return nil
}

// Predecessor returns the predecessor session ID for the given session,
// or "" if none exists.
func (s *Store) Predecessor(sessionID string) (string, error) {
	var predID string
	err := s.readDB.QueryRow(
		"SELECT predecessor_id FROM session_chains WHERE successor_id = ?", sessionID,
	).Scan(&predID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return predID, err
}

// Successor returns the successor session ID for the given session,
// or "" if none exists.
func (s *Store) Successor(sessionID string) (string, error) {
	var succID string
	err := s.readDB.QueryRow(
		"SELECT successor_id FROM session_chains WHERE predecessor_id = ?", sessionID,
	).Scan(&succID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return succID, err
}

// Chain returns the full ordered chain of ChainLinks from oldest to newest,
// given any session ID in the chain. If the session has no chain links,
// returns a single-element slice with that session's info.
func (s *Store) Chain(sessionID string) ([]ChainLink, error) {
	return s.chain(sessionID)
}

func (s *Store) chain(sessionID string) ([]ChainLink, error) {
	// Walk backwards to find the head (oldest) of the chain.
	head := sessionID
	visited := map[string]bool{head: true}
	for {
		var pred string
		err := s.readDB.QueryRow(
			"SELECT predecessor_id FROM session_chains WHERE successor_id = ?", head,
		).Scan(&pred)
		if errors.Is(err, sql.ErrNoRows) {
			break // head found
		}
		if err != nil {
			return nil, err
		}
		if visited[pred] {
			break // cycle guard
		}
		visited[pred] = true
		head = pred
	}

	// Walk forwards to build the ordered chain, annotating each link with the
	// gap/confidence of its connection to the next session.
	var chain []ChainLink
	cur := head
	for cur != "" {
		link, err := s.sessionChainLink(cur)
		if err != nil {
			return nil, err
		}
		chain = append(chain, link)

		var succ string
		var gapMs int64
		var confidence string
		err = s.readDB.QueryRow(
			"SELECT successor_id, gap_ms, confidence FROM session_chains WHERE predecessor_id = ?", cur,
		).Scan(&succ, &gapMs, &confidence)
		if errors.Is(err, sql.ErrNoRows) {
			break // end of chain
		}
		if err != nil {
			return nil, err
		}
		// Annotate current link with its connection info to the next session.
		chain[len(chain)-1].GapMs = gapMs
		chain[len(chain)-1].Confidence = confidence
		cur = succ
	}
	return chain, nil
}

// runPsEnv and runPsMetrics are platform-gated seams — see store_unix.go /
// store_windows.go. Tests replace them with functions that return synthetic
// output. On Windows they return empty by default (live-session discovery and
// per-PID metrics degrade gracefully without a lsof/ps equivalent wired in).

// psRow is the per-PID metrics captured from `ps -o pid=,rss=,%cpu=,time=`.
type psRow struct {
	rss     int64
	cpuPct  float64
	cpuTime string
}

// parsePsMetricsOutput parses `ps -o pid=,rss=,%cpu=,time= -p <pids>` output
// into a map of PID → psRow. Malformed or short lines are silently skipped so
// the caller can degrade gracefully when ps fails or returns nothing.
func parsePsMetricsOutput(data []byte) map[int]psRow {
	result := make(map[int]psRow)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		pid := 0
		for _, ch := range fields[0] {
			if ch < '0' || ch > '9' {
				pid = -1
				break
			}
			pid = pid*10 + int(ch-'0')
		}
		if pid <= 0 {
			continue
		}
		rss := int64(0)
		for _, ch := range fields[1] {
			if ch >= '0' && ch <= '9' {
				rss = rss*10 + int64(ch-'0')
			}
		}
		cpuPct := 0.0
		fmt.Sscanf(fields[2], "%f", &cpuPct)
		result[pid] = psRow{
			rss:     rss * 1024, // ps reports RSS in KB
			cpuPct:  cpuPct,
			cpuTime: fields[3],
		}
	}
	return result
}

// parsePsEnvOutput parses the output of `ps -wwEo pid,command -p <pids>`
// and returns a map of PID → PWD value. Lines that lack a PWD entry are
// silently skipped (graceful degradation per AC5).
func parsePsEnvOutput(data []byte) map[int]string {
	result := make(map[int]string)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid := 0
		for _, ch := range fields[0] {
			if ch < '0' || ch > '9' {
				pid = -1
				break
			}
			pid = pid*10 + int(ch-'0')
		}
		if pid <= 0 {
			continue
		}
		// Environment variables follow the command in the same line,
		// separated by spaces. Find the PWD=... entry.
		rest := line[strings.Index(line, fields[0])+len(fields[0]):]
		for _, tok := range strings.Fields(rest) {
			if strings.HasPrefix(tok, "PWD=") {
				result[pid] = tok[len("PWD="):]
				break
			}
		}
	}
	return result
}

// cwdToTranscripts maps a working directory path to candidate transcript files
// under ~/.claude/projects/<encoded-cwd>/.  The encoded name replaces each '/'
// with '-'.  Files are returned sorted newest-mtime first.
func cwdToTranscripts(cwd string) []WhatsupTranscript {
	home, err := EffectiveHome()
	if err != nil {
		return nil
	}
	return cwdToTranscriptsInDirs(cwd, []string{filepath.Join(home, ".claude", "projects")})
}

func (s *Store) cwdToTranscripts(cwd string) []WhatsupTranscript {
	dirs := s.claudeProjectDirs()
	if home, err := EffectiveHome(); err == nil && home != "" {
		def := filepath.Clean(filepath.Join(home, ".claude", "projects"))
		found := false
		for _, d := range dirs {
			if filepath.Clean(d) == def {
				found = true
				break
			}
		}
		if !found {
			dirs = append(dirs, def)
		}
	}
	return cwdToTranscriptsInDirs(cwd, dirs)
}

func cwdToTranscriptsInDirs(cwd string, projectDirs []string) []WhatsupTranscript {
	// Encode cwd: replace all '/' with '-'.
	encoded := strings.ReplaceAll(cwd, "/", "-")
	var out []WhatsupTranscript
	for _, projectsDir := range projectDirs {
		dir := filepath.Join(projectsDir, encoded)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			out = append(out, WhatsupTranscript{
				Path:  filepath.Join(dir, e.Name()),
				MTime: info.ModTime(),
				Size:  info.Size(),
			})
		}
	}
	// Sort newest-mtime first.
	sort.Slice(out, func(i, j int) bool {
		return out[i].MTime.After(out[j].MTime)
	})
	return out
}

// Whatsup returns per-session process metrics for all live Claude sessions,
// alongside system-wide memory pressure. On non-macOS platforms it returns
// best-effort data (RSS/CPU via ps where available, zeroed system metrics).
//
// When postmortem is true and no live sessions are found, it scans recent
// transcript files (modified within postmortemWindow) grouped by cwd and
// returns them as WhatsupPostmortemEntry values.
func (s *Store) Whatsup(postmortem bool) (*WhatsupResult, error) {
	const postmortemWindow = 24 * time.Hour

	sessions := s.LiveSessions()
	result := &WhatsupResult{}

	if len(sessions) == 0 {
		if postmortem {
			result.Postmortem = collectPostmortemInDirs(s.claudeProjectDirs(), postmortemWindow)
		}
		return result, nil
	}

	// Build PID list for a single batched ps invocation.
	pidList := make([]string, 0, len(sessions))
	pidToSession := make(map[int]string, len(sessions))
	for sid, pid := range sessions {
		pidList = append(pidList, fmt.Sprintf("%d", pid))
		pidToSession[pid] = sid
	}

	pidMetrics := parsePsMetricsOutput(runPsMetrics(pidList))

	// Collect cwd for each PID via ps -E (graceful: missing PWD is skipped).
	pidCwd := parsePsEnvOutput(runPsEnv(pidList))

	// Query session_meta for each session to get repo/topic/work_type.
	type metaRow struct {
		repo     string
		topic    string
		workType string
	}
	sessionMeta := make(map[string]metaRow, len(sessions))
	rows, err := s.readDB.Query(`
		SELECT session_id, COALESCE(repo, ''), COALESCE(topic, ''), COALESCE(work_type, '')
		FROM session_meta
		WHERE session_id IN (`+placeholders(len(pidList))+`)`,
		stringsToAny(func() []string {
			ids := make([]string, 0, len(sessions))
			for id := range sessions {
				ids = append(ids, id)
			}
			return ids
		}())...,
	)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var sid, repo, topic, workType string
			if rows.Scan(&sid, &repo, &topic, &workType) == nil {
				sessionMeta[sid] = metaRow{repo: repo, topic: topic, workType: workType}
			}
		}
	}

	for sid, pid := range sessions {
		m := pidMetrics[pid]
		meta := sessionMeta[sid]
		cwd := pidCwd[pid]
		var transcripts []WhatsupTranscript
		if cwd != "" {
			transcripts = s.cwdToTranscripts(cwd)
		}
		result.Sessions = append(result.Sessions, WhatsupSession{
			SessionID:   sid,
			PID:         pid,
			Cwd:         cwd,
			Transcripts: transcripts,
			Repo:        meta.repo,
			Topic:       meta.topic,
			WorkType:    meta.workType,
			CPUPct:      m.cpuPct,
			RSSBytes:    m.rss,
			CPUTime:     m.cpuTime,
		})
	}

	// Sort by CPU% descending so the busiest session is first.
	sort.Slice(result.Sessions, func(i, j int) bool {
		if result.Sessions[i].CPUPct != result.Sessions[j].CPUPct {
			return result.Sessions[i].CPUPct > result.Sessions[j].CPUPct
		}
		return result.Sessions[i].RSSBytes > result.Sessions[j].RSSBytes
	})

	// Collect system memory pressure (macOS only).
	if runtime.GOOS == "darwin" {
		result.System = collectVMStat()
	}

	return result, nil
}

// collectPostmortem scans ~/.claude/projects/ for transcript files modified
// within the recency window and groups them by decoded cwd.
func collectPostmortem(window time.Duration) []WhatsupPostmortemEntry {
	home, err := EffectiveHome()
	if err != nil {
		return nil
	}
	return collectPostmortemInDirs([]string{filepath.Join(home, ".claude", "projects")}, window)
}

func collectPostmortemInDirs(projectDirs []string, window time.Duration) []WhatsupPostmortemEntry {
	cutoff := time.Now().Add(-window)
	// Map encoded-cwd → candidates.
	byDir := make(map[string][]WhatsupTranscript)
	for _, projectsDir := range projectDirs {
		dirEntries, err := os.ReadDir(projectsDir)
		if err != nil {
			continue
		}
		for _, de := range dirEntries {
			if !de.IsDir() {
				continue
			}
			subdir := filepath.Join(projectsDir, de.Name())
			files, err := os.ReadDir(subdir)
			if err != nil {
				continue
			}
			for _, fe := range files {
				if fe.IsDir() || !strings.HasSuffix(fe.Name(), ".jsonl") {
					continue
				}
				info, err := fe.Info()
				if err != nil || info.ModTime().Before(cutoff) {
					continue
				}
				byDir[de.Name()] = append(byDir[de.Name()], WhatsupTranscript{
					Path:  filepath.Join(subdir, fe.Name()),
					MTime: info.ModTime(),
					Size:  info.Size(),
				})
			}
		}
	}
	var out []WhatsupPostmortemEntry
	for encoded, transcripts := range byDir {
		// Decode: replace '-' with '/'. The encoded name starts with '-' because
		// absolute paths begin with '/'.
		cwd := strings.ReplaceAll(encoded, "-", "/")
		sort.Slice(transcripts, func(i, j int) bool {
			return transcripts[i].MTime.After(transcripts[j].MTime)
		})
		out = append(out, WhatsupPostmortemEntry{Cwd: cwd, Transcripts: transcripts})
	}
	// Sort by most-recent transcript mtime descending.
	sort.Slice(out, func(i, j int) bool {
		if len(out[i].Transcripts) == 0 {
			return false
		}
		if len(out[j].Transcripts) == 0 {
			return true
		}
		return out[i].Transcripts[0].MTime.After(out[j].Transcripts[0].MTime)
	})
	return out
}

// collectVMStat is platform-specific — see store_unix.go / store_windows.go.
// Currently only the darwin implementation produces real data; non-darwin
// platforms return a zero SystemMetrics. The caller in Whatsup gates the
// invocation on runtime.GOOS == "darwin".

// parseVMStatOutput parses vm_stat output to compute macOS memory pressure.
// Kept in the shared file so it is exercised by tests on all platforms even
// though only the darwin build path invokes vm_stat.
func parseVMStatOutput(data []byte) SystemMetrics {
	vals := make(map[string]int64)
	for _, line := range strings.Split(string(data), "\n") {
		// Lines look like: "Pages free:                               12345."
		if !strings.Contains(line, ":") {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		key := strings.TrimSpace(parts[0])
		valStr := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(parts[1]), "."))
		var v int64
		fmt.Sscanf(valStr, "%d", &v)
		vals[key] = v
	}
	free := vals["Pages free"]
	active := vals["Pages active"]
	inactive := vals["Pages inactive"]
	wired := vals["Pages wired down"]
	total := free + active + inactive + wired
	pressure := 0.0
	if total > 0 {
		pressure = float64(active+wired) / float64(total) * 100
	}
	return SystemMetrics{
		MemPagesFree:     free,
		MemPagesActive:   active,
		MemPagesInactive: inactive,
		MemPagesWired:    wired,
		MemPressurePct:   pressure,
	}
}

// placeholders returns a comma-separated list of n SQL placeholder '?'s.
func placeholders(n int) string {
	if n == 0 {
		return ""
	}
	b := make([]byte, 0, n*2-1)
	for i := 0; i < n; i++ {
		if i > 0 {
			b = append(b, ',', '?')
		} else {
			b = append(b, '?')
		}
	}
	return string(b)
}

// stringsToAny converts a []string to []any for use as variadic SQL args.
func stringsToAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func (s *Store) sessionChainLink(sessionID string) (ChainLink, error) {
	var link ChainLink
	link.SessionID = sessionID
	s.readDB.QueryRow(`
		SELECT ss.project, COALESCE(ss.first_msg, ''), COALESCE(ss.last_msg, ''),
		       COALESCE(sm.topic, ''), COALESCE(sm.repo, '')
		FROM session_summary ss
		LEFT JOIN session_meta sm ON sm.session_id = ss.session_id
		WHERE ss.session_id = ?`, sessionID,
	).Scan(&link.Project, &link.FirstMsg, &link.LastMsg, &link.Topic, &link.Repo)
	return link, nil
}

// GitHubActivityResult holds a single PR or issue record for MCP tool output.
type GitHubActivityResult struct {
	Type      string `json:"type"`
	Repo      string `json:"repo"`
	Number    int    `json:"number"`
	Title     string `json:"title"`
	Body      string `json:"body,omitempty"`
	State     string `json:"state"`
	Author    string `json:"author"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	MergedAt  string `json:"merged_at,omitempty"`
	URL       string `json:"url"`
}

// ghPRJSON matches the JSON output of `gh pr list`.
type ghPRJSON struct {
	Number    int                    `json:"number"`
	Title     string                 `json:"title"`
	Body      string                 `json:"body"`
	State     string                 `json:"state"`
	Author    struct{ Login string } `json:"author"`
	CreatedAt string                 `json:"createdAt"`
	UpdatedAt string                 `json:"updatedAt"`
	MergedAt  string                 `json:"mergedAt"`
	URL       string                 `json:"url"`
}

// ghIssueJSON matches the JSON output of `gh issue list`.
type ghIssueJSON struct {
	Number    int                     `json:"number"`
	Title     string                  `json:"title"`
	Body      string                  `json:"body"`
	State     string                  `json:"state"`
	Author    struct{ Login string }  `json:"author"`
	CreatedAt string                  `json:"createdAt"`
	UpdatedAt string                  `json:"updatedAt"`
	URL       string                  `json:"url"`
	Labels    []struct{ Name string } `json:"labels"`
}

// SearchGitHubActivity searches GitHub PRs and issues with optional filters.
func (s *Store) SearchGitHubActivity(query string, repo string, state string, author string, activityType string, days int, limit int) ([]GitHubActivityResult, error) {

	if limit <= 0 {
		limit = 20
	}
	if days <= 0 {
		days = 30
	}

	cutoff := fmt.Sprintf("datetime('now', '-%d days')", days)
	var results []GitHubActivityResult

	// Helper to build and execute query for one table.
	fetchTable := func(table, ftsTable, itemType string, cols string) error {
		// state filtering: "merged" only applies to PRs.
		if itemType == "issue" && state == "merged" {
			return nil
		}

		var q string
		var args []any

		if query != "" {
			ftsQuery := relaxQuery(query)
			q = fmt.Sprintf(`SELECT %s FROM %s t JOIN %s f ON f.rowid = t.id WHERE %s MATCH ?`,
				cols, table, ftsTable, ftsTable)
			args = append(args, ftsQuery)
			q += ` AND t.updated_at >= ` + cutoff
		} else {
			q = fmt.Sprintf(`SELECT %s FROM %s t WHERE t.updated_at >= `+cutoff, cols, table)
		}

		if repo != "" {
			q += ` AND t.repo LIKE ?`
			args = append(args, "%"+repo+"%")
		}
		if author != "" {
			q += ` AND t.author LIKE ?`
			args = append(args, "%"+author+"%")
		}
		if state != "" && state != "all" {
			if itemType == "pr" && state == "merged" {
				q += ` AND t.merged_at IS NOT NULL AND t.merged_at != ''`
			} else if state != "merged" {
				q += ` AND t.state = ?`
				args = append(args, state)
			}
		}

		if query != "" {
			q += ` ORDER BY rank`
		} else {
			q += ` ORDER BY t.updated_at DESC`
		}
		q += ` LIMIT ?`
		args = append(args, limit)

		rows, err := s.readDB.Query(q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var r GitHubActivityResult
			r.Type = itemType
			var mergedAt sql.NullString
			if itemType == "pr" {
				if err := rows.Scan(&r.Repo, &r.Number, &r.Title, &r.Body, &r.State,
					&r.Author, &r.CreatedAt, &r.UpdatedAt, &mergedAt, &r.URL); err != nil {
					continue
				}
				if mergedAt.Valid {
					r.MergedAt = mergedAt.String
				}
			} else {
				if err := rows.Scan(&r.Repo, &r.Number, &r.Title, &r.Body, &r.State,
					&r.Author, &r.CreatedAt, &r.UpdatedAt, &r.URL); err != nil {
					continue
				}
			}
			results = append(results, r)
		}
		return nil
	}

	prCols := `t.repo, t.pr_number, t.title, t.body, t.state, t.author, t.created_at, t.updated_at, t.merged_at, t.url`
	issueCols := `t.repo, t.issue_number, t.title, t.body, t.state, t.author, t.created_at, t.updated_at, t.url`

	if activityType == "" || activityType == "all" || activityType == "pr" {
		if err := fetchTable("github_prs", "github_prs_fts", "pr", prCols); err != nil {
			slog.Warn("github_prs search failed", "err", err)
		}
	}
	if activityType == "" || activityType == "all" || activityType == "issue" {
		if err := fetchTable("github_issues", "github_issues_fts", "issue", issueCols); err != nil {
			slog.Warn("github_issues search failed", "err", err)
		}
	}

	// Sort merged results by updated_at descending.
	sort.Slice(results, func(i, j int) bool {
		return results[i].UpdatedAt > results[j].UpdatedAt
	})
	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// pollGitHubForRepo fetches and upserts PRs and issues for a single repo.
func (s *Store) pollGitHubForRepo(ctx context.Context, ghPath, repo string) error {
	// Find the most recent updated_at for incremental fetches.
	var lastPR, lastIssue string
	s.readDB.QueryRow(`SELECT MAX(updated_at) FROM github_prs WHERE repo = ?`, repo).Scan(&lastPR)
	s.readDB.QueryRow(`SELECT MAX(updated_at) FROM github_issues WHERE repo = ?`, repo).Scan(&lastIssue)

	// Errors must PROPAGATE (🎯T116). Swallowing them and returning nil
	// told the reconciler every pass succeeded, so 🎯T91's failure
	// backoff never engaged and a repo that could never succeed was
	// retried every interval forever — the source of thousands of
	// identical warnings per night.
	var errs []error
	if err := s.fetchAndUpsertPRs(ctx, ghPath, repo, lastPR); err != nil {
		if errors.Is(err, backgroundcmd.ErrKeychainUnavailable) || ctx.Err() != nil {
			return err
		}
		if reason := permanentGitHubSkip(err); reason != "" {
			slog.Debug("PR fetch skipped", "repo", repo, "reason", reason)
		} else {
			errs = append(errs, fmt.Errorf("prs: %w", err))
		}
	}
	if err := s.fetchAndUpsertIssues(ctx, ghPath, repo, lastIssue); err != nil {
		if reason := permanentGitHubSkip(err); reason != "" {
			slog.Debug("issue fetch skipped", "repo", repo, "reason", reason)
		} else {
			errs = append(errs, fmt.Errorf("issues: %w", err))
		}
	}
	return errors.Join(errs...)
}

// permanentGitHubSkip reports a short reason when a gh failure is a
// settled fact about the repo rather than a fault to retry — issues or
// Actions switched off, or the feature not being available. Those are
// normal states (torvalds/linux has issues disabled), so they are not
// worth a warning and not worth counting as a failure; the other
// sub-stream for the same repo may still succeed.
//
// A repo that cannot be resolved at all is deliberately NOT included:
// that is a genuine failure, and letting it back off is the point.
func permanentGitHubSkip(err error) string {
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "disabled issues"),
		strings.Contains(msg, "issues are disabled"),
		strings.Contains(msg, "issues disabled"):
		return "issues disabled"
	case strings.Contains(msg, "disabled actions"),
		strings.Contains(msg, "actions are disabled"),
		strings.Contains(msg, "actions disabled"):
		return "actions disabled"
	case strings.Contains(msg, "not available for this repository"),
		strings.Contains(msg, "has been disabled"):
		return "feature disabled"
	}
	return ""
}

// fetchAndUpsertPRs fetches PRs from GitHub and upserts into github_prs.
func (s *Store) fetchAndUpsertPRs(ctx context.Context, ghPath, repo, lastUpdated string) error {
	out, err := s.ghOutput(ctx, ghPath, "pr", "list",
		"--repo", repo,
		"--state", "all",
		"--json", "number,title,body,state,author,createdAt,updatedAt,mergedAt,url",
		"--limit", "100",
	)
	if err != nil {
		return fmt.Errorf("gh pr list: %w", withStderr(err))
	}

	var prs []ghPRJSON
	if err := json.Unmarshal(out, &prs); err != nil {
		return fmt.Errorf("parse gh pr output: %w", err)
	}

	for _, pr := range prs {
		// Skip if not newer than our last known update (incremental).
		if lastUpdated != "" && pr.UpdatedAt <= lastUpdated {
			continue
		}
		body := pr.Body
		if len(body) > 5000 {
			body = body[:4997] + "..."
		}
		state := strings.ToLower(pr.State)
		if pr.MergedAt != "" {
			state = "merged"
		}
		var mergedAt *string
		if pr.MergedAt != "" {
			mergedAt = &pr.MergedAt
		}
		_, err := s.writeDB.Exec(`
			INSERT INTO github_prs (repo, pr_number, title, body, state, author, created_at, updated_at, merged_at, url)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(repo, pr_number) DO UPDATE SET
				title = excluded.title,
				body = excluded.body,
				state = excluded.state,
				merged_at = excluded.merged_at,
				updated_at = excluded.updated_at
		`, repo, pr.Number, pr.Title, body, state, pr.Author.Login,
			pr.CreatedAt, pr.UpdatedAt, mergedAt, pr.URL)
		if err != nil {
			slog.Warn("upsert github_pr failed", "repo", repo, "pr", pr.Number, "err", err)
		}
	}
	return nil
}

// fetchAndUpsertIssues fetches issues from GitHub and upserts into github_issues.
func (s *Store) fetchAndUpsertIssues(ctx context.Context, ghPath, repo, lastUpdated string) error {
	out, err := s.ghOutput(ctx, ghPath, "issue", "list",
		"--repo", repo,
		"--state", "all",
		"--json", "number,title,body,state,author,createdAt,updatedAt,url,labels",
		"--limit", "100",
	)
	if err != nil {
		return fmt.Errorf("gh issue list: %w", withStderr(err))
	}

	var issues []ghIssueJSON
	if err := json.Unmarshal(out, &issues); err != nil {
		return fmt.Errorf("parse gh issue output: %w", err)
	}

	for _, issue := range issues {
		// Skip if not newer than our last known update (incremental).
		if lastUpdated != "" && issue.UpdatedAt <= lastUpdated {
			continue
		}
		body := issue.Body
		if len(body) > 5000 {
			body = body[:4997] + "..."
		}
		// Build labels JSON array.
		labelNames := make([]string, 0, len(issue.Labels))
		for _, l := range issue.Labels {
			labelNames = append(labelNames, l.Name)
		}
		labelsJSON, _ := json.Marshal(labelNames)

		_, err := s.writeDB.Exec(`
			INSERT INTO github_issues (repo, issue_number, title, body, state, author, created_at, updated_at, url, labels)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(repo, issue_number) DO UPDATE SET
				title = excluded.title,
				body = excluded.body,
				state = excluded.state,
				updated_at = excluded.updated_at,
				labels = excluded.labels
		`, repo, issue.Number, issue.Title, body, strings.ToLower(issue.State),
			issue.Author.Login, issue.CreatedAt, issue.UpdatedAt, issue.URL, string(labelsJSON))
		if err != nil {
			slog.Warn("upsert github_issue failed", "repo", repo, "issue", issue.Number, "err", err)
		}
	}
	return nil
}

// backfillDecisions catches up decision detection for sessions that have
// never been scanned (no decision_scan_state watermark). Safe to call on
// every startup; converges to a cheap no-op once every session is
// watermarked.
//
// 🎯T92: the old predicate ("no row in decisions") never converged — a
// session with zero decisions never produced a decisions row, so it was
// rescanned on every pass forever. Worse, on a large existing DB the first
// watermark-based pass would re-scan tens of thousands of sessions serially
// (each loading its full message history) — observed at ~200 sessions/min,
// i.e. hours of multi-core load for a one-time catch-up.
//
// The catch-up is split by whether decisions have ever been detected:
//
//   - decisions already exist → this DB has been backfilled before (the old
//     code ran detectDecisions over all existing content on every startup),
//     so every detectable pair in existing content is already stored.
//     Re-scanning would find nothing new. Instead, bulk-record each
//     unwatermarked session's watermark in ONE indexed aggregate query
//     (per-session MAX(message id)); the incremental forward path then takes
//     over for future appends. This turns the hours-long migration into a
//     single query.
//   - no decisions yet → a fresh import. Scan each candidate once to find
//     its pairs (the original behaviour), recording watermarks as it goes.
func backfillDecisions(db *sql.DB) {
	rows, err := db.Query(`
		SELECT DISTINCT sm.session_id, COALESCE(sm.repo, '')
		FROM session_meta sm
		WHERE NOT EXISTS (SELECT 1 FROM decision_scan_state st WHERE st.session_id = sm.session_id)`)
	if err != nil {
		slog.Warn("backfill decisions query failed", "err", err)
		return
	}
	defer rows.Close()

	type sessionRepo struct {
		id   string
		repo string
	}
	var sessions []sessionRepo
	for rows.Next() {
		var sr sessionRepo
		if rows.Scan(&sr.id, &sr.repo) == nil {
			sessions = append(sessions, sr)
		}
	}
	rows.Close()
	if len(sessions) == 0 {
		return // fully converged — cheap no-op
	}

	var decisionsExist bool
	_ = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM decisions)`).Scan(&decisionsExist)

	if decisionsExist {
		// Cold migration on an already-backfilled DB: bulk-seed watermarks
		// for the unwatermarked candidates in one aggregate query rather
		// than re-scanning each session's history. The watermark is the
		// session's current MAX text-message id, so the forward path resumes
		// inclusively from it (boundary-safe) on the next append.
		res, err := db.Exec(`
			INSERT OR IGNORE INTO decision_scan_state (session_id, scanned_through_id, scanned_at)
			SELECT m.session_id, MAX(m.id), ?
			FROM messages m
			WHERE m.is_noise = 0 AND m.content_type = 'text'
			  AND m.session_id IN (
			    SELECT sm.session_id FROM session_meta sm
			    WHERE NOT EXISTS (SELECT 1 FROM decision_scan_state st WHERE st.session_id = sm.session_id)
			  )
			GROUP BY m.session_id`, time.Now().UTC().Format(time.RFC3339Nano))
		if err != nil {
			slog.Warn("backfill decisions seed failed", "err", err)
			return
		}
		n, _ := res.RowsAffected()
		slog.Info("seeded decision watermarks (migration)", "sessions_seeded", n, "candidates", len(sessions))
		return
	}

	// Fresh import: scan each candidate once to detect its pairs.
	found := 0
	for _, sr := range sessions {
		detectDecisions(db, sr.id, sr.repo)
	}
	db.QueryRow("SELECT COUNT(*) FROM decisions").Scan(&found)
	if found > 0 {
		slog.Info("backfilled decisions", "sessions_scanned", len(sessions), "decisions_found", found)
	}
}

// GitCommit holds a single indexed git commit.
type GitCommit struct {
	ID          int    `json:"id"`
	Repo        string `json:"repo"`
	CommitHash  string `json:"commit_hash"`
	AuthorName  string `json:"author_name"`
	AuthorEmail string `json:"author_email"`
	CommitDate  string `json:"commit_date"`
	Subject     string `json:"subject"`
	Body        string `json:"body,omitempty"`
}

// SearchCommits searches indexed git commits by keyword with optional repo, author, and days filters.
func (s *Store) SearchCommits(query string, repo string, author string, days int, limit int) ([]GitCommit, error) {

	if limit <= 0 {
		limit = 20
	}
	if days <= 0 {
		days = 30
	}

	var q string
	var args []any
	cutoff := fmt.Sprintf("datetime('now', '-%d days')", days)

	if query != "" {
		ftsQuery := relaxQuery(query)
		q = `SELECT c.id, c.repo, c.commit_hash, c.author_name, c.author_email, c.commit_date, c.subject, c.body
			FROM git_commits c
			JOIN git_commits_fts f ON f.rowid = c.id
			WHERE git_commits_fts MATCH ?`
		args = append(args, ftsQuery)
		q += ` AND c.commit_date >= ` + cutoff
		if repo != "" {
			q += ` AND c.repo LIKE ?`
			args = append(args, "%"+repo+"%")
		}
		if author != "" {
			q += ` AND (c.author_name LIKE ? OR c.author_email LIKE ?)`
			args = append(args, "%"+author+"%", "%"+author+"%")
		}
		q += ` ORDER BY rank LIMIT ?`
	} else {
		q = `SELECT id, repo, commit_hash, author_name, author_email, commit_date, subject, body
			FROM git_commits WHERE commit_date >= ` + cutoff
		if repo != "" {
			q += ` AND repo LIKE ?`
			args = append(args, "%"+repo+"%")
		}
		if author != "" {
			q += ` AND (author_name LIKE ? OR author_email LIKE ?)`
			args = append(args, "%"+author+"%", "%"+author+"%")
		}
		q += ` ORDER BY commit_date DESC LIMIT ?`
	}
	args = append(args, limit)

	rows, err := s.readDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []GitCommit
	for rows.Next() {
		var c GitCommit
		if err := rows.Scan(&c.ID, &c.Repo, &c.CommitHash, &c.AuthorName, &c.AuthorEmail, &c.CommitDate, &c.Subject, &c.Body); err != nil {
			continue
		}
		results = append(results, c)
	}
	return results, nil
}

// errNotGitCheckout reports that a path the commits stream was asked to
// index is not a git checkout at all. The caller memoises this so the
// path is skipped without re-shelling on every pass (🎯T124).
var errNotGitCheckout = errors.New("not a git checkout")

// ingestGitCommits fetches and indexes commits for a single repo root.
// If afterDate is non-empty, only commits after that date are fetched (incremental).
// If afterDate is empty, fetches the last 365 days (initial backfill).
//
// Returns the number of commits indexed. A repo with no commits yet is
// NOT an error: `git log` exits 128 there ("your current branch 'master'
// does not have any commits yet"), which is a settled fact about a
// never-pushed `git init` scaffold rather than a fault to report. Before
// 🎯T124 that exit status was warned about on every pass, indefinitely —
// three per reconcile pass on this machine alone.
func ingestGitCommits(ctx context.Context, db *sql.DB, repoPath, repoName string, afterDate string) (int, error) {
	// Verify this is actually a git repo.
	checkCmd := backgroundcmd.Command(ctx, "git", "-C", repoPath, "rev-parse", "--git-dir")
	if err := backgroundcmd.Run(ctx, checkCmd); err != nil {
		if errors.Is(err, backgroundcmd.ErrAbandoned) {
			return 0, err
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, errNotGitCheckout
	}

	var after string
	if afterDate != "" {
		after = afterDate
	} else {
		after = time.Now().AddDate(-1, 0, 0).Format(time.RFC3339)
	}

	// Use NUL as field separator, RS (0x1e) as record separator.
	// Format: hash NUL author_name NUL author_email NUL iso_date NUL subject NUL body RS
	gitArgs := []string{
		"-C", repoPath, "log",
		"--format=%H%x00%an%x00%ae%x00%aI%x00%s%x00%b%x1e",
		"--after=" + after,
	}
	cmd := backgroundcmd.Command(ctx, "git", gitArgs...)
	out, err := backgroundcmd.Output(ctx, cmd)
	if err != nil {
		switch {
		case errors.Is(err, backgroundcmd.ErrAbandoned):
			return 0, err
		case ctx.Err() != nil:
			return 0, ctx.Err()
		case isEmptyRepoErr(err):
			// A checkout with no commits yet. Nothing to index, nothing
			// wrong, and nothing to say about it.
			return 0, nil
		}
		return 0, fmt.Errorf("git log: %w", err)
	}

	if len(out) == 0 {
		return 0, nil
	}

	tx, err := db.Begin()
	if err != nil {
		return 0, fmt.Errorf("git commits tx begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO git_commits
		(repo, commit_hash, author_name, author_email, commit_date, subject, body)
		VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, fmt.Errorf("git commits prepare: %w", err)
	}
	defer stmt.Close()

	count := 0
	// Split on record separator (0x1e).
	records := strings.Split(string(out), "\x1e")
	for _, record := range records {
		record = strings.TrimSpace(record)
		if record == "" {
			continue
		}
		fields := strings.SplitN(record, "\x00", 6)
		if len(fields) < 5 {
			continue
		}
		hash := strings.TrimSpace(fields[0])
		authorName := strings.TrimSpace(fields[1])
		authorEmail := strings.TrimSpace(fields[2])
		commitDate := strings.TrimSpace(fields[3])
		subject := strings.TrimSpace(fields[4])
		body := ""
		if len(fields) == 6 {
			body = strings.TrimSpace(fields[5])
		}
		if hash == "" || subject == "" {
			continue
		}
		if _, err := stmt.Exec(repoName, hash, authorName, authorEmail, commitDate, subject, body); err != nil {
			slog.Warn("git commit insert failed", "repo", repoName, "hash", hash, "err", err)
			continue
		}
		count++
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("git commits tx commit: %w", err)
	}
	return count, nil
}

// isEmptyRepoErr reports whether a `git log` failure is the
// no-commits-yet case. git exits 128 with a message on stderr; there is
// no distinct exit code for it, so the message is the only signal.
// Matched on the stable fragment rather than the whole sentence, which
// varies with the branch name ("your current branch 'master' does not
// have any commits yet") and with git's locale.
func isEmptyRepoErr(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	return strings.Contains(string(ee.Stderr), "does not have any commits yet")
}

// --- Image indexing ---

// ImageInfo holds metadata for a stored image.
type ImageInfo struct {
	ID           int    `json:"id"`
	ContentHash  string `json:"content_hash"`
	OriginalPath string `json:"original_path,omitempty"`
	MimeType     string `json:"mime_type"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	PixelFormat  string `json:"pixel_format"`
	ByteSize     int64  `json:"byte_size"`
	CreatedAt    string `json:"created_at"`
}

// ImageOccurrence links an image to a specific session/entry.
type ImageOccurrence struct {
	SessionID  string `json:"session_id"`
	SourceType string `json:"source_type"`
	OccurredAt string `json:"occurred_at"`
}

// ImageSearchResult is a single image search hit.
type ImageSearchResult struct {
	Image       ImageInfo         `json:"image"`
	Name        string            `json:"name,omitempty"`
	Description string            `json:"description,omitempty"`
	OCRText     string            `json:"ocr_text,omitempty"`
	MatchSource string            `json:"match_source,omitempty"` // "description", "ocr", "both", "semantic", "similar"
	Score       float64           `json:"score,omitempty"`        // cosine similarity for semantic/similar modes
	Occurrences []ImageOccurrence `json:"occurrences,omitempty"`
}

// SearchImages searches image descriptions and OCR text using FTS5, returning
// matching images with metadata and occurrence info.
// searchFields controls which indexes to query: "both" (default), "description", or "ocr".
func (s *Store) SearchImages(query string, repo string, session string, days int, limit int) ([]ImageSearchResult, error) {
	return s.SearchImagesFiltered(query, repo, session, days, limit, "both")
}

// SearchImagesFiltered is SearchImages with an explicit searchFields parameter.
func (s *Store) SearchImagesFiltered(query string, repo string, session string, days int, limit int, searchFields string) ([]ImageSearchResult, error) {

	if limit <= 0 {
		limit = 20
	}
	if days <= 0 {
		days = 90
	}
	if searchFields == "" {
		searchFields = "both"
	}

	cutoff := fmt.Sprintf("datetime('now', '-%d days')", days)

	var repoFilter, sessionFilter string
	if repo != "" {
		repoFilter = `AND EXISTS (
			SELECT 1 FROM image_occurrences io2
			JOIN session_meta sm ON sm.session_id = io2.session_id
			WHERE io2.image_id = img.id AND sm.repo LIKE ?
		)`
	}
	if session != "" {
		sessionFilter = `AND EXISTS (
			SELECT 1 FROM image_occurrences io3
			WHERE io3.image_id = img.id AND io3.session_id LIKE ?
		)`
	}

	type imageHit struct {
		id       int64
		fromDesc bool
		fromOCR  bool
	}

	hitMap := make(map[int64]*imageHit)
	var orderedIDs []int64

	// Helper to collect hits from a given FTS table.
	runFTS := func(ftsTable, ftsCol, joinTable, joinCol string, fromDesc, fromOCR bool) error {
		if query == "" {
			return nil
		}
		ftsQuery := relaxQuery(query)
		q := fmt.Sprintf(`
			SELECT DISTINCT img.id
			FROM images img
			JOIN %s f ON f.rowid = (
				SELECT %s FROM %s WHERE %s = img.id LIMIT 1
			)
			JOIN image_occurrences io ON io.image_id = img.id
			WHERE %s MATCH ?
			AND io.occurred_at >= %s
			%s %s`,
			joinTable, joinCol, joinTable, "image_id",
			ftsTable,
			cutoff,
			repoFilter, sessionFilter,
		)
		var args []any
		args = append(args, ftsQuery)
		if repo != "" {
			args = append(args, "%"+repo+"%")
		}
		if session != "" {
			args = append(args, session+"%")
		}
		rows, err := s.readDB.Query(q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if rows.Scan(&id) != nil {
				continue
			}
			if h, ok := hitMap[id]; ok {
				if fromDesc {
					h.fromDesc = true
				}
				if fromOCR {
					h.fromOCR = true
				}
			} else {
				hitMap[id] = &imageHit{id: id, fromDesc: fromDesc, fromOCR: fromOCR}
				orderedIDs = append(orderedIDs, id)
			}
		}
		return nil
	}

	if query != "" {
		// Query each enabled FTS index.
		if searchFields == "both" || searchFields == "description" {
			if err := runFTS("image_descriptions_fts", "id", "image_descriptions", "image_descriptions_fts", true, false); err != nil {
				slog.Warn("image description FTS query failed", "err", err)
			}
		}
		if searchFields == "both" || searchFields == "ocr" {
			if err := runFTS("image_ocr_fts", "image_id", "image_ocr", "image_ocr_fts", false, true); err != nil {
				slog.Warn("image OCR FTS query failed", "err", err)
			}
		}
	} else {
		// No query — list recent images.
		q := `SELECT DISTINCT img.id FROM images img
			JOIN image_occurrences io ON io.image_id = img.id
			WHERE io.occurred_at >= ` + cutoff
		var args []any
		if repo != "" {
			q += " " + repoFilter
			args = append(args, "%"+repo+"%")
		}
		if session != "" {
			q += " " + sessionFilter
			args = append(args, session+"%")
		}
		q += " ORDER BY img.created_at DESC LIMIT ?"
		args = append(args, limit)
		rows, err := s.readDB.Query(q, args...)
		if err != nil {
			return nil, fmt.Errorf("list images: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				hitMap[id] = &imageHit{id: id}
				orderedIDs = append(orderedIDs, id)
			}
		}
	}

	if len(orderedIDs) == 0 {
		return nil, nil
	}

	// Cap at limit.
	if len(orderedIDs) > limit {
		orderedIDs = orderedIDs[:limit]
	}

	// Fetch full image metadata + description + OCR text for each hit.
	var results []ImageSearchResult
	for _, id := range orderedIDs {
		hit := hitMap[id]
		var r ImageSearchResult
		var origPath sql.NullString
		if err := s.readDB.QueryRow(`
			SELECT img.id, img.content_hash, img.original_path, img.mime_type,
			       img.width, img.height, img.pixel_format, img.byte_size, img.created_at,
			       COALESCE(d.name,''), COALESCE(d.description,''), COALESCE(o.text,'')
			FROM images img
			LEFT JOIN image_descriptions d ON d.image_id = img.id
			LEFT JOIN image_ocr o ON o.image_id = img.id
			WHERE img.id = ?`, id).Scan(
			&r.Image.ID, &r.Image.ContentHash, &origPath, &r.Image.MimeType,
			&r.Image.Width, &r.Image.Height, &r.Image.PixelFormat, &r.Image.ByteSize,
			&r.Image.CreatedAt, &r.Name, &r.Description, &r.OCRText,
		); err != nil {
			continue
		}
		if origPath.Valid {
			r.Image.OriginalPath = origPath.String
		}
		// Determine match source.
		switch {
		case query == "":
			r.MatchSource = ""
		case hit.fromDesc && hit.fromOCR:
			r.MatchSource = "both"
		case hit.fromDesc:
			r.MatchSource = "description"
		case hit.fromOCR:
			r.MatchSource = "ocr"
		}
		results = append(results, r)
	}

	if len(results) == 0 {
		return nil, nil
	}

	// Fetch up to 3 occurrences per image.
	for i, r := range results {
		id := int64(r.Image.ID)
		occRows, err := s.readDB.Query(`
			SELECT io.session_id, io.source_type, io.occurred_at
			FROM image_occurrences io
			WHERE io.image_id = ?
			ORDER BY io.occurred_at DESC
			LIMIT 3`, id)
		if err != nil {
			continue
		}
		for occRows.Next() {
			var occ ImageOccurrence
			if occRows.Scan(&occ.SessionID, &occ.SourceType, &occ.OccurredAt) == nil {
				results[i].Occurrences = append(results[i].Occurrences, occ)
			}
		}
		occRows.Close()
	}

	return results, nil
}

// SearchImagesSemantic embeds the query text and runs k-NN against stored CLIP vectors,
// applying repo/session/days filters.
func (s *Store) SearchImagesSemantic(query string, repo string, session string, days int, limit int) ([]ImageSearchResult, error) {
	if limit <= 0 {
		limit = 20
	}
	if days <= 0 {
		days = 90
	}

	_, _, queryVec, err := runEmbedText(query)
	if err != nil {
		return nil, fmt.Errorf("embed query text: %w", err)
	}

	return s.knnImageSearch(queryVec, -1, repo, session, days, limit, "semantic")
}

// SearchImagesSimilar loads the embedding for the given imageID and finds visually similar images.
func (s *Store) SearchImagesSimilar(similarTo int, repo string, session string, days int, limit int) ([]ImageSearchResult, error) {
	if limit <= 0 {
		limit = 20
	}
	if days <= 0 {
		days = 90
	}

	var blob []byte
	err := s.readDB.QueryRow(`SELECT vector FROM image_embeddings WHERE image_id = ? AND error IS NULL`, similarTo).Scan(&blob)
	if err != nil {
		return nil, fmt.Errorf("load embedding for image %d: %w", similarTo, err)
	}

	refVec := decodeVector(blob)
	return s.knnImageSearch(refVec, int64(similarTo), repo, session, days, limit, "similar")
}

// knnImageSearch performs brute-force k-NN over stored embeddings with filters.
// excludeID of -1 means no exclusion; a positive value excludes that image ID from results.
func (s *Store) knnImageSearch(queryVec []float32, excludeID int64, repo string, session string, days int, limit int, matchSource string) ([]ImageSearchResult, error) {
	cutoff := fmt.Sprintf("datetime('now', '-%d days')", days)

	// First collect candidate image IDs via SQL filters.
	var filterArgs []any
	filterQ := `SELECT DISTINCT img.id FROM images img
		JOIN image_occurrences io ON io.image_id = img.id
		WHERE io.occurred_at >= ` + cutoff

	if repo != "" {
		filterQ += ` AND EXISTS (
			SELECT 1 FROM image_occurrences io2
			JOIN session_meta sm ON sm.session_id = io2.session_id
			WHERE io2.image_id = img.id AND sm.repo LIKE ?
		)`
		filterArgs = append(filterArgs, "%"+repo+"%")
	}
	if session != "" {
		filterQ += ` AND EXISTS (
			SELECT 1 FROM image_occurrences io3
			WHERE io3.image_id = img.id AND io3.session_id LIKE ?
		)`
		filterArgs = append(filterArgs, session+"%")
	}
	if excludeID > 0 {
		filterQ += ` AND img.id != ?`
		filterArgs = append(filterArgs, excludeID)
	}

	rows, err := s.readDB.Query(filterQ, filterArgs...)
	if err != nil {
		return nil, fmt.Errorf("filter images for k-NN: %w", err)
	}
	var candidateIDs []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			candidateIDs = append(candidateIDs, id)
		}
	}
	rows.Close()

	// Determine the model to use: pick the most common model in the embeddings table.
	var model string
	s.readDB.QueryRow(`SELECT model FROM image_embeddings WHERE error IS NULL GROUP BY model ORDER BY COUNT(*) DESC LIMIT 1`).Scan(&model) //nolint:errcheck

	candidates, err := loadCandidateEmbeddings(s.readDB, model, candidateIDs)
	if err != nil {
		return nil, fmt.Errorf("load embeddings: %w", err)
	}

	if len(candidates) == 0 {
		return nil, nil
	}

	// k-NN ranking.
	topIDs := knnSearch(queryVec, candidates, limit)

	// Build a score map for the results.
	scoreMap := make(map[int64]float32, len(candidates))
	for _, c := range candidates {
		scoreMap[c.imageID] = cosineSimilarity(queryVec, c.vector)
	}

	// Fetch full metadata for the top results.

	var results []ImageSearchResult
	for _, id := range topIDs {
		var r ImageSearchResult
		var origPath sql.NullString
		if err := s.readDB.QueryRow(`
			SELECT img.id, img.content_hash, img.original_path, img.mime_type,
			       img.width, img.height, img.pixel_format, img.byte_size, img.created_at,
			       COALESCE(d.name,''), COALESCE(d.description,''), COALESCE(o.text,'')
			FROM images img
			LEFT JOIN image_descriptions d ON d.image_id = img.id
			LEFT JOIN image_ocr o ON o.image_id = img.id
			WHERE img.id = ?`, id).Scan(
			&r.Image.ID, &r.Image.ContentHash, &origPath, &r.Image.MimeType,
			&r.Image.Width, &r.Image.Height, &r.Image.PixelFormat, &r.Image.ByteSize,
			&r.Image.CreatedAt, &r.Name, &r.Description, &r.OCRText,
		); err != nil {
			continue
		}
		if origPath.Valid {
			r.Image.OriginalPath = origPath.String
		}
		r.MatchSource = matchSource
		r.Score = float64(scoreMap[id])

		// Fetch up to 3 occurrences.
		occRows, err := s.readDB.Query(`
			SELECT io.session_id, io.source_type, io.occurred_at
			FROM image_occurrences io
			WHERE io.image_id = ?
			ORDER BY io.occurred_at DESC
			LIMIT 3`, id)
		if err == nil {
			for occRows.Next() {
				var occ ImageOccurrence
				if occRows.Scan(&occ.SessionID, &occ.SourceType, &occ.OccurredAt) == nil {
					r.Occurrences = append(r.Occurrences, occ)
				}
			}
			occRows.Close()
		}

		results = append(results, r)
	}

	return results, nil
}

// modernInsertShapeSQL is 1 iff every column the modern INSERT
// statements bind exists. 0.96.0 already has uuid_m and text_z;
// message_id_m and messages.plain_len arrived with the health-latency
// columns. The T170 pair alone is not enough: 🎯T114.1 serves writers
// on the old schema during the pre-migration backup, and the modern
// SQL would fail there with "no such column".
const modernInsertShapeSQL = `
		SELECT (SELECT COUNT(*) FROM pragma_table_info('entries') WHERE name = 'uuid_m')
		     * (SELECT COUNT(*) FROM pragma_table_info('entries') WHERE name = 'message_id_m')
		     * (SELECT COUNT(*) FROM pragma_table_info('messages') WHERE name = 'text_z')
		     * (SELECT COUNT(*) FROM pragma_table_info('messages') WHERE name = 'plain_len')`

// modernInsertShape reports whether the schema has the columns the
// modern insert statements bind. Asked of the schema itself rather
// than of a startup capability, because the capability latch is about
// a migration having run in THIS process — a store opened on an
// already-migrated database has the columns whether or not that phase
// was observed, and a test store has them with no phases at all.
//
// Probed once and cached. A deferred upgrade (🎯T114.1) can add the
// columns after the first writer, so a 0.96.0 boot that probes during
// the backup window caches legacy for the life of the process; the
// AFTER INSERT trigger fills the new columns once the migration lands.
func (s *Store) modernInsertShape() bool {
	s.insertShapeOnce.Do(func() {
		var n int
		err := s.readDB.QueryRow(modernInsertShapeSQL).Scan(&n)
		if err != nil {
			// Unknown shape: the legacy statements are valid against both
			// schemas, so they are the safe answer. The cost is a NULL
			// uuid_m, which is the bug this function exists to prevent —
			// so say so rather than failing silently.
			slog.Warn("could not probe the entries/messages insert shape; "+
				"falling back to the legacy statements, which do not set uuid_m", "err", err)
			return
		}
		s.insertShapeModern = n > 0
	})
	return s.insertShapeModern
}

// forceLegacyInsertShapeForTest pins modernInsertShape to false so a test
// can drive the pre-🎯T170 statement choice deliberately. Tests only.
func (s *Store) forceLegacyInsertShapeForTest() {
	s.insertShapeOnce.Do(func() {})
	s.insertShapeModern = false
}

// runEntriesMaterialisePhase is the entries-materialise startup phase.
//
// Named rather than inlined so a test can drive the real wiring
// (🎯T174). The bug this replaced was invisible to a test that called
// MaterialiseUsageFields directly: the pass worked perfectly and was
// simply never reached.
//
// The two passes have INDEPENDENT cursors and are gated independently.
// entries.fields is done=1 on every store that upgraded from 0.94+, so
// nesting the usage pass under its "still needs running" branch meant the
// usage twins were never filled on exactly the installations they exist
// for. The hot paths read those columns with no COALESCE fallback, so a
// NULL message_id_m does not error — it makes dedupGroupSQL fall back to
// a per-row key, silently disabling deduplication for all history.
func (s *Store) runEntriesMaterialisePhase(ctx context.Context) error {
	if ok, err := s.EntriesMaterialised(); err != nil || !ok {
		res, merr := s.MaterialiseEntries(ctx)
		if merr != nil {
			return merr
		}
		slog.Info("entries fields materialised", "rows", res.Rows, "updated", res.Compressed)
	}
	s.codec.entriesPackable.Store(true)

	ures, err := s.MaterialiseUsageFields(ctx)
	if err != nil {
		return err
	}
	if ures.Rows > 0 {
		slog.Info("entries usage fields materialised", "rows", ures.Rows, "updated", ures.Compressed)
	}
	return nil
}

// scanSessionImages extracts images from a session's newest entries.
func (s *Store) scanSessionImages(sessionID string) error {
	if imageScanHook != nil {
		imageScanHook(sessionID)
		return nil
	}
	rows, err := s.readDB.Query(`
		SELECT e.id, e.raw, COALESCE(e.timestamp, datetime('now'))
		FROM entries_v e
		WHERE e.session_id = ? AND e.raw LIKE '%"type":"image"%'
		ORDER BY e.id DESC LIMIT 100`, sessionID)
	if err != nil {
		// Before 🎯T154 this was a bare return with no log, so a
		// failure here was invisible.
		return fmt.Errorf("scan session %s for images: %w", sessionID, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var raw []byte
		var ts string
		if rows.Scan(&id, &raw, &ts) == nil {
			ingestImagesForEntry(s, id, sessionID, raw, ts)
		}
	}
	return rows.Err()
}
