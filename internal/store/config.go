// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"cmp"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/marcelocantos/mnemo/internal/filesnap"
)

// Config holds runtime configuration loaded from ~/.mnemo/config.json.
//
// This file is optional. If absent, sensible defaults apply. Its purpose
// is to let the daemon discover repos and project directories that live
// outside the places mnemo would guess on its own (~/work for repos,
// ~/.claude/projects for transcripts).
type Config struct {
	// WorkspaceRoots are filesystem roots under which repo-level streams
	// (targets, audit logs, plans, CLAUDE.md, CI) discover repositories.
	// Each root is walked for .git entries to identify repos. An empty
	// list falls back to DefaultWorkspaceRoots.
	WorkspaceRoots []string `json:"workspace_roots,omitempty"`

	// ExtraProjectDirs lists extra Claude Code project directories to
	// index beyond ~/.claude/projects/. Used for cross-platform
	// transcript ingest (🎯T15) — e.g. a Windows VM's Claude projects
	// dir exposed via SMB mount. Missing or unavailable entries are
	// skipped at ingest/watch time rather than failing.
	ExtraProjectDirs []string `json:"extra_project_dirs,omitempty"`

	// ClaudeHomes lists additional Claude Code configuration home
	// directories (e.g. ~/.claude_canticode for a second login via
	// CLAUDE_CONFIG_DIR) beyond the default ~/.claude home. Each home
	// contributes its own projects, skills, global CLAUDE.md,
	// file-history, and per-project memory, and stamps its home path and
	// account email on indexed sessions. Entries support ~ for the
	// user's home. Distinct from extra_project_dirs.
	ClaudeHomes []string `json:"claude_homes,omitempty"`

	// TranscriptExclusions are ordered gitignore-style globs matched against
	// transcript paths or session cwds. They do not exclude document artifacts.
	TranscriptExclusions []string `json:"transcript_exclusions,omitempty"`

	// SynthesisRoots are filesystem roots walked by the synthesis-doc
	// indexer (🎯T34) to index analysis/research/design/planning docs
	// under docs/{papers,design,analysis,plans}/ plus docs/audit-log.md
	// and docs/convergence-report.md. Unlike WorkspaceRoots, these roots
	// do not require a .git marker — suitable for non-repo planning
	// spaces such as ~/think. Entries support ~ for the user's home.
	// An empty list disables synthesis-doc ingest (repo-level docs are
	// still indexed via WorkspaceRoots + IngestDocs).
	SynthesisRoots []string `json:"synthesis_roots,omitempty"`

	// ThreadsRoot is the root directory of the Threads feature (🎯T85):
	// a flat collection of per-initiative thread directories, each with a
	// CLAUDE.md context file. Supports ~ for the user's home. Empty
	// resolves to ~/think/threads via ResolvedThreadsRoot. Hot-reloaded
	// like the other discovery roots, so `mnemo_config` can repoint it
	// without a daemon restart. Adding it to SynthesisRoots (or living
	// under one, as the default does beneath ~/think) is what makes thread
	// content searchable via mnemo's existing FTS index.
	ThreadsRoot string `json:"threads_root,omitempty"`

	// MenuBarApp toggles whether the multi-purpose native shim shows a
	// menu-bar status item (🎯T85). The daemon always supervises
	// Mnemo.app when it is installed — notifications and the health
	// stream use the shim regardless. This flag is chrome-only: false
	// (default) hides the status item; true shows it. Applied live via a
	// retained "ui" SSE event, no daemon restart.
	MenuBarApp bool `json:"menu_bar_app,omitempty"`

	// Terminal selects which app opens threads and resumes sessions
	// (🎯T126). Read per Go() — no daemon restart. Empty backend → iterm2.
	Terminal TerminalConfig `json:"terminal,omitempty"`

	// DisableOCR turns image OCR off entirely (🎯T118). OCR runs in a
	// child process so a framework abort can no longer take the daemon
	// down, but on a machine whose Vision/Metal stack is broken every
	// image still costs a doomed process spawn. This is the off switch
	// for that; without it the only remedy was rebuilding.
	DisableOCR bool `json:"disable_ocr,omitempty"`

	// ImageEmbeddings gates the CLIP image embedder (🎯T20, gated by
	// 🎯T121). Disabled by default: the embedder shells out to `uv run
	// --script tools/embed-clip/embed.py`, which resolves Python
	// dependencies from PyPI and downloads CLIP model weights from the
	// HuggingFace Hub on first use. That is unsolicited egress plus a
	// couple of GB of caches, so it waits for a deliberate opt-in — the
	// same posture as CostReconciliation, and for the same reason.
	// See CLAUDE.md § External API egress.
	ImageEmbeddings ImageEmbeddingsConfig `json:"image_embeddings,omitempty"`

	// ImageDescription can stop Claude image description without a restart.
	// The zero value preserves historical automatic description.
	ImageDescription struct {
		Disabled bool `json:"disabled,omitempty"`
	} `json:"image_description,omitempty"`

	// Summariser selects the claudia Task provider + model for mnemo-
	// spawned LLM workers: compactor, CLAUDE.md reviewer, and streaming
	// segmenter. Image description stays on Claude Code (separate path).
	// Empty provider → "grok"; empty model → provider default.
	Summariser SummariserConfig `json:"summariser,omitempty"`

	// StreamingSegmentation gates the live topic-span watcher (🎯T132).
	// Disabled by default: enabling it spends continuously on live
	// sessions. Same opt-in posture as CostReconciliation /
	// ImageEmbeddings — an ambient capability is not consent.
	// Model, when empty, inherits Summariser.Model / provider defaults.
	StreamingSegmentation StreamingSegmentationConfig `json:"streaming_segmentation,omitempty"`

	// DisableHealthNotifications turns off self-diagnostics notifications
	// (🎯T83). They are opt-out — enabled by default, fail-severity only,
	// delivered through the multi-purpose native shim. Set true to silence
	// them; the dashboard health page and mnemo_doctor are unaffected.
	DisableHealthNotifications bool `json:"disable_health_notifications,omitempty"`

	// VaultPath is the directory where mnemo writes its Markdown knowledge
	// graph. When set, mnemo continuously exports sessions, decisions,
	// memories, skills, configs, plans, targets, CI runs, and PRs as
	// Markdown files compatible with Obsidian and Logseq. Human edits
	// below the <!-- mnemo:generated --> fence are preserved on re-sync.
	// Supports ~ for the user's home directory.
	// When absent or empty, vault export is completely disabled.
	VaultPath string `json:"vault_path,omitempty"`

	// VaultLayout selects which directory layout the vault exporter writes
	// to (🎯T64.2). One of:
	//   - "v2"   — write under <vault>/_mnemo/ only (the new wing).
	//   - "both" — dual-write <vault>/_mnemo/ AND the v1 root-level dirs
	//              (sessions/, decisions/, …) during the migration window.
	//   - "v1"   — write to v1 root-level dirs only. Emergency escape
	//              hatch; will be removed when the Slice 9 GC tool ships.
	//
	// Empty resolves via ResolvedVaultLayout at runtime: new vaults default
	// to "v2"; pre-existing v1-populated vaults default to "both" to keep
	// existing files coherent during migration. The detection is documented
	// under "Configuration surface" → "Soak-time TTL" in
	// docs/design/vault-library-wing.md.
	VaultLayout string `json:"vault_layout,omitempty"`

	// VaultProfile selects the PKM tool dialect the vault exporter
	// renders for (🎯T64.5). One of "obsidian", "logseq", "foam", or
	// "generic". Controls link syntax (alias wikilinks vs. plain
	// wikilinks vs. Markdown links) and other tool-specific quirks.
	//
	// Empty resolves via ResolvedVaultProfile at runtime: auto-detected
	// from the recency of each tool's canonical signal file, falling
	// back to "generic" when none is present. A user-set value always
	// wins over auto-detect. See "PKM profile" in
	// docs/design/vault-library-wing.md.
	VaultProfile string `json:"vault_profile,omitempty"`

	// VaultBridges maps a vault entity collection name (one of
	// vaultBridgeCollections — "themes", "patterns", "cross-repo",
	// "lessons", "decisions", "memories") to a vault-relative anchor
	// file path anywhere in the vault (🎯T64.6). On each sync mnemo
	// writes a fenced block of links to that collection into the named
	// file, letting users pull mnemo content into their own MOCs
	// without mnemo owning the file. Unknown collection names are
	// skipped with a warning (fail-soft). Empty disables bridges.
	VaultBridges map[string]string `json:"vault_bridges,omitempty"`

	// VaultBridgesMaxLinks caps how many links a single bridge block
	// emits (per source project for the memories bridge) so a bridge
	// never becomes its own hairball (🎯T64.6). Zero resolves to the
	// default (DefaultVaultBridgesMaxLinks).
	VaultBridgesMaxLinks int `json:"vault_bridges_max_links,omitempty"`

	// VaultLayoutSoakWarnAfter is the duration (Go time.ParseDuration
	// format) that vault_layout="both" may sit before mnemo emits the
	// weekly "opt into v2" structured warning. Empty defaults to "720h"
	// (30 days). The warning never auto-narrows the layout — it only
	// surfaces the state on mnemo_vault_status and the daemon log.
	VaultLayoutSoakWarnAfter string `json:"vault_layout_soak_warn_after,omitempty"`

	// VaultIndexingScope selects which subtree of the vault mnemo reads
	// during IngestVaultAnnotations (🎯T64.1 — consent fix). One of:
	//   - "_mnemo_only" — only <vault>/_mnemo/ is walked. Below-fence
	//     annotations on generated pages plus user Markdown placed
	//     inside the wing surface in mnemo_search; nothing outside the
	//     wing is touched.
	//   - "full"        — the entire vault is walked (hidden dirs like
	//     .obsidian/, .git/, .trash/ excluded). Matches v1 behaviour.
	//   - "includes"    — <vault>/_mnemo/ plus each path listed in
	//     VaultIndexingIncludes is walked.
	//
	// Empty resolves via ResolvedVaultIndexingScope at runtime: new
	// vaults default to "_mnemo_only" (the safest scope), pre-existing
	// v1-populated vaults default to "full" for continuity. The detection
	// is documented under "Indexing scope" in docs/design/vault-library-wing.md.
	VaultIndexingScope string `json:"vault_indexing_scope,omitempty"`

	// VaultIndexingIncludes lists vault-relative paths walked in
	// addition to <vault>/_mnemo/ when VaultIndexingScope == "includes".
	// Ignored under "_mnemo_only" or "full". Paths use forward slashes;
	// `..` and absolute paths are rejected at validation.
	VaultIndexingIncludes []string `json:"vault_indexing_includes,omitempty"`

	// VaultIndexingIgnoreFile is the vault-relative path to a
	// gitignore-syntax file applied across the configured scope
	// (including inside _mnemo/). Empty defaults to ".mnemoignore"; an
	// absent file means no extra exclusions. Only this single file is
	// consulted — nested .mnemoignore files are not honoured.
	VaultIndexingIgnoreFile string `json:"vault_indexing_ignore_file,omitempty"`

	// VaultClustering configures the document-level themes engine
	// (🎯T64.8). Zero value → heuristic engine, bigram labels, no
	// outbound calls. Embeddings and LLM labelling each require their
	// own explicit opt-in (two-key egress matrix).
	VaultClustering VaultClusteringConfig `json:"vault_clustering,omitempty"`

	// LinkedInstances declares peer mnemo endpoints to federate with
	// (🎯T15). Each peer is identified by a https URL and a trusted
	// peer certificate (either a name resolved under ~/.mnemo/peers/
	// or an inline PEM). An absent or empty list disables federation
	// entirely; the daemon makes no outbound peer calls.
	LinkedInstances []LinkedInstance `json:"linked_instances,omitempty"`

	// Backup controls the daemon's periodic backup worker (🎯T61).
	// Absent in config.json → all defaults apply, backup enabled.
	Backup BackupConfig `json:"backup,omitempty"`

	// CostReconciliation controls the Anthropic Admin API reconciler
	// (🎯T63). Disabled by default: even with ANTHROPIC_ADMIN_API_KEY
	// set in the environment, no outbound Admin API call is made until
	// the user explicitly opts in via this config block. This protects
	// users in security-reviewed environments where unsolicited egress
	// to hosted APIs is undesirable. The estimated-cost path (derived
	// from transcript tokens) is always on and requires zero external
	// calls.
	CostReconciliation CostReconciliationConfig `json:"cost_reconciliation,omitempty"`

	// Pricing gates fetching the model rate card (🎯T135). Disabled by
	// default, same posture as CostReconciliation and ImageEmbeddings:
	// the safe default for an unsolicited outbound call is not to make
	// it. With it off, mnemo reports token counts and reports every
	// model as unpriced — which is the honest state, and visibly
	// different from reporting zero.
	Pricing PricingConfig `json:"pricing,omitempty"`

	// DedupKey selects which identifiers collapse duplicate billable
	// records in usage accounting (🎯T135). Empty uses the default.
	DedupKey string `json:"dedup_key,omitempty"`

	// Budget defines the spending period and cap that spend is reported
	// against (🎯T135). Absent → no cap, so nothing alerts; usage
	// reporting is unaffected.
	Budget BudgetConfig `json:"budget,omitempty"`

	// ConnectionSweep controls the daemon_connections sweeper
	// (🎯T60). Absent in config.json → defaults apply, sweeper
	// enabled. Set {"connection_sweep": {"disabled": true}} to opt
	// out (the open-row count will then grow unbounded as it did
	// before — accepted only if some external mechanism reaps).
	ConnectionSweep ConnectionSweepConfig `json:"connection_sweep,omitempty"`

	// DisableUpgradeCheck turns off the periodic GitHub release poll
	// that powers the upgrade.available diag check (🎯T97.2). The
	// check is on by default (opt-out, like health notifications and
	// the always-on gh-backed PR/CI mirrors). When true, zero outbound
	// release-list calls are made.
	DisableUpgradeCheck bool `json:"disable_upgrade_check,omitempty"`

	// AutoUpgrade controls opt-in connection-preserving auto-apply
	// (🎯T97.5). Zero value / absent → disabled (notify-only via
	// upgrade.available). When enabled, only Homebrew non-Windows
	// installs actually apply; others stay notify-only.
	AutoUpgrade AutoUpgradeConfig `json:"auto_upgrade,omitempty"`

	// Plugins declares out-of-process (or in-process interpreted)
	// extension instances (🎯T102.2). Each entry names a plugin, its
	// transport (launch / connect / inprocess), enable flag, and
	// params. Metadata (facets, UI, config schema) is discovered from
	// the plugin's manifest endpoint — never duplicated here. Absent
	// or empty → no plugins. Hot-reloaded: enable starts an instance,
	// disable tears one down, without a daemon restart. Optional
	// on-disk home is ~/.mnemo/plugins/<name>/; a plugin may live
	// anywhere its config entry points.
	Plugins []PluginEntry `json:"plugins,omitempty"`

	// SignalSources are pure-config liveness probes (🎯T102.8) that need
	// no plugin process. Each stanza names a kind (file_mtime,
	// launchd, newest_artifact, last_commit), a path/label, an expected
	// cadence, and a grace multiple. Evaluated by the diag surface.
	SignalSources []SignalSource `json:"signal_sources,omitempty"`

	// Compression controls historical-row packing (🎯T162). Absent →
	// the daemon enqueues the backfill itself. This is finishing a
	// shipped migration, not opt-in egress, so the safe default is on.
	Compression CompressionConfig `json:"compression,omitempty"`

	// Hours configures the attended/agent hours report (🎯T202).
	Hours HoursConfig `json:"hours,omitempty"`

	// FileSnapshots keeps copies of the files agents change (🎯T299).
	// Off until roots names something: it copies the user's work, so it
	// waits to be told which.
	FileSnapshots FileSnapshotsConfig `json:"file_snapshots,omitempty"`
}

