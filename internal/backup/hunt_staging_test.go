package backup

import (
	"os"
	"testing"
	"time"
)

func TestHuntRetainPlacedDeletesNewerSameTag(t *testing.T) {
	dir := t.TempDir()
	older, _ := stageRandom(t, dir, TagDaily, time.Unix(1_700_000_300, 0).UTC(), 128)
	newer, _ := stageRandom(t, dir, TagDaily, time.Unix(1_700_000_400, 0).UTC(), 128)
	removed, err := RetainPlaced(Placement{Dir: dir, Staged: true}, TagDaily, older, Retention{Keep: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(newer); err != nil {
		t.Fatalf("RetainPlaced of the older snapshot removed the newer one (%v); removed=%v", err, removed)
	}
}

func TestHuntRetentionKeepsNewestPerTag(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	manual, _ := stageRandom(t, dir, TagManual, now, 128)
	old, _ := stageRandom(t, dir, TagDaily, now, 128)
	newest, _ := stageRandom(t, dir, TagDaily, now.Add(time.Minute), 128)
	if err := os.WriteFile(progressPath(old), []byte("progress"), 0o600); err != nil {
		t.Fatal(err)
	}
	removed, err := RetainPlaced(Placement{Dir: dir, Staged: true}, TagDaily, newest, Retention{Keep: 1})
	if err != nil || len(removed) != 1 || removed[0] != old {
		t.Fatalf("retention: %v %v", removed, err)
	}
	for _, p := range []string{newest, manual} {
		if _, err := os.Stat(p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(progressPath(old)); !os.IsNotExist(err) {
		t.Fatalf("old progress kept: %v", err)
	}
}
