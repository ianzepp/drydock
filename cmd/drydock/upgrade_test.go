package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ianzepp/drydock/internal/gitstore"
	_ "modernc.org/sqlite"
)

func TestServeLegacyRepositoryUpgrade(t *testing.T) {
	if os.Getenv("DRYDOCK_UPGRADE_HELPER") == "1" {
		os.Exit(run([]string{"serve", "--addr", os.Getenv("TEST_UPGRADE_ADDR"), "--data-dir", os.Getenv("TEST_UPGRADE_DATA"), "--token", "secret"}))
	}
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "drydock.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE repos (id INTEGER PRIMARY KEY AUTOINCREMENT, owner TEXT NOT NULL COLLATE NOCASE, name TEXT NOT NULL COLLATE NOCASE, private INTEGER NOT NULL DEFAULT 0, default_branch TEXT NOT NULL DEFAULT 'main', delete_branch_on_merge INTEGER NOT NULL DEFAULT 0, next_number INTEGER NOT NULL DEFAULT 1, UNIQUE(owner,name));
 INSERT INTO repos(owner,name,default_branch) VALUES ('acme','legacy','release/stable'),('acme','existing','main');`)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	g := gitstore.New(dir)
	if err := g.Init(context.Background(), "acme", "existing", "other"); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(g.Path("acme", "existing"), "marker")
	if err := os.WriteFile(marker, []byte("preserved"), 0600); err != nil {
		t.Fatal(err)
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
	cmd := exec.Command(binary, "-test.run", "^TestServeLegacyRepositoryUpgrade$")
	cmd.Env = append(os.Environ(), "DRYDOCK_UPGRADE_HELPER=1", "TEST_UPGRADE_ADDR="+addr, "TEST_UPGRADE_DATA="+dir, "DRYDOCK_ADMIN_USER=", "DRYDOCK_SHIPYARD_DIR=")
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Signal(syscall.SIGTERM); _ = cmd.Wait() }()
	base := "http://" + addr
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(15 * time.Second)
	for {
		req, _ := http.NewRequest("GET", base+"/repos/acme/legacy", nil)
		req.Header.Set("Authorization", "Bearer secret")
		resp, e := client.Do(req)
		if e == nil {
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("metadata status %d", resp.StatusCode)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server startup: %v", e)
		}
		time.Sleep(20 * time.Millisecond)
	}
	b, err := os.ReadFile(marker)
	if err != nil || string(b) != "preserved" {
		t.Fatalf("existing marker: %q %v", b, err)
	}
	head, err := os.ReadFile(filepath.Join(g.Path("acme", "existing"), "HEAD"))
	if err != nil || string(head) != "ref: refs/heads/other\n" {
		t.Fatalf("existing HEAD: %q %v", head, err)
	}
	head, err = os.ReadFile(filepath.Join(g.Path("acme", "legacy"), "HEAD"))
	if err != nil || string(head) != "ref: refs/heads/release/stable\n" {
		t.Fatalf("legacy HEAD: %q %v", head, err)
	}
	git := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = dir
		c.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte("user:secret")))
		out, e := c.CombinedOutput()
		if e != nil {
			t.Fatalf("git %v: %v: %s", args, e, out)
		}
		return strings.TrimSpace(string(out))
	}
	work := filepath.Join(dir, "work")
	git("clone", base+"/acme/legacy.git", work)
	git("-C", work, "commit", "--allow-empty", "-m", "initial")
	sha := git("-C", work, "rev-parse", "HEAD")
	git("-C", work, "push", "origin", "release/stable")
	git("-C", work, "fetch", "origin")
	request := func(method, path, body string) string {
		t.Helper()
		req, _ := http.NewRequest(method, base+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret")
		res, e := client.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 {
			t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, b)
		}
		return string(b)
	}
	if body := request("GET", "/repos/acme/legacy/git/refs/heads/release/stable", ""); !strings.Contains(body, sha) {
		t.Fatalf("ref: %s", body)
	}
	request("PATCH", "/repos/acme/legacy", `{"name":"renamed","default_branch":"next"}`)
	head, err = os.ReadFile(filepath.Join(g.Path("acme", "renamed"), "HEAD"))
	if err != nil || string(head) != "ref: refs/heads/next\n" {
		t.Fatalf("updated HEAD: %q %v", head, err)
	}
	if body := request("GET", "/repos/acme/renamed/git/refs/heads/release/stable", ""); !strings.Contains(body, sha) {
		t.Fatalf("renamed ref: %s", body)
	}
	git("-C", work, "fetch", base+"/acme/renamed.git", "release/stable")
}

func TestServeFailsWhenLegacyProvisioningFails(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "drydock.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE repos (id INTEGER PRIMARY KEY AUTOINCREMENT, owner TEXT NOT NULL COLLATE NOCASE, name TEXT NOT NULL COLLATE NOCASE, private INTEGER NOT NULL DEFAULT 0, default_branch TEXT NOT NULL DEFAULT 'main', delete_branch_on_merge INTEGER NOT NULL DEFAULT 0, next_number INTEGER NOT NULL DEFAULT 1, UNIQUE(owner,name)); INSERT INTO repos(owner,name,default_branch) VALUES ('acme','broken','bad..branch')`)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DRYDOCK_ADMIN_USER", "")
	if code := run([]string{"serve", "--addr", "127.0.0.1:0", "--data-dir", dir, "--token", "secret"}); code != 1 {
		t.Fatalf("startup exit = %d, want 1", code)
	}
}
