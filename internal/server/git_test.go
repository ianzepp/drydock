package server

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ianzepp/drydock/internal/store"
)

func TestGitHTTPAndAPI(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "drydock.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ts := httptest.NewServer(New(db, "secret"))
	defer ts.Close()
	request := func(method, p string, body string, status int) []byte {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+p, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret")
		res, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != status {
			t.Fatalf("%s %s: %d want %d: %s", method, p, res.StatusCode, status, b)
		}
		return b
	}
	request("POST", "/repos", `{"owner":"alice","name":"project"}`, 201)
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte("user:secret")))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	remote := ts.URL + "/alice/project.git"
	work := filepath.Join(dir, "work")
	git(dir, "clone", remote, work)
	git(work, "config", "user.name", "test")
	git(work, "config", "user.email", "test@example.com")
	content := []byte("hello\x00world\n")
	if err := os.MkdirAll(filepath.Join(work, "docs"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "docs", "file.txt"), content, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "docs", "[literal].txt"), []byte("literal"), 0600); err != nil {
		t.Fatal(err)
	}
	git(work, "add", "--", "docs")
	git(work, "commit", "-m", "initial")
	sha := git(work, "rev-parse", "HEAD")
	blob := git(work, "rev-parse", "HEAD:docs/file.txt")
	git(work, "push", "origin", "main")
	git(work, "checkout", "-b", "feature/nested")
	git(work, "push", "origin", "feature/nested")
	git(work, "fetch", "origin")
	var ref gitRef
	if err := json.Unmarshal(request("GET", "/repos/alice/project/git/refs/heads/feature/nested", "", 200), &ref); err != nil || ref.Ref != "refs/heads/feature/nested" || ref.Object.SHA != sha || ref.Object.Type != "commit" {
		t.Fatalf("ref: %+v %v", ref, err)
	}
	var refs []gitRef
	if err := json.Unmarshal(request("GET", "/repos/alice/project/git/matching-refs/heads/feat", "", 200), &refs); err != nil || len(refs) != 1 || refs[0].Ref != ref.Ref {
		t.Fatalf("refs: %+v %v", refs, err)
	}
	var all []gitRef
	if err := json.Unmarshal(request("GET", "/repos/alice/project/git/matching-refs/heads/", "", 200), &all); err != nil || len(all) != 2 {
		t.Fatalf("all refs: %+v %v", all, err)
	}
	if b := request("GET", "/repos/alice/project/git/matching-refs/heads/absent", "", 200); string(bytes.TrimSpace(b)) != "[]" {
		t.Fatalf("empty refs: %s", b)
	}
	if ref.URL != ts.URL+"/repos/alice/project/git/refs/heads/feature/nested" || ref.Object.URL != ts.URL+"/repos/alice/project/git/commits/"+sha {
		t.Fatalf("ref urls: %+v", ref)
	}
	var branch struct {
		Name   string `json:"name"`
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(request("GET", "/repos/alice/project/branches/feature/nested", "", 200), &branch); err != nil || branch.Name != "feature/nested" || branch.Commit.SHA != sha {
		t.Fatalf("branch: %+v %v", branch, err)
	}
	var encodedBranch struct {
		Name   string `json:"name"`
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(request("GET", "/repos/alice/project/branches/feature%2Fnested", "", 200), &encodedBranch); err != nil || encodedBranch.Name != "feature/nested" || encodedBranch.Commit.SHA != sha {
		t.Fatalf("encoded branch: %+v %v", encodedBranch, err)
	}
	var encodedRef gitRef
	if err := json.Unmarshal(request("GET", "/repos/alice/project/git/refs/heads/feature%2Fnested", "", 200), &encodedRef); err != nil || encodedRef.Ref != ref.Ref || encodedRef.Object.SHA != sha {
		t.Fatalf("encoded ref: %+v %v", encodedRef, err)
	}
	var encodedRefs []gitRef
	if err := json.Unmarshal(request("GET", "/repos/alice/project/git/matching-refs/heads/feature%2Fn", "", 200), &encodedRefs); err != nil || len(encodedRefs) != 1 || encodedRefs[0].Ref != ref.Ref {
		t.Fatalf("encoded refs: %+v %v", encodedRefs, err)
	}
	var file struct {
		Type, Encoding, Name, Path, SHA, Content string
		Size                                     int
	}
	if err := json.Unmarshal(request("GET", "/repos/alice/project/contents/docs/file.txt?ref=feature%2Fnested", "", 200), &file); err != nil {
		t.Fatal(err)
	}
	decoded, err := base64.StdEncoding.DecodeString(file.Content)
	if err != nil || !bytes.Equal(decoded, content) || file.SHA != blob || file.Type != "file" || file.Encoding != "base64" || file.Size != len(content) || file.Path != "docs/file.txt" || file.Name != "file.txt" {
		t.Fatalf("file: %+v %v", file, err)
	}
	var literal struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(request("GET", "/repos/alice/project/contents/docs/%5Bliteral%5D.txt?ref="+sha, "", 200), &literal); err != nil || literal.Content != base64.StdEncoding.EncodeToString([]byte("literal")) {
		t.Fatalf("literal path: %+v %v", literal, err)
	}
	request("GET", "/repos/alice/project/contents/missing", "", 404)
	request("GET", "/repos/alice/project/contents/docs/file.txt?ref=does-not-exist", "", 404)
	request("GET", "/repos/alice/project/branches/missing", "", 404)
	if b := request("DELETE", "/repos/alice/project/git/refs/heads/main", "", 422); string(bytes.TrimSpace(b)) != `{"message":"Reference does not exist"}` {
		t.Fatalf("delete default branch: %s", b)
	}
	request("GET", "/repos/alice/project/git/refs/heads/main", "", 200)
	if head, err := os.ReadFile(filepath.Join(dir, "repos", "alice", "project.git", "HEAD")); err != nil || string(head) != "ref: refs/heads/main\n" {
		t.Fatalf("HEAD after default deletion: %q %v", head, err)
	}
	request("DELETE", "/repos/alice/project/git/refs/heads/feature/nested", "", 204)
	request("GET", "/repos/alice/project/git/refs/heads/feature/nested", "", 404)
	git(work, "branch", "feature.test")
	git(work, "branch", "feature.locked")
	git(work, "push", "origin", "feature.test", "feature.locked")
	var partial []gitRef
	if err := json.Unmarshal(request("GET", "/repos/alice/project/git/matching-refs/heads/feature.", "", 200), &partial); err != nil || len(partial) != 2 {
		t.Fatalf("partial refs: %+v %v", partial, err)
	}
	if err := json.Unmarshal(request("GET", "/repos/alice/project/git/matching-refs/heads/feature.lock", "", 200), &partial); err != nil || len(partial) != 1 || partial[0].Ref != "refs/heads/feature.locked" {
		t.Fatalf("lock prefix: %+v %v", partial, err)
	}
	unicodeBranch := "unicode\u00a0branch"
	git(work, "checkout", "-b", unicodeBranch)
	git(work, "push", "origin", unicodeBranch)
	var unicodeRef gitRef
	if err := json.Unmarshal(request("GET", "/repos/alice/project/git/refs/heads/"+url.PathEscape(unicodeBranch), "", 200), &unicodeRef); err != nil || unicodeRef.Ref != "refs/heads/"+unicodeBranch || !strings.HasSuffix(unicodeRef.URL, url.PathEscape(unicodeBranch)) {
		t.Fatalf("unicode ref: %+v %v", unicodeRef, err)
	}
	for _, p := range []string{"/repos/alice/project/contents/a..b", "/repos/alice/project/contents/-option", "/repos/alice/project/contents/a%2Fb", "/repos/alice/project/contents/a%00b", "/repos/alice/project/branches/-bad", "/repos/alice/project/branches/feature%2F..%2Fmain", "/repos/alice/project/git/refs/heads/a..b", "/repos/alice/project/git/refs/heads/feature%2F..%2Fmain", "/repos/alice/project/git/matching-refs/heads/feature%2F..%2F", "/repos/alice/project/contents/docs/file.txt?ref=" + url.QueryEscape("--help"), "/repos/alice/project/contents/docs/file.txt?ref=" + url.QueryEscape("../main"), "/repos/alice/project/contents/docs/file.txt?ref=" + url.QueryEscape("main\x00bad"), "/repos/alice/project/git/matching-refs/heads//bad"} {
		request("GET", p, "", 400)
	}
	// Basic and bearer transport authentication and repository isolation.
	for i, tc := range []struct {
		auth, repo string
		status     int
	}{{"", "project", 401}, {"Bearer wrong", "project", 401}, {"Basic " + base64.StdEncoding.EncodeToString([]byte("user:wrong")), "project", 401}, {"Bearer secret", "project", 200}, {"Bearer secret", "missing", 404}} {
		req, _ := http.NewRequest("GET", ts.URL+"/alice/"+tc.repo+".git/info/refs?service=git-upload-pack", nil)
		req.Header.Set("Authorization", tc.auth)
		res, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.status {
			t.Fatalf("transport case %d %s: %d", i, tc.repo, res.StatusCode)
		}
	}
}

func TestGitRepositoryLifecycle(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv := New(db, "secret")
	request := func(method, p, body string, want int) {
		t.Helper()
		r := httptest.NewRequest(method, p, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d want %d: %s", method, p, w.Code, want, w.Body.String())
		}
	}
	// A pre-existing bare path must not be adopted or destroyed on create failure.
	stale := filepath.Join(dir, "repos", "alice", "stale.git")
	if err := os.MkdirAll(stale, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "keep"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	request("POST", "/repos", `{"owner":"alice","name":"stale"}`, 500)
	request("GET", "/repos/alice/stale", "", 404)
	if _, err := os.Stat(filepath.Join(stale, "keep")); err != nil {
		t.Fatal(err)
	}
	request("POST", "/repos", `{"owner":"alice","name":"original"}`, 201)
	request("PATCH", "/repos/alice/original", `{"name":"stale"}`, 422)
	request("GET", "/repos/alice/original", "", 200)
	request("PATCH", "/repos/alice/original", `{"name":"renamed"}`, 200)
	if _, err := os.Stat(filepath.Join(dir, "repos", "alice", "renamed.git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "repos", "alice", "original.git")); !os.IsNotExist(err) {
		t.Fatalf("old path: %v", err)
	}
	request("GET", "/alice/renamed.git/info/refs?service=git-upload-pack", "", 200)
	request("GET", "/alice/original.git/info/refs?service=git-upload-pack", "", 404)
	request("GET", "/alice/renamed.git/../../alice/stale.git/info/refs?service=git-upload-pack", "", 404)
}

func TestGitHTTPBearerCloneFetchPush(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var chunked atomic.Bool
	srv := New(db, "secret")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.TransferEncoding) > 0 && r.TransferEncoding[0] == "chunked" {
			chunked.Store(true)
		}
		srv.ServeHTTP(w, r)
	}))
	defer ts.Close()
	req, _ := http.NewRequest("POST", ts.URL+"/repos", strings.NewReader(`{"owner":"alice","name":"bearer"}`))
	req.Header.Set("Authorization", "Bearer secret")
	res, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatal(res.Status)
	}
	run := func(where string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = where
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Bearer secret")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	work := filepath.Join(dir, "work")
	run(dir, "clone", ts.URL+"/alice/bearer.git", work)
	run(work, "config", "user.name", "test")
	run(work, "config", "user.email", "test@example.com")
	run(work, "commit", "--allow-empty", "-m", "initial")
	run(work, "push", "origin", "main")
	// Force git's chunked upload path with an incompressible pack over postBuffer.
	data := make([]byte, 256*1024)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "large.bin"), data, 0600); err != nil {
		t.Fatal(err)
	}
	run(work, "add", "--", "large.bin")
	run(work, "commit", "-m", "chunked")
	run(work, "-c", "http.postBuffer=65520", "push", "origin", "main")
	if !chunked.Load() {
		t.Fatal("push did not exercise chunked transport")
	}
	second := filepath.Join(dir, "second")
	run(dir, "clone", ts.URL+"/alice/bearer.git", second)
	cloned, err := os.ReadFile(filepath.Join(second, "large.bin"))
	if err != nil || !bytes.Equal(cloned, data) {
		t.Fatalf("clone contents: %v", err)
	}
	run(work, "commit", "--allow-empty", "-m", "next")
	run(work, "push", "origin", "main")
	expected := run(work, "rev-parse", "HEAD")
	run(second, "fetch", "origin")
	if actual := run(second, "rev-parse", "refs/remotes/origin/main"); actual != expected {
		t.Fatalf("fetch: got %s want %s", actual, expected)
	}
}

