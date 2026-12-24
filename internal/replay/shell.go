// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"path/filepath"
	"regexp"
	"strings"
)

// ShellScan is a heuristic for finding paths worth snapshotting. It cannot
// prove absence of writes. Only a small literal subset of shell syntax can
// be trusted by replay. Everything else may change even an unnamed file.

// HeredocWrite is a file write whose content is spelled out in a command.
type HeredocWrite struct {
	Path    string // absolute
	Content string
	Append  bool
}

var (
	// cat > path <<'EOF'   or   cat <<'EOF' > path
	heredocA = regexp.MustCompile(`^(.*?)\bcat\s*(>>?)\s*(\S+)\s*<<\s*(?:'(\w+)'|"(\w+)")\s*$`)
	heredocB = regexp.MustCompile(`^(.*?)\bcat\s*<<\s*(?:'(\w+)'|"(\w+)")\s*(>>?)\s*(\S+)\s*$`)
	// any heredoc opener, quoted or not
	heredocAny    = regexp.MustCompile(`<<-?\s*['"]?(\w+)['"]?`)
	cdPrefix      = regexp.MustCompile(`^\s*cd\s+([a-zA-Z0-9_./-]+)\s*&&\s*$`)
	mkdirPrefix   = regexp.MustCompile(`^\s*mkdir -p /[a-zA-Z0-9_./-]+\s*&&\s*$`)
	literalTarget = regexp.MustCompile(`^[a-zA-Z0-9_./-]+$`)
)

// HeredocWrites returns the writes in cmd that are certain: `cat` with a
// quoted delimiter (so the shell expands nothing) redirected to a path
// that is absolute, or relative to a `cd <absolute> &&` on the same line.
// Everything else is left to ShellTouches.
func HeredocWrites(cmd string) []HeredocWrite {
	lines := strings.Split(strings.TrimSuffix(cmd, "\n"), "\n")
	if len(lines) < 2 {
		return nil
	}
	var prefix, redir, target, delim string
	if m := heredocA.FindStringSubmatch(lines[0]); m != nil {
		prefix, redir, target, delim = m[1], m[2], m[3], m[4]+m[5]
	} else if m := heredocB.FindStringSubmatch(lines[0]); m != nil {
		prefix, delim, redir, target = m[1], m[2]+m[3], m[4], m[5]
	} else {
		return nil
	}
	path, ok := certainPath(prefix, target)
	if !ok || lines[len(lines)-1] != delim {
		return nil
	}
	var body strings.Builder
	for _, line := range lines[1 : len(lines)-1] {
		if line == delim {
			return nil
		}
		body.WriteString(line)
		body.WriteByte('\n')
	}
	return []HeredocWrite{{Path: path, Content: body.String(), Append: redir == ">>"}}
}

// certainPath resolves a redirect target only when the command itself
// fixes where it points.
func certainPath(prefix, target string) (string, bool) {
	if !literalTarget.MatchString(target) || strings.Contains(target, "..") {
		return "", false
	}
	if filepath.IsAbs(target) && (strings.TrimSpace(prefix) == "" || mkdirPrefix.MatchString(prefix) || cdPrefix.MatchString(prefix)) {
		return filepath.Clean(target), true
	}
	if m := cdPrefix.FindStringSubmatch(prefix); m != nil {
		dir := strings.Trim(m[1], `"'`)
		if filepath.IsAbs(dir) && !strings.Contains(dir, "..") {
			return filepath.Clean(filepath.Join(dir, target)), true
		}
	}
	return "", false
}

// stripHeredocs removes heredoc bodies so the rest can be read as
// commands. A body fed to `cat` or `tee` is data. A body fed to anything
// else (python3 - <<'E', bash <<EOF) is a script, which can write to any
// file it names; those are returned so they can be searched.
func stripHeredocs(cmd string) (stripped string, scripts []string) {
	lines := strings.Split(cmd, "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		opener := lines[i]
		out = append(out, opener)
		for _, m := range heredocAny.FindAllStringSubmatch(opener, -1) {
			for j := i + 1; j < len(lines); j++ {
				if strings.TrimSpace(lines[j]) == m[1] {
					if !heredocData.MatchString(opener) {
						scripts = append(scripts, strings.Join(lines[i+1:j], "\n"))
					}
					i = j
					break
				}
			}
		}
	}
	return strings.Join(out, "\n"), scripts
}

