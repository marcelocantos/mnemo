// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build simulate

package filesnap

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// TestSimulatePastWork asks what the store would have held had snapshots
// been on during past work. It needs a case list as cmd/replay-eval takes
// it, and a copy of mnemo.db:
//
//	SIM_CASES=cases.json SIM_DB=copy.db SIM_OUT=newdir SIM_ROOTS=/a,/b SIM_AFTER=kept|lost \
//	  go test -tags sqlite_fts5,simulate -run TestSimulatePastWork -v ./internal/filesnap
//
// Each work tree is rebuilt in a sandbox. Every case's commit happens at
// its recorded second, holding its recorded bytes, and scans run when the
// worker's pacing would have run them after the recorded tool calls. What
// is not recorded is how long the committed bytes then stayed on disk, so
// there are two runs that bracket it: with SIM_AFTER=kept they stay until
// the file's next commit, and with SIM_AFTER=lost the very next call in
// that work tree overwrites them. Bytes are never on disk before their
// commit in either run, which is less than really happened.
//
// SIM_OUT then holds a store with the original paths, for
// `replay-eval --snapshots`.
func TestSimulatePastWork(t *testing.T) {
	casesPath, dbPath, out := os.Getenv("SIM_CASES"), os.Getenv("SIM_DB"), os.Getenv("SIM_OUT")
	if casesPath == "" || dbPath == "" || out == "" {
		t.Skip("SIM_CASES, SIM_DB and SIM_OUT are not set")
	}
	lag := 5 * time.Second // from a call's own time to its scan
	if v := os.Getenv("SIM_LAG"); v != "" {
		var err error
		if lag, err = time.ParseDuration(v); err != nil {
			t.Fatal(err)
		}
	}
	after := os.Getenv("SIM_AFTER")
	if after != "kept" && after != "lost" {
		t.Fatal("SIM_AFTER must be kept or lost")
	}
	raw, err := os.ReadFile(casesPath)
	if err != nil {
		t.Fatal(err)
	}
	var cases []simCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	trees := map[string]*simTree{}
	first, last := time.Unix(1<<40, 0), time.Time{}
	for _, c := range cases {
		end, err := time.Parse(time.RFC3339, c.End)
		if err != nil {
			t.Fatal(err)
		}
		c.at = end.Add(-500 * time.Millisecond) // the list says "by the end of this second"
		tr := trees[c.Worktree]
		if tr == nil {
			tr = &simTree{real: c.Worktree}
			trees[c.Worktree] = tr
		}
		tr.cases = append(tr.cases, c)
		if c.at.Before(first) {
			first = c.at
		}
		if c.at.After(last) {
			last = c.at
		}
	}
	loadTouches(t, dbPath, trees, first.Add(-time.Hour), last.Add(24*time.Hour))

	sandbox := real(t.TempDir())
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := Create(filepath.Join(out, "store"))
	if err != nil {
		t.Fatal(err)
	}
	policy := Policy{}
	for _, r := range strings.Split(os.Getenv("SIM_ROOTS"), ",") {
		policy.Roots = append(policy.Roots, filepath.Join(sandbox, r))
		if err := os.MkdirAll(filepath.Join(sandbox, r), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 6)
	var mu sync.Mutex
	scans := 0
	for _, tr := range trees {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			n, err := tr.run(store, policy, sandbox, lag, after == "lost")
			if err != nil {
				t.Errorf("%s: %v", tr.real, err)
			}
			mu.Lock()
			scans += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	for _, q := range []string{"UPDATE files SET path = substr(path, ?)", "UPDATE trees SET path = substr(path, ?)"} {
		if _, err := store.db.Exec(q, len(sandbox)+1); err != nil {
			t.Fatal(err)
		}
	}
	u, err := store.Usage()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d cases, %d trees, %d scans that mattered, %+v", len(cases), len(trees), scans, u)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

type simCase struct {
	Worktree  string `json:"worktree"`
	Rel       string `json:"rel"`
	Commit    string `json:"commit"`
	End       string `json:"end"`
	TruthFile string `json:"truth_file"`
	BaseFile  string `json:"base_file"`
	at        time.Time
}

type simTree struct {
	real    string
	cases   []simCase
	touches []time.Time // calls and their results
	calls   []time.Time // calls alone: only these can change a file
}

func loadTouches(t *testing.T, dbPath string, trees map[string]*simTree, from, to time.Time) {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+dbPath+"?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	home, _ := os.UserHomeDir()
	// Calls arrive nearly in time order; the slack covers late files.
	idAt := func(at time.Time) int64 {
		var lo, hi int64
		if err := db.QueryRow("SELECT MIN(id), MAX(id) FROM messages").Scan(&lo, &hi); err != nil {
			t.Fatal(err)
		}
		return lo + int64(sort.Search(int(hi-lo), func(i int) bool {
			var ts string
			_ = db.QueryRow("SELECT COALESCE(timestamp,'') FROM messages WHERE id >= ? AND timestamp != '' ORDER BY id LIMIT 1", lo+int64(i)).Scan(&ts)
			return ts >= at.UTC().Format(time.RFC3339)
		}))
	}
	rows, err := db.Query(`SELECT m.content_type, COALESCE(m.tool_use_id,''), m.session_id, COALESCE(m.timestamp,''),
		COALESCE(m.tool_file_path,''), COALESCE(m.tool_command,''), COALESCE(sm.cwd,'')
		FROM messages m LEFT JOIN session_meta sm ON sm.session_id = m.session_id
		WHERE m.id BETWEEN ? AND ? AND +m.content_type IN ('tool_use','tool_result')`, idAt(from)-50000, idAt(to)+50000)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	treeOf := func(p string) *simTree {
		for ; p != "/" && p != "."; p = filepath.Dir(p) {
			if tr := trees[p]; tr != nil {
				return tr
			}
		}
		return nil
	}
	named := map[string][]*simTree{}
	n := 0
	for rows.Next() {
		var typ, use, session, stamp, file, command, cwd string
		if err := rows.Scan(&typ, &use, &session, &stamp, &file, &command, &cwd); err != nil {
			t.Fatal(err)
		}
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || at.Before(from) || at.After(to) {
			continue
		}
		n++
		key := session + "\x00" + use
		if typ == "tool_result" {
			for _, tr := range named[key] {
				tr.touches = append(tr.touches, at)
			}
			continue
		}
		seen := map[*simTree]bool{}
		for _, p := range NamedPaths(home, cwd, file, command) {
			if tr := treeOf(p); tr != nil && !seen[tr] {
				seen[tr] = true
				named[key] = append(named[key], tr)
				tr.touches, tr.calls = append(tr.touches, at), append(tr.calls, at)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d calls and results between %s and %s", n, from, to)
	byTime := func(ts []time.Time) { sort.Slice(ts, func(i, j int) bool { return ts[i].Before(ts[j]) }) }
	for _, tr := range trees {
		byTime(tr.touches)
		byTime(tr.calls)
	}
}

// scanTimes is when the worker's pacing would scan, given the touches.
func scanTimes(touches []time.Time, lag time.Duration) []time.Time {
	var out []time.Time
	var ended time.Time
	i := 0
	for i < len(touches) {
		at := touches[i].Add(lag)
		if e := ended.Add(touchGap); e.After(at) {
			at = e
		}
		touched := at
		for i < len(touches) && !touches[i].Add(lag).After(at) {
			i++
		}
		out, ended = append(out, at), at
		for {
			w := ended.Add(watchGap)
			if w.Sub(touched) > watchFor || i < len(touches) && !w.Before(touches[i].Add(lag)) {
				break
			}
			out, ended = append(out, w), w
		}
	}
	return out
}

type simWrite struct {
	at     time.Time
	files  map[string][]byte // by absolute sandbox path
	commit bool
}

func (tr *simTree) run(store *DB, policy Policy, sandbox string, lag time.Duration, lost bool) (scans int, err error) {
	dir := filepath.Join(sandbox, tr.real)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	git := func(at time.Time, args ...string) error {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "-c", "gc.auto=0"}, args...)...)
		stamp := fmt.Sprintf("@%d +0000", at.Unix())
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+stamp, "GIT_COMMITTER_DATE="+stamp, "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %v: %v: %s", args, err, out)
		}
		return nil
	}
	changed := map[string]time.Time{}
	put := func(p string, body []byte, at time.Time) error {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		changed[p] = at
		return os.WriteFile(p, body, 0o600)
	}

	sort.SliceStable(tr.cases, func(i, j int) bool { return tr.cases[i].at.Before(tr.cases[j].at) })
	start := tr.cases[0].at.Add(-48 * time.Hour)
	if err := git(start, "init", "-q"); err != nil {
		return 0, err
	}
	var writes []simWrite
	commits := map[string]int{}
	met := map[string]bool{}
	for _, c := range tr.cases {
		p := filepath.Join(dir, c.Rel)
		// Only the first commit of a file has a base on disk beforehand:
		// a later one's base is what the first wrote.
		first := !met[p]
		met[p] = true
		if first && c.BaseFile != "" {
			body, err := os.ReadFile(c.BaseFile)
			if err != nil {
				return 0, err
			}
			if err := put(p, body, start); err != nil {
				return 0, err
			}
		}
		body, err := os.ReadFile(c.TruthFile)
		if err != nil {
			return 0, err
		}
		i, ok := commits[c.Commit]
		if !ok {
			i = len(writes)
			commits[c.Commit] = i
			writes = append(writes, simWrite{at: c.at, files: map[string][]byte{}, commit: true})
		}
		writes[i].files[p] = body
	}
	if err := git(start, "add", "-A", "-f"); err != nil {
		return 0, err
	}
	if err := git(start, "commit", "-q", "--allow-empty", "-m", "base"); err != nil {
		return 0, err
	}
	if lost {
		for i, n := 0, len(writes); i < n; i++ {
			over := simWrite{files: map[string][]byte{}}
			for _, c := range tr.calls {
				if c.After(writes[i].at.Add(500 * time.Millisecond)) {
					over.at = c
					break
				}
			}
			if over.at.IsZero() {
				continue
			}
			for p := range writes[i].files {
				over.files[p] = []byte(fmt.Sprintf("a later edit %d of %s\n", i, p))
			}
			writes = append(writes, over)
		}
		sort.SliceStable(writes, func(i, j int) bool { return writes[i].at.Before(writes[j].at) })
	}

	var clock time.Time
	s := &Scanner{db: store, policy: policy, limits: Limits{MaxFile: 1 << 20, MaxNew: 256 << 20},
		Now:        func() time.Time { return clock },
		ChangeTime: func(p string, _ os.FileInfo) time.Time { return changed[p] }}
	scan := func(at time.Time) error {
		clock = at
		scans++
		_, err := s.Scan(context.Background(), tree{path: dir, git: true}, nil)
		return err
	}
	// Between two writes only the first scan and the last can say
	// anything new, so the ones between are left out.
	times := scanTimes(tr.touches, lag)
	for i := 0; ; i++ {
		var in []time.Time
		for len(times) > 0 && (i == len(writes) || times[0].Before(writes[i].at)) {
			in, times = append(in, times[0]), times[1:]
		}
		if len(in) > 0 && i > 0 {
			if err := scan(in[0]); err != nil {
				return scans, err
			}
		}
		if len(in) > 1 || i == 0 && len(in) > 0 {
			if err := scan(in[len(in)-1]); err != nil {
				return scans, err
			}
		}
		if i == len(writes) {
			return scans, nil
		}
		w := writes[i]
		for p, body := range w.files {
			if err := put(p, body, w.at); err != nil {
				return scans, err
			}
		}
		if w.commit {
			if err := git(w.at, "add", "-A", "-f"); err != nil {
				return scans, err
			}
			if err := git(w.at, "commit", "-q", "--allow-empty", "-m", "work"); err != nil {
				return scans, err
			}
		}
	}
}
