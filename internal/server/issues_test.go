package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ianzepp/drydock/internal/store"
)

type issueAPI struct {
	t  *testing.T
	ts *httptest.Server
}

func (a issueAPI) request(method, path, body, contentType string, want int) (any, http.Header) {
	a.t.Helper()
	req, e := http.NewRequest(method, a.ts.URL+path, strings.NewReader(body))
	if e != nil {
		a.t.Fatal(e)
	}
	req.Header.Set("Authorization", "Bearer secret")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, e := a.ts.Client().Do(req)
	if e != nil {
		a.t.Fatal(e)
	}
	defer res.Body.Close()
	b, e := io.ReadAll(res.Body)
	if e != nil {
		a.t.Fatal(e)
	}
	if res.StatusCode != want {
		a.t.Fatalf("%s %s: got %d want %d: %s", method, path, res.StatusCode, want, b)
	}
	if len(b) == 0 {
		return nil, res.Header
	}
	var out any
	if e = json.Unmarshal(b, &out); e != nil {
		a.t.Fatal(e)
	}
	return out, res.Header
}
func (a issueAPI) call(method, path, body string, want int) any {
	a.t.Helper()
	v, _ := a.request(method, path, body, "application/json", want)
	return v
}
func newIssueAPI(t *testing.T) (issueAPI, *store.Store) {
	t.Helper()
	db, e := store.Open(filepath.Join(t.TempDir(), "db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	ts := httptest.NewServer(New(db, "secret", "alice"))
	t.Cleanup(ts.Close)
	a := issueAPI{t, ts}
	a.call("POST", "/repos", `{"owner":"acme","name":"demo"}`, 201)
	return a, db
}
func obj(v any) map[string]any { return v.(map[string]any) }
func TestIssueCRUDLabelsCommentsPagination(t *testing.T) {
	a, _ := newIssueAPI(t)
	base := "/repos/acme/demo"
	bug := obj(a.call("POST", base+"/labels", `{"name":"bug","color":"ff0000","description":"defect"}`, 201))
	if bug["url"] != a.ts.URL+base+"/labels/bug" || bug["default"] != false {
		t.Fatal(bug)
	}
	a.call("POST", base+"/labels", `{"name":"bad","color":"xyz"}`, 422)
	a.call("PATCH", base+"/labels/bug", `{"color":"xyz"}`, 422)
	a.call("POST", base+"/labels", `{"name":"triage","color":"123456"}`, 201)
	a.call("POST", base+"/labels", `{"name":"BUG"}`, 422)
	a.call("PATCH", base+"/labels/triage", `{"new_name":"BUG"}`, 422)
	renamed := obj(a.call("PATCH", base+"/labels/triage", `{"new_name":"ready"}`, 200))
	if renamed["name"] != "ready" || renamed["url"] != a.ts.URL+base+"/labels/ready" {
		t.Fatal(renamed)
	}
	first := obj(a.call("POST", base+"/issues", `{"title":"First","body":"text","labels":["bug"],"assignees":["bob"]}`, 201))
	for _, k := range []string{"id", "number", "title", "body", "state", "state_reason", "labels", "assignees", "user", "author_association", "created_at", "updated_at", "closed_at", "issue_dependencies_summary", "sub_issues_summary"} {
		if _, ok := first[k]; !ok {
			t.Errorf("missing %s", k)
		}
	}
	if first["state"] != "open" || first["closed_at"] != nil || obj(first["user"])["login"] != "alice" || len(first["labels"].([]any)) != 1 || len(first["assignees"].([]any)) != 1 {
		t.Fatal(first)
	}
	if first["url"] != a.ts.URL+base+"/issues/1" || first["repository_url"] != a.ts.URL+base || obj(first["assignee"])["login"] != "bob" {
		t.Fatal(first)
	}
	enterprise := obj(a.call("GET", "/api/v3"+base+"/issues/1", "", 200))
	if enterprise["url"] != a.ts.URL+"/api/v3"+base+"/issues/1" {
		t.Fatal(enterprise)
	}

	a.call("POST", base+"/issues", `{"title":"Second"}`, 201)
	a.call("POST", base+"/issues", `{"title":"Third"}`, 201)
	v, h := a.request("GET", base+"/issues?state=all&per_page=1&page=1", "", "", 200)
	if len(v.([]any)) != 1 || obj(v.([]any)[0])["number"] != float64(3) {
		t.Fatal(v)
	}
	link := h.Get("Link")
	if !strings.Contains(link, `rel="next"`) {
		t.Fatal(link)
	}
	u, e := url.Parse(strings.TrimSuffix(strings.TrimPrefix(strings.Split(link, ";")[0], "<"), ">"))
	if e != nil {
		t.Fatal(e)
	}
	v, h = a.request("GET", u.RequestURI(), "", "", 200)
	if obj(v.([]any)[0])["number"] != float64(2) || h.Get("Link") == "" {
		t.Fatal(v, h)
	}
	v, h = a.request("GET", base+"/issues?state=all&per_page=1&page=3", "", "", 200)
	if obj(v.([]any)[0])["number"] != float64(1) || h.Get("Link") != "" {
		t.Fatal(v, h)
	}
	a.request("POST", base+"/issues/1/labels", "labels%5B%5D=ready", "application/x-www-form-urlencoded", 200)
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	if e := mw.WriteField("labels[]", "ready"); e != nil {
		t.Fatal(e)
	}
	if e := mw.Close(); e != nil {
		t.Fatal(e)
	}
	a.request("POST", base+"/issues/1/labels", form.String(), mw.FormDataContentType(), 200)
	a.call("POST", base+"/issues/1/labels", `{"labels[]":["bug"]}`, 200)
	v = a.call("GET", base+"/issues?labels=bug,ready", "", 200)
	if len(v.([]any)) != 1 {
		t.Fatal(v)
	}
	a.call("DELETE", base+"/issues/1/labels/ready", "", 200)
	a.call("DELETE", base+"/issues/1/labels/ready", "", 404)
	v = a.call("PATCH", base+"/issues/1", `{"title":"Changed","state":"closed","state_reason":"not_planned","labels":["ready"],"assignees":[]}`, 200)
	m := obj(v)
	if m["title"] != "Changed" || m["closed_at"] == nil || m["state_reason"] != "not_planned" || len(m["assignees"].([]any)) != 0 {
		t.Fatal(m)
	}
	v = a.call("GET", base+"/issues?state=closed", "", 200)
	if len(v.([]any)) != 1 {
		t.Fatal(v)
	}
	a.call("PATCH", base+"/issues/1", `{"labels":["missing"],"title":"must rollback"}`, 422)
	if obj(a.call("GET", base+"/issues/1", "", 200))["title"] != "Changed" {
		t.Fatal("partial update")
	}
	if obj(a.call("PATCH", base+"/issues/1", `{"state_reason":null}`, 200))["state_reason"] != nil {
		t.Fatal("state reason not cleared")
	}
	a.call("PATCH", base+"/issues/1", `{"state":"open"}`, 200)
	if obj(a.call("GET", base+"/issues/1", "", 200))["closed_at"] != nil {
		t.Fatal("reopen")
	}
	c := obj(a.call("POST", base+"/issues/1/comments", `{"body":"one"}`, 201))
	cid := int(c["id"].(float64))
	if c["issue_url"] != a.ts.URL+base+"/issues/1" || c["url"] != fmt.Sprintf("%s%s/issues/comments/%d", a.ts.URL, base, cid) {
		t.Fatal(c)
	}
	a.call("POST", base+"/issues/1/comments", `{"body":"two"}`, 201)
	if obj(a.call("GET", base+"/issues/1", "", 200))["comments"] != float64(2) {
		t.Fatal("comment count")
	}
	v, h = a.request("GET", base+"/issues/1/comments?per_page=1", "", "", 200)
	if len(v.([]any)) != 1 || h.Get("Link") == "" {
		t.Fatal(v, h)
	}
	v, h = a.request("GET", base+"/issues/1/comments?per_page=1&page=2", "", "", 200)
	if len(v.([]any)) != 1 || obj(v.([]any)[0])["body"] != "two" || h.Get("Link") != "" {
		t.Fatal(v, h)
	}
	path := fmt.Sprintf("%s/issues/comments/%d", base, cid)
	if obj(a.call("PATCH", path, `{"body":"updated"}`, 200))["body"] != "updated" {
		t.Fatal("comment patch")
	}
	a.call("DELETE", path, "", 204)
	a.call("DELETE", path, "", 404)
	a.call("DELETE", base+"/labels/ready", "", 204)
	a.call("DELETE", base+"/labels/ready", "", 404)
	a.call("GET", base+"/issues/999", "", 404)
	a.call("POST", base+"/issues", `{"title":""}`, 422)
}
func TestGraphAndSearch(t *testing.T) {
	a, db := newIssueAPI(t)
	base := "/repos/acme/demo"
	a.call("POST", base+"/labels", `{"name":"bug"}`, 201)
	i := obj(a.call("POST", base+"/issues", `{"title":"parent needle","labels":["bug"]}`, 201))
	block := obj(a.call("POST", base+"/issues", `{"title":"blocker"}`, 201))
	child := obj(a.call("POST", base+"/issues", `{"title":"child needle"}`, 201))
	id := int(i["id"].(float64))
	bid := int(block["id"].(float64))
	cid := int(child["id"].(float64))
	a.call("POST", base+"/issues/1/dependencies/blocked_by", fmt.Sprintf(`{"issue_id":%d}`, id), 422)
	a.call("POST", base+"/issues/1/dependencies/blocked_by", `{"issue_id":99999}`, 422)
	a.call("POST", base+"/issues/1/dependencies/blocked_by", fmt.Sprintf(`{"issue_id":%d}`, bid), 201)
	v := obj(a.call("GET", base+"/issues/1", "", 200))
	if obj(v["issue_dependencies_summary"])["blocked_by"] != float64(1) {
		t.Fatal(v)
	}
	a.call("PATCH", base+"/issues/2", `{"state":"closed"}`, 200)
	v = obj(a.call("GET", base+"/issues/1", "", 200))
	dep := obj(v["issue_dependencies_summary"])
	if dep["blocked_by"] != float64(0) || dep["total_blocked_by"] != float64(1) {
		t.Fatal(dep)
	}
	if len(a.call("GET", base+"/issues/1/dependencies/blocked_by", "", 200).([]any)) != 1 {
		t.Fatal("blocked_by")
	}
	if len(a.call("GET", base+"/issues/2/dependencies/blocking", "", 200).([]any)) != 1 {
		t.Fatal("blocking")
	}
	a.call("POST", base+"/issues/1/sub_issues", fmt.Sprintf(`{"sub_issue_id":%d}`, cid), 201)
	a.call("POST", base+"/issues/2/sub_issues", fmt.Sprintf(`{"sub_issue_id":%d}`, cid), 422)
	a.call("POST", base+"/issues/3/sub_issues", fmt.Sprintf(`{"sub_issue_id":%d}`, id), 422)
	if obj(a.call("GET", base+"/issues/3/parent", "", 200))["id"] != i["id"] {
		t.Fatal("parent")
	}
	a.call("PATCH", base+"/issues/3", `{"state":"closed"}`, 200)
	v = obj(a.call("GET", base+"/issues/1", "", 200))
	sub := obj(v["sub_issues_summary"])
	if sub["total"] != float64(1) || sub["completed"] != float64(1) || sub["percent_completed"] != float64(100) {
		t.Fatal(sub)
	}
	if len(a.call("GET", base+"/issues/1/sub_issues", "", 200).([]any)) != 1 {
		t.Fatal("children")
	}
	repo, e := db.Repo(t.Context(), "acme", "demo")
	if e != nil {
		t.Fatal(e)
	}
	if _, _, e = db.CreateNumbered(t.Context(), repo.ID, "pull_request", "needle pull"); e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct {
		q string
		n float64
	}{{"repo:acme/demo is:issue is:open label:bug needle", 1}, {"repo:acme/demo is:issue is:closed needle", 1}, {"repo:acme/demo is:pr needle", 1}, {"repo:other/demo needle", 0}} {
		v = obj(a.call("GET", "/search/issues?q="+url.QueryEscape(tc.q), "", 200))
		if v["total_count"] != tc.n || v["incomplete_results"] != false {
			t.Fatalf("%s: %v", tc.q, v)
		}
	}
	a.call("DELETE", fmt.Sprintf("%s/issues/1/dependencies/blocked_by/%d", base, bid), "", 204)
	a.call("DELETE", fmt.Sprintf("%s/issues/1/dependencies/blocked_by/%d", base, bid), "", 404)
}

func TestUniqueIssueAndPullIDsAndValidation(t *testing.T) {
	a, db := newIssueAPI(t)
	base := "/repos/acme/demo"
	repo, e := db.Repo(t.Context(), "acme", "demo")
	if e != nil {
		t.Fatal(e)
	}
	first := obj(a.call("POST", base+"/issues", `{"title":"first"}`, 201))
	pullID, _, e := db.CreateNumbered(t.Context(), repo.ID, "pull_request", "pull")
	if e != nil {
		t.Fatal(e)
	}
	second := obj(a.call("POST", base+"/issues", `{"title":"second"}`, 201))
	if pullID == int64(first["id"].(float64)) || pullID == int64(second["id"].(float64)) {
		t.Fatal("issue and pull IDs overlap")
	}
	a.call("POST", base+"/issues/1/dependencies/blocked_by", fmt.Sprintf(`{"issue_id":%d}`, pullID), 422)
	a.call("POST", base+"/issues/1/sub_issues", fmt.Sprintf(`{"sub_issue_id":%d}`, pullID), 422)
	a.call("POST", base+"/labels", `{"name":"pull-label"}`, 201)
	a.call("POST", base+"/issues/2/labels", `{"labels":["pull-label"]}`, 200)
	pullIssue := obj(a.call("GET", base+"/issues/2", "", 200))
	if pullIssue["id"] != float64(pullID) || pullIssue["pull_request"] == nil {
		t.Fatal(pullIssue)
	}
	listed := a.call("GET", base+"/issues?labels=pull-label", "", 200).([]any)
	if len(listed) != 1 || obj(listed[0])["id"] != float64(pullID) {
		t.Fatal(listed)
	}
	listed = a.call("GET", base+"/issues?per_page=2", "", 200).([]any)
	if len(listed) != 2 || obj(listed[0])["number"] != float64(3) || obj(listed[1])["number"] != float64(2) {
		t.Fatal(listed)
	}
	found := obj(a.call("GET", "/search/issues?q="+url.QueryEscape("repo:acme/demo is:pr label:pull-label"), "", 200))
	if found["total_count"] != float64(1) {
		t.Fatal(found)
	}
	pullResult := obj(found["items"].([]any)[0])
	if pullResult["id"] != float64(pullID) || len(pullResult["labels"].([]any)) != 1 || pullResult["created_at"] == "" || pullResult["pull_request"] == nil {
		t.Fatal(pullResult)
	}
	a.call("DELETE", base+"/issues/2/labels/pull-label", "", 200)
	secondID := int(second["id"].(float64))
	a.call("POST", base+"/issues/1/dependencies/blocked_by", fmt.Sprintf(`{"issue_id":%d}`, secondID), 201)
	a.call("POST", base+"/issues/3/dependencies/blocked_by", fmt.Sprintf(`{"issue_id":%d}`, int(first["id"].(float64))), 422)
	a.call("POST", base+"/labels", `{"name":"needs work"}`, 201)
	a.call("POST", base+"/issues/1/labels", `{"labels":["needs work"]}`, 200)
	result := obj(a.call("GET", "/search/issues?q="+url.QueryEscape(`repo:acme/demo label:"needs work" "fir"`), "", 200))
	if result["total_count"] != float64(1) {
		t.Fatal(result)
	}
}

func TestIssuePaginationAndRepositoryIsolation(t *testing.T) {
	a, _ := newIssueAPI(t)
	base := "/repos/acme/demo"
	a.call("POST", "/repos", `{"owner":"acme","name":"other"}`, 201)
	for _, name := range []string{"one", "two", "three"} {
		a.call("POST", base+"/labels", fmt.Sprintf(`{"name":%q}`, name), 201)
	}
	v, h := a.request("GET", base+"/labels?per_page=1&page=2", "", "", 200)
	if len(v.([]any)) != 1 || h.Get("Link") == "" {
		t.Fatal(v, h)
	}
	a.call("POST", base+"/issues", `{"title":"first","labels":["one","two","three"]}`, 201)
	v, h = a.request("GET", base+"/issues/1/labels?per_page=1", "", "", 200)
	if len(v.([]any)) != 1 || h.Get("Link") == "" {
		t.Fatal(v, h)
	}
	c := obj(a.call("POST", base+"/issues/1/comments", `{"body":"private to repo"}`, 201))
	path := fmt.Sprintf("/repos/acme/other/issues/comments/%d", int(c["id"].(float64)))
	a.call("PATCH", path, `{"body":"hijack"}`, 404)
	a.call("DELETE", path, "", 404)
	a.call("POST", base+"/issues", `{"title":"second"}`, 201)
	v, h = a.request("GET", "/search/issues?q="+url.QueryEscape("repo:acme/demo is:issue")+"&per_page=1", "", "", 200)
	if obj(v)["total_count"] != float64(2) || len(obj(v)["items"].([]any)) != 1 || h.Get("Link") == "" {
		t.Fatal(v, h)
	}
	v, _ = a.request("GET", base+"/issues?per_page=100&page=9223372036854775807", "", "", 200)
	if len(v.([]any)) != 0 {
		t.Fatal(v)
	}
	a.call("GET", base+"/issues/2/parent", "", 404)
	a.call("POST", base+"/issues/1/labels", `{"labels":["one","missing"]}`, 422)
	if len(a.call("GET", base+"/issues/1/labels", "", 200).([]any)) != 3 {
		t.Fatal("labels were partially changed")
	}
}

func TestConcurrentIssueWritesAcrossStores(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db")
	one, e := store.Open(path)
	if e != nil {
		t.Fatal(e)
	}
	defer one.Close()
	two, e := store.Open(path)
	if e != nil {
		t.Fatal(e)
	}
	defer two.Close()
	repo, e := one.CreateRepo(t.Context(), "acme", "demo", false, "main", false)
	if e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 20; i++ {
		if _, _, e = one.CreateNumbered(t.Context(), repo.ID, "issue", fmt.Sprintf("issue %d", i)); e != nil {
			t.Fatal(e)
		}
	}
	servers := []*Server{New(one, "secret", "alice"), New(two, "secret", "alice")}
	errs := make(chan string, 40)
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			path := fmt.Sprintf("/repos/acme/demo/issues/%d", i%20+1)
			r := httptest.NewRequest("PATCH", path, strings.NewReader(fmt.Sprintf(`{"title":"updated %d"}`, i)))
			r.Header.Set("Authorization", "Bearer secret")
			w := httptest.NewRecorder()
			servers[i%2].ServeHTTP(w, r)
			if w.Code != 200 {
				errs <- fmt.Sprintf("%s: %d %s", path, w.Code, w.Body.String())
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestMutationsUpdateIssueTimestamp(t *testing.T) {
	a, db := newIssueAPI(t)
	base := "/repos/acme/demo"
	i := obj(a.call("POST", base+"/issues", `{"title":"first"}`, 201))
	id := int64(i["id"].(float64))
	a.call("POST", base+"/labels", `{"name":"bug"}`, 201)
	c := obj(a.call("POST", base+"/issues/1/comments", `{"body":"comment"}`, 201))
	commentPath := fmt.Sprintf("%s/issues/comments/%d", base, int(c["id"].(float64)))
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{{"POST", base + "/issues/1/labels", `{"labels":["bug"]}`, 200}, {"DELETE", base + "/issues/1/labels/bug", "", 200}, {"PATCH", commentPath, `{"body":"changed"}`, 200}, {"DELETE", commentPath, "", 204}} {
		if _, e := db.DB.Exec(`UPDATE issue_details SET updated_at='2000-01-01T00:00:00Z' WHERE issue_id=?`, id); e != nil {
			t.Fatal(e)
		}
		a.call(tc.method, tc.path, tc.body, tc.status)
		v := obj(a.call("GET", base+"/issues/1", "", 200))
		if v["updated_at"] == "2000-01-01T00:00:00Z" {
			t.Fatalf("%s %s did not update issue time", tc.method, tc.path)
		}
	}
}

func TestLabelNameWithEscapedSlash(t *testing.T) {
	a, _ := newIssueAPI(t)
	base := "/repos/acme/demo"
	a.call("POST", base+"/labels", `{"name":"needs/work"}`, 201)
	a.call("POST", base+"/issues", `{"title":"test","labels":["needs/work"]}`, 201)
	v := a.call("DELETE", base+"/issues/1/labels/needs%2Fwork", "", 200)
	if len(v.([]any)) != 0 {
		t.Fatal(v)
	}
	a.call("PATCH", base+"/labels/needs%2Fwork", `{"new_name":"done/work"}`, 200)
	a.call("DELETE", base+"/labels/done%2Fwork", "", 204)
	a.call("GET", "/repos/acme%2Fbad/demo/issues", "", 400)
}

func TestLabelRenameViaNewName(t *testing.T) {
	a, _ := newIssueAPI(t)
	base := "/repos/acme/demo"
	a.call("POST", base+"/labels", `{"name":"old","color":"ff0000","description":"keep me"}`, 201)
	a.call("POST", base+"/labels", `{"name":"taken"}`, 201)
	a.call("POST", base+"/labels", `{"name":"blocked"}`, 201)
	a.call("POST", base+"/issues", `{"title":"tagged","labels":["old"]}`, 201)
	a.call("PATCH", base+"/labels/old", `{"new_name":"blocked"}`, 422)
	a.call("PATCH", base+"/labels/old", `{"new_name":"BLOCKED"}`, 422)
	a.call("PATCH", base+"/labels/old", `{"new_name":"  "}`, 422)
	a.call("PATCH", base+"/labels/missing", `{"new_name":"renamed"}`, 404)
	renamed := obj(a.call("PATCH", base+"/labels/old", `{"new_name":"new"}`, 200))
	if renamed["name"] != "new" || renamed["url"] != a.ts.URL+base+"/labels/new" || renamed["color"] != "ff0000" || renamed["description"] != "keep me" {
		t.Fatal(renamed)
	}
	names := []string{}
	for _, v := range a.call("GET", base+"/labels", "", 200).([]any) {
		names = append(names, obj(v)["name"].(string))
	}
	if strings.Join(names, ",") != "new,taken,blocked" {
		t.Fatal(names)
	}
	issue := obj(a.call("GET", base+"/issues/1", "", 200))
	if ls := issue["labels"].([]any); len(ls) != 1 || obj(ls[0])["name"] != "new" || obj(ls[0])["url"] != a.ts.URL+base+"/labels/new" {
		t.Fatal(issue)
	}
	if len(a.call("GET", base+"/issues?labels=new", "", 200).([]any)) != 1 {
		t.Fatal("renamed label lost issue association")
	}
	if len(a.call("GET", base+"/issues?labels=old", "", 200).([]any)) != 0 {
		t.Fatal("old label name still associated")
	}
}

func TestGraphPaginationAndSummaryTransitions(t *testing.T) {
	a, _ := newIssueAPI(t)
	base := "/repos/acme/demo"
	a.call("POST", base+"/issues", `{"title":"parent"}`, 201)
	second := obj(a.call("POST", base+"/issues", `{"title":"second"}`, 201))
	third := obj(a.call("POST", base+"/issues", `{"title":"third"}`, 201))
	for _, v := range []map[string]any{second, third} {
		id := int(v["id"].(float64))
		a.call("POST", base+"/issues/1/sub_issues", fmt.Sprintf(`{"sub_issue_id":%d}`, id), 201)
		a.call("POST", base+"/issues/1/dependencies/blocked_by", fmt.Sprintf(`{"issue_id":%d}`, id), 201)
	}
	for _, suffix := range []string{"sub_issues", "dependencies/blocked_by"} {
		v, h := a.request("GET", base+"/issues/1/"+suffix+"?per_page=1", "", "", 200)
		if len(v.([]any)) != 1 || h.Get("Link") == "" {
			t.Fatal(suffix, v, h)
		}
		v, h = a.request("GET", base+"/issues/1/"+suffix+"?per_page=1&page=2", "", "", 200)
		if len(v.([]any)) != 1 || h.Get("Link") != "" {
			t.Fatal(suffix, v, h)
		}
	}
	a.call("PATCH", base+"/issues/2", `{"state":"closed"}`, 200)
	v := obj(a.call("GET", base+"/issues/1", "", 200))
	sub := obj(v["sub_issues_summary"])
	dep := obj(v["issue_dependencies_summary"])
	if sub["total"] != float64(2) || sub["completed"] != float64(1) || sub["percent_completed"] != float64(50) || dep["blocked_by"] != float64(1) {
		t.Fatal(v)
	}
	reopened := obj(a.call("PATCH", base+"/issues/2", `{"state":"open"}`, 200))
	if reopened["state_reason"] != "reopened" || reopened["closed_at"] != nil {
		t.Fatal(reopened)
	}
	v = obj(a.call("GET", base+"/issues/1", "", 200))
	if obj(v["sub_issues_summary"])["percent_completed"] != float64(0) || obj(v["issue_dependencies_summary"])["blocked_by"] != float64(2) {
		t.Fatal(v)
	}
}

func TestPullIssueComments(t *testing.T) {
	a, db := newIssueAPI(t)
	base := "/repos/acme/demo"
	repo, err := db.Repo(t.Context(), "acme", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = db.CreateNumbered(t.Context(), repo.ID, "pull_request", "pull"); err != nil {
		t.Fatal(err)
	}
	a.call("POST", base+"/issues", `{"title":"issue"}`, 201)
	issueComment := obj(a.call("POST", base+"/issues/2/comments", `{"body":"issue"}`, 201))
	c := obj(a.call("POST", base+"/issues/1/comments", `{"body":"first"}`, 201))
	if c["id"] == issueComment["id"] || c["issue_url"] != a.ts.URL+base+"/issues/1" || obj(c["user"])["login"] != "alice" {
		t.Fatal(c)
	}
	if c["html_url"] != fmt.Sprintf("%s/acme/demo/pull/1#issuecomment-%d", a.ts.URL, int(c["id"].(float64))) {
		t.Fatal(c)
	}
	second := obj(a.call("POST", base+"/issues/1/comments", `{"body":"second"}`, 201))
	nextIssue := obj(a.call("POST", base+"/issues/2/comments", `{"body":"next issue"}`, 201))
	if nextIssue["id"] == second["id"] {
		t.Fatal("comment IDs collide", nextIssue, second)
	}
	v, h := a.request("GET", base+"/issues/1/comments?per_page=1", "", "", 200)
	if len(v.([]any)) != 1 || h.Get("Link") == "" {
		t.Fatal(v, h)
	}
	v, _ = a.request("GET", base+"/issues/1/comments?per_page=1&page=2", "", "", 200)
	if len(v.([]any)) != 1 || obj(v.([]any)[0])["body"] != "second" {
		t.Fatal(v)
	}
	if obj(a.call("GET", base+"/issues/1", "", 200))["comments"] != float64(2) {
		t.Fatal("pull comment count")
	}
	path := fmt.Sprintf("%s/issues/comments/%d", base, int(c["id"].(float64)))
	a.call("POST", "/repos", `{"owner":"acme","name":"other"}`, 201)
	other := fmt.Sprintf("/repos/acme/other/issues/comments/%d", int(c["id"].(float64)))
	a.call("PATCH", other, `{"body":"bad"}`, 404)
	a.call("DELETE", other, "", 404)
	a.call("PATCH", path, `{"body":""}`, 422)
	if obj(a.call("PATCH", path, `{"body":"updated"}`, 200))["body"] != "updated" {
		t.Fatal("patch")
	}
	a.call("DELETE", path, "", 204)
	a.call("DELETE", path, "", 404)
	if obj(a.call("GET", base+"/issues/1", "", 200))["comments"] != float64(1) {
		t.Fatal("pull comment count after delete")
	}
	a.call("GET", base+"/issues/1/comments/extra", "", 404)
}

func TestPatchPullThroughIssues(t *testing.T) {
	a, db := newIssueAPI(t)
	base := "/repos/acme/demo"
	a.call("POST", "/repos", `{"owner":"acme","name":"other"}`, 201)
	repo, err := db.Repo(t.Context(), "acme", "demo")
	if err != nil {
		t.Fatal(err)
	}
	other, err := db.Repo(t.Context(), "acme", "other")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = db.CreateNumbered(t.Context(), repo.ID, "pull_request", "original"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = db.CreateNumbered(t.Context(), other.ID, "pull_request", "other pull"); err != nil {
		t.Fatal(err)
	}
	a.call("POST", base+"/labels", `{"name":"bug"}`, 201)
	a.call("POST", "/repos/acme/other/labels", `{"name":"foreign"}`, 201)
	checkPullAssignees := func(want ...string) {
		t.Helper()
		check := func(v map[string]any) {
			assignees, ok := v["assignees"].([]any)
			if !ok || len(assignees) != len(want) {
				t.Fatalf("pull assignees = %v, want %v", v["assignees"], want)
			}
			for i, login := range want {
				if obj(assignees[i])["login"] != login {
					t.Fatalf("pull assignees = %v, want %v", assignees, want)
				}
			}
		}
		check(obj(a.call("GET", base+"/pulls/1", "", 200)))
		pulls := a.call("GET", base+"/pulls?state=all", "", 200).([]any)
		if len(pulls) != 1 {
			t.Fatalf("pull list = %v", pulls)
		}
		check(obj(pulls[0]))
	}
	checkPullAssignees()
	path := base + "/issues/1"
	v := obj(a.call("PATCH", path, `{"title":"changed","body":"text","state":"closed","state_reason":"not_planned","labels":["BUG"],"assignees":["bob","alice","bob"]}`, 200))
	if v["title"] != "changed" || v["body"] != "text" || v["state"] != "closed" || v["state_reason"] != "not_planned" || v["closed_at"] == nil || v["pull_request"] == nil || len(v["labels"].([]any)) != 1 || len(v["assignees"].([]any)) != 2 || obj(v["assignee"])["login"] != "alice" {
		t.Fatal(v)
	}
	v = obj(a.call("GET", path, "", 200))
	if v["title"] != "changed" || v["state_reason"] != "not_planned" || len(v["assignees"].([]any)) != 2 || len(v["labels"].([]any)) != 1 {
		t.Fatal(v)
	}
	checkPullAssignees("alice", "bob")
	a.call("PATCH", path, `{"title":"rollback","labels":["foreign"],"assignees":[]}`, 422)
	a.call("PATCH", path, `{"title":" "}`, 422)
	a.call("PATCH", path, `{"state":"invalid"}`, 422)
	v = obj(a.call("GET", path, "", 200))
	if v["title"] != "changed" || len(v["labels"].([]any)) != 1 || len(v["assignees"].([]any)) != 2 {
		t.Fatal(v)
	}
	v = obj(a.call("PATCH", path, `{"state":"open","labels":[],"assignees":[]}`, 200))
	if v["state_reason"] != "reopened" || v["closed_at"] != nil || v["assignee"] != nil || len(v["assignees"].([]any)) != 0 || len(v["labels"].([]any)) != 0 {
		t.Fatal(v)
	}
	checkPullAssignees()
	v = obj(a.call("GET", path, "", 200))
	if v["assignee"] != nil || len(v["assignees"].([]any)) != 0 {
		t.Fatal(v)
	}
	v = obj(a.call("PATCH", path, `{"state_reason":null}`, 200))
	if v["state_reason"] != nil {
		t.Fatal(v)
	}
	otherPull := obj(a.call("GET", "/repos/acme/other/issues/1", "", 200))
	if otherPull["title"] != "other pull" || len(otherPull["labels"].([]any)) != 0 || len(otherPull["assignees"].([]any)) != 0 {
		t.Fatal(otherPull)
	}
	a.call("PATCH", "/repos/acme/other/issues/2", `{"title":"bad"}`, 404)
}

func TestPullStateReasonAcrossPatchEndpoints(t *testing.T) {
	a, db := newIssueAPI(t)
	repo, err := db.Repo(t.Context(), "acme", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = db.CreateNumbered(t.Context(), repo.ID, "pull_request", "pull"); err != nil {
		t.Fatal(err)
	}
	issue := "/repos/acme/demo/issues/1"
	pull := "/repos/acme/demo/pulls/1"
	check := func(state, reason string) {
		t.Helper()
		v := obj(a.call("GET", issue, "", 200))
		if v["state"] != state || v["state_reason"] != reason {
			t.Fatalf("state/reason: %v", v)
		}
	}
	a.call("PATCH", issue, `{"state":"closed","state_reason":"not_planned"}`, 200)
	check("closed", "not_planned")
	a.call("PATCH", pull, `{"title":"unchanged state"}`, 200)
	a.call("PATCH", pull, `{"state":"closed"}`, 200)
	check("closed", "not_planned")
	// An error after the state update must roll back both state and reason.
	a.call("PATCH", pull, `{"state":"open","labels":["missing"]}`, 404)
	check("closed", "not_planned")
	a.call("PATCH", pull, `{"state":"open"}`, 200)
	check("open", "reopened")
	a.call("PATCH", pull, `{"state":"closed"}`, 200)
	check("closed", "completed")
	a.call("PATCH", issue, `{"state":"open"}`, 200)
	check("open", "reopened")
}
