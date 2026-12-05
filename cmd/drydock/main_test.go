package main

import "testing"

func TestRunVersion(t *testing.T) {
	if code := run([]string{"--version"}); code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
}
