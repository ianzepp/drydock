package webui

import (
	"bytes"
	"database/sql"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"

	"github.com/ianzepp/drydock/internal/store"
)

// repoContext is the repository header shared by every repository page.
type repoContext struct {
	Repo                  store.Repo
	Owner, Name, Base     string
	OwnerURL              string
	OpenIssues, OpenPulls int
	ActiveRuns            int
}

func (h Handler) repoContext(r *http.Request, repo store.Repo) (*repoContext, error) {
	c := &repoContext{Repo: repo, Owner: repo.Owner.Login, Name: repo.Name}
	c.OwnerURL = "/" + url.PathEscape(c.Owner)
	c.Base = c.OwnerURL + "/" + url.PathEscape(c.Name)
	err := h.Store.DB.QueryRowContext(r.Context(), `SELECT (SELECT count(*) FROM issues WHERE repo_id=? AND state='open'),(SELECT count(*) FROM pull_requests WHERE repo_id=? AND state='open'),(SELECT count(*) FROM workflow_runs WHERE repo_id=? AND status IN ('queued','in_progress','waiting','pending'))`, repo.ID, repo.ID, repo.ID).Scan(&c.OpenIssues, &c.OpenPulls, &c.ActiveRuns)
	return c, err
}

type repoRow struct {
	Owner, Name, URL, Updated, DefaultBranch string
	NeedsURL                                 string
	Private                                  bool
	OpenIssues, OpenPulls, NeedsHuman        int
}

type activityRow struct {
	Repo, RepoURL, Title, URL, State, Reason, Updated, Kind string
	Icon, IconClass                                         string
	Number                                                  int64
	Labels                                                  []labelView
}

type dashboardData struct {
	Owner      string
	Repos      []repoRow
	Activity   []activityRow
	NeedsHuman int
	Total      int
}

