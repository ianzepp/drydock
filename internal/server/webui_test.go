package server

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWebUIBrowseAndEscape(t *testing.T) {
	f := newPullFixture(t)
	// Put an HTML payload into the git patch as well as every kind of stored text.
	testGit(t, f.work, "checkout", "feature")
	if err := os.WriteFile(filepath.Join(f.work, "other.txt"), []byte("<script>alert(1)</script>\n"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.work, "add", "other.txt")
	testGit(t, f.work, "commit", "-m", "payload")
	testGit(t, f.work, "push", "origin", "feature")
	f.request("POST", "/repos/acme/demo/issues", `{"title":"issue <script>alert(1)</script>","body":"issue body <script>alert(1)</script>"}`, 201)
	f.request("POST", "/repos/acme/demo/issues", `{"title":"dependency"}`, 201)
	f.request("POST", "/repos/acme/demo/pulls", `{"title":"pull <script>alert(1)</script>","body":"pull body <script>alert(1)</script>","head":"feature","base":"main"}`, 201)
	// Advance the head after creating the pull; checks must follow the live ref.
	if err := os.WriteFile(filepath.Join(f.work, "other.txt"), []byte("<script>alert(1)</script>\nnew line\n"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.work, "add", "other.txt")
	testGit(t, f.work, "commit", "-m", "advance feature")
	testGit(t, f.work, "push", "origin", "feature")
	sha := testGit(t, f.work, "rev-parse", "HEAD")
	f.request("POST", "/repos/acme/demo/labels", `{"name":"needs:human","color":"ffffff"}`, 201)
	f.request("POST", "/repos/acme/demo/issues/1/labels", `{"labels":["needs:human"]}`, 200)
	f.request("POST", "/repos/acme/demo/issues/1/comments", `{"body":"issue comment <script>alert(1)</script>"}`, 201)
	f.request("POST", "/repos/acme/demo/issues/3/comments", `{"body":"pull comment <script>alert(1)</script>"}`, 201)
	f.request("POST", "/repos/acme/demo/pulls/3/reviews", `{"event":"APPROVE","body":"review <script>alert(1)</script>"}`, 201)
	f.request("POST", "/repos/acme/demo/pulls/3/comments", `{"body":"inline <script>alert(1)</script>","path":"other.txt","line":1,"commit_id":"`+sha+`"}`, 201)
	f.request("POST", "/repos/acme/demo/commits/"+sha+"/check-runs", `{"name":"check <script>alert(1)</script>","status":"completed","conclusion":"success"}`, 201)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.db.DB.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO issue_dependencies(issue_id,depends_on_id) SELECT a.id,b.id FROM issues a,issues b WHERE a.number=1 AND b.number=2`)
	exec(`INSERT INTO labels(repo_id,name) VALUES((SELECT id FROM repos WHERE owner='acme' AND name='demo'),?)`, `<script>label</script>`)
	exec(`INSERT INTO issue_labels(issue_id,label_id) SELECT i.id,l.id FROM issues i,labels l WHERE i.number=1 AND l.name=?`, `<script>label</script>`)
	for i := 0; i < 105; i++ {
		exec(`INSERT INTO issue_comments(issue_id,body) SELECT id,? FROM issues WHERE number=1`, fmt.Sprintf("thread message %d", i))
	}
	exec(`INSERT INTO sub_issues(parent_id,child_id) SELECT a.id,b.id FROM issues a,issues b WHERE a.number=1 AND b.number=2`)
	var repoID int64
	if err := f.db.DB.QueryRow(`SELECT id FROM repos WHERE owner='acme' AND name='demo'`).Scan(&repoID); err != nil {
		t.Fatal(err)
	}
	logDir := filepath.Join(f.db.DataDir, "logs")
	if err := os.MkdirAll(logDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(logDir, "test.log")
	if err := os.WriteFile(path, []byte("log <script>alert(1)</script>"), 0600); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO workflow_runs(repo_id,name,status,conclusion) VALUES(?,?,?,?)`, repoID, "workflow <script>alert(1)</script>", "completed", "success")
	var runID int64
	if err := f.db.DB.QueryRow(`SELECT id FROM workflow_runs WHERE repo_id=?`, repoID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO workflow_jobs(workflow_run_id,name,status,log_path) VALUES(?,?,?,?)`, runID, "job <script>alert(1)</script>", "completed", path)
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"/ui", []string{"acme/demo", "2 open issues", "1 open pull requests"}},
		{"/ui/acme/demo/issues?state=all&label=needs%3Ahuman", []string{"issue &lt;script&gt;", "needs:human", "&lt;script&gt;label&lt;/script&gt;", "blocked_by: 1"}},
		{"/ui/acme/demo/issues/1", []string{"issue body &lt;script&gt;", "issue comment &lt;script&gt;", "thread message 104", "Blocked by", "Sub-issues", "/ui/acme/demo/issues/2"}},
		{"/ui/acme/demo/issues/2", []string{"Blocking", "/ui/acme/demo/issues/1"}},
		{"/ui/acme/demo/pulls", []string{"pull &lt;script&gt;", "check &lt;script&gt;"}},
		{"/ui/acme/demo/pulls/3", []string{"pull body &lt;script&gt;", "review &lt;script&gt;", "pull comment &lt;script&gt;", "inline &lt;script&gt;", "check &lt;script&gt;", "other.txt", "&#43;&lt;script&gt;"}},
		{"/ui/acme/demo/runs", []string{"<table>", "workflow &lt;script&gt;", "completed", "success"}},
		{fmt.Sprintf("/ui/acme/demo/runs/%d", runID), []string{"job &lt;script&gt;", "log &lt;script&gt;"}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			b := string(f.request("GET", tc.path, "", 200))
			if strings.Contains(b, "<script>") {
				t.Fatalf("unescaped script: %s", b)
			}
			for _, want := range tc.want {
				if !strings.Contains(b, want) {
					t.Errorf("missing %q: %s", want, b)
				}
			}
		})
	}
	b := string(f.request("GET", "/ui/acme/demo/issues?state=open", "", 200))
	if !strings.Contains(b, "blocked_by: 0") {
		t.Fatal("missing zero blocker count")
	}
	exec(`UPDATE issues SET state='closed' WHERE number=2`)
	b = string(f.request("GET", "/ui/acme/demo/issues?state=closed", "", 200))
	if !strings.Contains(b, "dependency") {
		t.Fatal("closed issue missing")
	}
	bAll := string(f.request("GET", "/ui/acme/demo/issues?state=all", "", 200))
	if !strings.Contains(bAll, "dependency") || !strings.Contains(bAll, "issue &lt;script&gt;") {
		t.Fatal("all filter omitted issues")
	}
	bOpen := string(f.request("GET", "/ui/acme/demo/issues?state=open", "", 200))
	if strings.Contains(bOpen, "dependency") {
		t.Fatal("open filter included closed issue")
	}

	if strings.Contains(b, "issue &lt;script&gt;") {
		t.Fatal("closed filter included open issue")
	}
	b = string(f.request("GET", "/ui/acme/demo/issues?label=absent", "", 200))
	if strings.Contains(b, "issue &lt;script&gt;") {
		t.Fatal("label filter included nonmatching issue")
	}
	b = string(f.request("GET", "/ui/acme/demo/issues?label=%22%3E%3Cscript%3E", "", 200))
	if strings.Contains(b, `<script>`) || !strings.Contains(b, `&#34;&gt;&lt;script&gt;`) {
		t.Fatal("unsafe filter value", b)
	}
	f.request("GET", "/ui/acme/demo/issues?state=invalid", "", 400)
	f.request("GET", "/ui/acme/demo/issues/0", "", 404)
	f.request("GET", "/ui/acme/demo/issues/999", "", 404)
	f.request("GET", "/ui/acme/demo/runs/999", "", 404)
	f.request("GET", "/ui/acme/missing/issues", "", 404)
}

func TestWebUIPullDetailWithoutBaseBranch(t *testing.T) {
	f := newPullFixture(t)
	testGit(t, f.work, "branch", "staging", "main")
	testGit(t, f.work, "push", "origin", "staging")
	f.request("POST", "/repos/acme/demo/pulls", `{"title":"orphaned base","body":"pull body survives","head":"feature","base":"staging"}`, 201)
	f.request("POST", "/repos/acme/demo/issues/1/comments", `{"body":"discussion survives"}`, 201)
	f.request("POST", "/repos/acme/demo/pulls/1/reviews", `{"event":"APPROVE","body":"review survives"}`, 201)
	f.request("POST", "/repos/acme/demo/commits/"+f.feat+"/check-runs", `{"name":"build survives","status":"completed","conclusion":"success"}`, 201)
	// Deleting the base ref leaves the pull request record readable but its diff unavailable.
	testGit(t, f.bare, "update-ref", "-d", "refs/heads/staging")

	b := string(f.request("GET", "/ui/acme/demo/pulls/1", "", 200))
	for _, want := range []string{"orphaned base", "pull body survives", "build survives", "review survives", "discussion survives", "Changed files", "Diff unavailable"} {
		if !strings.Contains(b, want) {
			t.Errorf("missing %q: %s", want, b)
		}
	}
}

func TestWebUILabelFilterCaseInsensitive(t *testing.T) {
	f := newPullFixture(t)
	f.request("POST", "/repos/acme/demo/issues", `{"title":"mixed case"}`, 201)
	f.request("POST", "/repos/acme/demo/labels", `{"name":"Needs:Human","color":"ffffff"}`, 201)
	f.request("POST", "/repos/acme/demo/issues/1/labels", `{"labels":["Needs:Human"]}`, 200)
	for _, label := range []string{"needs%3Ahuman", "NEEDS%3AHUMAN", "Needs%3AHuman"} {
		b := string(f.request("GET", "/ui/acme/demo/issues?state=open&label="+label, "", 200))
		if !strings.Contains(b, "mixed case") {
			t.Fatalf("label filter %q did not match mixed-case stored label: %s", label, b)
		}
		if !strings.Contains(b, "Needs:Human") {
			t.Fatalf("label filter %q omitted label badge: %s", label, b)
		}
	}
}

func TestWebUIAuthenticationAndReadOnly(t *testing.T) {
	f := newPullFixture(t)
	s := New(f.db, "secret")
	for _, tc := range []struct {
		path, method, remote, auth string
		noAuth                     bool
		want                       int
	}{
		{"/ui", "GET", "127.0.0.1:1000", "", false, 401},
		{"/ui/acme/demo/issues", "GET", "127.0.0.1:1000", "", false, 401},
		{"/ui", "GET", "127.0.0.1:1000", "Basic dXNlcjpzZWNyZXQ=", false, 200},
		{"/", "GET", "127.0.0.1:1000", "Bearer secret", false, 302},
		{"/ui", "GET", "127.0.0.1:1000", "", true, 200},
		{"/ui", "GET", "192.0.2.1:1000", "", true, 401},
		{"/repos/acme/demo", "GET", "127.0.0.1:1000", "", true, 401},
		{"/ui/acme/demo/issues", "POST", "127.0.0.1:1000", "", true, 405},
	} {
		s.SetUINoAuth(tc.noAuth)
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.RemoteAddr = tc.remote
		r.Host = "127.0.0.1:8080"
		r.Header.Set("Authorization", tc.auth)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s %s: %d want %d: %s", tc.method, tc.path, w.Code, tc.want, w.Body.String())
		}
		if tc.path == "/" && w.Header().Get("Location") != "/ui" {
			t.Errorf("redirect: %s", w.Header().Get("Location"))
		}
	}
	s.SetUINoAuth(true)
	r := httptest.NewRequest("GET", "http://attacker.example/ui", nil)
	r.RemoteAddr = "127.0.0.1:1000"
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatalf("untrusted host: %d", w.Code)
	}

}

