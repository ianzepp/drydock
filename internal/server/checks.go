package server

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/ianzepp/drydock/internal/store"
)

type checkOutput struct {
	Title            string `json:"title"`
	Summary          string `json:"summary"`
	Text             string `json:"text"`
	AnnotationsCount int    `json:"annotations_count"`
	AnnotationsURL   string `json:"annotations_url"`
}
type checkRun struct {
	ID          int64       `json:"id"`
	NodeID      string      `json:"node_id"`
	HeadSHA     string      `json:"head_sha"`
	ExternalID  string      `json:"external_id"`
	URL         string      `json:"url"`
	HTMLURL     string      `json:"html_url"`
	DetailsURL  string      `json:"details_url"`
	Status      string      `json:"status"`
	Conclusion  string      `json:"conclusion"`
	StartedAt   *string     `json:"started_at"`
	CompletedAt *string     `json:"completed_at"`
	Output      checkOutput `json:"output"`
	Name        string      `json:"name"`
	CheckSuite  struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
	App struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	} `json:"app"`
	PullRequests []any `json:"pull_requests"`
}

type commitStatus struct {
	URL         string `json:"url"`
	ID          int64  `json:"id"`
	NodeID      string `json:"node_id"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`
	Context     string `json:"context"`
	Creator     user   `json:"creator"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

func (s *Server) checkRunRoutes(w http.ResponseWriter, r *http.Request, owner, name, sha string) {
	repo, err := s.store.Repo(r.Context(), owner, name)
	if err != nil {
		handleError(w, err)
		return
	}
	if r.Method == http.MethodGet {
		s.listCheckRuns(w, r, repo, sha)
		return
	}
	if r.Method != http.MethodPost {
		message(w, 404, "Not Found")
		return
	}
	var in struct {
		Name        string      `json:"name"`
		HeadSHA     string      `json:"head_sha"`
		Status      string      `json:"status"`
		Conclusion  string      `json:"conclusion"`
		DetailsURL  string      `json:"details_url"`
		ExternalID  string      `json:"external_id"`
		StartedAt   *string     `json:"started_at"`
		CompletedAt *string     `json:"completed_at"`
		Output      checkOutput `json:"output"`
	}
	if !decode(w, r, &in) {
		return
	}
	head := in.HeadSHA
	if head == "" {
		head = sha
	}
	if strings.TrimSpace(in.Name) == "" || !validSHA(head) {
		message(w, 422, "Validation Failed")
		return
	}
	if in.Status == "" {
		in.Status = "queued"
	}
	t := now()
	login := s.adminUser
	if login == "" {
		login = repo.Owner.Login
	}
	var id int64
	err = s.store.DB.QueryRow(`INSERT INTO check_runs(repo_id,name,status,head_sha,conclusion,details_url,external_id,output_title,output_summary,output_text,user_login,started_at,completed_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id`, repo.ID, in.Name, in.Status, head, in.Conclusion, in.DetailsURL, in.ExternalID, in.Output.Title, in.Output.Summary, in.Output.Text, login, in.StartedAt, in.CompletedAt, t, t).Scan(&id)
	if err != nil {
		handleError(w, err)
		return
	}
	v, err := s.checkRun(r, owner, name, repo.ID, id)
	if err != nil {
		handleError(w, err)
		return
	}
	reply(w, 201, v)
}

func (s *Server) checkRun(r *http.Request, owner, name string, repoID, id int64) (checkRun, error) {
	var v checkRun
	err := s.store.DB.QueryRow(`SELECT id,name,head_sha,COALESCE(external_id,''),COALESCE(details_url,''),status,COALESCE(conclusion,''),started_at,completed_at,COALESCE(output_title,''),COALESCE(output_summary,''),COALESCE(output_text,'') FROM check_runs WHERE id=? AND repo_id=?`, id, repoID).Scan(&v.ID, &v.Name, &v.HeadSHA, &v.ExternalID, &v.DetailsURL, &v.Status, &v.Conclusion, &v.StartedAt, &v.CompletedAt, &v.Output.Title, &v.Output.Summary, &v.Output.Text)
	if err != nil {
		return v, err
	}
	root := apiRoot(r, owner, name)
	v.NodeID = "check_run_" + strconv.FormatInt(v.ID, 10)
	v.URL = root + "/check-runs/" + strconv.FormatInt(v.ID, 10)
	v.HTMLURL = v.URL
	v.CheckSuite.ID = v.ID
	v.App.Slug = "drydock"
	v.App.Name = "DryDock"
	v.PullRequests = []any{}
	v.Output.AnnotationsURL = v.URL + "/annotations"
	return v, nil
}

func (s *Server) listCheckRuns(w http.ResponseWriter, r *http.Request, repo store.Repo, sha string) {
	q := `SELECT id FROM check_runs WHERE repo_id=? AND head_sha=?`
	args := []any{repo.ID, sha}
	if name := r.URL.Query().Get("check_name"); name != "" {
		q += ` AND name=?`
		args = append(args, name)
	}
	if status := r.URL.Query().Get("status"); status != "" {
		q += ` AND status=?`
		args = append(args, status)
	}
	q += ` ORDER BY id`
	list, err := ids(s.store.DB, q, args...)
	if err != nil {
		handleError(w, err)
		return
	}
	page := paginate(w, r, list)
	out := []checkRun{}
	for _, id := range page {
		v, err := s.checkRun(r, repo.Owner.Login, repo.Name, repo.ID, id)
		if err != nil {
			handleError(w, err)
			return
		}
		out = append(out, v)
	}
	reply(w, 200, map[string]any{"total_count": len(list), "check_runs": out})
}

func (s *Server) checkRunItem(w http.ResponseWriter, r *http.Request, owner, name, raw string) {
	repo, err := s.store.Repo(r.Context(), owner, name)
	if err != nil {
		handleError(w, err)
		return
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 1 {
		message(w, 404, "Not Found")
		return
	}
	if r.Method == http.MethodPatch {
		var in struct {
			Status      *string      `json:"status"`
			Conclusion  *string      `json:"conclusion"`
			DetailsURL  *string      `json:"details_url"`
			ExternalID  *string      `json:"external_id"`
			CompletedAt *string      `json:"completed_at"`
			Output      *checkOutput `json:"output"`
		}
		if !decode(w, r, &in) {
			return
		}
		tx, err := s.store.DB.BeginTx(r.Context(), nil)
		if err != nil {
			handleError(w, err)
			return
		}
		defer tx.Rollback()
		var title, summary, text any
		if in.Output != nil {
			title, summary, text = in.Output.Title, in.Output.Summary, in.Output.Text
		}
		res, err := tx.Exec(`UPDATE check_runs SET status=COALESCE(?,status),conclusion=COALESCE(?,conclusion),details_url=COALESCE(?,details_url),external_id=COALESCE(?,external_id),completed_at=COALESCE(?,completed_at),output_title=COALESCE(?,output_title),output_summary=COALESCE(?,output_summary),output_text=COALESCE(?,output_text),updated_at=? WHERE id=? AND repo_id=?`, in.Status, in.Conclusion, in.DetailsURL, in.ExternalID, in.CompletedAt, title, summary, text, now(), id, repo.ID)
		if err == nil {
			var n int64
			n, err = res.RowsAffected()
			if err == nil && n == 0 {
				message(w, 404, "Not Found")
				return
			}
		}
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			handleError(w, err)
			return
		}
	} else if r.Method != http.MethodGet {
		message(w, 404, "Not Found")
		return
	}
	v, err := s.checkRun(r, owner, name, repo.ID, id)
	if err != nil {
		handleError(w, err)
		return
	}
	reply(w, 200, v)
}

func (s *Server) statusRoutes(w http.ResponseWriter, r *http.Request, owner, name, sha string) {
	repo, err := s.store.Repo(r.Context(), owner, name)
	if err != nil {
		handleError(w, err)
		return
	}
	if r.Method == http.MethodPost {
		var in struct {
			State       string `json:"state"`
			Context     string `json:"context"`
			Description string `json:"description"`
			TargetURL   string `json:"target_url"`
		}
		if !decode(w, r, &in) {
			return
		}
		switch in.State {
		case "pending", "success", "error", "failure":
		default:
			message(w, 422, "Validation Failed")
			return
		}
		if !validSHA(sha) {
			message(w, 422, "Validation Failed")
			return
		}
		if in.Context == "" {
			in.Context = "default"
		}
		t := now()
		login := s.adminUser
		if login == "" {
			login = repo.Owner.Login
		}
		var id int64
		err = s.store.DB.QueryRow(`INSERT INTO commit_statuses(repo_id,sha,state,context,description,target_url,creator_login,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?) RETURNING id`, repo.ID, sha, in.State, in.Context, in.Description, in.TargetURL, login, t, t).Scan(&id)
		if err != nil {
			handleError(w, err)
			return
		}
		v, err := s.status(r, owner, name, repo.ID, id)
		if err != nil {
			handleError(w, err)
			return
		}
		reply(w, 201, v)
		return
	}
	if r.Method != http.MethodGet {
		message(w, 404, "Not Found")
		return
	}
	list, err := ids(s.store.DB, `SELECT id FROM commit_statuses WHERE repo_id=? AND sha=? ORDER BY id DESC`, repo.ID, sha)
	if err != nil {
		handleError(w, err)
		return
	}
	out := []commitStatus{}
	latest := map[string]string{}
	for _, id := range list {
		v, err := s.status(r, owner, name, repo.ID, id)
		if err != nil {
			handleError(w, err)
			return
		}
		if _, ok := latest[v.Context]; !ok {
			latest[v.Context] = v.State
			out = append(out, v)
		}
	}
	reply(w, 200, map[string]any{"state": combinedState(latest), "total_count": len(out), "statuses": out})
}

func (s *Server) statusesList(w http.ResponseWriter, r *http.Request, owner, name, sha string) {
	repo, err := s.store.Repo(r.Context(), owner, name)
	if err != nil {
		handleError(w, err)
		return
	}
	if r.Method != http.MethodGet {
		message(w, 404, "Not Found")
		return
	}
	list, err := ids(s.store.DB, `SELECT id FROM commit_statuses WHERE repo_id=? AND sha=? ORDER BY id DESC`, repo.ID, sha)
	if err != nil {
		handleError(w, err)
		return
	}
	out := []commitStatus{}
	for _, id := range paginate(w, r, list) {
		v, err := s.status(r, owner, name, repo.ID, id)
		if err != nil {
			handleError(w, err)
			return
		}
		out = append(out, v)
	}
	reply(w, 200, out)
}

func (s *Server) status(r *http.Request, owner, name string, repoID, id int64) (commitStatus, error) {
	var v commitStatus
	err := s.store.DB.QueryRow(`SELECT id,state,COALESCE(context,''),COALESCE(description,''),COALESCE(target_url,''),COALESCE(creator_login,''),COALESCE(created_at,''),COALESCE(updated_at,'') FROM commit_statuses WHERE id=? AND repo_id=?`, id, repoID).Scan(&v.ID, &v.State, &v.Context, &v.Description, &v.TargetURL, &v.Creator.Login, &v.CreatedAt, &v.UpdatedAt)
	if err != nil {
		return v, err
	}
	v.NodeID = "status_" + strconv.FormatInt(v.ID, 10)
	v.URL = apiRoot(r, owner, name) + "/statuses/" + strconv.FormatInt(v.ID, 10)
	return v, nil
}

func combinedState(states map[string]string) string {
	if len(states) == 0 {
		return "pending"
	}
	state := "success"
	for _, s := range states {
		switch s {
		case "error", "failure":
			return "failure"
		case "pending":
			state = "pending"
		}
	}
	return state
}
