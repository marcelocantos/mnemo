// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"runtime"
	"testing"
)

// The shell reader knows POSIX paths only. On Windows no path in a
// command is absolute, so no write is attributed to a file from a command.
// Literal inspection commands (plainInspection) are still recognised there
// and cast no doubt; every other command counts as a possible writer.
func posixShellOnly(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX paths are not absolute on Windows")
	}
}

func TestHeredocWrites(t *testing.T) {
	posixShellOnly(t)
	cases := []struct {
		name, cmd string
		want      []HeredocWrite
	}{
		{"absolute", "cat > /tmp/x/a.txt <<'EOF'\none\ntwo\nEOF", []HeredocWrite{{Path: "/tmp/x/a.txt", Content: "one\ntwo\n"}}},
		{"append", "cat >> /tmp/x/a.txt <<'EOF'\nthree\nEOF\n", []HeredocWrite{{Path: "/tmp/x/a.txt", Content: "three\n", Append: true}}},
		{"delimiter first", "mkdir -p /tmp/x && cat <<\"E\" > /tmp/x/b.txt\nhi\nE", []HeredocWrite{{Path: "/tmp/x/b.txt", Content: "hi\n"}}},
		{"cd then relative", "cd /repo/sub && cat > notes.md <<'EOF'\nn\nEOF", []HeredocWrite{{Path: "/repo/sub/notes.md", Content: "n\n"}}},
		{"empty body", "cat > /tmp/x/e <<'EOF'\nEOF", []HeredocWrite{{Path: "/tmp/x/e", Content: ""}}},
		// The shell would expand $HOME in an unquoted heredoc: content unknown.
		{"unquoted delimiter", "cat > /tmp/x/a.txt <<EOF\n$HOME\nEOF", nil},
		// Where a bare relative path points depends on earlier commands.
		{"relative, no cd", "cat > notes.md <<'EOF'\nn\nEOF", nil},
		{"variable in path", "cat > $OUT/a.txt <<'EOF'\nn\nEOF", nil},
		{"unterminated", "cat > /tmp/x/a.txt <<'EOF'\none", nil},
	}
	for _, c := range cases {
		got := HeredocWrites(c.cmd)
		if len(got) != len(c.want) {
			t.Errorf("%s: got %+v want %+v", c.name, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: got %+v want %+v", c.name, got[i], c.want[i])
			}
		}
	}
}

func TestShellTouches(t *testing.T) {
	posixShellOnly(t)
	const path = "/repo/cmd/main.go"
	cases := []struct {
		name, cmd, cwd  string
		named, treeWide bool
	}{
		{"read-only cat", "cat /repo/cmd/main.go", "", false, false},
		{"sed print", "sed -n '1,20p' cmd/main.go | head -5", "", false, false},
		{"grep to stderr dup", "grep -n foo main.go 2>&1", "", false, false},
		{"discarded output", "wc -l main.go > /dev/null", "", false, false},
		{"git read-only", "git -C /repo log --oneline -- cmd/main.go && git -C /repo add cmd/main.go && git -C /repo commit -m x", "", false, false},
		{"go test", "cd /repo && go test ./cmd/... -run main.go", "", false, false},

		{"sed in place", "sed -i '' 's/a/b/' /repo/cmd/main.go", "", true, false},
		{"redirect onto it", "grep -v x other.txt > /repo/cmd/main.go", "", true, false},
		{"redirect, relative", "cd /repo && gofmt cmd/main.go > cmd/main.go", "", true, false},
		{"unknown program", "prettier --write main.go", "", true, false},
		{"move", "mv /tmp/new.go /repo/cmd/main.go", "", true, false},
		{"inline script", "python3 - <<'E'\np='cmd/main.go'\nopen(p,'w').write('x')\nE", "", true, false},
		{"script after and", "true && python3 -c \"open('main.go','w')\"", "", true, false},
		{"git restore of the file", "git -C /repo checkout -- cmd/main.go", "", true, true},

		// Seen 2026-12-24: sed -i on $S/live.cjs after a heredoc wrote it.
		{"variable directory", "S=/repo/cmd; sed -i.bak 's/a/b/' $S/main.go", "", true, false},
		{"braced variable directory", "sed -i '' 's/a/b/' \"${ROOT}/cmd/main.go\"", "", true, false},
		{"home-relative", "sed -i '' 's/a/b/' ~/proj/cmd/main.go", "", true, false},

		{"another main.go", "sed -i '' 's/a/b/' internal/other/main.go", "", false, false},
		{"another absolute", "rm /elsewhere/cmd/main.go", "", false, false},
		{"longer name", "rm notmain.go main.go.bak", "", false, false},
		{"heredoc data naming it", "cat > /tmp/notes.txt <<'EOF'\nsee cmd/main.go\nEOF", "", false, false},

		{"tree-wide by -C", "git -C /repo reset --hard HEAD~1", "", false, true},
		{"tree-wide by cd", "cd /repo && git stash", "", false, true},
		{"tree-wide by session cwd", "git rebase origin/master", "/repo", false, true},
		{"tree-wide elsewhere", "git -C /other checkout main", "/repo", false, false},
		{"git commit is not tree-wide", "cd /repo && git commit -am x", "", false, false},
		// Seen 2026-12-24: cargo fmt re-wrapped a line after the last recorded edit.
		{"formatter names nothing", "cd /repo && cargo fmt && cargo test", "", false, true},
		{"gofmt over a directory", "gofmt -w .", "/repo", false, true},
		{"gofmt listing only", "gofmt -l .", "/repo", false, false},
		{"formatter elsewhere", "cd /other && cargo fmt", "/repo", false, false},
	}
	for _, c := range cases {
		got := ScanShell(c.cmd, c.cwd).Touches(path)
		if got.Named != c.named || got.TreeWide != c.treeWide {
			t.Errorf("%s: %q -> named=%v treeWide=%v (%s), want named=%v treeWide=%v",
				c.name, c.cmd, got.Named, got.TreeWide, got.What, c.named, c.treeWide)
		}
	}
}

func TestShellWritersNaming(t *testing.T) {
	posixShellOnly(t)
	const path = "/tmp/x/a.txt"
	if n := ScanShell("cat > /tmp/x/a.txt <<'EOF'\none\nEOF", "").WritersNaming(path); n != 1 {
		t.Errorf("heredoc alone: %d writers, want 1", n)
	}
	if n := ScanShell("cat > /tmp/x/a.txt <<'EOF'\none\nEOF\nsed -i '' 's/one/two/' /tmp/x/a.txt", "").WritersNaming(path); n != 2 {
		t.Errorf("heredoc then sed: %d writers, want 2", n)
	}
}

func TestNoSpeculativeShellWrites(t *testing.T) {
	for _, cmd := range []string{
		"false && cat > /tmp/x <<'E'\nwrong\nE",
		"cat > /tmp/x <<-'E'\n\twrong\nE",
		"cat > /tmp/x <<'E'\nwrong\nE\ntrue",
		"echo $(generate)", "go test ./...", "git commit -am update", "make", "python3 generate.py", "sort -o file file", "git -C ../other checkout branch",
	} {
		if plainInspection(cmd) || len(HeredocWrites(cmd)) != 0 {
			t.Errorf("trusted %q", cmd)
		}
	}
}
