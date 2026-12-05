package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ianzepp/drydock/internal/dispatcher"
	"github.com/ianzepp/drydock/internal/gitstore"
	"github.com/ianzepp/drydock/internal/store"
)

type actionWorkflow struct {
	ID        int64  `json:"id"`
	NodeID    string `json:"node_id"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	State     string `json:"state"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	URL       string `json:"url"`
	HTMLURL   string `json:"html_url"`
	BadgeURL  string `json:"badge_url"`
}

type actionRun struct {
	ID             int64   `json:"id"`
	NodeID         string  `json:"node_id"`
	Name           string  `json:"name"`
	HeadBranch     string  `json:"head_branch"`
	HeadSHA        string  `json:"head_sha"`
	Path           string  `json:"path"`
	DisplayTitle   string  `json:"display_title"`
	RunNumber      int64   `json:"run_number"`
	Event          string  `json:"event"`
	Status         string  `json:"status"`
	Conclusion     *string `json:"conclusion"`
	WorkflowID     int64   `json:"workflow_id"`
	URL            string  `json:"url"`
	HTMLURL        string  `json:"html_url"`
	JobsURL        string  `json:"jobs_url"`
	LogsURL        string  `json:"logs_url"`
	WorkflowURL    string  `json:"workflow_url"`
	CreatedAt      string  `json:"created_at"`
	UpdatedAt      string  `json:"updated_at"`
	RunStartedAt   *string `json:"run_started_at"`
	RunAttempt     int64   `json:"run_attempt"`
	Actor          user    `json:"actor"`
	TriggeringUser user    `json:"triggering_actor"`
	PullRequests   []any   `json:"pull_requests"`
	HeadCommit     struct {
		ID string `json:"id"`
	} `json:"head_commit"`
	Repository struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
	} `json:"repository"`
}

type actionJob struct {
	ID           int64   `json:"id"`
	RunID        int64   `json:"run_id"`
	RunURL       string  `json:"run_url"`
	NodeID       string  `json:"node_id"`
	HeadSHA      string  `json:"head_sha"`
	URL          string  `json:"url"`
	HTMLURL      string  `json:"html_url"`
	Status       string  `json:"status"`
	Conclusion   *string `json:"conclusion"`
	StartedAt    *string `json:"started_at"`
	CompletedAt  *string `json:"completed_at"`
	Name         string  `json:"name"`
	Steps        []any   `json:"steps"`
	CheckRunURL  string  `json:"check_run_url"`
	RunnerName   *string `json:"runner_name"`
	WorkflowName string  `json:"workflow_name"`
	LogsURL      string  `json:"logs_url"`
}

func normalizeActionWorkflow(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, ".github/workflows/")
	if raw == "" || strings.ContainsAny(raw, "/\\") || strings.Contains(raw, "..") {
		return "", false
	}
	return raw, true
}

func lookupActionWorkflow(raw string) (dispatcher.Workflow, bool) {
	key, ok := normalizeActionWorkflow(raw)
	if !ok {
		return dispatcher.Workflow{}, false
	}
	if id, err := strconv.ParseInt(key, 10, 64); err == nil {
		for _, candidate := range dispatcher.Workflows() {
			if dispatcher.WorkflowID(candidate.Path) == id {
				return candidate, true
			}
		}
		return dispatcher.Workflow{}, false
	}
	return dispatcher.LookupWorkflow(key)
}

