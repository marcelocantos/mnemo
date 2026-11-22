//go:build ignore

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// run overlays analysis test files (kept as .txt so the normal build and
// test runs never see them) into internal/store and runs them in a
// sandbox: a private GOCACHE, HOME, TMPDIR and MNEMO_HOME under
// `scratch-root`, every agent home pointed into that sandbox, two
// GOMAXPROCS, no module downloads.
//
// Run from the repository root:
//
//	GOWORK=off go run docs/analysis/ingest-invariants-2026-11-22/run.go \
//	    -run '^TestIngestAnalysis' docs/analysis/ingest-invariants-2026-11-22/repro/ingest_test.go.txt
//
// -pkg internal/store/fswatch overlays into that package instead.
//
// The process exits with go test's status. A witness test passes when it
// reproduces the defect it names; see the report for which is which.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func main() {
	pattern := flag.String("run", "^TestIngestAnalysis", "go test -run pattern")
	timeout := flag.String("timeout", "900s", "go test -timeout")
	pkg := flag.String("pkg", "internal/store", "package directory the files are overlaid into")
	flag.Parse()
	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: run.go [-run pattern] file.txt...")
		os.Exit(2)
	}
	if err := run(*pkg, *pattern, *timeout, flag.Args()); err != nil {
		var exit *exec.ExitError
		if ok := asExit(err, &exit); ok {
			os.Exit(exit.ExitCode())
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func asExit(err error, target **exec.ExitError) bool {
	e, ok := err.(*exec.ExitError)
	if ok {
		*target = e
	}
	return ok
}

func run(pkg, pattern, timeout string, files []string) error {
	repo, err := os.Getwd()
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(repo, "internal", "store", "store.go")); err != nil {
		return fmt.Errorf("run from the repository root: %w", err)
	}
	out, err := exec.Command("scratch-root").Output()
	if err != nil {
		return fmt.Errorf("scratch-root: %w", err)
	}
	sandbox := filepath.Join(strings.TrimSpace(string(out)), "mnemo-ingest-analysis-2026-11-22")
	home := filepath.Join(sandbox, "home")
	tmp, err := os.MkdirTemp(filepath.Join(sandbox, "tmp"), "run-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for _, d := range []string{home, filepath.Join(sandbox, "gocache")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}

	replace := map[string]string{}
	for i, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			return err
		}
		base := strings.TrimSuffix(filepath.Base(f), ".txt")
		base = strings.TrimSuffix(base, ".go")
		dst := filepath.Join(repo, filepath.FromSlash(pkg), fmt.Sprintf("zz_analysis_%02d_%s.go", i, base))
		if !strings.HasSuffix(dst, "_test.go") {
			dst = strings.TrimSuffix(dst, ".go") + "_test.go"
		}
		replace[dst] = abs
	}
	data, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		return err
	}
	overlay := filepath.Join(tmp, "overlay.json")
	if err := os.WriteFile(overlay, data, 0o600); err != nil {
		return err
	}

	modcache, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		return err
	}
	cmd := exec.Command("go", "test", "-p=1", "-count=1", "-tags=sqlite_fts5",
		"-overlay="+overlay, "-run="+pattern, "-timeout="+timeout, "-v", "./"+filepath.ToSlash(pkg))
	cmd.Dir = repo
	cmd.Env = append(os.Environ(),
		"GOWORK=off", "GOPROXY=off", "GOFLAGS=", "GOMAXPROCS=2",
		"GOCACHE="+filepath.Join(sandbox, "gocache"),
		"GOMODCACHE="+strings.TrimSpace(string(modcache)),
		"HOME="+home, "TMPDIR="+tmp,
		"MNEMO_HOME="+filepath.Join(home, ".mnemo"),
		"CODEX_HOME="+filepath.Join(home, ".codex"),
		"GROK_HOME="+filepath.Join(home, ".grok"),
		"CURSOR_HOME="+filepath.Join(home, ".cursor"),
		"OMP_HOME="+filepath.Join(home, ".omp"),
		"PI_CODING_AGENT_DIR="+filepath.Join(home, ".omp", "agent"),
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
