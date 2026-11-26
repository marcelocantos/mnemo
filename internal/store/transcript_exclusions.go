// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"path/filepath"
	"strings"
)

type transcriptExclusionRule struct {
	pattern *MnemoIgnore
	encoded *MnemoIgnore
	negate  bool
}

// transcriptExclusionMatcher shares the vault's glob grammar, but reads
// only transcript_exclusions in config. No .mnemoignore file is consulted.
type transcriptExclusionMatcher struct{ rules []transcriptExclusionRule }

func loadTranscriptExclusions() (*transcriptExclusionMatcher, error) {
	home, err := EffectiveHome()
	if err != nil {
		return nil, err
	}
	// No peer/plugin validation is needed to read globs. Ingest calls
	// this for every file, so avoid unrelated certificate and path probes.
	cfg, err := loadConfigFrom(filepath.Join(home, ".mnemo", "config.json"))
	if err != nil {
		return nil, err
	}
	m := &transcriptExclusionMatcher{}
	for _, line := range cfg.TranscriptExclusions {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		r := transcriptExclusionRule{negate: strings.HasPrefix(line, "!")}
		line = strings.TrimPrefix(line, "!")
		if strings.HasPrefix(line, "~/") {
			line = filepath.ToSlash(home) + line[1:]
		}
		line = strings.ReplaceAll(line, `\`, "/")
		if strings.HasSuffix(line, "/") {
			line += "**"
		}
		r.pattern = parseMnemoIgnore(line)
		if strings.Contains(line, "/") {
			// Compare with the encoded basename, never attempt to reverse
			// the lossy encoding of '/' and '.' into '-'.
			r.encoded = parseMnemoIgnore(encodeClaudeProjectDir(line))
		}
		m.rules = append(m.rules, r)
	}
	return m, nil
}

func (m *transcriptExclusionMatcher) Match(path, cwd string) bool {
	if m == nil {
		return false
	}
	path = strings.ReplaceAll(path, `\`, "/")
	cwd = strings.ReplaceAll(cwd, `\`, "/")
	parent := filepath.Base(filepath.Dir(path))
	excluded := false
	for _, r := range m.rules {
		if (path != "" && r.pattern.Match(path, false)) ||
			(cwd != "" && r.pattern.Match(cwd, true)) ||
			(r.encoded != nil && r.encoded.Match(parent, true)) {
			excluded = !r.negate
		}
	}
	return excluded
}

func (s *Store) noteTranscriptCWD(path, cwd string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cwd != "" {
		if s.transcriptCwds == nil {
			s.transcriptCwds = map[string]string{}
		}
		s.transcriptCwds[path] = cwd
	}
	return s.transcriptCwds[path]
}