// heredocData matches an opener line whose heredoc is plain data.
var heredocData = regexp.MustCompile(`\b(cat|tee)\b[^|;&]*<<`)

// readOnlyCommands never change a file they are given.
var readOnlyCommands = map[string]bool{
	"cat": true, "head": true, "tail": true, "grep": true, "rg": true, "egrep": true, "fgrep": true,
	"wc": true, "ls": true, "eza": true, "stat": true, "file": true, "du": true, "df": true,
	"diff": true, "cmp": true, "sha256sum": true, "shasum": true, "md5": true, "md5sum": true,
	"echo": true, "printf": true, "test": true, "[": true, "[[": true, "cd": true, "pwd": true,
	"jq": true, "sort": true, "uniq": true, "cut": true, "tr": true, "nl": true, "less": true,
	"bat": true, "tree": true, "which": true, "true": true, "false": true, "date": true,
	"basename": true, "dirname": true, "realpath": true, "readlink": true, "xxd": true,
	"hexdump": true, "od": true, "strings": true, "column": true, "sleep": true, "exit": true,
	"time": true, "plutil": true, "set": true, "export": true, "if": true, "then": true,
	"else": true, "fi": true, "for": true, "do": true, "done": true, "while": true,
}

// gitReadOnly are git subcommands that leave work-tree files alone.
var gitReadOnly = map[string]bool{
	"log": true, "show": true, "diff": true, "status": true, "blame": true, "add": true,
	"commit": true, "push": true, "fetch": true, "rev-parse": true, "ls-files": true,
	"cat-file": true, "grep": true, "branch": true, "tag": true, "remote": true,
	"config": true, "describe": true, "merge-base": true, "rev-list": true,
	"check-ignore": true, "diff-tree": true, "show-ref": true, "reflog": true,
	"ls-tree": true, "shortlog": true, "name-rev": true, "for-each-ref": true,
	"symbolic-ref": true, "count-objects": true, "fsck": true, "ls-remote": true,
	"diff-index": true, "diff-files": true, "update-index": true, "hash-object": true,
	"var": true, "version": true, "help": true, "bundle": true, "notes": true,
}

// gitTreeWide are git subcommands that can rewrite any tracked file in
// the work tree without naming it.
var gitTreeWide = map[string]bool{
	"checkout": true, "switch": true, "reset": true, "stash": true, "merge": true,
	"rebase": true, "pull": true, "cherry-pick": true, "revert": true, "clean": true,
	"restore": true, "apply": true, "am": true, "bisect": true,
}

// treeWideCommand reports whether the segment is a program that can
// rewrite files under the directory it runs in without naming them: a
// git command that moves the work tree, a formatter, a fixer, a
// generator. The list is what has been seen to do so; a program not on
// it is not thereby safe, which is why a rebuild with no recorded
// evidence is never called complete on that ground alone.
func (s segment) treeWideCommand() (what, dir string, ok bool) {
	name, args := s.command()
	sub := ""
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			sub = a
			break
		}
	}
	has := func(flags ...string) bool {
		for _, a := range args {
			for _, f := range flags {
				if a == f {
					return true
				}
			}
		}
		return false
	}
	switch name {
	case "git":
		gsub, gdir := gitSub(args)
		return "git " + gsub, gdir, gitTreeWide[gsub]
	case "cargo":
		return "cargo " + sub, "", sub == "fmt" || sub == "fix" || sub == "clippy" && has("--fix")
	case "go":
		return "go " + sub, "", sub == "fmt" || sub == "generate" || sub == "mod" || sub == "get" || sub == "work"
	case "gofmt", "goimports":
		return name + " -w", "", has("-w")
	case "prettier":
		return name + " --write", "", has("--write", "-w")
	case "eslint", "biome", "ruff", "clang-tidy":
		return name, "", has("--fix", "--write", "format") || sub == "format"
	case "black", "swiftformat", "rustfmt", "dotnet", "npm", "pnpm", "yarn", "bun", "patch":
		return name, "", true
	case "clang-format":
		return name + " -i", "", has("-i")
	}
	return "", "", false
}

