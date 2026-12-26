// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/marcelocantos/mnemo/internal/backup"
	"github.com/marcelocantos/mnemo/internal/boot"
	"github.com/marcelocantos/mnemo/internal/compact"
	"github.com/marcelocantos/mnemo/internal/diag"
	"github.com/marcelocantos/mnemo/internal/service"
	"github.com/marcelocantos/mnemo/internal/store"
	"github.com/marcelocantos/mnemo/internal/throttle"
	"github.com/marcelocantos/mnemo/internal/upgrade"
)

// BuildDiagRegistry assembles the daemon's self-diagnostics check
// registry (🎯T83), capturing the config, the summariser workdir, and an
// accessor for the default user's store + compaction watcher. daemonStart
// anchors the "backfill ran since startup" check. The returned registry is
// wired into the /health endpoint (via SetDiagRunner), the mnemo_ops op=doctor
// tool, and the diag scheduler.
//
// Optional upgrade detector and background lease (🎯T97.2 / 🎯T97.4) are
// read from the Registry when set via SetUpgradeDetector / SetLease.
func (r *Registry) BuildDiagRegistry(defaultUser string, daemonStart time.Time) *diag.Registry {
	reg := diag.NewRegistry()
	workDir := r.summariserWorkDir
	summariserOff := r.cfg.Summariser.Disabled
	cfg := r.cfg

	// state returns the default user's store + watcher, or nils when that
	// user's workers have not been created yet.
	state := func() (*store.Store, *compact.Watcher) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if e, ok := r.stores[defaultUser]; ok {
			return e.store, e.compactWatcher
		}
		return nil, nil
	}

	reg.Register(
		// Process boot phase: listen-first + deferred schema upgrade
		// (🎯T114 / 🎯T114.1). PhaseReady means tools can run; Upgrade
		// overlay means backup/apply still running concurrently.
		diag.Check{Name: "startup.ready", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			st := boot.Get()
			switch st.Phase {
			case boot.PhaseReady:
				if st.Upgrade != "" {
					return diag.Warning(
						"default-user store serving; schema upgrade in progress: "+st.Upgrade,
						"tools and /health stay up — pre-migration VACUUM INTO + compression run concurrently with the live SQLite pools; wait for apply to finish for new-schema features")
				}
				return diag.Healthy("default-user store ready")
			case boot.PhaseFailed:
				return diag.Failure(
					"startup failed: "+st.Detail,
					"check the daemon log; fix the underlying open/migration error and restart mnemo")
			case boot.PhasePreMigrationBackup:
				return diag.Warning(
					boot.Summary(),
					"pre-migration backup (VACUUM INTO + compression) can take several minutes on multi-GB DBs; HTTP stays up — wait, or check the daemon log")
			case boot.PhaseApplyingSchema:
				return diag.Warning(
					boot.Summary(),
					"schema migration in progress; wait for apply + ANALYZE to finish")
			default:
				return diag.Warning(
					boot.Summary(),
					"daemon is still bringing up the default-user store; /health stays available")
			}
		}},

		// Budget projection (🎯T135). Full tier: it runs several usage
		// aggregations, and a budget does not change on a three-minute
		// timescale.
		//
		// Deliberately warn-not-fail even when the cap is already
		// breached. A fail transition fires an OS notification, and mnemo
		// cannot stop the spend that caused this — notifying about an
		// unstoppable condition on every pass is how an alert becomes
		// something to dismiss reflexively.
		diag.Check{Name: "budget.projection", Tier: diag.Full, Run: func(context.Context) diag.CheckResult {
			st, _ := state()
			if st == nil {
				return diag.Healthy("no default-user store yet")
			}
			bcfg := cfg.Budget
			if bcfg.MonthlyCapUSD <= 0 {
				return diag.Healthy("no budget cap configured; spend is reported but not watched")
			}
			b, err := st.BudgetStatusNow(bcfg, time.Now())
			if err != nil {
				return diag.Warning("budget status failed: "+err.Error(),
					"check mnemo_budget for the underlying query error")
			}
			if !b.Priced {
				// The one case that must not read as healthy spending:
				// $0.00 here means nothing could be priced, not that
				// nothing was spent.
				return diag.Warning(b.Headline,
					`set {"pricing": {"enabled": true}} in ~/.mnemo/config.json so mnemo can fetch the model rate card`)
			}
			switch b.Severity {
			case "over", "warn":
				// State the governed fraction. mnemo can throttle only the
				// agents it invokes itself (🎯T136); a rising total
				// alongside an active throttle reads as a broken throttle
				// unless the report separates governed from observed.
				return diag.Warning(
					fmt.Sprintf("%s Of that, $%.2f (%.0f%%) is mnemo's own background agents.",
						b.Headline, b.GovernedUSD, b.GovernedPct),
					"run mnemo_budget for the sessions driving it, each with its repo, "+
						"working directory and live pid where it is still running. Only "+
						"mnemo's own agents can be throttled automatically; Claude Code "+
						"sessions and their sub-agents are observed but not gateable")
			default:
				return diag.Healthy(b.Headline)
			}
		}},

		// Throttle state (🎯T136). Steady severity is warn (intentional
		// control, not "daemon dying"). Interruptive loudness on engage/
		// lift is PushAlert from EvaluateThrottle (🎯T140) — not Observe —
		// so the default Fail notify threshold does not silence transitions
		// and does not drag budget.projection into banners.
		diag.Check{Name: "budget.throttle", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			detail, remediation := r.governor.Describe()
			if r.governor.State().Level == throttle.Full {
				return diag.Healthy(detail)
			}
			return diag.Warning(detail, remediation)
		}},

		diag.Check{Name: "schema.upgrade", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			st := boot.Get()
			if st.Upgrade == "" {
				return diag.Healthy("no schema upgrade in progress")
			}
			return diag.Warning(
				st.Upgrade,
				"store is serving on the current schema; backup then apply run in the background (SQLite concurrent VACUUM INTO)")
		}},

		diag.Check{Name: "compactor.workdir", Tier: diag.Full, Run: func(context.Context) diag.CheckResult {
			if workDir == "" {
				return diag.Failure(
					"no usable summariser working directory — compaction and CLAUDE.md review are disabled",
					"ensure the OS temp dir is writable, then: "+service.Current().RestartCommand())
			}
			fi, err := os.Stat(workDir)
			if err != nil || !fi.IsDir() {
				return diag.Failure(
					fmt.Sprintf("summariser workdir %q is missing", workDir),
					service.Current().RestartCommand())
			}
			probe := filepath.Join(workDir, ".diagprobe")
			if werr := os.WriteFile(probe, []byte("x"), 0o600); werr != nil {
				return diag.Failure(
					fmt.Sprintf("summariser workdir %q is not writable", workDir),
					"fix permissions on the OS temp dir, then restart the daemon")
			}
			_ = os.Remove(probe)
			return diag.Healthy("summariser workdir present and writable: " + workDir)
		}},

		diag.Check{Name: "claude.path", Tier: diag.Full, Run: func(context.Context) diag.CheckResult {
			p, err := exec.LookPath("claude")
			if err != nil {
				return diag.Failure(
					"the `claude` binary is not on the daemon's PATH — compaction and review cannot run",
					"install Claude Code and put claude on PATH; for brew-services include the install dir (e.g. ~/.claude/local or /opt/homebrew/bin) in the service PATH")
			}
			return diag.Healthy("claude found at " + p)
		}},

		diag.Check{Name: "ingest.roots", Tier: diag.Full, Run: func(context.Context) diag.CheckResult {
			var missingReq, missingOpt []string
			if home, err := os.UserHomeDir(); err == nil {
				proj := filepath.Join(home, ".claude", "projects")
				if _, err := os.Stat(proj); err != nil {
					missingReq = append(missingReq, proj)
				}
			}
			optional := append([]string{}, cfg.ResolvedWorkspaceRoots()...)
			optional = append(optional, cfg.ResolvedSynthesisRoots()...)
			optional = append(optional, cfg.ClaudeHomes...)
			optional = append(optional, cfg.ExtraProjectDirs...)
			for _, d := range optional {
				if d == "" {
					continue
				}
				if _, err := os.Stat(expandTilde(d)); err != nil {
					missingOpt = append(missingOpt, d)
				}
			}
			if len(missingReq) > 0 {
				return diag.Failure(
					"transcript source missing: "+strings.Join(missingReq, ", "),
					"ensure ~/.claude/projects exists and is readable")
			}
			if len(missingOpt) > 0 {
				return diag.Warning(
					"configured roots not found: "+strings.Join(missingOpt, ", "),
					"remove stale roots from ~/.mnemo/config.json, or mount them")
			}
			return diag.Healthy("all configured roots resolve")
		}},

		// 🎯T142: FD-bounded tree watching — backend, open FDs, cap hit.
		diag.Check{Name: "watch.fds", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			s, _ := state()
			if s == nil {
				return storeNotReadyResult("watch.fds")
			}
			tel := s.WatchTelemetrySnapshot()
			if r, starting := watcherStarting(tel, boot.Get(), time.Now()); starting {
				return r
			}
			sev, detail, rem := store.EvaluateWatchHealth(tel)
			switch sev {
			case "fail":
				return diag.Failure(detail, rem)
			case "warn":
				return diag.Warning(detail, rem)
			default:
				return diag.Healthy(detail)
			}
		}},

		// 🎯T145: stream reconciler overdue / hung pass visibility.
		// Startup capability graph (🎯T154). startup.ready reports the
		// coarse boot phase; this reports the declared capabilities, so a
		// phase that failed or never resolved is visible here rather than
		// only as a downstream symptom (a silently skipped backfill, an
		// empty query result, a hung test).
		diag.Check{Name: "startup.capabilities", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			st, _ := state()
			if st == nil {
				return storeNotReadyResult("startup.capabilities")
			}
			var pending, unavailable []string
			for _, c := range st.StartupReport() {
				switch c.State {
				case "pending":
					pending = append(pending, c.Name)
				case "unavailable":
					unavailable = append(unavailable, c.Name+" ("+c.Reason+")")
				}
			}
			switch {
			case schemaCurrentDown(st.StartupReport()):
				// schema.current unavailable is a failed migration, and
				// drift is the failure a restart cannot retry. That is a
				// fault, not a warning: a wedged store was reporting
				// 18 ok / 1 warn / 0 fail.
				reason := schemaCurrentReason(st.StartupReport())
				return diag.Failure(
					"startup capabilities unavailable: "+strings.Join(unavailable, "; "),
					schemaCurrentRemediation(reason))
			case len(unavailable) > 0:
				return diag.Warning(
					"startup capabilities unavailable: "+strings.Join(unavailable, "; "),
					"the store is serving degraded: work requiring these is skipped with a logged reason rather than erroring. A failed schema upgrade is the usual cause — check the daemon log and restart to retry")
			case len(pending) > 0:
				return diag.Warning(
					"startup capabilities still resolving: "+strings.Join(pending, ", "),
					"normal during an upgrade boot (pre-migration backup, then the entries materialisation pass); if it persists past those, check the daemon log for a stuck phase")
			}
			return diag.Healthy("all startup capabilities available")
		}},
		diag.Check{Name: "streams.overdue", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			s, _ := state()
			if s == nil {
				return storeNotReadyResult("streams.overdue")
			}
			reports := s.StreamHealthReports(s.StreamReconcilers(), time.Now())
			var overdue []string
			for _, r := range reports {
				if r.Overdue {
					overdue = append(overdue, r.Name+": "+r.OverdueDetail)
				}
			}
			if len(overdue) == 0 {
				return diag.Healthy("all registered streams completed within " +
					"3× their interval (or daemon uptime is still within budget)")
			}
			return diag.Warning(
				"overdue stream pass(es): "+strings.Join(overdue, "; "),
				"inspect logs for reconcile failed / pass timeout; a hung stream no longer blocks others but needs attention")
		}},

		diag.Check{Name: "compactor.breaker", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			_, w := state()
			if w == nil {
				if summariserOff {
					// Deliberate, so healthy — but say WHY, or a reader
					// hunting a silent compactor finds "not started yet"
					// and goes looking for a fault (🎯T185).
					return diag.Healthy("compaction disabled by config (summariser.disabled)")
				}
				if workDir == "" {
					return diag.Warning("compactor disabled (no summariser workdir)", "see compactor.workdir")
				}
				return diag.Healthy("compactor not started yet")
			}
			snap := w.BreakerSnapshot()
			if snap.Open {
				return diag.Failure(
					fmt.Sprintf("compaction circuit-breaker tripped after repeated systemic failures: %s", snap.LastError),
					"every compaction is failing for the same reason — check compactor.workdir and claude.path; the watcher retries after a cooldown")
			}
			// A closed breaker only rules out the systemic case: every
			// tick failing for one reason. A steady drizzle of failures
			// against a working compactor never trips it, so judge the
			// lifetime ratio too (🎯T167) — otherwise a watcher failing
			// four ticks in five reports as healthy.
			if res, unhealthy := compactionFailureRatioResult(w.Health()); unhealthy {
				return res
			}
			return diag.Healthy("compaction watcher healthy")
		}},

		diag.Check{Name: "ingest.backfill", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			s, _ := state()
			if s == nil {
				return storeNotReadyResult("ingest.backfill")
			}
			if time.Since(daemonStart) < 10*time.Minute {
				return diag.Healthy("startup backfill in progress")
			}
			rows, err := s.Query("SELECT MAX(last_backfill) AS m FROM ingest_status")
			if err != nil || len(rows) == 0 {
				return diag.Healthy("no ingest_status rows yet")
			}
			m, _ := rows[0]["m"].(string)
			if m == "" {
				return diag.Warning("no backfill has completed", "check the daemon log for ingest errors")
			}
			if ts, perr := time.Parse(time.RFC3339, m); perr == nil && ts.Before(daemonStart) {
				return diag.Failure(
					"the indexer has not completed a backfill since the daemon started — ingestion may be stalled",
					"check the daemon log; a common cause is the compactor hammering (see compactor.breaker)")
			}
			return diag.Healthy("indexer has backfilled since startup")
		}},

		diag.Check{Name: "db.readable", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			s, _ := state()
			if s == nil {
				return storeNotReadyResult("db.readable")
			}
			if _, err := s.Query("SELECT 1 AS ok"); err != nil {
				return diag.Failure(
					"the database is not responding to queries: "+err.Error(),
					"check ~/.mnemo/mnemo.db permissions and free disk space, then restart the daemon")
			}
			return diag.Healthy("database responsive")
		}},

		diag.Check{Name: "db.wal", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			s, _ := state()
			if s == nil {
				return storeNotReadyResult("db.wal")
			}
			fi, err := os.Stat(s.DBPath() + "-wal")
			if err != nil {
				return diag.Healthy("no WAL backlog")
			}
			// Size alone cannot tell a fault from a high-water mark:
			// SQLite reuses the -wal from offset zero rather than
			// shrinking it, so a big file usually means "was busy once",
			// not "writes are not landing". Report it, but only call it a
			// problem when it is still GROWING between checks — that is
			// the shape of a reader pinning the WAL or a wedged writer.
			const warnAt = 256 << 20 // 256 MiB
			size := fi.Size()
			grew := s.NoteWALSize(size)
			if size > warnAt && grew {
				// Escalate ONLY on demonstrated inability to checkpoint
				// (🎯T172). Size and growth cannot carry a fail on their
				// own: a healthy backfill grows the WAL to gigabytes and
				// resolves itself, and alerting on that shape would be a
				// false positive on the most common heavy workload there
				// is. What a pinned reader actually prevents is frames
				// being copied out, so that is what we measure.
				if detail, stuck := walStuckDetail(s, size, time.Now()); stuck {
					return diag.Failure(detail,
						"a reader has held the WAL open for longer than any of the daemon's own "+
							"jobs run, so a transaction has most likely leaked. Restart the daemon "+
							"("+service.Current().RestartCommand()+"); the WAL "+
							"is checkpointed on a clean shutdown and no data is lost")
				}
				return diag.Warning(
					fmt.Sprintf("WAL is %d MiB and still growing — a long-running reader is "+
						"blocking checkpoints, or a writer is stuck", size>>20),
					"long readers (backup VACUUM INTO, image backfill) pin the WAL until they "+
						"finish; if it keeps climbing with none running, restart the daemon — "+
						"a wedged worker also shows up as compactor.breaker")
			}
			if size > warnAt {
				return diag.Healthy(fmt.Sprintf(
					"WAL is %d MiB but stable (space is reused, not leaked); "+
						"maintenance truncates it when writes go quiet", size>>20))
			}
			return diag.Healthy("WAL size healthy")
		}},

		// 🎯T158: the backup directory's cost, not its snapshot count.
		// Retention manages only files it recognises, so a directory can
		// be simultaneously "correctly retaining N backups" and hundreds
		// of gigabytes over budget — which is exactly what happened: 187
		// GB of stranded VACUUM temps sat beside five properly-rotated
		// snapshots, invisible to retention and to a plain ls (the names
		// start with a dot). Comparing bytes on disk against what
		// retention accounts for is the check that would have caught it.
		diag.Check{Name: "backup.disk", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			s, _ := state()
			if s == nil {
				return diag.Healthy("no default-user store yet")
			}
			dir := s.BackupDir()
			// A destination that is away has nothing to measure, and the
			// reason belongs to one check, not two: backup.recent says so.
			if err := backup.Away(dir, backup.DefaultDir(s.DBPath())); err != nil {
				return diag.Healthy(fmt.Sprintf("not measured: %v (see backup.recent)", err))
			}
			u, err := backup.Usage(dir)
			if err != nil {
				return diag.Warning(
					fmt.Sprintf("cannot measure backup directory %s: %v", dir, err),
					"check the path exists and is readable by the daemon")
			}
			if u.RetainedCount == 0 && u.OtherCount == 0 {
				return diag.Healthy("backup directory is empty")
			}
			// Retention itself failing looks different from orphans:
			// the files are well-formed backups, just too many of them.
			// One extra is normal — a snapshot in flight, or one taken
			// between prunes — so only flag a real overshoot.
			// Each pool is judged against its own limit: manual
			// snapshots have a pool of their own (keep_manual).
			r := store.BackupConfig{}.Retention()
			if cfg, err := store.LoadConfig(); err == nil {
				r = cfg.Backup.Retention()
			}
			scheduled := u.RetainedCount - u.ManualCount
			if scheduled > r.Keep+1 || u.ManualCount > r.KeepManual+1 {
				return diag.Warning(
					fmt.Sprintf("backup directory holds %d snapshots (%.1f GiB: %d daily/pre-migration, "+
						"%d manual) with retention set to keep=%d, keep_manual=%d",
						u.RetainedCount, float64(u.RetainedBytes)/(1<<30), scheduled, u.ManualCount,
						r.Keep, r.KeepManual),
					"every snapshot path prunes on completion and the worker prunes again each "+
						"cycle, so a persistent overshoot means retention is failing — check the "+
						"daemon log for 'retention failed', and file permissions on the directory")
			}
			// Unaccounted bytes are the real signal. A small margin is
			// normal (a backup in flight owns a temp the size of the
			// database), so only flag material waste.
			const slackBytes = 1 << 30 // 1 GiB
			if u.OtherCount > 0 && u.OtherBytes > slackBytes {
				return diag.Warning(
					fmt.Sprintf("backup directory holds %.1f GiB in %d file(s) that retention "+
						"does not manage, beside %d backup(s) totalling %.1f GiB",
						float64(u.OtherBytes)/(1<<30), u.OtherCount,
						u.RetainedCount, float64(u.RetainedBytes)/(1<<30)),
					"usually stranded VACUUM INTO temps from a killed backup (.backup-*.db, "+
						"dot-prefixed so ls hides them); the worker sweeps its own scratch "+
						"older than 6h at startup and each cycle — if they persist, inspect "+
						"the directory by hand")
			}
			detail := fmt.Sprintf("%s, %.1f GiB on disk", u.String(), float64(u.TotalBytes)/(1<<30))
			if sd := s.BackupStagingDir(); sd != "" {
				if su, err := backup.Usage(sd); err == nil && su.RetainedCount > 0 {
					detail += fmt.Sprintf("; staging holds %d snapshot(s), %.1f GiB, waiting to "+
						"be replicated", su.RetainedCount, float64(su.RetainedBytes)/(1<<30))
				}
			}
			return diag.Healthy(detail)
		}},

		// Whether a usable backup exists, not what the directory costs
		// (backup.disk). On 19 Oct 2026 the nightly run failed on a full
		// disk, a cleanup then deleted the only snapshot, and backup.disk
		// went on saying "backup directory is empty" as Healthy. Freshness
		// is last_success in .last-attempt.json (any tag: daily, manual
		// backup_now, pre-migration), not a snapshot file in the directory:
		// nightly snapshots may be offloaded, so a missing file is not a
		// missing backup. Missing or stale success time still warns; a
		// failed or skipped latest attempt still warns. last_daily_success
		// stays daily-only for the worker's once-per-window rule.
		diag.Check{Name: "backup.recent", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			s, _ := state()
			if s == nil {
				return diag.Healthy("no default-user store yet")
			}
			if cfg, err := store.LoadConfig(); err == nil && !cfg.Backup.IsEnabled() {
				return diag.Healthy("backups disabled by config")
			}
			return backupRecentStaged(s.BackupDir(), backup.DefaultDir(s.DBPath()),
				s.BackupStagingDir(), time.Now())
		}},

		diag.Check{Name: "files.snapshots", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			r.mu.Lock()
			e := r.stores[defaultUser]
			r.mu.Unlock()
			if e == nil {
				return diag.Healthy("no default-user store yet")
			}
			w, err := e.fileSnapshots()
			return fileSnapshotsHealth(w, err, e.homeDir)
		}},

		diag.Check{Name: "images.describer", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			disabled, err := store.ImageDescriptionDisabled()
			if err != nil {
				return diag.Warning("image description configuration unavailable: "+err.Error(), "repair ~/.mnemo/config.json; no new descriptions run while it is unreadable")
			}
			if disabled {
				return diag.Healthy("image description disabled by config")
			}
			if _, err := exec.LookPath("claude"); err != nil {
				return diag.Warning("claude CLI not found on PATH", "install Claude or set image_description.disabled=true")
			}
			return diag.Healthy("image description enabled")
		}},

		// 🎯T121: whether the image embedder ran or was skipped, and why,
		// without reading the daemon log. Never fails — an absent embedder
		// is a normal deployment, not a fault.
		diag.Check{Name: "images.embedder", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			s, _ := state()
			if s == nil {
				return diag.Healthy("store not started yet")
			}
			es := s.EmbedderStatus()
			if !es.Enabled {
				return diag.Healthy(fmt.Sprintf(
					"image embeddings skipped (%s): %s", es.Reason, es.Detail))
			}
			detail := fmt.Sprintf("%s; %d embedded, %d failed, %d pending",
				es.Detail, es.Embedded, es.Failed, es.Pending)
			if es.Failed > 0 {
				return diag.Warning(detail+"; last error: "+es.LastError,
					"failed images are not retried past their attempt budget; a model-weight "+
						"download failure clears on its own once the network allows it, or set "+
						`{"image_embeddings":{"enabled":false}} in ~/.mnemo/config.json to stop trying`)
			}
			return diag.Healthy(detail)
		}},

		// Apple Vision subprocess + circuit breaker (🎯T118). Fast tier, in-memory
		// snapshot only — never runs OCR. Open (cooldown) and half_open (probing)
		// both warn; config disable is an explicit healthy path.
		diag.Check{Name: "images.ocr", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			st := store.OCRProcessStatus()
			switch st.Reason {
			case "apple_vision_breaker":
				if st.BreakerState == "open" || st.BreakerState == "half_open" {
					return diag.Warning(st.Detail,
						"Apple Vision OCR uses a bounded cooldown and a single half-open recovery trial; "+
							"cooldown expiry alone does not close the breaker — a successful trial does. "+
							"After repeated failures, set disable_ocr in ~/.mnemo/config.json to silence if the Vision/Metal stack stays broken")
				}
				return diag.Healthy(st.Detail)
			case "config":
				return diag.Healthy(st.Detail)
			default:
				return diag.Healthy(st.Detail)
			}
		}},

		// 🎯T162: historical-row compression must not sit unfinished
		// behind an all-green doctor. Reports phase and outstanding
		// plain bytes; VACUUM is never implied.
		// compress.backfill reports the worker's own published state and
		// does no database work. It used to call CompressionStatus to put
		// byte figures in its detail: a dozen aggregates over the three
		// largest tables, on every Fast tick, measured at ~12s on a busy
		// daemon (0.12s of work, the rest waiting on ingest). The verdict
		// never needed those figures — only whether leftover exists, which
		// the worker counts at the end of every cycle and publishes. The
		// byte breakdown is one command away for whoever wants it.
		diag.Check{Name: "compress.backfill", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			s, _ := state()
			if s == nil {
				return diag.Healthy("store not started yet")
			}
			snap := s.CompressWorkerStatus()
			detail := string(snap.Phase)
			if snap.Reason != "" {
				detail += " (" + snap.Reason + ")"
			}
			if snap.LeftoverKnown {
				detail += fmt.Sprintf("; %d leftover rows as of %s",
					snap.LeftoverRows, snap.LeftoverAt.Format("15:04"))
			}
			// Static, so it costs nothing, and it is the point people most
			// often miss: packing empties columns, it does not shrink the file.
			detail += "; space is reclaimed only by a manual VACUUM; byte figures: mnemo ops compress_status"
			switch {
			case snap.Phase == store.CompressPhaseDisabled:
				return diag.Healthy(detail)
			case snap.Phase == store.CompressPhaseThrottled:
				// Throttled is the worker refusing to run, not a finished
				// pass. Reporting it ok hid a store whose compression
				// could not start because the schema upgrade had failed.
				return diag.Warning(detail,
					"compression is paused ("+snap.Reason+"). It stays paused while the schema or a prerequisite is unavailable — see schema.current. A restart retries the migration only when the stored schema hash still matches the database")
			case snap.LeftoverKnown && snap.LeftoverRows > 0:
				return diag.Warning(detail,
					"the daemon packs leftover rows on its own; space returns to the filesystem only after a manual VACUUM")
			default:
				return diag.Healthy(detail)
			}
		}},

		// 🎯T97.2: newer release available (warn). Uses the last
		// Detector snapshot so the diag path itself does not force a
		// network call — the detector worker owns polling.
		// search.stem reports the porter migration's published snapshot.
		// It does no SQL and it does not add a mode to /health: the
		// check is informational and always OK. Progress stays visible
		// on the existing endpoint while a multi-million-row backfill
		// runs (🎯T197).
		diag.Check{Name: "search.stem", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			s, _ := state()
			if s == nil {
				return diag.Healthy("store not started yet")
			}
			return diag.Healthy(s.StemStatus().Detail())
		}},

		diag.Check{Name: "upgrade.available", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			d := r.UpgradeDetector()
			if d == nil {
				return diag.Healthy("upgrade detector not configured")
			}
			snap := d.Snapshot()
			if snap.Disabled {
				return diag.Healthy("upgrade check disabled (disable_upgrade_check)")
			}
			if snap.LastError != "" && snap.Latest == "" {
				return diag.Warning(
					"could not query latest release: "+snap.LastError,
					"ensure `gh` is installed and authenticated, or set disable_upgrade_check")
			}
			if snap.UpgradeAvail {
				return diag.Warning(
					fmt.Sprintf("upgrade available: running v%s, latest %s",
						upgrade.NormalizeTag(snap.Current), snap.Latest),
					"brew upgrade mnemo  # or enable auto_upgrade.enabled on Homebrew")
			}
			if snap.Latest == "" {
				return diag.Healthy("upgrade check has not completed yet")
			}
			return diag.Healthy(fmt.Sprintf("up to date (running v%s, latest %s)",
				upgrade.NormalizeTag(snap.Current), snap.Latest))
		}},

		// 🎯T97.4: singleton background lease ownership.
		diag.Check{Name: "background.lease", Tier: diag.Fast, Run: func(context.Context) diag.CheckResult {
			l := r.Lease()
			if l == nil {
				return diag.Healthy("background lease not configured")
			}
			st := l.Status()
			if st.HeldLocally {
				detail := fmt.Sprintf("this process holds the background lease (%s)", st.LocalHolderID)
				if st.RunningBG {
					detail += "; singleton background work running"
				}
				return diag.Healthy(detail)
			}
			if st.FilePresent && st.FileHolder != "" && !st.Expired {
				return diag.Healthy(fmt.Sprintf(
					"background lease held by %s (this process is serve-only)", st.FileHolder))
			}
			return diag.Warning(
				"no live background lease holder — ingest/compaction may be paused",
				"ensure exactly one mnemo backend is running, or check ~/.mnemo/background.lease")
		}},
	)

	// 🎯T102.3 / T102.8: plugin ready checks + signal_sources expand live.
	reg.SetDynamic(func() []diag.Check {
		var out []diag.Check
		if pm := r.PluginManager(); pm != nil {
			out = append(out, pm.DynamicChecks()...)
		}
		if se := r.SignalEvaluator(); se != nil {
			out = append(out, se.DiagChecks()...)
		}
		return out
	})
	return reg
}

