// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Resolving a loose reference to a session (🎯T115 / 🎯T125).
//
// The premise is that people know what a conversation was about, or where
// it happened, but not its UUID — "the mnemo session about the WAL", "latest
// squz/yourworld", "that one from yesterday". Requiring an id first turns a
// one-step want into a two-step plan, so one field accepts all the forms
// people actually use and decides by content.

// SessionRef is a resolved session and the context needed to act on it.
type SessionRef struct {
	SessionID string `json:"session_id"`
	Repo      string `json:"repo,omitempty"`
	CWD       string `json:"cwd,omitempty"`
	// Source is the agent that produced the session: claude, codex, grok, cursor, omp.
	// Resume invocations differ per source, so callers must branch on it.
	Source  string `json:"source,omitempty"`
	LastMsg string `json:"last_msg,omitempty"`
	Topic   string `json:"topic,omitempty"`
	// Match is how the reference resolved: id, prefix, latest, or repo.
	// Callers use it to choose a body. An id or prefix is one transcript;
	// latest and repo are "the newest interactive session", whose default
	// body is the compacted view (🎯T115).
	Match string `json:"match,omitempty"`
}

const (
	sessionMatchID     = "id"
	sessionMatchPrefix = "prefix"
	sessionMatchLatest = "latest"
	sessionMatchRepo   = "repo"
)

// ResolveSessionRef turns a loose reference into exactly one session.
//
// Accepted forms, in the order they are tried:
//
//	"<exact id>"          that session, even when the id is "latest" or a repo name
//	""                    newest interactive session overall
//	"latest" / "recent"   same
//	"latest:<scope>"      newest interactive session in a repo, project, or path
//	"latest <scope>"      same, as people actually speak it
//	"<id prefix>"         that session, when the prefix matches one id
//	"<repo or path>"      newest interactive session whose repo, project, or cwd matches
//
// An id prefix matching several sessions is an error listing the
// candidates rather than an arbitrary pick — the one case where guessing
// would silently open the wrong conversation. A repo fragment matching
// several is not ambiguous: newest interactive wins, which is what
// "resume that project" means. Subagent, worktree, and ephemeral
// sessions are not candidates for that reading.
func (s *Store) ResolveSessionRef(ref string) (SessionRef, error) {
	ref = strings.TrimSpace(ref)

	// An exact id always wins, whatever it looks like — including the
	// reserved words and a repo of the same name. Do NOT gate this on a
	// shape heuristic: mnemo's ids are not all UUIDs — Codex rollouts are
	// `rollout-2026-06-20T20-10-47-<uuid>` — so any hex-shaped test
	// rejects real ids and sends them down the repo path, where they match
	// nothing. The lookup is one cheap indexed equality, so try it for
	// every non-empty reference before the shorthand.
	if ref != "" {
		if hit, err := s.sessionByExactID(ref); err == nil {
			hit.Match = sessionMatchID
			return hit, nil
		} else if !isNoSessionMatch(err) {
			return SessionRef{}, err
		}
	}

	// "latest", "recent", "latest:foo", "latest foo".
	if scope, ok := parseLatest(ref); ok {
		return s.taggedNewest(scope, sessionMatchLatest)
	}
	if ref == "" {
		return s.taggedNewest("", sessionMatchLatest)
	}

	// A prefix of an id, when the reference is long enough to plausibly be
	// one. Ambiguity here is reported rather than guessed — picking one of
	// several would silently open the wrong conversation.
	if len(ref) >= 6 && !strings.ContainsAny(ref, " \t") {
		hit, err := s.sessionByIDPrefix(ref)
		if err == nil {
			hit.Match = sessionMatchPrefix
			return hit, nil
		}
		if !isNoSessionMatch(err) {
			return SessionRef{}, err
		}
	}

	hit, err := s.newestSession(ref)
	if err == nil {
		hit.Match = sessionMatchRepo
		return hit, nil
	}
	if !isNoSessionMatch(err) {
		return SessionRef{}, err
	}

	// A shorter unique prefix that did not name a repo. session reads
	// already accepted these; the six-character floor is only there so a
	// word like "mnemo" stays a repo when both readings exist.
	if !strings.ContainsAny(ref, " \t") {
		hit, err = s.sessionByIDPrefix(ref)
		if err == nil {
			hit.Match = sessionMatchPrefix
			return hit, nil
		}
		if !isNoSessionMatch(err) {
			return SessionRef{}, err
		}
	}
	return SessionRef{}, fmt.Errorf(
		"no session matches %q — try a repo name, a session id, or \"latest\"", ref)
}

