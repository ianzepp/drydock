package webui

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type runRow struct {
	ID, Number                                        int64
	Name, Title, Status, Conclusion, Event, Branch    string
	SHA, Actor, Created, Started, Completed, Duration string
	Icon, Class, URL                                  string
}

type runListData struct {
	Runs             []runRow
	Workflows        []string
	Workflow         string
	AllURL           string
	WorkflowURLs     map[string]string
	Page, Pages      int
	PrevURL, NextURL string
}

func runIcon(status, conclusion string) (string, string) {
	x := checkView{Status: status, Conclusion: conclusion}
	classify(&x)
	return x.Icon, x.Class
}

const runColumns = `id,name,COALESCE(display_title,''),status,COALESCE(conclusion,''),COALESCE(event,''),COALESCE(branch,''),COALESCE(head_sha,''),COALESCE(actor_login,''),COALESCE(created_at,''),COALESCE(started_at,''),COALESCE(completed_at,''),COALESCE(run_number,0)`

func scanRun(s interface{ Scan(...any) error }, base string) (runRow, error) {
	var x runRow
	err := s.Scan(&x.ID, &x.Name, &x.Title, &x.Status, &x.Conclusion, &x.Event, &x.Branch, &x.SHA, &x.Actor, &x.Created, &x.Started, &x.Completed, &x.Number)
	if x.Title == "" {
		x.Title = x.Name
	}
	if x.Number == 0 {
		x.Number = x.ID
	}
	x.Icon, x.Class = runIcon(x.Status, x.Conclusion)
	x.Duration = duration(x.Started, x.Completed)
	x.URL = base + "/actions/runs/" + itoa(x.ID)
	return x, err
}

func (h Handler) runList(w http.ResponseWriter, r *http.Request, c *repoContext) error {
	d := runListData{Workflow: r.URL.Query().Get("workflow"), AllURL: c.Base + "/actions", WorkflowURLs: map[string]string{}}
	var err error
	if d.Workflows, err = h.strings(r, `SELECT DISTINCT name FROM workflow_runs WHERE repo_id=? ORDER BY name`, c.Repo.ID); err != nil {
		return err
	}
	for _, name := range d.Workflows {
		d.WorkflowURLs[name] = c.Base + "/actions?workflow=" + url.QueryEscape(name)
	}
	var total int
	if err = h.Store.DB.QueryRowContext(r.Context(), `SELECT count(*) FROM workflow_runs WHERE repo_id=? AND (?='' OR name=?)`, c.Repo.ID, d.Workflow, d.Workflow).Scan(&total); err != nil {
		return err
	}
	d.Page, _ = strconv.Atoi(r.URL.Query().Get("page"))
	if d.Page < 1 {
		d.Page = 1
	}
	d.Pages = (total + perPage - 1) / perPage
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT `+runColumns+` FROM workflow_runs WHERE repo_id=? AND (?='' OR name=?) ORDER BY id DESC LIMIT ? OFFSET ?`, c.Repo.ID, d.Workflow, d.Workflow, perPage, (d.Page-1)*perPage)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		x, err := scanRun(rows, c.Base)
		if err != nil {
			return err
		}
		d.Runs = append(d.Runs, x)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	page := func(p int) string {
		v := url.Values{"page": {strconv.Itoa(p)}}
		if d.Workflow != "" {
			v.Set("workflow", d.Workflow)
		}
		return c.Base + "/actions?" + v.Encode()
	}
	if d.Page > 1 {
		d.PrevURL = page(d.Page - 1)
	}
	if d.Page < d.Pages {
		d.NextURL = page(d.Page + 1)
	}
	return h.render(w, r, "runs", layout{Title: "Actions · " + c.Owner + "/" + c.Name, Repo: c, Tab: "actions", Data: d})
}

type jobView struct {
	ID                                    int64
	Name, Status, Conclusion, Icon, Class string
	Duration                              string
	Log                                   []string
	LogMissing, Open, Truncated           bool
}

type runData struct {
	Run       runRow
	Jobs      []jobView
	Pull      *relRef
	CommitURL string
}

const maxLogLines = 5000

func (h Handler) runPage(w http.ResponseWriter, r *http.Request, c *repoContext, id int64) error {
	run, err := scanRun(h.Store.DB.QueryRowContext(r.Context(), `SELECT `+runColumns+` FROM workflow_runs WHERE repo_id=? AND id=?`, c.Repo.ID, id), c.Base)
	if err != nil {
		return err
	}
	d := runData{Run: run}
	if run.SHA != "" {
		d.CommitURL = c.Base + "/tree/" + url.PathEscape(run.SHA)
	}
	if run.Branch != "" {
		var p relRef
		if h.Store.DB.QueryRowContext(r.Context(), `SELECT p.number,p.title,p.state,COALESCE(d.merged,0) FROM pull_requests p JOIN pull_request_details d ON d.pull_request_id=p.id WHERE p.repo_id=? AND d.head_ref=? ORDER BY p.number DESC LIMIT 1`, c.Repo.ID, run.Branch).Scan(&p.Number, &p.Title, &p.State, &p.Merged) == nil {
			p.URL = c.Base + "/pull/" + itoa(p.Number)
			d.Pull = &p
		}
	}
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT id,name,status,COALESCE(conclusion,''),COALESCE(started_at,''),COALESCE(completed_at,'') FROM workflow_jobs WHERE workflow_run_id=? ORDER BY id`, id)
	if err != nil {
		return err
	}
	for rows.Next() {
		var j jobView
		var started, completed string
		if err = rows.Scan(&j.ID, &j.Name, &j.Status, &j.Conclusion, &started, &completed); err != nil {
			break
		}
		j.Icon, j.Class = runIcon(j.Status, j.Conclusion)
		j.Duration = duration(started, completed)
		d.Jobs = append(d.Jobs, j)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	for i := range d.Jobs {
		j := &d.Jobs[i]
		log, err := h.Backend.Log(r, c.Repo, j.ID)
		if errors.Is(err, sql.ErrNoRows) {
			j.LogMissing = true
			continue
		}
		if err != nil {
			return err
		}
		j.Log = strings.Split(strings.TrimSuffix(log, "\n"), "\n")
		if len(j.Log) > maxLogLines {
			j.Log = j.Log[len(j.Log)-maxLogLines:]
			j.Truncated = true
		}
		j.Open = j.Class == "failure" || len(d.Jobs) == 1
	}
	return h.render(w, r, "run", layout{Title: run.Title + " · " + c.Owner + "/" + c.Name, Repo: c, Tab: "actions", Data: d})
}