// FileSnapshotsConfig says which files to keep copies of, and where.
type FileSnapshotsConfig struct {
	// Roots are the directories whose files may be kept. Nothing outside
	// them is ever read. Supports ~. Empty → off.
	Roots []string `json:"roots,omitempty"`
	// Exclude are directories inside a root to leave alone. Supports ~.
	Exclude []string `json:"exclude,omitempty"`
	// Dir is where the store goes. It belongs on another volume than the
	// files. Its parent must exist. Supports ~. Empty, or while Dir's
	// volume is away → ~/.mnemo/file-snapshots.
	Dir string `json:"dir,omitempty"`
	// MaxGB is the size the store is pruned to (default 20).
	MaxGB float64 `json:"max_gb,omitempty"`
	// KeepDays is how long a replaced version is kept (default 30). The
	// newest version of a file is kept until space runs out.
	KeepDays int `json:"keep_days,omitempty"`
	// MaxFileMB is the largest file kept (default 1).
	MaxFileMB float64 `json:"max_file_mb,omitempty"`
}

// fileSnapshotsMinFree is what is left clear on the store's volume.
const fileSnapshotsMinFree = 10 << 30

// EffectiveDirs returns the store's directory and the one used while its
// volume is away, which is empty when they are the same.
func (c FileSnapshotsConfig) EffectiveDirs(home string) (dir, fallback string) {
	def := filepath.Join(home, ".mnemo", "file-snapshots")
	if c.Dir == "" {
		return def, ""
	}
	if dir = filepath.Clean(expandHome(c.Dir, home)); dir == def {
		return def, ""
	}
	return dir, def
}

// Resolve returns the worker's settings. ok is false when the feature is
// off. It judges the names alone, without touching a disk: the worker
// resolves links, and refuses a root that then turns out to hold the home
// folder.
func (c FileSnapshotsConfig) Resolve(home string) (cfg filesnap.Config, ok bool, err error) {
	if len(c.Roots) == 0 {
		return cfg, false, nil
	}
	abs := func(key string, list []string) ([]string, error) {
		var out []string
		for _, p := range list {
			p = expandHome(p, home)
			if !filepath.IsAbs(p) {
				return nil, fmt.Errorf("file_snapshots.%s: %q is not an absolute path", key, p)
			}
			p = filepath.Clean(p)
			if key == "roots" && (p == filepath.Dir(p) || home != "" && filesnap.Within(filepath.Clean(home), p)) {
				// The home folder holds keys, mail and browser profiles.
				return nil, fmt.Errorf("file_snapshots.roots: %q is too broad; name the directories that hold work", p)
			}
			out = append(out, p)
		}
		return out, nil
	}
	if cfg.Policy.Roots, err = abs("roots", c.Roots); err != nil {
		return cfg, false, err
	}
	if cfg.Policy.Exclude, err = abs("exclude", c.Exclude); err != nil {
		return cfg, false, err
	}
	cfg.Policy.Home = home
	if c.MaxGB < 0 || c.KeepDays < 0 || c.MaxFileMB < 0 {
		return cfg, false, fmt.Errorf("file_snapshots: max_gb, keep_days and max_file_mb must not be negative")
	}
	cfg.Dir, cfg.Fallback = c.EffectiveDirs(home)
	if !filepath.IsAbs(cfg.Dir) {
		return cfg, false, fmt.Errorf("file_snapshots.dir: %q is not an absolute path", c.Dir)
	}
	cfg.MaxBytes = int64(cmp.Or(c.MaxGB, 20) * (1 << 30))
	cfg.Keep = time.Duration(cmp.Or(c.KeepDays, 30)) * 24 * time.Hour
	cfg.Limits.MaxFile = int64(cmp.Or(c.MaxFileMB, 1) * (1 << 20))
	cfg.Limits.MaxNew = max(64<<20, cfg.Limits.MaxFile)
	cfg.MinFree = fileSnapshotsMinFree
	return cfg, true, nil
}

func expandHome(p, home string) string {
	if home != "" && p == "~" {
		return home
	}
	if home != "" && strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}

// HoursConfig configures where the hours worker reads human authorship
// from. Zero value / section omitted → T3 Code's default store.
type HoursConfig struct {
	// T3Store is the path of T3 Code's state database, read read-only.
	// Supports ~. Empty → ~/.t3/userdata/statev2.sqlite.
	T3Store string `json:"t3_store,omitempty"`
}

// EffectiveT3Store resolves the T3 store path against home.
func (c HoursConfig) EffectiveT3Store(home string) string {
	if c.T3Store == "" {
		return DefaultT3StorePath(home)
	}
	return BackupConfig{Dir: c.T3Store}.EffectiveDir(home)
}