func (h Handler) repoRows(r *http.Request, owner string) ([]repoRow, error) {
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT owner,name,private,default_branch,
	(SELECT count(*) FROM issues WHERE repo_id=repos.id AND state='open'),
	(SELECT count(*) FROM pull_requests WHERE repo_id=repos.id AND state='open'),
	(SELECT count(*) FROM issues i JOIN issue_labels x ON x.issue_id=i.id JOIN labels l ON l.id=x.label_id WHERE i.repo_id=repos.id AND i.state='open' AND l.name='needs:human' COLLATE NOCASE),
	COALESCE(MAX((SELECT MAX(d.updated_at) FROM issue_details d JOIN issues i ON i.id=d.issue_id WHERE i.repo_id=repos.id),(SELECT MAX(d.updated_at) FROM pull_request_details d JOIN pull_requests p ON p.id=d.pull_request_id WHERE p.repo_id=repos.id)),(SELECT MAX(d.updated_at) FROM issue_details d JOIN issues i ON i.id=d.issue_id WHERE i.repo_id=repos.id),(SELECT MAX(d.updated_at) FROM pull_request_details d JOIN pull_requests p ON p.id=d.pull_request_id WHERE p.repo_id=repos.id),'')
	FROM repos WHERE (?='' OR owner=? COLLATE NOCASE) ORDER BY owner COLLATE NOCASE,name COLLATE NOCASE`, owner, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []repoRow
	for rows.Next() {
		var x repoRow
		if err = rows.Scan(&x.Owner, &x.Name, &x.Private, &x.DefaultBranch, &x.OpenIssues, &x.OpenPulls, &x.NeedsHuman, &x.Updated); err != nil {
			return nil, err
		}
		x.URL = "/" + url.PathEscape(x.Owner) + "/" + url.PathEscape(x.Name)
		x.NeedsURL = x.URL + "/issues?q=" + url.QueryEscape(`is:issue is:open label:"needs:human"`)
		out = append(out, x)
	}
	return out, rows.Err()
}

func (h Handler) dashboard(w http.ResponseWriter, r *http.Request) error {
	repos, err := h.repoRows(r, "")
	if err != nil {
		return err
	}
	d := dashboardData{Repos: repos, Total: len(repos)}
	for _, x := range repos {
		d.NeedsHuman += x.NeedsHuman
	}
	if d.Activity, err = h.activity(r, ""); err != nil {
		return err
	}
	return h.render(w, r, "dashboard", layout{Title: "Dashboard", Data: d})
}

func (h Handler) owner(w http.ResponseWriter, r *http.Request, owner string) error {
	if !store.ValidName(owner) {
		return sql.ErrNoRows
	}
	repos, err := h.repoRows(r, owner)
	if err != nil {
		return err
	}
	if len(repos) == 0 {
		return sql.ErrNoRows
	}
	d := dashboardData{Owner: repos[0].Owner, Repos: repos, Total: len(repos)}
	for _, x := range repos {
		d.NeedsHuman += x.NeedsHuman
	}
	if d.Activity, err = h.activity(r, d.Owner); err != nil {
		return err
	}
	return h.render(w, r, "dashboard", layout{Title: d.Owner, Data: d})
}

// activity lists recently updated issues and pull requests across repositories.
func (h Handler) activity(r *http.Request, owner string) ([]activityRow, error) {
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT * FROM (
	SELECT 'issue',i.id,r.owner,r.name,i.number,i.title,i.state,COALESCE(d.state_reason,''),COALESCE(d.updated_at,'') AS updated FROM issues i JOIN repos r ON r.id=i.repo_id LEFT JOIN issue_details d ON d.issue_id=i.id WHERE (?='' OR r.owner=? COLLATE NOCASE)
	UNION ALL
	SELECT CASE WHEN d.merged THEN 'merged' ELSE 'pull' END,p.id,r.owner,r.name,p.number,p.title,p.state,'',COALESCE(d.updated_at,'') FROM pull_requests p JOIN repos r ON r.id=p.repo_id LEFT JOIN pull_request_details d ON d.pull_request_id=p.id WHERE (?='' OR r.owner=? COLLATE NOCASE)
	) ORDER BY updated DESC LIMIT 12`, owner, owner, owner, owner)
	if err != nil {
		return nil, err
	}
	var out []activityRow
	var ids []int64
	for rows.Next() {
		var x activityRow
		var id int64
		if err = rows.Scan(&x.Kind, &id, &x.Repo, &x.RepoURL, &x.Number, &x.Title, &x.State, &x.Reason, &x.Updated); err != nil {
			break
		}
		owner, name := x.Repo, x.RepoURL
		x.Repo = owner + "/" + name
		x.RepoURL = "/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
		if x.Kind == "issue" {
			x.URL = x.RepoURL + "/issues/" + itoa(x.Number)
			x.Icon, x.IconClass, _ = stateIcon("issues", x.State, x.Reason, false, false)
		} else {
			x.URL = x.RepoURL + "/pull/" + itoa(x.Number)
			x.Icon, x.IconClass, _ = stateIcon("pull", x.State, "", x.Kind == "merged", false)
		}
		out = append(out, x)
		ids = append(ids, id)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Labels, err = h.labelsFor(r, ids[i], out[i].Kind != "issue"); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type crumb struct{ Name, URL string }

type codeData struct {
	Ref, Path, Kind  string
	Branches         []crumb
	Crumbs           []crumb
	Entries          []entryView
	Commit           Commit
	CommitCount      int
	Readme           template.HTML
	ReadmeName       string
	Lines            []string
	Rendered         template.HTML
	Binary, TooLarge bool
	Size             int64
	Empty            bool
	CloneURL         string
	ParentURL        string
	RawView          bool
}

type entryView struct {
	Name, URL, Type string
	Size            int64
}

// code serves the repository home, directory listings and file views.
func (h Handler) code(w http.ResponseWriter, r *http.Request, c *repoContext, kind string, rest []string) error {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	d := codeData{Kind: kind, CloneURL: scheme + "://" + r.Host + c.Base + ".git"}
	branches, err := h.Backend.Branches(r, c.Repo)
	if err != nil {
		return err
	}
	if len(branches) == 0 {
		if len(rest) > 0 {
			return sql.ErrNoRows
		}
		d.Empty = true
		return h.render(w, r, "code", layout{Title: c.Owner + "/" + c.Name, Repo: c, Tab: "code", Data: d})
	}
	d.Ref = c.Repo.DefaultBranch
	if len(rest) > 0 {
		// Branch names may contain slashes; take the longest one that prefixes the path.
		joined := strings.Join(rest, "/")
		d.Ref = ""
		for _, b := range branches {
			if (joined == b || strings.HasPrefix(joined, b+"/")) && len(b) > len(d.Ref) {
				d.Ref = b
			}
		}
		if d.Ref == "" {
			d.Ref = rest[0]
		}
		d.Path = strings.TrimPrefix(strings.TrimPrefix(joined, d.Ref), "/")
	} else if !contains(branches, d.Ref) {
		d.Ref = branches[0]
	}
	for _, b := range branches {
		d.Branches = append(d.Branches, crumb{b, c.Base + "/tree/" + escapePath(b)})
	}
	treeURL := func(p string) string { return c.Base + "/tree/" + escapePath(d.Ref) + suffix(p) }
	blobURL := func(p string) string { return c.Base + "/blob/" + escapePath(d.Ref) + suffix(p) }
	d.Crumbs = []crumb{{c.Name, treeURL("")}}
	parts := []string{}
	if d.Path != "" {
		parts = strings.Split(d.Path, "/")
	}
	for i, p := range parts {
		d.Crumbs = append(d.Crumbs, crumb{p, treeURL(strings.Join(parts[:i+1], "/"))})
	}
	if len(parts) > 0 {
		d.ParentURL = treeURL(strings.Join(parts[:len(parts)-1], "/"))
	}
	title := c.Owner + "/" + c.Name
	if d.Path != "" {
		title = d.Path + " at " + d.Ref + " · " + title
	}
	if d.Commit, err = h.Backend.LastCommit(r, c.Repo, d.Ref, d.Path); err != nil {
		return err
	}
	if kind == "blob" {
		if d.Path == "" {
			return sql.ErrNoRows
		}
		blob, err := h.Backend.Blob(r, c.Repo, d.Ref, d.Path)
		if err != nil {
			return err
		}
		d.Size = int64(len(blob))
		switch {
		case bytes.IndexByte(blob, 0) >= 0:
			d.Binary = true
		case len(blob) > 1<<20:
			d.TooLarge = true
		case isMarkdown(d.Path) && r.URL.Query().Get("plain") != "1":
			d.Rendered = markdown(c.Base, string(blob))
		default:
			d.Lines = strings.Split(strings.TrimSuffix(string(blob), "\n"), "\n")
		}
		d.RawView = isMarkdown(d.Path)
		return h.render(w, r, "code", layout{Title: title, Repo: c, Tab: "code", Data: d})
	}
	entries, err := h.Backend.Tree(r, c.Repo, d.Ref, d.Path)
	if err != nil {
		return err
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if (entries[i].Type == "tree") != (entries[j].Type == "tree") {
			return entries[i].Type == "tree"
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	readme := ""
	for _, e := range entries {
		full := path.Join(d.Path, e.Name)
		v := entryView{Name: e.Name, Type: e.Type, Size: e.Size}
		switch e.Type {
		case "tree":
			v.URL = treeURL(full)
		case "blob":
			v.URL = blobURL(full)
			if readme == "" && strings.HasPrefix(strings.ToLower(e.Name), "readme") {
				readme = e.Name
			}
		}
		d.Entries = append(d.Entries, v)
	}
	if readme != "" {
		blob, err := h.Backend.Blob(r, c.Repo, d.Ref, path.Join(d.Path, readme))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && bytes.IndexByte(blob, 0) < 0 && len(blob) <= 1<<20 {
			d.ReadmeName = readme
			if isMarkdown(readme) {
				d.Readme = markdown(c.Base, string(blob))
			} else {
				d.Readme = template.HTML("<pre>" + template.HTMLEscapeString(string(blob)) + "</pre>")
			}
		}
	}
	return h.render(w, r, "code", layout{Title: title, Repo: c, Tab: "code", Data: d})
}

func isMarkdown(p string) bool {
	p = strings.ToLower(p)
	return strings.HasSuffix(p, ".md") || strings.HasSuffix(p, ".markdown")
}

func suffix(p string) string {
	if p == "" {
		return ""
	}
	return "/" + escapePath(p)
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
