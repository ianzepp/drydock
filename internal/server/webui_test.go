package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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
		{"/", []string{"acme/<strong>demo</strong>", "2 open issues", "1 open pull request", "waiting on a human", "issue &lt;script&gt;"}},
		{"/acme", []string{"acme/<strong>demo</strong>"}},
		{"/acme/demo", []string{"file.txt", "advance main", "demo.git"}},
		{"/acme/demo/issues?q=" + url.QueryEscape(`is:issue label:"needs:human"`), []string{"issue &lt;script&gt;", "needs:human", "&lt;script&gt;label&lt;/script&gt;", "Blocked by 1"}},
		{"/acme/demo/issues/1", []string{"issue body &lt;script&gt;", "issue comment &lt;script&gt;", "thread message 104", "Blocked by", "Sub-issues", "/acme/demo/issues/2", "0 of 1"}},
		{"/acme/demo/issues/2", []string{"Blocking", "Parent issue", "/acme/demo/issues/1"}},
		{"/acme/demo/pulls", []string{"pull &lt;script&gt;", "check-success"}},
		{"/acme/demo/pull/3", []string{"pull body &lt;script&gt;", "review ", "approved these changes", "pull comment ", "inline ", "other.txt:1", "check &lt;script&gt;", "All checks have passed"}},
		{"/acme/demo/pull/3/files", []string{"other.txt", "&lt;script&gt;alert(1)&lt;/script&gt;", "diff-add"}},
		{"/acme/demo/pull/3/checks", []string{"check &lt;script&gt;"}},
		{"/acme/demo/actions", []string{"workflow &lt;script&gt;", "Completed", "Success"}},
		{fmt.Sprintf("/acme/demo/actions/runs/%d", runID), []string{"job &lt;script&gt;", "log &lt;script&gt;"}},
		{"/acme/demo/labels", []string{"needs:human", "1 open issue"}},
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
	titles := func(b []byte) string {
		var out []string
		for _, m := range regexp.MustCompile(`class="row-title" href="[^"]*">([^<]*)<`).FindAllSubmatch(b, -1) {
			out = append(out, string(m[1]))
		}
		return strings.Join(out, "|")
	}
	if got := titles(f.request("GET", "/acme/demo/issues", "", 200)); got != "dependency|issue &lt;script&gt;alert(1)&lt;/script&gt;" {
		t.Fatalf("default list: %s", got)
	}
	exec(`UPDATE issues SET state='closed' WHERE number=2`)
	for q, want := range map[string]string{
		"is:closed":           "dependency",
		"is:open":             "issue &lt;script&gt;alert(1)&lt;/script&gt;",
		"is:issue":            "dependency|issue &lt;script&gt;alert(1)&lt;/script&gt;",
		"label:absent":        "",
		"-label:needs:human":  "dependency",
		"no:label":            "dependency",
		"dependency":          "dependency",
		"#2":                  "dependency",
		"sort:created-asc":    "issue &lt;script&gt;alert(1)&lt;/script&gt;|dependency",
		"author:nobody":       "",
		`label:"NEEDS:HUMAN"`: "issue &lt;script&gt;alert(1)&lt;/script&gt;",
		"100%":                "",
	} {
		if got := titles(f.request("GET", "/acme/demo/issues?q="+url.QueryEscape(q), "", 200)); got != want {
			t.Errorf("q=%q: got %q want %q", q, got, want)
		}
	}
	// The older state= and label= parameters still filter.
	if got := titles(f.request("GET", "/acme/demo/issues?state=closed", "", 200)); got != "dependency" {
		t.Errorf("state=closed: %q", got)
	}
	if got := titles(f.request("GET", "/acme/demo/issues?state=all&label=needs%3Ahuman", "", 200)); got != "issue &lt;script&gt;alert(1)&lt;/script&gt;" {
		t.Errorf("label=: %q", got)
	}
	b := string(f.request("GET", "/acme/demo/issues?q=%22%3E%3Cscript%3E", "", 200))
	if strings.Contains(b, `<script>`) || !strings.Contains(b, `&#34;&gt;&lt;script&gt;`) {
		t.Fatal("unsafe filter value", b)
	}
	// /issues/N for a pull request goes to its pull page, as on GitHub.
	if b := string(f.request("GET", "/acme/demo/issues/3", "", 200)); !strings.Contains(b, "pull body &lt;script&gt;") {
		t.Fatal("issue path for pull did not redirect")
	}
	f.request("GET", "/acme/demo/issues?state=invalid", "", 400)
	f.request("GET", "/acme/demo/issues/0", "", 404)
	f.request("GET", "/acme/demo/issues/999", "", 404)
	f.request("GET", "/acme/demo/pull/1", "", 404)
	f.request("GET", "/acme/demo/actions/runs/999", "", 404)
	f.request("GET", "/acme/missing/issues", "", 404)
	f.request("GET", "/nobody", "", 404)
}