func (s *Server) actionRoutes(w http.ResponseWriter, r *http.Request, owner, name string, p []string) {
	repo, err := s.store.Repo(r.Context(), owner, name)
	if err != nil {
		handleError(w, err)
		return
	}
	owner, name = repo.Owner.Login, repo.Name
	switch {
	case len(p) == 3 && p[1] == "workflows" && r.Method == http.MethodGet:
		s.actionWorkflowItem(w, r, repo, p[2])
	case len(p) == 4 && p[1] == "workflows" && p[3] == "dispatches" && r.Method == http.MethodPost:
		s.actionDispatch(w, r, repo, p[2])
	case len(p) == 4 && p[1] == "workflows" && p[3] == "runs" && r.Method == http.MethodGet:
		spec, ok := lookupActionWorkflow(p[2])
		if !ok {
			message(w, 404, "Not Found")
			return
		}
		s.actionRunList(w, r, repo, spec.Path)
	case len(p) == 2 && p[1] == "runs" && r.Method == http.MethodGet:
		s.actionRunList(w, r, repo, "")
	case len(p) == 3 && p[1] == "runs" && r.Method == http.MethodGet:
		s.actionRunItem(w, r, repo, p[2])
	case len(p) == 4 && p[1] == "runs" && p[3] == "jobs" && r.Method == http.MethodGet:
		s.actionJobs(w, r, repo, p[2])
	case len(p) == 4 && p[1] == "jobs" && p[3] == "logs" && r.Method == http.MethodGet:
		s.actionJobLogs(w, r, repo, p[2])
	default:
		message(w, 404, "Not Found")
	}
}

func (s *Server) actionWorkflowItem(w http.ResponseWriter, r *http.Request, repo store.Repo, raw string) {
	spec, found := lookupActionWorkflow(raw)
	if !found {
		message(w, 404, "Not Found")
		return
	}
	root := apiRoot(r, repo.Owner.Login, repo.Name)
	_, origin := apiOrigins(r)
	path := ".github/workflows/" + spec.Path
	t := now()
	v := actionWorkflow{
		ID: dispatcher.WorkflowID(spec.Path), NodeID: "workflow_" + strconv.FormatInt(dispatcher.WorkflowID(spec.Path), 10),
		Name: spec.Name, Path: path, State: "active", CreatedAt: t, UpdatedAt: t,
		URL:     root + "/actions/workflows/" + spec.Path,
		HTMLURL: origin + "/" + url.PathEscape(repo.Owner.Login) + "/" + url.PathEscape(repo.Name) + "/actions/workflows/" + spec.Path,
	}
	v.BadgeURL = v.HTMLURL + "/badge.svg"
	reply(w, 200, v)
}