type labelRow struct {
	labelView
	OpenIssues, OpenPulls int
	IssuesURL             string
}

func (h Handler) labelPage(w http.ResponseWriter, r *http.Request, c *repoContext) error {
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT l.name,l.color,l.description,(SELECT count(*) FROM issue_labels x JOIN issues i ON i.id=x.issue_id WHERE x.label_id=l.id AND i.state='open'),(SELECT count(*) FROM pull_request_labels x JOIN pull_requests p ON p.id=x.pull_request_id WHERE x.label_id=l.id AND p.state='open') FROM labels l WHERE l.repo_id=? ORDER BY l.name COLLATE NOCASE`, c.Repo.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var out []labelRow
	for rows.Next() {
		var x labelRow
		if err = rows.Scan(&x.Name, &x.Color, &x.Description, &x.OpenIssues, &x.OpenPulls); err != nil {
			return err
		}
		x.IssuesURL = c.Base + "/issues?q=" + url.QueryEscape("is:issue is:open "+qualifier("label", x.Name))
		x.URL = x.IssuesURL
		out = append(out, x)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return h.render(w, r, "labels", layout{Title: "Labels · " + c.Owner + "/" + c.Name, Repo: c, Tab: "issues", Data: out})
}

func (h Handler) labelAction(w http.ResponseWriter, r *http.Request, c *repoContext, action string) error {
	name := strings.TrimSpace(r.PostFormValue("name"))
	color := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(r.PostFormValue("color")), "#"))
	desc := r.PostFormValue("description")
	if color != "" && !hexColor.MatchString(color) {
		return apiError{http.StatusUnprocessableEntity, "A label color is six hexadecimal digits, such as d73a4a."}
	}
	switch action {
	case "new":
		if name == "" {
			return apiError{http.StatusUnprocessableEntity, "A label needs a name."}
		}
		body := map[string]any{"name": name, "description": desc}
		if color != "" {
			body["color"] = color
		}
		if _, err := h.call(r, http.MethodPost, apiBase(c)+"/labels", body, http.StatusCreated); err != nil {
			return err
		}
	case "edit", "delete":
		orig := r.PostFormValue("original")
		if orig == "" {
			return apiError{http.StatusUnprocessableEntity, "Missing label."}
		}
		path := apiBase(c) + "/labels/" + url.PathEscape(orig)
		if action == "delete" {
			if _, err := h.call(r, http.MethodDelete, path, nil, http.StatusNoContent); err != nil {
				return err
			}
			break
		}
		body := map[string]any{"description": desc}
		if name != "" && name != orig {
			body["new_name"] = name
		}
		if color != "" {
			body["color"] = color
		}
		if _, err := h.call(r, http.MethodPatch, path, body, http.StatusOK); err != nil {
			return err
		}
	default:
		return sql.ErrNoRows
	}
	return redirect(w, r, c.Base+"/labels")
}