func TestWebUIPagination(t *testing.T) {
	f := newPullFixture(t)
	for i := 1; i <= 30; i++ {
		f.request("POST", "/repos/acme/demo/issues", fmt.Sprintf(`{"title":"issue number %d"}`, i), 201)
	}
	b := string(f.request("GET", "/acme/demo/issues", "", 200))
	if !strings.Contains(b, "issue number 30") || strings.Contains(b, "issue number 5<") || !strings.Contains(b, "Page 1 of 2") {
		t.Fatalf("first page: %s", b)
	}
	b = string(f.request("GET", "/acme/demo/issues?page=2", "", 200))
	if !strings.Contains(b, "issue number 5<") || strings.Contains(b, "issue number 30") {
		t.Fatalf("second page: %s", b)
	}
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

	b := string(f.request("GET", "/acme/demo/pull/1", "", 200))
	for _, want := range []string{"orphaned base", "pull body survives", "build survives", "review survives", "discussion survives", "Files changed"} {
		if !strings.Contains(b, want) {
			t.Errorf("missing %q: %s", want, b)
		}
	}
	b = string(f.request("GET", "/acme/demo/pull/1/files", "", 200))
	if !strings.Contains(b, "Diff unavailable") {
		t.Errorf("missing diff notice: %s", b)
	}
}

func TestWebUILabelFilterCaseInsensitive(t *testing.T) {
	f := newPullFixture(t)
	f.request("POST", "/repos/acme/demo/issues", `{"title":"mixed case"}`, 201)
	f.request("POST", "/repos/acme/demo/labels", `{"name":"Needs:Human","color":"ffffff"}`, 201)
	f.request("POST", "/repos/acme/demo/issues/1/labels", `{"labels":["Needs:Human"]}`, 200)
	for _, label := range []string{"needs%3Ahuman", "NEEDS%3AHUMAN", "Needs%3AHuman"} {
		b := string(f.request("GET", "/acme/demo/issues?state=open&label="+label, "", 200))
		if !strings.Contains(b, "mixed case") {
			t.Fatalf("label filter %q did not match mixed-case stored label: %s", label, b)
		}
		if !strings.Contains(b, "Needs:Human") {
			t.Fatalf("label filter %q omitted label badge: %s", label, b)
		}
	}
}

