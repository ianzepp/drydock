package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ianzepp/drydock/internal/gitstore"
	"github.com/ianzepp/drydock/internal/store"
)

type pullFixture struct {
	t    *testing.T
	srv  *httptest.Server
	db   *store.Store
	bare string
	work string
	main string
	feat string
	conf string
}

func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newPullFixture(t *testing.T) *pullFixture {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "drydock.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := t.Context()
	if _, err = db.CreateRepo(ctx, "acme", "demo", false, "main", true); err != nil {
		t.Fatal(err)
	}
	g := gitstore.New(db.DataDir)
	if err = g.Init(ctx, "acme", "demo", "main"); err != nil {
		t.Fatal(err)
	}
	bare := g.Path("acme", "demo")
	work := filepath.Join(dir, "work")
	if _, err = os.Stat(work); os.IsNotExist(err) {
		testGit(t, dir, "init", "-b", "main", work)
	}
	testGit(t, work, "config", "user.name", "test")
	testGit(t, work, "config", "user.email", "test@example.com")
	if err = os.WriteFile(filepath.Join(work, "file.txt"), []byte("one\n"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, work, "add", "file.txt")
	testGit(t, work, "commit", "-m", "base")
	testGit(t, work, "remote", "add", "origin", bare)
	testGit(t, work, "push", "origin", "main")
	main := testGit(t, work, "rev-parse", "HEAD")

	testGit(t, work, "checkout", "-b", "feature")
	if err = os.WriteFile(filepath.Join(work, "other.txt"), []byte("two\n"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, work, "add", "other.txt")
	testGit(t, work, "commit", "-m", "feature work")
	testGit(t, work, "push", "origin", "feature")
	feat := testGit(t, work, "rev-parse", "HEAD")

	testGit(t, work, "checkout", "main")
	testGit(t, work, "checkout", "-b", "conflict")
	if err = os.WriteFile(filepath.Join(work, "file.txt"), []byte("conflicting\n"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, work, "add", "file.txt")
	testGit(t, work, "commit", "-m", "conflict work")
	testGit(t, work, "push", "origin", "conflict")
	conf := testGit(t, work, "rev-parse", "HEAD")

	testGit(t, work, "checkout", "main")
	if err = os.WriteFile(filepath.Join(work, "file.txt"), []byte("main change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, work, "add", "file.txt")
	testGit(t, work, "commit", "-m", "advance main")
	testGit(t, work, "push", "origin", "main")
	main = testGit(t, work, "rev-parse", "HEAD")

	srv := httptest.NewServer(New(db, "secret", "alice"))
	t.Cleanup(srv.Close)
	return &pullFixture{t: t, srv: srv, db: db, bare: bare, work: work, main: main, feat: feat, conf: conf}
}

func (f *pullFixture) request(method, path, body string, want int) []byte {
	f.t.Helper()
	req, err := http.NewRequest(method, f.srv.URL+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer secret")
	res, err := f.srv.Client().Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != want {
		f.t.Fatalf("%s %s: %d want %d: %s", method, path, res.StatusCode, want, b)
	}
	return b
}

func TestPullRequestLifecycle(t *testing.T) {
	f := newPullFixture(t)
	var issue map[string]any
	if err := json.Unmarshal(f.request("POST", "/repos/acme/demo/issues", `{"title":"bug","body":"fix me"}`, 201), &issue); err != nil {
		t.Fatal(err)
	}
	number := int64(issue["number"].(float64))
	if number != 1 {
		t.Fatalf("issue number %d", number)
	}

	var pr pullRequest
	body := `{"title":"Feature","body":"Fixes #1","head":"acme:feature","base":"main"}`
	if err := json.Unmarshal(f.request("POST", "/repos/acme/demo/pulls", body, 201), &pr); err != nil {
		t.Fatal(err)
	}
	if pr.Number != 2 || pr.State != "open" || !pr.Mergeable || pr.MergeableState != "clean" || pr.Head.SHA != f.feat || pr.Head.Ref != "feature" || pr.Base.SHA != f.main || pr.Head.Repo.FullName != "acme/demo" {
		t.Fatalf("pull: %+v", pr)
	}
	f.request("POST", "/repos/acme/demo/pulls", `{"title":"bad","head":"missing","base":"main"}`, 422)

	var got pullRequest
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/pulls/2", "", 200), &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != pr.ID || got.MergeableState != "clean" {
		t.Fatalf("get: %+v", got)
	}
	var list []pullRequest
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/pulls?state=open&head=acme:feature&base=main", "", 200), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Number != 2 {
		t.Fatalf("list: %+v", list)
	}

	var files []pullFile
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/pulls/2/files", "", 200), &files); err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Filename != "other.txt" || files[0].Additions != 1 || files[0].Deletions != 0 || !strings.Contains(files[0].Patch, "+two") {
		t.Fatalf("files: %+v", files)
	}

	var review pullReview
	if err := json.Unmarshal(f.request("POST", "/repos/acme/demo/pulls/2/reviews", `{"event":"APPROVE","body":"looks good","comments":[{"path":"file.txt","line":2,"body":"nit"}]}`, 201), &review); err != nil {
		t.Fatal(err)
	}
	if review.State != "APPROVED" || review.CommitID != f.feat || review.User.Login != "alice" {
		t.Fatalf("review: %+v", review)
	}
	if !strings.HasSuffix(review.HTMLURL, "/pull/2#pullrequestreview-"+strconv.FormatInt(review.ID, 10)) || !strings.HasSuffix(review.PullRequestURL, "/pulls/2") {
		t.Fatalf("review urls: %+v", review)
	}
	f.request("POST", "/repos/acme/demo/pulls/2/reviews", `{"event":"NOPE"}`, 422)
	var reviews []pullReview
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/pulls/2/reviews", "", 200), &reviews); err != nil || len(reviews) != 1 {
		t.Fatalf("reviews: %+v %v", reviews, err)
	}

	var comment reviewComment
	if err := json.Unmarshal(f.request("POST", "/repos/acme/demo/pulls/2/comments", `{"body":"inline","path":"file.txt","line":2,"commit_id":"`+f.feat+`"}`, 201), &comment); err != nil {
		t.Fatal(err)
	}
	if comment.Path != "file.txt" || comment.Body != "inline" {
		t.Fatalf("comment: %+v", comment)
	}
	var comments []reviewComment
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/pulls/2/comments", "", 200), &comments); err != nil || len(comments) != 2 || comments[0].Body != "nit" {
		t.Fatalf("comments: %+v %v", comments, err)
	}

	var run checkRun
	if err := json.Unmarshal(f.request("POST", "/repos/acme/demo/commits/"+f.feat+"/check-runs", `{"name":"build","head_sha":"`+f.feat+`","status":"in_progress"}`, 201), &run); err != nil {
		t.Fatal(err)
	}
	var runs struct {
		TotalCount int        `json:"total_count"`
		CheckRuns  []checkRun `json:"check_runs"`
	}
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/commits/"+f.feat+"/check-runs", "", 200), &runs); err != nil || runs.TotalCount != 1 || runs.CheckRuns[0].Name != "build" {
		t.Fatalf("runs: %+v %v", runs, err)
	}
	var patched checkRun
	if err := json.Unmarshal(f.request("PATCH", "/repos/acme/demo/check-runs/"+strconv.FormatInt(run.ID, 10), `{"status":"completed","conclusion":"success"}`, 200), &patched); err != nil {
		t.Fatal(err)
	}
	if patched.Status != "completed" || patched.Conclusion != "success" {
		t.Fatalf("patched: %+v", patched)
	}

	f.request("POST", "/repos/acme/demo/commits/"+f.feat+"/statuses", `{"state":"failure","context":"ci","description":"broken"}`, 201)
	f.request("POST", "/repos/acme/demo/commits/"+f.feat+"/statuses", `{"state":"success","context":"ci","description":"fixed"}`, 201)
	var combined struct {
		State      string         `json:"state"`
		TotalCount int            `json:"total_count"`
		Statuses   []commitStatus `json:"statuses"`
	}
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/commits/"+f.feat+"/status", "", 200), &combined); err != nil {
		t.Fatal(err)
	}
	if combined.State != "success" || combined.TotalCount != 1 || combined.Statuses[0].Description != "fixed" {
		t.Fatalf("combined: %+v", combined)
	}
	var statuses []commitStatus
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/commits/"+f.feat+"/statuses", "", 200), &statuses); err != nil || len(statuses) != 2 {
		t.Fatalf("statuses: %+v %v", statuses, err)
	}

	f.request("PUT", "/repos/acme/demo/pulls/2/merge", `{"sha":"`+f.main+`","merge_method":"squash"}`, 409)

	var conflict pullRequest
	if err := json.Unmarshal(f.request("POST", "/repos/acme/demo/pulls", `{"title":"Conflict","head":"conflict","base":"main"}`, 201), &conflict); err != nil {
		t.Fatal(err)
	}
	if conflict.Mergeable || conflict.MergeableState != "dirty" {
		t.Fatalf("conflict mergeable: %+v", conflict)
	}
	f.request("PUT", "/repos/acme/demo/pulls/3/merge", `{"merge_method":"squash"}`, 409)

	var merged struct {
		SHA     string `json:"sha"`
		Merged  bool   `json:"merged"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(f.request("PUT", "/repos/acme/demo/pulls/2/merge", `{"sha":"`+f.feat+`","merge_method":"squash"}`, 200), &merged); err != nil {
		t.Fatal(err)
	}
	if !merged.Merged || merged.SHA == "" {
		t.Fatalf("merge: %+v", merged)
	}
	if main := testGit(t, f.bare, "rev-parse", "refs/heads/main"); main != merged.SHA {
		t.Fatalf("main %s != %s", main, merged.SHA)
	}
	if testGit(t, f.bare, "show", merged.SHA+":other.txt") != "two" {
		t.Fatal("squash content missing")
	}
	if testGit(t, f.bare, "show", merged.SHA+":file.txt") != "main change" {
		t.Fatal("base content not preserved")
	}
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/pulls/2", "", 200), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Merged || got.State != "closed" || got.MergedAt == nil || got.MergeCommitSHA == nil || *got.MergeCommitSHA != merged.SHA {
		t.Fatalf("merged pull: %+v", got)
	}
	var closed map[string]any
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/issues/1", "", 200), &closed); err != nil {
		t.Fatal(err)
	}
	if closed["state"] != "closed" || closed["closed_at"] == nil {
		t.Fatalf("issue not closed: %+v", closed)
	}
	f.request("GET", "/repos/acme/demo/branches/feature", "", 404)
	// The reviewed commit must survive maintenance even without its branch.
	beforePrune := f.request("GET", "/repos/acme/demo/pulls/2/files", "", 200)
	testGit(t, f.bare, "reflog", "expire", "--expire=now", "--all")
	testGit(t, f.bare, "gc", "--prune=now")
	afterPrune := f.request("GET", "/repos/acme/demo/pulls/2/files", "", 200)
	if string(afterPrune) != string(beforePrune) {
		t.Fatalf("files changed after pruning: before %s, after %s", beforePrune, afterPrune)
	}
	var prunedFiles []pullFile
	if err := json.Unmarshal(afterPrune, &prunedFiles); err != nil {
		t.Fatal(err)
	}
	if len(prunedFiles) != 1 || prunedFiles[0].Filename != "other.txt" || !strings.Contains(prunedFiles[0].Patch, "+two") {
		t.Fatalf("files after pruning: %+v", prunedFiles)
	}
	// Recreating the deleted branch must not change the merged review snapshot.
	testGit(t, f.bare, "update-ref", "refs/heads/feature", f.conf)
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/pulls/2", "", 200), &got); err != nil {
		t.Fatal(err)
	}
	if got.Head.SHA != f.feat {
		t.Fatalf("merged head changed: %s, want %s", got.Head.SHA, f.feat)
	}
	var mergedFiles []pullFile
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/pulls/2/files", "", 200), &mergedFiles); err != nil {
		t.Fatal(err)
	}
	if len(mergedFiles) != 1 || mergedFiles[0].Filename != "other.txt" || !strings.Contains(mergedFiles[0].Patch, "+two") {
		t.Fatalf("merged files: %+v", mergedFiles)
	}
}

func TestPullFilesRenameAndQuotedPaths(t *testing.T) {
	f := newPullFixture(t)
	tabName := "tab\tname.txt"
	// The tab-named file has to exist on the base branch so the feature can
	// modify it rather than add it.
	testGit(t, f.work, "checkout", "main")
	if err := os.WriteFile(filepath.Join(f.work, tabName), []byte("one\n"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.work, "add", "--", tabName)
	testGit(t, f.work, "commit", "-m", "add tab file")
	testGit(t, f.work, "push", "origin", "main")

	testGit(t, f.work, "checkout", "-b", "paths")
	testGit(t, f.work, "mv", "file.txt", "renamed.txt")
	if err := os.WriteFile(filepath.Join(f.work, tabName), []byte("one\ntwo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.work, "add", "--", tabName)
	testGit(t, f.work, "commit", "-m", "rename and edit quoted path")
	testGit(t, f.work, "push", "origin", "paths")

	var pr pullRequest
	if err := json.Unmarshal(f.request("POST", "/repos/acme/demo/pulls", `{"title":"paths","head":"acme:paths","base":"main"}`, 201), &pr); err != nil {
		t.Fatal(err)
	}
	var files []pullFile
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/pulls/"+strconv.FormatInt(pr.Number, 10)+"/files", "", 200), &files); err != nil {
		t.Fatal(err)
	}
	byName := map[string]pullFile{}
	for _, file := range files {
		byName[file.Filename] = file
	}
	if len(files) != 2 {
		t.Fatalf("files: %+v", files)
	}
	renamed, ok := byName["renamed.txt"]
	if !ok || renamed.Status != "renamed" || renamed.PreviousFilename != "file.txt" || !strings.Contains(renamed.Patch, "rename to renamed.txt") {
		t.Fatalf("rename: %+v", files)
	}
	tabbed, ok := byName[tabName]
	if !ok || tabbed.Status != "modified" || tabbed.Additions != 1 || !strings.Contains(tabbed.Patch, "+two") {
		t.Fatalf("tab file: %+v", files)
	}
}

func TestMergeRefsPinnedHead(t *testing.T) {
	f := newPullFixture(t)
	s := New(f.db, "secret", "alice")
	ctx := t.Context()
	baseSHA := testGit(t, f.bare, "rev-parse", "refs/heads/main")
	headSHA := testGit(t, f.bare, "rev-parse", "refs/heads/feature")
	newSHA := testGit(t, f.bare, "commit-tree", headSHA+"^{tree}", "-p", baseSHA, "-m", "squash")

	// A push to the head branch during the merge aborts the whole update.
	if err := s.updateMergeRefs(ctx, "acme", "demo", "main", baseSHA, newSHA, "feature", f.conf); !errors.Is(err, errHeadModified) {
		t.Fatalf("stale head: %v", err)
	}
	if got := testGit(t, f.bare, "rev-parse", "refs/heads/main"); got != baseSHA {
		t.Fatalf("base advanced on head mismatch: %s", got)
	}
	if out := testGit(t, f.bare, "for-each-ref", "--format=%(refname)", "refs/drydock/merged-heads"); out != "" {
		t.Fatalf("retention ref created on failed transaction: %s", out)
	}

	// A concurrent base push aborts too, and the head stays put.
	if err := s.updateMergeRefs(ctx, "acme", "demo", "main", f.conf, newSHA, "feature", headSHA); !errors.Is(err, errBaseModified) {
		t.Fatalf("stale base: %v", err)
	}
	if got := testGit(t, f.bare, "rev-parse", "refs/heads/feature"); got != headSHA {
		t.Fatalf("head moved on base mismatch: %s", got)
	}

	// A conflicting internal ref must not allow the base to advance.
	blocker := "refs/drydock/merged-heads/" + headSHA + "/blocker"
	testGit(t, f.bare, "update-ref", blocker, headSHA)
	if err := s.updateMergeRefs(ctx, "acme", "demo", "main", baseSHA, newSHA, "feature", headSHA); err == nil || errors.Is(err, errBaseModified) || errors.Is(err, errHeadModified) {
		t.Fatalf("retention failure: %v", err)
	}
	if got := testGit(t, f.bare, "rev-parse", "refs/heads/main"); got != baseSHA {
		t.Fatalf("base advanced on retention failure: %s", got)
	}
	testGit(t, f.bare, "update-ref", "-d", blocker)

	// Matching values advance the base and pin the head without moving it.
	if err := s.updateMergeRefs(ctx, "acme", "demo", "main", baseSHA, newSHA, "feature", headSHA); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := testGit(t, f.bare, "rev-parse", "refs/heads/main"); got != newSHA {
		t.Fatalf("base not advanced: %s", got)
	}
	if got := testGit(t, f.bare, "rev-parse", "refs/heads/feature"); got != headSHA {
		t.Fatalf("head moved: %s", got)
	}
	if got := testGit(t, f.bare, "rev-parse", "refs/drydock/merged-heads/"+headSHA); got != headSHA {
		t.Fatalf("retained head: %s", got)
	}

	// Rewind only fires while the base still sits at the squash commit.
	s.rewindMergeBase(ctx, "acme", "demo", "main", baseSHA, newSHA)
	if got := testGit(t, f.bare, "rev-parse", "refs/heads/main"); got != baseSHA {
		t.Fatalf("rewind: %s", got)
	}
	testGit(t, f.bare, "update-ref", "--", "refs/heads/main", newSHA, baseSHA)
	testGit(t, f.bare, "update-ref", "--", "refs/heads/main", f.conf, newSHA)
	s.rewindMergeBase(ctx, "acme", "demo", "main", baseSHA, newSHA)
	if got := testGit(t, f.bare, "rev-parse", "refs/heads/main"); got != f.conf {
		t.Fatalf("rewind clobbered a newer push: %s", got)
	}
}

func TestMergeStaysConsistentWhenDatabaseFails(t *testing.T) {
	f := newPullFixture(t)
	var pr pullRequest
	if err := json.Unmarshal(f.request("POST", "/repos/acme/demo/pulls", `{"title":"Feature","head":"feature","base":"main"}`, 201), &pr); err != nil {
		t.Fatal(err)
	}
	mainBefore := testGit(t, f.bare, "rev-parse", "refs/heads/main")

	// Hold the SQLite write lock from a second pool so the merge's database
	// writes block until the request gives up.
	blocker, err := sql.Open("sqlite", "file:"+f.db.DataDir+"/drydock.db?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	lock, err := blocker.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	rollback := func() { _, _ = lock.ExecContext(context.Background(), "ROLLBACK") }
	defer rollback()
	if _, err = lock.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}

	// The merge request is canceled while blocked on the write lock; neither
	// the base ref nor the pull request may move.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, f.srv.URL+"/repos/acme/demo/pulls/1/merge", strings.NewReader(`{"merge_method":"squash"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer secret")
	_, _ = f.srv.Client().Do(req)
	cancel()

	if got := testGit(t, f.bare, "rev-parse", "refs/heads/main"); got != mainBefore {
		t.Fatalf("base advanced on failed merge: %s", got)
	}
	var got pullRequest
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/pulls/1", "", 200), &got); err != nil {
		t.Fatal(err)
	}
	if got.State != "open" || got.Merged {
		t.Fatalf("pull mutated on failed merge: %+v", got)
	}

	// Releasing the lock makes the merge retryable.
	rollback()
	f.request("PUT", "/repos/acme/demo/pulls/1/merge", `{"merge_method":"squash"}`, 200)
	if got := testGit(t, f.bare, "rev-parse", "refs/heads/main"); got == mainBefore {
		t.Fatal("retry did not advance base")
	}
}

