package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

type user struct {
	Login string `json:"login"`
}
type label struct {
	URL         string `json:"url"`
	Default     bool   `json:"default"`
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}
type issue struct {
	URL               string         `json:"url"`
	RepositoryURL     string         `json:"repository_url"`
	HTMLURL           string         `json:"html_url"`
	LabelsURL         string         `json:"labels_url"`
	CommentsURL       string         `json:"comments_url"`
	EventsURL         string         `json:"events_url"`
	Locked            bool           `json:"locked"`
	Assignee          *user          `json:"assignee"`
	Comments          int            `json:"comments"`
	ID                int64          `json:"id"`
	Number            int64          `json:"number"`
	Title             string         `json:"title"`
	Body              string         `json:"body"`
	State             string         `json:"state"`
	StateReason       *string        `json:"state_reason"`
	Labels            []label        `json:"labels"`
	Assignees         []user         `json:"assignees"`
	User              user           `json:"user"`
	AuthorAssociation string         `json:"author_association"`
	CreatedAt         string         `json:"created_at"`
	UpdatedAt         string         `json:"updated_at"`
	ClosedAt          *string        `json:"closed_at"`
	Dependencies      map[string]int `json:"issue_dependencies_summary"`
	SubIssues         map[string]int `json:"sub_issues_summary"`
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }
func apiOrigins(r *http.Request) (string, string) {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	origin := (&url.URL{Scheme: scheme, Host: r.Host}).String()
	api := origin
	if strings.HasPrefix(r.URL.Path, "/api/v3/") {
		api += "/api/v3"
	}
	return api, origin
}
func issueURLs(v *issue, r *http.Request, owner, repo string) {
	api, origin := apiOrigins(r)
	name := url.PathEscape(owner) + "/" + url.PathEscape(repo)
	v.RepositoryURL = api + "/repos/" + name
	v.URL = fmt.Sprintf("%s/issues/%d", v.RepositoryURL, v.Number)
	v.HTMLURL = fmt.Sprintf("%s/%s/issues/%d", origin, name, v.Number)
	v.LabelsURL = v.URL + "/labels{/name}"
	v.CommentsURL = v.URL + "/comments"
	v.EventsURL = v.URL + "/events"
}
func setLabelURLs(ls []label, repositoryURL string) {
	for i := range ls {
		ls[i].URL = repositoryURL + "/labels/" + url.PathEscape(ls[i].Name)
	}
}
func repositoryURL(db *sql.DB, r *http.Request, id int64) (string, error) {
	var owner, name string
	e := db.QueryRow(`SELECT owner,name FROM repos WHERE id=?`, id).Scan(&owner, &name)
	api, _ := apiOrigins(r)
	return api + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name), e
}
func (s *Server) issue(r *http.Request, id int64) (issue, error) {
	var v issue
	var owner, repo string
	err := s.store.DB.QueryRow(`SELECT i.id,i.number,i.title,i.body,i.state,d.state_reason,COALESCE(d.user_login,''),COALESCE(d.created_at,''),COALESCE(d.updated_at,''),d.closed_at,r.owner,r.name,(SELECT count(*) FROM issue_comments c WHERE c.issue_id=i.id) FROM issues i JOIN repos r ON r.id=i.repo_id LEFT JOIN issue_details d ON d.issue_id=i.id WHERE i.id=?`, id).Scan(&v.ID, &v.Number, &v.Title, &v.Body, &v.State, &v.StateReason, &v.User.Login, &v.CreatedAt, &v.UpdatedAt, &v.ClosedAt, &owner, &repo, &v.Comments)
	if err != nil {
		return v, err
	}
	issueURLs(&v, r, owner, repo)
	v.AuthorAssociation = "OWNER"
	v.Labels = []label{}
	v.Assignees = []user{}
	rows, err := s.store.DB.Query(`SELECT l.id,l.name,l.color,l.description FROM labels l JOIN issue_labels il ON il.label_id=l.id WHERE il.issue_id=? ORDER BY l.id`, id)
	if err != nil {
		return v, err
	}
	for rows.Next() {
		var l label
		if err = rows.Scan(&l.ID, &l.Name, &l.Color, &l.Description); err != nil {
			break
		}
		v.Labels = append(v.Labels, l)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return v, err
	}
	rows, err = s.store.DB.Query(`SELECT login FROM issue_assignees WHERE issue_id=? ORDER BY login`, id)
	if err != nil {
		return v, err
	}
	for rows.Next() {
		var u user
		if err = rows.Scan(&u.Login); err != nil {
			break
		}
		v.Assignees = append(v.Assignees, u)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return v, err
	}
	if len(v.Assignees) > 0 {
		v.Assignee = &v.Assignees[0]
	}
	setLabelURLs(v.Labels, v.RepositoryURL)
	var blocked, total, blocking, totalBlocking, sub, completed int
	err = s.store.DB.QueryRow(`SELECT (SELECT count(*) FROM issue_dependencies d JOIN issues i ON i.id=d.depends_on_id WHERE d.issue_id=? AND i.state='open'),(SELECT count(*) FROM issue_dependencies WHERE issue_id=?),(SELECT count(*) FROM issue_dependencies d JOIN issues i ON i.id=d.issue_id WHERE d.depends_on_id=? AND i.state='open'),(SELECT count(*) FROM issue_dependencies WHERE depends_on_id=?),(SELECT count(*) FROM sub_issues WHERE parent_id=?),(SELECT count(*) FROM sub_issues s JOIN issues i ON i.id=s.child_id WHERE s.parent_id=? AND i.state='closed')`, id, id, id, id, id, id).Scan(&blocked, &total, &blocking, &totalBlocking, &sub, &completed)
	pct := 0
	if sub > 0 {
		pct = completed * 100 / sub
	}
	v.Dependencies = map[string]int{"blocked_by": blocked, "total_blocked_by": total, "blocking": blocking, "total_blocking": totalBlocking}
	v.SubIssues = map[string]int{"total": sub, "completed": completed, "percent_completed": pct}
	return v, err
}
func page(r *http.Request) (int, int) {
	n, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	p, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if n < 1 {
		n = 30
	}
	if n > 100 {
		n = 100
	}
	if p < 1 {
		p = 1
	}
	return n, p
}
func paginate[T any](w http.ResponseWriter, r *http.Request, all []T) []T {
	n, p := page(r)
	if len(all) == 0 || p > (len(all)-1)/n+1 {
		return []T{}
	}
	start := (p - 1) * n
	if start >= len(all) {
		return []T{}
	}
	end := start + n
	if end < len(all) {
		u := *r.URL
		q := u.Query()
		q.Set("page", strconv.Itoa(p+1))
		q.Set("per_page", strconv.Itoa(n))
		u.RawQuery = q.Encode()
		if u.Host == "" {
			u.Host = r.Host
			if r.TLS != nil {
				u.Scheme = "https"
			} else {
				u.Scheme = "http"
			}
		}
		w.Header().Set("Link", fmt.Sprintf("<%s>; rel=\"next\"", u.String()))
	} else {
		end = len(all)
	}
	return all[start:end]
}
func ids(db *sql.DB, query string, args ...any) ([]int64, error) {
	rows, e := db.Query(query, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
func (s *Server) issueList(r *http.Request, ids []int64) ([]issue, error) {
	out := []issue{}
	for _, id := range ids {
		v, e := s.issue(r, id)
		if e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, nil
}
func issueID(db *sql.DB, repo int64, number string) (int64, error) {
	var id int64
	n, e := strconv.ParseInt(number, 10, 64)
	if e != nil || n < 1 {
		return 0, sql.ErrNoRows
	}
	e = db.QueryRow(`SELECT id FROM issues WHERE repo_id=? AND number=?`, repo, n).Scan(&id)
	return id, e
}
func (s *Server) issueRoutes(w http.ResponseWriter, r *http.Request, owner, name string, p []string) {
	repo, e := s.store.Repo(r.Context(), owner, name)
	if e != nil {
		handleError(w, e)
		return
	}
	db := s.store.DB
	if p[0] == "labels" {
		s.repoLabels(w, r, repo.ID, p[1:])
		return
	}
	if len(p) == 1 {
		s.issuesCollection(w, r, repo.ID)
		return
	}
	if p[1] == "comments" && len(p) == 3 {
		s.commentByID(w, r, repo.ID, p[2])
		return
	}
	id, e := issueID(db, repo.ID, p[1])
	if e == sql.ErrNoRows && ((len(p) >= 3 && p[2] == "labels") || (len(p) == 3 && p[2] == "comments") || (len(p) == 2 && (r.Method == "GET" || r.Method == "PATCH"))) {
		number, parseErr := strconv.ParseInt(p[1], 10, 64)
		if parseErr == nil && number > 0 {
			e = db.QueryRow(`SELECT id FROM pull_requests WHERE repo_id=? AND number=?`, repo.ID, number).Scan(&id)
			if e == nil {
				if len(p) == 2 {
					if r.Method == "PATCH" {
						s.pullIssuePatch(w, r, repo.ID, id)
						return
					}
					v, err := s.searchPull(r, id)
					if err != nil {
						handleError(w, err)
						return
					}
					reply(w, 200, v)
					return
				}
				if p[2] == "comments" {
					s.comments(w, r, id, true)
				} else {
					s.issueLabels(w, r, repo.ID, id, p[3:], true)
				}
				return
			}
		}
	}
	if e != nil {
		handleError(w, e)
		return
	}
	if len(p) == 2 {
		s.issueItem(w, r, id)
		return
	}
	switch p[2] {
	case "comments":
		if len(p) == 3 {
			s.comments(w, r, id, false)
			return
		}
	case "labels":
		s.issueLabels(w, r, repo.ID, id, p[3:], false)
		return
	case "dependencies":
		if len(p) >= 4 {
			s.dependencies(w, r, id, p[3:])
			return
		}
	case "sub_issues":
		if len(p) == 3 {
			s.subIssues(w, r, id)
			return
		}
	case "parent":
		if len(p) == 3 && r.Method == "GET" {
			var parent int64
			e = db.QueryRow(`SELECT parent_id FROM sub_issues WHERE child_id=?`, id).Scan(&parent)
			if e != nil {
				handleError(w, e)
				return
			}
			v, e := s.issue(r, parent)
			if e != nil {
				handleError(w, e)
				return
			}
			reply(w, 200, v)
			return
		}
	}
	message(w, 404, "Not Found")
}

type optionalString struct {
	Set   bool
	Value *string
}

func (v *optionalString) UnmarshalJSON(b []byte) error {
	v.Set = true
	if string(b) == "null" {
		v.Value = nil
		return nil
	}
	var value string
	if err := json.Unmarshal(b, &value); err != nil {
		return err
	}
	v.Value = &value
	return nil
}

type issueInput struct {
	Title       *string        `json:"title"`
	Body        *string        `json:"body"`
	State       *string        `json:"state"`
	StateReason optionalString `json:"state_reason"`
	Labels      *[]string      `json:"labels"`
	Assignees   *[]string      `json:"assignees"`
}

func updateRelations(tx *sql.Tx, id, repo int64, in issueInput) error {
	if in.Labels != nil {
		if _, e := tx.Exec(`DELETE FROM issue_labels WHERE issue_id=?`, id); e != nil {
			return e
		}
		for _, name := range *in.Labels {
			var labelID int64
			if e := tx.QueryRow(`SELECT id FROM labels WHERE repo_id=? AND name=? COLLATE NOCASE`, repo, name).Scan(&labelID); e != nil {
				return e
			}
			if _, e := tx.Exec(`INSERT OR IGNORE INTO issue_labels VALUES(?,?)`, id, labelID); e != nil {
				return e
			}
		}
	}
	if in.Assignees != nil {
		if _, e := tx.Exec(`DELETE FROM issue_assignees WHERE issue_id=?`, id); e != nil {
			return e
		}
		for _, u := range *in.Assignees {
			if _, e := tx.Exec(`INSERT OR IGNORE INTO issue_assignees VALUES(?,?)`, id, u); e != nil {
				return e
			}
		}
	}
	return nil
}
func validIssue(in issueInput) bool {
	return (in.Title == nil || strings.TrimSpace(*in.Title) != "") && (in.State == nil || *in.State == "open" || *in.State == "closed") && (in.StateReason.Value == nil || *in.StateReason.Value == "completed" || *in.StateReason.Value == "not_planned" || *in.StateReason.Value == "reopened")
}
func (s *Server) issuesCollection(w http.ResponseWriter, r *http.Request, repo int64) {
	db := s.store.DB
	if r.Method == "POST" {
		var in issueInput
		if !decode(w, r, &in) {
			return
		}
		if in.Title == nil || !validIssue(in) {
			message(w, 422, "Validation Failed")
			return
		}
		tx, e := db.BeginTx(r.Context(), nil)
		if e != nil {
			handleError(w, e)
			return
		}
		defer tx.Rollback()
		var id int64
		e = tx.QueryRow(`INSERT INTO issues(id,repo_id,number,title,body,state) SELECT MAX(COALESCE((SELECT seq FROM sqlite_sequence WHERE name='issues'),0),COALESCE((SELECT seq FROM sqlite_sequence WHERE name='pull_requests'),0))+1,id,next_number,?,COALESCE(?,''),COALESCE(?,'open') FROM repos WHERE id=? RETURNING id`, in.Title, in.Body, in.State, repo).Scan(&id)
		t := now()
		if e == nil {
			_, e = tx.Exec(`UPDATE issue_details SET user_login=COALESCE(NULLIF(?,''),user_login),created_at=?,updated_at=?,state_reason=CASE WHEN ? THEN ? WHEN ?='closed' THEN 'completed' END,closed_at=CASE WHEN ?='closed' THEN ? END WHERE issue_id=?`, s.adminUser, t, t, in.StateReason.Set, in.StateReason.Value, in.State, in.State, t, id)
		}
		if e == nil {
			e = updateRelations(tx, id, repo, in)
		}
		if e == nil && in.Labels != nil {
			e = s.recordLabelEvents(tx, repo, id, false, nil)
		}
		if e == nil {
			e = tx.Commit()
		}
		if e != nil {
			if e == sql.ErrNoRows {
				message(w, 422, "Validation Failed")
			} else {
				handleError(w, e)
			}
			return
		}

		v, e := s.issue(r, id)
		if e != nil {
			handleError(w, e)
			return
		}
		reply(w, 201, v)
		return
	}
	if r.Method != "GET" {
		message(w, 404, "Not Found")
		return
	}
	state := r.URL.Query().Get("state")
	if state == "" {
		state = "open"
	}

	queryPart := func(table, links, column string, pull int) (string, []any) {
		q := `SELECT id,number,` + strconv.Itoa(pull) + ` AS is_pull FROM ` + table + ` WHERE repo_id=?`
		args := []any{repo}
		if state != "all" {
			q += ` AND state=?`
			args = append(args, state)
		}
		for _, l := range strings.Split(r.URL.Query().Get("labels"), ",") {
			if l != "" {
				q += ` AND EXISTS(SELECT 1 FROM ` + links + ` il JOIN labels l ON l.id=il.label_id WHERE il.` + column + `=` + table + `.id AND l.name=? COLLATE NOCASE)`
				args = append(args, l)
			}
		}
		return q, args
	}
	iq, ia := queryPart("issues", "issue_labels", "issue_id", 0)
	pq, pa := queryPart("pull_requests", "pull_request_labels", "pull_request_id", 1)
	rows, e := db.Query(iq+` UNION ALL `+pq+` ORDER BY number DESC`, append(ia, pa...)...)
	if e != nil {
		handleError(w, e)
		return
	}
	type ref struct {
		id   int64
		pull bool
	}
	refs := []ref{}
	for rows.Next() {
		var id, number int64
		var pull bool
		if e = rows.Scan(&id, &number, &pull); e != nil {
			break
		}
		refs = append(refs, ref{id, pull})
	}
	if e == nil {
		e = rows.Err()
	}
	rows.Close()
	if e != nil {
		handleError(w, e)
		return
	}
	result := []any{}
	for _, ref := range paginate(w, r, refs) {
		if ref.pull {
			v, err := s.searchPull(r, ref.id)
			if err != nil {
				handleError(w, err)
				return
			}
			result = append(result, v)
		} else {
			v, err := s.issue(r, ref.id)
			if err != nil {
				handleError(w, err)
				return
			}
			result = append(result, v)
		}
	}
	reply(w, 200, result)
}
func (s *Server) issueItem(w http.ResponseWriter, r *http.Request, id int64) {
	db := s.store.DB
	if r.Method == "PATCH" {
		var in issueInput
		if !decode(w, r, &in) {
			return
		}
		if !validIssue(in) {
			message(w, 422, "Validation Failed")
			return
		}
		tx, e := db.BeginTx(r.Context(), nil)
		if e != nil {
			handleError(w, e)
			return
		}
		defer tx.Rollback()
		var repo int64
		var old string
		var oldLabels map[int64]bool
		_, e = tx.Exec(`UPDATE issues SET title=title WHERE id=?`, id)
		if e == nil {
			e = tx.QueryRow(`SELECT repo_id,state FROM issues WHERE id=?`, id).Scan(&repo, &old)
		}
		if e == nil {
			oldLabels, e = labelIDs(tx, id, false)
		}
		if e == nil {
			_, e = tx.Exec(`UPDATE issues SET title=COALESCE(?,title),body=COALESCE(?,body),state=COALESCE(?,state) WHERE id=?`, in.Title, in.Body, in.State, id)
		}
		t := now()
		if e == nil {
			_, e = tx.Exec(`INSERT OR IGNORE INTO issue_details(issue_id,user_login,created_at,updated_at) VALUES(?,?,?,?)`, id, s.adminUser, t, t)
		}
		if e == nil {
			_, e = tx.Exec(`UPDATE issue_details SET updated_at=?, state_reason=CASE WHEN ? THEN ? WHEN ?='closed' AND ?!='closed' THEN 'completed' WHEN ?='open' AND ?!='open' THEN 'reopened' ELSE state_reason END,closed_at=CASE WHEN ?='open' THEN NULL WHEN ?='closed' AND ?!='closed' THEN ? ELSE closed_at END WHERE issue_id=?`, t, in.StateReason.Set, in.StateReason.Value, in.State, old, in.State, old, in.State, in.State, old, t, id)
		}
		if e == nil {
			e = updateRelations(tx, id, repo, in)
		}
		if e == nil && in.Labels != nil {
			e = s.recordLabelEvents(tx, repo, id, false, oldLabels)
		}
		if e == nil {
			e = tx.Commit()
		}
		if e != nil {
			if e == sql.ErrNoRows {
				message(w, 422, "Validation Failed")
			} else {
				handleError(w, e)
			}
			return
		}

	} else if r.Method != "GET" {
		message(w, 404, "Not Found")
		return
	}
	v, e := s.issue(r, id)
	if e != nil {
		handleError(w, e)
		return
	}
	reply(w, 200, v)
}

func updatePullStateReason(tx *sql.Tx, id int64, old string, state *string, reason optionalString) error {
	if _, err := tx.Exec(`INSERT OR IGNORE INTO pull_issue_details(pull_request_id) VALUES(?)`, id); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE pull_issue_details SET state_reason=CASE WHEN ? THEN ? WHEN ?='closed' AND ?!='closed' THEN 'completed' WHEN ?='open' AND ?!='open' THEN 'reopened' ELSE state_reason END WHERE pull_request_id=?`, reason.Set, reason.Value, state, old, state, old, id)
	return err
}

func (s *Server) pullIssuePatch(w http.ResponseWriter, r *http.Request, repo, id int64) {
	var in issueInput
	if !decode(w, r, &in) {
		return
	}
	if !validIssue(in) {
		message(w, 422, "Validation Failed")
		return
	}
	tx, err := s.store.DB.BeginTx(r.Context(), nil)
	if err != nil {
		handleError(w, err)
		return
	}
	defer tx.Rollback()
	var old string
	// Acquire the write lock before reading state or relations.
	_, err = tx.Exec(`UPDATE pull_requests SET title=title WHERE id=? AND repo_id=?`, id, repo)
	if err == nil {
		err = tx.QueryRow(`SELECT state FROM pull_requests WHERE id=? AND repo_id=?`, id, repo).Scan(&old)
	}
	var oldLabels map[int64]bool
	if err == nil && in.Labels != nil {
		oldLabels, err = labelIDs(tx, id, true)
	}
	if err == nil {
		_, err = tx.Exec(`UPDATE pull_requests SET title=COALESCE(?,title),body=COALESCE(?,body),state=COALESCE(?,state) WHERE id=? AND repo_id=?`, in.Title, in.Body, in.State, id, repo)
	}
	if err == nil {
		err = updatePullStateReason(tx, id, old, in.State, in.StateReason)
	}
	if err == nil && in.Labels != nil {
		_, err = tx.Exec(`DELETE FROM pull_request_labels WHERE pull_request_id=?`, id)
		for _, name := range *in.Labels {
			if err != nil {
				break
			}
			var labelID int64
			err = tx.QueryRow(`SELECT id FROM labels WHERE repo_id=? AND name=? COLLATE NOCASE`, repo, name).Scan(&labelID)
			if err == nil {
				_, err = tx.Exec(`INSERT OR IGNORE INTO pull_request_labels VALUES(?,?)`, id, labelID)
			}
		}
		if err == nil {
			err = s.recordLabelEvents(tx, repo, id, true, oldLabels)
		}
	}
	if err == nil && in.Assignees != nil {
		_, err = tx.Exec(`DELETE FROM pull_issue_assignees WHERE pull_request_id=?`, id)
		for _, login := range *in.Assignees {
			if err != nil {
				break
			}
			_, err = tx.Exec(`INSERT OR IGNORE INTO pull_issue_assignees VALUES(?,?)`, id, login)
		}
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		if err == sql.ErrNoRows {
			message(w, 422, "Validation Failed")
		} else {
			handleError(w, err)
		}
		return
	}
	v, err := s.searchPull(r, id)
	if err != nil {
		handleError(w, err)
		return
	}
	reply(w, 200, v)
}

func labels(db *sql.DB, query string, args ...any) ([]label, error) {
	rows, e := db.Query(query, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []label{}
	for rows.Next() {
		var l label
		if e = rows.Scan(&l.ID, &l.Name, &l.Color, &l.Description); e != nil {
			return nil, e
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
func validLabelColor(color string) bool {
	if len(color) != 6 {
		return false
	}
	for _, c := range color {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}
func (s *Server) repoLabels(w http.ResponseWriter, r *http.Request, repo int64, p []string) {
	db := s.store.DB
	repoURL, e := repositoryURL(db, r, repo)
	if e != nil {
		handleError(w, e)
		return
	}
	if len(p) == 0 && r.Method == "GET" {
		ls, e := labels(db, `SELECT id,name,color,description FROM labels WHERE repo_id=? ORDER BY id`, repo)
		if e != nil {
			handleError(w, e)
			return
		}
		setLabelURLs(ls, repoURL)
		reply(w, 200, paginate(w, r, ls))
		return
	}
	if len(p) == 0 && r.Method == "POST" {
		var input struct {
			Name        string  `json:"name"`
			Color       *string `json:"color"`
			Description string  `json:"description"`
		}
		if !decode(w, r, &input) {
			return
		}
		color := "ededed"
		if input.Color != nil {
			color = *input.Color
		}
		if strings.TrimSpace(input.Name) == "" || !validLabelColor(color) {
			message(w, 422, "Validation Failed")
			return
		}
		in := label{Name: input.Name, Color: color, Description: input.Description}
		e := db.QueryRow(`INSERT INTO labels(repo_id,name,color,description) SELECT ?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM labels WHERE repo_id=? AND name=? COLLATE NOCASE) RETURNING id`, repo, in.Name, in.Color, in.Description, repo, in.Name).Scan(&in.ID)
		if e == sql.ErrNoRows {
			message(w, 422, "Validation Failed")
			return
		}
		if e != nil {
			handleError(w, e)
			return
		}
		in.URL = repoURL + "/labels/" + url.PathEscape(in.Name)
		reply(w, 201, in)
		return
	}
	if len(p) == 1 && r.Method == "PATCH" {
		var in struct {
			NewName     *string `json:"new_name"`
			Color       *string `json:"color"`
			Description *string `json:"description"`
		}
		if !decode(w, r, &in) {
			return
		}
		if (in.NewName != nil && strings.TrimSpace(*in.NewName) == "") || (in.Color != nil && !validLabelColor(*in.Color)) {
			message(w, 422, "Validation Failed")
			return
		}
		var l label
		e := db.QueryRow(`UPDATE labels SET name=COALESCE(?,name),color=COALESCE(?,color),description=COALESCE(?,description) WHERE repo_id=? AND name=? COLLATE NOCASE AND (? IS NULL OR NOT EXISTS (SELECT 1 FROM labels other WHERE other.repo_id=labels.repo_id AND other.id!=labels.id AND other.name=? COLLATE NOCASE)) RETURNING id,name,color,description`, in.NewName, in.Color, in.Description, repo, p[0], in.NewName, in.NewName).Scan(&l.ID, &l.Name, &l.Color, &l.Description)
		if e == sql.ErrNoRows {
			var exists int
			check := db.QueryRow(`SELECT 1 FROM labels WHERE repo_id=? AND name=? COLLATE NOCASE`, repo, p[0]).Scan(&exists)
			if check == nil {
				message(w, 422, "Validation Failed")
				return
			}
			if check != sql.ErrNoRows {
				handleError(w, check)
				return
			}
		}
		if e != nil {
			handleError(w, e)
			return
		}
		l.URL = repoURL + "/labels/" + url.PathEscape(l.Name)
		reply(w, 200, l)
		return
	}
	if len(p) == 1 && r.Method == "DELETE" {
		result, e := db.Exec(`DELETE FROM labels WHERE repo_id=? AND name=? COLLATE NOCASE`, repo, p[0])
		if e != nil {
			handleError(w, e)
			return
		}
		n, _ := result.RowsAffected()
		if n == 0 {
			message(w, 404, "Not Found")
			return
		}
		w.WriteHeader(204)
		return
	}
	message(w, 404, "Not Found")
}
func labelInput(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	contentType := r.Header.Get("Content-Type")
	if strings.HasPrefix(contentType, "application/x-www-form-urlencoded") || strings.HasPrefix(contentType, "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var e error
		if strings.HasPrefix(contentType, "multipart/form-data") {
			e = r.ParseMultipartForm(1 << 20)
			if r.MultipartForm != nil {
				defer r.MultipartForm.RemoveAll()
			}
		} else {
			e = r.ParseForm()
		}
		if e != nil {
			message(w, 400, "Invalid form")
			return nil, false
		}
		return append(r.PostForm["labels"], r.PostForm["labels[]"]...), true
	}
	var raw json.RawMessage
	if !decode(w, r, &raw) {
		return nil, false
	}
	var arr []string
	if json.Unmarshal(raw, &arr) == nil {
		return arr, true
	}
	var obj struct {
		Labels      []string `json:"labels"`
		LabelsArray []string `json:"labels[]"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		message(w, 400, "Invalid JSON")
		return nil, false
	}
	return append(obj.Labels, obj.LabelsArray...), true
}
func (s *Server) issueLabels(w http.ResponseWriter, r *http.Request, repo, id int64, p []string, pull bool) {
	db := s.store.DB
	repoURL, e := repositoryURL(db, r, repo)
	if e != nil {
		handleError(w, e)
		return
	}
	table, column, resource := "issue_labels", "issue_id", "issues"
	if pull {
		table, column, resource = "pull_request_labels", "pull_request_id", "pull_requests"
	}
	labelQuery := `SELECT l.id,l.name,l.color,l.description FROM labels l JOIN ` + table + ` il ON il.label_id=l.id WHERE il.` + column + `=? ORDER BY l.id`
	details := "issue_details"
	if pull {
		details = "pull_request_details"
	}
	if len(p) == 1 && r.Method == "DELETE" {
		tx, e := db.BeginTx(r.Context(), nil)
		if e != nil {
			handleError(w, e)
			return
		}
		defer tx.Rollback()
		res, e := tx.Exec(`DELETE FROM `+table+` WHERE `+column+`=? AND label_id IN (SELECT id FROM labels WHERE repo_id=? AND name=? COLLATE NOCASE)`, id, repo, p[0])
		if e != nil {
			handleError(w, e)
			return
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			message(w, 404, "Not Found")
			return
		}
		_, e = tx.Exec(`UPDATE `+details+` SET updated_at=? WHERE `+column+`=?`, now(), id)
		if e == nil {
			e = tx.Commit()
		}
		if e != nil {
			handleError(w, e)
			return
		}
		ls, e := labels(db, labelQuery, id)
		if e != nil {
			handleError(w, e)
			return
		}
		setLabelURLs(ls, repoURL)
		reply(w, 200, ls)
		return
	}
	if len(p) != 0 {
		message(w, 404, "Not Found")
		return
	}
	if r.Method == "POST" {
		names, ok := labelInput(w, r)
		if !ok {
			return
		}
		tx, e := db.BeginTx(r.Context(), nil)
		if e != nil {
			handleError(w, e)
			return
		}
		defer tx.Rollback()
		_, e = tx.Exec(`UPDATE `+resource+` SET title=title WHERE id=?`, id)
		oldLabels, oldErr := labelIDs(tx, id, pull)
		if e == nil {
			e = oldErr
		}
		for _, name := range names {
			if e != nil {
				break
			}
			var lid int64
			e = tx.QueryRow(`SELECT id FROM labels WHERE repo_id=? AND name=? COLLATE NOCASE`, repo, name).Scan(&lid)
			if e != nil {
				break
			}
			_, e = tx.Exec(`INSERT OR IGNORE INTO `+table+` VALUES(?,?)`, id, lid)
		}
		if e == nil {
			_, e = tx.Exec(`UPDATE `+details+` SET updated_at=? WHERE `+column+`=?`, now(), id)
		}
		if e == nil {
			e = s.recordLabelEvents(tx, repo, id, pull, oldLabels)
		}
		if e == nil {
			e = tx.Commit()
		}
		if e != nil {
			if e == sql.ErrNoRows {
				message(w, 422, "Validation Failed")
			} else {
				handleError(w, e)
			}
			return
		}

	} else if r.Method != "GET" {
		message(w, 404, "Not Found")
		return
	}
	ls, e := labels(db, labelQuery, id)
	if e != nil {
		handleError(w, e)
		return
	}
	setLabelURLs(ls, repoURL)
	if r.Method == "GET" {
		ls = paginate(w, r, ls)
	}
	reply(w, 200, ls)
}

type comment struct {
	URL               string `json:"url"`
	HTMLURL           string `json:"html_url"`
	IssueURL          string `json:"issue_url"`
	ID                int64  `json:"id"`
	Body              string `json:"body"`
	User              user   `json:"user"`
	AuthorAssociation string `json:"author_association"`
	CreatedAt         string `json:"created_at"`
	UpdatedAt         string `json:"updated_at"`
}

func (s *Server) comment(r *http.Request, id int64) (comment, error) {
	var c comment
	var owner, repo string
	var number int64
	var pull bool
	e := s.store.DB.QueryRow(`SELECT c.id,c.body,COALESCE(d.user_login,''),COALESCE(d.created_at,''),COALESCE(d.updated_at,''),r.owner,r.name,i.number,0 FROM issue_comments c JOIN issues i ON i.id=c.issue_id JOIN repos r ON r.id=i.repo_id LEFT JOIN comment_details d ON d.comment_id=c.id WHERE c.id=? UNION ALL SELECT c.id,c.body,c.user_login,c.created_at,c.updated_at,r.owner,r.name,p.number,1 FROM pull_issue_comments c JOIN pull_requests p ON p.id=c.pull_request_id JOIN repos r ON r.id=p.repo_id WHERE c.id=?`, id, id).Scan(&c.ID, &c.Body, &c.User.Login, &c.CreatedAt, &c.UpdatedAt, &owner, &repo, &number, &pull)
	if e != nil {
		return c, e
	}
	v := issue{Number: number}
	issueURLs(&v, r, owner, repo)
	c.URL = fmt.Sprintf("%s/issues/comments/%d", v.RepositoryURL, id)
	c.IssueURL = v.URL
	if pull {
		_, origin := apiOrigins(r)
		v.HTMLURL = fmt.Sprintf("%s/%s/%s/pull/%d", origin, url.PathEscape(owner), url.PathEscape(repo), number)
	}
	c.HTMLURL = fmt.Sprintf("%s#issuecomment-%d", v.HTMLURL, id)
	c.AuthorAssociation = "OWNER"
	return c, e
}
func (s *Server) comments(w http.ResponseWriter, r *http.Request, id int64, pull bool) {
	db := s.store.DB
	if r.Method == "POST" {
		var in struct {
			Body string `json:"body"`
		}
		if !decode(w, r, &in) {
			return
		}
		if strings.TrimSpace(in.Body) == "" {
			message(w, 422, "Validation Failed")
			return
		}
		tx, e := db.BeginTx(r.Context(), nil)
		if e != nil {
			handleError(w, e)
			return
		}
		defer tx.Rollback()
		var cid int64
		t := now()
		if pull {
			e = tx.QueryRow(`INSERT INTO pull_issue_comments(id,pull_request_id,body,user_login,created_at,updated_at) VALUES((SELECT MAX(COALESCE((SELECT seq FROM sqlite_sequence WHERE name='issue_comments'),0),COALESCE((SELECT seq FROM sqlite_sequence WHERE name='pull_issue_comments'),0))+1),?,?,?,?,?) RETURNING id`, id, in.Body, s.adminUser, t, t).Scan(&cid)
		} else {
			e = tx.QueryRow(`INSERT INTO issue_comments(id,issue_id,body) VALUES((SELECT MAX(COALESCE((SELECT seq FROM sqlite_sequence WHERE name='issue_comments'),0),COALESCE((SELECT seq FROM sqlite_sequence WHERE name='pull_issue_comments'),0))+1),?,?) RETURNING id`, id, in.Body).Scan(&cid)
		}
		if e == nil && !pull {
			_, e = tx.Exec(`UPDATE comment_details SET user_login=COALESCE(NULLIF(?,''),user_login),created_at=?,updated_at=? WHERE comment_id=?`, s.adminUser, t, t, cid)
		}
		if e == nil {
			if pull {
				_, e = tx.Exec(`UPDATE pull_request_details SET updated_at=? WHERE pull_request_id=?`, t, id)
			} else {
				_, e = tx.Exec(`UPDATE issue_details SET updated_at=? WHERE issue_id=?`, t, id)
			}
		}
		if e == nil {
			e = tx.Commit()
		}
		if e != nil {
			handleError(w, e)
			return
		}
		c, e := s.comment(r, cid)
		if e != nil {
			handleError(w, e)
			return
		}
		reply(w, 201, c)
		return
	}
	if r.Method != "GET" {
		message(w, 404, "Not Found")
		return
	}
	query := `SELECT id FROM issue_comments WHERE issue_id=? ORDER BY id`
	if pull {
		query = `SELECT id FROM pull_issue_comments WHERE pull_request_id=? ORDER BY id`
	}
	list, e := ids(db, query, id)
	if e != nil {
		handleError(w, e)
		return
	}
	out := []comment{}
	for _, cid := range paginate(w, r, list) {
		c, e := s.comment(r, cid)
		if e != nil {
			handleError(w, e)
			return
		}
		out = append(out, c)
	}
	reply(w, 200, out)
}
func (s *Server) commentByID(w http.ResponseWriter, r *http.Request, repo int64, raw string) {
	db := s.store.DB
	id, e := strconv.ParseInt(raw, 10, 64)
	if e != nil {
		message(w, 404, "Not Found")
		return
	}
	var issueID int64
	var pull bool
	e = db.QueryRow(`SELECT c.issue_id,0 FROM issue_comments c JOIN issues i ON i.id=c.issue_id WHERE c.id=? AND i.repo_id=? UNION ALL SELECT c.pull_request_id,1 FROM pull_issue_comments c JOIN pull_requests p ON p.id=c.pull_request_id WHERE c.id=? AND p.repo_id=?`, id, repo, id, repo).Scan(&issueID, &pull)
	if e != nil {
		handleError(w, e)
		return
	}
	switch r.Method {
	case "DELETE":
		tx, e := db.BeginTx(r.Context(), nil)
		if e != nil {
			handleError(w, e)
			return
		}
		defer tx.Rollback()
		table := "issue_comments"
		if pull {
			table = "pull_issue_comments"
		}
		res, e := tx.Exec(`DELETE FROM `+table+` WHERE id=?`, id)
		if e == nil {
			n, _ := res.RowsAffected()
			if n == 0 {
				message(w, 404, "Not Found")
				return
			}
		}
		if e == nil {
			if pull {
				_, e = tx.Exec(`UPDATE pull_request_details SET updated_at=? WHERE pull_request_id=?`, now(), issueID)
			} else {
				_, e = tx.Exec(`UPDATE issue_details SET updated_at=? WHERE issue_id=?`, now(), issueID)
			}
		}
		if e == nil {
			e = tx.Commit()
		}
		if e != nil {
			handleError(w, e)
			return
		}
		w.WriteHeader(204)
	case "PATCH":
		var in struct {
			Body string `json:"body"`
		}
		if !decode(w, r, &in) {
			return
		}
		if strings.TrimSpace(in.Body) == "" {
			message(w, 422, "Validation Failed")
			return
		}
		tx, e := db.BeginTx(r.Context(), nil)
		if e != nil {
			handleError(w, e)
			return
		}
		defer tx.Rollback()
		table := "issue_comments"
		if pull {
			table = "pull_issue_comments"
		}
		res, e := tx.Exec(`UPDATE `+table+` SET body=? WHERE id=?`, in.Body, id)
		if e == nil {
			n, _ := res.RowsAffected()
			if n == 0 {
				message(w, 404, "Not Found")
				return
			}
		}
		t := now()
		if e == nil {
			if pull {
				_, e = tx.Exec(`UPDATE pull_issue_comments SET updated_at=? WHERE id=?`, t, id)
			} else {
				_, e = tx.Exec(`INSERT INTO comment_details VALUES(?,?,?,?) ON CONFLICT(comment_id) DO UPDATE SET updated_at=excluded.updated_at`, id, s.adminUser, t, t)
			}
		}
		if e == nil {
			if pull {
				_, e = tx.Exec(`UPDATE pull_request_details SET updated_at=? WHERE pull_request_id=?`, t, issueID)
			} else {
				_, e = tx.Exec(`UPDATE issue_details SET updated_at=? WHERE issue_id=?`, t, issueID)
			}
		}
		if e == nil {
			e = tx.Commit()
		}
		if e != nil {
			handleError(w, e)
			return
		}
		c, e := s.comment(r, id)
		if e != nil {
			handleError(w, e)
			return
		}
		reply(w, 200, c)
	default:
		message(w, 404, "Not Found")
	}
}
func (s *Server) dependencies(w http.ResponseWriter, r *http.Request, id int64, p []string) {
	db := s.store.DB
	if len(p) == 2 && p[0] == "blocked_by" && r.Method == "DELETE" {
		blocker, e := strconv.ParseInt(p[1], 10, 64)
		if e != nil {
			message(w, 404, "Not Found")
			return
		}
		res, e := db.Exec(`DELETE FROM issue_dependencies WHERE issue_id=? AND depends_on_id=?`, id, blocker)
		if e != nil {
			handleError(w, e)
			return
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			message(w, 404, "Not Found")
			return
		}
		w.WriteHeader(204)
		return
	}
	if len(p) != 1 || (p[0] != "blocked_by" && p[0] != "blocking") {
		message(w, 404, "Not Found")
		return
	}
	if r.Method == "POST" && p[0] == "blocked_by" {
		var in struct {
			IssueID int64 `json:"issue_id"`
		}
		if !decode(w, r, &in) {
			return
		}
		if in.IssueID == id || in.IssueID < 1 {
			message(w, 422, "Validation Failed")
			return
		}
		tx, e := db.BeginTx(r.Context(), nil)
		if e != nil {
			handleError(w, e)
			return
		}
		defer tx.Rollback()
		_, e = tx.Exec(`UPDATE issues SET title=title WHERE id=?`, id)
		var exists, cycle int
		if e == nil {
			e = tx.QueryRow(`SELECT 1 FROM issues WHERE id=? AND NOT EXISTS (SELECT 1 FROM pull_requests WHERE id=?)`, in.IssueID, in.IssueID).Scan(&exists)
		}
		if e == nil {
			e = tx.QueryRow(`WITH RECURSIVE blockers(id) AS (SELECT ? UNION SELECT d.depends_on_id FROM issue_dependencies d JOIN blockers b ON d.issue_id=b.id) SELECT count(*) FROM blockers WHERE id=?`, in.IssueID, id).Scan(&cycle)
		}
		if e == nil && cycle > 0 {
			message(w, 422, "Validation Failed")
			return
		}
		if e == nil {
			_, e = tx.Exec(`INSERT INTO issue_dependencies(issue_id,depends_on_id) VALUES(?,?)`, id, in.IssueID)
		}
		if e == nil {
			e = tx.Commit()
		}
		if e != nil {
			if e == sql.ErrNoRows {
				message(w, 422, "Validation Failed")
			} else {
				handleError(w, e)
			}
			return
		}
		v, e := s.issue(r, in.IssueID)
		if e != nil {
			handleError(w, e)
			return
		}
		reply(w, 201, v)
		return
	}
	if r.Method != "GET" {
		message(w, 404, "Not Found")
		return
	}
	q := `SELECT depends_on_id FROM issue_dependencies WHERE issue_id=? ORDER BY depends_on_id`
	if p[0] == "blocking" {
		q = `SELECT issue_id FROM issue_dependencies WHERE depends_on_id=? ORDER BY issue_id`
	}
	list, e := ids(db, q, id)
	if e != nil {
		handleError(w, e)
		return
	}
	vs, e := s.issueList(r, paginate(w, r, list))
	if e != nil {
		handleError(w, e)
		return
	}
	reply(w, 200, vs)
}
func (s *Server) subIssues(w http.ResponseWriter, r *http.Request, id int64) {
	db := s.store.DB
	if r.Method == "POST" {
		var in struct {
			SubIssueID int64 `json:"sub_issue_id"`
		}
		if !decode(w, r, &in) {
			return
		}
		if in.SubIssueID == id || in.SubIssueID < 1 {
			message(w, 422, "Validation Failed")
			return
		}
		tx, e := db.BeginTx(r.Context(), nil)
		if e != nil {
			handleError(w, e)
			return
		}
		defer tx.Rollback()
		var found int
		_, e = tx.Exec(`UPDATE issues SET title=title WHERE id=?`, id)
		if e == nil {
			e = tx.QueryRow(`WITH RECURSIVE ancestors(id) AS (SELECT ? UNION SELECT s.parent_id FROM sub_issues s JOIN ancestors a ON s.child_id=a.id) SELECT count(*) FROM ancestors WHERE id=?`, id, in.SubIssueID).Scan(&found)
		}
		if e == nil && found > 0 {
			message(w, 422, "Validation Failed")
			return
		}
		if e == nil {
			var valid int
			e = tx.QueryRow(`SELECT 1 FROM issues WHERE id=? AND NOT EXISTS (SELECT 1 FROM pull_requests WHERE id=?)`, in.SubIssueID, in.SubIssueID).Scan(&valid)
		}
		if e == sql.ErrNoRows {
			message(w, 422, "Validation Failed")
			return
		}
		if e == nil {
			var res sql.Result
			res, e = tx.Exec(`INSERT INTO sub_issues(parent_id,child_id) SELECT ?,? WHERE NOT EXISTS (SELECT 1 FROM sub_issues WHERE child_id=?)`, id, in.SubIssueID, in.SubIssueID)
			if e == nil {
				n, _ := res.RowsAffected()
				if n == 0 {
					message(w, 422, "Validation Failed")
					return
				}
			}
		}
		if e == nil {
			e = tx.Commit()
		}
		if e != nil {
			handleError(w, e)
			return
		}
		v, e := s.issue(r, in.SubIssueID)
		if e != nil {
			handleError(w, e)
			return
		}
		reply(w, 201, v)
		return
	}
	if r.Method != "GET" {
		message(w, 404, "Not Found")
		return
	}
	list, e := ids(db, `SELECT child_id FROM sub_issues WHERE parent_id=? ORDER BY child_id`, id)
	if e != nil {
		handleError(w, e)
		return
	}
	vs, e := s.issueList(r, paginate(w, r, list))
	if e != nil {
		handleError(w, e)
		return
	}
	reply(w, 200, vs)
}

type searchPull struct {
	issue
	PullRequest map[string]any `json:"pull_request"`
}

func (s *Server) searchPull(r *http.Request, id int64) (searchPull, error) {
	var p searchPull
	var owner, repo string
	e := s.store.DB.QueryRow(`SELECT p.id,p.number,p.title,p.body,p.state,d.user_login,d.created_at,d.updated_at,d.closed_at,r.owner,r.name,(SELECT count(*) FROM pull_issue_comments c WHERE c.pull_request_id=p.id) FROM pull_requests p JOIN pull_request_details d ON d.pull_request_id=p.id JOIN repos r ON r.id=p.repo_id WHERE p.id=?`, id).Scan(&p.ID, &p.Number, &p.Title, &p.Body, &p.State, &p.User.Login, &p.CreatedAt, &p.UpdatedAt, &p.ClosedAt, &owner, &repo, &p.Comments)
	if e != nil {
		return p, e
	}
	p.Labels, e = labels(s.store.DB, `SELECT l.id,l.name,l.color,l.description FROM labels l JOIN pull_request_labels pl ON pl.label_id=l.id WHERE pl.pull_request_id=? ORDER BY l.id`, id)
	if e != nil {
		return p, e
	}
	e = s.store.DB.QueryRow(`SELECT state_reason FROM pull_issue_details WHERE pull_request_id=?`, id).Scan(&p.StateReason)
	if e != nil && e != sql.ErrNoRows {
		return p, e
	}
	p.Assignees = []user{}
	rows, e := s.store.DB.Query(`SELECT login FROM pull_issue_assignees WHERE pull_request_id=? ORDER BY login`, id)
	if e != nil {
		return p, e
	}
	for rows.Next() {
		var u user
		if e = rows.Scan(&u.Login); e != nil {
			break
		}
		p.Assignees = append(p.Assignees, u)
	}
	if e == nil {
		e = rows.Err()
	}
	rows.Close()
	if e != nil {
		return p, e
	}
	if len(p.Assignees) > 0 {
		p.Assignee = &p.Assignees[0]
	}
	p.AuthorAssociation = "OWNER"
	p.Dependencies = map[string]int{"blocked_by": 0, "total_blocked_by": 0, "blocking": 0, "total_blocking": 0}
	p.SubIssues = map[string]int{"total": 0, "completed": 0, "percent_completed": 0}
	issueURLs(&p.issue, r, owner, repo)
	setLabelURLs(p.Labels, p.RepositoryURL)
	pullURL := fmt.Sprintf("%s/pulls/%d", p.RepositoryURL, p.Number)
	_, origin := apiOrigins(r)
	htmlURL := fmt.Sprintf("%s/%s/%s/pull/%d", origin, url.PathEscape(owner), url.PathEscape(repo), p.Number)
	p.HTMLURL = htmlURL
	p.PullRequest = map[string]any{"url": pullURL, "html_url": htmlURL, "diff_url": htmlURL + ".diff", "patch_url": htmlURL + ".patch", "merged_at": nil}
	return p, e
}
func searchWords(q string) []string {
	var out []string
	var b strings.Builder
	quoted := false
	for _, c := range q {
		switch {
		case c == '"':
			quoted = !quoted
		case (c == ' ' || c == '\t' || c == '\n') && !quoted:
			if b.Len() > 0 {
				out = append(out, b.String())
				b.Reset()
			}
		default:
			b.WriteRune(c)
		}
	}
	if b.Len() > 0 {
		out = append(out, b.String())
	}
	return out
}
func (s *Server) searchIssues(w http.ResponseWriter, r *http.Request) {
	db := s.store.DB
	q := r.URL.Query().Get("q")
	var repo, state, kind string
	var labs, terms []string
	for _, word := range searchWords(q) {
		switch {
		case strings.HasPrefix(word, "repo:"):
			repo = strings.TrimPrefix(word, "repo:")
		case word == "is:issue":
			kind = "issue"
		case word == "is:pr":
			kind = "pr"
		case word == "is:open":
			state = "open"
		case word == "is:closed":
			state = "closed"
		case strings.HasPrefix(word, "label:"):
			labs = append(labs, strings.Trim(strings.TrimPrefix(word, "label:"), "\""))
		default:
			terms = append(terms, word)
		}
	}
	query := `SELECT i.id FROM issues i JOIN repos r ON r.id=i.repo_id WHERE 1=1`
	args := []any{}
	if repo != "" {
		query += ` AND (r.owner || '/' || r.name)=? COLLATE NOCASE`
		args = append(args, repo)
	}
	if state != "" {
		query += ` AND i.state=?`
		args = append(args, state)
	}
	for _, l := range labs {
		query += ` AND EXISTS(SELECT 1 FROM issue_labels il JOIN labels l ON l.id=il.label_id WHERE il.issue_id=i.id AND l.name=? COLLATE NOCASE)`
		args = append(args, l)
	}
	for _, t := range terms {
		query += ` AND (instr(lower(i.title),lower(?))>0 OR instr(lower(i.body),lower(?))>0)`
		args = append(args, t, t)
	}

	type searchRef struct {
		id   int64
		pull bool
	}
	refs := []searchRef{}
	if kind != "pr" {
		list, e := ids(db, query, args...)
		if e != nil {
			handleError(w, e)
			return
		}
		for _, id := range list {
			refs = append(refs, searchRef{id: id})
		}
	}
	if kind != "issue" {
		pq := `SELECT p.id FROM pull_requests p JOIN repos r ON r.id=p.repo_id WHERE 1=1`
		pa := []any{}
		if repo != "" {
			pq += ` AND (r.owner || '/' || r.name)=? COLLATE NOCASE`
			pa = append(pa, repo)
		}
		if state != "" {
			pq += ` AND p.state=?`
			pa = append(pa, state)
		}
		for _, l := range labs {
			pq += ` AND EXISTS(SELECT 1 FROM pull_request_labels pl JOIN labels l ON l.id=pl.label_id WHERE pl.pull_request_id=p.id AND l.name=? COLLATE NOCASE)`
			pa = append(pa, l)
		}
		for _, t := range terms {
			pq += ` AND (instr(lower(p.title),lower(?))>0 OR instr(lower(p.body),lower(?))>0)`
			pa = append(pa, t, t)
		}
		list, e := ids(db, pq, pa...)
		if e != nil {
			handleError(w, e)
			return
		}
		for _, id := range list {
			refs = append(refs, searchRef{id: id, pull: true})
		}
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].id == refs[j].id {
			return !refs[i].pull && refs[j].pull
		}
		return refs[i].id > refs[j].id
	})
	total := len(refs)
	out := []any{}
	for _, ref := range paginate(w, r, refs) {
		if ref.pull {
			v, e := s.searchPull(r, ref.id)
			if e != nil {
				handleError(w, e)
				return
			}
			out = append(out, v)
		} else {
			v, e := s.issue(r, ref.id)
			if e != nil {
				handleError(w, e)
				return
			}
			out = append(out, v)
		}
	}
	reply(w, 200, map[string]any{"total_count": total, "incomplete_results": false, "items": out})
}
