package backup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHuntReplicatorSameSizeDropsDifferentBytes(t *testing.T) {
	staging := t.TempDir()
	destDir := t.TempDir()
	staged, good := stageRandom(t, staging, TagDaily, time.Unix(1_700_000_200, 0).UTC(), 4096)
	final := filepath.Join(destDir, filepath.Base(staged))
	flipped := append([]byte(nil), good...)
	flipped[0] ^= 0xff
	if err := os.WriteFile(final, flipped, 0o644); err != nil {
		t.Fatal(err)
	}
	rep := &Replicator{Dest: destDir, StagingDir: staging, Retention: Retention{Keep: 2}}
	if _, err := rep.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(final)
	if err != nil {
		t.Fatal(err)
	}
	_, stagedErr := os.Stat(staged)
	if string(got) != string(good) {
		t.Fatalf("destination differs from the staged snapshot (staged deleted=%v)", os.IsNotExist(stagedErr))
	}
}

func TestHuntReplicatorChecksEveryExistingChunk(t *testing.T) {
	orig := replicaChunk
	replicaChunk = 1024
	defer func() { replicaChunk = orig }()
	for _, offset := range []int{-1, 0, 1025, 4095} {
		t.Run(fmt.Sprint(offset), func(t *testing.T) {
			staging, dest := t.TempDir(), t.TempDir()
			staged, good := stageRandom(t, staging, TagDaily, time.Now(), 4096)
			final := filepath.Join(dest, filepath.Base(staged))
			body := append([]byte(nil), good...)
			if offset >= 0 {
				body[offset] ^= 0xff
			}
			if err := os.WriteFile(final, body, 0o600); err != nil {
				t.Fatal(err)
			}
			rep := &Replicator{Dest: dest, StagingDir: staging, Retention: Retention{Keep: 2}}
			report, err := rep.Pass(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(final)
			if err != nil || !bytes.Equal(got, good) {
				t.Fatalf("bad final copy: %v", err)
			}
			if _, err := os.Stat(staged); !os.IsNotExist(err) {
				t.Fatalf("staging not retired: %v", err)
			}
			if offset < 0 && report.Copied != 0 {
				t.Fatalf("identical copy recopied: %+v", report)
			}
			if offset >= 0 && report.Copied != int64(len(good)) {
				t.Fatalf("mismatch not recopied: %+v", report)
			}
		})
	}
}

func TestHuntReplicatorFaultKeepsStaging(t *testing.T) {
	origChunk, origFault := replicaChunk, replicaFault
	replicaChunk = 1024
	defer func() {
		replicaChunk = origChunk
		replicaFault = origFault
	}()
	for _, mode := range []string{"write", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			staging, destDir := t.TempDir(), t.TempDir()
			staged, good := stageRandom(t, staging, TagDaily, time.Unix(1_700_000_200, 0).UTC(), 4096)
			final := filepath.Join(destDir, filepath.Base(staged))
			body := append([]byte(nil), good...)
			body[0] ^= 0xff
			if err := os.WriteFile(final, body, 0o644); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			replicaFault = func(string, int64) error {
				if mode == "cancel" {
					cancel()
					return nil
				}
				return fmt.Errorf("injected destination write failure")
			}
			rep := &Replicator{Dest: destDir, StagingDir: staging, Retention: Retention{Keep: 2}}
			_, err := rep.Pass(ctx)
			if err == nil {
				t.Fatal("destination fault reported success")
			}
			if _, statErr := os.Stat(staged); statErr != nil {
				t.Fatalf("destination fault deleted staging: %v", statErr)
			}
		})
	}
}