func TestMergeCanceledAfterRefTransaction(t *testing.T) {
	f := newPullFixture(t)
	f.request("POST", "/repos/acme/demo/pulls", `{"title":"Feature","head":"feature","base":"main"}`, 201)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "committed")
	// Run the real transaction, then remain alive until the request is canceled.
	script := "#!/bin/sh\ncase \" $* \" in\n  *' update-ref --stdin '*)\n    " + strconv.Quote(realGit) + " \"$@\" || exit $?\n    : > " + strconv.Quote(marker) + "\n    exec sleep 30;;\nesac\nexec " + strconv.Quote(realGit) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodPut, "/repos/acme/demo/pulls/1/merge", strings.NewReader(`{"merge_method":"squash"}`)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer secret")
	done := make(chan struct{})
	go func() { New(f.db, "secret", "alice").ServeHTTP(httptest.NewRecorder(), req); close(done) }()
	deadline := time.After(10 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case <-done:
			t.Fatal("merge exited before ref transaction")
		case <-deadline:
			t.Fatal("timed out waiting for ref transaction")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if got := testGit(t, f.bare, "rev-parse", "refs/heads/main"); got == f.main {
		t.Fatal("transaction did not advance base")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("merge did not stop")
	}
	if got := testGit(t, f.bare, "rev-parse", "refs/heads/main"); got != f.main {
		t.Fatalf("base not rewound: %s", got)
	}
	var pr pullRequest
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/pulls/1", "", 200), &pr); err != nil {
		t.Fatal(err)
	}
	if pr.Merged || pr.State != "open" {
		t.Fatalf("pull mutated: %+v", pr)
	}
}