func TestDottedOwnerDoesNotShadowRepoAPI(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, "secret")
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"POST", "/repos", `{"owner":"owner.git","name":"repo"}`, 201},
		{"GET", "/repos/owner.git/repo", "", 200},
		{"GET", "/owner.git/repo.git/info/refs?service=git-upload-pack", "", 200},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s %s: %d want %d: %s", tc.method, tc.path, w.Code, tc.status, w.Body.String())
		}
	}
}

func TestGitInitFailureRollsBack(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, "secret")
	t.Setenv("PATH", t.TempDir())
	r := httptest.NewRequest("POST", "/repos", strings.NewReader(`{"owner":"alice","name":"failed"}`))
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 500 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	r = httptest.NewRequest("GET", "/repos/alice/failed", nil)
	r.Header.Set("Authorization", "Bearer secret")
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 404 {
		t.Fatalf("row remained: %d", w.Code)
	}
	if _, err := os.Stat(filepath.Join(dir, "repos", "alice", "failed.git")); !os.IsNotExist(err) {
		t.Fatalf("directory remained: %v", err)
	}
}

func TestConcurrentRepositoryCreation(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ts := httptest.NewServer(New(db, "secret"))
	defer ts.Close()
	const count = 8
	statuses := make(chan int, count)
	for i := 0; i < count; i++ {
		go func() {
			req, err := http.NewRequest("POST", ts.URL+"/repos", strings.NewReader(`{"owner":"alice","name":"race"}`))
			if err != nil {
				statuses <- 0
				return
			}
			req.Header.Set("Authorization", "Bearer secret")
			res, err := ts.Client().Do(req)
			if err != nil {
				statuses <- 0
				return
			}
			res.Body.Close()
			statuses <- res.StatusCode
		}()
	}
	created := 0
	for i := 0; i < count; i++ {
		status := <-statuses
		if status == 201 {
			created++
		} else if status != 422 {
			t.Errorf("unexpected status %d", status)
		}
	}
	if created != 1 {
		t.Fatalf("created %d repositories", created)
	}
	head, err := os.ReadFile(filepath.Join(dir, "repos", "alice", "race.git", "HEAD"))
	if err != nil || string(head) != "ref: refs/heads/main\n" {
		t.Fatalf("HEAD %q: %v", head, err)
	}
}

