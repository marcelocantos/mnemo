// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import "testing"

func TestScoreRejectsFalseComplete(t *testing.T) {
	r := evalResult{Verdict: "complete"}
	if r.score([]byte("a\n"), []byte("a\r\n")) {
		t.Fatal("byte mismatch")
	}
	r.Verdict = "complete-text"
	if !r.score([]byte("a\n"), []byte("a\r\n")) || *r.Exact || !*r.TextExact {
		t.Fatal("newline normalization")
	}
	if r.score([]byte("a"), []byte("a\n")) {
		t.Fatal("lost final newline")
	}
}