func (s *Store) taggedNewest(scope, match string) (SessionRef, error) {
	hit, err := s.newestSession(scope)
	if err != nil {
		return SessionRef{}, err
	}
	hit.Match = match
	return hit, nil
}

// parseLatest recognises the recency shorthands and any scope attached to
// them, returning the scope (possibly empty) and whether it matched.
func parseLatest(ref string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(ref))
	for _, kw := range []string{"latest", "recent"} {
		if lower == kw {
			return "", true
		}
		for _, sep := range []string{":", " "} {
			if rest, ok := strings.CutPrefix(lower, kw+sep); ok {
				return strings.TrimSpace(rest), true
			}
		}
	}
	return "", false
}

// errNoSessionMatch marks "nothing matched" so callers can distinguish it
// from a real failure and fall through to another interpretation.
var errNoSessionMatch = fmt.Errorf("no matching session")

func isNoSessionMatch(err error) bool {
	return errors.Is(err, errNoSessionMatch)
}

// codexResumeID is the whole-string form of the UUID `codex resume`
// accepts. codexSessionID stores that UUID, not the rollout filename.
var codexResumeID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

const sessionRefCols = `COALESCE(sm.session_id, ss.session_id), COALESCE(sm.repo,''), COALESCE(sm.cwd,''),
	COALESCE(sm.source,'claude'), COALESCE(ss.last_msg,''), COALESCE(sm.topic,'')`

// sessionByExactID resolves a reference that is exactly a session id.
func (s *Store) sessionByExactID(ref string) (SessionRef, error) {
	var out SessionRef
	err := s.readDB.QueryRow(`
		SELECT `+sessionRefCols+`
		FROM (SELECT session_id FROM session_meta WHERE session_id = ?
		      UNION SELECT session_id FROM session_summary WHERE session_id = ?) ids
		LEFT JOIN session_meta sm ON sm.session_id = ids.session_id
		LEFT JOIN session_summary ss ON ss.session_id = ids.session_id
	`, ref, ref).Scan(&out.SessionID, &out.Repo, &out.CWD, &out.Source, &out.LastMsg, &out.Topic)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SessionRef{}, fmt.Errorf("%w for id %q", errNoSessionMatch, ref)
		}
		return SessionRef{}, err
	}
	return out, nil
}

// sessionByIDPrefix resolves a unique prefix of a session id, reporting
// the candidates when several match.
func (s *Store) sessionByIDPrefix(ref string) (SessionRef, error) {
	rows, err := s.readDB.Query(`
		SELECT `+sessionRefCols+`
		FROM (SELECT session_id FROM session_meta WHERE session_id LIKE ? ESCAPE '\'
		      UNION SELECT session_id FROM session_summary WHERE session_id LIKE ? ESCAPE '\') ids
		LEFT JOIN session_meta sm ON sm.session_id = ids.session_id
		LEFT JOIN session_summary ss ON ss.session_id = ids.session_id
		ORDER BY ss.last_msg DESC
		LIMIT 6
	`, escapeLike(ref)+"%", escapeLike(ref)+"%")
	if err != nil {
		return SessionRef{}, err
	}
	defer rows.Close()
	var hits []SessionRef
	for rows.Next() {
		var r SessionRef
		if err := rows.Scan(&r.SessionID, &r.Repo, &r.CWD, &r.Source, &r.LastMsg, &r.Topic); err != nil {
			return SessionRef{}, err
		}
		hits = append(hits, r)
	}
	if err := rows.Err(); err != nil {
		return SessionRef{}, err
	}
	switch len(hits) {
	case 0:
		return SessionRef{}, fmt.Errorf("%w for id %q", errNoSessionMatch, ref)
	case 1:
		return hits[0], nil
	default:
		var b strings.Builder
		fmt.Fprintf(&b, "id prefix %q matches %d sessions:", ref, len(hits))
		for _, h := range hits {
			fmt.Fprintf(&b, "\n  %s  %s  %s", h.SessionID, h.Repo, h.LastMsg)
		}
		b.WriteString("\nuse a longer prefix")
		return SessionRef{}, fmt.Errorf("%s", b.String())
	}
}

