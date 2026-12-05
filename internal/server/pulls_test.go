package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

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
}
