// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestHuntCompressBackfillDropsRefresh(t *testing.T) {
	isolateConfig(t)
	s := newTestStore(t, t.TempDir())
	if !s.CompressionReady() {
		t.Fatal("compression codec not ready")
	}
	if _, err := s.writeDB.Exec(`DELETE FROM compression_gc WHERE family = ?`, FamilyMessagesText); err != nil {
		t.Fatal(err)
	}
	oldText := strings.Repeat("OLDTOKEN ", 80)
	newText := strings.Repeat("NEWTOKEN ", 80)
	raw := `{"uuid":"hunt-compress-1","type":"user","timestamp":"2026-04-01T10:00:00Z","message":{"role":"user","content":"seed"}}`
	ws, err := s.newWriterState()
	if err != nil {
		t.Fatal(err)
	}
	res, err := ws.insertEntry("sess-hunt", "proj", "user", "2026-04-01T10:00:00Z", raw)
	if err != nil {
		t.Fatal(err)
	}
	entryID, err := res.LastInsertId()
	if err != nil || entryID == 0 {
		t.Fatalf("entry id %d: %v", entryID, err)
	}
	if err := s.commitIngest(ws); err != nil {
		t.Fatal(err)
	}
	tx, err := s.writeDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	ins, err := tx.Prepare(messageInsertLegacySQL)
	if err != nil {
		t.Fatal(err)
	}
	msgRes, err := ins.Exec(entryID, "sess-hunt", "proj", "user", oldText, "2026-04-01T10:00:00Z", "user", 0,
		"tool_result", "Bash", "tu-hunt", nil, 0)
	ins.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	msgID, _ := msgRes.LastInsertId()
	hold, err := s.newWriterState()
	if err != nil {
		t.Fatal(err)
	}
	baseWait := s.writeDB.Stats().WaitCount
	outCh := make(chan struct {
		res BackfillResult
		err error
	}, 1)
	go func() {
		r, e := s.CompressBackfill(context.Background(), FamilyMessagesText)
		outCh <- struct {
			res BackfillResult
			err error
		}{r, e}
	}()
	deadline := time.Now().Add(20 * time.Second)
	for s.writeDB.Stats().WaitCount == baseWait {
		select {
		case out := <-outCh:
			t.Fatalf("backfill finished without waiting: %+v %v", out.res, out.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("backfill never blocked on the writer")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := hold.refreshSidecarMessage(entryID, parsedMessage{
		text: newText, contentType: "tool_result", toolName: "Bash", toolUseID: "tu-hunt",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.commitIngest(hold); err != nil {
		t.Fatal(err)
	}
	out := <-outCh
	if out.err != nil {
		t.Fatal(out.err)
	}
	var body string
	if err := s.readDB.QueryRow(`SELECT mnemo_text(text, text_z) FROM messages WHERE id = ?`, msgID).Scan(&body); err != nil {
		t.Fatal(err)
	}
	var newHits, oldHits int
	if err := s.readDB.QueryRow(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'NEWTOKEN'`).Scan(&newHits); err != nil {
		t.Fatal(err)
	}
	if err := s.readDB.QueryRow(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'OLDTOKEN'`).Scan(&oldHits); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "NEWTOKEN") || strings.Contains(body, "OLDTOKEN") || newHits != 1 || oldHits != 0 {
		t.Fatalf("refreshed message body is %q; backfill result %+v; fts NEWTOKEN=%d OLDTOKEN=%d", body, out.res, newHits, oldHits)
	}
}

// All compression families share the update builder. Cover both a plain
// refresh and another writer packing the row during our encode window.
func TestHuntBackfillCompareAndSwapEveryFamily(t *testing.T) {
	for _, family := range CompressionFamilies() {
		for _, packed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/packed=%v", family, packed), func(t *testing.T) {
				isolateConfig(t)
				s := newTestStore(t, t.TempDir())
				fs, err := familyOf(family)
				if err != nil {
					t.Fatal(err)
				}
				old, revised := strings.Repeat("old ", 80), strings.Repeat("new ", 80)
				var seed string
				switch fs.table {
				case "entries":
					old = `{"uuid":"cas","message":{"model":"old","content":"` + old + `"}}`
					revised = strings.ReplaceAll(old, "old", "new")
					seed = `INSERT INTO entries (session_id,project,type,raw) VALUES ('cas','proj','user',jsonb(?))`
				case "docs":
					seed = `INSERT INTO docs (repo,file_path,content,indexed_at) VALUES ('proj','cas.md',?,'now')`
				case "messages":
					seed = `INSERT INTO messages (session_id,project,role,text,type,timestamp) VALUES ('cas','proj','user',?,'user','2026-04-01T10:00:00Z')`
				case "tool_outputs":
					seed = `INSERT INTO tool_outputs (message_id,session_id,source,text) VALUES (1,'cas','sidecar',?)`
				default:
					t.Fatalf("uncovered family %s", family)
				}
				result, err := s.writeDB.Exec(seed, old)
				if err != nil {
					t.Fatal(err)
				}
				id, err := result.LastInsertId()
				if err != nil {
					t.Fatal(err)
				}
				if fs.table == "entries" {
					if _, err := s.MaterialiseEntries(context.Background()); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := s.writeDB.Exec(`DELETE FROM compression_gc WHERE family = ?`, family); err != nil {
					t.Fatal(err)
				}
				hold, err := s.writeDB.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer hold.Rollback()
				waits := s.writeDB.Stats().WaitCount
				type outcome struct {
					result BackfillResult
					err    error
				}
				done := make(chan outcome, 1)
				go func() { r, e := s.CompressBackfill(context.Background(), family); done <- outcome{r, e} }()
				deadline := time.Now().Add(10 * time.Second)
				for s.writeDB.Stats().WaitCount == waits {
					if time.Now().After(deadline) {
						t.Fatal("packer never waited for writer")
					}
					time.Sleep(time.Millisecond)
				}
				plain, z := revised, []byte(nil)
				if packed {
					z = s.codec.encoder(family).EncodeAll([]byte(revised), nil)
					plain = ""
				}
				plainExpr := "?"
				var value any = plain
				if fs.table == "entries" {
					plainExpr = "jsonb(?)"
					if packed {
						value = nil
					}
				}
				query := fmt.Sprintf(`UPDATE %s SET %s = %s, %s = ? WHERE id = ?`, fs.table, fs.plainCol, plainExpr, fs.zCol)
				if _, err := hold.Exec(query, value, z, id); err != nil {
					t.Fatal(err)
				}
				if err := hold.Commit(); err != nil {
					t.Fatal(err)
				}
				out := <-done
				if out.err != nil {
					t.Fatal(out.err)
				}
				var body string
				expr := fmt.Sprintf("mnemo_text(%s,%s)", fs.plainCol, fs.zCol)
				if fs.table == "entries" {
					expr = "json(mnemo_raw(raw,raw_z))"
				}
				if err := s.readDB.QueryRow(fmt.Sprintf(`SELECT %s FROM %s WHERE id = ?`, expr, fs.table), id).Scan(&body); err != nil {
					t.Fatal(err)
				}
				if body != revised {
					t.Fatalf("refresh lost: got %q want %q", body, revised)
				}
				if out.result.Compressed != 0 || out.result.Saved != 0 {
					t.Fatalf("counted a stale write: %+v", out.result)
				}
			})
		}
	}
}