func TestWebUILegacyRedirects(t *testing.T) {
	f := newPullFixture(t)
	client := noRedirectClient(f.srv)
	for path, want := range map[string]string{
		"/ui":                              "/",
		"/ui/acme/demo/issues?state=all":   "/acme/demo/issues?state=all",
		"/ui/acme/demo/issues/4":           "/acme/demo/issues/4",
		"/ui/acme/demo/pulls":              "/acme/demo/pulls",
		"/ui/acme/demo/pulls/2":            "/acme/demo/pull/2",
		"/ui/acme/demo/runs":               "/acme/demo/actions",
		"/ui/acme/demo/runs/9":             "/acme/demo/actions/runs/9",
		"/acme/demo/pulls/2":               "/acme/demo/pull/2",
		"/-/login?return=%2Facme%2Fdemo":   "/acme/demo",
		"/-/login?return=%2F%2Fevil.test":  "/",
		"/-/login?return=https%3A%2F%2Fx/": "/",
	} {
		req, _ := http.NewRequest("GET", f.srv.URL+path, nil)
		req.SetBasicAuth("x", "secret")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode/100 != 3 || res.Header.Get("Location") != want {
			t.Errorf("%s: %d %q want %q", path, res.StatusCode, res.Header.Get("Location"), want)
		}
	}
	f.request("GET", "/ui/acme/demo/elsewhere", "", 404)
}

func TestWebUIAuthentication(t *testing.T) {
	f := newPullFixture(t)
	f.request("POST", "/repos/acme/demo/issues", `{"title":"auth target"}`, 201)
	s := New(f.db, "secret")
	for _, tc := range []struct {
		path, method, remote, auth string
		noAuth                     bool
		want                       int
	}{
		{"/", "GET", "127.0.0.1:1000", "", false, 401},
		{"/acme/demo/issues", "GET", "127.0.0.1:1000", "", false, 401},
		{"/", "GET", "127.0.0.1:1000", "Basic dXNlcjpzZWNyZXQ=", false, 200},
		{"/", "GET", "127.0.0.1:1000", "Bearer secret", false, 200},
		{"/ui", "GET", "127.0.0.1:1000", "Bearer secret", false, 301},
		{"/", "GET", "127.0.0.1:1000", "", true, 200},
		{"/acme/demo/issues/1", "GET", "127.0.0.1:1000", "", true, 200},
		{"/-/static/style.css", "GET", "127.0.0.1:1000", "", true, 200},
		{"/", "GET", "192.0.2.1:1000", "", true, 401},
		{"/repos/acme/demo", "GET", "127.0.0.1:1000", "", true, 401},
		{"/acme/demo.git/info/refs?service=git-upload-pack", "GET", "127.0.0.1:1000", "", true, 401},
		// Loopback access without the token is read-only.
		{"/acme/demo/issues/1/comment", "POST", "127.0.0.1:1000", "", true, 403},
		{"/acme/demo/issues/new", "GET", "127.0.0.1:1000", "", true, 303},
		{"/-/login", "GET", "127.0.0.1:1000", "", true, 401},
		{"/-/login", "GET", "127.0.0.1:1000", "Bearer secret", true, 303},
		{"/acme/demo/issues", "DELETE", "127.0.0.1:1000", "Bearer secret", false, 405},
		{"/acme/demo/issues", "POST", "127.0.0.1:1000", "Bearer secret", false, 403},
	} {
		s.SetUINoAuth(tc.noAuth)
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.RemoteAddr = tc.remote
		r.Host = "127.0.0.1:8080"
		r.Header.Set("Authorization", tc.auth)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s %s (noauth=%v): %d want %d: %s", tc.method, tc.path, tc.noAuth, w.Code, tc.want, w.Body.String())
		}
		if tc.path == "/-/login" && tc.want == 401 && w.Header().Get("WWW-Authenticate") == "" {
			t.Error("login did not challenge")
		}
	}
	// Read-only pages hide the write forms.
	s.SetUINoAuth(true)
	r := httptest.NewRequest("GET", "/acme/demo/issues/1", nil)
	r.RemoteAddr, r.Host = "127.0.0.1:1000", "127.0.0.1:8080"
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if b := w.Body.String(); strings.Contains(b, `name="csrf"`) || !strings.Contains(b, "Sign in") {
		t.Fatalf("read-only page offered forms: %s", b)
	}
	r = httptest.NewRequest("GET", "http://attacker.example/", nil)
	r.RemoteAddr = "127.0.0.1:1000"
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatalf("untrusted host: %d", w.Code)
	}
	// Owners named like API roots are never shadowed by the UI.
	r = httptest.NewRequest("GET", "/search/issues?q=x", nil)
	r.Header.Set("Authorization", "Bearer secret")
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("search served by UI: %s", w.Header().Get("Content-Type"))
	}
}

