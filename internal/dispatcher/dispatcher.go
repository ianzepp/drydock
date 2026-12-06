// Package dispatcher runs Shipyard workflow scripts in bounded local worker slots.
package dispatcher

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ianzepp/drydock/internal/gitstore"
	"github.com/ianzepp/drydock/internal/store"
)

// Job describes one executable step of a workflow.
type Job struct {
	Name       string
	Script     string // relative to the Shipyard orchestration scripts directory
	RepoScript string // relative to the checked-out repository
}

// Workflow is one dispatchable unit with a GitHub Actions-shaped workflow file.
type Workflow struct {
	Path string
	Name string
	Jobs []Job
}

// Config controls the dispatcher and its worker pool.
type Config struct {
	Store       *store.Store
	Git         *gitstore.Store
	DataDir     string
	ShipyardDir string
	APIURL      string
	APIToken    string
	Workers     int
	Timeout     time.Duration
}

// Request is an internal event to queue as a workflow run.
type Request struct {
	Workflow string
	Event    string
	Ref      string
	Branch   string
	HeadSHA  string
	Inputs   map[string]string
	Issue    int64
	Pull     int64
	Check    bool
}

// Dispatcher owns the run queue. Only Workers scripts execute at once.
type Dispatcher struct {
	cfg            Config
	wake           chan struct{}
	ctx            context.Context
	cancel         context.CancelFunc
	wg             sync.WaitGroup
	closeOnce      sync.Once
	startOnce      sync.Once
	receiveMu      sync.Mutex
	activeReceives map[int64]int
}

// ErrWorkflowNotFound reports a workflow name that DryDock does not map.
var ErrWorkflowNotFound = errors.New("workflow not found")

// ErrRefNotFound reports a requested ref that does not resolve to a commit.
var ErrRefNotFound = errors.New("ref not found")

var workflows = []Workflow{
	{Path: "agent.yml", Name: "Agent", Jobs: []Job{{Name: "agent", Script: "agent/run-agent"}}},
	{Path: "ci.yml", Name: "CI", Jobs: []Job{{Name: "check", RepoScript: ".github/shipyard/check-changed"}}},
	{Path: "pr-review.yml", Name: "PR review", Jobs: []Job{{Name: "pr-review", Script: "review/run-review"}}},
	{Path: "pr-audit.yml", Name: "PR Audit", Jobs: []Job{{Name: "pr-audit", Script: "audit/run-audit"}}},
	{Path: "pr-reconcile.yml", Name: "PR Reconcile", Jobs: []Job{{Name: "pr-reconcile", Script: "reconcile/run-pr-reconcile"}}},
	{Path: "needs-auditor.yml", Name: "Needs Auditor", Jobs: []Job{{Name: "auditor", Script: "auditor/run-needs-auditor"}}},
	{Path: "needs-ceo.yml", Name: "Needs CEO", Jobs: []Job{{Name: "ceo", Script: "ceo/run-needs-ceo"}}},
	{Path: "needs-compact.yml", Name: "Needs Compact", Jobs: []Job{{Name: "compact", Script: "compact/run-needs-compact"}}},
	{Path: "needs-cso.yml", Name: "Needs CSO", Jobs: []Job{{Name: "cso", Script: "cso/run-needs-cso"}}},
	{Path: "needs-cto.yml", Name: "Needs CTO", Jobs: []Job{{Name: "cto", Script: "cto/run-needs-cto"}}},
	{Path: "needs-judge.yml", Name: "Needs Judge", Jobs: []Job{{Name: "judge", Script: "judge/run-needs-judge"}}},
	{Path: "status-claimed.yml", Name: "Status Claimed", Jobs: []Job{{Name: "claimed", Script: "claimed/run-status-claimed"}}},
	{Path: "status-pick.yml", Name: "Status Pick", Jobs: []Job{{Name: "pick", Script: "pick/run-status-pick"}}},
	{Path: "status-plan.yml", Name: "Status Plan", Jobs: []Job{{Name: "plan", Script: "plan/run-status-plan"}}},
	{Path: "status-ready.yml", Name: "Status Ready", Jobs: []Job{{Name: "ready", Script: "ready/run-status-ready"}}},
	{Path: "status-reject.yml", Name: "Status Reject", Jobs: []Job{{Name: "reject", Script: "reject/run-status-reject"}}},
	{Path: "status-stuck.yml", Name: "Status Stuck", Jobs: []Job{{Name: "stuck", Script: "stuck/run-status-stuck"}}},
	{Path: "status-triage.yml", Name: "Status Triage", Jobs: []Job{{Name: "triage", Script: "triage/run-status-triage"}}},
}