// schemaCurrentDown reports whether the schema.current capability has
// resolved unavailable. Pending (an upgrade still running) is not down.
func schemaCurrentDown(report []store.CapabilityStatus) bool {
	for _, c := range report {
		if c.Name == string(store.CapSchemaCurrent) && c.State == "unavailable" {
			return true
		}
	}
	return false
}

func schemaCurrentReason(report []store.CapabilityStatus) string {
	for _, c := range report {
		if c.Name == string(store.CapSchemaCurrent) {
			return c.Reason
		}
	}
	return ""
}

// schemaCurrentRemediation distinguishes a drifted hash, which a restart
// will not retry, from a lock failure, which was rolled back and will.
func schemaCurrentRemediation(reason string) string {
	switch {
	case strings.Contains(reason, "schema drift:"):
		return "The schema hash no longer matches the database, so a restart will not retry the migration. This build repairs an interrupted additive migration (a missing index, column, or table) on startup and re-stamps the hash. If schema.current is still failed, the drift is not that kind of partial migration — the daemon log names the blocking object. Do not hand-edit the database."
	case strings.Contains(reason, "write lock"):
		return "The schema upgrade could not take the write lock. The attempt was rolled back and the schema hash still matches, so restart the daemon to retry after stopping any other mnemo process."
	default:
		return "Schema upgrade failed, so schema.current is unavailable. Read the daemon log. A restart retries the migration only when the stored schema hash still matches the database."
	}
}

