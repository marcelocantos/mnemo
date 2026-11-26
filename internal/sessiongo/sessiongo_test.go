// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package sessiongo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/mnemo/internal/store"
)

// fakeBackend implements only ResolveSessionRef. Embedding the interface
// leaves every other method nil — any accidental call panics loudly rather
// than passing silently, which is what we want from a stub.
type fakeBackend struct {
	store.Backend
	hit store.SessionRef
	err error
}

func (f fakeBackend) ResolveSessionRef(string) (store.SessionRef, error) {
	return f.hit, f.err
}

// The checks below all fail before iTerm2 is involved, which is the point:
// they are the decisions worth getting right, and they are shared by the
// MCP tool, the HTTP endpoint and `mnemo resume`.

func TestOpenReportsUnresolvableReference(t *testing.T) {
	_, err := Open(context.Background(),
		fakeBackend{err: errors.New("no session matches \"zzz\"")}, "zzz")
	var ue *UserError
	if !errors.As(err, &ue) {
		t.Fatalf("want UserError, got %v", err)
	}
	if !strings.Contains(err.Error(), "zzz") {
		t.Errorf("error should name the reference that failed: %v", err)
	}
}

func TestOpenReportsMissingWorkingDirectory(t *testing.T) {
	_, err := Open(context.Background(),
		fakeBackend{hit: store.SessionRef{SessionID: "abc123"}}, "abc123")
	var ue *UserError
	if !errors.As(err, &ue) {
		t.Fatalf("want UserError, got %v", err)
	}
	if !strings.Contains(err.Error(), "abc123") {
		t.Errorf("error should name the session: %v", err)
	}
}

// A session's directory outlives neither a deleted repo nor a temp
// checkout, and both are common in the real index. Opening a terminal
// somewhere arbitrary instead would hand the agent a working tree that
// contradicts its own transcript.
func TestOpenReportsVanishedWorkingDirectory(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "deleted-repo")
	_, err := Open(context.Background(),
		fakeBackend{hit: store.SessionRef{SessionID: "abc123", CWD: gone, Source: "claude"}}, "abc123")
	var ue *UserError
	if !errors.As(err, &ue) {
		t.Fatalf("want UserError, got %v", err)
	}
	if !strings.Contains(err.Error(), gone) {
		t.Errorf("error should name the directory that is gone: %v", err)
	}
}

// A source with no verified resume path must fail by name. Opening a bare
// shell instead looks like success and silently loses the conversation.
func TestOpenRefusesSourceWithNoResumeCommand(t *testing.T) {
	_, err := Open(context.Background(),
		fakeBackend{hit: store.SessionRef{
			SessionID: "abc123", CWD: t.TempDir(), Source: "codex",
		}}, "abc123")
	var ue *UserError
	if !errors.As(err, &ue) {
		t.Fatalf("want UserError, got %v", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "codex") {
		t.Errorf("error should name the source it cannot resume: %v", err)
	}
}

// A UUID Codex session whose resume binary is not installed must say so
// and must not open a terminal. commandLookPath is stubbed so this does
// not depend on the machine and does not spawn codex.
func TestOpenNamesMissingResumeBinary(t *testing.T) {
	// Keep an undo experiment from opening a real terminal: if the
	// executable guard is removed, terminal configuration refuses first.
	home := t.TempDir()
	t.Setenv(store.MnemoHomeEnv, home)
	if err := os.MkdirAll(filepath.Join(home, ".mnemo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".mnemo", "config.json"), []byte(`{"terminal":{"backend":"deliberately-unavailable"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	orig := commandLookPath
	commandLookPath = func(string) (string, error) { return "", errors.New("not found") }
	t.Cleanup(func() { commandLookPath = orig })

	_, err := Open(context.Background(),
		fakeBackend{hit: store.SessionRef{
			SessionID: "019ee369-54e2-7203-afce-ddde7bfe1723",
			CWD:       t.TempDir(),
			Source:    "codex",
		}}, "019ee369")
	var ue *UserError
	if !errors.As(err, &ue) {
		t.Fatalf("want UserError, got %v", err)
	}
	if !strings.Contains(err.Error(), "not on PATH") || !strings.Contains(err.Error(), "codex") {
		t.Fatalf("error should name the missing binary, got: %v", err)
	}
}
