// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"os"
	"testing"

	"github.com/marcelocantos/mnemo/internal/backup"
	"github.com/marcelocantos/mnemo/internal/store"
)

// TestCharacteriseBackupNowAttemptTuples drives the two flag tuples
// backup_now writes itself, before CreateAndRetain. Away with no staging
// is RecordUnavailable. A database whose size makes the free-space check
// refuse is Skipped with Unavailable copied from Placement.Staged.
func TestCharacteriseBackupNowAttemptTuples(t *testing.T) {
	t.Setenv(store.MnemoHomeEnv, t.TempDir())

	t.Run("away", func(t *testing.T) {
		ch := newNoteHandler(t)
		withBackupDir(t, ch, awayDir(t))
		out, isErr, err := ch.backupNow(map[string]any{"force": true})
		if err != nil || !isErr {
			t.Fatalf("cell backup_now away: isErr=%v err=%v out=%s", isErr, err, out)
		}
		got, ok, rerr := backup.LastAttempt(ch.statusDir())
		if rerr != nil || !ok {
			t.Fatalf("cell backup_now away: last attempt ok=%v err=%v", ok, rerr)
		}
		if got.Tag != backup.TagManual || got.OK || !got.Skipped || !got.Unavailable || got.Staged {
			t.Fatalf("cell backup_now away: tag=%s ok=%v skipped=%v unavailable=%v staged=%v",
				got.Tag, got.OK, got.Skipped, got.Unavailable, got.Staged)
		}
	})

	t.Run("no space", func(t *testing.T) {
		ch := newNoteHandler(t)
		s := ch.mem.(*store.Store)
		s.AwaitStartup()
		dir := t.TempDir()
		withBackupDir(t, ch, dir)
		path := s.DBPath()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Truncate(path, info.Size()) })
		free, err := backup.FreeBytes(dir)
		if err != nil {
			t.Fatal(err)
		}
		// RequiredSpace is 1.75× the file plus 1 GiB, so a logical size
		// of the free-byte reading does not fit. The file is sparse;
		// the cleanup restores the real size before the store closes.
		if err := os.Truncate(path, free); err != nil {
			t.Fatalf("cell backup_now no space: truncate: %v", err)
		}
		out, isErr, err := ch.backupNow(map[string]any{"force": true})
		_ = os.Truncate(path, info.Size())
		if err != nil || !isErr {
			t.Fatalf("cell backup_now no space: isErr=%v err=%v out=%s", isErr, err, out)
		}
		got, ok, rerr := backup.LastAttempt(ch.statusDir())
		if rerr != nil || !ok {
			t.Fatalf("cell backup_now no space: last attempt ok=%v err=%v", ok, rerr)
		}
		if got.Tag != backup.TagManual || got.OK || !got.Skipped || got.Unavailable || got.Staged {
			t.Fatalf("cell backup_now no space: tag=%s ok=%v skipped=%v unavailable=%v staged=%v error=%q",
				got.Tag, got.OK, got.Skipped, got.Unavailable, got.Staged, got.Error)
		}
	})

	t.Run("no space staged", func(t *testing.T) {
		ch := newNoteHandler(t)
		s := ch.mem.(*store.Store)
		s.AwaitStartup()
		withBackupDir(t, ch, awayDir(t))
		staging := t.TempDir()
		s.SetBackupStagingDir(staging)
		path := s.DBPath()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Truncate(path, info.Size()) })
		free, err := backup.FreeBytes(staging)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, free); err != nil {
			t.Fatalf("cell backup_now no space staged: truncate: %v", err)
		}
		out, isErr, err := ch.backupNow(map[string]any{"force": true})
		_ = os.Truncate(path, info.Size())
		if err != nil || !isErr {
			t.Fatalf("cell backup_now no space staged: isErr=%v err=%v out=%s", isErr, err, out)
		}
		got, ok, rerr := backup.LastAttempt(ch.statusDir())
		if rerr != nil || !ok {
			t.Fatalf("cell backup_now no space staged: last attempt ok=%v err=%v", ok, rerr)
		}
		if got.Tag != backup.TagManual || got.OK || !got.Skipped || !got.Unavailable || got.Staged {
			t.Fatalf("cell backup_now no space staged: tag=%s ok=%v skipped=%v unavailable=%v staged=%v error=%q",
				got.Tag, got.OK, got.Skipped, got.Unavailable, got.Staged, got.Error)
		}
	})
}
