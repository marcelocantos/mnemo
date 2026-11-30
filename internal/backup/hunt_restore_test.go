// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestHuntDecompressFailureDeletesExistingDatabase(t *testing.T) {
	dir := t.TempDir()
	live := huntSQLite(t, dir, "mnemo.db", "LIVEDB")
	bad := filepath.Join(dir, "bad.db.zst")
	if err := os.WriteFile(bad, []byte("this is not zstd"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Decompress(bad, live); err == nil {
		t.Fatal("expected decompress of a corrupt archive to fail")
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("failed Decompress removed the database that was already at destPath: %v", err)
	}
}
func huntSQLite(t *testing.T, dir, name, marker string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t(val TEXT); INSERT INTO t VALUES (?)`, marker); err != nil {
		t.Fatal(err)
	}
	return path
}

func huntMarker(t *testing.T, path string) string {
	t.Helper()
	expanded := filepath.Join(t.TempDir(), "expanded.db")
	if _, err := Decompress(path, expanded); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", expanded)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var marker string
	if err := db.QueryRow(`SELECT val FROM t`).Scan(&marker); err != nil {
		t.Fatal(err)
	}
	return marker
}

func TestHuntRestoreFailuresPreserveBytes(t *testing.T) {
	for _, ext := range []string{ExtZstd, ExtGzip} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			dest := huntSQLite(t, dir, "mnemo.db", "KEEP")
			before, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dest, 0o640); err != nil {
				t.Fatal(err)
			}
			src := filepath.Join(dir, "archive"+ext)
			if ext == ExtZstd {
				if _, err := compressFile(dest, src); err != nil {
					t.Fatal(err)
				}
			} else {
				f, err := os.Create(src)
				if err != nil {
					t.Fatal(err)
				}
				w := gzip.NewWriter(f)
				if _, err := w.Write(before); err != nil {
					t.Fatal(err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
			}
			archive, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(src, archive[:len(archive)-1], 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Decompress(src, dest); err == nil {
				t.Fatal("accepted truncated archive")
			}
			after, err := os.ReadFile(dest)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("restore changed existing bytes: %v", err)
			}
			if err := os.WriteFile(src, archive, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Decompress(src, dest); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(dest)
			// Windows file modes carry only the read-only bit, so 0640
			// cannot be represented there; the byte checks above still run.
			if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o640) {
				t.Fatalf("restore lost permissions: %v %v", info, err)
			}
			temps, err := filepath.Glob(filepath.Join(dir, ".restore-*"))
			if err != nil || len(temps) != 0 {
				t.Fatalf("restore leaked scratch: %v %v", temps, err)
			}
		})
	}
}
