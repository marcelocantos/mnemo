// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"errors"
	"fmt"
	"os"
)

// ErrInsufficientSpace is returned, before anything is written, when the
// backup volume cannot hold a snapshot.
var ErrInsufficientSpace = errors.New("insufficient free space for backup")

// spaceFactor and spaceMargin size the free-space precheck for a full
// build on one volume. A snapshot holds two files at its peak: the
// VACUUM INTO copy (at most the size of the database plus its WAL) and
// the zstd output being written from it. On 19 Oct 2026 a 43 GB store
// peaked at 42.2 GB raw + 23.8 GB compressed, 1.56x the raw size. 1.75x
// plus 1 GiB covers that with room for a less compressible store.
//
// finalFactor and finalMargin size the check for a volume that only
// receives the finished compressed archive (no VACUUM INTO, no compress
// scratch). The live store compresses to ~0.55x; 1.0x the database plus
// 256 MiB is a safe ceiling for a less compressible store and the
// partial-copy scratch the replicator uses before rename.
const (
	spaceFactor = 1.75
	spaceMargin = 1 << 30
	finalFactor = 1.0
	finalMargin = 256 << 20
)

// freeBytesFn reports free bytes on the volume holding dir. A var so
// tests can simulate a full disk.
var freeBytesFn = freeBytes

// sourceBytes is the size of the database plus its WAL, if any.
func sourceBytes(srcPath string) (int64, error) {
	st, err := os.Stat(srcPath)
	if err != nil {
		return 0, err
	}
	n := st.Size()
	if wal, err := os.Stat(srcPath + "-wal"); err == nil {
		n += wal.Size()
	}
	return n, nil
}

// RequiredSpace is the free space a full build of srcPath needs on the
// volume that hosts VACUUM INTO and compression (working space).
func RequiredSpace(srcPath string) (int64, error) {
	n, err := sourceBytes(srcPath)
	if err != nil {
		return 0, err
	}
	return int64(float64(n)*spaceFactor) + spaceMargin, nil
}

// FinalSpace is the free space a volume needs to receive only the
// finished compressed archive of srcPath (no working copy).
func FinalSpace(srcPath string) (int64, error) {
	n, err := sourceBytes(srcPath)
	if err != nil {
		return 0, err
	}
	return int64(float64(n)*finalFactor) + finalMargin, nil
}

// checkSpace fails with ErrInsufficientSpace when dir's volume cannot
// hold a full build of srcPath. A volume whose free space cannot be read
// is not refused: the precheck exists to avoid a doomed run, not to add
// a new way for backups to stop.
func checkSpace(srcPath, dir string) error {
	return checkSpaceNeed(srcPath, dir, RequiredSpace,
		func(need, free int64) string {
			return fmt.Sprintf("%.1f GiB free in %s, need %.1f GiB (%.2fx the database plus 1 GiB)%s",
				gib(free), dir, gib(need), spaceFactor, HeldBy(dir))
		})
}

// checkFinalSpace fails with ErrInsufficientSpace when dir's volume
// cannot hold the finished compressed archive of srcPath.
func checkFinalSpace(srcPath, dir string) error {
	return checkSpaceNeed(srcPath, dir, FinalSpace,
		func(need, free int64) string {
			return fmt.Sprintf("%.1f GiB free in %s, need %.1f GiB for the compressed archive "+
				"(%.2fx the database plus 256 MiB)%s",
				gib(free), dir, gib(need), finalFactor, HeldBy(dir))
		})
}

func checkSpaceNeed(srcPath, dir string, needFn func(string) (int64, error), detail func(need, free int64) string) error {
	need, err := needFn(srcPath)
	if err != nil {
		return fmt.Errorf("size source database: %w", err)
	}
	free, err := freeBytesFn(dir)
	if err != nil {
		return nil
	}
	if free < need {
		return fmt.Errorf("%w: %s", ErrInsufficientSpace, detail(need, free))
	}
	return nil
}

// HeldBy describes what the retained snapshots in dir already occupy,
// split by pool, for a refusal message. Retention deletes the old
// snapshot only after the new one is verified, so nothing retained
// counts as reclaimable here: the free-space reading already has every
// snapshot subtracted, manual ones included. Manual snapshots are no
// longer pruned by nightly retention, so when they are what fills the
// volume the message has to say so — no amount of waiting for the
// schedule will free that space. Empty when dir holds no snapshots.
func HeldBy(dir string) string {
	u, err := Usage(dir)
	if err != nil || u.RetainedCount == 0 {
		return ""
	}
	sched := u.RetainedCount - u.ManualCount
	s := fmt.Sprintf("; retained snapshots already hold %.1f GiB: %d daily/pre-migration",
		gib(u.RetainedBytes), sched)
	if u.ManualCount > 0 {
		s += fmt.Sprintf(", %d manual (%.1f GiB, kept by keep_manual and never pruned by the "+
			"nightly run — delete one by hand to make room)", u.ManualCount, gib(u.ManualBytes))
	}
	return s
}

// FreeBytes reports free bytes on the volume holding dir.
func FreeBytes(dir string) (int64, error) { return freeBytesFn(dir) }
