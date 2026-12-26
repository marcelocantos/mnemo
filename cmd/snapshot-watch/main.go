// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build unix

// Command snapshot-watch runs the daemon's file snapshot worker by itself,
// so that its coverage, size and cost can be measured on live tool calls
// beside an installed daemon that does not have it. It reads the index
// read-only and writes only under --dir.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/marcelocantos/mnemo/internal/backup"
	"github.com/marcelocantos/mnemo/internal/filesnap"
	"github.com/marcelocantos/mnemo/internal/store"
)

func main() {
	home, err := os.UserHomeDir()
	must(err)
	dbPath := flag.String("db", filepath.Join(home, ".mnemo", "mnemo.db"), "index to follow")
	dir := flag.String("dir", "", "store directory (its parent must exist)")
	roots := flag.String("roots", "", "comma-separated roots")
	long := flag.Duration("for", time.Hour, "how long to run")
	flag.Parse()

	cfg, on, err := store.FileSnapshotsConfig{Roots: strings.Split(*roots, ","), Dir: *dir}.Resolve(home)
	must(err)
	if !on || *dir == "" {
		flag.Usage()
		os.Exit(2)
	}
	cfg.Fallback = "" // never write into the live home
	cfg.Free = backup.FreeBytes

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *long)
	defer cancel()
	db, err := store.OpenReadOnly(*dbPath, 5*time.Second)
	must(err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	feed, err := filesnap.NewFeed(ctx, db, home)
	must(err)
	w := filesnap.NewWorker(cfg)
	go func() {
		for range time.Tick(time.Minute) {
			report(w)
		}
	}()
	w.Run(ctx, feed.Next)
}

func report(w *filesnap.Worker) {
	var self, children syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &self)
	_ = syscall.Getrusage(syscall.RUSAGE_CHILDREN, &children)
	cpu := func(r syscall.Rusage) float64 {
		return float64(r.Utime.Sec+r.Stime.Sec) + float64(r.Utime.Usec+r.Stime.Usec)/1e6
	}
	b, _ := json.Marshal(map[string]any{"at": time.Now().UTC().Format(time.RFC3339), "status": w.Status(),
		"cpu_s": cpu(self), "git_cpu_s": cpu(children)})
	fmt.Println(string(b))
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "snapshot-watch:", err)
		os.Exit(1)
	}
}
