// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ResolvedClaudeHomes returns all Claude Code configuration home directories
// to index for userHome: the default ~/.claude home first, followed by any
// additional homes configured via Config.ClaudeHomes (with ~ expanded against
// userHome, cleaned, and deduplicated).
func (c Config) ResolvedClaudeHomes(userHome string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(raw string) {
		p := strings.TrimSpace(raw)
		if p == "" {
			return
		}
		if userHome != "" {
			switch {
			case p == "~":
				p = userHome
			case strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`):
				p = filepath.Join(userHome, p[2:])
			}
		}
		p = filepath.Clean(p)
		if seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	if userHome != "" {
		add(filepath.Join(userHome, ".claude"))
	}
	for _, h := range c.ClaudeHomes {
		add(h)
	}
	return out
}

// claudeJSONProfile reads only the non-secret account email from Claude Code's
// .claude.json file.
type claudeJSONProfile struct {
	OAuthAccount *struct {
		EmailAddress string `json:"emailAddress"`
	} `json:"oauthAccount"`
}

// claudeHomeProfilePaths returns the candidate .claude.json paths that may
// hold oauthAccount.emailAddress for claudeHome, in priority order:
//  1. <claudeHome>/.claude.json (used by CLAUDE_CONFIG_DIR homes like ~/.claude_canticode)
//  2. <parent>/.claude.json when claudeHome's basename is ".claude" (used by the
//     default ~/.claude login, whose account metadata lives in ~/.claude.json).
func claudeHomeProfilePaths(claudeHome string) []string {
	clean := filepath.Clean(claudeHome)
	if clean == "" || clean == "." {
		return nil
	}
	paths := []string{filepath.Join(clean, ".claude.json")}
	if filepath.Base(clean) == ".claude" {
		parent := filepath.Dir(clean)
		if parent != "" && parent != clean {
			paths = append(paths, filepath.Join(parent, ".claude.json"))
		}
	}
	return paths
}

// ClaudeHomeAccountEmail returns the account email address exposed by a Claude
// Code home's credentials/profile file, or "" if unavailable.
func ClaudeHomeAccountEmail(claudeHome string) string {
	for _, p := range claudeHomeProfilePaths(claudeHome) {
		if email := readClaudeJSONEmail(p); email != "" {
			return email
		}
	}
	return ""
}

func readClaudeJSONEmail(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var prof claudeJSONProfile
	if err := json.Unmarshal(data, &prof); err != nil || prof.OAuthAccount == nil {
		return ""
	}
	return strings.TrimSpace(prof.OAuthAccount.EmailAddress)
}

type cachedClaudeEmail struct {
	path  string
	mtime time.Time
	size  int64
	email string
}

// claudeHomeEmail returns the account email for claudeHome, caching the parsed
// result by profile-file (path, mtime, size) so ingest does not re-parse
// .claude.json on every transcript append.
func (s *Store) claudeHomeEmail(claudeHome string) string {
	paths := claudeHomeProfilePaths(claudeHome)
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		s.rootsMu.RLock()
		ce, ok := s.claudeEmailCache[p]
		s.rootsMu.RUnlock()
		if ok && ce.size == info.Size() && ce.mtime.Equal(info.ModTime()) {
			if ce.email != "" {
				return ce.email
			}
			continue
		}
		email := readClaudeJSONEmail(p)
		s.rootsMu.Lock()
		if s.claudeEmailCache == nil {
			s.claudeEmailCache = make(map[string]cachedClaudeEmail)
		}
		s.claudeEmailCache[p] = cachedClaudeEmail{
			path:  p,
			mtime: info.ModTime(),
			size:  info.Size(),
			email: email,
		}
		s.rootsMu.Unlock()
		if email != "" {
			return email
		}
	}
	return ""
}

// SetClaudeHomes configures the Claude Code home directories indexed by this
// store (e.g. ~/.claude, ~/.claude_canticode). Pass Config.ResolvedClaudeHomes.
// Each home contributes projects/, skills/, global CLAUDE.md, file-history/,
// and per-project memory/.
func (s *Store) SetClaudeHomes(homes []string) {
	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()
	if len(homes) == 0 {
		s.claudeHomes = nil
		return
	}
	seen := make(map[string]bool, len(homes))
	clean := make([]string, 0, len(homes))
	for _, h := range homes {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		h = filepath.Clean(h)
		if seen[h] {
			continue
		}
		seen[h] = true
		clean = append(clean, h)
	}
	s.claudeHomes = clean
}

// claudeHomesList returns the configured Claude Code homes. When SetClaudeHomes
// has not been called, it falls back to the home inferred from s.projectDir (if
// it ends in "projects") or ~/.claude via EffectiveHome().
func (s *Store) claudeHomesList() []string {
	s.rootsMu.RLock()
	configured := append([]string(nil), s.claudeHomes...)
	s.rootsMu.RUnlock()
	if len(configured) > 0 {
		return configured
	}
	if s.projectDir != "" && filepath.Base(filepath.Clean(s.projectDir)) == "projects" {
		return []string{filepath.Dir(filepath.Clean(s.projectDir))}
	}
	if home, err := EffectiveHome(); err == nil && home != "" {
		return []string{filepath.Join(home, ".claude")}
	}
	return nil
}

// claudeProjectDirs returns every local Claude home's projects/ directory,
// always starting with s.projectDir (if non-empty) and deduplicated. Does not
// include extra_project_dirs.
func (s *Store) claudeProjectDirs() []string {
	s.rootsMu.RLock()
	configured := append([]string(nil), s.claudeHomes...)
	s.rootsMu.RUnlock()

	var dirs []string
	seen := map[string]bool{}
	add := func(d string) {
		if d == "" {
			return
		}
		c := filepath.Clean(d)
		if seen[c] {
			return
		}
		seen[c] = true
		dirs = append(dirs, c)
	}
	add(s.projectDir)
	for _, h := range configured {
		add(filepath.Join(h, "projects"))
	}
	return dirs
}

// skillsDirs returns the skills/ directory for every configured Claude home.
func (s *Store) skillsDirs() []string {
	homes := s.claudeHomesList()
	out := make([]string, 0, len(homes))
	seen := make(map[string]bool, len(homes))
	for _, h := range homes {
		d := filepath.Join(h, "skills")
		if seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	return out
}

// claudeHomeForTranscript resolves which configured Claude home owns the
// transcript at path and returns (claudeHome, accountEmail). Transcripts from
// extra_project_dirs or non-Claude roots return ("", "").
func (s *Store) claudeHomeForTranscript(path string) (string, string) {
	if path == "" {
		return "", ""
	}
	cleanPath := filepath.Clean(path)
	resolvedPath := cleanPath
	if rp, err := filepath.EvalSymlinks(cleanPath); err == nil {
		resolvedPath = rp
	}

	type candidate struct {
		projDir  string
		resolved string
		home     string
	}
	homes := s.claudeHomesList()
	cands := make([]candidate, 0, len(homes))
	for _, h := range homes {
		pd := filepath.Clean(filepath.Join(h, "projects"))
		rpd := pd
		if rp, err := filepath.EvalSymlinks(pd); err == nil {
			rpd = rp
		}
		cands = append(cands, candidate{projDir: pd, resolved: rpd, home: h})
	}
	// Longest prefix wins in case one home nests under another.
	sort.SliceStable(cands, func(i, j int) bool {
		return len(cands[i].projDir) > len(cands[j].projDir)
	})
	for _, c := range cands {
		if pathUnderDir(cleanPath, c.projDir) || pathUnderDir(resolvedPath, c.resolved) {
			return c.home, s.claudeHomeEmail(c.home)
		}
	}
	return "", ""
}

func pathUnderDir(path, dir string) bool {
	if dir == "" {
		return false
	}
	sep := string(filepath.Separator)
	return strings.HasPrefix(path, dir+sep)
}

func isUnderAnyDir(path string, dirs []string) bool {
	if path == "" {
		return false
	}
	cleanPath := filepath.Clean(path)
	resolvedPath := cleanPath
	if rp, err := filepath.EvalSymlinks(cleanPath); err == nil {
		resolvedPath = rp
	}
	for _, d := range dirs {
		if d == "" {
			continue
		}
		cd := filepath.Clean(d)
		if pathUnderDir(cleanPath, cd) {
			return true
		}
		if rd, err := filepath.EvalSymlinks(cd); err == nil && pathUnderDir(resolvedPath, rd) {
			return true
		}
	}
	return false
}

// claudeConfigRepoLabel returns the claude_configs.repo tag for a Claude
// home's global CLAUDE.md: "global" for the default ~/.claude home, and
// "global:<basename>" for additional homes (e.g. "global:.claude_canticode").
func claudeConfigRepoLabel(claudeHome, defaultHome string) string {
	clean := filepath.Clean(claudeHome)
	if defaultHome != "" && clean == filepath.Clean(defaultHome) {
		return "global"
	}
	if filepath.Base(clean) == ".claude" {
		return "global"
	}
	return "global:" + filepath.Base(clean)
}
