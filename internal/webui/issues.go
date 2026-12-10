package webui

import (
	"database/sql"
	"encoding/json"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const perPage = 25

type labelView struct {
	Name, Color, Description, URL string
}

type labelOption struct {
	labelView
	Checked bool
}

// threadSpec names the tables behind issues or pull requests.
type threadSpec struct {
	Kind, Table, Details, Key, LabelTable, CommentTable, AssigneeTable string
}

var (
	issueSpec = threadSpec{"issues", "issues", "issue_details", "issue_id", "issue_labels", "issue_comments", "issue_assignees"}
	pullSpec  = threadSpec{"pull", "pull_requests", "pull_request_details", "pull_request_id", "pull_request_labels", "pull_issue_comments", "pull_issue_assignees"}
)

func (h Handler) labelsFor(r *http.Request, id int64, pull bool) ([]labelView, error) {
	q := `SELECT l.name,l.color,l.description FROM labels l JOIN issue_labels x ON x.label_id=l.id WHERE x.issue_id=? ORDER BY l.name COLLATE NOCASE`
	if pull {
		q = `SELECT l.name,l.color,l.description FROM labels l JOIN pull_request_labels x ON x.label_id=l.id WHERE x.pull_request_id=? ORDER BY l.name COLLATE NOCASE`
	}
	rows, err := h.Store.DB.QueryContext(r.Context(), q, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []labelView
	for rows.Next() {
		var l labelView
		if err = rows.Scan(&l.Name, &l.Color, &l.Description); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (h Handler) repoLabels(r *http.Request, repoID int64) ([]labelView, error) {
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT name,color,description FROM labels WHERE repo_id=? ORDER BY name COLLATE NOCASE`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []labelView
	for rows.Next() {
		var l labelView
		if err = rows.Scan(&l.Name, &l.Color, &l.Description); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

type listRow struct {
	ID, Number                                         int64
	Title, State, Reason, Author, Created, Closed, URL string
	Comments                                           int
	Labels                                             []labelView
	Blockers, SubTotal, SubDone                        int
	Merged, Draft                                      bool
	HeadRef, BaseRef, Checks                           string
	Icon, IconClass                                    string
}

type sortOption struct {
	Name, URL string
	Active    bool
}

type listData struct {
	Kind, Query, State          string
	OpenCount, ClosedCount      int
	OpenURL, ClosedURL          string
	Rows                        []listRow
	Page, Pages                 int
	PrevURL, NextURL, ClearURL  string
	Labels                      []labelView
	Sorts                       []sortOption
	Filtered                    bool
	NoLabelURL, DefaultQueryStr string
}

// listQuery reads q, falling back to the older state= and label= parameters.
func listQuery(r *http.Request, kind string) (string, error) {
	def := "is:issue is:open"
	if kind == "pull" {
		def = "is:pr is:open"
	}
	values := r.URL.Query()
	q, has := values["q"]
	query := def
	if has {
		query = strings.TrimSpace(q[0])
	}
	if state := values.Get("state"); state != "" {
		switch state {
		case "open", "closed":
			query = with(query, []string{"is:open", "is:closed", "is:merged", "is:unmerged"}, "is:"+state)
		case "all":
			query = with(query, []string{"is:open", "is:closed", "is:merged", "is:unmerged"})
		default:
			return "", errInvalidState
		}
	}
	if label := values.Get("label"); label != "" {
		query = with(query, nil, qualifier("label", label))
	}
	return query, nil
}

// filterSQL renders the non-state filters of q against alias t (thread) and d (details).
func filterSQL(spec threadSpec, q searchQuery) (string, []any) {
	var b strings.Builder
	var args []any
	for _, l := range q.Labels {
		b.WriteString(` AND EXISTS(SELECT 1 FROM ` + spec.LabelTable + ` x JOIN labels l ON l.id=x.label_id WHERE x.` + spec.Key + `=t.id AND l.name=? COLLATE NOCASE)`)
		args = append(args, l)
	}
	for _, l := range q.NotLabels {
		b.WriteString(` AND NOT EXISTS(SELECT 1 FROM ` + spec.LabelTable + ` x JOIN labels l ON l.id=x.label_id WHERE x.` + spec.Key + `=t.id AND l.name=? COLLATE NOCASE)`)
		args = append(args, l)
	}
	if q.NoLabel {
		b.WriteString(` AND NOT EXISTS(SELECT 1 FROM ` + spec.LabelTable + ` x WHERE x.` + spec.Key + `=t.id)`)
	}
	if q.Author != "" {
		b.WriteString(` AND d.user_login=? COLLATE NOCASE`)
		args = append(args, q.Author)
	}
	if q.Assignee != "" {
		b.WriteString(` AND EXISTS(SELECT 1 FROM ` + spec.AssigneeTable + ` a WHERE a.` + spec.Key + `=t.id AND a.login=? COLLATE NOCASE)`)
		args = append(args, q.Assignee)
	}
	if q.NoAssignee {
		b.WriteString(` AND NOT EXISTS(SELECT 1 FROM ` + spec.AssigneeTable + ` a WHERE a.` + spec.Key + `=t.id)`)
	}
	for _, w := range q.Words {
		w = strings.TrimPrefix(w, "#")
		if w == "" {
			continue
		}
		b.WriteString(` AND (t.title LIKE ? ESCAPE '\' OR t.body LIKE ? ESCAPE '\' OR CAST(t.number AS TEXT)=?)`)
		args = append(args, likePattern(w), likePattern(w), w)
	}
	return b.String(), args
}

func stateSQL(spec threadSpec, state string) string {
	switch state {
	case "open":
		return ` AND t.state='open'`
	case "closed":
		return ` AND t.state='closed'`
	case "merged":
		if spec.Kind == "pull" {
			return ` AND d.merged=1`
		}
		return ` AND 0`
	case "unmerged":
		if spec.Kind == "pull" {
			return ` AND t.state='closed' AND COALESCE(d.merged,0)=0`
		}
	}
	return ""
}

var sortSQL = map[string]string{
	"created-desc":  `t.number DESC`,
	"created-asc":   `t.number ASC`,
	"updated-desc":  `COALESCE(d.updated_at,'') DESC, t.number DESC`,
	"updated-asc":   `COALESCE(d.updated_at,'') ASC, t.number ASC`,
	"comments-desc": `comments DESC, t.number DESC`,
}

func (h Handler) list(w http.ResponseWriter, r *http.Request, c *repoContext, spec threadSpec) error {
	query, err := listQuery(r, spec.Kind)
	if err != nil {
		return err
	}
	q := parseQuery(query)
	listPath := c.Base + "/issues"
	title := "Issues"
	defQuery := "is:issue is:open"
	if spec.Kind == "pull" {
		listPath = c.Base + "/pulls"
		title = "Pull requests"
		defQuery = "is:pr is:open"
	}
	link := func(q string) string { return listPath + "?q=" + url.QueryEscape(q) }
	d := listData{Kind: spec.Kind, Query: query, State: q.State, DefaultQueryStr: defQuery}
	d.Filtered = query != defQuery
	d.ClearURL = listPath
	states := []string{"is:open", "is:closed", "is:merged", "is:unmerged"}
	d.OpenURL = link(with(query, states, "is:open"))
	d.ClosedURL = link(with(query, states, "is:closed"))
	d.NoLabelURL = link(with(query, []string{"label", "no:label"}, "no:label"))
	filters, args := filterSQL(spec, q)
	from := ` FROM ` + spec.Table + ` t LEFT JOIN ` + spec.Details + ` d ON d.` + spec.Key + `=t.id WHERE t.repo_id=?`
	base := append([]any{c.Repo.ID}, args...)
	if err = h.Store.DB.QueryRowContext(r.Context(), `SELECT COALESCE(SUM(t.state='open'),0),COALESCE(SUM(t.state='closed'),0)`+from+filters, base...).Scan(&d.OpenCount, &d.ClosedCount); err != nil {
		return err
	}
	var total int
	if err = h.Store.DB.QueryRowContext(r.Context(), `SELECT count(*)`+from+filters+stateSQL(spec, q.State), base...).Scan(&total); err != nil {
		return err
	}
	d.Page, _ = strconv.Atoi(r.URL.Query().Get("page"))
	if d.Page < 1 {
		d.Page = 1
	}
	d.Pages = (total + perPage - 1) / perPage
	extra := `(SELECT count(*) FROM issue_dependencies x JOIN issues b ON b.id=x.depends_on_id WHERE x.issue_id=t.id AND b.state='open'),(SELECT count(*) FROM sub_issues s WHERE s.parent_id=t.id),(SELECT count(*) FROM sub_issues s JOIN issues c ON c.id=s.child_id WHERE s.parent_id=t.id AND c.state='closed'),0,0,'',''`
	if spec.Kind == "pull" {
		extra = `0,0,0,COALESCE(d.merged,0),COALESCE(d.draft,0),COALESCE(d.head_ref,''),COALESCE(d.base_ref,'')`
	}
	reason := `COALESCE(d.state_reason,'')`
	if spec.Kind == "pull" {
		reason = `''`
	}
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT t.id,t.number,t.title,t.state,`+reason+`,COALESCE(d.user_login,''),COALESCE(d.created_at,''),COALESCE(d.closed_at,''),(SELECT count(*) FROM `+spec.CommentTable+` c WHERE c.`+spec.Key+`=t.id) AS comments,`+extra+from+filters+stateSQL(spec, q.State)+` ORDER BY `+sortSQL[q.Sort]+` LIMIT ? OFFSET ?`, append(base, perPage, (d.Page-1)*perPage)...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var x listRow
		if err = rows.Scan(&x.ID, &x.Number, &x.Title, &x.State, &x.Reason, &x.Author, &x.Created, &x.Closed, &x.Comments, &x.Blockers, &x.SubTotal, &x.SubDone, &x.Merged, &x.Draft, &x.HeadRef, &x.BaseRef); err != nil {
			break
		}
		x.URL = c.Base + "/" + spec.Kind + "/" + itoa(x.Number)
		x.Icon, x.IconClass, _ = stateIcon(spec.Kind, x.State, x.Reason, x.Merged, x.Draft)
		d.Rows = append(d.Rows, x)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	for i := range d.Rows {
		x := &d.Rows[i]
		if x.Labels, err = h.labelsFor(r, x.ID, spec.Kind == "pull"); err != nil {
			return err
		}
		for j := range x.Labels {
			x.Labels[j].URL = link(with(query, []string{"label:" + x.Labels[j].Name, "no:label"}, qualifier("label", x.Labels[j].Name)))
		}
		if spec.Kind == "pull" {
			sha, err := h.Backend.HeadSHA(r, c.Repo, x.Number)
			if err != nil {
				return err
			}
			checks, err := h.checks(r, c.Repo.ID, sha)
			if err != nil {
				return err
			}
			x.Checks = checkSummary(checks).State
		}
	}
	page := func(p int) string {
		v := url.Values{"q": {query}, "page": {strconv.Itoa(p)}}
		return listPath + "?" + v.Encode()
	}
	if d.Page > 1 {
		d.PrevURL = page(d.Page - 1)
	}
	if d.Page < d.Pages {
		d.NextURL = page(d.Page + 1)
	}
	if d.Labels, err = h.repoLabels(r, c.Repo.ID); err != nil {
		return err
	}
	for i := range d.Labels {
		d.Labels[i].URL = link(with(query, []string{"label:" + d.Labels[i].Name, "no:label"}, qualifier("label", d.Labels[i].Name)))
	}
	for _, s := range []struct{ key, name string }{{"created-desc", "Newest"}, {"created-asc", "Oldest"}, {"comments-desc", "Most commented"}, {"updated-desc", "Recently updated"}, {"updated-asc", "Least recently updated"}} {
		add := "sort:" + s.key
		if s.key == "created-desc" {
			add = ""
		}
		d.Sorts = append(d.Sorts, sortOption{s.name, link(with(query, []string{"sort"}, add)), q.Sort == s.key})
	}
	tab := "issues"
	if spec.Kind == "pull" {
		tab = "pulls"
	}
	return h.render(w, r, "list", layout{Title: title + " · " + c.Owner + "/" + c.Name, Repo: c, Tab: tab, Data: d})
}

func (h Handler) issueList(w http.ResponseWriter, r *http.Request, c *repoContext) error {
	return h.list(w, r, c, issueSpec)
}

func (h Handler) pullList(w http.ResponseWriter, r *http.Request, c *repoContext) error {
	return h.list(w, r, c, pullSpec)
}

type relRef struct {
	Repo, Title, State, Reason, URL, Kind string
	Icon, IconClass                       string
	Number                                int64
	SameRepo, Merged                      bool
}

type timelineItem struct {
	Kind, Author, Created, Updated, State, Reason, Body string
	ID                                                  int64
	BodyHTML                                            template.HTML
	Inline                                              []inlineComment
	Edited, Editable                                    bool
}

type inlineComment struct {
	Path, Author, Created string
	Line                  int64
	BodyHTML              template.HTML
}

type threadData struct {
	Kind, Tab                                     string
	ID, Number                                    int64
	Title, State, Reason, Author, Created, Closed string
	Body                                          string
	BodyHTML                                      template.HTML
	Labels                                        []labelView
	Assignees                                     []string
	Timeline                                      []timelineItem
	Comments                                      int
	RepoLabels                                    []labelOption
	Parent                                        *relRef
	Subs, BlockedBy, Blocking, Linked             []relRef
	SubDone, OpenBlockers                         int
	ActionURL, ThreadURL, Viewer                  string
	Pull                                          Pull
	Checks                                        []checkView
	CheckState                                    checkState
	Files                                         []fileView
	FilesUnavailable                              bool
	Additions, Deletions, FileCount, ReviewCount  int
	MergedAt                                      string
	Icon, IconClass, StateLabel                   string
}

func (h Handler) relations(r *http.Request, c *repoContext, q string, id int64) ([]relRef, error) {
	rows, err := h.Store.DB.QueryContext(r.Context(), q, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []relRef
	for rows.Next() {
		var x relRef
		var owner, name string
		if err = rows.Scan(&owner, &name, &x.Number, &x.Title, &x.State, &x.Reason); err != nil {
			return nil, err
		}
		x.Repo = owner + "/" + name
		x.SameRepo = strings.EqualFold(owner, c.Owner) && strings.EqualFold(name, c.Name)
		x.URL = "/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/issues/" + itoa(x.Number)
		x.Kind = "issue"
		x.Icon, x.IconClass, _ = stateIcon("issues", x.State, x.Reason, false, false)
		out = append(out, x)
	}
	return out, rows.Err()
}

const relSelect = `SELECT r.owner,r.name,i.number,i.title,i.state,COALESCE(dd.state_reason,'') FROM `

func (h Handler) issuePage(w http.ResponseWriter, r *http.Request, c *repoContext, n int64) error {
	d := threadData{Kind: "issues", Number: n, Viewer: h.viewer(c)}
	var updated string
	err := h.Store.DB.QueryRowContext(r.Context(), `SELECT i.id,i.title,i.body,i.state,COALESCE(d.state_reason,''),COALESCE(d.user_login,''),COALESCE(d.created_at,''),COALESCE(d.updated_at,''),COALESCE(d.closed_at,'') FROM issues i LEFT JOIN issue_details d ON d.issue_id=i.id WHERE i.repo_id=? AND i.number=?`, c.Repo.ID, n).Scan(&d.ID, &d.Title, &d.Body, &d.State, &d.Reason, &d.Author, &d.Created, &updated, &d.Closed)
	if err == sql.ErrNoRows {
		// GitHub serves /issues/N for pull requests too, then redirects.
		var exists int
		if h.Store.DB.QueryRowContext(r.Context(), `SELECT 1 FROM pull_requests WHERE repo_id=? AND number=?`, c.Repo.ID, n).Scan(&exists) == nil {
			return redirect(w, r, c.Base+"/pull/"+itoa(n))
		}
	}
	if err != nil {
		return err
	}
	d.ThreadURL = c.Base + "/issues/" + itoa(n)
	d.ActionURL = d.ThreadURL
	d.BodyHTML = markdown(c.Base, d.Body)
	if d.Labels, err = h.labelsFor(r, d.ID, false); err != nil {
		return err
	}
	linkLabels(d.Labels, c.Base+"/issues", "is:issue is:open")
	d.Icon, d.IconClass, d.StateLabel = stateIcon("issues", d.State, d.Reason, false, false)
	if d.Assignees, err = h.strings(r, `SELECT login FROM issue_assignees WHERE issue_id=? ORDER BY login`, d.ID); err != nil {
		return err
	}
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT c.id,c.body,COALESCE(d.user_login,''),COALESCE(d.created_at,''),COALESCE(d.updated_at,'') FROM issue_comments c LEFT JOIN comment_details d ON d.comment_id=c.id WHERE c.issue_id=? ORDER BY c.id`, d.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		x := timelineItem{Kind: "comment", Editable: true}
		if err = rows.Scan(&x.ID, &x.Body, &x.Author, &x.Created, &x.Updated); err != nil {
			break
		}
		x.Edited = x.Updated != "" && x.Updated != x.Created
		x.BodyHTML = markdown(c.Base, x.Body)
		d.Timeline = append(d.Timeline, x)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	d.Comments = len(d.Timeline)
	if d.State == "closed" && d.Closed != "" {
		d.Timeline = append(d.Timeline, timelineItem{Kind: "closed", Created: d.Closed, Reason: d.Reason})
	}
	sortTimeline(d.Timeline)
	if d.BlockedBy, err = h.relations(r, c, relSelect+`issue_dependencies x JOIN issues i ON i.id=x.depends_on_id JOIN repos r ON r.id=i.repo_id LEFT JOIN issue_details dd ON dd.issue_id=i.id WHERE x.issue_id=? ORDER BY r.owner,r.name,i.number`, d.ID); err != nil {
		return err
	}
	for _, b := range d.BlockedBy {
		if b.State == "open" {
			d.OpenBlockers++
		}
	}
	if d.Blocking, err = h.relations(r, c, relSelect+`issue_dependencies x JOIN issues i ON i.id=x.issue_id JOIN repos r ON r.id=i.repo_id LEFT JOIN issue_details dd ON dd.issue_id=i.id WHERE x.depends_on_id=? ORDER BY r.owner,r.name,i.number`, d.ID); err != nil {
		return err
	}
	if d.Subs, err = h.relations(r, c, relSelect+`sub_issues x JOIN issues i ON i.id=x.child_id JOIN repos r ON r.id=i.repo_id LEFT JOIN issue_details dd ON dd.issue_id=i.id WHERE x.parent_id=? ORDER BY r.owner,r.name,i.number`, d.ID); err != nil {
		return err
	}
	for _, s := range d.Subs {
		if s.State == "closed" {
			d.SubDone++
		}
	}
	parents, err := h.relations(r, c, relSelect+`sub_issues x JOIN issues i ON i.id=x.parent_id JOIN repos r ON r.id=i.repo_id LEFT JOIN issue_details dd ON dd.issue_id=i.id WHERE x.child_id=?`, d.ID)
	if err != nil {
		return err
	}
	if len(parents) > 0 {
		d.Parent = &parents[0]
	}
	if d.Linked, err = h.linkedPulls(r, c, n); err != nil {
		return err
	}
	if d.RepoLabels, err = h.labelOptions(r, c.Repo.ID, d.Labels); err != nil {
		return err
	}
	return h.render(w, r, "thread", layout{Title: d.Title + " · Issue #" + itoa(n) + " · " + c.Owner + "/" + c.Name, Repo: c, Tab: "issues", Data: d})
}

func (h Handler) viewer(c *repoContext) string {
	if h.Viewer != "" {
		return h.Viewer
	}
	return c.Owner
}

func (h Handler) strings(r *http.Request, q string, args ...any) ([]string, error) {
	rows, err := h.Store.DB.QueryContext(r.Context(), q, args...)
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

func (h Handler) labelOptions(r *http.Request, repoID int64, current []labelView) ([]labelOption, error) {
	all, err := h.repoLabels(r, repoID)
	if err != nil {
		return nil, err
	}
	on := map[string]bool{}
	for _, l := range current {
		on[strings.ToLower(l.Name)] = true
	}
	out := make([]labelOption, 0, len(all))
	for _, l := range all {
		out = append(out, labelOption{l, on[strings.ToLower(l.Name)]})
	}
	return out, nil
}

// linkedPulls finds pull requests whose closing keywords reference issue n.
func (h Handler) linkedPulls(r *http.Request, c *repoContext, n int64) ([]relRef, error) {
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT p.number,p.title,p.state,COALESCE(d.merged,0),p.body FROM pull_requests p LEFT JOIN pull_request_details d ON d.pull_request_id=p.id WHERE p.repo_id=? AND (p.body LIKE ? OR p.title LIKE ?) ORDER BY p.number`, c.Repo.ID, "%#"+itoa(n)+"%", "%#"+itoa(n)+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pattern := regexp.MustCompile(`(?i)\b(?:fix(?:es|ed)?|close[sd]?|resolve[sd]?)\s+#` + itoa(n) + `\b`)
	var out []relRef
	for rows.Next() {
		var x relRef
		var body string
		if err = rows.Scan(&x.Number, &x.Title, &x.State, &x.Merged, &body); err != nil {
			return nil, err
		}
		if !pattern.MatchString(body) && !pattern.MatchString(x.Title) {
			continue
		}
		x.Kind = "pull"
		x.Icon, x.IconClass, _ = stateIcon("pull", x.State, "", x.Merged, false)
		x.SameRepo = true
		x.URL = c.Base + "/pull/" + itoa(x.Number)
		out = append(out, x)
	}
	return out, rows.Err()
}

func sortTimeline(items []timelineItem) {
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i].Created, items[j].Created
		if a == "" || b == "" {
			return false
		}
		return a < b
	})
}

type newIssueData struct {
	Labels []labelOption
	Title  string
	Body   string
	Viewer string
}

func (h Handler) newIssue(w http.ResponseWriter, r *http.Request, c *repoContext) error {
	if !h.Writable {
		return h.signIn(w, r)
	}
	opts, err := h.labelOptions(r, c.Repo.ID, nil)
	if err != nil {
		return err
	}
	d := newIssueData{Labels: opts, Title: r.URL.Query().Get("title"), Body: r.URL.Query().Get("body"), Viewer: h.viewer(c)}
	return h.render(w, r, "newissue", layout{Title: "New issue · " + c.Owner + "/" + c.Name, Repo: c, Tab: "issues", Data: d})
}

func (h Handler) signIn(w http.ResponseWriter, r *http.Request) error {
	return redirect(w, r, "/-/login?return="+url.QueryEscape(r.URL.RequestURI()))
}

func apiBase(c *repoContext) string {
	return "/repos/" + url.PathEscape(c.Owner) + "/" + url.PathEscape(c.Name)
}

// call performs one REST request and converts any unexpected status to an apiError.
func (h Handler) call(r *http.Request, method, path string, body any, want int) ([]byte, error) {
	status, b := h.Backend.API(r, method, path, body)
	if status == want {
		return b, nil
	}
	var m struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(b, &m)
	if m.Message == "" {
		m.Message = http.StatusText(status)
	}
	if status == http.StatusUnprocessableEntity {
		m.Message += ": check the values you entered (for example, that a label exists or a name is not already taken)."
	}
	if status < 400 {
		status = http.StatusBadGateway
	}
	return nil, apiError{status, m.Message}
}

func (h Handler) createIssue(w http.ResponseWriter, r *http.Request, c *repoContext) error {
	title := strings.TrimSpace(r.PostFormValue("title"))
	if title == "" {
		return apiError{http.StatusUnprocessableEntity, "An issue needs a title."}
	}
	body := map[string]any{"title": title, "body": r.PostFormValue("body")}
	if labels := r.PostForm["label"]; len(labels) > 0 {
		body["labels"] = labels
	}
	b, err := h.call(r, http.MethodPost, apiBase(c)+"/issues", body, http.StatusCreated)
	if err != nil {
		return err
	}
	var v struct {
		Number int64 `json:"number"`
	}
	if err = json.Unmarshal(b, &v); err != nil {
		return err
	}
	return redirect(w, r, c.Base+"/issues/"+itoa(v.Number))
}

// threadID confirms that number n is a thread of the given kind in the repository.
func (h Handler) threadID(r *http.Request, c *repoContext, kind string, n int64) (int64, error) {
	table := "issues"
	if kind == "pull" {
		table = "pull_requests"
	}
	var id int64
	err := h.Store.DB.QueryRowContext(r.Context(), `SELECT id FROM `+table+` WHERE repo_id=? AND number=?`, c.Repo.ID, n).Scan(&id)
	return id, err
}

// threadAction handles comment, close/reopen, edit and label forms on an issue or pull.
func (h Handler) threadAction(w http.ResponseWriter, r *http.Request, c *repoContext, kind string, n int64, action string) error {
	if _, err := h.threadID(r, c, kind, n); err != nil {
		return err
	}
	thread := c.Base + "/" + kind + "/" + itoa(n)
	item := apiBase(c) + "/issues/" + itoa(n)
	switch action {
	case "comment":
		body := r.PostFormValue("body")
		op := r.PostFormValue("op")
		anchor := ""
		if strings.TrimSpace(body) != "" {
			b, err := h.call(r, http.MethodPost, item+"/comments", map[string]string{"body": body}, http.StatusCreated)
			if err != nil {
				return err
			}
			var v struct {
				ID int64 `json:"id"`
			}
			if json.Unmarshal(b, &v) == nil && v.ID > 0 {
				anchor = "#issuecomment-" + itoa(v.ID)
			}
		} else if op == "" || op == "comment" {
			return apiError{http.StatusUnprocessableEntity, "A comment cannot be empty."}
		}
		var patch map[string]any
		switch op {
		case "close":
			patch = map[string]any{"state": "closed", "state_reason": "completed"}
		case "close_not_planned":
			patch = map[string]any{"state": "closed", "state_reason": "not_planned"}
		case "reopen":
			patch = map[string]any{"state": "open", "state_reason": "reopened"}
		}
		if patch != nil {
			if _, err := h.call(r, http.MethodPatch, item, patch, http.StatusOK); err != nil {
				return err
			}
			anchor = "#thread-end"
		}
		return redirect(w, r, thread+anchor)
	case "edit":
		patch := map[string]any{}
		if _, ok := r.PostForm["title"]; ok {
			title := strings.TrimSpace(r.PostFormValue("title"))
			if title == "" {
				return apiError{http.StatusUnprocessableEntity, "A title cannot be empty."}
			}
			patch["title"] = title
		}
		if _, ok := r.PostForm["body"]; ok {
			patch["body"] = r.PostFormValue("body")
		}
		if len(patch) > 0 {
			if _, err := h.call(r, http.MethodPatch, item, patch, http.StatusOK); err != nil {
				return err
			}
		}
		return redirect(w, r, thread)
	case "labels":
		labels := r.PostForm["label"]
		if labels == nil {
			labels = []string{}
		}
		if _, err := h.call(r, http.MethodPatch, item, map[string]any{"labels": labels}, http.StatusOK); err != nil {
			return err
		}
		return redirect(w, r, thread)
	}
	return sql.ErrNoRows
}

// commentAction edits or deletes one issue or pull request comment.
func (h Handler) commentAction(w http.ResponseWriter, r *http.Request, c *repoContext, id int64, action string) error {
	var number int64
	var kind string
	err := h.Store.DB.QueryRowContext(r.Context(), `SELECT i.number,'issues' FROM issue_comments x JOIN issues i ON i.id=x.issue_id WHERE x.id=? AND i.repo_id=? UNION ALL SELECT p.number,'pull' FROM pull_issue_comments x JOIN pull_requests p ON p.id=x.pull_request_id WHERE x.id=? AND p.repo_id=?`, id, c.Repo.ID, id, c.Repo.ID).Scan(&number, &kind)
	if err != nil {
		return err
	}
	path := apiBase(c) + "/issues/comments/" + itoa(id)
	thread := c.Base + "/" + kind + "/" + itoa(number)
	switch action {
	case "edit":
		body := r.PostFormValue("body")
		if strings.TrimSpace(body) == "" {
			return apiError{http.StatusUnprocessableEntity, "A comment cannot be empty."}
		}
		if _, err = h.call(r, http.MethodPatch, path, map[string]string{"body": body}, http.StatusOK); err != nil {
			return err
		}
		return redirect(w, r, thread+"#issuecomment-"+itoa(id))
	case "delete":
		if _, err = h.call(r, http.MethodDelete, path, nil, http.StatusNoContent); err != nil {
			return err
		}
		return redirect(w, r, thread)
	}
	return sql.ErrNoRows
}

// linkLabels points each label chip at the list filtered by that label.
func linkLabels(labels []labelView, listPath, prefix string) {
	for i := range labels {
		labels[i].URL = listPath + "?q=" + url.QueryEscape(prefix+" "+qualifier("label", labels[i].Name))
	}
}