func (s *Server) actionDispatch(w http.ResponseWriter, r *http.Request, repo store.Repo, raw string) {
	spec, ok := lookupActionWorkflow(raw)
	if !ok {
		message(w, 404, "Not Found")
		return
	}
	var in struct {
		Ref    string         `json:"ref"`
		Inputs map[string]any `json:"inputs"`
	}
	if !decode(w, r, &in) {
		return
	}
	ref := in.Ref
	if ref == "" {
		ref = repo.DefaultBranch
	}
	if !gitstore.ValidRef(ref) {
		message(w, 422, "Validation Failed")
		return
	}
	inputs := map[string]string{}
	for key, value := range in.Inputs {
		switch v := value.(type) {
		case string:
			inputs[key] = v
		case bool:
			inputs[key] = strconv.FormatBool(v)
		case float64:
			inputs[key] = strconv.FormatFloat(v, 'f', -1, 64)
		case nil:
		default:
			message(w, 422, "Validation Failed")
			return
		}
	}
	if s.dispatcher == nil {
		message(w, 503, "Workflow dispatcher is unavailable")
		return
	}
	if err := s.dispatcher.WorkflowDispatch(r.Context(), repo, spec.Path, ref, inputs); err != nil {
		switch {
		case errors.Is(err, dispatcher.ErrWorkflowNotFound):
			message(w, 404, "Not Found")
		case errors.Is(err, dispatcher.ErrRefNotFound):
			message(w, 422, "No ref found for: "+ref)
		default:
			handleError(w, err)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) actionRunList(w http.ResponseWriter, r *http.Request, repo store.Repo, workflow string) {
	q := `SELECT id FROM workflow_runs WHERE repo_id=?`
	args := []any{repo.ID}
	if workflow != "" {
		q += ` AND workflow_path=?`
		args = append(args, workflow)
	}
	if status := r.URL.Query().Get("status"); status != "" {
		switch status {
		case "queued", "in_progress", "completed":
			q += ` AND status=?`
		case "success", "failure", "cancelled", "skipped", "neutral":
			q += ` AND conclusion=?`
		default:
			q += ` AND status=?`
		}
		args = append(args, status)
	}
	if branch := r.URL.Query().Get("branch"); branch != "" {
		q += ` AND branch=?`
		args = append(args, branch)
	}
	if event := r.URL.Query().Get("event"); event != "" {
		q += ` AND event=?`
		args = append(args, event)
	}
	q += ` ORDER BY id DESC`
	list, err := ids(s.store.DB, q, args...)
	if err != nil {
		handleError(w, err)
		return
	}
	out := []actionRun{}
	for _, id := range paginate(w, r, list) {
		v, err := s.actionRun(r, repo, id)
		if err != nil {
			handleError(w, err)
			return
		}
		out = append(out, v)
	}
	reply(w, 200, map[string]any{"total_count": len(list), "workflow_runs": out})
}

func (s *Server) actionRunItem(w http.ResponseWriter, r *http.Request, repo store.Repo, raw string) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 1 {
		message(w, 404, "Not Found")
		return
	}
	v, err := s.actionRun(r, repo, id)
	if err != nil {
		handleError(w, err)
		return
	}
	reply(w, 200, v)
}

func (s *Server) actionRun(r *http.Request, repo store.Repo, id int64) (actionRun, error) {
	var v actionRun
	var workflow, conclusion, created, updated, runURL, htmlURL, display, actor string
	var started, completed *string
	err := s.store.DB.QueryRow(`SELECT id,name,COALESCE(workflow_path,''),event,COALESCE(branch,''),COALESCE(head_sha,''),COALESCE(display_title,''),status,COALESCE(conclusion,''),COALESCE(run_number,0),COALESCE(run_attempt,1),COALESCE(url,''),COALESCE(html_url,''),COALESCE(actor_login,''),COALESCE(created_at,''),COALESCE(updated_at,''),started_at,completed_at FROM workflow_runs WHERE id=? AND repo_id=?`, id, repo.ID).Scan(&v.ID, &v.Name, &workflow, &v.Event, &v.HeadBranch, &v.HeadSHA, &display, &v.Status, &conclusion, &v.RunNumber, &v.RunAttempt, &runURL, &htmlURL, &actor, &created, &updated, &started, &completed)
	if err != nil {
		return v, err
	}
	if conclusion != "" {
		v.Conclusion = &conclusion
	}
	if display == "" {
		display = v.Name
	}
	v.DisplayTitle = display
	v.Path = ".github/workflows/" + workflow
	v.WorkflowID = dispatcher.WorkflowID(workflow)
	root := apiRoot(r, repo.Owner.Login, repo.Name)
	if runURL == "" {
		runURL = root + "/actions/runs/" + strconv.FormatInt(id, 10)
	}
	if htmlURL == "" {
		_, origin := apiOrigins(r)
		htmlURL = origin + "/" + url.PathEscape(repo.Owner.Login) + "/" + url.PathEscape(repo.Name) + "/actions/runs/" + strconv.FormatInt(id, 10)
	}
	v.NodeID = "workflow_run_" + strconv.FormatInt(id, 10)
	v.URL = runURL
	v.HTMLURL = htmlURL
	v.JobsURL = root + "/actions/runs/" + strconv.FormatInt(id, 10) + "/jobs"
	v.LogsURL = root + "/actions/runs/" + strconv.FormatInt(id, 10) + "/logs"
	v.WorkflowURL = root + "/actions/workflows/" + workflow
	v.CreatedAt = created
	v.UpdatedAt = updated
	v.RunStartedAt = started
	if started == nil {
		v.RunStartedAt = completed
	}
	v.Actor.Login = actor
	v.TriggeringUser.Login = actor
	v.PullRequests = []any{}
	v.HeadCommit.ID = v.HeadSHA
	v.Repository.ID = repo.ID
	v.Repository.FullName = repo.FullName
	return v, nil
}

func (s *Server) actionJobs(w http.ResponseWriter, r *http.Request, repo store.Repo, raw string) {
	runID, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || runID < 1 {
		message(w, 404, "Not Found")
		return
	}
	var exists int
	if err = s.store.DB.QueryRow(`SELECT count(*) FROM workflow_runs WHERE id=? AND repo_id=?`, runID, repo.ID).Scan(&exists); err != nil {
		handleError(w, err)
		return
	}
	if exists == 0 {
		message(w, 404, "Not Found")
		return
	}
	list, err := ids(s.store.DB, `SELECT id FROM workflow_jobs WHERE workflow_run_id=? ORDER BY id`, runID)
	if err != nil {
		handleError(w, err)
		return
	}
	out := []actionJob{}
	for _, id := range paginate(w, r, list) {
		v, err := s.actionJob(r, repo, id, runID)
		if err != nil {
			handleError(w, err)
			return
		}
		out = append(out, v)
	}
	reply(w, 200, map[string]any{"total_count": len(list), "jobs": out})
}

func (s *Server) actionJob(r *http.Request, repo store.Repo, id, runID int64) (actionJob, error) {
	var v actionJob
	var conclusion, created, updated, htmlURL, runURL, workflowName string
	var started, completed *string
	err := s.store.DB.QueryRow(`SELECT j.id,j.workflow_run_id,j.name,j.status,COALESCE(j.conclusion,''),COALESCE(j.head_sha,''),COALESCE(j.html_url,''),COALESCE(j.created_at,''),COALESCE(j.updated_at,''),j.started_at,j.completed_at,COALESCE(w.html_url,''),COALESCE(w.name,'') FROM workflow_jobs j JOIN workflow_runs w ON w.id=j.workflow_run_id WHERE j.id=? AND j.workflow_run_id=? AND w.repo_id=?`, id, runID, repo.ID).Scan(&v.ID, &v.RunID, &v.Name, &v.Status, &conclusion, &v.HeadSHA, &htmlURL, &created, &updated, &started, &completed, &runURL, &workflowName)
	if err != nil {
		return v, err
	}
	if conclusion != "" {
		v.Conclusion = &conclusion
	}
	v.StartedAt = started
	v.CompletedAt = completed
	v.NodeID = "workflow_job_" + strconv.FormatInt(id, 10)
	root := apiRoot(r, repo.Owner.Login, repo.Name)
	v.URL = root + "/actions/jobs/" + strconv.FormatInt(id, 10)
	v.HTMLURL = htmlURL
	if v.HTMLURL == "" {
		v.HTMLURL = runURL
	}
	v.RunURL = runURL
	if v.RunURL == "" {
		v.RunURL = root + "/actions/runs/" + strconv.FormatInt(runID, 10)
	}
	v.LogsURL = v.URL + "/logs"
	v.CheckRunURL = root + "/check-runs/" + strconv.FormatInt(id, 10)
	v.WorkflowName = workflowName
	v.Steps = []any{}
	return v, nil
}

func (s *Server) actionJobLogs(w http.ResponseWriter, r *http.Request, repo store.Repo, raw string) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 1 {
		message(w, 404, "Not Found")
		return
	}
	var logPath string
	err = s.store.DB.QueryRow(`SELECT COALESCE(j.log_path,'') FROM workflow_jobs j JOIN workflow_runs w ON w.id=j.workflow_run_id WHERE j.id=? AND w.repo_id=?`, id, repo.ID).Scan(&logPath)
	if err != nil {
		if err == sql.ErrNoRows {
			message(w, 404, "Not Found")
		} else {
			handleError(w, err)
		}
		return
	}
	path, ok := s.persistedLogPath(logPath)
	if !ok {
		message(w, 404, "Not Found")
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		message(w, 404, "Not Found")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) persistedLogPath(raw string) (string, bool) {
	if s.dispatcher != nil {
		return s.dispatcher.LogPathFor(raw)
	}
	if raw == "" {
		return "", false
	}
	root, err := filepathAbs(filepath.Join(s.store.DataDir, "logs"))
	if err != nil {
		return "", false
	}
	path, err := filepathAbs(raw)
	if err != nil || !strings.HasPrefix(path, root+string(os.PathSeparator)) {
		return "", false
	}
	return path, true
}

func filepathAbs(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("empty path")
	}
	return filepath.Abs(path)
}