// expandTilde resolves a leading ~ to the process home dir.
func expandTilde(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// storeNotReadyResult reports boot progress when a check needs the
// default-user store but ForUser has not finished yet.
func storeNotReadyResult(check string) diag.CheckResult {
	st := boot.Get()
	switch st.Phase {
	case boot.PhaseFailed:
		return diag.Failure("store unavailable: "+st.Detail, "see startup.ready")
	case boot.PhaseReady:
		// Race: boot marked ready but registry map not visible yet.
		return diag.Warning("store not visible yet", "retry /health shortly")
	case boot.PhaseStarting:
		return diag.Healthy(check + ": store not started yet")
	default:
		return diag.Warning(boot.Summary(), "see startup.ready")
	}
}

// watcherStartGrace is how long after the daemon becomes ready a watcher
// that has never started is reported as starting rather than missing.
const watcherStartGrace = time.Minute

// watcherStarting reports a watcher that has not started yet, just after
// startup, as starting rather than absent.
//
// The health pass that runs when startup finishes lands within
// milliseconds of the store opening, and the transcript watcher starts on
// its own goroutine just after that. The pass therefore saw "not running"
// on every restart and served it as a warning for three minutes, until
// the next tick — on a daemon whose watcher was up, with events flowing.
// The other worker checks already treat not-yet-started as healthy
// (compactor.breaker, images.embedder); this one did not.
//
// StartedAt separates the two cases that matter: zero means the loop has
// never begun, set means it ran and stopped. Only the first is excused,
// and only for watcherStartGrace after ready — a watcher that never
// starts still warns on the next pass after that.
func watcherStarting(tel store.WatchTelemetry, st boot.Status, now time.Time) (diag.CheckResult, bool) {
	if tel.Running || !tel.StartedAt.IsZero() {
		return diag.CheckResult{}, false
	}
	if st.Phase != boot.PhaseReady || now.Sub(st.Since) >= watcherStartGrace {
		return diag.CheckResult{}, false
	}
	return diag.Healthy("transcript tree watcher starting"), true
}

// compactionFailureRatioResult judges the compactor's lifetime
// failed/compacted ratio (🎯T167). unhealthy is false when the ratio is
// within FailureRatioHealthy or when too few compactions have run to
// judge it, in which case the returned result is meaningless and the
// caller should fall through to its own healthy answer.
//
// Split out from the compactor.breaker check body so the severity
// decision is testable from a plain HealthSnapshot, without standing up
// a watcher and driving real ticks through it.
func compactionFailureRatioResult(hs compact.HealthSnapshot) (diag.CheckResult, bool) {
	ratio, sample, ok := hs.FailureRatio()
	if !ok || ratio <= compact.FailureRatioHealthy {
		return diag.CheckResult{}, false
	}
	detail := fmt.Sprintf(
		"compaction failure ratio %.2f over %d compactions (healthy ≤ %.2f)",
		ratio, sample, compact.FailureRatioHealthy)
	remediation := "inspect mnemo_ops op=compactor for the outcome tallies and the daemon log " +
		"for the failing sessions; sessions that fail repeatedly are quarantined (🎯T77) " +
		"and stop being summarised entirely"
	if ratio > compact.FailureRatioSevere {
		return diag.Failure(detail, remediation), true
	}
	return diag.Warning(detail, remediation), true
}

// walStuckWindow is how long checkpoints must fail to advance before the
// WAL is called stuck (🎯T172). Deliberately far longer than any reader
// the daemon opens itself — wal.go names the worst at 5-11 minutes for
// the backup's VACUUM INTO — because the alert fires an OS notification
// and its whole value is that it means something.
const walStuckWindow = 45 * time.Minute

// walStuckDetail decides whether a growing WAL is stuck rather than busy.
//
// The discriminator is checkpoint PROGRESS, not size, growth, or elapsed
// time. During a healthy backfill PASSIVE checkpoints keep copying frames
// even as the file grows, so lastAdvance keeps moving and this returns
// false however large the WAL gets. Only when checkpoints have been tried
// and have copied nothing at all for the whole window is a reader
// genuinely pinning the log.
//
// Three guards keep the false-positive rate near zero:
//   - No attempts recorded → not stuck. Absence of evidence is not
//     evidence; a daemon that has not tried to checkpoint has told us
//     nothing about whether it could.
//   - The most recent checkpoint advanced (stuckSince is zero) → not
//     stuck, whatever the size or the growth.
//   - Attempts must still be arriving. A daemon that stopped trying is a
//     stalled checkpointer, not a pinned reader, and saying otherwise
//     would send the reader chasing the wrong fault.
//   - The window must have elapsed since checkpoints stopped advancing.
func walStuckDetail(s *store.Store, size int64, now time.Time) (string, bool) {
	lastAttempt, stuckSince := s.WALCheckpointProgress()
	if lastAttempt.IsZero() || stuckSince.IsZero() {
		return "", false
	}
	if now.Sub(lastAttempt) > walStuckWindow {
		return "", false
	}
	blocked := now.Sub(stuckSince)
	if blocked < walStuckWindow {
		return "", false
	}
	return fmt.Sprintf(
		"WAL is %d MiB and growing, and no checkpoint has copied a single frame in %s — "+
			"a reader is pinning the log and space cannot be reclaimed",
		size>>20, blocked.Round(time.Minute)), true
}

// backupRecent is the backup.recent check body, split out for tests.
// dir is where snapshots go; statusDir is where the record of the last
// attempt lives (the same directory unless `backup.dir` is custom).
//
// A destination that is away — an external volume, unplugged — is not
// "no backups exist" (🎯T199). While the last success is still fresh the
// store is protected and the check stays healthy, noting the absence;
// once a night has been missed it warns and names the destination.
func backupRecent(dir, statusDir string, now time.Time) diag.CheckResult {
	return backupRecentStaged(dir, statusDir, "", now)
}

// backupRecentStaged is backupRecent with staging (🎯T201): stagingDir is
// where snapshots wait while dir does not answer, "" when staging is off.
// It reports one of three states: written to the destination; staged and
// waiting for it (healthy while fresh); or staged longer than
// backup.StagedMaxAge, which warns that the newest backup is still on the
// same disk as the database.
func backupRecentStaged(dir, statusDir, stagingDir string, now time.Time) diag.CheckResult {
	a, ok, err := backup.LastAttempt(statusDir)
	if err != nil {
		return diag.Warning(fmt.Sprintf("cannot read last backup attempt in %s: %v", statusDir, err),
			"check the path exists and is readable by the daemon")
	}
	var last *backup.Attempt
	if ok {
		last = &a
	}
	// InProgress is only a stand-in when nothing has ever been recorded.
	// After a success the snapshot may already have been offloaded, so an
	// empty directory plus a running snapshot is not "no backups yet".
	if r, running := backup.InProgress(); running && last == nil {
		return diag.Warning(fmt.Sprintf("no backups yet; one is in progress (%s, started %s ago)",
			filepath.Base(r.Path), now.Sub(r.Started).Round(time.Second)),
			"wait for it to finish; `mnemo ops backup_status` shows progress")
	}
	healthy, detail, remediation := backup.Freshness(nil, last, now, backup.MaxAge)

	// Staging first: a snapshot that has waited too long is the warning
	// that matters most, whatever the latest attempt says.
	var staged string
	if stagingDir != "" {
		v, serr := backup.Staging(stagingDir)
		if serr != nil {
			return diag.Warning(fmt.Sprintf("cannot read backup staging %s: %v; %s", stagingDir, serr, detail),
				"check the staging directory is readable by the daemon")
		}
		staged = v.Summary(now)
		if v.Verdict(now) == backup.StagedTooLong {
			cause := ""
			if away := backup.Away(dir, statusDir); away != nil {
				cause = fmt.Sprintf("; %v", away)
			}
			return diag.Warning(fmt.Sprintf("the newest backup is still on the same disk as the "+
				"database: %s (threshold %s)%s; %s", staged, backup.StagedMaxAge, cause, detail),
				"reconnect the volume that holds "+dir+"; if macOS asked whether mnemo may access "+
					"the volume, allow it. The staged snapshot is copied there and deleted from "+
					"the database volume once it answers")
		}
	}
	away := backup.Away(dir, statusDir)
	// A destination stuck for minutes is held, not slow (🎯T224). Staging
	// keeps the store protected meanwhile, which is why this used to stay
	// healthy for hours; but nothing reaches the destination, and the fix
	// is usually a dialog waiting for an answer.
	if what, hung := backup.Hung(dir, now); hung {
		msg := what + "; " + detail
		if staged != "" {
			msg += "; " + staged
		}
		return diag.Warning(msg, backup.HungRemediation)
	}
	if away != nil {
		if healthy {
			if staged != "" {
				return diag.Healthy(fmt.Sprintf("%s; %s; %v", detail, staged, away))
			}
			return diag.Healthy(fmt.Sprintf("%s; %v", detail, away))
		}
		return diag.Warning(fmt.Sprintf("%v; %s", away, detail),
			"reconnect the volume that holds "+dir+". A nightly snapshot skipped because it was "+
				"missing is taken at the first quiet moment after it returns; `mnemo ops "+
				"backup_now` takes one on demand")
	}
	if staged != "" {
		detail += "; " + staged
	}
	if healthy {
		return diag.Healthy(detail)
	}
	return diag.Warning(detail, remediation)
}
