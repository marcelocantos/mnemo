// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// Regression tests for ingest-invariants-2026-11-22 D1: a resume decision
// taken before another writer committed is re-validated against what that
// writer published. A read that started at byte 0 was treated as a first
// read whatever had been committed since, so a rewrite in that window was
// never compared with anything, its records were skipped or dropped by
// their offset keys, and the cursor adopted the rewritten file's
// fingerprint, which hid the loss from every later pass.

// waitForGoroutine waits until some goroutine's stack holds every marker;
// it is how a test knows a reader has decided and is parked on the single
// writer connection.
func waitForGoroutine(t *testing.T, markers ...string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		buf := make([]byte, 1<<20)
		for {
			n := runtime.Stack(buf, true)
			if n < len(buf) {
				buf = buf[:n]
				break
			}
			buf = make([]byte, 2*len(buf))
		}
		for _, g := range strings.Split(string(buf), "\n\n") {
			all := true
			for _, m := range markers {
				if !strings.Contains(g, m) {
					all = false
					break
				}
			}
			if all {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no goroutine reached %v", markers)
}

// rewriteSameSize replaces old with repl (same length) in place and moves
// mtime forward, as an editor saving in place would.
func rewriteSameSize(path, old, repl string) error {
	if len(old) != len(repl) {
		return fmt.Errorf("fixture: %q and %q differ in length", old, repl)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	nb := strings.Replace(string(b), old, repl, 1)
	if nb == string(b) {
		return fmt.Errorf("fixture: %q not in file", old)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteAt([]byte(nb), 0); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	later := time.Now().Add(2 * time.Second)
	return os.Chtimes(path, later, later)
}

// Form 1 (TLC Claude.cfg): the watcher decides "offset 0" for an unknown
// Claude transcript and parks on the writer connection; IngestAll's batch
// commits the file first; the file is rewritten in place before the
// watcher's scan opens it.
func TestZeroOffsetWatchReadSeesARewriteAfterBatchCommit(t *testing.T) {
	root := t.TempDir()
	s := newReaderStore(t, readerClaudeWatch, root)
	path := readerClaudeWatch.pathFor(t, root)
	writeLines(t, path, readerClaudeWatch.line("alpha-old")+readerClaudeWatch.line("bravo"))

	pfB, err := parseFile(path, 0) // IngestAll worker
	if err != nil {
		t.Fatal(err)
	}
	ws, err := s.newWriterState() // runWriter holds the connection
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- s.ingestFile(path) }() // the watcher callback
	waitForGoroutine(t, "ingestClaudeOnce", "newWriterState")

	if err := s.writeParsedFile(ws, pfB); err != nil {
		t.Fatal(err)
	}
	orig := openTranscript
	var once sync.Once
	var hookErr error
	openTranscript = func(p string) (transcriptFile, error) {
		if p == path {
			once.Do(func() {
				hookErr = rewriteSameSize(path, `"content":"alpha-old"`, `"content":"alpha-new"`)
			})
		}
		return orig(p)
	}
	t.Cleanup(func() { openTranscript = orig })
	if err := s.commitIngest(ws); err != nil { // hands the connection over
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("watcher ingest: %v", err)
	}
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	openTranscript = orig

	if err := s.ingestFile(path); err != nil { // later passes
		t.Fatal(err)
	}
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	if n := countText(t, s, "alpha-new"); n != 1 {
		t.Errorf("rewritten record indexed %d times, want 1", n)
	}
	if n := countText(t, s, "bravo"); n != 1 {
		t.Errorf("unchanged record indexed %d times, want 1", n)
	}
}

// Form 2 (TLC Offset.cfg): IngestAll's walk queues an unknown Codex
// rollout from byte 0; the watcher indexes it; it is rewritten in place;
// the worker's parse of the rewritten file reaches the batch writer as a
// first read. The write must be refused (and retried, as runWriter does
// for a replaced file) rather than drop the rewritten record on its
// offset key and adopt its fingerprint.
func TestZeroOffsetBatchReadSeesARewriteAfterWatcherCommit(t *testing.T) {
	root := t.TempDir()
	s := newReaderStore(t, readerCodex, root)
	path := readerCodex.pathFor(t, root)
	readerCodex.prepare(t, s, root, path)
	writeLines(t, path, readerCodex.line("alpha-old")+readerCodex.line("bravo"))

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	d := s.jsonlResume(path, info) // IngestAll consider()
	if d.caughtUp || d.restarted || d.offset != 0 {
		t.Fatalf("walk decision = %+v, want offset 0", d)
	}
	if err := s.ingestCodexFile(path); err != nil { // the watcher
		t.Fatal(err)
	}
	if err := rewriteSameSize(path, `"text":"alpha-old"`, `"text":"alpha-new"`); err != nil {
		t.Fatal(err)
	}
	pf, err := parseCodexFile(path, d.offset) // IngestAll worker
	if err != nil {
		t.Fatal(err)
	}
	ws, err := s.newWriterState()
	if err != nil {
		t.Fatal(err)
	}
	werr := s.writeParsedFile(ws, pf)
	if werr != nil {
		if !errors.Is(werr, errTranscriptReplaced) && !errors.Is(werr, errTranscriptTruncated) {
			t.Fatalf("stale batch write: %v", werr)
		}
		if err := ws.tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	} else if err := s.commitIngest(ws); err != nil {
		t.Fatal(err)
	}
	if err := s.ingestCodexFile(path); err != nil { // the retry, a later event or poll
		t.Fatal(err)
	}
	if n := countText(t, s, "alpha-new"); n != 1 {
		t.Errorf("rewritten Codex record indexed %d times, want 1", n)
	}
}