func TestContentsGitUnavailable(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, "secret")
	req := httptest.NewRequest("POST", "/repos", strings.NewReader(`{"owner":"alice","name":"repo"}`))
	req.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != 201 {
		t.Fatal(w.Body.String())
	}
	t.Setenv("PATH", t.TempDir())
	req = httptest.NewRequest("GET", "/repos/alice/repo/contents/file", nil)
	req.Header.Set("Authorization", "Bearer secret")
	w = httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != 500 {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
}

func TestDefaultBranchHEAD(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ts := httptest.NewServer(New(db, "secret"))
	defer ts.Close()
	request := func(method, path, body string, want int) []byte {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret")
		res, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != want {
			t.Fatalf("%s %s: %d: %s", method, path, res.StatusCode, b)
		}
		return b
	}
	git := func(where string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = where
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Bearer secret")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	request("POST", "/repos", `{"owner":"alice","name":"project","default_branch":"feature/start"}`, 201)
	remote := ts.URL + "/alice/project.git"
	work := filepath.Join(dir, "work")
	git(dir, "clone", remote, work)
	if branch := git(work, "symbolic-ref", "--short", "HEAD"); branch != "feature/start" {
		t.Fatalf("initial branch: %s", branch)
	}
	git(work, "config", "user.name", "test")
	git(work, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(work, "file"), []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	git(work, "add", "--", "file")
	git(work, "commit", "-m", "first")
	git(work, "push", "origin", "feature/start")
	git(work, "checkout", "-b", "next/branch")
	if err := os.WriteFile(filepath.Join(work, "file"), []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	git(work, "commit", "-am", "second")
	git(work, "push", "origin", "next/branch")
	request("PATCH", "/repos/alice/project", `{"name":"renamed","default_branch":"next/branch"}`, 200)
	if b := request("DELETE", "/repos/alice/renamed/git/refs/heads/next/branch", "", 422); string(bytes.TrimSpace(b)) != `{"message":"Reference does not exist"}` {
		t.Fatalf("delete new default branch: %s", b)
	}
	request("GET", "/repos/alice/renamed/git/refs/heads/next/branch", "", 200)
	request("DELETE", "/repos/alice/renamed/git/refs/heads/feature/start", "", 204)
	request("GET", "/repos/alice/renamed/git/refs/heads/feature/start", "", 404)
	if head, err := os.ReadFile(filepath.Join(dir, "repos", "alice", "renamed.git", "HEAD")); err != nil || string(head) != "ref: refs/heads/next/branch\n" {
		t.Fatalf("HEAD after deleting old default: %q %v", head, err)
	}
	second := filepath.Join(dir, "second")
	git(dir, "clone", ts.URL+"/alice/renamed.git", second)
	if branch := git(second, "symbolic-ref", "--short", "HEAD"); branch != "next/branch" {
		t.Fatalf("updated branch: %s", branch)
	}
	data, err := os.ReadFile(filepath.Join(second, "file"))
	if err != nil || string(data) != "second" {
		t.Fatalf("clone: %q %v", data, err)
	}
	var file struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(request("GET", "/repos/alice/renamed/contents/file", "", 200), &file); err != nil || file.Content != base64.StdEncoding.EncodeToString([]byte("second")) {
		t.Fatalf("contents: %+v %v", file, err)
	}
	// A failed rename after changing HEAD must restore both metadata and HEAD.
	stale := filepath.Join(dir, "repos", "alice", "stale.git")
	if err := os.Mkdir(stale, 0700); err != nil {
		t.Fatal(err)
	}
	request("PATCH", "/repos/alice/renamed", `{"name":"stale","default_branch":"feature/start"}`, 422)
	head, err := os.ReadFile(filepath.Join(dir, "repos", "alice", "renamed.git", "HEAD"))
	if err != nil || string(head) != "ref: refs/heads/next/branch\n" {
		t.Fatalf("rollback HEAD: %q %v", head, err)
	}
	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(request("GET", "/repos/alice/renamed", "", 200), &repo); err != nil || repo.DefaultBranch != "next/branch" {
		t.Fatalf("rollback metadata: %+v %v", repo, err)
	}
}

func TestDefaultBranchUpdateGitFailure(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, "secret")
	request := func(method, path, body string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	request("POST", "/repos", `{"owner":"alice","name":"repo"}`, 201)
	t.Setenv("PATH", t.TempDir())
	request("PATCH", "/repos/alice/repo", `{"default_branch":"trunk"}`, 500)
	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(request("GET", "/repos/alice/repo", "", 200), &repo); err != nil || repo.DefaultBranch != "main" {
		t.Fatalf("metadata: %+v %v", repo, err)
	}
	head, err := os.ReadFile(filepath.Join(dir, "repos", "alice", "repo.git", "HEAD"))
	if err != nil || string(head) != "ref: refs/heads/main\n" {
		t.Fatalf("HEAD: %q %v", head, err)
	}
}