func (s *Server) repoByID(ctx context.Context, id int64) (store.Repo, error) {
	var r store.Repo
	err := s.store.DB.QueryRowContext(ctx, `SELECT id,owner,name,private,default_branch,delete_branch_on_merge FROM repos WHERE id=?`, id).Scan(&r.ID, &r.Owner.Login, &r.Name, &r.Private, &r.DefaultBranch, &r.DeleteBranchOnMerge)
	r.FullName = r.Owner.Login + "/" + r.Name
	return r, err
}

// dispatchIssueLabels queues workflows for freshly applied issue labels.
// The mutation has already committed, so a failure is reported instead of
// dropped, and the event survives a canceled request.
func (s *Server) dispatchIssueLabels(ctx context.Context, repoID, issueID int64, labels []string) error {
	if s.dispatcher == nil || len(labels) == 0 {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	var number int64
	if err := s.store.DB.QueryRowContext(ctx, `SELECT number FROM issues WHERE id=?`, issueID).Scan(&number); err != nil {
		return err
	}
	repo, err := s.repoByID(ctx, repoID)
	if err != nil {
		return err
	}
	var errs []error
	for _, label := range labels {
		if err := s.dispatcher.IssueLabeled(ctx, repo, number, label); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// dispatchPullLabels queues workflows for freshly applied pull-request labels.
func (s *Server) dispatchPullLabels(ctx context.Context, repoID, pullID int64, labels []string) error {
	if s.dispatcher == nil || len(labels) == 0 {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	var number int64
	var ref, sha string
	err := s.store.DB.QueryRowContext(ctx, `SELECT p.number,COALESCE(d.head_ref,''),COALESCE(d.head_sha,'') FROM pull_requests p LEFT JOIN pull_request_details d ON d.pull_request_id=p.id WHERE p.id=?`, pullID).Scan(&number, &ref, &sha)
	if err != nil {
		return err
	}
	repo, err := s.repoByID(ctx, repoID)
	if err != nil {
		return err
	}
	if live, err := s.refSHA(ctx, repo.Owner.Login, repo.Name, ref); err == nil {
		sha = live
	}
	var errs []error
	for _, label := range labels {
		if err := s.dispatcher.PullLabeled(ctx, repo, number, label, ref, sha); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Server) dispatchPullOpened(ctx context.Context, repo store.Repo, number int64, headRef, headSHA string) error {
	if s.dispatcher == nil {
		return nil
	}
	return s.dispatcher.PullOpened(context.WithoutCancel(ctx), repo, number, headRef, headSHA)
}

// retryEnqueue retries a queue attempt for events whose HTTP response was
// already committed and can therefore no longer report a failure.
func retryEnqueue(fn func() error) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 50 * time.Millisecond)
		}
		if err = fn(); err == nil {
			return nil
		}
	}
	return err
}

// dispatchBranchPush queues push workflows after the git HTTP response has been
// committed, so failures are retried and logged rather than surfaced.
func (s *Server) dispatchBranchPush(ctx context.Context, repo store.Repo, branch, sha string) {
	if s.dispatcher == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	var number int64
	var headSHA string
	err := s.store.DB.QueryRowContext(ctx, `SELECT p.number,COALESCE(d.head_sha,'') FROM pull_requests p JOIN pull_request_details d ON d.pull_request_id=p.id WHERE p.repo_id=? AND p.state='open' AND d.head_ref=? ORDER BY p.id DESC LIMIT 1`, repo.ID, branch).Scan(&number, &headSHA)
	if err == nil {
		err = retryEnqueue(func() error { return s.dispatcher.PullPushed(ctx, repo, number, branch, sha) })
	} else {
		err = retryEnqueue(func() error { return s.dispatcher.BranchPushed(ctx, repo, branch, sha) })
	}
	if err != nil {
		log.Printf("drydock: branch push %s/%s@%s not queued: %v", repo.Owner.Login, repo.Name, branch, err)
	}
}

func newLabels(old []label, names []string) []string {
	seen := map[string]bool{}
	for _, l := range old {
		seen[strings.ToLower(l.Name)] = true
	}
	out := []string{}
	for _, name := range names {
		if !seen[strings.ToLower(name)] {
			out = append(out, name)
		}
	}
	return out
}
