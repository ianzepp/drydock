package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ianzepp/drydock/internal/gitstore"
	"github.com/ianzepp/drydock/internal/store"
)

func gitRun(t *testing.T, dir string, args ...string) string {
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

// seedRepo creates a repository whose default branch carries an executable
// check script, the way a real dispatch target looks.
func seedRepo(t *testing.T) (*store.Store, *gitstore.Store, store.Repo, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "drydock.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	repo, err := db.CreateRepo(ctx, "acme", "demo", false, "main", true)
	if err != nil {
		t.Fatal(err)
	}
	g := gitstore.New(db.DataDir)
	if err := g.Init(ctx, "acme", "demo", "main"); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work")
	gitRun(t, dir, "init", "-b", "main", work)
	gitRun(t, work, "config", "user.name", "test")
	gitRun(t, work, "config", "user.email", "test@example.com")
	script := filepath.Join(work, ".github", "shipyard", "check-changed")
	if err := os.MkdirAll(filepath.Dir(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho recovery-ok\n"), 0700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, work, "add", ".github/shipyard/check-changed")
	gitRun(t, work, "commit", "-m", "check")
	gitRun(t, work, "remote", "add", "origin", g.Path("acme", "demo"))
	gitRun(t, work, "push", "origin", "main")
	sha := strings.TrimSpace(string(mustGitRun(t, g, ctx, "acme", "demo", "rev-parse", "HEAD")))
	return db, g, repo, sha
}

func mustGitRun(t *testing.T, g *gitstore.Store, ctx context.Context, owner, name string, args ...string) []byte {
	t.Helper()
	out, err := g.Run(ctx, owner, name, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

func testConfig(db *store.Store, g *gitstore.Store, shipyard string) Config {
	return Config{
		Store: db, Git: g, DataDir: db.DataDir, ShipyardDir: shipyard,
		APIURL: "http://drydock.test", APIToken: "secret", Workers: 2, Timeout: 10 * time.Second,
	}
}

// insertRun persists a run the way enqueue does, but with a chosen status, to
// simulate work accepted by a previous process.
func insertRun(t *testing.T, db *store.Store, repo store.Repo, sha, status string) int64 {
	t.Helper()
	ctx := context.Background()
	tx, err := db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	t0 := now()
	var runID int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO workflow_runs(repo_id,name,status,workflow_path,event,branch,head_sha,run_number,run_attempt,display_title,actor_login,inputs,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id`,
		repo.ID, "CI", status, "ci.yml", "push", "main", sha, 1, 1, "CI", "acme", "{}", t0, t0).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	var jobID int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO workflow_jobs(workflow_run_id,name,status,head_sha,created_at,updated_at) VALUES(?,?,?,?,?,?) RETURNING id`, runID, "check", status, sha, t0, t0).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	var checkID int64
	root := "http://drydock.test/repos/acme/demo"
	if err := tx.QueryRowContext(ctx, `INSERT INTO check_runs(repo_id,name,status,head_sha,external_id,details_url,user_login,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?) RETURNING id`,
		repo.ID, "check", status, sha, "drydock-run-"+strconvI64(runID), root+"/actions/runs/"+strconvI64(runID), "acme", t0, t0).Scan(&checkID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET check_run_id=?,url=?,html_url=? WHERE id=?`, checkID, root+"/actions/runs/"+strconvI64(runID), root+"/actions/runs/"+strconvI64(runID), runID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return runID
}

func strconvI64(n int64) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func runState(t *testing.T, db *store.Store, id int64) (string, string, string) {
	t.Helper()
	var status, conclusion, logPath string
	if err := db.DB.QueryRow(`SELECT status,COALESCE(conclusion,''),COALESCE(log_path,'') FROM workflow_runs WHERE id=?`, id).Scan(&status, &conclusion, &logPath); err != nil {
		t.Fatal(err)
	}
	return status, conclusion, logPath
}

func waitForRuns(t *testing.T, db *store.Store, ids []int64) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		done := true
		for _, id := range ids {
			status, conclusion, _ := runState(t, db, id)
			if status != "completed" || conclusion != "success" {
				done = false
				break
			}
		}
		if done {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, id := range ids {
		status, conclusion, _ := runState(t, db, id)
		t.Logf("run %d: %s/%s", id, status, conclusion)
	}
	t.Fatalf("runs %v did not complete successfully", ids)
}

// TestNewRecoversPersistedRuns resumes queued work but fails interrupted work.
func TestNewRecoversPersistedRuns(t *testing.T) {
	db, g, repo, sha := seedRepo(t)
	shipyard := t.TempDir()
	queued := insertRun(t, db, repo, sha, "queued")
	interrupted := insertRun(t, db, repo, sha, "in_progress")

	d := New(testConfig(db, g, shipyard))
	defer d.Close()
	waitForRuns(t, db, []int64{queued})

	for _, id := range []int64{queued} {
		status, conclusion, logPath := runState(t, db, id)
		if status != "completed" || conclusion != "success" {
			t.Fatalf("run %d: %s/%s", id, status, conclusion)
		}
		data, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("run %d log: %v", id, err)
		}
		if !strings.Contains(string(data), "recovery-ok") {
			t.Fatalf("run %d log: %s", id, data)
		}
	}
	status, conclusion, path := runState(t, db, interrupted)
	if status != "completed" || conclusion != "failure" {
		t.Fatalf("interrupted: %s/%s", status, conclusion)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "Interrupted") {
		t.Fatalf("interrupted log: %s %v", data, err)
	}
	for _, q := range []string{`SELECT status,conclusion FROM workflow_jobs WHERE workflow_run_id=?`, `SELECT status,conclusion FROM check_runs WHERE id=(SELECT check_run_id FROM workflow_runs WHERE id=?)`} {
		var st, co string
		if err := db.DB.QueryRow(q, interrupted).Scan(&st, &co); err != nil || st != "completed" || co != "failure" {
			t.Fatalf("interrupted linked state: %s/%s %v", st, co, err)
		}
	}
	var checkStatus, checkConclusion string
	if err := db.DB.QueryRow(`SELECT status,conclusion FROM check_runs WHERE external_id=?`, "drydock-run-"+strconvI64(queued)).Scan(&checkStatus, &checkConclusion); err != nil {
		t.Fatal(err)
	}
	if checkStatus != "completed" || checkConclusion != "success" {
		t.Fatalf("check run: %s/%s", checkStatus, checkConclusion)
	}
}

// TestResolveRejectsUnknownRef proves a dispatch ref that does not exist is
// rejected instead of silently running the default branch, and that nothing is
// persisted for it.
func TestResolveRejectsUnknownRef(t *testing.T) {
	db, g, repo, _ := seedRepo(t)
	shipyard := t.TempDir()
	d := New(testConfig(db, g, shipyard))
	defer d.Close()

	err := d.enqueue(context.Background(), repo, Request{Workflow: "ci.yml", Event: "push", Ref: "refs/heads/ghost", Branch: "ghost"})
	if err == nil || !strings.Contains(err.Error(), ErrRefNotFound.Error()) {
		t.Fatalf("enqueue ghost ref: %v", err)
	}
	var n int
	if err := db.DB.QueryRow(`SELECT COUNT(*) FROM workflow_runs`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("persisted %d runs for unresolved ref", n)
	}
}

func TestResolveCommitObjects(t *testing.T) {
	db, g, repo, sha := seedRepo(t)
	d := New(testConfig(db, g, t.TempDir()))
	defer d.Close()
	tree := strings.TrimSpace(string(mustGitRun(t, g, context.Background(), "acme", "demo", "rev-parse", "HEAD^{tree}")))
	for _, ref := range []string{strings.Repeat("0", 40), tree} {
		if err := d.WorkflowDispatch(context.Background(), repo, "ci.yml", ref, nil); !errors.Is(err, ErrRefNotFound) {
			t.Fatalf("ref %s: %v", ref, err)
		}
	}
	var count int
	if err := db.DB.QueryRow(`SELECT count(*) FROM workflow_runs`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("runs: %d, %v", count, err)
	}
	req := Request{Ref: sha}
	if err := d.resolve(context.Background(), repo, &req); err != nil || req.HeadSHA != sha {
		t.Fatalf("valid SHA: %+v %v", req, err)
	}
}

func TestRecoveryRepairsCompletedRun(t *testing.T) {
	db, g, repo, sha := seedRepo(t)
	id := insertRun(t, db, repo, sha, "in_progress")
	if _, err := db.DB.Exec(`UPDATE workflow_runs SET status='completed', conclusion='failure', log_path='saved', completed_at='2020-01-01T00:00:00Z' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	d := New(testConfig(db, g, t.TempDir()))
	defer d.Close()
	for _, query := range []string{`SELECT status,conclusion,completed_at FROM workflow_jobs WHERE workflow_run_id=?`, `SELECT status,conclusion,completed_at FROM check_runs WHERE id=(SELECT check_run_id FROM workflow_runs WHERE id=?)`} {
		var status, conclusion, completed string
		if err := db.DB.QueryRow(query, id).Scan(&status, &conclusion, &completed); err != nil || status != "completed" || conclusion != "failure" || completed != "2020-01-01T00:00:00Z" {
			t.Fatalf("repair: %s %s %s %v", status, conclusion, completed, err)
		}
	}
}

func TestCompletionRollsBackOnJobFailure(t *testing.T) {
	db, g, repo, sha := seedRepo(t)
	d := New(testConfig(db, g, t.TempDir()))
	defer d.Close()
	id := insertRun(t, db, repo, sha, "in_progress")
	var job, check int64
	if err := db.DB.QueryRow(`SELECT j.id,r.check_run_id FROM workflow_runs r JOIN workflow_jobs j ON j.workflow_run_id=r.id WHERE r.id=?`, id).Scan(&job, &check); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec(`CREATE TRIGGER fail_job BEFORE UPDATE ON workflow_jobs BEGIN SELECT RAISE(ABORT,'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := d.completeOnce(context.Background(), id, job, check, "success", "log", "", "", now(), now()); err == nil {
		t.Fatal("expected completion failure")
	}
	status, _, _ := runState(t, db, id)
	if status != "in_progress" {
		t.Fatalf("partial completion persisted: %s", status)
	}
}

func TestCompletionCommitFailureRollsBack(t *testing.T) {
	db, g, repo, sha := seedRepo(t)
	d := NewPaused(testConfig(db, g, t.TempDir()))
	defer d.Close()
	id := insertRun(t, db, repo, sha, "in_progress")
	var job, check int64
	if err := db.DB.QueryRow(`SELECT j.id,r.check_run_id FROM workflow_runs r JOIN workflow_jobs j ON j.workflow_run_id=r.id WHERE r.id=?`, id).Scan(&job, &check); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`CREATE TABLE completion_parent (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE completion_child (id INTEGER REFERENCES completion_parent(id) DEFERRABLE INITIALLY DEFERRED)`,
		`CREATE TRIGGER fail_commit AFTER UPDATE ON check_runs BEGIN INSERT INTO completion_child VALUES (99); END`,
	} {
		if _, err := db.DB.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.completeOnce(context.Background(), id, job, check, "success", "log", "", "", now(), now()); err == nil {
		t.Fatal("expected commit failure")
	}
	for _, query := range []string{
		`SELECT status FROM workflow_runs WHERE id=?`,
		`SELECT status FROM workflow_jobs WHERE workflow_run_id=?`,
		`SELECT status FROM check_runs WHERE id=(SELECT check_run_id FROM workflow_runs WHERE id=?)`,
	} {
		var status string
		if err := db.DB.QueryRow(query, id).Scan(&status); err != nil || status != "in_progress" {
			t.Fatalf("commit failure persisted a partial completion: %s, %v", status, err)
		}
	}
	if _, err := db.DB.Exec(`DROP TRIGGER fail_commit`); err != nil {
		t.Fatal(err)
	}
	if err := d.completeOnce(context.Background(), id, job, check, "success", "log", "", "", now(), now()); err != nil {
		t.Fatalf("completion after commit failure: %v", err)
	}
}

type completionLog chan string

func (c completionLog) Write(p []byte) (int, error) {
	select {
	case c <- string(p):
	default:
	}
	return len(p), nil
}

func TestCompletionRetriesWithoutRerunningScript(t *testing.T) {
	db, g, repo, sha := seedRepo(t)
	shipyard := t.TempDir()
	marker := filepath.Join(t.TempDir(), "executions")
	script := filepath.Join(shipyard, "triage", "run-status-triage")
	if err := os.MkdirAll(filepath.Dir(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho run >> '"+marker+"'\nexit 7\n"), 0700); err != nil {
		t.Fatal(err)
	}
	id := insertRun(t, db, repo, sha, "queued")
	if _, err := db.DB.Exec(`UPDATE workflow_runs SET workflow_path='status-triage.yml' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec(`CREATE TRIGGER fail_job BEFORE UPDATE ON workflow_jobs WHEN NEW.status='completed' BEGIN SELECT RAISE(ABORT,'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	logs := make(completionLog, 10)
	originalOutput := log.Writer()
	log.SetOutput(logs)
	defer log.SetOutput(originalOutput)
	d := New(testConfig(db, g, shipyard))
	defer d.Close()
	select {
	case message := <-logs:
		if !strings.Contains(message, "completion for run "+strconvI64(id)+" failed:") || !strings.Contains(message, "test failure") {
			t.Fatalf("unexpected completion log: %s", message)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("completion failure was not logged")
	}
	for _, query := range []string{
		`SELECT status FROM workflow_runs WHERE id=?`,
		`SELECT status FROM workflow_jobs WHERE workflow_run_id=?`,
		`SELECT status FROM check_runs WHERE id=(SELECT check_run_id FROM workflow_runs WHERE id=?)`,
	} {
		var status string
		if err := db.DB.QueryRow(query, id).Scan(&status); err != nil || status != "in_progress" {
			t.Fatalf("completion was not rolled back: %s, %v", status, err)
		}
	}
	if _, err := db.DB.Exec(`DROP TRIGGER fail_job`); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		status, _, _ := runState(t, db, id)
		if status == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("completion was not retried")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, query := range []string{
		`SELECT status,conclusion FROM workflow_runs WHERE id=?`,
		`SELECT status,conclusion FROM workflow_jobs WHERE workflow_run_id=?`,
		`SELECT status,conclusion FROM check_runs WHERE id=(SELECT check_run_id FROM workflow_runs WHERE id=?)`,
	} {
		var status, conclusion string
		if err := db.DB.QueryRow(query, id).Scan(&status, &conclusion); err != nil || status != "completed" || conclusion != "failure" {
			t.Fatalf("terminal result: %s %s, %v", status, conclusion, err)
		}
	}
	var runLog, jobLog, runStarted, jobStarted, checkStarted, runCompleted, jobCompleted, checkCompleted, summary string
	if err := db.DB.QueryRow(`SELECT r.log_path,j.log_path,r.started_at,j.started_at,c.started_at,r.completed_at,j.completed_at,c.completed_at,c.output_summary FROM workflow_runs r JOIN workflow_jobs j ON j.workflow_run_id=r.id JOIN check_runs c ON c.id=r.check_run_id WHERE r.id=?`, id).Scan(&runLog, &jobLog, &runStarted, &jobStarted, &checkStarted, &runCompleted, &jobCompleted, &checkCompleted, &summary); err != nil {
		t.Fatal(err)
	}
	if runLog == "" || runLog != jobLog || runStarted == "" || runStarted != jobStarted || runStarted != checkStarted || runCompleted == "" || runCompleted != jobCompleted || runCompleted != checkCompleted || !strings.Contains(summary, "exit status 7") {
		t.Fatalf("inconsistent terminal result: logs %q %q, started %q %q %q, completed %q %q %q, summary %q", runLog, jobLog, runStarted, jobStarted, checkStarted, runCompleted, jobCompleted, checkCompleted, summary)
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "run\n" {
		t.Fatalf("script executions: %q, %v", data, err)
	}
}

func TestCompletionRetryStopsOnClose(t *testing.T) {
	db, g, repo, sha := seedRepo(t)
	id := insertRun(t, db, repo, sha, "in_progress")
	var job, check int64
	if err := db.DB.QueryRow(`SELECT j.id,r.check_run_id FROM workflow_runs r JOIN workflow_jobs j ON j.workflow_run_id=r.id WHERE r.id=?`, id).Scan(&job, &check); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec(`CREATE TRIGGER fail_job BEFORE UPDATE ON workflow_jobs BEGIN SELECT RAISE(ABORT,'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	logs := make(completionLog, 10)
	originalOutput := log.Writer()
	log.SetOutput(logs)
	defer log.SetOutput(originalOutput)
	d := NewPaused(testConfig(db, g, t.TempDir()))
	done := make(chan struct{})
	go func() {
		d.complete(context.Background(), id, job, check, "success", "log", "")
		close(done)
	}()
	select {
	case <-logs:
	case <-time.After(10 * time.Second):
		d.Close()
		<-done
		t.Fatal("completion failure was not logged")
	}
	d.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("completion retry did not stop on close")
	}
}

func TestCompletionConnectionWaitStopsOnClose(t *testing.T) {
	db, g, repo, sha := seedRepo(t)
	shipyard := t.TempDir()
	dir := t.TempDir()
	started, gate := filepath.Join(dir, "started"), filepath.Join(dir, "gate")
	script := filepath.Join(shipyard, "triage", "run-status-triage")
	if err := os.MkdirAll(filepath.Dir(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch '"+started+"'\nwhile [ ! -f '"+gate+"' ]; do sleep 0.01; done\n"), 0700); err != nil {
		t.Fatal(err)
	}
	id := insertRun(t, db, repo, sha, "queued")
	if _, err := db.DB.Exec(`UPDATE workflow_runs SET workflow_path='status-triage.yml' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	d := New(testConfig(db, g, shipyard))
	defer d.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("script did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	conn, err := db.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waits := db.DB.Stats().WaitCount
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for db.DB.Stats().WaitCount == waits {
		if time.Now().After(deadline) {
			t.Fatal("completion did not wait for connection")
		}
		time.Sleep(10 * time.Millisecond)
	}
	done := make(chan struct{})
	go func() { d.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		conn.Close()
		<-done
		t.Fatal("close blocked on completion connection acquisition")
	}
}

func TestRecoveryBacklogDoesNotBlockNew(t *testing.T) {
	db, g, repo, sha := seedRepo(t)
	// A full recovery queue must not prevent New from returning.
	id := insertRun(t, db, repo, sha, "queued")
	_, err := db.DB.Exec(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<1030) INSERT INTO workflow_runs(repo_id,name,status,workflow_path,event,branch,head_sha,run_number,run_attempt,display_title,actor_login,inputs,created_at,updated_at) SELECT repo_id,name,'queued','unknown.yml',event,branch,head_sha,run_number,run_attempt,display_title,actor_login,inputs,created_at,updated_at FROM workflow_runs,n WHERE workflow_runs.id=?`, id)
	if err != nil {
		t.Fatal(err)
	}
	// The first worker waits on a script until after New has returned.
	gate := filepath.Join(t.TempDir(), "gate")
	shipyard := t.TempDir()
	script := filepath.Join(shipyard, "triage", "run-status-triage")
	if err := os.MkdirAll(filepath.Dir(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\nwhile [ ! -f '"+gate+"' ]; do sleep 0.05; done\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec(`UPDATE workflow_runs SET workflow_path='status-triage.yml' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(db, g, shipyard)
	cfg.Workers = 1
	cfg.Timeout = 5 * time.Second
	result := make(chan *Dispatcher, 1)
	go func() { result <- New(cfg) }()
	var d *Dispatcher
	select {
	case d = <-result:
	case <-time.After(3 * time.Second):
		_ = os.WriteFile(gate, []byte("go"), 0600)
		d = <-result
		d.Close()
		t.Fatal("New blocked on recovery queue")
	}
	dispatched := make(chan error, 1)
	go func() { dispatched <- d.WorkflowDispatch(context.Background(), repo, "ci.yml", sha, nil) }()
	select {
	case err := <-dispatched:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("dispatch blocked behind backlog")
	}
	if err := os.WriteFile(gate, []byte("go"), 0600); err != nil {
		t.Fatal(err)
	}
	d.Close()
}

func TestNestedDispatchBacklogAndWorkerLimit(t *testing.T) {
	db, g, repo, sha := seedRepo(t)
	shipyard := t.TempDir()
	dir := t.TempDir()
	script := filepath.Join(shipyard, "triage", "run-status-triage")
	if err := os.MkdirAll(filepath.Dir(script), 0700); err != nil {
		t.Fatal(err)
	}
	var d *Dispatcher
	handler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := d.WorkflowDispatch(r.Context(), repo, "ci.yml", sha, nil); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.WriteHeader(204)
	}))
	defer handler.Close()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("#!/bin/sh\ntouch '%s/start-'\"$RUN_ID\"\nwhile [ \"$(find '%s' -name 'start-*' | wc -l)\" -lt 2 ]; do sleep .05; done\nwhile [ ! -f '%s/allow' ]; do sleep .05; done\nDRYDOCK_TEST_NESTED='%s' '%s' -test.run='^TestNestedDispatchHelper$' >/dev/null || exit 1\ntouch '%s/done-'\"$RUN_ID\"\nwhile [ ! -f '%s/gate' ]; do sleep .05; done\n", dir, dir, dir, handler.URL, binary, dir, dir)
	if err := os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(db, g, shipyard)
	cfg.Workers = 2
	d = New(cfg)
	defer d.Close()
	for i := 0; i < 2; i++ {
		if err := d.WorkflowDispatch(context.Background(), repo, "status-triage.yml", sha, nil); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		files, _ := filepath.Glob(filepath.Join(dir, "start-*"))
		if len(files) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, err = db.DB.Exec(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<1100) INSERT INTO workflow_runs(repo_id,name,status,workflow_path,head_sha) SELECT ?,'backlog','queued','unknown.yml',? FROM n`, repo.ID, sha)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "allow"), []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		files, _ := filepath.Glob(filepath.Join(dir, "done-*"))
		if len(files) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "done-*"))
	if len(files) != 2 {
		t.Fatalf("nested dispatch blocked with workers active: %d", len(files))
	}
	var running, children int
	if err = db.DB.QueryRow(`SELECT count(*) FROM workflow_runs WHERE status='in_progress'`).Scan(&running); err != nil || running != 2 {
		t.Fatalf("running %d: %v", running, err)
	}
	if err = db.DB.QueryRow(`SELECT count(*) FROM workflow_runs WHERE workflow_path='ci.yml' AND status='queued'`).Scan(&children); err != nil || children != 2 {
		t.Fatalf("children %d: %v", children, err)
	}
	if err = os.WriteFile(filepath.Join(dir, "gate"), []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerLimitShutdownAndCredentialRedaction(t *testing.T) {
	db, g, repo, sha := seedRepo(t)
	shipyard := t.TempDir()
	dir := t.TempDir()
	script := filepath.Join(shipyard, "triage", "run-status-triage")
	if err := os.MkdirAll(filepath.Dir(script), 0700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$GH_TOKEN\"\ntouch '%s/started'\nsleep 30 &\nwait\n", dir)
	if err := os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(db, g, shipyard)
	cfg.Workers = 1
	d := New(cfg)
	if err := d.WorkflowDispatch(context.Background(), repo, "status-triage.yml", sha, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	done := make(chan struct{})
	go func() { d.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("shutdown left subprocess running")
	}
	var status, conclusion, path string
	if err := db.DB.QueryRow(`SELECT status,conclusion,log_path FROM workflow_runs`).Scan(&status, &conclusion, &path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || status != "completed" || conclusion != "failure" || strings.Contains(string(data), "secret") || !strings.Contains(string(data), "[REDACTED]") {
		t.Fatalf("state %s/%s log %s err %v", status, conclusion, data, err)
	}
}

func TestNestedDispatchHelper(t *testing.T) {
	endpoint := os.Getenv("DRYDOCK_TEST_NESTED")
	if endpoint == "" {
		return
	}
	resp, err := http.Post(endpoint, "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("dispatch: %s", resp.Status)
	}
}

func TestRecoveryFailsPartiallyClaimedRuns(t *testing.T) {
	db, g, repo, sha := seedRepo(t)
	jobInterrupted := insertRun(t, db, repo, sha, "queued")
	checkInterrupted := insertRun(t, db, repo, sha, "queued")
	if _, err := db.DB.Exec(`UPDATE workflow_jobs SET status='in_progress' WHERE workflow_run_id=?`, jobInterrupted); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec(`UPDATE check_runs SET status='in_progress' WHERE id=(SELECT check_run_id FROM workflow_runs WHERE id=?)`, checkInterrupted); err != nil {
		t.Fatal(err)
	}
	d := New(testConfig(db, g, t.TempDir()))
	defer d.Close()
	for _, id := range []int64{jobInterrupted, checkInterrupted} {
		status, conclusion, path := runState(t, db, id)
		if status != "completed" || conclusion != "failure" {
			t.Fatalf("run %d: %s/%s", id, status, conclusion)
		}
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), "Interrupted") {
			t.Fatalf("log: %s %v", data, err)
		}
	}
}

func TestRecoveryFailureBlocksClaimsAndRetries(t *testing.T) {
	db, g, repo, sha := seedRepo(t)
	interrupted := insertRun(t, db, repo, sha, "in_progress")
	queued := insertRun(t, db, repo, sha, "queued")
	logs := filepath.Join(db.DataDir, "logs")
	if err := os.WriteFile(logs, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	d := New(testConfig(db, g, t.TempDir()))
	defer d.Close()
	time.Sleep(1200 * time.Millisecond)
	if status, _, _ := runState(t, db, interrupted); status != "in_progress" {
		t.Fatalf("interrupted: %s", status)
	}
	if status, _, _ := runState(t, db, queued); status != "queued" {
		t.Fatalf("claimed despite failed recovery: %s", status)
	}
	if err := os.Remove(logs); err != nil {
		t.Fatal(err)
	}
	waitForRuns(t, db, []int64{queued})
	if status, conclusion, path := runState(t, db, interrupted); status != "completed" || conclusion != "failure" || path == "" {
		t.Fatalf("recovery: %s %s %s", status, conclusion, path)
	}
}

func TestRecoveryDatabaseFailureBlocksClaims(t *testing.T) {
	db, g, repo, sha := seedRepo(t)
	interrupted := insertRun(t, db, repo, sha, "in_progress")
	queued := insertRun(t, db, repo, sha, "queued")
	if _, err := db.DB.Exec(`CREATE TRIGGER fail_recovery BEFORE UPDATE ON workflow_runs BEGIN SELECT RAISE(ABORT,'recovery failure'); END`); err != nil {
		t.Fatal(err)
	}
	d := New(testConfig(db, g, t.TempDir()))
	defer d.Close()
	time.Sleep(200 * time.Millisecond)
	if status, _, _ := runState(t, db, interrupted); status != "in_progress" {
		t.Fatalf("interrupted: %s", status)
	}
	if status, _, _ := runState(t, db, queued); status != "queued" {
		t.Fatalf("queued: %s", status)
	}
	if _, err := db.DB.Exec(`DROP TRIGGER fail_recovery`); err != nil {
		t.Fatal(err)
	}
	waitForRuns(t, db, []int64{queued})
	if status, conclusion, _ := runState(t, db, interrupted); status != "completed" || conclusion != "failure" {
		t.Fatalf("recovered: %s/%s", status, conclusion)
	}
}