// segment is one simple command of a command line.
type segment struct {
	words    []string
	redirect bool // writes to a file other than /dev/null
}

// segments splits a command into simple commands at ; && || | and
// newlines, outside quotes, and notes output redirection. It is a
// reader, not a shell: anything it cannot follow comes out as a segment
// whose first word is not a known read-only command, which is the safe
// direction.
func segments(cmd string) []segment {
	var segs []segment
	var cur segment
	var word strings.Builder
	inWord := false
	flushWord := func() {
		if inWord {
			cur.words = append(cur.words, word.String())
			word.Reset()
			inWord = false
		}
	}
	flushSeg := func() {
		flushWord()
		if len(cur.words) > 0 || cur.redirect {
			segs = append(segs, cur)
		}
		cur = segment{}
	}
	rs := []rune(cmd)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case c == '\'':
			inWord = true
			for i++; i < len(rs) && rs[i] != '\''; i++ {
				word.WriteRune(rs[i])
			}
		case c == '"':
			inWord = true
			for i++; i < len(rs) && rs[i] != '"'; i++ {
				if rs[i] == '\\' && i+1 < len(rs) {
					i++
				}
				word.WriteRune(rs[i])
			}
		case c == '\\' && i+1 < len(rs):
			i++
			if rs[i] != '\n' {
				inWord = true
				word.WriteRune(rs[i])
			}
		case c == '\n' || c == ';':
			flushSeg()
		case c == '&' && i+1 < len(rs) && rs[i+1] == '&':
			i++
			flushSeg()
		case c == '|':
			if i+1 < len(rs) && rs[i+1] == '|' {
				i++
			}
			flushSeg()
		case c == '>':
			// fd duplication (2>&1, >&2) is not a file write
			if i+1 < len(rs) && rs[i+1] == '&' {
				i++
				for i+1 < len(rs) && (rs[i+1] >= '0' && rs[i+1] <= '9' || rs[i+1] == '-') {
					i++
				}
				// drop a leading fd number collected as a word
				if inWord && isDigits(word.String()) {
					word.Reset()
					inWord = false
				}
				continue
			}
			if inWord && isDigits(word.String()) {
				word.Reset()
				inWord = false
			}
			flushWord()
			if i+1 < len(rs) && rs[i+1] == '>' {
				i++
			}
			j := i + 1
			for j < len(rs) && (rs[j] == ' ' || rs[j] == '\t') {
				j++
			}
			k := j
			for k < len(rs) && !strings.ContainsRune(" \t\n;|&", rs[k]) {
				k++
			}
			target := strings.Trim(string(rs[j:k]), `"'`)
			if target != "/dev/null" {
				cur.redirect = true
				cur.words = append(cur.words, target)
			}
			i = k - 1
		case c == ' ' || c == '\t':
			flushWord()
		case c == '(' || c == ')' || c == '{' || c == '}':
			flushWord()
		default:
			inWord = true
			word.WriteRune(c)
		}
	}
	flushSeg()
	return segs
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// command returns the segment's command name and its arguments, past
// any leading VAR=value assignments and common wrappers.
func (s segment) command() (string, []string) {
	w := s.words
	for len(w) > 0 && (strings.Contains(w[0], "=") && !strings.HasPrefix(w[0], "-") && !strings.Contains(w[0], "/") ||
		w[0] == "sudo" || w[0] == "command" || w[0] == "env" || w[0] == "nice" || w[0] == "timeout" && len(w) > 1) {
		if w[0] == "timeout" {
			w = w[1:]
		}
		w = w[1:]
	}
	if len(w) == 0 {
		return "", nil
	}
	return filepath.Base(w[0]), w[1:]
}

// readOnly reports whether the segment plainly cannot change a file.
func (s segment) readOnly() bool {
	if s.redirect {
		return false
	}
	name, args := s.command()
	switch name {
	case "":
		return true
	case "git":
		sub, _ := gitSub(args)
		return gitReadOnly[sub]
	case "sed":
		for _, a := range args {
			if strings.HasPrefix(a, "-i") || a == "--in-place" || strings.HasPrefix(a, "--in-place=") {
				return false
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "i") {
				return false
			}
		}
		return true
	case "awk", "gawk":
		for _, a := range args {
			if strings.Contains(a, ">") {
				return false
			}
		}
		return true
	case "find":
		for _, a := range args {
			if a == "-delete" || a == "-exec" || a == "-execdir" || a == "-ok" {
				return false
			}
		}
		return true
	case "gofmt":
		for _, a := range args {
			if a == "-w" {
				return false
			}
		}
		return true
	case "go":
		return len(args) > 0 && (args[0] == "build" || args[0] == "test" || args[0] == "vet" || args[0] == "list" || args[0] == "version" || args[0] == "env" && len(args) == 1)
	}
	return readOnlyCommands[name]
}

