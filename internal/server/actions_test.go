package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
	actionRequest(t, client, ts.URL, "PATCH", "/repos/acme/demo/pulls/1", `{"labels":["STATUS:STUCK","status:stuck"]}`, 200)
	actionRequest(t, client, ts.URL, "POST", "/repos/acme/demo/issues/1/labels", `["status:stuck"]`, 200)
	time.Sleep(400 * time.Millisecond)
	var countCI, countStuck int
	if err := f.db.DB.QueryRow(`SELECT (SELECT count(*) FROM workflow_runs WHERE workflow_path='ci.yml'),(SELECT count(*) FROM workflow_runs WHERE workflow_path='status-stuck.yml')`).Scan(&countCI, &countStuck); err != nil || countCI != 2 || countStuck != 1 {
		t.Fatalf("stuck check/duplicates: %d %d %v", countCI, countStuck, err)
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
	res, err := client.Get(ts.URL + "/api/v3/repos/acme/demo/actions/runs")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 401 {
		t.Fatalf("unauthenticated API: %d", res.StatusCode)
	}
	actionRequest(t, client, ts.URL, "GET", "/api/v3/repos/acme/demo/actions/workflows/status-triage.yml", "", 200)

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
	for _, query := range []string{"event=workflow_dispatch&branch=main&status=success&per_page=1", "event=push", "branch=other", "status=failure"} {
		data := actionRequest(t, client, ts.URL, "GET", "/repos/acme/demo/actions/runs?"+query, "", 200)
		var got struct {
			TotalCount int `json:"total_count"`
		}
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		want := 0
		if strings.HasPrefix(query, "event=workflow_dispatch") {
			want = 1
		}
		if got.TotalCount != want {
			t.Fatalf("filter %s: %d", query, got.TotalCount)
		}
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

	// POST duplicates and differently cased aliases refer to the same canonical label.
	actionRequest(t, client, ts.URL, "POST", path+"/labels", `["STATUS:TRIAGE","status:triage"]`, 200)
	actionRequest(t, client, ts.URL, "PATCH", path, `{"labels":["STATUS:TRIAGE","status:triage"]}`, 200)
	time.Sleep(400 * time.Millisecond)
	if got := countRuns(t, client, ts.URL, "event=issues&per_page=100", "Status Triage"); got != 1 {
		t.Fatalf("aliases redispatched: %d", got)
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
	actionRequest(t, client, ts.URL, "DELETE", path+"/labels/status:triage", "", 200)
	actionRequest(t, client, ts.URL, "POST", path+"/labels", `["status:triage"]`, 200)
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if countRuns(t, client, ts.URL, "event=issues&per_page=100", "Status Triage") == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := countRuns(t, client, ts.URL, "event=issues&per_page=100", "Status Triage"); got != 2 {
		t.Fatalf("readded label: %d", got)
	}
}

// TestEventOutboxRollbackAndRetry verifies insertion failures roll back the
// mutation and a transient ref failure leaves the committed event retryable.
func TestEventOutboxRollbackAndRetry(t *testing.T) {
	f := newPullFixture(t)
	shipyard := t.TempDir()
	stubShipyard(t, shipyard, "triage/run-status-triage", "triage-ran")
	badGit := gitstore.New(t.TempDir())
	d := dispatcher.New(dispatcher.Config{Store: f.db, Git: badGit, DataDir: f.db.DataDir, ShipyardDir: shipyard, APIURL: "http://drydock.test", APIToken: "secret", Workers: 1, Timeout: 10 * time.Second})
	t.Cleanup(d.Close)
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
	path := "/repos/acme/demo/issues/" + itoa(created.Number)
	if _, err := f.db.DB.Exec(`CREATE TRIGGER fail_outbox BEFORE INSERT ON event_outbox BEGIN SELECT RAISE(ABORT,'outbox failure'); END`); err != nil {
		t.Fatal(err)
	}
	actionRequest(t, client, ts.URL, "POST", path+"/labels", `["status:triage"]`, 422)
	var n int
	if err := f.db.DB.QueryRow(`SELECT count(*) FROM issue_labels`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("label rollback: %d %v", n, err)
	}
	if _, err := f.db.DB.Exec(`DROP TRIGGER fail_outbox`); err != nil {
		t.Fatal(err)
	}
	actionRequest(t, client, ts.URL, "POST", path+"/labels", `["status:triage"]`, 200)
	time.Sleep(350 * time.Millisecond)
	if err := f.db.DB.QueryRow(`SELECT count(*) FROM event_outbox WHERE delivered=0`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("pending: %d %v", n, err)
	}
	d.Close()
	d2 := newActionDispatcher(t, f.db, shipyard)
	_ = d2
	run := waitForActionRun(t, client, ts.URL, "/repos/acme/demo/actions/runs?event=issues", "Status Triage")
	if !strings.Contains(jobLog(t, client, ts.URL, run), "triage-ran") {
		t.Fatal("missing retry log")
	}
	time.Sleep(400 * time.Millisecond)
	if err := f.db.DB.QueryRow(`SELECT count(*) FROM workflow_runs`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("duplicate runs: %d %v", n, err)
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

func TestDispatchRefValidationPinningAndIsolation(t *testing.T) {
	f := newPullFixture(t)
	shipyard := t.TempDir()
	gate := filepath.Join(t.TempDir(), "gate")
	script := filepath.Join(shipyard, "triage", "run-status-triage")
	if err := os.MkdirAll(filepath.Dir(script), 0700); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\nif [ \"${ISSUE:-}\" = 1 ]; then while [ ! -f '" + gate + "' ]; do sleep .05; done; fi\ngit rev-parse HEAD\n"
	if err := os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	d := dispatcher.New(dispatcher.Config{Store: f.db, Git: gitstore.New(f.db.DataDir), DataDir: f.db.DataDir, ShipyardDir: shipyard, APIURL: "http://drydock.test", Workers: 1, Timeout: 10 * time.Second})
	t.Cleanup(d.Close)
	ts := httptest.NewServer(NewWithDispatcher(f.db, "secret", d))
	defer ts.Close()
	c := ts.Client()
	path := "/repos/acme/demo/actions/workflows/status-triage.yml/dispatches"
	for _, ref := range []string{"", strings.Repeat("0", 40), "-bad", "../bad", testGit(t, f.work, "rev-parse", "HEAD^{tree}"), testGit(t, f.work, "rev-parse", "HEAD:file.txt")} {
		raw, _ := json.Marshal(map[string]string{"ref": ref})
		actionRequest(t, c, ts.URL, "POST", path, string(raw), 422)
	}
	actionRequest(t, c, ts.URL, "POST", path, `{"ref":"main","inputs":{"issue":"1"}}`, 204)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		_ = f.db.DB.QueryRow(`SELECT count(*) FROM workflow_runs WHERE status='in_progress'`).Scan(&n)
		if n == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	actionRequest(t, c, ts.URL, "POST", path, `{"ref":"main","inputs":{"issue":"2"}}`, 204)
	testGit(t, f.work, "checkout", "main")
	if err := os.WriteFile(filepath.Join(f.work, "new-file"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.work, "add", "new-file")
	testGit(t, f.work, "commit", "-m", "move main")
	testGit(t, f.work, "push", "origin", "main")
	if err := os.WriteFile(gate, []byte("open"), 0600); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(10 * time.Second)
	var id int64
	var logPath, status, sha string
	for time.Now().Before(deadline) {
		err := f.db.DB.QueryRow(`SELECT id,log_path,status,head_sha FROM workflow_runs WHERE inputs LIKE '%"issue":"2"%'`).Scan(&id, &logPath, &status, &sha)
		if err == nil && status == "completed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	log, err := os.ReadFile(logPath)
	if err != nil || sha != f.main || !strings.Contains(string(log), f.main) {
		t.Fatalf("pinned sha=%s log=%s err=%v", sha, log, err)
	}
	actionRequest(t, c, ts.URL, "POST", "/repos", `{"owner":"acme","name":"other"}`, 201)
	actionRequest(t, c, ts.URL, "GET", "/repos/acme/other/actions/runs/"+itoa(id), "", 404)
	var job int64
	if err = f.db.DB.QueryRow(`SELECT id FROM workflow_jobs WHERE workflow_run_id=?`, id).Scan(&job); err != nil {
		t.Fatal(err)
	}
	actionRequest(t, c, ts.URL, "GET", "/repos/acme/other/actions/jobs/"+itoa(job)+"/logs", "", 404)
}

func TestPushDispatchPullHeads(t *testing.T) {
	f := newPullFixture(t)
	shipyard := t.TempDir()
	stubShipyard(t, shipyard, "review/run-review", "review")
	d := newActionDispatcher(t, f.db, shipyard)
	ts := httptest.NewServer(NewWithDispatcher(f.db, "secret", d))
	defer ts.Close()
	c := ts.Client()
	actionRequest(t, c, ts.URL, "POST", "/repos/acme/demo/pulls", `{"title":"feature","head":"feature","base":"main"}`, 201)
	testGit(t, f.work, "checkout", "feature")
	original := testGit(t, f.work, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(f.work, "push-file"), []byte("push"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.work, "add", "push-file")
	testGit(t, f.work, "commit", "-m", "push")
	sha := testGit(t, f.work, "rev-parse", "HEAD")
	remote := strings.Replace(ts.URL, "http://", "http://user:secret@", 1) + "/acme/demo.git"
	testGit(t, f.work, "push", remote, "feature")
	deadline := time.Now().Add(10 * time.Second)
	var count int
	for time.Now().Before(deadline) {
		_ = f.db.DB.QueryRow(`SELECT count(*) FROM workflow_runs WHERE head_sha=? AND event='pull_request'`, sha).Scan(&count)
		if count == 2 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if count != 2 {
		t.Fatalf("pushed runs: %d", count)
	}
	var checks int
	if err := f.db.DB.QueryRow(`SELECT count(*) FROM check_runs WHERE head_sha=?`, sha).Scan(&checks); err != nil || checks != 2 {
		t.Fatalf("checks %d: %v", checks, err)
	}
	testGit(t, f.work, "push", remote, "feature")
	time.Sleep(500 * time.Millisecond)
	if err := f.db.DB.QueryRow(`SELECT count(*) FROM workflow_runs WHERE head_sha=? AND event='pull_request'`, sha).Scan(&count); err != nil || count != 2 {
		t.Fatalf("duplicate runs %d %v", count, err)
	}
	// Wait for the opening workflows too, then return to their previously seen head.
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := f.db.DB.QueryRow(`SELECT count(*) FROM workflow_runs WHERE head_sha=? AND event='pull_request'`, original).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 2 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if count != 2 {
		t.Fatalf("opening runs: %d", count)
	}
	testGit(t, f.work, "push", "--force", remote, original+":refs/heads/feature")
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := f.db.DB.QueryRow(`SELECT count(*) FROM workflow_runs WHERE head_sha=? AND event='pull_request'`, original).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 4 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if count != 4 {
		t.Fatalf("restored head runs: %d", count)
	}
	if err := f.db.DB.QueryRow(`SELECT count(*) FROM check_runs WHERE head_sha=?`, original).Scan(&checks); err != nil || checks != 4 {
		t.Fatalf("restored head checks %d: %v", checks, err)
	}
	for _, workflow := range []string{"ci.yml", "pr-review.yml"} {
		if err := f.db.DB.QueryRow(`SELECT count(*) FROM workflow_runs WHERE head_sha=? AND event='pull_request' AND workflow_path=?`, original, workflow).Scan(&count); err != nil || count != 2 {
			t.Fatalf("restored %s runs %d: %v", workflow, count, err)
		}
	}
	if err := f.db.DB.QueryRow(`SELECT count(*) FROM workflow_runs WHERE head_sha=? AND event='push'`, original).Scan(&count); err != nil || count != 0 {
		t.Fatalf("restored branch runs %d: %v", count, err)
	}
	testGit(t, f.work, "push", remote, original+":refs/heads/feature")
	// A replayed receive intent with the same final ref must not dispatch again.
	var repoID int64
	if err := f.db.DB.QueryRow(`SELECT id FROM repos WHERE owner='acme' AND name='demo'`).Scan(&repoID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.BeginReceive(t.Context(), repoID, "acme", "demo"); err != nil {
		t.Fatal(err)
	}
	d.EndReceive(repoID)
	time.Sleep(500 * time.Millisecond)
	if err := f.db.DB.QueryRow(`SELECT count(*) FROM workflow_runs WHERE head_sha=? AND event='pull_request'`, original).Scan(&count); err != nil || count != 4 {
		t.Fatalf("duplicate restored head runs %d: %v", count, err)
	}
}

func TestPushDispatchReconciliationRollsBackAndRetries(t *testing.T) {
	f := newPullFixture(t)
	shipyard := t.TempDir()
	stubShipyard(t, shipyard, "review/run-review", "review")
	d := newActionDispatcher(t, f.db, shipyard)
	ts := httptest.NewServer(NewWithDispatcher(f.db, "secret", d))
	defer ts.Close()
	actionRequest(t, ts.Client(), ts.URL, "POST", "/repos/acme/demo/pulls", `{"title":"feature","head":"feature","base":"main"}`, 201)
	testGit(t, f.work, "checkout", "feature")
	original := testGit(t, f.work, "rev-parse", "HEAD")
	if _, err := f.db.DB.Exec(`CREATE TRIGGER fail_pull_push BEFORE INSERT ON event_outbox WHEN NEW.kind='pull_push' BEGIN SELECT RAISE(ABORT,'push failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.work, "retry"), []byte("push"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.work, "add", "retry")
	testGit(t, f.work, "commit", "-m", "retry push")
	sha := testGit(t, f.work, "rev-parse", "HEAD")
	remote := strings.Replace(ts.URL, "http://", "http://user:secret@", 1) + "/acme/demo.git"
	testGit(t, f.work, "push", remote, "feature")
	// The failed enqueue must leave both the old head and the intent intact.
	time.Sleep(500 * time.Millisecond)
	var head string
	var intents int
	if err := f.db.DB.QueryRow(`SELECT head_sha, (SELECT count(*) FROM receive_intents) FROM pull_request_details`).Scan(&head, &intents); err != nil || head != original || intents != 1 {
		t.Fatalf("rollback head=%s intents=%d: %v", head, intents, err)
	}
	if _, err := f.db.DB.Exec(`DROP TRIGGER fail_pull_push`); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	var runs int
	for time.Now().Before(deadline) {
		if err := f.db.DB.QueryRow(`SELECT (SELECT count(*) FROM workflow_runs WHERE head_sha=? AND event='pull_request'), (SELECT count(*) FROM receive_intents)`, sha).Scan(&runs, &intents); err != nil {
			t.Fatal(err)
		}
		if runs == 2 && intents == 0 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if runs != 2 || intents != 0 {
		t.Fatalf("retry runs=%d intents=%d", runs, intents)
	}
}

func TestPushPullHeadWithSameNamedTagThroughGitHTTP(t *testing.T) {
	f := newPullFixture(t)
	shipyard := t.TempDir()
	stubShipyard(t, shipyard, "review/run-review", "review")
	d := newActionDispatcher(t, f.db, shipyard)
	ts := httptest.NewServer(NewWithDispatcher(f.db, "secret", d))
	defer ts.Close()
	actionRequest(t, ts.Client(), ts.URL, "POST", "/repos/acme/demo/pulls", `{"title":"feature","head":"feature","base":"main"}`, 201)

	testGit(t, f.work, "checkout", "feature")
	testGit(t, f.work, "tag", "feature")
	testGit(t, f.work, "push", "origin", "refs/tags/feature:refs/tags/feature")
	if err := os.WriteFile(filepath.Join(f.work, "push-file"), []byte("push"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.work, "add", "push-file")
	testGit(t, f.work, "commit", "-m", "advance feature")
	sha := testGit(t, f.work, "rev-parse", "HEAD")
	remote := strings.Replace(ts.URL, "http://", "http://user:secret@", 1) + "/acme/demo.git"
	testGit(t, f.work, "push", remote, "refs/heads/feature:refs/heads/feature")

	deadline := time.Now().Add(10 * time.Second)
	var count int
	for time.Now().Before(deadline) {
		if err := f.db.DB.QueryRow(`SELECT count(*) FROM workflow_runs WHERE head_sha=? AND event='pull_request' AND branch='feature' AND name IN ('CI','PR review')`, sha).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 2 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if count != 2 {
		t.Fatalf("PR CI and review runs for feature: %d", count)
	}
	var head string
	var branchEvents int
	if err := f.db.DB.QueryRow(`SELECT head_sha FROM pull_request_details`).Scan(&head); err != nil || head != sha {
		t.Fatalf("PR head %s, want %s: %v", head, sha, err)
	}
	if err := f.db.DB.QueryRow(`SELECT count(*) FROM event_outbox WHERE kind='branch_push' AND head_sha=?`, sha).Scan(&branchEvents); err != nil || branchEvents != 0 {
		t.Fatalf("unexpected branch events %d: %v", branchEvents, err)
	}
}

func TestEventOutboxExpansionRollsBackAndRetries(t *testing.T) {
	f := newPullFixture(t)
	shipyard := t.TempDir()
	stubShipyard(t, shipyard, "review/run-review", "review")
	if _, err := f.db.DB.Exec(`CREATE TRIGGER fail_job BEFORE INSERT ON workflow_jobs BEGIN SELECT RAISE(ABORT,'job failure'); END`); err != nil {
		t.Fatal(err)
	}
	d := newActionDispatcher(t, f.db, shipyard)
	ts := httptest.NewServer(NewWithDispatcher(f.db, "secret", d))
	defer ts.Close()
	actionRequest(t, ts.Client(), ts.URL, "POST", "/repos/acme/demo/pulls", `{"title":"feature","head":"feature","base":"main"}`, 201)
	time.Sleep(500 * time.Millisecond)
	var runs, checks, pending int
	if err := f.db.DB.QueryRow(`SELECT (SELECT count(*) FROM workflow_runs),(SELECT count(*) FROM check_runs),(SELECT count(*) FROM event_outbox WHERE delivered=0)`).Scan(&runs, &checks, &pending); err != nil || runs != 0 || checks != 0 || pending != 1 {
		t.Fatalf("rollback runs=%d checks=%d pending=%d: %v", runs, checks, pending, err)
	}
	if _, err := f.db.DB.Exec(`DROP TRIGGER fail_job`); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_ = f.db.DB.QueryRow(`SELECT count(*) FROM workflow_runs`).Scan(&runs)
		if runs == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	if err := f.db.DB.QueryRow(`SELECT (SELECT count(*) FROM workflow_runs),(SELECT count(*) FROM check_runs),(SELECT count(*) FROM event_outbox WHERE delivered=0)`).Scan(&runs, &checks, &pending); err != nil || runs != 2 || checks != 2 || pending != 0 {
		t.Fatalf("retry runs=%d checks=%d pending=%d: %v", runs, checks, pending, err)
	}
}

func TestPushDispatchIntentRecoversAfterRestart(t *testing.T) {
	f := newPullFixture(t)
	shipyard := t.TempDir()
	stubShipyard(t, shipyard, "review/run-review", "review")
	d := newActionDispatcher(t, f.db, shipyard)
	ts := httptest.NewServer(NewWithDispatcher(f.db, "secret", d))
	defer ts.Close()
	actionRequest(t, ts.Client(), ts.URL, "POST", "/repos/acme/demo/pulls", `{"title":"feature","head":"feature","base":"main"}`, 201)
	var repoID int64
	if err := f.db.DB.QueryRow(`SELECT id FROM repos WHERE owner='acme' AND name='demo'`).Scan(&repoID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.BeginReceive(t.Context(), repoID, "acme", "demo"); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.work, "checkout", "feature")
	if err := os.WriteFile(filepath.Join(f.work, "recovered"), []byte("push"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.work, "add", "recovered")
	testGit(t, f.work, "commit", "-m", "recovered push")
	testGit(t, f.work, "push", "origin", "feature")
	sha := testGit(t, f.work, "rev-parse", "HEAD")
	d.Close()
	d2 := newActionDispatcher(t, f.db, shipyard)
	_ = d2
	deadline := time.Now().Add(10 * time.Second)
	var runs, intents int
	for time.Now().Before(deadline) {
		if err := f.db.DB.QueryRow(`SELECT (SELECT count(*) FROM workflow_runs WHERE head_sha=?),(SELECT count(*) FROM receive_intents)`, sha).Scan(&runs, &intents); err != nil {
			t.Fatal(err)
		}
		if runs == 2 && intents == 0 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if runs != 2 || intents != 0 {
		t.Fatalf("recovered runs=%d intents=%d", runs, intents)
	}
}

// TestDispatchNestedHTTP exercises real authenticated Actions dispatch from every slot.
func TestDispatchNestedHTTP(t *testing.T) {
	f := newPullFixture(t)
	shipyard := t.TempDir()
	dir := t.TempDir()
	script := filepath.Join(shipyard, "triage", "run-status-triage")
	if err := os.MkdirAll(filepath.Dir(script), 0700); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("#!/bin/sh\ntouch '%s/start-'\"$RUN_ID\"\nwhile [ \"$(find '%s' -name 'start-*' | wc -l)\" -lt 2 ]; do sleep .05; done\nDRYDOCK_NESTED_API=1 '%s' -test.run='^TestDispatchNestedHTTPHelper$' >/dev/null || exit 1\ntouch '%s/done-'\"$RUN_ID\"\nwhile [ ! -f '%s/gate' ]; do sleep .05; done\n", dir, dir, binary, dir, dir)
	if err = os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(nil)
	api := "http://" + ts.Listener.Addr().String()
	d := dispatcher.New(dispatcher.Config{Store: f.db, Git: gitstore.New(f.db.DataDir), DataDir: f.db.DataDir, ShipyardDir: shipyard, APIURL: api, APIToken: "secret", Workers: 2, Timeout: 10 * time.Second})
	t.Cleanup(d.Close)
	ts.Config.Handler = NewWithDispatcher(f.db, "secret", d)
	ts.Start()
	defer ts.Close()
	path := "/repos/acme/demo/actions/workflows/status-triage.yml/dispatches"
	for i := 0; i < 2; i++ {
		actionRequest(t, ts.Client(), api, "POST", path, `{"ref":"main"}`, 204)
	}
	deadline := time.Now().Add(8 * time.Second)
	var files []string
	for time.Now().Before(deadline) {
		files, _ = filepath.Glob(filepath.Join(dir, "done-*"))
		if len(files) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(files) != 2 {
		t.Fatalf("nested HTTP dispatches completed: %d", len(files))
	}
	var children int
	if err := f.db.DB.QueryRow(`SELECT count(*) FROM workflow_runs WHERE workflow_path='ci.yml' AND status='queued'`).Scan(&children); err != nil || children != 2 {
		t.Fatalf("nested children %d: %v", children, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gate"), []byte("open"), 0600); err != nil {
		t.Fatal(err)
	}
}
func TestDispatchNestedHTTPHelper(t *testing.T) {
	if os.Getenv("DRYDOCK_NESTED_API") == "" {
		return
	}
	req, err := http.NewRequest("POST", os.Getenv("SHIPYARD_API_URL")+"/repos/acme/demo/actions/workflows/ci.yml/dispatches", strings.NewReader(`{"ref":"main"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+os.Getenv("GH_TOKEN"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 204 {
		t.Fatalf("dispatch %s", resp.Status)
	}
}

func TestPushDispatchWithoutDispatcherPersistsIntent(t *testing.T) {
	f := newPullFixture(t)
	ts := httptest.NewServer(New(f.db, "secret"))
	defer ts.Close()
	actionRequest(t, ts.Client(), ts.URL, "POST", "/repos/acme/demo/pulls", `{"title":"feature","head":"feature","base":"main"}`, 201)
	testGit(t, f.work, "checkout", "feature")
	if err := os.WriteFile(filepath.Join(f.work, "offline"), []byte("push"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.work, "add", "offline")
	testGit(t, f.work, "commit", "-m", "offline push")
	sha := testGit(t, f.work, "rev-parse", "HEAD")
	remote := strings.Replace(ts.URL, "http://", "http://user:secret@", 1) + "/acme/demo.git"
	testGit(t, f.work, "push", remote, "feature")
	var intents int
	if err := f.db.DB.QueryRow(`SELECT count(*) FROM receive_intents`).Scan(&intents); err != nil || intents != 1 {
		t.Fatalf("intents=%d: %v", intents, err)
	}
	shipyard := t.TempDir()
	stubShipyard(t, shipyard, "review/run-review", "review")
	newActionDispatcher(t, f.db, shipyard)
	deadline := time.Now().Add(10 * time.Second)
	var runs int
	for time.Now().Before(deadline) {
		if err := f.db.DB.QueryRow(`SELECT (SELECT count(*) FROM workflow_runs WHERE head_sha=?),(SELECT count(*) FROM receive_intents)`, sha).Scan(&runs, &intents); err != nil {
			t.Fatal(err)
		}
		if runs == 2 && intents == 0 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("runs=%d intents=%d", runs, intents)
}

func TestPushDispatchWithoutDispatcherRejectsUnrecordedReceive(t *testing.T) {
	f := newPullFixture(t)
	ts := httptest.NewServer(New(f.db, "secret"))
	defer ts.Close()
	testGit(t, f.work, "checkout", "feature")
	testGit(t, f.work, "commit", "--allow-empty", "-m", "unrecorded")
	if _, err := f.db.DB.Exec(`CREATE TRIGGER reject_receive BEFORE INSERT ON receive_intents BEGIN SELECT RAISE(ABORT,'intent failure'); END`); err != nil {
		t.Fatal(err)
	}
	remote := strings.Replace(ts.URL, "http://", "http://user:secret@", 1) + "/acme/demo.git"
	cmd := exec.Command("git", "push", remote, "feature")
	cmd.Dir = f.work
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("push unexpectedly succeeded: %s", out)
	}
	if got := testGit(t, f.work, "--git-dir", f.bare, "rev-parse", "refs/heads/feature"); got != f.feat {
		t.Fatalf("ref advanced without intent: %s", got)
	}
}

func TestActionJobCheckRunURLUsesRunCheckRunID(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	if _, err = db.CreateRepo(ctx, "acme", "demo", false, "main", true); err != nil {
		t.Fatal(err)
	}
	var repoID, checkID int64
	if err = db.DB.QueryRow(`SELECT id FROM repos WHERE owner=? AND name=?`, "acme", "demo").Scan(&repoID); err != nil {
		t.Fatal(err)
	}
	// A spare check run keeps the run's check-run ID different from the job ID,
	// which is the case that exposes a URL built from the job ID.
	if _, err = db.DB.Exec(`INSERT INTO check_runs(repo_id,name,status) VALUES(?,?,?)`, repoID, "spare", "completed"); err != nil {
		t.Fatal(err)
	}
	if err = db.DB.QueryRow(`INSERT INTO check_runs(repo_id,name,status) VALUES(?,?,?) RETURNING id`, repoID, "check", "completed").Scan(&checkID); err != nil {
		t.Fatal(err)
	}
	var runID, jobID int64
	if err = db.DB.QueryRow(`INSERT INTO workflow_runs(repo_id,name,status,check_run_id) VALUES(?,?,?,?) RETURNING id`, repoID, "CI", "completed", checkID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if err = db.DB.QueryRow(`INSERT INTO workflow_jobs(workflow_run_id,name,status) VALUES(?,?,?) RETURNING id`, runID, "check", "completed").Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if jobID == checkID {
		t.Fatalf("job ID %d and check-run ID %d must differ for this test", jobID, checkID)
	}
	ts := httptest.NewServer(New(db, "secret"))
	defer ts.Close()
	data := actionRequest(t, ts.Client(), ts.URL, "GET", "/repos/acme/demo/actions/runs/"+itoa(runID)+"/jobs", "", 200)
	var jobs struct {
		TotalCount int64       `json:"total_count"`
		Jobs       []actionJob `json:"jobs"`
	}
	if err := json.Unmarshal(data, &jobs); err != nil {
		t.Fatal(err)
	}
	if jobs.TotalCount != 1 || len(jobs.Jobs) != 1 {
		t.Fatalf("jobs: %s", data)
	}
	root := ts.URL + "/repos/acme/demo"
	if got, want := jobs.Jobs[0].URL, root+"/actions/jobs/"+itoa(jobID); got != want {
		t.Fatalf("url = %q, want %q", got, want)
	}
	if got, want := jobs.Jobs[0].CheckRunURL, root+"/check-runs/"+itoa(checkID); got != want {
		t.Fatalf("check_run_url = %q, want %q (job %d, check run %d)", got, want, jobID, checkID)
	}
	req, err := http.NewRequest(http.MethodGet, jobs.Jobs[0].CheckRunURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer secret")
	res, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d want 200", jobs.Jobs[0].CheckRunURL, res.StatusCode)
	}
	var linked checkRun
	if err := json.NewDecoder(res.Body).Decode(&linked); err != nil {
		t.Fatal(err)
	}
	if linked.ID != checkID || linked.Name != "check" {
		t.Fatalf("GET %s: id %d name %q, want id %d name %q", jobs.Jobs[0].CheckRunURL, linked.ID, linked.Name, checkID, "check")
	}
}
