package webui

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

type checkView struct {
	Name, Status, Conclusion, Icon, Class, Summary, URL, Duration string
}

type checkState struct {
	State                                   string // success, failure, pending, or "" with no checks
	Passed, Failed, Pending, Skipped, Total int
	Title                                   string
}

// checks lists check runs and the latest commit status per context for sha.
func (h Handler) checks(r *http.Request, repoID int64, sha string) ([]checkView, error) {
	if sha == "" {
		return nil, nil
	}
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT c.name,c.status,c.conclusion,c.output_title,c.details_url,COALESCE(c.started_at,''),COALESCE(c.completed_at,''),COALESCE((SELECT w.id FROM workflow_runs w WHERE w.check_run_id=c.id AND w.repo_id=c.repo_id ORDER BY w.id DESC LIMIT 1),0),COALESCE((SELECT r.owner||'/'||r.name FROM repos r WHERE r.id=c.repo_id),'') FROM check_runs c WHERE c.repo_id=? AND c.head_sha=? ORDER BY c.id`, repoID, sha)
	if err != nil {
		return nil, err
	}
	var out []checkView
	for rows.Next() {
		var x checkView
		var started, completed, repo string
		var runID int64
		if err = rows.Scan(&x.Name, &x.Status, &x.Conclusion, &x.Summary, &x.URL, &started, &completed, &runID, &repo); err != nil {
			break
		}
		if runID > 0 {
			owner, name, _ := strings.Cut(repo, "/")
			x.URL = "/" + escapePath(owner) + "/" + escapePath(name) + "/actions/runs/" + itoa(runID)
		} else if !strings.HasPrefix(x.URL, "https://") && !strings.HasPrefix(x.URL, "http://") {
			x.URL = ""
		}
		x.Duration = duration(started, completed)
		classify(&x)
		out = append(out, x)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return nil, err
	}
	rows, err = h.Store.DB.QueryContext(r.Context(), `SELECT s.context,s.state,s.description,s.target_url FROM commit_statuses s WHERE s.repo_id=? AND s.sha=? AND s.id=(SELECT MAX(o.id) FROM commit_statuses o WHERE o.repo_id=s.repo_id AND o.sha=s.sha AND o.context=s.context) ORDER BY s.context`, repoID, sha)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var x checkView
		var state string
		if err = rows.Scan(&x.Name, &state, &x.Summary, &x.URL); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(x.URL, "https://") && !strings.HasPrefix(x.URL, "http://") {
			x.URL = ""
		}
		switch state {
		case "success":
			x.Status, x.Conclusion = "completed", "success"
		case "failure", "error":
			x.Status, x.Conclusion = "completed", "failure"
		default:
			x.Status = "pending"
		}
		classify(&x)
		out = append(out, x)
	}
	return out, rows.Err()
}

func classify(x *checkView) {
	switch {
	case x.Status != "completed":
		x.Icon, x.Class = "dot", "pending"
		if x.Summary == "" {
			x.Summary = titleCase(x.Status)
		}
	case x.Conclusion == "success":
		x.Icon, x.Class = "check", "success"
	case x.Conclusion == "neutral" || x.Conclusion == "skipped" || x.Conclusion == "stale":
		x.Icon, x.Class = "skip", "neutral"
	default:
		x.Icon, x.Class = "x", "failure"
	}
	if x.Summary == "" && x.Conclusion != "" {
		x.Summary = titleCase(x.Conclusion)
	}
}

func checkSummary(checks []checkView) checkState {
	var s checkState
	for _, c := range checks {
		s.Total++
		switch c.Class {
		case "success":
			s.Passed++
		case "failure":
			s.Failed++
		case "pending":
			s.Pending++
		default:
			s.Skipped++
		}
	}
	switch {
	case s.Total == 0:
	case s.Failed > 0:
		s.State, s.Title = "failure", "Some checks were not successful"
	case s.Pending > 0:
		s.State, s.Title = "pending", "Some checks haven't completed yet"
	default:
		s.State, s.Title = "success", "All checks have passed"
	}
	return s
}

type diffLine struct {
	Kind, Old, New, Text string
}

type fileView struct {
	Name, Previous, Status, Anchor string
	Additions, Deletions           int
	Lines                          []diffLine
	Binary                         bool
}

var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

// parsePatch turns `git diff` output into numbered rows, skipping file headers.
func parsePatch(patch string) ([]diffLine, bool) {
	var out []diffLine
	var old, cur int
	started := false
	for _, line := range strings.Split(strings.TrimSuffix(patch, "\n"), "\n") {
		if m := hunkHeader.FindStringSubmatch(line); m != nil {
			started = true
			old, _ = strconv.Atoi(m[1])
			cur, _ = strconv.Atoi(m[2])
			out = append(out, diffLine{Kind: "hunk", Text: line})
			continue
		}
		if line == "[patch truncated]" {
			out = append(out, diffLine{Kind: "note", Text: "Diff truncated"})
			continue
		}
		if !started {
			if strings.HasPrefix(line, "Binary files ") {
				return nil, true
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "+"):
			out = append(out, diffLine{Kind: "add", New: strconv.Itoa(cur), Text: line[1:]})
			cur++
		case strings.HasPrefix(line, "-"):
			out = append(out, diffLine{Kind: "del", Old: strconv.Itoa(old), Text: line[1:]})
			old++
		case strings.HasPrefix(line, `\`):
			out = append(out, diffLine{Kind: "note", Text: strings.TrimSpace(line[1:])})
		default:
			out = append(out, diffLine{Kind: "ctx", Old: strconv.Itoa(old), New: strconv.Itoa(cur), Text: strings.TrimPrefix(line, " ")})
			old++
			cur++
		}
	}
	return out, false
}

func (h Handler) pullPage(w http.ResponseWriter, r *http.Request, c *repoContext, n int64, tab string) error {
	d := threadData{Kind: "pull", Number: n, Tab: tab, Viewer: h.viewer(c)}
	var updated string
	err := h.Store.DB.QueryRowContext(r.Context(), `SELECT p.id,p.title,p.body,p.state,COALESCE(x.state_reason,''),COALESCE(d.user_login,''),COALESCE(d.created_at,''),COALESCE(d.updated_at,''),COALESCE(d.closed_at,''),COALESCE(d.merged_at,'') FROM pull_requests p LEFT JOIN pull_request_details d ON d.pull_request_id=p.id LEFT JOIN pull_issue_details x ON x.pull_request_id=p.id WHERE p.repo_id=? AND p.number=?`, c.Repo.ID, n).Scan(&d.ID, &d.Title, &d.Body, &d.State, &d.Reason, &d.Author, &d.Created, &updated, &d.Closed, &d.MergedAt)
	if err != nil {
		return err
	}
	d.ThreadURL = c.Base + "/pull/" + itoa(n)
	d.ActionURL = d.ThreadURL
	if d.Pull, err = h.Backend.Pull(r, c.Repo, n); err != nil {
		return err
	}
	if d.Labels, err = h.labelsFor(r, d.ID, true); err != nil {
		return err
	}
	linkLabels(d.Labels, c.Base+"/pulls", "is:pr is:open")
	d.Icon, d.IconClass, d.StateLabel = stateIcon("pull", d.State, "", d.Pull.Merged, d.Pull.Draft)
	if d.Assignees, err = h.strings(r, `SELECT login FROM pull_issue_assignees WHERE pull_request_id=? ORDER BY login`, d.ID); err != nil {
		return err
	}
	if d.Checks, err = h.checks(r, c.Repo.ID, d.Pull.HeadSHA); err != nil {
		return err
	}
	d.CheckState = checkSummary(d.Checks)
	files, err := h.Backend.Files(r, c.Repo, n)
	if err != nil && !errors.Is(err, ErrDiffUnavailable) {
		return err
	}
	d.FilesUnavailable = err != nil
	d.FileCount = len(files)
	for i, f := range files {
		d.Additions += f.Additions
		d.Deletions += f.Deletions
		if tab != "files" {
			continue
		}
		v := fileView{Name: f.Filename, Previous: f.PreviousFilename, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions, Anchor: "diff-" + strconv.Itoa(i)}
		v.Lines, v.Binary = parsePatch(f.Patch)
		d.Files = append(d.Files, v)
	}
	if err = h.pullTimeline(r, c, &d); err != nil {
		return err
	}
	if d.RepoLabels, err = h.labelOptions(r, c.Repo.ID, d.Labels); err != nil {
		return err
	}
	return h.render(w, r, "thread", layout{Title: d.Title + " · Pull Request #" + itoa(n) + " · " + c.Owner + "/" + c.Name, Repo: c, Tab: "pulls", Data: d})
}

func (h Handler) pullTimeline(r *http.Request, c *repoContext, d *threadData) error {
	d.BodyHTML = markdown(c.Base, d.Body)
	rows, err := h.Store.DB.QueryContext(r.Context(), `SELECT id,body,user_login,created_at,updated_at FROM pull_issue_comments WHERE pull_request_id=? ORDER BY id`, d.ID)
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
	inline := map[int64][]inlineComment{}
	rows, err = h.Store.DB.QueryContext(r.Context(), `SELECT COALESCE(review_id,0),path,COALESCE(line,position,0),user_login,created_at,body FROM pr_review_comments WHERE pull_request_id=? ORDER BY id`, d.ID)
	if err != nil {
		return err
	}
	var loose []timelineItem
	for rows.Next() {
		var review int64
		var x inlineComment
		var body string
		if err = rows.Scan(&review, &x.Path, &x.Line, &x.Author, &x.Created, &body); err != nil {
			break
		}
		x.BodyHTML = markdown(c.Base, body)
		if review > 0 {
			inline[review] = append(inline[review], x)
		} else {
			loose = append(loose, timelineItem{Kind: "review", State: "COMMENTED", Author: x.Author, Created: x.Created, Inline: []inlineComment{x}})
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	rows, err = h.Store.DB.QueryContext(r.Context(), `SELECT id,body,state,user_login,created_at FROM pr_reviews WHERE pull_request_id=? ORDER BY id`, d.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		x := timelineItem{Kind: "review"}
		if err = rows.Scan(&x.ID, &x.Body, &x.State, &x.Author, &x.Created); err != nil {
			break
		}
		x.BodyHTML = markdown(c.Base, x.Body)
		x.Inline = inline[x.ID]
		d.ReviewCount++
		d.Timeline = append(d.Timeline, x)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	d.Timeline = append(d.Timeline, loose...)
	switch {
	case d.Pull.Merged:
		d.Timeline = append(d.Timeline, timelineItem{Kind: "merged", Created: d.MergedAt, Body: d.Pull.MergeCommitSHA})
	case d.State == "closed" && d.Closed != "":
		d.Timeline = append(d.Timeline, timelineItem{Kind: "closed", Created: d.Closed})
	}
	sortTimeline(d.Timeline)
	return nil
}
