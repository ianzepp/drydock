package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ianzepp/drydock/internal/dispatcher"
	"github.com/ianzepp/drydock/internal/gitstore"
	"github.com/ianzepp/drydock/internal/store"
)

func TestRunVersion(t *testing.T) {
	if code := run([]string{"--version"}); code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
}

func TestServeArguments(t *testing.T) {
	t.Setenv("DRYDOCK_TOKEN", "")
	t.Setenv("DRYDOCK_ADMIN_USER", "")
	if got := run([]string{"serve"}); got != 2 {
		t.Fatalf("missing token: %d", got)
	}
	if got := run([]string{"serve", "--token", "test", "extra"}); got != 2 {
		t.Fatalf("extra argument: %d", got)
	}
	if got := run([]string{"serve", "--unknown"}); got != 2 {
		t.Fatalf("unknown flag: %d", got)
	}
	if got := run([]string{"serve", "--token", "test", "--admin-user", "../bad"}); got != 2 {
		t.Fatalf("invalid admin user: %d", got)
	}
	t.Setenv("DRYDOCK_ADMIN_USER", "bad/user")
	if got := run([]string{"serve", "--token", "test"}); got != 2 {
		t.Fatalf("invalid admin user from environment: %d", got)
	}
	t.Setenv("DRYDOCK_ADDR", "example:123")
	if got := envOr("DRYDOCK_ADDR", "fallback"); got != "example:123" {
		t.Fatal(got)
	}
}

func TestUINoAuthRequiresLoopbackAddress(t *testing.T) {
	t.Setenv("DRYDOCK_ADMIN_USER", "")
	for _, addr := range []string{"0.0.0.0:0", "[::1]:0", ":0", "localhost:0"} {
		if got := run([]string{"serve", "--token", "secret", "--ui-no-auth", "--addr", addr}); got != 2 {
			t.Fatalf("%s: %d", addr, got)
		}
	}
}

func TestWorkerArgumentValidation(t *testing.T) {
	t.Setenv("DRYDOCK_ADMIN_USER", "")
	for _, value := range []string{"0", "-1", "invalid"} {
		t.Setenv("DRYDOCK_WORKERS", value)
		if code := run([]string{"serve", "--token", "test"}); code != 2 {
			t.Fatalf("workers %q: %d", value, code)
		}
	}
	t.Setenv("DRYDOCK_WORKERS", "")
	if got := envInt("DRYDOCK_WORKERS", 4); got != 4 {
		t.Fatalf("default: %d", got)
	}
	if code := run([]string{"serve", "--token", "test", "--workers", "0"}); code != 2 {
		t.Fatalf("zero flag: %d", code)
	}
}

// TestServeRecoveredDispatch exercises a queued script making an immediate API call
// in a freshly started server process.
func TestServeRecoveredDispatch(t *testing.T) {
	if os.Getenv("DRYDOCK_SERVE_HELPER") == "serve" {
		os.Exit(run([]string{"serve", "--addr", os.Getenv("TEST_ADDR"), "--data-dir", os.Getenv("TEST_DATA"), "--shipyard-dir", os.Getenv("TEST_SHIPYARD"), "--token", "secret", "--workers", "1"}))
	}
	if os.Getenv("DRYDOCK_SERVE_HELPER") == "dispatch" {
		req, err := http.NewRequest("POST", os.Getenv("SHIPYARD_API_URL")+"/repos/acme/demo/actions/workflows/ci.yml/dispatches", strings.NewReader(`{"ref":"main"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 204 {
			t.Fatalf("dispatch: %s", resp.Status)
		}
		return
	}
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "drydock.db"))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := db.CreateRepo(context.Background(), "acme", "demo", false, "main", true)
	if err != nil {
		t.Fatal(err)
	}
	g := gitstore.New(db.DataDir)
	if err := g.Init(context.Background(), "acme", "demo", "main"); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-b", "main", work)
	git("-C", work, "commit", "--allow-empty", "-m", "init")
	git("-C", work, "push", g.Path("acme", "demo"), "main")
	shipyard := t.TempDir()
	script := filepath.Join(shipyard, "orchestration", "scripts", "triage", "run-status-triage")
	if err := os.MkdirAll(filepath.Dir(script), 0700); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte(fmt.Sprintf("#!/bin/sh\nDRYDOCK_SERVE_HELPER=dispatch %s -test.run '^TestServeRecoveredDispatch$'\n", strconv.Quote(binary))), 0700); err != nil {
		t.Fatal(err)
	}
	d := dispatcher.NewPaused(dispatcher.Config{Store: db, Git: g, DataDir: dir, ShipyardDir: shipyard, APIURL: "http://example", Workers: 1})
	if err := d.WorkflowDispatch(context.Background(), repo, "status-triage.yml", "main", nil); err != nil {
		t.Fatal(err)
	}
	d.Close()
	// Avoid racing a second migration against the server's startup migration.
	// This connection only observes the recovered run.
	defer db.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	cmd := exec.Command(binary, "-test.run", "^TestServeRecoveredDispatch$")
	var serverOutput strings.Builder
	cmd.Stdout = &serverOutput
	cmd.Stderr = &serverOutput
	cmd.Env = append(os.Environ(), "DRYDOCK_SERVE_HELPER=serve", "TEST_ADDR="+addr, "TEST_DATA="+dir, "TEST_SHIPYARD="+shipyard, "DRYDOCK_PUBLIC_URL=", "DRYDOCK_ADMIN_USER=")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Signal(syscall.SIGTERM); _ = cmd.Wait() }()
	deadline := time.Now().Add(15 * time.Second)
	var status, conclusion string
	var count int
	for time.Now().Before(deadline) {
		err = db.DB.QueryRow(`SELECT status,COALESCE(conclusion,''),(SELECT count(*) FROM workflow_runs) FROM workflow_runs WHERE id=1`).Scan(&status, &conclusion, &count)
		if err == nil && status == "completed" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if status != "completed" || conclusion != "success" || count != 2 {
		log, _ := os.ReadFile(filepath.Join(dir, "logs", "run-1.log"))
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
		t.Fatalf("recovered run=%s/%s runs=%d err=%v log=%s server=%s", status, conclusion, count, err, log, serverOutput.String())
	}
}

func TestServeUINoAuth(t *testing.T) {
	if os.Getenv("DRYDOCK_UI_HELPER") == "1" {
		os.Exit(run([]string{"serve", "--addr", os.Getenv("TEST_UI_ADDR"), "--data-dir", os.Getenv("TEST_UI_DATA"), "--token", "secret", "--ui-no-auth"}))
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "-test.run", "^TestServeUINoAuth$")
	cmd.Env = append(os.Environ(), "DRYDOCK_UI_HELPER=1", "TEST_UI_ADDR="+addr, "TEST_UI_DATA="+t.TempDir(), "DRYDOCK_ADMIN_USER=", "DRYDOCK_SHIPYARD_DIR=")
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Signal(syscall.SIGTERM); _ = cmd.Wait() }()
	client := &http.Client{Timeout: time.Second}
	var resp *http.Response
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, err = client.Get("http://" + addr + "/ui")
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("UI status %d", resp.StatusCode)
	}
	resp, err = client.Get("http://" + addr + "/repos/acme/demo")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("API status %d", resp.StatusCode)
	}
}