// CompressionConfig gates the automatic historical-row packer (🎯T162).
// Zero value / section omitted → auto-backfill is on.
type CompressionConfig struct {
	// AutoBackfill, when explicitly false, stops the daemon from
	// enqueueing historical-row compression. Default true (absent = on).
	// Pointer so a missing key is distinguishable from false.
	AutoBackfill *bool `json:"auto_backfill,omitempty"`
}

// AutoBackfillEnabled reports whether the daemon should pack leftover
// plain rows on its own. True unless the operator set auto_backfill to
// false.
func (c CompressionConfig) AutoBackfillEnabled() bool {
	if c.AutoBackfill == nil {
		return true
	}
	return *c.AutoBackfill
}

// SignalSource kinds (🎯T102.8).
const (
	SignalKindFileMtime      = "file_mtime"
	SignalKindLaunchd        = "launchd"
	SignalKindNewestArtifact = "newest_artifact"
	SignalKindLastCommit     = "last_commit"
)

// SignalSource is one declarative liveness probe in config.json.
type SignalSource struct {
	// Name uniquely identifies the signal (used in diag check names).
	Name string `json:"name"`
	// Kind is one of file_mtime, launchd, newest_artifact, last_commit.
	Kind string `json:"kind"`
	// Path is the file, directory, or git repo path to observe.
	// Supports ~ expansion. For launchd, Path may be empty.
	Path string `json:"path,omitempty"`
	// Label is the launchd job label when Kind is launchd.
	Label string `json:"label,omitempty"`
	// Cadence is the expected update interval (Go duration, e.g. "1h").
	Cadence string `json:"cadence"`
	// GraceMultiple multiplies Cadence before the signal is stale
	// (default 2). Stale → diag fail/warn.
	GraceMultiple float64 `json:"grace_multiple,omitempty"`
	// Notify when true raises a notifier alert on fail transitions
	// (handled by the existing diag notification path when severity fails).
	Notify bool `json:"notify,omitempty"`
}

// Plugin transport constants (🎯T102.2). Use these instead of bare strings.
const (
	PluginTransportLaunch    = "launch"
	PluginTransportConnect   = "connect"
	PluginTransportInProcess = "inprocess"
)

// PluginEntry is one plugin declared in ~/.mnemo/config.json (🎯T102.2).
// Config only names the plugin, transport, enable flag, and params;
// facets/UI/schema come from GET …/manifest once the instance is up.
type PluginEntry struct {
	// Name uniquely identifies the plugin. Used as the URL segment
	// under /plugins/<name>/ and as the instance key in the registry.
	// Must be a non-empty path segment: [A-Za-z0-9][A-Za-z0-9_-]*.
	Name string `json:"name"`

	// Enabled starts the plugin when true. Disable tears the instance
	// down on hot-reload without removing the config entry.
	Enabled bool `json:"enabled"`

	// Transport selects how mnemo reaches the plugin:
	//   - "launch"    — spawn Command (+ Args); port via stdout handshake (🎯T102.4)
	//   - "connect"   — attach to an already-running server at URL (🎯T102.3)
	//   - "inprocess" — load Script as an in-process HTTP handler (🎯T102.6)
	Transport string `json:"transport"`

	// Command is the executable path for transport=launch. Supports ~.
	// May be absolute or relative; relative paths resolve against
	// ~/.mnemo/plugins/<name>/ when that home exists.
	Command string `json:"command,omitempty"`

	// Args are passed to Command on launch. Ignored for other transports.
	Args []string `json:"args,omitempty"`

	// URL is the base URL for transport=connect (http or https).
	// The plugin serves /ready and /manifest (and facets/UI) under it.
	URL string `json:"url,omitempty"`

	// Script is the path to an interpreted plugin for transport=inprocess.
	// Supports ~. Relative paths resolve against ~/.mnemo/plugins/<name>/.
	Script string `json:"script,omitempty"`

	// Params are free-form per-plugin settings. When the plugin has
	// published a config_schema via its manifest, writes may validate
	// against it; otherwise params pass through unchecked.
	Params map[string]any `json:"params,omitempty"`
}

// AutoUpgradeConfig gates automatic backend swaps after quiescence.
type AutoUpgradeConfig struct {
	// Enabled opts in to auto-apply. Default false — detection and
	// notification still work via upgrade.available when the upgrade
	// check is not disabled.
	Enabled bool `json:"enabled,omitempty"`

	// Quiescence is how long MCP traffic must be idle before apply
	// (Go duration string). Empty → "5m".
	Quiescence string `json:"quiescence,omitempty"`
}

// EffectiveQuiescence returns the parsed idle window or 5m.
func (a AutoUpgradeConfig) EffectiveQuiescence() (time.Duration, error) {
	if a.Quiescence == "" {
		return 5 * time.Minute, nil
	}
	d, err := time.ParseDuration(a.Quiescence)
	if err != nil {
		return 0, fmt.Errorf("auto_upgrade.quiescence: %w", err)
	}
	if d < 0 {
		return 0, fmt.Errorf("auto_upgrade.quiescence: must be non-negative, got %v", d)
	}
	return d, nil
}

// ConnectionSweepConfig controls how often the daemon checks for
// stale daemon_connections rows and how long a row must be idle
// before being marked closed. A zero-value ConnectionSweepConfig
// (i.e. the section absent from config.json) means enabled, sweep
// every minute, idle threshold 10 minutes.
type ConnectionSweepConfig struct {
	// Disabled opts out of the sweeper. Negated form so the zero
	// value (absent section) means enabled.
	Disabled bool `json:"disabled,omitempty"`

	// Interval between sweep ticks. Format: a Go time.ParseDuration
	// string. Empty → "1m".
	Interval string `json:"interval,omitempty"`

	// StaleAfter is the duration since last_seen_at after which a
	// connection is considered stale and marked closed. Format: a
	// Go time.ParseDuration string. Empty → "10m".
	StaleAfter string `json:"stale_after,omitempty"`
}

// IsEnabled reports whether the sweeper should run. Defaults to true;
// only an explicit `"disabled": true` opts out.
func (c ConnectionSweepConfig) IsEnabled() bool { return !c.Disabled }

