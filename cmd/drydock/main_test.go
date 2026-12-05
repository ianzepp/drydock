package main

import "testing"

func TestRunVersion(t *testing.T) {
	if code := run([]string{"--version"}); code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
}

func TestServeArguments(t *testing.T) {
	t.Setenv("DRYDOCK_TOKEN", "")
	if got := run([]string{"serve"}); got != 2 {
		t.Fatalf("missing token: %d", got)
	}
	if got := run([]string{"serve", "--token", "test", "extra"}); got != 2 {
		t.Fatalf("extra argument: %d", got)
	}
	if got := run([]string{"serve", "--unknown"}); got != 2 {
		t.Fatalf("unknown flag: %d", got)
	}
	t.Setenv("DRYDOCK_ADDR", "example:123")
	if got := envOr("DRYDOCK_ADDR", "fallback"); got != "example:123" {
		t.Fatal(got)
	}
}