// likeContains is a literal substring pattern. "%" and "_" in the
// reference stay characters; they are not wildcards.
func likeContains(s string) string {
	return "%" + escapeLike(s) + "%"
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// newestSession returns the most recently active interactive session,
// optionally restricted to a repo, project, or working-directory fragment.
// Substantive sessions only — resuming an empty one-message session is
// never what was meant — and subagent, worktree, and ephemeral sessions
// are someone else's conversation.
func (s *Store) newestSession(scope string) (SessionRef, error) {
	pattern := likeContains(scope)
	q := `
		SELECT ` + sessionRefCols + `
		FROM session_summary ss
		LEFT JOIN session_meta sm ON sm.session_id = ss.session_id
		WHERE ss.substantive_msgs >= 2
		  AND ss.session_type = 'interactive'
		  AND (? = '' OR sm.repo LIKE ? ESCAPE '\' OR ss.project LIKE ? ESCAPE '\' OR sm.cwd LIKE ? ESCAPE '\')
		ORDER BY ss.last_msg DESC
		LIMIT 1`
	var out SessionRef
	err := s.readDB.QueryRow(q, scope, pattern, pattern, pattern).Scan(
		&out.SessionID, &out.Repo, &out.CWD, &out.Source, &out.LastMsg, &out.Topic)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return SessionRef{}, err
		}
		if scope == "" {
			return SessionRef{}, fmt.Errorf("%w: the index has no sessions yet", errNoSessionMatch)
		}
		return SessionRef{}, fmt.Errorf("%w for %q", errNoSessionMatch, scope)
	}
	return out, nil
}

// ResumeCommand returns the shell command that reopens this session in its
// own agent, or an error naming the source when there is no known way.
//
// mnemo indexes several agents and they do not share a CLI, so this must not
// guess: opening a bare shell for a Codex session would look like success
// while silently doing something else.
func (r SessionRef) ResumeCommand() (string, error) {
	switch strings.ToLower(strings.TrimSpace(r.Source)) {
	case "", "claude":
		return "claude --resume " + r.SessionID, nil
	case "grok":
		// `grok --resume <id>` (🎯T129). Its help: "Resume a session by ID
		// or title... UUID-shaped values always mean IDs" — mnemo's grok
		// ids are UUIDs, so they are taken as ids rather than matched as
		// titles. Plain --resume continues the original session; the
		// forking behaviour is behind --fork-session, which is
		// deliberately not used here.
		//
		// grok's own session store is keyed by working directory, and
		// non-id references resolve against the CURRENT directory — so
		// running this in the session's own cwd (which the caller already
		// does) is what makes it find the right conversation.
		return "grok --resume " + r.SessionID, nil
	case "cursor":
		// `agent --resume [chatId]` (🎯T149). Verified against
		// `agent --help` on this machine: "--resume [chatId]  Select a
		// session to resume". Cursor Agent CLI is the `agent` binary,
		// not the `cursor` editor shim. mnemo's Cursor session ids are
		// the transcript-directory UUIDs, which are the chatIds.
		return "agent --resume " + r.SessionID, nil
	case "omp":
		// `omp --resume=<id>` (omp v18.12.1 --help): "Resume a session
		// (by ID prefix, path, or picker if omitted)". mnemo's ids are
		// the filename uuid, which matches the session header id.
		// --restore is deliberately not used: it continues unfinished
		// work instead of reopening the conversation.
		return "omp --resume " + r.SessionID, nil
	case "codex", "chatgpt":
		// `codex resume [SESSION_ID]` from `codex resume --help` on
		// codex-cli 0.167.1 (2026-11-25): "Session id (UUID) or session
		// name. UUIDs take precedence if it parses." The shipping binary
		// is still `codex`; `chatgpt` is not installed. Both the
		// historical source tag and a chatgpt tag use that command.
		// mnemo stores the UUID extracted from the rollout filename
		// (codexSessionID), which is the id the CLI accepts. A non-UUID
		// would be taken as a session name and could open a different
		// conversation, so it is refused.
		if !codexResumeID.MatchString(r.SessionID) {
			return "", fmt.Errorf(
				"codex resume (codex-cli 0.167.1) takes a session UUID, and %q is not one",
				r.SessionID)
		}
		return "codex resume " + r.SessionID, nil
	default:
		return "", fmt.Errorf(
			"no known resume command for %s sessions — mnemo can reopen Claude Code sessions today; "+
				"this one is at %s", r.Source, r.CWD)
	}
}
