package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ianzepp/drydock/internal/dispatcher"
	"github.com/ianzepp/drydock/internal/gitstore"
	"github.com/ianzepp/drydock/internal/store"
)

func stubShipyard(t *testing.T, root, script, marker string) {
	t.Helper()
	path := filepath.Join(root, "orchestration", "scripts", filepath.FromSlash(script))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\nset -eu\necho " + marker + "\necho issue=${ISSUE:-} pr=${PR:-} run=$RUN_ID repo=$REPO\necho org=$ORG_TOOLS\n"
	if err := os.WriteFile(path, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
}

func newActionDispatcher(t *testing.T, db *store.Store, shipyard string) *dispatcher.Dispatcher {
	t.Helper()
	d := dispatcher.New(dispatcher.Config{
		Store: db, Git: gitstore.New(db.DataDir), DataDir: db.DataDir,
		ShipyardDir: shipyard, APIURL: "http://drydock.test", APIToken: "secret", Workers: 2, Timeout: 10 * time.Second,
	})
	t.Cleanup(d.Close)
	return d
}

func actionRequest(t *testing.T, client *http.Client, base, method, path, body string, want int) []byte {
	t.Helper()
	req, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer secret")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode != want {
		t.Fatalf("%s %s: %d want %d: %s", method, path, res.StatusCode, want, data)
	}
	return data
}