// gitSub returns the git subcommand and the -C directory, if any.
func gitSub(args []string) (sub, dir string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-C" && i+1 < len(args):
			dir = args[i+1]
			i++
		case a == "-c" && i+1 < len(args):
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a, dir
		}
	}
	return "", dir
}

// ShellTouch says how a command may have changed a file.
type ShellTouch struct {
	// Named: a command that is not plainly read-only names the file.
	Named bool
	// TreeWide: a git command that rewrites the work tree ran in a
	// directory the file is under.
	TreeWide bool
	What     string // the command word, for the report: "sed", "git checkout"
}

// ShellScan reads one command once, for use against many paths.
type ShellScan struct {
	segs    []segment
	scripts []string // heredoc bodies run as scripts
	cd      string   // directory of the last `cd <absolute>` in the command
	dirs    []string // every directory the command may be running in
}

// ScanShell prepares cmd. dirs are the directories it may be running in
// (the session's directory, the last `cd` seen in the session); they may
// be empty or stale. More candidates only widen what counts as possibly
// rewritten.
func ScanShell(cmd string, dirs ...string) *ShellScan {
	stripped, scripts := stripHeredocs(cmd)
	s := &ShellScan{segs: segments(stripped), scripts: scripts}
	for _, seg := range s.segs {
		if name, args := seg.command(); name == "cd" && len(args) == 1 && filepath.IsAbs(args[0]) {
			s.cd = filepath.Clean(args[0])
		}
	}
	if s.cd != "" {
		s.dirs = []string{s.cd}
	} else {
		for _, d := range dirs {
			if d != "" && filepath.IsAbs(d) {
				s.dirs = append(s.dirs, filepath.Clean(d))
			}
		}
	}
	return s
}

// LastCD is the absolute directory the command last changed to, if any.
func (s *ShellScan) LastCD() string { return s.cd }

// TreeWide reports whether any part of the command can rewrite files it
// does not name.
func (s *ShellScan) TreeWide() bool {
	for _, seg := range s.segs {
		if _, _, ok := seg.treeWideCommand(); ok {
			return true
		}
	}
	return false
}

// Mutating reports whether any part of the command could change a file.
func (s *ShellScan) Mutating() bool {
	if len(s.scripts) > 0 {
		return true
	}
	for _, seg := range s.segs {
		if !seg.readOnly() {
			return true
		}
	}
	return false
}

// Touches reports whether the command may have changed path.
func (s *ShellScan) Touches(path string) ShellTouch {
	base := filepath.Base(path)
	var t ShellTouch
	for _, body := range s.scripts {
		if mentions(body, path, base) {
			t.Named, t.What = true, "inline script"
			break
		}
	}
	for _, seg := range s.segs {
		if seg.readOnly() {
			continue
		}
		name, args := seg.command()
		if what, dir, ok := seg.treeWideCommand(); ok {
			where := s.dirs
			if dir != "" {
				where = []string{dir}
			}
			for _, d := range where {
				if filepath.IsAbs(d) && under(path, d) {
					t.TreeWide = true
					t.What = what
				}
			}
		}
		for _, w := range seg.words {
			if mentions(w, path, base) {
				if !t.Named || t.What == "" {
					t.What = name
					if name == "git" {
						sub, _ := gitSub(args)
						t.What = "git " + sub
					}
				}
				t.Named = true
				break
			}
		}
	}
	return t
}

// WritersNaming counts the parts of the command that name path and are
// not plainly read-only. A heredoc write counts as one, so a command
// whose only writer for the file is that heredoc returns 1.
func (s *ShellScan) WritersNaming(path string) int {
	base := filepath.Base(path)
	n := 0
	for _, body := range s.scripts {
		if mentions(body, path, base) {
			n++
		}
	}
	for _, seg := range s.segs {
		if seg.readOnly() {
			continue
		}
		for _, w := range seg.words {
			if mentions(w, path, base) {
				n++
				break
			}
		}
	}
	return n
}

