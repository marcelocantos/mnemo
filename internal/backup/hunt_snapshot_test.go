package backup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHuntSamePathBackupReplacesThenVerifyFailureDeletes(t *testing.T) {
	dir := t.TempDir()
	first := huntSQLite(t, dir, "first.db", "KEEPME")
	second := huntSQLite(t, dir, "second.db", "OTHER")
	dest := filepath.Join(dir, Filename(TagPreMigration, time.Unix(1_700_000_000, 0).UTC()))
	if _, err := BackupWith(first, dest, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := BackupWith(second, dest, nil); err != nil {
		t.Fatal(err)
	}
	if got := huntMarker(t, dest); got != "KEEPME" {
		t.Fatalf("second backup onto the same path left marker %q; the first snapshot is gone", got)
	}
}

func TestHuntVerifyFailureDeletesPreviousSnapshot(t *testing.T) {
	dir := t.TempDir()
	src := huntSQLite(t, dir, "src.db", "KEEPME")
	dest := filepath.Join(dir, Filename(TagPreMigration, time.Unix(1_700_000_010, 0).UTC()))
	if _, err := BackupWith(src, dest, nil); err != nil {
		t.Fatal(err)
	}
	orig := compressFileFn
	t.Cleanup(func() { compressFileFn = orig })
	compressFileFn = func(srcPath, destPath string) (int64, error) {
		tmp := destPath + ".tmp"
		if err := os.WriteFile(tmp, []byte("not-a-zstd-frame"), 0o644); err != nil {
			return 0, err
		}
		return 16, os.Rename(tmp, destPath)
	}
	if _, err := BackupWith(src, dest, nil); err == nil {
		t.Fatal("corrupt compress should fail verification")
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("failed verify destroyed the snapshot already at dest: %v", err)
	}
}

func TestHuntBackupPublicationDoesNotClobberARacingSnapshot(t *testing.T) {
	dir := t.TempDir()
	src := huntSQLite(t, dir, "src.db", "NEW")
	dest := filepath.Join(dir, Filename(TagPreMigration, time.Now()))
	const prior = "snapshot published by a competing writer"
	_, err := BackupWith(src, dest, &BackupArgs{OnStep: func(step string) {
		if step == "verifying compressed snapshot" {
			if err := os.WriteFile(dest, []byte(prior), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}})
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("publish should refuse existing path: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != prior {
		t.Fatalf("racing snapshot lost: %q %v", got, err)
	}
	for _, name := range dirSnapshot(t, dir) {
		if name != "src.db" && name != filepath.Base(dest) && name != StatusFile {
			t.Errorf("leaked %s", name)
		}
	}
}