func TestMergeRejectsConcurrentPullChanges(t *testing.T) {
	for _, tc := range []struct {
		name, patch string
	}{
		{"close", `{"state":"closed"}`},
		{"retarget", `{"base":"conflict"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPullFixture(t)
			f.request("POST", "/repos/acme/demo/pulls", `{"title":"Feature","head":"feature","base":"main"}`, 201)
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			marker, release := filepath.Join(dir, "paused"), filepath.Join(dir, "release")
			script := "#!/bin/sh\ncase \" $* \" in\n *' commit-tree '*)\n  : > " + strconv.Quote(marker) + "\n  while [ ! -f " + strconv.Quote(release) + " ]; do sleep 0.01; done;;\nesac\nexec " + strconv.Quote(realGit) + " \"$@\"\n"
			if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			defer os.WriteFile(release, nil, 0600)
			req := httptest.NewRequest(http.MethodPut, "/repos/acme/demo/pulls/1/merge", strings.NewReader(`{"merge_method":"squash"}`))
			req.Header.Set("Authorization", "Bearer secret")
			recorder := httptest.NewRecorder()
			done := make(chan struct{})
			go func() { New(f.db, "secret", "alice").ServeHTTP(recorder, req); close(done) }()
			deadline := time.After(10 * time.Second)
			for {
				if _, err := os.Stat(marker); err == nil {
					break
				}
				select {
				case <-done:
					t.Fatal("merge exited before squash preparation")
				case <-deadline:
					t.Fatal("timed out waiting for merge")
				case <-time.After(10 * time.Millisecond):
				}
			}
			f.request("PATCH", "/repos/acme/demo/pulls/1", tc.patch, 200)
			before := f.request("GET", "/repos/acme/demo/pulls/1", "", 200)
			refs := testGit(t, f.bare, "show-ref")
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("merge did not finish")
			}
			if recorder.Code != http.StatusMethodNotAllowed {
				t.Fatalf("merge status %d: %s", recorder.Code, recorder.Body.String())
			}
			if after := f.request("GET", "/repos/acme/demo/pulls/1", "", 200); string(after) != string(before) {
				t.Fatalf("pull changed: before %s after %s", before, after)
			}
			if after := testGit(t, f.bare, "show-ref"); after != refs {
				t.Fatalf("refs changed: before %s after %s", refs, after)
			}
		})
	}
}