// EffectiveInterval returns the parsed sweep interval, or 1 minute
// when unset.
func (c ConnectionSweepConfig) EffectiveInterval() (time.Duration, error) {
	if c.Interval == "" {
		return time.Minute, nil
	}
	d, err := time.ParseDuration(c.Interval)
	if err != nil {
		return 0, fmt.Errorf("interval: %w", err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("interval must be positive, got %v", d)
	}
	return d, nil
}

// EffectiveStaleAfter returns the parsed idle threshold, or 10 minutes
// when unset.
func (c ConnectionSweepConfig) EffectiveStaleAfter() (time.Duration, error) {
	if c.StaleAfter == "" {
		return 10 * time.Minute, nil
	}
	d, err := time.ParseDuration(c.StaleAfter)
	if err != nil {
		return 0, fmt.Errorf("stale_after: %w", err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("stale_after must be positive, got %v", d)
	}
	return d, nil
}

// CostReconciliationConfig gates the Anthropic Admin API reconciler.
// A zero-value CostReconciliationConfig (i.e. the section omitted from
// config.json) means disabled — opposite of BackupConfig's safety
// default, because the safe default for unsolicited outbound API calls
// is "do not call".
type CostReconciliationConfig struct {
	// Enabled opts in to the reconciler. When false (the zero value
	// and documented default), StartReconciler exits immediately and
	// makes zero Admin API calls regardless of whether
	// ANTHROPIC_ADMIN_API_KEY is set in the daemon's environment.
	Enabled bool `json:"enabled,omitempty"`
}

// IsEnabled reports whether the reconciler should run. False by
// default (zero-value config = no Admin API calls).
func (c CostReconciliationConfig) IsEnabled() bool { return c.Enabled }

// PricingConfig gates fetching the model rate card (🎯T135).
//
// A zero-value PricingConfig — the section omitted from config.json —
// means no fetch, on the same reasoning as CostReconciliationConfig.
// Everything else in cost accounting is arithmetic over transcripts mnemo
// already holds locally; the rate card is the one piece that has to come
// from somewhere, and one HTTP GET is still an HTTP GET.
//
// With this off, costs are not merely approximate — every model reports as
// unpriced, with its token counts intact. That is deliberate: a cost
// figure computed from no rate card would be zero, and zero is the one
// answer indistinguishable from "you spent nothing".
type PricingConfig struct {
	// Enabled opts in to fetching the rate card. When false, no request
	// is made and any previously cached card is still used — the cache is
	// local data, and declining to refresh it is not a reason to discard
	// what is already on disk.
	Enabled bool `json:"enabled,omitempty"`

	// RefreshHours is how often to re-fetch. Zero uses the default.
	RefreshHours int `json:"refresh_hours,omitempty"`

	// SourceURL overrides where the card is fetched from, for an
	// air-gapped mirror or a site-pinned copy. Empty uses the default.
	SourceURL string `json:"source_url,omitempty"`
}

// IsEnabled reports whether the rate card may be fetched. False by
// default (zero-value config = no outbound request).
func (c PricingConfig) IsEnabled() bool { return c.Enabled }

// DefaultRateCardRefreshHours is how often the card is re-fetched when
// opted in. Daily: prices change on the order of model releases, so
// anything more frequent is traffic without information.
const DefaultRateCardRefreshHours = 24

// EffectiveRefreshHours resolves the refresh interval.
func (c PricingConfig) EffectiveRefreshHours() int {
	if c.RefreshHours > 0 {
		return c.RefreshHours
	}
	return DefaultRateCardRefreshHours
}

// EffectiveSourceURL resolves where to fetch the card from.
func (c PricingConfig) EffectiveSourceURL() string {
	if c.SourceURL != "" {
		return c.SourceURL
	}
	return PricingSourceURL
}

// Deduplication keys (🎯T135).
//
// The key must identify the BILLABLE CALL, not the record's position in a
// file. Which identifiers do that is environment-dependent, which is why
// this is configurable rather than a constant.
//
// Against a provider's own API, message id plus request id is right.
// Behind a gateway it may not be: reported from production on a
// Bedrock-plus-Portkey path, duplicate message-id groups diverged
// substantially from the platform's own billing. A proxy is free to retry,
// coalesce or reissue identifiers, and either failure is available — ids
// reissued per attempt make one call look like several and the local
// figure over-counts; ids replayed across genuinely distinct calls make
// several look like one and it under-counts.
//
// The direction of the divergence tells you which you have, so
// reconciliation against the billing source is diagnostic rather than
// merely reassuring. Validate the key per serving path, and re-validate
// when the path changes.
const (
	// DedupKeyMessageRequest collapses records sharing both a message id
	// and a request id. The default, and correct against a direct API.
	DedupKeyMessageRequest = "message_request"

	// DedupKeyMessage collapses on message id alone. Use where a gateway
	// reissues request ids per retry of one billable call.
	DedupKeyMessage = "message"

	// DedupKeyNone counts every record. Use only after establishing that
	// the transcript records billable calls one-to-one; it is the
	// setting that produced a 2.54x over-count on input tokens here.
	DedupKeyNone = "none"
)

// EffectiveDedupKey resolves the deduplication key, defaulting to
// message+request and refusing to silently accept a name it does not
// recognise — a typo that quietly disabled deduplication would inflate
// every figure by roughly 2x with nothing to show for it.
func (c Config) EffectiveDedupKey() string {
	switch c.DedupKey {
	case DedupKeyMessage, DedupKeyNone, DedupKeyMessageRequest:
		return c.DedupKey
	default:
		return DedupKeyMessageRequest
	}
}

// BudgetConfig defines the period spend is measured against (🎯T135).
//
// A cap alone would be nearly useless. "80% consumed" arrives after the
// decision that caused it, so alerting is on the PROJECTION — at this burn
// rate, the month exceeds its cap on the 19th — which is a statement you
// can still act on.
type BudgetConfig struct {
	// MonthlyCapUSD is the spend ceiling for one period. Zero means no
	// cap: spend is still reported, nothing alerts.
	MonthlyCapUSD float64 `json:"monthly_cap_usd,omitempty"`

	// Timezone is the IANA zone the period boundary and daily buckets are
	// computed in. Empty uses UTC.
	//
	// Explicit rather than the host locale, because the same data must
	// not produce different reports on different machines — and because
	// a period boundary is exactly where the difference shows up.
	Timezone string `json:"timezone,omitempty"`

	// WarnAtPct is the projected-consumption fraction that raises a
	// warning, as a percentage of the cap. Zero uses the default.
	//
	// It applies to the PROJECTED end-of-period total, not the amount
	// spent so far, so it can exceed 100: a projection of 140% of cap is
	// a meaningful thing to be told on the 8th.
	WarnAtPct float64 `json:"warn_at_pct,omitempty"`
}

// DefaultBudgetWarnPct raises a warning once the period is projected to
// finish at or above the cap. Set below 100 to be told earlier.
const DefaultBudgetWarnPct = 100

// EffectiveWarnPct resolves the projected-consumption warning threshold.
func (c BudgetConfig) EffectiveWarnPct() float64 {
	if c.WarnAtPct > 0 {
		return c.WarnAtPct
	}
	return DefaultBudgetWarnPct
}

// Location resolves the budget timezone, falling back to UTC when unset
// or unloadable. A bad zone name must not take the daemon down, and UTC
// is the one choice that is wrong consistently rather than silently.
func (c BudgetConfig) Location() *time.Location {
	if c.Timezone == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(c.Timezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

// Terminal backend names accepted by TerminalConfig.Backend (🎯T126).
const (
	TerminalBackendITerm2 = "iterm2"
	TerminalBackendCmux   = "cmux"
)

// TerminalConfig selects the app that opens threads and resumes sessions
// (🎯T126). A zero value — section omitted — means iTerm2, preserving
// pre-T126 behaviour. Read per open (no restart); an unsupported name
// fails validation and Go naming the value rather than falling through
// to a cryptic osascript error.
type TerminalConfig struct {
	// Backend is "iterm2" (default) or "cmux".
	Backend string `json:"backend,omitempty"`
}

// EffectiveBackend returns the configured terminal backend, defaulting
// to iterm2 when unset.
func (c TerminalConfig) EffectiveBackend() string {
	b := strings.TrimSpace(c.Backend)
	if b == "" {
		return TerminalBackendITerm2
	}
	return b
}

// ImageEmbeddingsConfig gates the CLIP image embedder (🎯T121). A
// zero-value ImageEmbeddingsConfig — the section omitted from
// config.json — means disabled, on the same reasoning as
// CostReconciliationConfig: the safe default for a feature that fetches
// from PyPI and the HuggingFace Hub is "do not fetch".
//
// Only embedding-backed image search (semantic / similar) depends on
// this. Image extraction, OCR, AI descriptions and FTS are unaffected.
type ImageEmbeddingsConfig struct {
	// Enabled opts in to the embedder. When false (the zero value and
	// documented default) no embedding subprocess is spawned, so no
	// PyPI resolution and no model-weight download happen regardless of
	// whether uv and the helper script are present.
	Enabled bool `json:"enabled,omitempty"`
}

// IsEnabled reports whether the image embedder should run. False by
// default (zero-value config = no PyPI / HuggingFace fetches).
func (c ImageEmbeddingsConfig) IsEnabled() bool { return c.Enabled }

// VaultClusteringConfig drives the document-level themes engine (🎯T64.8).
// Defaults keep the whole pipeline offline: heuristic clustering and
// bigram labels. Hosted embeddings and LLM labelling each need their own
// explicit engine string — API keys alone never open egress.
type VaultClusteringConfig struct {
	// Engine is "heuristic" (default) or "embeddings" (opt-in).
	Engine string `json:"engine,omitempty"`

	// EmbeddingProvider selects the concrete provider when Engine is
	// "embeddings". Default "voyage".
	EmbeddingProvider string `json:"embedding_provider,omitempty"`

	// EmbeddingModel pins the model name in the cluster_embeddings cache
	// key. Default "voyage-3-lite".
	EmbeddingModel string `json:"embedding_model,omitempty"`

	// EmbeddingModelVersion overrides the provider-reported version tag
	// used in the cache key. Empty → provider-reported (or "").
	EmbeddingModelVersion string `json:"embedding_model_version,omitempty"`

	// HeuristicThreshold is the single-link cosine cut for Engine B.
	// Zero → 0.35.
	HeuristicThreshold float64 `json:"heuristic_threshold,omitempty"`

	// EmbeddingThreshold is the single-link cosine cut for Engine A.
	// Zero → 0.55.
	EmbeddingThreshold float64 `json:"embedding_threshold,omitempty"`

	// MinClusterWeight drops themes whose summed member weights fall
	// below this. Zero → 3.
	MinClusterWeight float64 `json:"min_cluster_weight,omitempty"`

	// MaxThemes caps emitted themes per pass. Zero → 200.
	MaxThemes int `json:"max_themes,omitempty"`

	// MaxDocs caps corpus size before clustering (cost backstop after
	// 🎯T64.11's super-quadratic lesson). Zero → 5000.
	MaxDocs int `json:"max_docs,omitempty"`

	// RetireAfter is how long a theme may sit without a new member
	// before auto-archive. Go duration string; empty → "4320h" (180d).
	RetireAfter string `json:"retire_after,omitempty"`

	// MaxRunHistory trims cluster_runs older than the newest N rows.
	// Zero → 1000.
	MaxRunHistory int `json:"max_run_history,omitempty"`

	// RecomputeInterval is the worker cadence. Empty → "24h".
	RecomputeInterval string `json:"recompute_interval,omitempty"`

	// Label configures the labelling chain (user-anchor → optional LLM
	// → bigram). Nested so label.engine is independent of the clustering
	// engine opt-in.
	Label VaultClusteringLabelConfig `json:"label,omitempty"`

	// BalanceFactor caps dominant-repo contribution in the heuristic
	// engine (per-repo quota = factor × second-largest). Zero disables;
	// default when unset is applied via EffectiveBalanceFactor (2.0).
	// Use a negative value is not supported; omit or set 0 to disable.
	BalanceFactor *float64 `json:"balance_factor,omitempty"`

	// FallbackToHeuristicOnOutage controls Engine A outage behaviour.
	// Nil → true.
	FallbackToHeuristicOnOutage *bool `json:"fallback_to_heuristic_on_outage,omitempty"`
}

// VaultClusteringLabelConfig is the labelling half of the two-key matrix.
type VaultClusteringLabelConfig struct {
	// Engine is "bigram" (default) or "llm" (opt-in).
	Engine string `json:"engine,omitempty"`

	// UserMinTokens is the body-length gate for user-anchor labels.
	// Zero → 200.
	UserMinTokens int `json:"user_min_tokens,omitempty"`

	// UserFilenameExclude extends the default daily-note exclusion
	// regex set.
	UserFilenameExclude []string `json:"user_filename_exclude,omitempty"`
}

// EffectiveEngine returns "heuristic" unless the user opted into embeddings.
func (c VaultClusteringConfig) EffectiveEngine() string {
	switch strings.ToLower(strings.TrimSpace(c.Engine)) {
	case "embeddings", "embedding":
		return "embeddings"
	default:
		return "heuristic"
	}
}

// EffectiveLabelEngine returns "bigram" unless the user opted into LLM labels.
func (c VaultClusteringConfig) EffectiveLabelEngine() string {
	switch strings.ToLower(strings.TrimSpace(c.Label.Engine)) {
	case "llm":
		return "llm"
	default:
		return "bigram"
	}
}

func (c VaultClusteringConfig) EffectiveHeuristicThreshold() float64 {
	if c.HeuristicThreshold > 0 {
		return c.HeuristicThreshold
	}
	return 0.35
}

func (c VaultClusteringConfig) EffectiveEmbeddingThreshold() float64 {
	if c.EmbeddingThreshold > 0 {
		return c.EmbeddingThreshold
	}
	return 0.55
}

func (c VaultClusteringConfig) EffectiveMinClusterWeight() float64 {
	if c.MinClusterWeight > 0 {
		return c.MinClusterWeight
	}
	return 3
}

func (c VaultClusteringConfig) EffectiveMaxThemes() int {
	if c.MaxThemes > 0 {
		return c.MaxThemes
	}
	return 200
}

func (c VaultClusteringConfig) EffectiveMaxDocs() int {
	if c.MaxDocs > 0 {
		return c.MaxDocs
	}
	return 5000
}

func (c VaultClusteringConfig) EffectiveMaxRunHistory() int {
	if c.MaxRunHistory > 0 {
		return c.MaxRunHistory
	}
	return 1000
}

func (c VaultClusteringConfig) EffectiveUserMinTokens() int {
	if c.Label.UserMinTokens > 0 {
		return c.Label.UserMinTokens
	}
	return 200
}

func (c VaultClusteringConfig) EffectiveEmbeddingProvider() string {
	if strings.TrimSpace(c.EmbeddingProvider) != "" {
		return c.EmbeddingProvider
	}
	return "voyage"
}

func (c VaultClusteringConfig) EffectiveEmbeddingModel() string {
	if strings.TrimSpace(c.EmbeddingModel) != "" {
		return c.EmbeddingModel
	}
	return "voyage-3-lite"
}

func (c VaultClusteringConfig) EffectiveRetireAfter() time.Duration {
	if c.RetireAfter == "" {
		return 180 * 24 * time.Hour
	}
	d, err := time.ParseDuration(c.RetireAfter)
	if err != nil || d <= 0 {
		return 180 * 24 * time.Hour
	}
	return d
}

func (c VaultClusteringConfig) EffectiveRecomputeInterval() time.Duration {
	if c.RecomputeInterval == "" {
		return 24 * time.Hour
	}
	d, err := time.ParseDuration(c.RecomputeInterval)
	if err != nil || d <= 0 {
		return 24 * time.Hour
	}
	return d
}

// EffectiveBalanceFactor returns the per-repo down-sample factor.
// Default 2.0. Explicit 0 (via pointer) disables.
func (c VaultClusteringConfig) EffectiveBalanceFactor() float64 {
	if c.BalanceFactor == nil {
		return 2.0
	}
	if *c.BalanceFactor < 0 {
		return 2.0
	}
	return *c.BalanceFactor
}

func (c VaultClusteringConfig) EffectiveFallbackToHeuristicOnOutage() bool {
	if c.FallbackToHeuristicOnOutage == nil {
		return true
	}
	return *c.FallbackToHeuristicOnOutage
}

// BackupConfig controls the periodic backup worker. Field defaults are
// resolved via the Effective* methods so a zero-value BackupConfig (the
// state when config.json omits the "backup" section entirely) gets
// sensible behaviour: enabled, ~/.mnemo/backups, 7 dailies, 03:00–04:00
// local window, 15 min quiescence threshold.
type BackupConfig struct {
	// Disabled opts out of periodic backups. Negated form chosen so
	// the zero value (BackupConfig{}, what you get when config.json
	// omits the "backup" key entirely) means enabled — backups are the
	// safe default.
	Disabled bool `json:"disabled,omitempty"`

	// Dir is the backup directory. Supports ~ for the user's home.
	// Empty → ~/.mnemo/backups.
	Dir string `json:"dir,omitempty"`

	// StagingDir is where a snapshot is written while Dir does not
	// answer — an external volume unplugged, or withheld by macOS until
	// a permission prompt is answered (🎯T201). The replicator copies it
	// to Dir when Dir returns, then deletes it. Supports ~. Empty →
	// ~/.mnemo/backups/staging. Ignored when Dir is the default, which
	// is already on the database's volume.
	StagingDir string `json:"staging_dir,omitempty"`

	// KeepDailies caps the number of daily and pre-migration snapshots
	// retained (manual ones have their own pool, KeepManual). Older
	// backups beyond this count are deleted after a successful run,
	// never before, so the replacement always exists before its
	// predecessor is removed. 0 or unset → 1.
	//
	// One is deliberate. At 7 the directory held ~81 GB against an
	// 18.9 GB database — 4.3x the data it protects, scaling with it.
	// The snapshot guards against losing the file, and a restore uses
	// the newest copy; depth would only help for damage noticed after
	// the next snapshot has already run, which is a different problem
	// from the one this solves. Raise it if you want that window.
	KeepDailies int `json:"keep_dailies,omitempty"`

	// KeepManual caps the number of manual snapshots (mnemo_ops
	// op=backup_now) retained, in a pool separate from KeepDailies so
	// the nightly run can never delete one: only a newer manual
	// snapshot pushes the oldest out. Bounded rather than unlimited
	// because an unpruned snapshot path grows without bound at ~24 GB a
	// time (🎯T158). 0 or unset → 2.
	KeepManual int `json:"keep_manual,omitempty"`

	// WindowStart and WindowEnd bound the local time-of-day during
	// which the worker may take its daily snapshot. Format "HH:MM"
	// (24h). Empty → "03:00" / "04:00".
	WindowStart string `json:"window_start,omitempty"`
	WindowEnd   string `json:"window_end,omitempty"`

	// QuiescenceMin is the minimum time since the last recorded write
	// activity (Store.NoteActivity) before the worker will snapshot.
	// Format: a Go time.ParseDuration string. Empty → "15m".
	QuiescenceMin string `json:"quiescence_min,omitempty"`
}

// IsEnabled reports whether the periodic backup worker should run.
// Defaults to true; only an explicit `"disabled": true` opts out.
func (b BackupConfig) IsEnabled() bool { return !b.Disabled }

// EffectiveDir returns Dir with ~ expanded, or ~/.mnemo/backups when
// Dir is empty. userHome is the home directory used for expansion.
func (b BackupConfig) EffectiveDir(userHome string) string {
	d := b.Dir
	if d == "" {
		return filepath.Join(userHome, ".mnemo", "backups")
	}
	if userHome != "" {
		switch {
		case d == "~":
			return userHome
		case strings.HasPrefix(d, "~/"):
			return filepath.Join(userHome, d[2:])
		}
	}
	return d
}

// EffectiveStagingDir returns the staging directory for a custom Dir:
// StagingDir with ~ expanded, or ~/.mnemo/backups/staging. It returns ""
// when Dir is the default: staging beside the database for a
// destination that is already beside the database would only copy the
// snapshot onto the volume it is on.
func (b BackupConfig) EffectiveStagingDir(userHome string) string {
	def := filepath.Join(userHome, ".mnemo", "backups")
	if filepath.Clean(b.EffectiveDir(userHome)) == filepath.Clean(def) {
		return ""
	}
	if b.StagingDir == "" {
		return filepath.Join(def, "staging")
	}
	return BackupConfig{Dir: b.StagingDir}.EffectiveDir(userHome)
}

// EffectiveKeepDailies returns KeepDailies or 1 when unset.
func (b BackupConfig) EffectiveKeepDailies() int {
	if b.KeepDailies > 0 {
		return b.KeepDailies
	}
	return 1
}

// EffectiveKeepManual returns KeepManual or backup.DefaultKeepManual (2)
// when unset.
func (b BackupConfig) EffectiveKeepManual() int {
	if b.KeepManual > 0 {
		return b.KeepManual
	}
	return 2
}

// EffectiveWindow returns the [start, end) local time-of-day window for
// the daily backup attempt. Returns parsed time.Duration offsets from
// midnight rather than parsed times, since the worker needs to compute
// "next 03:17 today or tomorrow" against the wall clock.
//
// Returns an error if WindowStart/WindowEnd are set but malformed.
// Defaults: 3h, 4h (03:00, 04:00).
func (b BackupConfig) EffectiveWindow() (start, end time.Duration, err error) {
	start, err = parseHHMM(b.WindowStart, 3*time.Hour)
	if err != nil {
		return 0, 0, fmt.Errorf("window_start: %w", err)
	}
	end, err = parseHHMM(b.WindowEnd, 4*time.Hour)
	if err != nil {
		return 0, 0, fmt.Errorf("window_end: %w", err)
	}
	if end <= start {
		return 0, 0, fmt.Errorf("window_end (%v) must be > window_start (%v)", end, start)
	}
	return start, end, nil
}

// EffectiveQuiescenceMin returns the parsed quiescence threshold, or
// 15 minutes when unset. Errors are surfaced so config validation can
// catch a typo'd value at write time.
func (b BackupConfig) EffectiveQuiescenceMin() (time.Duration, error) {
	if b.QuiescenceMin == "" {
		return 15 * time.Minute, nil
	}
	d, err := time.ParseDuration(b.QuiescenceMin)
	if err != nil {
		return 0, fmt.Errorf("quiescence_min: %w", err)
	}
	if d < 0 {
		return 0, fmt.Errorf("quiescence_min: must be non-negative, got %v", d)
	}
	return d, nil
}

// parseHHMM parses "HH:MM" (24-hour, leading zeros optional) and
// returns the offset from midnight. Empty input returns dflt.
func parseHHMM(s string, dflt time.Duration) (time.Duration, error) {
	if s == "" {
		return dflt, nil
	}
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, fmt.Errorf("expected HH:MM, got %q", s)
	}
	h, err := parseUintBounded(parts[0], 0, 23)
	if err != nil {
		return 0, fmt.Errorf("hour: %w", err)
	}
	m, err := parseUintBounded(parts[1], 0, 59)
	if err != nil {
		return 0, fmt.Errorf("minute: %w", err)
	}
	return time.Duration(h)*time.Hour + time.Duration(m)*time.Minute, nil
}

func parseUintBounded(s string, lo, hi int) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("non-digit in %q", s)
		}
		n = n*10 + int(c-'0')
	}
	if n < lo || n > hi {
		return 0, fmt.Errorf("%d out of range [%d,%d]", n, lo, hi)
	}
	return n, nil
}

