// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// flagTuple is the Attempt flag combination the state-machines lens
// counts. Order is OK, Skipped, Unavailable, Staged.
type flagTuple struct {
	ok, skipped, unavailable, staged bool
}

func tupleOf(a Attempt) flagTuple {
	return flagTuple{a.OK, a.Skipped, a.Unavailable, a.Staged}
}

// TestCharacteriseBackupAttemptTuples is the 🎯T281 ratchet for the
// backup attempt record. It drives the production writers and records
// the seven flag tuples they leave, each with its named Outcome. Since
// 🎯T282 RecordAttempt refuses the other nine with ErrIllegalAttempt.
func TestCharacteriseBackupAttemptTuples(t *testing.T) {
	prev := freeBytesFn
	t.Cleanup(func() { freeBytesFn = prev })
	freeBytesFn = func(string) (int64, error) { return 1 << 40, nil }

	legal := map[flagTuple]Outcome{
		{ok: true}:               OutcomeSuccess,
		{ok: true, staged: true}: OutcomeSuccessStaged,
		{skipped: true}:          OutcomeInsufficientSpace,
		{skipped: true, unavailable: true, staged: true}: OutcomeInsufficientSpaceStaged,
		{}:                                 OutcomeFailed,
		{staged: true}:                     OutcomeFailedStaged,
		{skipped: true, unavailable: true}: OutcomeDestinationAway,
	}
	if len(legal) != 7 {
		t.Fatalf("legal tuple table has %d entries, want 7", len(legal))
	}

	src := seedDB(t, 5)
	seen := map[flagTuple]string{}
	drive := func(name string, statusDir, dest string, args *BackupArgs, missingSrc bool) {
		t.Helper()
		path := src
		if missingSrc {
			path = filepath.Join(t.TempDir(), "missing.db")
		}
		_, _ = BackupWith(path, dest, args)
		got, ok, err := LastAttempt(statusDir)
		if err != nil || !ok {
			t.Fatalf("cell %s: LastAttempt ok=%v err=%v", name, ok, err)
		}
		tup := tupleOf(got)
		want, known := legal[tup]
		if !known {
			t.Fatalf("cell %s: writer emitted illegal tuple %+v (error %q)", name, tup, got.Error)
		}
		if got.Outcome() != want {
			t.Fatalf("cell %s: tuple %+v classified %v, want %v", name, tup, got.Outcome(), want)
		}
		seen[tup] = name
	}

	// Success, not staged. Tuple (true, false, false, false).
	{
		status := t.TempDir()
		destDir := t.TempDir()
		drive("success", status, filepath.Join(destDir, Filename(TagDaily, time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC))),
			&BackupArgs{StatusDir: status}, false)
		got, _, _ := LastAttempt(status)
		if got.Tag != TagDaily || !got.OK || got.Skipped || got.Unavailable || got.Staged || got.StagedBecause != "" {
			t.Fatalf("cell success: tag=%s ok=%v skipped=%v unavailable=%v staged=%v because=%q",
				got.Tag, got.OK, got.Skipped, got.Unavailable, got.Staged, got.StagedBecause)
		}
	}

	// Success with the staged overlay. Unavailable stays false because
	// Unavailable is set from Skipped. Tuple (true, false, false, true).
	{
		status := t.TempDir()
		destDir := t.TempDir()
		cause := errors.New("dest away")
		drive("success staged", status, filepath.Join(destDir, Filename(TagManual, time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC))),
			&BackupArgs{StatusDir: status, StagedBecause: cause}, false)
		got, _, _ := LastAttempt(status)
		if got.Tag != TagManual || !got.OK || got.Skipped || got.Unavailable || !got.Staged || got.StagedBecause != "dest away" {
			t.Fatalf("cell success staged: tag=%s ok=%v skipped=%v unavailable=%v staged=%v because=%q",
				got.Tag, got.OK, got.Skipped, got.Unavailable, got.Staged, got.StagedBecause)
		}
	}

	// Insufficient space, not staged. Tuple (false, true, false, false).
	freeBytesFn = func(string) (int64, error) { return 0, nil }
	{
		status := t.TempDir()
		destDir := t.TempDir()
		drive("insufficient space", status, filepath.Join(destDir, Filename(TagDaily, time.Now().UTC())),
			&BackupArgs{StatusDir: status}, false)
		got, _, _ := LastAttempt(status)
		if got.OK || !got.Skipped || got.Unavailable || got.Staged {
			t.Fatalf("cell insufficient space: %+v", tupleOf(got))
		}
	}

	// Insufficient space with the staged overlay. Unavailable follows
	// Skipped. Tuple (false, true, true, true).
	{
		status := t.TempDir()
		destDir := t.TempDir()
		drive("insufficient space staged", status, filepath.Join(destDir, Filename(TagDaily, time.Now().UTC())),
			&BackupArgs{StatusDir: status, StagedBecause: errors.New("dest away")}, false)
		got, _, _ := LastAttempt(status)
		if got.OK || !got.Skipped || !got.Unavailable || !got.Staged || got.StagedBecause != "dest away" {
			t.Fatalf("cell insufficient space staged: %+v because=%q", tupleOf(got), got.StagedBecause)
		}
	}

	freeBytesFn = func(string) (int64, error) { return 1 << 40, nil }

	// Source is missing: checkSpace fails and the error is not
	// ErrInsufficientSpace, so Skipped stays false. Tuple (false, false, false, false).
	{
		status := t.TempDir()
		destDir := t.TempDir()
		drive("size failure", status, filepath.Join(destDir, Filename(TagDaily, time.Now().UTC())),
			&BackupArgs{StatusDir: status}, true)
		got, _, _ := LastAttempt(status)
		if got.OK || got.Skipped || got.Unavailable || got.Staged || got.Error == "" {
			t.Fatalf("cell size failure: %+v error=%q", tupleOf(got), got.Error)
		}
	}

	// backupWith rejects a destination that does not end in .db.zst
	// after the space check has passed. With the staged overlay,
	// Skipped is false so Unavailable stays false.
	// Tuple (false, false, false, true).
	{
		status := t.TempDir()
		destDir := t.TempDir()
		drive("write failure staged", status, filepath.Join(destDir, "not-a-snapshot.txt"),
			&BackupArgs{StatusDir: status, StagedBecause: errors.New("dest away")}, false)
		got, _, _ := LastAttempt(status)
		if got.OK || got.Skipped || got.Unavailable || !got.Staged || got.StagedBecause != "dest away" || got.Error == "" {
			t.Fatalf("cell write failure staged: %+v because=%q error=%q", tupleOf(got), got.StagedBecause, got.Error)
		}
	}

	// RecordUnavailable is the writer the worker, CreateAndRetain, and
	// backup_now share when the destination is away and nothing is staged.
	// Tuple (false, true, true, false).
	{
		status := t.TempDir()
		cause := errors.New("backup destination not available: /Volumes/missing")
		RecordUnavailable(status, TagDaily, cause)
		got, ok, err := LastAttempt(status)
		if err != nil || !ok {
			t.Fatalf("cell destination away: ok=%v err=%v", ok, err)
		}
		tup := tupleOf(got)
		if want, known := legal[tup]; !known || got.Outcome() != want {
			t.Fatalf("cell destination away: writer emitted tuple %+v classified %v", tup, got.Outcome())
		}
		seen[tup] = "destination away"
		if got.Tag != TagDaily || got.OK || !got.Skipped || !got.Unavailable || got.Staged || got.Error != cause.Error() {
			t.Fatalf("cell destination away: tag=%s tuple=%+v error=%q", got.Tag, tup, got.Error)
		}
	}

	if len(seen) != 7 {
		t.Fatalf("driven legal tuples = %d (%v), want 7", len(seen), seen)
	}

	// The other nine combinations are representable in the struct.
	// Changed by 🎯T282: they classify as OutcomeIllegal, RecordAttempt
	// refuses each with ErrIllegalAttempt, and the previous record on
	// disk is left as it was. (Before 🎯T282 each was stored unchanged.)
	illegal := []flagTuple{
		{ok: true, skipped: true, unavailable: true, staged: true},
		{ok: true, skipped: true, unavailable: true},
		{ok: true, skipped: true, staged: true},
		{ok: true, skipped: true},
		{ok: true, unavailable: true, staged: true},
		{ok: true, unavailable: true},
		{skipped: true, staged: true},
		{unavailable: true, staged: true},
		{unavailable: true},
	}
	if len(illegal) != 9 {
		t.Fatalf("illegal tuple table has %d entries, want 9", len(illegal))
	}
	for _, tup := range illegal {
		if _, overlap := legal[tup]; overlap {
			t.Fatalf("illegal tuple %+v is also listed as legal", tup)
		}
		dir := t.TempDir()
		prevRec := Attempt{At: time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC), Tag: TagDaily, OK: true}
		if err := RecordAttempt(dir, prevRec); err != nil {
			t.Fatal(err)
		}
		in := Attempt{
			At: time.Date(2026, 12, 6, 5, 0, 0, 0, time.UTC), Tag: TagManual,
			OK: tup.ok, Skipped: tup.skipped, Unavailable: tup.unavailable, Staged: tup.staged,
		}
		if o := in.Outcome(); o != OutcomeIllegal {
			t.Fatalf("cell illegal %+v: classified %v, want illegal", tup, o)
		}
		if err := RecordAttempt(dir, in); !errors.Is(err, ErrIllegalAttempt) {
			t.Fatalf("cell illegal %+v: RecordAttempt err=%v, want ErrIllegalAttempt", tup, err)
		}
		got, ok, err := LastAttempt(dir)
		if err != nil || !ok {
			t.Fatalf("cell illegal %+v: read back ok=%v err=%v", tup, ok, err)
		}
		if !got.At.Equal(prevRec.At) || got.Outcome() != OutcomeSuccess {
			t.Fatalf("cell illegal %+v: previous record replaced: %+v", tup, got)
		}
	}
}

