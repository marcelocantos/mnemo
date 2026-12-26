// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/marcelocantos/mnemo/internal/filesnap"
	"github.com/marcelocantos/mnemo/internal/store"
)

func cmdFileSnapshots(args []string) {
	fs := flag.NewFlagSet("file-snapshots", flag.ExitOnError)
	var dirs multiFlag
	fs.Var(&dirs, "snapshots", "store directory (repeatable; default: file_snapshots in the config)")
	jsonOut := fs.Bool("json", false, "print JSON")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `usage: mnemo file-snapshots [--snapshots <dir>] [--json]

Show what the file snapshot store holds. To get files back out of it, use
mnemo replay-files. To turn it on, set file_snapshots in the config
(mnemo --help-config).
`)
	}
	_ = fs.Parse(args)
	fail := func(err error) {
		fmt.Fprintf(os.Stderr, "file-snapshots: %v\n", err)
		os.Exit(1)
	}
	home, err := store.EffectiveHome()
	if err != nil {
		fail(err)
	}
	stores, err := openSnapshots(home, dirs)
	if err != nil {
		fail(err)
	}
	all := []filesnap.Usage{}
	for _, d := range stores {
		u, err := d.Usage()
		d.Close()
		if err != nil {
			fail(err)
		}
		all = append(all, u)
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(all); err != nil {
			fail(err)
		}
		return
	}
	if len(all) == 0 {
		fmt.Println("no file snapshot store yet (file_snapshots.roots turns it on)")
	}
	for _, u := range all {
		fmt.Printf("%s\n  %.1f MiB, %d versions of %d files in %d trees\n", u.Path, float64(u.Bytes)/(1<<20), u.Versions, u.Files, u.Trees)
		if u.Versions > 0 {
			fmt.Printf("  from %s to %s\n", u.Oldest.Format(time.DateTime), u.Newest.Format(time.DateTime))
		}
		fmt.Printf("  not kept: %d files that look like credentials, %d over the size limit; %d waiting for the next scan\n", u.Withheld, u.TooLarge, u.Waiting)
	}
}