var labelWorkflows = map[string]string{
	"status:triage":  "status-triage.yml",
	"status:plan":    "status-plan.yml",
	"status:ready":   "status-ready.yml",
	"status:claimed": "status-claimed.yml",
	"status:reject":  "status-reject.yml",
	"status:pick":    "status-pick.yml",
	"needs:judge":    "needs-judge.yml",
	"needs:cto":      "needs-cto.yml",
	"needs:ceo":      "needs-ceo.yml",
	"needs:cso":      "needs-cso.yml",
	"needs:auditor":  "needs-auditor.yml",
	"needs:compact":  "needs-compact.yml",
}

func normalizeWorkflow(name string) string {
	name = strings.TrimSpace(name)
	name = strings.TrimPrefix(name, ".github/workflows/")
	return name
}

// LookupWorkflow finds a workflow by file name or full workflow path.
func LookupWorkflow(name string) (Workflow, bool) {
	name = normalizeWorkflow(name)
	for _, w := range workflows {
		if w.Path == name {
			return w, true
		}
	}
	return Workflow{}, false
}

// Workflows returns every workflow DryDock can dispatch.
func Workflows() []Workflow {
	out := make([]Workflow, len(workflows))
	copy(out, workflows)
	return out
}

// WorkflowID returns a stable numeric id for a workflow path.
func WorkflowID(path string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(normalizeWorkflow(path)))
	return int64(h.Sum64() & 0x7fffffffffffffff)
}

// LookupLabel returns the workflow a shipyard label triggers.
func LookupLabel(label string) (Workflow, bool) {
	path, ok := labelWorkflows[label]
	if !ok {
		return Workflow{}, false
	}
	return LookupWorkflow(path)
}

// New reconciles interrupted runs and starts the configured worker pool.
func New(cfg Config) *Dispatcher {
	d := NewPaused(cfg)
	d.Start()
	return d
}