// TestBackupAttemptWriterSitesStayPut fails when a non-test file gains
// or loses a RecordAttempt or RecordUnavailable call. A new call is a
// new writer: it has to be driven above, and the counts move together.
//
// adoptLegacyStatus's RecordAttempt copies an existing record; it does
// not choose a new flag tuple. The call still counts here.
func TestBackupAttemptWriterSitesStayPut(t *testing.T) {
	roots := []string{".", filepath.Join("..", "tools"), filepath.Join("..", "store")}
	var attempts, unavailable int
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !isGoSource(name) {
				continue
			}
			path := filepath.Join(root, name)
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch callName(call.Fun) {
				case "RecordAttempt":
					attempts++
				case "RecordUnavailable":
					unavailable++
				}
				return true
			})
		}
	}
	if attempts != 4 || unavailable != 4 {
		t.Fatalf("production writers: RecordAttempt=%d RecordUnavailable=%d, want 4 and 4", attempts, unavailable)
	}
}

func isGoSource(name string) bool {
	return strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
}

func callName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	default:
		return ""
	}
}

// TestBackupAttemptOutcomeCoversSixteen is the 🎯T282 ratchet over every
// representable flag combination: exactly seven classify to a named
// Outcome, each Outcome to one tuple, and the other nine are illegal.
func TestBackupAttemptOutcomeCoversSixteen(t *testing.T) {
	named := map[Outcome]flagTuple{}
	var illegal int
	for bits := 0; bits < 16; bits++ {
		tup := flagTuple{bits&1 != 0, bits&2 != 0, bits&4 != 0, bits&8 != 0}
		a := Attempt{OK: tup.ok, Skipped: tup.skipped, Unavailable: tup.unavailable, Staged: tup.staged}
		o := a.Outcome()
		if o == OutcomeIllegal {
			illegal++
			continue
		}
		if other, dup := named[o]; dup {
			t.Fatalf("outcome %v names both %+v and %+v", o, other, tup)
		}
		named[o] = tup
	}
	if len(named) != 7 || illegal != 9 {
		t.Fatalf("named outcomes %d, illegal %d; want 7 and 9", len(named), illegal)
	}
	for _, tup := range []flagTuple{
		{ok: true, skipped: true},     // OK && Skipped
		{ok: true, unavailable: true}, // OK && Unavailable
		{unavailable: true},           // Unavailable && !Skipped
	} {
		a := Attempt{OK: tup.ok, Skipped: tup.skipped, Unavailable: tup.unavailable, Staged: tup.staged}
		if a.Outcome() != OutcomeIllegal {
			t.Fatalf("%+v classified %v, want illegal", tup, a.Outcome())
		}
	}
}

// TestBackupAttemptJSONKeysUnchanged pins the on-disk keys: Outcome is
// derived, never written.
func TestBackupAttemptJSONKeysUnchanged(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)
	if err := RecordAttempt(dir, Attempt{At: at, Tag: TagDaily, Skipped: true, Unavailable: true,
		Staged: true, StagedBecause: "away", Error: "full"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, StatusFile))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := "at,error,ok,skipped,staged,staged_because,tag,unavailable"
	if got := strings.Join(keys, ","); got != want {
		t.Fatalf("keys %s, want %s", got, want)
	}
	if err := RecordAttempt(dir, Attempt{At: at.Add(time.Hour), Tag: TagDaily, OK: true}); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(dir, StatusFile))
	m = nil
	_ = json.Unmarshal(b, &m)
	for _, k := range []string{"ok", "last_daily_success", "last_success"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("key %s missing from %s", k, b)
		}
	}
}