func under(path, dir string) bool {
	dir = filepath.Clean(dir)
	return strings.HasPrefix(path, dir+string(filepath.Separator))
}

// mentions reports whether text (a shell word, or a script body) refers
// to the file. A bare base name counts, because the directory the
// command ran in is not known. A name with directories in front of it
// counts only when those directories are the file's own, so a command
// on some other main.go does not cast doubt on this one.
func mentions(text, path, base string) bool {
	idx := 0
	for {
		i := strings.Index(text[idx:], base)
		if i < 0 {
			return false
		}
		i += idx
		end := i + len(base)
		idx = end
		if end < len(text) && isNameChar(text[end]) {
			continue
		}
		start := i
		for start > 0 && (isNameChar(text[start-1]) || text[start-1] == '/') {
			start--
		}
		tok := text[start:end]
		if start < i && text[i-1] != '/' {
			continue // base is the tail of a longer name
		}
		if start > 0 && (text[start-1] == '$' || text[start-1] == '}' || text[start-1] == ')' || text[start-1] == '~') {
			// $DIR/name, ${DIR}/name, $(cmd)/name, ~/name: the directory
			// is not spelled out, so it may be the file's.
			return true
		}
		for strings.HasPrefix(tok, "./") {
			tok = tok[2:]
		}
		switch {
		case tok == base:
			return true
		case strings.HasPrefix(tok, "/"):
			if filepath.Clean(tok) == path {
				return true
			}
		case strings.HasPrefix(tok, "../"):
			return true // cannot resolve; assume it may be the file
		default:
			if strings.HasSuffix(path, "/"+tok) {
				return true
			}
		}
	}
}

func isNameChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.'
}

// NamedPaths returns the absolute paths the command's writing parts name:
// words that are absolute paths, or relative paths under a leading
// `cd <absolute>` or the session directory. It is the list a recorder
// would snapshot after the command ran. Inline scripts are not parsed.
func (s *ShellScan) NamedPaths() []string {
	dir := ""
	if len(s.dirs) > 0 {
		dir = s.dirs[0]
	}
	seen := map[string]bool{}
	var out []string
	for _, seg := range s.segs {
		if seg.readOnly() {
			continue
		}
		_, args := seg.command()
		for _, w := range args {
			if w == "" || strings.HasPrefix(w, "-") || strings.ContainsAny(w, "$`*?{}()<>|;&=\n ") {
				continue
			}
			p := w
			if !filepath.IsAbs(p) {
				if dir == "" || !filepath.IsAbs(dir) || !strings.ContainsAny(p, "/.") {
					continue
				}
				p = filepath.Join(dir, p)
			}
			p = filepath.Clean(p)
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// plainInspection recognises only literal, non-writing pipelines. Shell
// expansion, redirection, hooks, builds and arbitrary programs are unknown.
// A literal substitution with one explicit absolute target cannot run
// another program or write a second file via sed's w command.
var singleSubstitution = regexp.MustCompile(`^sed -i '' 's/[a-zA-Z0-9_=.-]+/[a-zA-Z0-9_=.-]*/g?' (/[a-zA-Z0-9_./-]+)$`)

var inspectionSyntax = regexp.MustCompile(`^[a-zA-Z0-9_./= :\t,|&-]+$`)
var inspectionSeparator = regexp.MustCompile(`&&|\|\|?\s*`)

func plainInspection(cmd string) bool {
	if !inspectionSyntax.MatchString(cmd) || strings.Contains(strings.ReplaceAll(cmd, "&&", ""), "&") {
		return false
	}
	for _, part := range inspectionSeparator.Split(cmd, -1) {
		w := strings.Fields(part)
		if len(w) == 0 {
			return false
		}
		switch w[0] {
		case "cat", "wc", "head", "tail", "pwd", "ls", "grep", "echo", "true", "false":
		case "git":
			if len(w) > 2 && w[1] == "-C" {
				w = w[2:]
			}
			if len(w) != 2 || w[1] != "status" {
				return false
			}
		default:
			return false
		}
	}
	return true
}