func waitForActionRun(t *testing.T, client *http.Client, base, path, name string) actionRun {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		data := actionRequest(t, client, base, "GET", path, "", 200)
		var list struct {
			WorkflowRuns []actionRun `json:"workflow_runs"`
		}
		if err := json.Unmarshal(data, &list); err != nil {
			t.Fatal(err)
		}
		for _, run := range list.WorkflowRuns {
			if run.Name == name && run.Status == "completed" {
				return run
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("run %q did not complete", name)
	return actionRun{}
}

func jobLog(t *testing.T, client *http.Client, base string, run actionRun) string {
	t.Helper()
	data := actionRequest(t, client, base, "GET", "/repos/acme/demo/actions/runs/"+itoa(run.ID)+"/jobs", "", 200)
	var jobs struct {
		Jobs []actionJob `json:"jobs"`
	}
	if err := json.Unmarshal(data, &jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Jobs) != 1 || jobs.Jobs[0].Status != "completed" || jobs.Jobs[0].Conclusion == nil || *jobs.Jobs[0].Conclusion != "success" {
		t.Fatalf("jobs: %+v", jobs.Jobs)
	}
	return string(actionRequest(t, client, base, "GET", "/repos/acme/demo/actions/jobs/"+itoa(jobs.Jobs[0].ID)+"/logs", "", 200))
}

func itoa(n int64) string {
	return strconvFormatInt(n)
}

func strconvFormatInt(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

func TestIssueLabelDispatchRunsScriptAndLogs(t *testing.T) {
	f := newPullFixture(t)
	shipyard := t.TempDir()
	stubShipyard(t, shipyard, "triage/run-status-triage", "triage-ran")
	d := newActionDispatcher(t, f.db, shipyard)
	ts := httptest.NewServer(NewWithDispatcher(f.db, "secret", d, "alice"))
	defer ts.Close()
	client := ts.Client()

	actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/labels", `{"name":"status:triage"}`, 201)
	issue := actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/issues", `{"title":"bug"}`, 201)
	var created struct {
		Number int64 `json:"number"`
	}
	if err := json.Unmarshal(issue, &created); err != nil {
		t.Fatal(err)
	}
	actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/issues/"+itoa(created.Number)+"/labels", `["status:triage"]`, 200)

	run := waitForActionRun(t, client, ts.URL, "/repos/acme/demo/actions/runs?event=issues&per_page=100", "Status Triage")
	if run.Event != "issues" || run.Conclusion == nil || *run.Conclusion != "success" || run.HeadBranch != "main" {
		t.Fatalf("run: %+v", run)
	}
	log := jobLog(t, client, ts.URL, run)
	if !strings.Contains(log, "triage-ran") || !strings.Contains(log, "issue="+itoa(created.Number)) || !strings.Contains(log, "repo=acme/demo") {
		t.Fatalf("log: %s", log)
	}
}

func TestPullRequestOpenDispatchesCheckAndReview(t *testing.T) {
	f := newPullFixture(t)
	testGit(t, f.work, "checkout", "feature")
	if err := os.MkdirAll(filepath.Join(f.work, ".github", "shipyard"), 0700); err != nil {
		t.Fatal(err)
	}
	check := "#!/bin/sh\necho repo-check-ran\n"
	if err := os.WriteFile(filepath.Join(f.work, ".github", "shipyard", "check-changed"), []byte(check), 0700); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.work, "add", ".github/shipyard/check-changed")
	testGit(t, f.work, "commit", "-m", "add check")
	testGit(t, f.work, "push", "origin", "feature")
	head := testGit(t, f.work, "rev-parse", "HEAD")

	shipyard := t.TempDir()
	stubShipyard(t, shipyard, "review/run-review", "pr-review-ran")
	stubShipyard(t, shipyard, "stuck/run-status-stuck", "status-stuck-ran")
	d := newActionDispatcher(t, f.db, shipyard)
	ts := httptest.NewServer(NewWithDispatcher(f.db, "secret", d, "alice"))
	defer ts.Close()
	client := ts.Client()

	actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/pulls", `{"title":"Feature","head":"feature","base":"main"}`, 201)

	deadline := time.Now().Add(15 * time.Second)
	var seen map[string]bool
	for time.Now().Before(deadline) {
		data := actionRequest(t, client, ts.URL, "GET", "/repos/acme/demo/actions/runs?event=pull_request&per_page=100", "", 200)
		var list struct {
			WorkflowRuns []actionRun `json:"workflow_runs"`
		}
		if err := json.Unmarshal(data, &list); err != nil {
			t.Fatal(err)
		}
		seen = map[string]bool{}
		for _, run := range list.WorkflowRuns {
			if run.Status == "completed" {
				seen[run.Name] = true
			}
		}
		if seen["CI"] && seen["PR review"] {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !seen["CI"] || !seen["PR review"] {
		t.Fatalf("runs: %+v", seen)
	}
	checkRuns := actionRequest(t, client, ts.URL, "GET", "/repos/acme/demo/commits/"+head+"/check-runs", "", 200)
	var checks struct {
		CheckRuns []checkRun `json:"check_runs"`
	}
	if err := json.Unmarshal(checkRuns, &checks); err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, check := range checks.CheckRuns {
		names[check.Name] = check.Status + "/" + check.Conclusion
	}
	if names["check"] != "completed/success" || names["pr-review"] != "completed/success" {
		t.Fatalf("check runs: %+v", names)
	}

	actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/labels", `{"name":"status:stuck"}`, 201)
	actionRequest(t, client, ts.URL, "PATCH", "/repos/acme/demo/pulls/1", `{"labels":["status:stuck"]}`, 200)
	stuck := waitForActionRun(t, client, ts.URL, "/repos/acme/demo/actions/runs?event=pull_request&per_page=100", "Status Stuck")
	if log := jobLog(t, client, ts.URL, stuck); !strings.Contains(log, "status-stuck-ran") {
		t.Fatalf("stuck log: %s", log)
	}
}

func TestWorkflowDispatchQueuesVisibleRunAndLogs(t *testing.T) {
	f := newPullFixture(t)
	shipyard := t.TempDir()
	stubShipyard(t, shipyard, "triage/run-status-triage", "dispatch-ran")
	d := newActionDispatcher(t, f.db, shipyard)
	ts := httptest.NewServer(NewWithDispatcher(f.db, "secret", d, "alice"))
	defer ts.Close()
	client := ts.Client()

	var workflow actionWorkflow
	if err := json.Unmarshal(actionRequest(t, client, ts.URL, "GET", "/repos/acme/demo/actions/workflows/status-triage.yml", "", 200), &workflow); err != nil {
		t.Fatal(err)
	}
	if workflow.Path != ".github/workflows/status-triage.yml" || workflow.Name != "Status Triage" || workflow.ID == 0 {
		t.Fatalf("workflow: %+v", workflow)
	}
	actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/actions/workflows/status-triage.yml/dispatches", `{"ref":"main","inputs":{"issue":7}}`, 204)

	run := waitForActionRun(t, client, ts.URL, "/repos/acme/demo/actions/workflows/status-triage.yml/runs?per_page=100", "Status Triage")
	if run.Event != "workflow_dispatch" || run.HeadBranch != "main" || run.HeadSHA == "" || run.WorkflowID != workflow.ID {
		t.Fatalf("run: %+v", run)
	}
	var got actionRun
	if err := json.Unmarshal(actionRequest(t, client, ts.URL, "GET", "/repos/acme/demo/actions/runs/"+itoa(run.ID), "", 200), &got); err != nil || got.ID != run.ID {
		t.Fatalf("get run: %+v %v", got, err)
	}
	log := jobLog(t, client, ts.URL, run)
	if !strings.Contains(log, "dispatch-ran") || !strings.Contains(log, "issue=7") {
		t.Fatalf("log: %s", log)
	}
	actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/actions/workflows/missing.yml/dispatches", `{"ref":"main"}`, 404)
	actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/actions/workflows/status-triage.yml/dispatches", `{"ref":"../bad"}`, 422)
	actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/actions/workflows/status-triage.yml/dispatches", `{"ref":"0000000000000000000000000000000000000000"}`, 422)
	body := actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/actions/workflows/status-triage.yml/dispatches", `{"ref":"refs/heads/ghost"}`, 422)
	if !strings.Contains(string(body), "No ref found") {
		t.Fatalf("ghost ref body: %s", body)
	}
	var list struct {
		TotalCount   int         `json:"total_count"`
		WorkflowRuns []actionRun `json:"workflow_runs"`
	}
	data := actionRequest(t, client, ts.URL, "GET", "/repos/acme/demo/actions/runs?per_page=100", "", 200)
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	for _, r := range list.WorkflowRuns {
		if r.HeadBranch == "ghost" {
			t.Fatalf("unresolved ref still queued a run: %+v", r)
		}
	}
	if list.TotalCount != 1 {
		t.Fatalf("runs after ghost ref: total=%d %+v", list.TotalCount, list.WorkflowRuns)
	}
}

// countRuns returns how many completed runs carry a given workflow name.
func countRuns(t *testing.T, client *http.Client, base, query, name string) int {
	t.Helper()
	data := actionRequest(t, client, base, "GET", "/repos/acme/demo/actions/runs?"+query, "", 200)
	var list struct {
		WorkflowRuns []actionRun `json:"workflow_runs"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, run := range list.WorkflowRuns {
		if run.Name == name && run.Status == "completed" {
			n++
		}
	}
	return n
}

// TestIssuePatchDispatchesOnlyNewLabels proves PATCH replaces labels without
// redispatching triggers that were already attached to the issue.
func TestIssuePatchDispatchesOnlyNewLabels(t *testing.T) {
	f := newPullFixture(t)
	shipyard := t.TempDir()
	stubShipyard(t, shipyard, "triage/run-status-triage", "triage-ran")
	stubShipyard(t, shipyard, "plan/run-status-plan", "plan-ran")
	d := newActionDispatcher(t, f.db, shipyard)
	ts := httptest.NewServer(NewWithDispatcher(f.db, "secret", d, "alice"))
	defer ts.Close()
	client := ts.Client()

	actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/labels", `{"name":"status:triage"}`, 201)
	actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/labels", `{"name":"status:plan"}`, 201)
	issue := actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/issues", `{"title":"bug"}`, 201)
	var created struct {
		Number int64 `json:"number"`
	}
	if err := json.Unmarshal(issue, &created); err != nil {
		t.Fatal(err)
	}
	path := "/repos/acme/demo/issues/" + itoa(created.Number)

	actionRequest(t, client, ts.URL, "PATCH", path, `{"labels":["status:triage"]}`, 200)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if countRuns(t, client, ts.URL, "event=issues&per_page=100", "Status Triage") == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := countRuns(t, client, ts.URL, "event=issues&per_page=100", "Status Triage"); got != 1 {
		t.Fatalf("first triage runs: %d", got)
	}

	// Replacing the labels with the same trigger must not redispatch it.
	actionRequest(t, client, ts.URL, "PATCH", path, `{"labels":["status:triage"]}`, 200)
	time.Sleep(400 * time.Millisecond)
	if got := countRuns(t, client, ts.URL, "event=issues&per_page=100", "Status Triage"); got != 1 {
		t.Fatalf("triage redispatched on identical PATCH: %d runs", got)
	}

	// Adding one new trigger alongside a kept one dispatches only the new one.
	actionRequest(t, client, ts.URL, "PATCH", path, `{"labels":["status:triage","status:plan"]}`, 200)
	deadline = time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if countRuns(t, client, ts.URL, "event=issues&per_page=100", "Status Plan") == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := countRuns(t, client, ts.URL, "event=issues&per_page=100", "Status Plan"); got != 1 {
		t.Fatalf("plan runs: %d", got)
	}
	if got := countRuns(t, client, ts.URL, "event=issues&per_page=100", "Status Triage"); got != 1 {
		t.Fatalf("triage runs after plan PATCH: %d", got)
	}
}

// TestLabelDispatchFailureSurfaces proves an enqueue failure after the label
// mutation committed is reported to the client instead of silently dropped,
// and that no doomed run row is persisted.
func TestLabelDispatchFailureSurfaces(t *testing.T) {
	f := newPullFixture(t)
	shipyard := t.TempDir()
	stubShipyard(t, shipyard, "triage/run-status-triage", "triage-ran")
	// The dispatcher points at an empty git root, so its ref resolution always fails.
	d := dispatcher.New(dispatcher.Config{
		Store: f.db, Git: gitstore.New(t.TempDir()), DataDir: f.db.DataDir,
		ShipyardDir: shipyard, APIURL: "http://drydock.test", APIToken: "secret", Workers: 1, Timeout: 10 * time.Second,
	})
	t.Cleanup(d.Close)
	ts := httptest.NewServer(NewWithDispatcher(f.db, "secret", d, "alice"))
	defer ts.Close()
	client := ts.Client()

	actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/labels", `{"name":"status:triage"}`, 201)
	actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/labels", `{"name":"status:plan"}`, 201)
	issue := actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/issues", `{"title":"bug"}`, 201)
	var created struct {
		Number int64 `json:"number"`
	}
	if err := json.Unmarshal(issue, &created); err != nil {
		t.Fatal(err)
	}
	path := "/repos/acme/demo/issues/" + itoa(created.Number)
	actionRequest(t, client, ts.URL, "POST", path+"/labels", `["status:triage"]`, 500)
	// Re-PATCHing a label the issue already carries dispatches nothing and succeeds.
	actionRequest(t, client, ts.URL, "PATCH", path, `{"labels":["status:triage"]}`, 200)
	// A genuinely new trigger still fails and is reported.
	actionRequest(t, client, ts.URL, "PATCH", path, `{"labels":["status:triage","status:plan"]}`, 500)

	var list struct {
		TotalCount int `json:"total_count"`
	}
	data := actionRequest(t, client, ts.URL, "GET", "/repos/acme/demo/actions/runs?per_page=100", "", 200)
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	if list.TotalCount != 0 {
		t.Fatalf("failed dispatch still persisted %d runs", list.TotalCount)
	}
}

func TestRetryEnqueue(t *testing.T) {
	calls := 0
	err := retryEnqueue(func() error {
		calls++
		if calls == 1 {
			return errors.New("busy")
		}
		return nil
	})
	if err != nil || calls != 2 {
		t.Fatalf("retryEnqueue: %v after %d calls", err, calls)
	}
	calls = 0
	if err := retryEnqueue(func() error {
		calls++
		return errors.New("down")
	}); err == nil || calls != 3 {
		t.Fatalf("retryEnqueue exhaustion: %v after %d calls", err, calls)
	}
}

func TestBranchPushThroughGitHTTPDispatchesCheck(t *testing.T) {
	f := newPullFixture(t)
	testGit(t, f.work, "checkout", "feature")
	if err := os.MkdirAll(filepath.Join(f.work, ".github", "shipyard"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.work, ".github", "shipyard", "check-changed"), []byte("#!/bin/sh\necho push-check-ran\n"), 0700); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.work, "add", ".github/shipyard/check-changed")
	testGit(t, f.work, "commit", "-m", "check")
	shipyard := t.TempDir()
	d := newActionDispatcher(t, f.db, shipyard)
	ts := httptest.NewServer(NewWithDispatcher(f.db, "secret", d, "alice"))
	defer ts.Close()
	remote := strings.Replace(ts.URL, "http://", "http://user:secret@", 1) + "/acme/demo.git"
	testGit(t, f.work, "push", remote, "feature:push-test")
	sha := testGit(t, f.work, "rev-parse", "HEAD")

	run := waitForActionRun(t, ts.Client(), ts.URL, "/repos/acme/demo/actions/runs?event=push&per_page=100", "CI")
	if run.HeadBranch != "push-test" || run.HeadSHA != sha {
		t.Fatalf("run: %+v", run)
	}
	log := jobLog(t, ts.Client(), ts.URL, run)
	if !strings.Contains(log, "push-check-ran") {
		t.Fatalf("log: %s", log)
	}
}