// LinkedInstance is one peer mnemo endpoint the daemon may query.
type LinkedInstance struct {
	// Name uniquely identifies the peer. Used for log lines and to
	// attribute federated query results back to the source peer.
	Name string `json:"name"`

	// URL is the peer's MCP endpoint, https only.
	URL string `json:"url"`

	// PeerCert is either the bare basename of a file under
	// ~/.mnemo/peers/ (e.g. "alice" → ~/.mnemo/peers/alice.pem) or an
	// inline PEM-encoded X.509 certificate. The first form is the
	// usual case; inline PEM is for small deployments that want
	// everything in one config file.
	PeerCert string `json:"peer_cert"`
}

// LoadConfig reads ~/.mnemo/config.json. Returns a zero Config if the
// file doesn't exist. Federation peers (LinkedInstances) are validated
// against ~/.mnemo/peers/; any structural problem (duplicate name,
// non-https URL, unresolvable peer cert) returns an error so startup
// fails loud rather than silently disabling federation.
func LoadConfig() (Config, error) {
	home, err := EffectiveHome()
	if err != nil {
		return Config{}, err
	}
	cfg, err := loadConfigFrom(filepath.Join(home, ".mnemo", "config.json"))
	if err != nil {
		return Config{}, err
	}
	if err := cfg.validateLinkedInstances(filepath.Join(home, ".mnemo", "peers")); err != nil {
		return Config{}, err
	}
	if err := cfg.validatePlugins(home); err != nil {
		return Config{}, err
	}
	if err := cfg.validateSummariser(); err != nil {
		return Config{}, err
	}
	if err := cfg.validateTerminal(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func loadConfigFrom(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Config{}, nil
		}
		return Config{}, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ConfigPath returns the absolute path to ~/.mnemo/config.json for the
// current process user. Returns an error only when the home directory
// cannot be resolved.
func ConfigPath() (string, error) {
	home, err := EffectiveHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".mnemo", "config.json"), nil
}

// WriteConfig persists cfg to ~/.mnemo/config.json atomically and after
// passing the same federation-peer validation that LoadConfig applies on
// startup. The write is atomic in the rename-into-place sense: a tmp
// file is written next to the target and renamed once fsync'd, so a
// crashed writer cannot leave a half-formed config visible to a
// subsequent LoadConfig call.
//
// vault_path is trial-balloon validated (see validateVaultPath) before
// the rename so the persisted config is always loadable cleanly — a
// path that vault.New would reject is rejected here too, leaving the
// previous on-disk config intact.
//
// Used by the mnemo_config MCP tool to apply runtime configuration
// changes (chiefly vault_path) without requiring a daemon restart.
func WriteConfig(cfg Config) error {
	home, err := EffectiveHome()
	if err != nil {
		return err
	}
	if err := cfg.validateLinkedInstances(filepath.Join(home, ".mnemo", "peers")); err != nil {
		return err
	}
	if err := cfg.validateVaultPath(home); err != nil {
		return err
	}
	if err := cfg.validateVaultLayout(); err != nil {
		return err
	}
	if err := cfg.validatePlugins(home); err != nil {
		return err
	}
	if err := cfg.validateVaultProfile(); err != nil {
		return err
	}
	if err := cfg.validateSummariser(); err != nil {
		return err
	}
	if err := cfg.validateTerminal(); err != nil {
		return err
	}
	if _, _, err := cfg.FileSnapshots.Resolve(home); err != nil {
		return err
	}
	path := filepath.Join(home, ".mnemo", "config.json")
	return writeConfigTo(path, cfg)
}

// validateTerminal rejects unknown terminal.backend values so a typo
// fails at write/load time rather than at the next thread-go with a
// cryptic osascript error (🎯T126).
func (c Config) validateTerminal() error {
	b := strings.TrimSpace(c.Terminal.Backend)
	if b == "" {
		return nil
	}
	switch b {
	case TerminalBackendITerm2, TerminalBackendCmux:
		return nil
	default:
		return fmt.Errorf(
			"terminal.backend %q is not supported (want %q or %q)",
			b, TerminalBackendITerm2, TerminalBackendCmux)
	}
}

// validateSummariser rejects unknown summariser.provider values so a typo
// does not silently fall back at Task spawn time.
func (c Config) validateSummariser() error {
	p := normalizeSummariserProvider(c.Summariser.Provider)
	if p == "" {
		return nil // auto
	}
	switch p {
	case "grok", "claude":
		return nil
	default:
		return fmt.Errorf("summariser.provider %q is invalid; must be %q, %q, or omit/auto",
			c.Summariser.Provider, "grok", "claude")
	}
}

// validateVaultProfile rejects unknown vault_profile values so a typo
// (e.g. "obsidan", "Logseq") never persists into config.json. Empty is
// permitted — ResolvedVaultProfile auto-detects at runtime. (🎯T64.5)
func (c Config) validateVaultProfile() error {
	switch c.VaultProfile {
	case "", VaultProfileObsidian, VaultProfileLogseq, VaultProfileFoam, VaultProfileGeneric:
		return nil
	default:
		return fmt.Errorf("vault_profile %q is invalid; must be one of %q, %q, %q, %q",
			c.VaultProfile, VaultProfileObsidian, VaultProfileLogseq, VaultProfileFoam, VaultProfileGeneric)
	}
}

// validateVaultLayout rejects unknown vault_layout values so a typo
// (e.g. "v3", "Both") never persists into config.json. Empty is
// permitted — the resolver picks a default at runtime.
func (c Config) validateVaultLayout() error {
	switch c.VaultLayout {
	case "", VaultLayoutV1, VaultLayoutBoth, VaultLayoutV2:
		// nil check is on VaultLayoutSoakWarnAfter format.
	default:
		return fmt.Errorf("vault_layout %q is invalid; must be one of \"v1\", \"both\", \"v2\"", c.VaultLayout)
	}
	if c.VaultLayoutSoakWarnAfter != "" {
		d, err := time.ParseDuration(c.VaultLayoutSoakWarnAfter)
		if err != nil {
			return fmt.Errorf("vault_layout_soak_warn_after: %w", err)
		}
		if d <= 0 {
			return fmt.Errorf("vault_layout_soak_warn_after must be positive, got %v", d)
		}
	}
	return nil
}

// validateVaultPath mirrors the only fallible step of vault.New
// (os.MkdirAll on the resolved root) so a bad vault_path is rejected
// before WriteConfig commits the new config to disk. Without this
// check, a write of e.g. {"vault_path": "/dev/null"} succeeds and
// persists; the subsequent Reload's swapVault fails and surfaces a
// Warning, but the on-disk config is already wrong and the next
// daemon start re-hits the failure during initial setup.
//
// home is the daemon's home directory — used to ~-expand vault_path.
// In the common single-user deployment this matches the per-user
// homeDir that Reload's swapVault uses. On a multi-user Windows
// Service install where different users may resolve ~ differently,
// trial-balloon coverage against the daemon home is still enough to
// catch the typical "garbage path" mistake; user-specific resolution
// failures continue to surface as Reload Warnings.
//
// Empty VaultPath is the documented "vault disabled" state and skips
// validation.
func (c Config) validateVaultPath(home string) error {
	resolved := c.ResolvedVaultPath(home)
	if resolved == "" {
		return nil
	}
	if err := os.MkdirAll(resolved, 0o755); err != nil {
		return fmt.Errorf("vault_path %q is not usable: %w", c.VaultPath, err)
	}
	return nil
}

// writeConfigTo is the testable core of WriteConfig: it writes cfg to
// path using a sibling tmp file + rename so concurrent readers always
// observe either the previous or the new file, never a partial write.
// The parent directory is created if missing (mode 0o755).
func writeConfigTo(path string, cfg Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config.json.*")
	if err != nil {
		return fmt.Errorf("create tmp: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("write tmp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("sync tmp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close tmp: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}

// validatePlugins enforces the 🎯T102.2 config contract: unique names,
// recognised transports, and transport-specific required fields.
// Metadata fields (facets, UI, schema) must not appear in config —
// they are discovered from the plugin's manifest endpoint, so this
// validator never accepts or requires them.
//
// home is the daemon home for ~ expansion of command/script paths;
// empty home skips expansion but still validates structure.
func (c Config) validatePlugins(home string) error {
	seen := map[string]int{}
	for i, p := range c.Plugins {
		if p.Name == "" {
			return fmt.Errorf("plugins[%d]: name is required", i)
		}
		if !validPluginName(p.Name) {
			return fmt.Errorf("plugins[%d]: name %q is invalid; must match [A-Za-z0-9][A-Za-z0-9_-]*", i, p.Name)
		}
		if prev, dup := seen[p.Name]; dup {
			return fmt.Errorf("plugins: duplicate name %q at indexes %d and %d", p.Name, prev, i)
		}
		seen[p.Name] = i

		switch p.Transport {
		case PluginTransportLaunch:
			if strings.TrimSpace(p.Command) == "" {
				return fmt.Errorf("plugins[%q]: command is required for transport=launch", p.Name)
			}
		case PluginTransportConnect:
			if strings.TrimSpace(p.URL) == "" {
				return fmt.Errorf("plugins[%q]: url is required for transport=connect", p.Name)
			}
			u, err := url.Parse(p.URL)
			if err != nil {
				return fmt.Errorf("plugins[%q]: parse url %q: %w", p.Name, p.URL, err)
			}
			if u.Scheme != "http" && u.Scheme != "https" {
				return fmt.Errorf("plugins[%q]: url scheme must be http or https, got %q", p.Name, u.Scheme)
			}
			if u.Host == "" {
				return fmt.Errorf("plugins[%q]: url must include a host", p.Name)
			}
		case PluginTransportInProcess:
			if strings.TrimSpace(p.Script) == "" {
				return fmt.Errorf("plugins[%q]: script is required for transport=inprocess", p.Name)
			}
		case "":
			return fmt.Errorf("plugins[%q]: transport is required (launch, connect, or inprocess)", p.Name)
		default:
			return fmt.Errorf("plugins[%q]: transport %q is invalid; must be launch, connect, or inprocess", p.Name, p.Transport)
		}
		_ = home // reserved for future path-existence checks; structure-only for now
	}
	return nil
}

// validPluginName reports whether name is a safe single path segment
// for /plugins/<name>/ (no slashes, dots, or spaces).
func validPluginName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			// ok
		case r == '_' || r == '-':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// DefaultPluginsDir returns the optional on-disk plugins home root:
// ~/.mnemo/plugins. Individual plugins live under <root>/<name>/.
func DefaultPluginsDir(userHome string) string {
	if userHome == "" {
		return ""
	}
	return filepath.Join(userHome, ".mnemo", "plugins")
}

// PluginHome returns the optional default home for a named plugin:
// ~/.mnemo/plugins/<name>. Config may still point command/script
// anywhere; this is only a convention for relative resolution.
func PluginHome(userHome, name string) string {
	root := DefaultPluginsDir(userHome)
	if root == "" || name == "" {
		return ""
	}
	return filepath.Join(root, name)
}

// ExpandPluginPath expands ~ in path relative to userHome. Empty path
// returns empty. When path is relative (not absolute and not ~-prefixed)
// and pluginHome is non-empty, it is joined under pluginHome so a
// command of "bin/plugin" under ~/.mnemo/plugins/foo/ resolves correctly.
func ExpandPluginPath(path, userHome, pluginHome string) string {
	if path == "" {
		return ""
	}
	if userHome != "" {
		switch {
		case path == "~":
			return userHome
		case strings.HasPrefix(path, "~/"):
			return filepath.Join(userHome, path[2:])
		}
	}
	if filepath.IsAbs(path) {
		return path
	}
	if pluginHome != "" {
		return filepath.Join(pluginHome, path)
	}
	return path
}

// validateLinkedInstances enforces the rules documented on
// LinkedInstance: unique names, https-only URLs, and resolvable
// peer certificates (either as a name under peersDir or as inline
// PEM that parses as an X.509 certificate). Returns the first
// violation encountered; the error message names the offending entry
// (or pair) so the user can correct config.json without grep.
func (c Config) validateLinkedInstances(peersDir string) error {
	seen := map[string]int{}
	for i, li := range c.LinkedInstances {
		if li.Name == "" {
			return fmt.Errorf("linked_instances[%d]: name is required", i)
		}
		if prev, dup := seen[li.Name]; dup {
			return fmt.Errorf("linked_instances: duplicate name %q at indexes %d and %d", li.Name, prev, i)
		}
		seen[li.Name] = i

		if li.URL == "" {
			return fmt.Errorf("linked_instances[%q]: url is required", li.Name)
		}
		u, err := url.Parse(li.URL)
		if err != nil {
			return fmt.Errorf("linked_instances[%q]: parse url %q: %w", li.Name, li.URL, err)
		}
		if u.Scheme != "https" {
			return fmt.Errorf("linked_instances[%q]: url scheme must be https, got %q", li.Name, u.Scheme)
		}

		if li.PeerCert == "" {
			return fmt.Errorf("linked_instances[%q]: peer_cert is required", li.Name)
		}
		if err := validatePeerCert(li.Name, li.PeerCert, peersDir); err != nil {
			return err
		}
	}
	return nil
}

// validatePeerCert resolves and parses li.PeerCert via the same logic
// as ResolvePeerCert; the validation pass is just "did this resolve".
func validatePeerCert(name, value, peersDir string) error {
	li := LinkedInstance{Name: name, PeerCert: value}
	if _, err := li.ResolvePeerCert(peersDir); err != nil {
		return err
	}
	return nil
}

// ResolvePeerCert returns the parsed X.509 certificate for
// li.PeerCert. If PeerCert contains a "-----BEGIN" marker it is
// treated as inline PEM; otherwise it is treated as a basename to
// resolve under peersDir/<name>.pem. Errors include the instance
// name so they make sense in startup logs.
func (li LinkedInstance) ResolvePeerCert(peersDir string) (*x509.Certificate, error) {
	if looksLikeInlinePEM(li.PeerCert) {
		block, _ := pem.Decode([]byte(li.PeerCert))
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("linked_instances[%q]: inline peer_cert is not a CERTIFICATE PEM block", li.Name)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("linked_instances[%q]: parse inline peer_cert: %w", li.Name, err)
		}
		return cert, nil
	}

	path := filepath.Join(peersDir, li.PeerCert+".pem")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("linked_instances[%q]: peer_cert %q not found at %s: %w", li.Name, li.PeerCert, path, err)
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("linked_instances[%q]: peer_cert %s: no CERTIFICATE PEM block", li.Name, path)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("linked_instances[%q]: parse peer_cert %s: %w", li.Name, path, err)
	}
	return cert, nil
}

func looksLikeInlinePEM(s string) bool {
	return strings.Contains(s, "-----BEGIN")
}

// DefaultWorkspaceRoots returns the default workspace roots: [~/work].
// This matches the convention used across the global CLAUDE.md for
// Go-style repo layouts (~/work/github.com/org/repo).
func DefaultWorkspaceRoots() []string {
	home, err := EffectiveHome()
	if err != nil {
		return nil
	}
	return []string{filepath.Join(home, "work")}
}

// ResolvedWorkspaceRoots returns the WorkspaceRoots as configured, or
// DefaultWorkspaceRoots if none are set.
func (c Config) ResolvedWorkspaceRoots() []string {
	if len(c.WorkspaceRoots) == 0 {
		return DefaultWorkspaceRoots()
	}
	return c.WorkspaceRoots
}

// ResolvedVaultPath returns VaultPath with ~ expanded using userHome.
// Returns "" when VaultPath is not set (vault export disabled).
// userHome is passed in rather than looked up here so ForUser can
// expand ~ relative to the target user's home directory, not the
// daemon's own home (relevant on Windows where LocalSystem runs the
// daemon but a named user's vault path is configured).
func (c Config) ResolvedVaultPath(userHome string) string {
	p := c.VaultPath
	if p == "" {
		return ""
	}
	if userHome != "" {
		switch {
		case p == "~":
			return userHome
		case strings.HasPrefix(p, "~/"):
			return filepath.Join(userHome, p[2:])
		}
	}
	return p
}

// Vault indexing scope constants. Use these instead of bare string
// literals so a typo surfaces at compile time.
const (
	VaultIndexingScopeMnemoOnly = "_mnemo_only"
	VaultIndexingScopeFull      = "full"
	VaultIndexingScopeIncludes  = "includes"
)

// Vault layout constants (🎯T64.2). Use these instead of bare strings.
const (
	VaultLayoutV1   = "v1"
	VaultLayoutBoth = "both"
	VaultLayoutV2   = "v2"
)

// Vault PKM profile constants (🎯T64.5). Select the tool-specific
// rendering dialect for the vault. Use these instead of bare strings.
const (
	VaultProfileObsidian = "obsidian"
	VaultProfileLogseq   = "logseq"
	VaultProfileFoam     = "foam"
	VaultProfileGeneric  = "generic"
)

// vaultProfileSignalFiles maps a PKM profile to the canonical file
// whose modification time signals that the tool is actively used
// against this vault (🎯T64.5). Auto-detect stats these — recency of
// mtime, not mere presence, decides the profile, because a stale
// `.obsidian/` can linger for months after one exploratory open while
// a multi-tool user's real editor keeps touching its own config.
//
// generic has no signal file: it is the fallback when none of these
// exist.
var vaultProfileSignalFiles = map[string]string{
	VaultProfileObsidian: filepath.Join(".obsidian", "workspace.json"),
	VaultProfileLogseq:   filepath.Join("logseq", "config", "config.edn"),
	VaultProfileFoam:     filepath.Join(".foam", "settings.json"),
}

// vaultProfileTieBreak is the deterministic preference order applied
// when two signal files' mtimes are within vaultProfileTieWindow of
// each other: obsidian (most common) → logseq → foam. (🎯T64.5)
var vaultProfileTieBreak = []string{
	VaultProfileObsidian, VaultProfileLogseq, VaultProfileFoam,
}

// vaultProfileTieWindow is the mtime proximity within which two signal
// files are considered "simultaneously touched" and the deterministic
// tie-break order applies rather than raw most-recent-wins. (🎯T64.5)
const vaultProfileTieWindow = time.Hour

// vaultBridgeCollections is the closed set of entity collection names a
// bridge may target (🎯T64.6). A vault_bridges entry keyed outside this
// set is a typo or a future/unknown collection and is skipped fail-soft.
var vaultBridgeCollections = []string{
	"themes", "patterns", "cross-repo", "lessons", "decisions", "memories",
}

// DefaultVaultBridgesMaxLinks caps a bridge block's link count when the
// user has not set vault_bridges_max_links. (🎯T64.6)
const DefaultVaultBridgesMaxLinks = 50

// IsVaultBridgeCollection reports whether name is a recognised bridge
// target collection. (🎯T64.6)
func IsVaultBridgeCollection(name string) bool {
	for _, c := range vaultBridgeCollections {
		if c == name {
			return true
		}
	}
	return false
}

// ResolvedVaultBridgesMaxLinks returns the effective per-bridge link cap:
// the configured value when positive, else DefaultVaultBridgesMaxLinks.
// (🎯T64.6)
func (c Config) ResolvedVaultBridgesMaxLinks() int {
	if c.VaultBridgesMaxLinks > 0 {
		return c.VaultBridgesMaxLinks
	}
	return DefaultVaultBridgesMaxLinks
}

// defaultVaultLayoutSoakWarnAfter is the soak window before the
// "both"-layout warning fires. 30 days, hours-based per the design's
// state-machine spec.
const defaultVaultLayoutSoakWarnAfter = 720 * time.Hour

// defaultVaultIgnoreFile is the conventional name of the gitignore-
// syntax exclude file at the vault root.
const defaultVaultIgnoreFile = ".mnemoignore"

// v1VaultMarkerDirs are the root-level subdirectories the v1 vault
// layout writes to. The presence of any of these without a sibling
// `_mnemo/` indicates a pre-Slice 1 vault that should default to
// "full" indexing scope for continuity.
var v1VaultMarkerDirs = []string{
	"sessions", "decisions", "memories", "skills", "configs",
	"plans", "targets", "ci", "prs", "repos",
}

// HasV1Leftovers reports whether the vault at resolvedVaultPath has
// any v1 root-level marker directories (sessions/, decisions/, ...).
// Returns false on empty path or any stat error. Used by the
// "run gc_legacy" recommendation in mnemo_vault_status — a vault
// running under vault_layout="v2" with v1 dirs still present is the
// canonical "ready to clean up" state. (🎯T64.2)
func HasV1Leftovers(resolvedVaultPath string) bool {
	if resolvedVaultPath == "" {
		return false
	}
	for _, d := range v1VaultMarkerDirs {
		if fi, err := os.Stat(filepath.Join(resolvedVaultPath, d)); err == nil && fi.IsDir() {
			return true
		}
	}
	return false
}

// ResolvedVaultIndexingScope returns the effective indexing scope for
// the vault at resolvedVaultPath. When VaultIndexingScope is set, it
// wins. Otherwise the default is computed by inspecting the vault:
//
//   - <vault>/_mnemo/ exists                       → "_mnemo_only"
//   - any v1 marker dir exists (sessions/, ...)    → "full"  (continuity)
//   - otherwise (empty or missing directory)       → "_mnemo_only"
//
// An empty resolvedVaultPath returns "_mnemo_only" — the call site is
// responsible for not invoking the walker when vault is disabled.
func (c Config) ResolvedVaultIndexingScope(resolvedVaultPath string) string {
	switch c.VaultIndexingScope {
	case VaultIndexingScopeMnemoOnly, VaultIndexingScopeFull, VaultIndexingScopeIncludes:
		return c.VaultIndexingScope
	}
	if resolvedVaultPath == "" {
		return VaultIndexingScopeMnemoOnly
	}
	if fi, err := os.Stat(filepath.Join(resolvedVaultPath, "_mnemo")); err == nil && fi.IsDir() {
		return VaultIndexingScopeMnemoOnly
	}
	for _, d := range v1VaultMarkerDirs {
		if fi, err := os.Stat(filepath.Join(resolvedVaultPath, d)); err == nil && fi.IsDir() {
			return VaultIndexingScopeFull
		}
	}
	return VaultIndexingScopeMnemoOnly
}

// ResolvedVaultLayout returns the effective vault layout for the vault
// at resolvedVaultPath. When VaultLayout is set to a recognised value,
// it wins. Otherwise the default is computed by inspecting the vault:
//
//   - <vault>/_mnemo/ exists                       → "v2"  (already on the wing)
//   - any v1 marker dir exists (sessions/, ...)    → "both" (migrate from v1)
//   - otherwise (empty or missing directory)       → "v2"
//
// An empty resolvedVaultPath returns "v2" — the call site is responsible
// for not invoking the writer when vault is disabled.
func (c Config) ResolvedVaultLayout(resolvedVaultPath string) string {
	switch c.VaultLayout {
	case VaultLayoutV1, VaultLayoutBoth, VaultLayoutV2:
		return c.VaultLayout
	}
	if resolvedVaultPath == "" {
		return VaultLayoutV2
	}
	if fi, err := os.Stat(filepath.Join(resolvedVaultPath, "_mnemo")); err == nil && fi.IsDir() {
		return VaultLayoutV2
	}
	for _, d := range v1VaultMarkerDirs {
		if fi, err := os.Stat(filepath.Join(resolvedVaultPath, d)); err == nil && fi.IsDir() {
			return VaultLayoutBoth
		}
	}
	return VaultLayoutV2
}

// VaultProfileDetection is the outcome of profile resolution, carrying
// enough provenance for mnemo_vault_status to explain *why* a profile
// was chosen (🎯T64.5).
type VaultProfileDetection struct {
	// Profile is the resolved profile ("obsidian" | "logseq" | "foam"
	// | "generic").
	Profile string
	// Source is how Profile was decided: "config" (user override),
	// "auto" (a signal file was found), or "default" (no signal →
	// generic).
	Source string
	// SignalFile is the vault-relative signal path that won auto-detect;
	// empty for config/default sources.
	SignalFile string
	// SignalMtime is the modification time of SignalFile; zero when
	// SignalFile is empty.
	SignalMtime time.Time
	// Alternatives lists the other profiles whose signal files also
	// exist (sorted by descending mtime), so the user can spot a
	// mis-detection. Empty for config/default sources.
	Alternatives []string
}

// DetectVaultProfile resolves the effective PKM profile for the vault at
// resolvedVaultPath and returns the full provenance (🎯T64.5).
//
// A user-set VaultProfile always wins (Source "config"). Otherwise the
// signal files are stat'd and the rule from docs/design/vault-library-wing.md
// applies:
//
//  1. drop signal files that do not exist;
//  2. exactly one present → that profile;
//  3. multiple present → most-recent mtime wins; ties within
//     vaultProfileTieWindow break by vaultProfileTieBreak order;
//  4. none present → "generic".
//
// An empty resolvedVaultPath yields generic (the caller is responsible
// for not exporting when the vault is disabled).
func (c Config) DetectVaultProfile(resolvedVaultPath string) VaultProfileDetection {
	if p := c.VaultProfile; p != "" {
		return VaultProfileDetection{Profile: p, Source: "config"}
	}
	if resolvedVaultPath == "" {
		return VaultProfileDetection{Profile: VaultProfileGeneric, Source: "default"}
	}

	type sig struct {
		profile string
		rel     string
		mtime   time.Time
	}
	var found []sig
	for profile, rel := range vaultProfileSignalFiles {
		fi, err := os.Stat(filepath.Join(resolvedVaultPath, rel))
		if err != nil || fi.IsDir() {
			continue
		}
		found = append(found, sig{profile: profile, rel: rel, mtime: fi.ModTime()})
	}
	if len(found) == 0 {
		return VaultProfileDetection{Profile: VaultProfileGeneric, Source: "default"}
	}

	// Sort most-recent first; within the tie window, order by the
	// deterministic tie-break preference so the result is stable across
	// runs and filesystems regardless of map iteration order.
	sort.SliceStable(found, func(i, j int) bool {
		di := found[i].mtime.Sub(found[j].mtime)
		if di > vaultProfileTieWindow {
			return true
		}
		if di < -vaultProfileTieWindow {
			return false
		}
		return tieBreakRank(found[i].profile) < tieBreakRank(found[j].profile)
	})

	winner := found[0]
	alts := make([]string, 0, len(found)-1)
	for _, s := range found[1:] {
		alts = append(alts, s.profile)
	}
	return VaultProfileDetection{
		Profile:      winner.profile,
		Source:       "auto",
		SignalFile:   winner.rel,
		SignalMtime:  winner.mtime,
		Alternatives: alts,
	}
}

// tieBreakRank returns the index of profile in vaultProfileTieBreak, or
// a large sentinel for anything unlisted so it sorts last. (🎯T64.5)
func tieBreakRank(profile string) int {
	for i, p := range vaultProfileTieBreak {
		if p == profile {
			return i
		}
	}
	return len(vaultProfileTieBreak)
}

// ResolvedVaultProfile returns just the effective profile string for the
// vault at resolvedVaultPath. Convenience wrapper over DetectVaultProfile
// for call sites that do not need the detection provenance. (🎯T64.5)
func (c Config) ResolvedVaultProfile(resolvedVaultPath string) string {
	return c.DetectVaultProfile(resolvedVaultPath).Profile
}

// ResolvedVaultLayoutSoakWarnAfter returns the configured soak duration
// for the "both" → "opt into v2" recommendation, or 720h when unset.
// An unparseable or non-positive value also falls back to the default
// so a corrupted config never silently disables the warning.
func (c Config) ResolvedVaultLayoutSoakWarnAfter() time.Duration {
	if c.VaultLayoutSoakWarnAfter == "" {
		return defaultVaultLayoutSoakWarnAfter
	}
	d, err := time.ParseDuration(c.VaultLayoutSoakWarnAfter)
	if err != nil || d <= 0 {
		return defaultVaultLayoutSoakWarnAfter
	}
	return d
}

// ResolvedVaultIndexingIgnoreFile returns the configured ignore-file
// basename, or ".mnemoignore" when unset.
func (c Config) ResolvedVaultIndexingIgnoreFile() string {
	if c.VaultIndexingIgnoreFile != "" {
		return c.VaultIndexingIgnoreFile
	}
	return defaultVaultIgnoreFile
}

// DefaultThreadsRoot returns the default Threads root: ~/think/threads.
func DefaultThreadsRoot() string {
	home, err := EffectiveHome()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "think", "threads")
}

// ResolvedThreadsRoot returns ThreadsRoot with ~ expanded, or
// DefaultThreadsRoot (~/think/threads) when unset.
func (c Config) ResolvedThreadsRoot() string {
	p := c.ThreadsRoot
	if p == "" {
		return DefaultThreadsRoot()
	}
	home, _ := EffectiveHome()
	if home != "" {
		switch {
		case p == "~":
			return home
		case strings.HasPrefix(p, "~/"):
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// ResolvedSynthesisRoots returns SynthesisRoots with ~ expanded to the
// user's home directory. Unset entries return an empty slice (the
// indexer skips synthesis ingest entirely when no roots are configured;
// there is no default, unlike WorkspaceRoots).
func (c Config) ResolvedSynthesisRoots() []string {
	if len(c.SynthesisRoots) == 0 {
		return nil
	}
	home, _ := EffectiveHome()
	out := make([]string, 0, len(c.SynthesisRoots))
	for _, r := range c.SynthesisRoots {
		if r == "" {
			continue
		}
		if home != "" {
			switch {
			case r == "~":
				r = home
			case strings.HasPrefix(r, "~/"):
				r = filepath.Join(home, r[2:])
			}
		}
		out = append(out, r)
	}
	return out
}

// SummariserConfig selects the claudia Task backend for mnemo-spawned
// summarisation (compactor, CLAUDE.md reviewer, streaming segmenter).
//
// Example (~/.mnemo/config.json):
//
//	"summariser": {
//	  "provider": "grok",
//	  "model": "grok-4"
//	}
//
// provider: "grok" | "claude" | "auto" | omit
//
//	omit/auto → at process start, pick Grok if the binary is available,
//	else Claude (see ResolveSummariserProvider).
//
// model: empty → provider default (grok-4 / sonnet)
type SummariserConfig struct {
	// Disabled turns off every summariser-backed worker: the /clear-span
	// compactor and the CLAUDE.md reviewer (🎯T185). Nothing else is
	// affected — ingest, search, and the rest of the daemon run
	// unchanged, which is the point: search has been the useful surface
	// and summarisation has not yet earned its cost.
	//
	// Phrased as Disabled rather than Enabled so the zero value (section
	// absent) keeps the historical behaviour of summarising, and turning
	// it off is an explicit act recorded in the file.
	Disabled bool `json:"disabled,omitempty"`
	// Provider is "grok", "claude", "auto", or empty (auto).
	Provider string `json:"provider,omitempty"`
	// Model is the provider model id. Empty uses the provider default.
	Model string `json:"model,omitempty"`
}

// StreamingSegmentationConfig gates and tunes the live topic-span
// watcher (🎯T132). A zero value — the section omitted entirely — means
// no watcher runs and no agent is ever spawned.
type StreamingSegmentationConfig struct {
	// Enabled must be set explicitly. With it false, LiveSessions is
	// never polled and no summariser process exists.
	Enabled bool `json:"enabled"`
	// Model overrides the summariser model for this stream only. Empty
	// inherits Config.Summariser (provider default / summariser.model).
	Model string `json:"model,omitempty"`
	// DripSize is how many substantive messages accumulate before the
	// summariser is asked. Smaller means fresher spans and more calls.
	DripSize int `json:"drip_size,omitempty"`
	// MaxConcurrent bounds how many live sessions are watched at once.
	// Zero uses the default.
	MaxConcurrent int `json:"max_concurrent,omitempty"`
}