// NewPaused constructs a dispatcher without starting recovery or workers.
func NewPaused(cfg Config) *Dispatcher {
	if cfg.Workers < 1 {
		cfg.Workers = 4
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Minute
	}
	if cfg.ShipyardDir != "" {
		if abs, err := filepath.Abs(cfg.ShipyardDir); err == nil {
			cfg.ShipyardDir = abs
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &Dispatcher{cfg: cfg, wake: make(chan struct{}, 1), ctx: ctx, cancel: cancel, activeReceives: make(map[int64]int)}
	return d
}

// Start retries recovery before permitting any claims.
func (d *Dispatcher) Start() {
	d.startOnce.Do(d.start)
}

func (d *Dispatcher) start() {
	if !d.enabled() {
		return
	}
	err := d.recoverRuns()
	if err == nil {
		d.startWorkers()
		return
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		for err != nil {
			log.Printf("drydock: recovery failed: %v", err)
			select {
			case <-d.ctx.Done():
				return
			case <-time.After(time.Second):
			}
			err = d.recoverRuns()
		}
		d.startWorkers()
	}()
}

func (d *Dispatcher) startWorkers() {
	d.wg.Add(1)
	go d.eventLoop()
	for i := 0; i < d.cfg.Workers; i++ {
		d.wg.Add(1)
		go d.worker()
	}
}

// Interrupted executions may have had external effects and must not be replayed.
func (d *Dispatcher) recoverRuns() error {
	if !d.enabled() {
		return nil
	}
	rows, err := d.cfg.Store.DB.Query(`SELECT w.id FROM workflow_runs w WHERE w.status!='completed' AND (w.status='in_progress' OR EXISTS (SELECT 1 FROM workflow_jobs j WHERE j.workflow_run_id=w.id AND j.status='in_progress') OR EXISTS (SELECT 1 FROM check_runs c WHERE c.id=w.check_run_id AND c.status='in_progress'))`)
	if err != nil {
		return err
	}
	var interrupted []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		interrupted = append(interrupted, id)
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if len(interrupted) > 0 {
		if err := os.MkdirAll(filepath.Join(d.cfg.DataDir, "logs"), 0700); err != nil {
			return err
		}
	}
	for _, id := range interrupted {
		path := filepath.Join(d.cfg.DataDir, "logs", fmt.Sprintf("run-%d.log", id))
		f, e := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if e != nil {
			return e
		}
		_, e = f.WriteString("\nInterrupted by server shutdown\n")
		closeErr := f.Close()
		if e != nil {
			return e
		}
		if closeErr != nil {
			return closeErr
		}
	}
	tx, err := d.cfg.Store.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Repair records from older non-atomic completion updates.
	_, err = tx.Exec(`UPDATE workflow_jobs SET status='completed',conclusion=(SELECT conclusion FROM workflow_runs WHERE id=workflow_run_id),log_path=(SELECT log_path FROM workflow_runs WHERE id=workflow_run_id),completed_at=(SELECT completed_at FROM workflow_runs WHERE id=workflow_run_id),updated_at=? WHERE status!='completed' AND workflow_run_id IN (SELECT id FROM workflow_runs WHERE status='completed')`, now())
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE check_runs SET status='completed',conclusion=(SELECT conclusion FROM workflow_runs WHERE check_run_id=check_runs.id),completed_at=(SELECT completed_at FROM workflow_runs WHERE check_run_id=check_runs.id),updated_at=? WHERE status!='completed' AND id IN (SELECT check_run_id FROM workflow_runs WHERE status='completed' AND check_run_id>0)`, now())
	if err != nil {
		return err
	}
	t := now()
	for _, id := range interrupted {
		path := filepath.Join(d.cfg.DataDir, "logs", fmt.Sprintf("run-%d.log", id))
		_, err = tx.Exec(`UPDATE check_runs SET status='completed',conclusion='failure',completed_at=?,updated_at=?,output_summary='Interrupted by server shutdown' WHERE id=(SELECT check_run_id FROM workflow_runs WHERE id=?)`, t, t, id)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE workflow_jobs SET status='completed',conclusion='failure',log_path=?,completed_at=?,updated_at=? WHERE workflow_run_id=?`, path, t, t, id)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE workflow_runs SET status='completed',conclusion='failure',log_path=?,completed_at=?,updated_at=? WHERE id=?`, path, t, t, id)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *Dispatcher) Close() {
	if d == nil {
		return
	}
	d.closeOnce.Do(d.cancel)
	d.wg.Wait()
}

func (d *Dispatcher) notify() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// claim atomically changes the run and its linked job/check before execution.
func (d *Dispatcher) claim() (int64, error) {
	tx, err := d.cfg.Store.DB.BeginTx(d.ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var id, check int64
	err = tx.QueryRowContext(d.ctx, `SELECT id,check_run_id FROM workflow_runs WHERE status='queued' ORDER BY id LIMIT 1`).Scan(&id, &check)
	if err != nil {
		return 0, err
	}
	t := now()
	res, err := tx.ExecContext(d.ctx, `UPDATE workflow_runs SET status='in_progress',started_at=?,updated_at=? WHERE id=? AND status='queued'`, t, t, id)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return 0, err
	}
	_, err = tx.ExecContext(d.ctx, `UPDATE workflow_jobs SET status='in_progress',started_at=?,updated_at=? WHERE workflow_run_id=?`, t, t, id)
	if err != nil {
		return 0, err
	}
	if check != 0 {
		_, err = tx.ExecContext(d.ctx, `UPDATE check_runs SET status='in_progress',started_at=?,updated_at=? WHERE id=?`, t, t, check)
		if err != nil {
			return 0, err
		}
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}
func (d *Dispatcher) worker() {
	defer d.wg.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if d.ctx.Err() != nil {
			return
		}
		id, err := d.claim()
		if err == nil && id != 0 {
			d.execute(id)
			continue
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) && d.ctx.Err() != nil {
			return
		}
		select {
		case <-d.ctx.Done():
			return
		case <-d.wake:
		case <-ticker.C:
		}
	}
}

func (d *Dispatcher) enabled() bool {
	return d != nil && d.cfg.Store != nil && d.cfg.Git != nil && d.cfg.ShipyardDir != ""
}

// IssueLabeled queues a workflow for a newly applied issue label.
func (d *Dispatcher) IssueLabeled(ctx context.Context, repo store.Repo, number int64, label string) error {
	if !d.enabled() {
		return nil
	}
	w, ok := LookupLabel(label)
	if !ok {
		return nil
	}
	return d.enqueue(ctx, repo, Request{
		Workflow: w.Path, Event: "issues", Ref: repo.DefaultBranch,
		Issue: number, Inputs: map[string]string{"issue": strconv.FormatInt(number, 10), "trigger_label": label},
	})
}

// PullOpened queues the repository check and pull-request review workflows.
func (d *Dispatcher) PullOpened(ctx context.Context, repo store.Repo, number int64, headRef, headSHA string) error {
	return d.pullWorkflows(ctx, repo, number, headRef, headSHA, false)
}

// PullPushed queues checks and review for a new commit on a pull-request branch.
func (d *Dispatcher) PullPushed(ctx context.Context, repo store.Repo, number int64, headRef, headSHA string) error {
	return d.pullWorkflows(ctx, repo, number, headRef, headSHA, false)
}

func (d *Dispatcher) pullWorkflows(ctx context.Context, repo store.Repo, number int64, headRef, headSHA string, stuck bool) error {
	if !d.enabled() {
		return nil
	}
	base := Request{Event: "pull_request", Ref: headRef, Branch: headRef, HeadSHA: headSHA, Pull: number, Check: true, Inputs: map[string]string{"pr": strconv.FormatInt(number, 10)}}
	if stuck {
		base.Workflow = "status-stuck.yml"
		return d.enqueue(ctx, repo, base)
	}
	check := base
	check.Workflow = "ci.yml"
	if err := d.enqueue(ctx, repo, check); err != nil {
		return err
	}
	review := base
	review.Workflow = "pr-review.yml"
	return d.enqueue(ctx, repo, review)
}

// PullLabeled queues stuck-PR recovery when the label is applied.
func (d *Dispatcher) PullLabeled(ctx context.Context, repo store.Repo, number int64, label, headRef, headSHA string) error {
	if !d.enabled() || label != "status:stuck" {
		return nil
	}
	return d.pullWorkflows(ctx, repo, number, headRef, headSHA, true)
}

// BranchPushed queues the repository check for a branch pushed through git HTTP.
func (d *Dispatcher) BranchPushed(ctx context.Context, repo store.Repo, branch, sha string) error {
	if !d.enabled() {
		return nil
	}
	return d.enqueue(ctx, repo, Request{
		Workflow: "ci.yml", Event: "push", Ref: branch, Branch: branch, HeadSHA: sha, Check: true,
	})
}

// WorkflowDispatch queues an explicit workflow_dispatch request.
func (d *Dispatcher) WorkflowDispatch(ctx context.Context, repo store.Repo, workflow, ref string, inputs map[string]string) error {
	if !d.enabled() {
		return ErrWorkflowNotFound
	}
	if ref == "" {
		return ErrRefNotFound
	}
	return d.enqueue(ctx, repo, Request{Workflow: workflow, Event: "workflow_dispatch", Ref: ref, Inputs: inputs})
}

func validSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// resolve pins a request to a commit. A requested ref that does not resolve is
// rejected; only a request with no ref at all falls back to the default branch.
func (d *Dispatcher) resolve(ctx context.Context, repo store.Repo, req *Request) error {
	if req.HeadSHA == "" && req.Ref != "" {
		switch {
		case !validSHA(req.Ref) && !gitstore.ValidRef(req.Ref):
			return fmt.Errorf("%w: %s", ErrRefNotFound, req.Ref)
		default:
			// A missing or damaged repository is infrastructure failure, not an invalid ref.
			if _, err := os.Stat(d.cfg.Git.Path(repo.Owner.Login, repo.Name)); err != nil {
				return err
			}
			if _, err := d.cfg.Git.Run(ctx, repo.Owner.Login, repo.Name, "rev-parse", "--git-dir"); err != nil {
				return err
			}
			out, err := d.cfg.Git.Run(ctx, repo.Owner.Login, repo.Name, "rev-parse", "--verify", "--end-of-options", req.Ref+"^{commit}", "--")
			if ctx.Err() != nil {
				return ctx.Err()
			}
			sha := strings.TrimSpace(string(out))
			if err != nil || !validSHA(sha) {
				return fmt.Errorf("%w: %s", ErrRefNotFound, req.Ref)
			}
			req.HeadSHA = sha
		}
	}
	if req.Branch == "" {
		req.Branch = strings.TrimPrefix(req.Ref, "refs/heads/")
	}
	if req.HeadSHA == "" && req.Ref == "" && repo.DefaultBranch != "" {
		if out, err := d.cfg.Git.Run(ctx, repo.Owner.Login, repo.Name, "rev-parse", "--verify", "--end-of-options", "refs/heads/"+repo.DefaultBranch, "--"); err == nil {
			if sha := strings.TrimSpace(string(out)); validSHA(sha) {
				req.HeadSHA = sha
			}
		}
	}
	return nil
}

func (d *Dispatcher) enqueue(ctx context.Context, repo store.Repo, req Request) error {
	if _, ok := LookupWorkflow(req.Workflow); !ok {
		return ErrWorkflowNotFound
	}
	if err := d.resolve(ctx, repo, &req); err != nil {
		return err
	}
	tx, err := d.cfg.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = d.insertRun(ctx, tx, repo, req, 0); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	d.notify()
	return nil
}

func (d *Dispatcher) insertRun(ctx context.Context, tx *sql.Tx, repo store.Repo, req Request, eventID int64) error {
	w, ok := LookupWorkflow(req.Workflow)
	if !ok {
		return ErrWorkflowNotFound
	}
	if req.Inputs == nil {
		req.Inputs = map[string]string{}
	}
	inputs, _ := json.Marshal(req.Inputs)
	t := now()
	root := strings.TrimRight(d.cfg.APIURL, "/") + "/repos/" + repo.Owner.Login + "/" + repo.Name
	runURL := root + "/actions/runs/"
	htmlRoot := strings.TrimRight(d.cfg.APIURL, "/") + "/" + repo.Owner.Login + "/" + repo.Name + "/actions/runs/"
	var err error
	var runNumber int64
	if err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(run_number),0)+1 FROM workflow_runs WHERE repo_id=?`, repo.ID).Scan(&runNumber); err != nil {
		return err
	}
	title := w.Name
	display := w.Name
	if req.Issue > 0 {
		display = fmt.Sprintf("%s #%d", w.Name, req.Issue)
	} else if req.Pull > 0 {
		display = fmt.Sprintf("%s #%d", w.Name, req.Pull)
	}
	var runID int64
	err = tx.QueryRowContext(ctx, `INSERT INTO workflow_runs(repo_id,name,status,workflow_path,event,branch,head_sha,run_number,run_attempt,display_title,actor_login,inputs,created_at,updated_at,event_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,NULLIF(?,0)) RETURNING id`,
		repo.ID, title, "queued", w.Path, req.Event, req.Branch, req.HeadSHA, runNumber, 1, display, repo.Owner.Login, string(inputs), t, t, eventID).Scan(&runID)
	if err != nil {
		return err
	}
	checkRunID := int64(0)
	jobID := int64(0)
	for _, job := range w.Jobs {
		if err = tx.QueryRowContext(ctx, `INSERT INTO workflow_jobs(workflow_run_id,name,status,head_sha,created_at,updated_at) VALUES(?,?,?,?,?,?) RETURNING id`, runID, job.Name, "queued", req.HeadSHA, t, t).Scan(&jobID); err != nil {
			return err
		}
		if req.Check && validSHA(req.HeadSHA) {
			err = tx.QueryRowContext(ctx, `INSERT INTO check_runs(repo_id,name,status,head_sha,external_id,details_url,user_login,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?) RETURNING id`,
				repo.ID, job.Name, "queued", req.HeadSHA, "drydock-run-"+strconv.FormatInt(runID, 10), runURL+strconv.FormatInt(runID, 10), repo.Owner.Login, t, t).Scan(&checkRunID)
			if err != nil {
				return err
			}
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE workflow_runs SET check_run_id=?,url=?,html_url=? WHERE id=?`, checkRunID, runURL+strconv.FormatInt(runID, 10), htmlRoot+strconv.FormatInt(runID, 10), runID)
	return err
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

func (d *Dispatcher) orgTools() string {
	base := d.cfg.ShipyardDir
	for _, candidate := range []string{filepath.Join(base, "orchestration", "scripts"), filepath.Join(base, "scripts"), base} {
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return candidate
		}
	}
	return filepath.Join(base, "orchestration", "scripts")
}

func (d *Dispatcher) scriptPath(script string) string {
	base := d.cfg.ShipyardDir
	for _, candidate := range []string{
		filepath.Join(base, "orchestration", "scripts", script),
		filepath.Join(base, "scripts", script),
		filepath.Join(base, script),
	} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return filepath.Join(base, "orchestration", "scripts", script)
}

type runRow struct {
	ID         int64
	RepoID     int64
	Owner      string
	Name       string
	Workflow   string
	Event      string
	Branch     string
	HeadSHA    string
	Inputs     string
	RunURL     string
	CheckRunID int64
}

func (d *Dispatcher) loadRun(ctx context.Context, id int64) (runRow, error) {
	var r runRow
	err := d.cfg.Store.DB.QueryRowContext(ctx, `SELECT w.id,w.repo_id,r.owner,r.name,w.workflow_path,w.event,w.branch,w.head_sha,w.inputs,w.url,w.check_run_id FROM workflow_runs w JOIN repos r ON r.id=w.repo_id WHERE w.id=?`, id).Scan(&r.ID, &r.RepoID, &r.Owner, &r.Name, &r.Workflow, &r.Event, &r.Branch, &r.HeadSHA, &r.Inputs, &r.RunURL, &r.CheckRunID)
	return r, err
}

func (d *Dispatcher) execute(id int64) {
	ctx := context.Background()
	run, err := d.loadRun(ctx, id)
	if err != nil {
		return
	}
	var jobID int64
	_ = d.cfg.Store.DB.QueryRowContext(ctx, `SELECT id FROM workflow_jobs WHERE workflow_run_id=? ORDER BY id LIMIT 1`, id).Scan(&jobID)
	w, ok := LookupWorkflow(run.Workflow)
	if !ok || len(w.Jobs) == 0 {
		d.complete(ctx, id, jobID, run.CheckRunID, "failure", "", "unknown workflow")
		return
	}
	job := w.Jobs[0]
	logPath := filepath.Join(d.cfg.DataDir, "logs", fmt.Sprintf("run-%d.log", id))
	if err := os.MkdirAll(filepath.Dir(logPath), 0700); err != nil {
		d.complete(ctx, id, jobID, run.CheckRunID, "failure", "", err.Error())
		return
	}
	logFile, err := os.Create(logPath)
	if err != nil {
		d.complete(ctx, id, jobID, run.CheckRunID, "failure", "", err.Error())
		return
	}
	defer logFile.Close()
	started := now()
	fmt.Fprintf(logFile, "DryDock workflow run %d: %s (%s)\n", id, w.Name, run.Workflow)

	timeoutCtx, cancel := context.WithTimeout(d.ctx, d.cfg.Timeout)
	defer cancel()
	workdir, prepareErr := d.prepare(timeoutCtx, run, logFile)
	conclusion, failure := "success", ""
	if prepareErr != nil {
		conclusion, failure = "failure", prepareErr.Error()
	} else {
		defer os.RemoveAll(workdir)
		cmdPath := job.RepoScript
		if cmdPath != "" {
			cmdPath = filepath.Join(workdir, filepath.FromSlash(job.RepoScript))
		} else {
			cmdPath = d.scriptPath(job.Script)
		}
		if info, statErr := os.Stat(cmdPath); statErr != nil || info.IsDir() {
			conclusion = "failure"
			if statErr != nil {
				failure = fmt.Sprintf("%s: %v", cmdPath, statErr)
			} else {
				failure = cmdPath + ": is a directory"
			}
		} else {
			cmd := exec.CommandContext(timeoutCtx, cmdPath)
			cancelGroup(cmd)
			cmd.Dir = workdir
			cmd.Env = d.environment(run, workdir)
			output := &redactor{dst: logFile, secret: []byte(d.cfg.APIToken)}
			cmd.Stdout = output
			cmd.Stderr = output
			fmt.Fprintf(logFile, "$ %s\n", cmdPath)
			err := cmd.Run()
			flushErr := output.flush()
			if err == nil {
				err = flushErr
			}
			if err != nil {
				conclusion = "failure"
				failure = err.Error()
				if timeoutCtx.Err() == context.DeadlineExceeded {
					failure = "timed out after " + d.cfg.Timeout.String()
				}
			}
		}
	}
	if failure != "" {
		fmt.Fprintf(logFile, "\n%s\n", failure)
	}
	completed := now()
	d.complete(ctx, id, jobID, run.CheckRunID, conclusion, logPath, failure, started, completed)
}

func cancelGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
}

func (d *Dispatcher) prepare(ctx context.Context, run runRow, log *os.File) (string, error) {
	if err := os.MkdirAll(filepath.Join(d.cfg.DataDir, "work"), 0700); err != nil {
		return "", err
	}
	workdir, err := os.MkdirTemp(filepath.Join(d.cfg.DataDir, "work"), "run-*")
	if err != nil {
		return "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			os.RemoveAll(workdir)
		}
	}()
	bare := d.cfg.Git.Path(run.Owner, run.Name)
	clone := exec.CommandContext(ctx, "git", "clone", "--quiet", "--no-hardlinks", "--", bare, workdir)
	cancelGroup(clone)
	clone.Stdout, clone.Stderr = log, log
	if err := clone.Run(); err != nil {
		return "", fmt.Errorf("clone: %w", err)
	}
	if !validSHA(run.HeadSHA) {
		return "", errors.New("workflow has no pinned commit")
	}
	if validSHA(run.HeadSHA) {
		checkout := exec.CommandContext(ctx, "git", "-C", workdir, "checkout", "--quiet", "--detach", run.HeadSHA, "--")
		cancelGroup(checkout)
		checkout.Stdout, checkout.Stderr = log, log
		if err := checkout.Run(); err != nil {
			return "", fmt.Errorf("checkout: %w", err)
		}
	}
	cleanup = false
	return workdir, nil
}

func (d *Dispatcher) environment(run runRow, workdir string) []string {
	env := os.Environ()
	values := map[string]string{
		"SHIPYARD_API_URL":   d.cfg.APIURL,
		"SHIPYARD_API_TOKEN": d.cfg.APIToken,
		"GH_TOKEN":           d.cfg.APIToken,
		"GH_READ_TOKEN":      d.cfg.APIToken,
		"REPO":               run.Owner + "/" + run.Name,
		"GITHUB_REPOSITORY":  run.Owner + "/" + run.Name,
		"RUN_ID":             strconv.FormatInt(run.ID, 10),
		"GITHUB_RUN_ID":      strconv.FormatInt(run.ID, 10),
		"RUN_URL":            run.RunURL,
		"ORG_TOOLS":          d.orgTools(),
		"REPO_DIR":           workdir,
		"EVENT_NAME":         run.Event,
		"GITHUB_EVENT_NAME":  run.Event,
		"ACTOR":              run.Owner,
		"GITHUB_ACTOR":       run.Owner,
		"GITHUB_REF_NAME":    run.Branch,
		"GITHUB_SHA":         run.HeadSHA,
		"GITHUB_WORKSPACE":   workdir,
	}
	if run.HeadSHA != "" {
		values["HEAD_SHA"] = run.HeadSHA
		values["PR_HEAD_SHA"] = run.HeadSHA
	}
	if run.Branch != "" {
		values["BRANCH"] = run.Branch
	}
	var inputs map[string]string
	if json.Unmarshal([]byte(run.Inputs), &inputs) == nil {
		for key, value := range inputs {
			upper := strings.ToUpper(strings.ReplaceAll(key, "-", "_"))
			values["INPUT_"+upper] = value
			switch key {
			case "issue":
				values["ISSUE"] = value
			case "pr":
				values["PR"] = value
			case "agent":
				values["AGENT"] = value
			case "round":
				values["ROUND"] = value
			case "feedback":
				values["FEEDBACK"] = value
			case "branch":
				values["BRANCH_IN"] = value
			case "mode":
				values["MODE"] = value
			case "max_prs":
				values["MAX_PRS"] = value
			case "trigger_label":
				values["TRIGGER_LABEL"] = value
			}
		}
	}
	for key, value := range values {
		if value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func (d *Dispatcher) complete(ctx context.Context, runID, jobID, checkRunID int64, conclusion, logPath, failure string, overrides ...string) {
	// Give a process interrupted by shutdown a bounded chance to record its
	// result. Attempts already in flight are canceled immediately by Close.
	var cancel context.CancelFunc
	if d.ctx.Err() != nil {
		ctx, cancel = context.WithTimeout(ctx, time.Second)
		defer cancel()
	} else {
		ctx, cancel = context.WithCancel(ctx)
		stop := context.AfterFunc(d.ctx, cancel)
		defer func() { stop(); cancel() }()
	}
	t := now()
	started, completed := "", t
	if len(overrides) > 0 {
		started = overrides[0]
	}
	if len(overrides) > 1 {
		completed = overrides[1]
	}
	for {
		err := d.completeOnce(ctx, runID, jobID, checkRunID, conclusion, logPath, failure, started, completed, t)
		if err == nil {
			return
		}
		log.Printf("drydock: completion for run %d failed: %v", runID, err)
		timer := time.NewTimer(time.Second)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

func (d *Dispatcher) completeOnce(ctx context.Context, runID, jobID, checkRunID int64, conclusion, logPath, failure, started, completed, t string) error {
	conn, err := d.cfg.Store.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `UPDATE workflow_runs SET status='completed',conclusion=?,log_path=?,completed_at=?,updated_at=?,started_at=COALESCE(NULLIF(?,''),started_at) WHERE id=?`, conclusion, logPath, completed, t, started, runID)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE workflow_jobs SET status='completed',conclusion=?,log_path=?,completed_at=?,updated_at=?,started_at=COALESCE(NULLIF(?,''),started_at) WHERE id=?`, conclusion, logPath, completed, t, started, jobID)
	if err != nil {
		return err
	}
	if checkRunID > 0 {
		summary := ""
		if failure != "" {
			summary = failure
			if len(summary) > 1000 {
				summary = summary[:1000]
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE check_runs SET status='completed',conclusion=?,completed_at=?,updated_at=?,started_at=COALESCE(NULLIF(?,''),started_at),output_summary=? WHERE id=?`, conclusion, completed, t, started, summary, checkRunID)
	}
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		// A failed SQLite COMMIT can leave the transaction open. database/sql
		// considers the Tx finished, so roll back on its pinned connection.
		// Allow cleanup after cancellation, but do not hold shutdown indefinitely.
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, rollbackErr := conn.ExecContext(cleanupCtx, `ROLLBACK`); rollbackErr != nil {
			return fmt.Errorf("commit: %w (rollback: %v)", err, rollbackErr)
		}
		return err
	}
	return nil
}

// LogPathFor returns the persisted log path for a job, validating it stays under the data directory.
func (d *Dispatcher) LogPathFor(raw string) (string, bool) {
	if d == nil || raw == "" {
		return "", false
	}
	root, err := filepath.Abs(filepath.Join(d.cfg.DataDir, "logs"))
	if err != nil {
		return "", false
	}
	path, err := filepath.Abs(raw)
	if err != nil || !strings.HasPrefix(path, root+string(os.PathSeparator)) {
		return "", false
	}
	return path, true
}