func TestWebUIRelationsAndRunIsolation(t *testing.T) {
	f := newPullFixture(t)
	f.request("POST", "/repos", `{"owner":"other","name":"repo"}`, 201)
	f.request("POST", "/repos/acme/demo/issues", `{"title":"parent"}`, 201)
	f.request("POST", "/repos/other/repo/issues", `{"title":"external"}`, 201)
	if _, err := f.db.DB.Exec(`INSERT INTO issue_dependencies(issue_id,depends_on_id) SELECT a.id,b.id FROM issues a JOIN repos ar ON ar.id=a.repo_id JOIN issues b JOIN repos br ON br.id=b.repo_id WHERE ar.owner='acme' AND br.owner='other'`); err != nil {
		t.Fatal(err)
	}
	b := string(f.request("GET", "/ui/acme/demo/issues/1", "", 200))
	if !strings.Contains(b, `href="/ui/other/repo/issues/1"`) || !strings.Contains(b, "external") {
		t.Fatalf("missing cross-repository dependency: %s", b)
	}
	var runID int64
	if err := f.db.DB.QueryRow(`INSERT INTO workflow_runs(repo_id,name,status) SELECT id,'run','queued' FROM repos WHERE owner='other' RETURNING id`).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.DB.Exec(`INSERT INTO workflow_jobs(workflow_run_id,name,status,log_path) VALUES(?,?,?,?)`, runID, "waiting", "queued", "/etc/passwd"); err != nil {
		t.Fatal(err)
	}
	f.request("GET", fmt.Sprintf("/ui/acme/demo/runs/%d", runID), "", 404)
	b = string(f.request("GET", fmt.Sprintf("/ui/other/repo/runs/%d", runID), "", 200))
	if !strings.Contains(b, "Log not available") || strings.Contains(b, "root:") {
		t.Fatal("unsafe or missing log handling", b)
	}
}