func noRedirectClient(srv *httptest.Server) *http.Client {
	c := *srv.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

type uiSession struct {
	t      *testing.T
	f      *pullFixture
	client *http.Client
	csrf   string
}

func newUISession(t *testing.T, f *pullFixture) *uiSession {
	s := &uiSession{t: t, f: f, client: noRedirectClient(f.srv)}
	b := string(f.request("GET", "/acme/demo/issues/new", "", 200))
	m := regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`).FindStringSubmatch(b)
	if m == nil {
		t.Fatalf("no csrf token: %s", b)
	}
	s.csrf = m[1]
	return s
}

// post submits a form and returns the redirect target, failing on any other status.
func (s *uiSession) post(path string, form url.Values, want int) string {
	s.t.Helper()
	if form.Get("csrf") == "" {
		form.Set("csrf", s.csrf)
	}
	req, _ := http.NewRequest("POST", s.f.srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", s.f.srv.URL)
	req.SetBasicAuth("me", "secret")
	res, err := s.client.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != want {
		s.t.Fatalf("POST %s: %d want %d: %s", path, res.StatusCode, want, b)
	}
	return res.Header.Get("Location")
}

func (s *uiSession) issue(n int) map[string]any {
	s.t.Helper()
	var v map[string]any
	if err := json.Unmarshal(s.f.request("GET", fmt.Sprintf("/repos/acme/demo/issues/%d", n), "", 200), &v); err != nil {
		s.t.Fatal(err)
	}
	return v
}

func labelNames(v map[string]any) string {
	var out []string
	for _, l := range v["labels"].([]any) {
		out = append(out, l.(map[string]any)["name"].(string))
	}
	return strings.Join(out, ",")
}

func TestWebUIWrites(t *testing.T) {
	f := newPullFixture(t)
	f.request("POST", "/repos/acme/demo/labels", `{"name":"status:ready","color":"0e8a16"}`, 201)
	f.request("POST", "/repos/acme/demo/labels", `{"name":"type:bug","color":"d73a4a"}`, 201)
	s := newUISession(t, f)

	// Create an issue with a label.
	loc := s.post("/acme/demo/issues/new", url.Values{"title": {"From the browser"}, "body": {"Body **text**"}, "label": {"type:bug"}}, 303)
	if loc != "/acme/demo/issues/1" {
		t.Fatalf("create redirect: %s", loc)
	}
	v := s.issue(1)
	if v["title"] != "From the browser" || v["body"] != "Body **text**" || labelNames(v) != "type:bug" || v["user"].(map[string]any)["login"] != "alice" {
		t.Fatalf("created issue: %v", v)
	}
	s.post("/acme/demo/issues/new", url.Values{"title": {"  "}}, 422)

	// Comment, then close as not planned with a second comment, then reopen.
	loc = s.post("/acme/demo/issues/1/comment", url.Values{"body": {"first comment"}, "op": {"comment"}}, 303)
	if !strings.HasPrefix(loc, "/acme/demo/issues/1#issuecomment-") {
		t.Fatalf("comment redirect: %s", loc)
	}
	commentID := strings.TrimPrefix(loc, "/acme/demo/issues/1#issuecomment-")
	s.post("/acme/demo/issues/1/comment", url.Values{"body": {""}, "op": {"comment"}}, 422)
	s.post("/acme/demo/issues/1/comment", url.Values{"body": {"closing note"}, "op": {"close_not_planned"}}, 303)
	v = s.issue(1)
	if v["state"] != "closed" || v["state_reason"] != "not_planned" || v["comments"].(float64) != 2 {
		t.Fatalf("closed issue: %v", v)
	}
	if b := string(f.request("GET", "/acme/demo/issues/1", "", 200)); !strings.Contains(b, "closed as not planned") || !strings.Contains(b, "Reopen issue") {
		t.Fatalf("closed page: %s", b)
	}
	s.post("/acme/demo/issues/1/comment", url.Values{"op": {"reopen"}}, 303)
	if v = s.issue(1); v["state"] != "open" {
		t.Fatalf("reopen: %v", v)
	}

	// Edit title and body.
	s.post("/acme/demo/issues/1/edit", url.Values{"title": {"Renamed"}}, 303)
	s.post("/acme/demo/issues/1/edit", url.Values{"body": {"New body"}}, 303)
	s.post("/acme/demo/issues/1/edit", url.Values{"title": {""}}, 422)
	if v = s.issue(1); v["title"] != "Renamed" || v["body"] != "New body" {
		t.Fatalf("edit: %v", v)
	}

	// Replace labels; the change must reach the dispatcher outbox like an API call.
	s.post("/acme/demo/issues/1/labels", url.Values{"label": {"status:ready"}}, 303)
	if v = s.issue(1); labelNames(v) != "status:ready" {
		t.Fatalf("labels: %v", v)
	}
	var events int
	if err := f.db.DB.QueryRow(`SELECT count(*) FROM event_outbox WHERE kind='issue_label' AND label='status:ready'`).Scan(&events); err != nil || events != 1 {
		t.Fatalf("label events: %d %v", events, err)
	}
	s.post("/acme/demo/issues/1/labels", url.Values{}, 303)
	if v = s.issue(1); labelNames(v) != "" {
		t.Fatalf("clear labels: %v", v)
	}
	s.post("/acme/demo/issues/1/labels", url.Values{"label": {"missing"}}, 422)

	// Edit and delete a comment.
	s.post("/acme/demo/issues/comments/"+commentID+"/edit", url.Values{"body": {"edited comment"}}, 303)
	comments := func() string { return string(f.request("GET", "/repos/acme/demo/issues/1/comments", "", 200)) }
	if c := comments(); !strings.Contains(c, `"body":"edited comment"`) || strings.Contains(c, "first comment") {
		t.Fatalf("comment edit: %s", c)
	}
	s.post("/acme/demo/issues/comments/"+commentID+"/delete", url.Values{}, 303)
	if c := comments(); strings.Contains(c, "edited comment") {
		t.Fatalf("comment delete: %s", c)
	}
	s.post("/acme/demo/issues/comments/999/delete", url.Values{}, 404)

	// Pull requests accept comments, labels and close through the same forms.
	f.request("POST", "/repos/acme/demo/pulls", `{"title":"pull","head":"feature","base":"main"}`, 201)
	s.post("/acme/demo/pull/2/comment", url.Values{"body": {"pull comment"}, "op": {"comment"}}, 303)
	s.post("/acme/demo/pull/2/labels", url.Values{"label": {"type:bug"}}, 303)
	s.post("/acme/demo/pull/2/edit", url.Values{"title": {"pull renamed"}, "body": {"pull body"}}, 303)
	s.post("/acme/demo/pull/2/comment", url.Values{"op": {"close"}}, 303)
	var p map[string]any
	if err := json.Unmarshal(f.request("GET", "/repos/acme/demo/pulls/2", "", 200), &p); err != nil || p["state"] != "closed" || p["title"] != "pull renamed" || p["body"] != "pull body" || labelNames(p) != "type:bug" || p["comments"].(float64) != 1 {
		t.Fatalf("pull: %v %v", p, err)
	}
	// The kind in the path must match the thread.
	s.post("/acme/demo/pull/1/comment", url.Values{"body": {"x"}}, 404)
	s.post("/acme/demo/issues/2/comment", url.Values{"body": {"x"}}, 404)

	// Labels page: create, edit, delete.
	s.post("/acme/demo/labels/new", url.Values{"name": {"area:docs"}, "color": {"#1D76DB"}, "description": {"Docs"}}, 303)
	s.post("/acme/demo/labels/new", url.Values{"name": {"area:docs"}}, 422)
	s.post("/acme/demo/labels/new", url.Values{"name": {"bad"}, "color": {"red"}}, 422)
	s.post("/acme/demo/labels/edit", url.Values{"original": {"area:docs"}, "name": {"area:documentation"}, "color": {"#000000"}, "description": {"All docs"}}, 303)
	b := string(f.request("GET", "/acme/demo/labels", "", 200))
	if !strings.Contains(b, "area:documentation") || !strings.Contains(b, "All docs") || !strings.Contains(b, "background-color:#000000") {
		t.Fatalf("label edit: %s", b)
	}
	s.post("/acme/demo/labels/delete", url.Values{"original": {"area:documentation"}}, 303)
	if strings.Contains(string(f.request("GET", "/acme/demo/labels", "", 200)), "area:documentation") {
		t.Fatal("label not deleted")
	}

	// Forms without the token, with a foreign origin, or as GET are refused.
	s.post("/acme/demo/issues/1/comment", url.Values{"csrf": {"wrong"}, "body": {"x"}}, 403)
	req, _ := http.NewRequest("POST", f.srv.URL+"/acme/demo/issues/1/comment", strings.NewReader(url.Values{"csrf": {s.csrf}, "body": {"x"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://attacker.example")
	req.SetBasicAuth("me", "secret")
	res, err := s.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatalf("cross-origin post: %d", res.StatusCode)
	}
	f.request("GET", "/acme/demo/issues/1/comment", "", 405)
	f.request("POST", "/acme/demo/issues/1", "", 403)
	if v = s.issue(1); v["comments"].(float64) != 1 {
		t.Fatalf("refused posts changed the issue: %v", v)
	}
}

func TestWebUIMarkdown(t *testing.T) {
	f := newPullFixture(t)
	f.request("POST", "/repos/acme/demo/issues", `{"title":"target"}`, 201)
	body, _ := json.Marshal(map[string]string{"title": "md", "body": "## Heading\n\nSee #1 and x#2 and #12abc.\n\n- [x] done\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\n<script>alert(1)</script>\n<img src=x onerror=alert(1)>\n[click](javascript:alert(1))\n\n`#1 in code`"})
	f.request("POST", "/repos/acme/demo/issues", string(body), 201)
	b := string(f.request("GET", "/acme/demo/issues/2", "", 200))
	for _, want := range []string{"<h2", "Heading", `<a href="/acme/demo/issues/1" class="issue-link">#1</a>`, "x#2", "#12abc", `type="checkbox"`, "<table>", "<code>#1 in code</code>"} {
		if !strings.Contains(b, want) {
			t.Errorf("missing %q", want)
		}
	}
	// The raw source appears escaped in the edit form; only rendered output matters.
	rendered := b[strings.Index(b, `class="comment-body markdown-body"`):]
	rendered = rendered[:strings.Index(rendered, `class="comment-edit"`)]
	if !strings.Contains(rendered, "raw HTML omitted") {
		t.Error("raw HTML was not suppressed")
	}
	for _, bad := range []string{"<script>", "onerror", "javascript:", "<img"} {
		if strings.Contains(rendered, bad) {
			t.Errorf("unsafe %q in %s", bad, b)
		}
	}
}

func TestWebUICodeBrowser(t *testing.T) {
	f := newPullFixture(t)
	testGit(t, f.work, "checkout", "-b", "topic/nested", "main")
	if err := os.MkdirAll(filepath.Join(f.work, "docs", "deep"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.work, "README.md"), []byte("# Project <script>x</script>\n\nSee #1.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.work, "docs", "deep", "notes.txt"), []byte("line one\n<b>line two</b>\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.work, "bin.dat"), []byte{0, 1, 2}, 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.work, "add", "-A")
	testGit(t, f.work, "commit", "-m", "nested docs")
	testGit(t, f.work, "push", "origin", "topic/nested")
	sha := testGit(t, f.work, "rev-parse", "HEAD")

	for path, want := range map[string][]string{
		"/acme/demo":                                       {"file.txt", "advance main", "main"},
		"/acme/demo/tree/topic/nested":                     {"README.md", "docs", "Project", "nested docs", "topic/nested"},
		"/acme/demo/tree/topic/nested/docs":                {"/acme/demo/tree/topic/nested/docs/deep", ">deep<"},
		"/acme/demo/blob/topic/nested/docs/deep/notes.txt": {"line one", "&lt;b&gt;line two&lt;/b&gt;", `id="L2"`},
		"/acme/demo/blob/topic/nested/README.md":           {"<h1", "Project", "raw HTML omitted", `href="/acme/demo/issues/1"`},
		"/acme/demo/blob/topic/nested/README.md?plain=1":   {"# Project &lt;script&gt;"},
		"/acme/demo/blob/topic/nested/bin.dat":             {"Binary file not shown"},
		"/acme/demo/blob/" + sha + "/docs/deep/notes.txt":  {"line one"},
		"/acme/demo/tree/" + sha:                           {"README.md"},
	} {
		b := string(f.request("GET", path, "", 200))
		if strings.Contains(b, "<script>") {
			t.Fatalf("%s: unescaped script", path)
		}
		for _, w := range want {
			if !strings.Contains(b, w) {
				t.Errorf("%s: missing %q: %s", path, w, b)
			}
		}
	}
	for _, path := range []string{
		"/acme/demo/blob/main/missing.txt",
		"/acme/demo/tree/main/file.txt",
		"/acme/demo/blob/main",
		"/acme/demo/tree/nope",
		"/acme/demo/blob/main/..%2F..%2Fetc%2Fpasswd",
		"/acme/demo/blob/main/-x",
		"/acme/demo/tree/--output=x",
		"/acme/demo/tree/main%00",
	} {
		req, _ := http.NewRequest("GET", f.srv.URL+path, nil)
		req.SetBasicAuth("x", "secret")
		res, err := f.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 404 && res.StatusCode != 400 {
			t.Errorf("%s: %d: %s", path, res.StatusCode, b)
		}
	}
	// An empty repository shows setup instructions.
	f.request("POST", "/repos", `{"owner":"acme","name":"empty"}`, 201)
	if b := string(f.request("GET", "/acme/empty", "", 200)); !strings.Contains(b, "This repository is empty") || !strings.Contains(b, "/acme/empty.git") {
		t.Fatalf("empty repo: %s", b)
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
	b := string(f.request("GET", "/acme/demo/issues/1", "", 200))
	if !strings.Contains(b, `href="/other/repo/issues/1"`) || !strings.Contains(b, "external") || !strings.Contains(b, "other/repo#1") {
		t.Fatalf("missing cross-repository dependency: %s", b)
	}
	var runID int64
	if err := f.db.DB.QueryRow(`INSERT INTO workflow_runs(repo_id,name,status) SELECT id,'run','queued' FROM repos WHERE owner='other' RETURNING id`).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.DB.Exec(`INSERT INTO workflow_jobs(workflow_run_id,name,status,log_path) VALUES(?,?,?,?)`, runID, "waiting", "queued", "/etc/passwd"); err != nil {
		t.Fatal(err)
	}
	f.request("GET", fmt.Sprintf("/acme/demo/actions/runs/%d", runID), "", 404)
	b = string(f.request("GET", fmt.Sprintf("/other/repo/actions/runs/%d", runID), "", 200))
	if !strings.Contains(b, "Log not available") || strings.Contains(b, "root:") {
		t.Fatal("unsafe or missing log handling", b)
	}
}
