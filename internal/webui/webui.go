// Package webui provides the read-only browser interface.
package webui

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/ianzepp/drydock/internal/store"
)

// File is a changed file and its textual patch.
type File struct{ Filename, Status, Patch string }

// ErrDiffUnavailable reports that a pull request's diff cannot be produced,
// for example after its base branch is deleted, while the rest of the pull
// request record stays readable.
var ErrDiffUnavailable = errors.New("diff unavailable")

// Backend supplies data already subject to the API's git and log safety checks.
type Backend interface {
	Files(*http.Request, store.Repo, int64) ([]File, error)
	HeadSHA(*http.Request, store.Repo, int64) (string, error)
	Log(*http.Request, store.Repo, int64) (string, error)
}
type Handler struct {
	Store   *store.Store
	Backend Backend
}
type item struct {
	Title, Body, State, Meta, URL, Date string
	Labels                              []string
	Blocked                             int64
	ShowBlocked                         bool
}
type section struct {
	Title string
	Items []item
}
type page struct {
	Title, Base, State, Label string
	Filter, RunTable          bool
	Items                     []item
	Sections                  []section
}

var view = template.Must(template.New("page").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>{{.Title}} · DryDock</title><style>
:root{font-family:system-ui,sans-serif;color:#172335;background:#f4f6fa}body{margin:0}header{background:#20324a;color:white;padding:1rem}header a{color:white}main{max-width:1000px;margin:auto;padding:1rem}a{color:#0759a5;text-decoration:none}a:hover{text-decoration:underline}nav{display:flex;gap:1rem;flex-wrap:wrap;margin:1rem 0}.card{background:white;border:1px solid #d5dde7;border-radius:8px;padding:1rem;margin:.7rem 0;overflow-wrap:anywhere}.badge{display:inline-block;background:#e3eaf4;border-radius:1em;padding:.15em .6em;margin:.1em;font-size:.85em}pre{white-space:pre-wrap;overflow-wrap:anywhere;font-family:ui-monospace,monospace}small{color:#52627a}input,select,button{font:inherit;padding:.4em;max-width:100%}h1{font-size:1.6rem}.table-wrap{overflow-x:auto;background:white}table{width:100%;border-collapse:collapse;text-align:left}th,td{padding:.7rem;border-bottom:1px solid #d5dde7}
</style></head><body><header><a href="/ui">DryDock</a></header><main><h1>{{.Title}}</h1>{{if .Base}}<nav><a href="{{.Base}}/issues">Issues</a><a href="{{.Base}}/pulls">Pull requests</a><a href="{{.Base}}/runs">Workflow runs</a></nav>{{end}}{{if .Filter}}<form method="get"><label>State <select name="state"><option value="open" {{if eq .State "open"}}selected{{end}}>Open</option><option value="closed" {{if eq .State "closed"}}selected{{end}}>Closed</option><option value="all" {{if eq .State "all"}}selected{{end}}>All</option></select></label> <label>Label <input name="label" value="{{.Label}}"></label> <button>Filter</button> <a class="badge" href="?state={{.State}}&amp;label=needs%3Ahuman">needs:human</a></form>{{end}}{{if .RunTable}}<div class="table-wrap"><table><thead><tr><th>Run</th><th>Status</th><th>Conclusion</th><th>Created</th></tr></thead><tbody>{{range .Items}}<tr><td><a href="{{.URL}}">{{.Title}}</a></td><td><span class="badge">{{.State}}</span></td><td>{{.Meta}}</td><td>{{.Date}}</td></tr>{{else}}<tr><td colspan="4">None</td></tr>{{end}}</tbody></table></div>{{else}}{{template "items" .Items}}{{end}}{{range .Sections}}<h2>{{.Title}}</h2>{{template "items" .Items}}{{else}}{{end}}</main></body></html>{{define "items"}}{{range .}}<article class="card">{{if .URL}}<a href="{{.URL}}"><strong>{{.Title}}</strong></a>{{else}}<strong>{{.Title}}</strong>{{end}} {{if .State}}<span class="badge">{{.State}}</span>{{end}}{{range .Labels}}<span class="badge">{{.}}</span>{{end}}{{if .ShowBlocked}}<span class="badge">blocked_by: {{.Blocked}}</span>{{end}}{{if .Meta}}<p><small>{{.Meta}}</small></p>{{end}}{{if .Body}}<pre>{{.Body}}</pre>{{end}}</article>{{else}}<p><small>None</small></p>{{end}}{{end}}`))

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path == "/" {
		http.Redirect(w, r, "/ui", http.StatusFound)
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) == 1 && parts[0] == "ui" {
		h.home(w, r)
		return
	}
	if len(parts) < 4 || len(parts) > 5 || parts[0] != "ui" || !store.ValidName(parts[1]) || !store.ValidName(parts[2]) {
		http.NotFound(w, r)
		return
	}
	repo, err := h.Store.Repo(r.Context(), parts[1], parts[2])
	if err != nil {
		fail(w, err)
		return
	}
	base := "/ui/" + url.PathEscape(repo.Owner.Login) + "/" + url.PathEscape(repo.Name)
	p := page{Base: base}
	var id int64
	if len(parts) == 5 {
		id, err = strconv.ParseInt(parts[4], 10, 64)
		if err != nil || id < 1 {
			http.NotFound(w, r)
			return
		}
	}
	switch parts[3] {
	case "issues":
		if id == 0 {
			err = h.issues(r, repo, &p)
		} else {
			err = h.issue(r, repo, id, &p)
		}
	case "pulls":
		if id == 0 {
			err = h.pulls(r, repo, &p)
		} else {
			err = h.pull(r, repo, id, &p)
		}
	case "runs":
		if id == 0 {
			err = h.runs(r, repo, &p)
		} else {
			err = h.run(r, repo, id, &p)
		}
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	render(w, p)
}

var errInvalidState = errors.New("invalid state")

func fail(w http.ResponseWriter, err error) {
	if errors.Is(err, errInvalidState) {
		http.Error(w, "Invalid state", http.StatusBadRequest)
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "Not found", 404)
	} else {
		http.Error(w, "Internal server error", 500)
	}
}
func render(w http.ResponseWriter, p page) {
	var b bytes.Buffer
	if err := view.Execute(&b, p); err != nil {
		http.Error(w, "Internal server error", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	_, _ = w.Write(b.Bytes())
}
func (h Handler) home(w http.ResponseWriter, r *http.Request) {
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT owner,name,(SELECT count(*) FROM issues WHERE repo_id=repos.id AND state='open'),(SELECT count(*) FROM pull_requests WHERE repo_id=repos.id AND state='open') FROM repos ORDER BY owner,name`)
	if err != nil {
		fail(w, err)
		return
	}
	defer rows.Close()
	p := page{Title: "Repositories"}
	for rows.Next() {
		var owner, name string
		var i, pr int
		if err = rows.Scan(&owner, &name, &i, &pr); err != nil {
			break
		}
		p.Items = append(p.Items, item{Title: owner + "/" + name, URL: "/ui/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/issues", Meta: fmt.Sprintf("%d open issues · %d open pull requests", i, pr)})
	}
	if err == nil {
		err = rows.Err()
	}
	if err != nil {
		fail(w, err)
		return
	}
	render(w, p)
}
func (h Handler) labels(r *http.Request, id int64, pull bool) ([]string, error) {
	q := `SELECT l.name FROM labels l JOIN issue_labels x ON x.label_id=l.id WHERE x.issue_id=? ORDER BY l.name`
	if pull {
		q = `SELECT l.name FROM labels l JOIN pull_request_labels x ON x.label_id=l.id WHERE x.pull_request_id=? ORDER BY l.name`
	}
	rows, err := h.Store.DB.QueryContext(r.Context(), q, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err = rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
func (h Handler) issues(r *http.Request, repo store.Repo, p *page) error {
	p.Title = repo.FullName + " · Issues"
	p.Filter = true
	p.State = r.URL.Query().Get("state")
	if p.State == "" {
		p.State = "open"
	}
	if p.State != "open" && p.State != "closed" && p.State != "all" {
		return errInvalidState
	}
	p.Label = r.URL.Query().Get("label")
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT i.id,i.number,i.title,i.state,(SELECT count(*) FROM issue_dependencies WHERE issue_id=i.id) FROM issues i WHERE i.repo_id=? AND (?='all' OR i.state=?) AND (?='' OR EXISTS(SELECT 1 FROM issue_labels x JOIN labels l ON l.id=x.label_id WHERE x.issue_id=i.id AND l.name=? COLLATE NOCASE)) ORDER BY i.number DESC`, repo.ID, p.State, p.State, p.Label, p.Label)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id, n int64
		var x item
		if err = rows.Scan(&id, &n, &x.Title, &x.State, &x.Blocked); err != nil {
			break
		}
		x.Title = fmt.Sprintf("#%d %s", n, x.Title)
		x.ShowBlocked = true
		x.URL = fmt.Sprintf("%s/issues/%d", p.Base, n)
		p.Items = append(p.Items, x)
		ids = append(ids, id)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	for i, id := range ids {
		p.Items[i].Labels, err = h.labels(r, id, false)
		if err != nil {
			return err
		}
	}
	return nil
}
func (h Handler) issue(r *http.Request, repo store.Repo, n int64, p *page) error {
	var id int64
	var x item
	err := h.Store.DB.QueryRowContext(r.Context(), `SELECT id,title,body,state FROM issues WHERE repo_id=? AND number=?`, repo.ID, n).Scan(&id, &x.Title, &x.Body, &x.State)
	if err != nil {
		return err
	}
	p.Title = fmt.Sprintf("Issue #%d · %s", n, x.Title)
	x.Labels, err = h.labels(r, id, false)
	if err != nil {
		return err
	}
	p.Items = []item{x}
	for _, rel := range []struct{ title, q string }{{"Blocked by", `SELECT r.owner,r.name,i.number,i.title,i.state FROM issue_dependencies d JOIN issues i ON i.id=d.depends_on_id JOIN repos r ON r.id=i.repo_id WHERE d.issue_id=? ORDER BY i.number`}, {"Blocking", `SELECT r.owner,r.name,i.number,i.title,i.state FROM issue_dependencies d JOIN issues i ON i.id=d.issue_id JOIN repos r ON r.id=i.repo_id WHERE d.depends_on_id=? ORDER BY i.number`}, {"Sub-issues", `SELECT r.owner,r.name,i.number,i.title,i.state FROM sub_issues d JOIN issues i ON i.id=d.child_id JOIN repos r ON r.id=i.repo_id WHERE d.parent_id=? ORDER BY i.number`}} {
		rows, e := h.Store.DB.QueryContext(r.Context(), rel.q, id)
		if e != nil {
			return e
		}
		s := section{Title: rel.title}
		for rows.Next() {
			var owner, name, title, state string
			var number int64
			if e = rows.Scan(&owner, &name, &number, &title, &state); e != nil {
				break
			}
			s.Items = append(s.Items, item{Title: fmt.Sprintf("%s/%s #%d %s", owner, name, number, title), State: state, URL: fmt.Sprintf("/ui/%s/%s/issues/%d", url.PathEscape(owner), url.PathEscape(name), number)})
		}
		if e == nil {
			e = rows.Err()
		}
		rows.Close()
		if e != nil {
			return e
		}
		p.Sections = append(p.Sections, s)
	}
	return h.comments(r, p, "Comments", `SELECT COALESCE(d.user_login,''),c.body,COALESCE(d.created_at,'') FROM issue_comments c LEFT JOIN comment_details d ON d.comment_id=c.id WHERE c.issue_id=? ORDER BY c.id`, id)
}
func (h Handler) comments(r *http.Request, p *page, title, q string, id int64) error {
	rows, err := h.Store.DB.QueryContext(r.Context(), q, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	s := section{Title: title}
	for rows.Next() {
		var x item
		if err = rows.Scan(&x.Title, &x.Body, &x.Meta); err != nil {
			return err
		}
		s.Items = append(s.Items, x)
	}
	p.Sections = append(p.Sections, s)
	return rows.Err()
}
func (h Handler) pulls(r *http.Request, repo store.Repo, p *page) error {
	p.Title = repo.FullName + " · Pull requests"
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT id,number,title,state FROM pull_requests WHERE repo_id=? ORDER BY number DESC`, repo.ID)
	if err != nil {
		return err
	}
	var ids, numbers []int64
	for rows.Next() {
		var id, n int64
		var x item
		if err = rows.Scan(&id, &n, &x.Title, &x.State); err != nil {
			break
		}
		x.Title = fmt.Sprintf("#%d %s", n, x.Title)
		x.URL = fmt.Sprintf("%s/pulls/%d", p.Base, n)
		p.Items = append(p.Items, x)
		ids = append(ids, id)
		numbers = append(numbers, n)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	for i, id := range ids {
		p.Items[i].Labels, err = h.labels(r, id, true)
		if err != nil {
			return err
		}
		sha, e := h.Backend.HeadSHA(r, repo, numbers[i])
		if e != nil {
			return e
		}
		checks, e := h.checks(r, repo.ID, sha)
		if e != nil {
			return e
		}
		for _, check := range checks {
			p.Items[i].Labels = append(p.Items[i].Labels, check.Title+": "+check.State+" "+check.Meta)
		}
	}
	return nil
}
func (h Handler) pull(r *http.Request, repo store.Repo, n int64, p *page) error {
	var id int64
	var x item
	var head, base, sha, user string
	err := h.Store.DB.QueryRowContext(r.Context(), `SELECT p.id,p.title,p.body,p.state,d.head_ref,d.base_ref,d.head_sha,d.user_login FROM pull_requests p JOIN pull_request_details d ON d.pull_request_id=p.id WHERE p.repo_id=? AND p.number=?`, repo.ID, n).Scan(&id, &x.Title, &x.Body, &x.State, &head, &base, &sha, &user)
	if err != nil {
		return err
	}
	sha, err = h.Backend.HeadSHA(r, repo, n)
	if err != nil {
		return err
	}
	p.Title = fmt.Sprintf("Pull request #%d · %s", n, x.Title)
	x.Meta = fmt.Sprintf("%s · %s → %s · %s", user, head, base, sha)
	x.Labels, err = h.labels(r, id, true)
	if err != nil {
		return err
	}
	p.Items = []item{x}
	checks, err := h.checks(r, repo.ID, sha)
	if err != nil {
		return err
	}
	p.Sections = append(p.Sections, section{Title: "Check runs", Items: checks})
	if err = h.comments(r, p, "Reviews", `SELECT user_login,body,state FROM pr_reviews WHERE pull_request_id=? ORDER BY id`, id); err != nil {
		return err
	}
	if err = h.comments(r, p, "Comments", `SELECT user_login,body,created_at FROM pull_issue_comments WHERE pull_request_id=? ORDER BY id`, id); err != nil {
		return err
	}
	if err = h.comments(r, p, "Review comments", `SELECT user_login,body,path FROM pr_review_comments WHERE pull_request_id=? ORDER BY id`, id); err != nil {
		return err
	}
	files, err := h.Backend.Files(r, repo, n)
	if err != nil && !errors.Is(err, ErrDiffUnavailable) {
		return err
	}
	s := section{Title: "Changed files"}
	if err != nil {
		s.Items = append(s.Items, item{Title: "Diff unavailable", Body: "The diff for this pull request cannot be produced, usually because its base branch was deleted. The pull request metadata, checks and discussion remain available."})
	}
	for _, f := range files {
		s.Items = append(s.Items, item{Title: f.Filename, State: f.Status, Body: f.Patch})
	}
	p.Sections = append(p.Sections, s)
	return nil
}
func (h Handler) checks(r *http.Request, repoID int64, sha string) ([]item, error) {
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT name,status,conclusion FROM check_runs WHERE repo_id=? AND head_sha=? ORDER BY id`, repoID, sha)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []item
	for rows.Next() {
		var x item
		if err = rows.Scan(&x.Title, &x.State, &x.Meta); err != nil {
			return nil, err
		}
		result = append(result, x)
	}
	return result, rows.Err()
}
func (h Handler) runs(r *http.Request, repo store.Repo, p *page) error {
	p.Title = repo.FullName + " · Workflow runs"
	p.RunTable = true
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT id,name,status,conclusion,created_at FROM workflow_runs WHERE repo_id=? ORDER BY id DESC`, repo.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var x item
		var conclusion, created string
		if err = rows.Scan(&id, &x.Title, &x.State, &conclusion, &created); err != nil {
			return err
		}
		x.Title = fmt.Sprintf("#%d %s", id, x.Title)
		x.Meta = conclusion
		x.Date = created
		x.URL = fmt.Sprintf("%s/runs/%d", p.Base, id)
		p.Items = append(p.Items, x)
	}
	return rows.Err()
}
func (h Handler) run(r *http.Request, repo store.Repo, id int64, p *page) error {
	var x item
	var conclusion, created, branch, sha string
	err := h.Store.DB.QueryRowContext(r.Context(), `SELECT name,status,conclusion,created_at,branch,head_sha FROM workflow_runs WHERE repo_id=? AND id=?`, repo.ID, id).Scan(&x.Title, &x.State, &conclusion, &created, &branch, &sha)
	if err != nil {
		return err
	}
	p.Title = fmt.Sprintf("Workflow run #%d · %s", id, x.Title)
	x.Meta = fmt.Sprintf("%s · %s · %s · %s", conclusion, created, branch, sha)
	p.Items = []item{x}
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT id,name,status,conclusion FROM workflow_jobs WHERE workflow_run_id=? ORDER BY id`, id)
	if err != nil {
		return err
	}
	s := section{Title: "Jobs and logs"}
	var ids []int64
	for rows.Next() {
		var id int64
		var x item
		if err = rows.Scan(&id, &x.Title, &x.State, &x.Meta); err != nil {
			break
		}
		ids = append(ids, id)
		s.Items = append(s.Items, x)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	for i, id := range ids {
		log, e := h.Backend.Log(r, repo, id)
		if errors.Is(e, sql.ErrNoRows) {
			s.Items[i].Body = "Log not available"
			continue
		}
		if e != nil {
			return e
		}
		s.Items[i].Body = log
	}
	p.Sections = append(p.Sections, s)
	return nil
}
