package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/ianzepp/drydock/internal/gitstore"
	"github.com/ianzepp/drydock/internal/store"
)

type pullRepo struct {
	FullName string `json:"full_name"`
}
type pullBranch struct {
	Ref   string   `json:"ref"`
	SHA   string   `json:"sha"`
	Label string   `json:"label"`
	Repo  pullRepo `json:"repo"`
}
type pullRequest struct {
	URL               string     `json:"url"`
	ID                int64      `json:"id"`
	Number            int64      `json:"number"`
	State             string     `json:"state"`
	Locked            bool       `json:"locked"`
	Title             string     `json:"title"`
	Body              string     `json:"body"`
	User              user       `json:"user"`
	CreatedAt         string     `json:"created_at"`
	UpdatedAt         string     `json:"updated_at"`
	ClosedAt          *string    `json:"closed_at"`
	MergedAt          *string    `json:"merged_at"`
	MergeCommitSHA    *string    `json:"merge_commit_sha"`
	Draft             bool       `json:"draft"`
	Merged            bool       `json:"merged"`
	Mergeable         bool       `json:"mergeable"`
	MergeableState    string     `json:"mergeable_state"`
	Labels            []label    `json:"labels"`
	Assignees         []user     `json:"assignees"`
	Head              pullBranch `json:"head"`
	Base              pullBranch `json:"base"`
	HTMLURL           string     `json:"html_url"`
	DiffURL           string     `json:"diff_url"`
	PatchURL          string     `json:"patch_url"`
	IssueURL          string     `json:"issue_url"`
	Comments          int        `json:"comments"`
	Commits           int        `json:"commits"`
	Additions         int        `json:"additions"`
	Deletions         int        `json:"deletions"`
	ChangedFiles      int        `json:"changed_files"`
	AuthorAssociation string     `json:"author_association"`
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

func isExit(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit)
}

// refSHA resolves a branch name to its current commit.
func (s *Server) refSHA(ctx context.Context, owner, name, ref string) (string, error) {
	if !gitstore.ValidRef(ref) {
		return "", errors.New("invalid ref")
	}
	out, err := s.git.Run(ctx, owner, name, "rev-parse", "--verify", "--end-of-options", "refs/heads/"+ref, "--")
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(string(out))
	if !validSHA(sha) {
		return "", errors.New("invalid sha")
	}
	return sha, nil
}

// mergeability mirrors git's own conflict detection without a working tree.
func (s *Server) mergeability(ctx context.Context, owner, name, base, head string) (bool, string) {
	if !validSHA(base) || !validSHA(head) {
		return false, "unknown"
	}
	_, err := s.git.Run(ctx, owner, name, "merge-tree", "--write-tree", base, head)
	if err == nil {
		return true, "clean"
	}
	if isExit(err) {
		return false, "dirty"
	}
	return false, "unknown"
}

func splitHead(head string) string {
	if i := strings.LastIndex(head, ":"); i >= 0 {
		return head[i+1:]
	}
	return head
}

func (s *Server) pullRequest(r *http.Request, id int64) (pullRequest, error) {
	var v pullRequest
	var owner, name, headRef, headSHA, baseRef, storedMergeSHA string
	var mergedAt *string
	err := s.store.DB.QueryRow(`SELECT p.id,p.number,p.title,p.body,p.state,d.user_login,d.created_at,d.updated_at,d.closed_at,d.head_ref,d.head_sha,d.base_ref,d.draft,d.merged,d.merged_at,COALESCE(d.merge_commit_sha,''),r.owner,r.name,(SELECT count(*) FROM pull_issue_comments c WHERE c.pull_request_id=p.id) FROM pull_requests p JOIN pull_request_details d ON d.pull_request_id=p.id JOIN repos r ON r.id=p.repo_id WHERE p.id=?`, id).Scan(&v.ID, &v.Number, &v.Title, &v.Body, &v.State, &v.User.Login, &v.CreatedAt, &v.UpdatedAt, &v.ClosedAt, &headRef, &headSHA, &baseRef, &v.Draft, &v.Merged, &mergedAt, &storedMergeSHA, &owner, &name, &v.Comments)
	if err != nil {
		return v, err
	}
	v.MergedAt = mergedAt
	if storedMergeSHA != "" {
		v.MergeCommitSHA = &storedMergeSHA
	}
	if !v.Merged {
		if sha, e := s.refSHA(r.Context(), owner, name, headRef); e == nil {
			headSHA = sha
		}
	}
	baseSHA, e := s.refSHA(r.Context(), owner, name, baseRef)
	if e != nil {
		baseSHA = ""
	}
	if headSHA == "" {
		headSHA = storedMergeSHA
	}
	v.Head = pullBranch{Ref: headRef, SHA: headSHA, Label: owner + ":" + headRef, Repo: pullRepo{FullName: owner + "/" + name}}
	v.Base = pullBranch{Ref: baseRef, SHA: baseSHA, Label: owner + ":" + baseRef, Repo: pullRepo{FullName: owner + "/" + name}}
	v.Mergeable, v.MergeableState = s.mergeability(r.Context(), owner, name, baseSHA, headSHA)
	if v.Merged {
		v.Mergeable, v.MergeableState = false, "unknown"
	}
	v.Labels = []label{}
	v.Assignees = []user{}
	rows, e := s.store.DB.Query(`SELECT login FROM pull_issue_assignees WHERE pull_request_id=? ORDER BY login`, id)
	if e != nil {
		return v, e
	}
	for rows.Next() {
		var u user
		if e = rows.Scan(&u.Login); e != nil {
			break
		}
		v.Assignees = append(v.Assignees, u)
	}
	if e == nil {
		e = rows.Err()
	}
	rows.Close()
	if e != nil {
		return v, e
	}
	labelsForPull, e := labels(s.store.DB, `SELECT l.id,l.name,l.color,l.description FROM labels l JOIN pull_request_labels pl ON pl.label_id=l.id WHERE pl.pull_request_id=? ORDER BY l.id`, id)
	if e != nil {
		return v, e
	}
	v.Labels = labelsForPull
	v.AuthorAssociation = "OWNER"
	_, origin := apiOrigins(r)
	repoURL := apiRoot(r, owner, name)
	namePath := url.PathEscape(owner) + "/" + url.PathEscape(name)
	v.URL = fmt.Sprintf("%s/pulls/%d", repoURL, v.Number)
	v.HTMLURL = fmt.Sprintf("%s/%s/pull/%d", origin, namePath, v.Number)
	v.IssueURL = fmt.Sprintf("%s/issues/%d", repoURL, v.Number)
	v.DiffURL = v.HTMLURL + ".diff"
	v.PatchURL = v.HTMLURL + ".patch"
	setLabelURLs(v.Labels, repoURL)
	v.Commits = 1
	return v, nil
}

func (s *Server) pullByNumber(r *http.Request, repo, number int64) (pullRequest, error) {
	var id int64
	if err := s.store.DB.QueryRow(`SELECT id FROM pull_requests WHERE repo_id=? AND number=?`, repo, number).Scan(&id); err != nil {
		return pullRequest{}, err
	}
	return s.pullRequest(r, id)
}

func (s *Server) pullRoutes(w http.ResponseWriter, r *http.Request, owner, name string, p []string) {
	repo, err := s.store.Repo(r.Context(), owner, name)
	if err != nil {
		handleError(w, err)
		return
	}
	owner, name = repo.Owner.Login, repo.Name
	if len(p) == 1 {
		s.pullCollection(w, r, repo)
		return
	}
	number, err := strconv.ParseInt(p[1], 10, 64)
	if err != nil || number < 1 {
		message(w, 404, "Not Found")
		return
	}
	if len(p) == 2 {
		s.pullItem(w, r, repo, number)
		return
	}
	switch p[2] {
	case "files":
		if len(p) == 3 && r.Method == http.MethodGet {
			s.pullFiles(w, r, owner, name, repo, number)
			return
		}
	case "reviews":
		if len(p) == 3 {
			s.pullReviews(w, r, owner, name, repo, number)
			return
		}
	case "comments":
		if len(p) == 3 {
			s.pullComments(w, r, owner, name, repo, number)
			return
		}
	case "merge":
		if len(p) == 3 && r.Method == http.MethodPut {
			s.mergePull(w, r, owner, name, repo, number)
			return
		}
	}
	message(w, 404, "Not Found")
}

func (s *Server) pullCollection(w http.ResponseWriter, r *http.Request, repo store.Repo) {
	if r.Method == http.MethodPost {
		s.createPull(w, r, repo)
		return
	}
	if r.Method != http.MethodGet {
		message(w, 404, "Not Found")
		return
	}
	state := r.URL.Query().Get("state")
	if state == "" {
		state = "open"
	}
	q := `SELECT id FROM pull_requests WHERE repo_id=?`
	args := []any{repo.ID}
	if state != "all" {
		q += ` AND state=?`
		args = append(args, state)
	}
	if head := r.URL.Query().Get("head"); head != "" {
		q += ` AND id IN (SELECT pull_request_id FROM pull_request_details WHERE head_ref=?)`
		args = append(args, splitHead(head))
	}
	if base := r.URL.Query().Get("base"); base != "" {
		q += ` AND id IN (SELECT pull_request_id FROM pull_request_details WHERE base_ref=?)`
		args = append(args, base)
	}
	q += ` ORDER BY id DESC`
	list, err := ids(s.store.DB, q, args...)
	if err != nil {
		handleError(w, err)
		return
	}
	out := []pullRequest{}
	for _, id := range paginate(w, r, list) {
		v, err := s.pullRequest(r, id)
		if err != nil {
			handleError(w, err)
			return
		}
		out = append(out, v)
	}
	reply(w, 200, out)
}

func (s *Server) createPull(w http.ResponseWriter, r *http.Request, repo store.Repo) {
	var in struct {
		Title *string `json:"title"`
		Body  *string `json:"body"`
		Head  string  `json:"head"`
		Base  string  `json:"base"`
		Draft bool    `json:"draft"`
	}
	if !decode(w, r, &in) {
		return
	}
	head := splitHead(in.Head)
	base := in.Base
	if in.Title == nil || strings.TrimSpace(*in.Title) == "" || !gitstore.ValidRef(head) || !gitstore.ValidRef(base) {
		message(w, 422, "Validation Failed")
		return
	}
	owner, name := repo.Owner.Login, repo.Name
	headSHA, err := s.refSHA(r.Context(), owner, name, head)
	if err != nil {
		message(w, 422, "Validation Failed")
		return
	}
	baseSHA, err := s.refSHA(r.Context(), owner, name, base)
	if err != nil {
		message(w, 422, "Validation Failed")
		return
	}
	_ = baseSHA
	body := ""
	if in.Body != nil {
		body = *in.Body
	}
	var id int64
	tx, err := s.store.DB.BeginTx(r.Context(), nil)
	if err != nil {
		handleError(w, err)
		return
	}
	defer tx.Rollback()
	err = tx.QueryRow(`INSERT INTO pull_requests(id,repo_id,number,title) SELECT MAX(COALESCE((SELECT seq FROM sqlite_sequence WHERE name='issues'),0),COALESCE((SELECT seq FROM sqlite_sequence WHERE name='pull_requests'),0))+1,id,next_number,? FROM repos WHERE id=? RETURNING id`, *in.Title, repo.ID).Scan(&id)

	login := s.adminUser
	if login == "" {
		login = owner
	}
	if err == nil {
		_, err = tx.Exec(`UPDATE pull_requests SET body=? WHERE id=?`, body, id)
	}
	if err == nil {
		_, err = tx.Exec(`UPDATE pull_request_details SET head_ref=?,head_sha=?,base_ref=?,draft=?,user_login=? WHERE pull_request_id=?`, head, headSHA, base, in.Draft, login, id)
	}
	if err == nil {
		_, err = tx.Exec(`INSERT INTO event_outbox(repo_id,kind,subject_id,head_ref,head_sha) VALUES(?,'pull_open',?,?,?)`, repo.ID, id, head, headSHA)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		tx.Rollback()
		handleError(w, err)
		return
	}
	v, err := s.pullRequest(r, id)
	if err != nil {
		handleError(w, err)
		return
	}

	reply(w, 201, v)
}

func (s *Server) pullItem(w http.ResponseWriter, r *http.Request, repo store.Repo, number int64) {
	if r.Method == http.MethodPatch {
		var in struct {
			Title  *string   `json:"title"`
			Body   *string   `json:"body"`
			State  *string   `json:"state"`
			Base   *string   `json:"base"`
			Labels *[]string `json:"labels"`
		}
		if !decode(w, r, &in) {
			return
		}
		if (in.Title != nil && strings.TrimSpace(*in.Title) == "") || (in.State != nil && *in.State != "open" && *in.State != "closed") || (in.Base != nil && !gitstore.ValidRef(*in.Base)) {
			message(w, 422, "Validation Failed")
			return
		}
		v, err := s.pullByNumber(r, repo.ID, number)
		if err != nil {
			handleError(w, err)
			return
		}
		tx, err := s.store.DB.BeginTx(r.Context(), nil)
		if err != nil {
			handleError(w, err)
			return
		}
		defer tx.Rollback()
		// Serialize the state read with other pull and issue mutations.
		_, err = tx.Exec(`UPDATE pull_requests SET title=title WHERE id=?`, v.ID)
		var old string
		if err == nil {
			err = tx.QueryRow(`SELECT state FROM pull_requests WHERE id=?`, v.ID).Scan(&old)
		}
		if err == nil {
			_, err = tx.Exec(`UPDATE pull_requests SET title=COALESCE(?,title),body=COALESCE(?,body),state=COALESCE(?,state) WHERE id=?`, in.Title, in.Body, in.State, v.ID)
		}
		if err == nil {
			err = updatePullStateReason(tx, v.ID, old, in.State, optionalString{})
		}
		if err == nil && in.Base != nil {
			_, err = tx.Exec(`UPDATE pull_request_details SET base_ref=? WHERE pull_request_id=?`, *in.Base, v.ID)
		}
		var oldLabels map[int64]bool
		if err == nil && in.Labels != nil {
			oldLabels, err = labelIDs(tx, v.ID, true)
		}
		if err == nil && in.Labels != nil {
			_, err = tx.Exec(`DELETE FROM pull_request_labels WHERE pull_request_id=?`, v.ID)
			for _, labelName := range *in.Labels {
				if err != nil {
					break
				}
				var labelID int64
				err = tx.QueryRow(`SELECT id FROM labels WHERE repo_id=? AND name=? COLLATE NOCASE`, repo.ID, labelName).Scan(&labelID)
				if err == nil {
					_, err = tx.Exec(`INSERT OR IGNORE INTO pull_request_labels VALUES(?,?)`, v.ID, labelID)
				}
			}
		}
		if err == nil && in.Labels != nil {
			err = s.recordLabelEvents(tx, repo.ID, v.ID, true, oldLabels)
		}
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			tx.Rollback()
			handleError(w, err)
			return
		}

	}
	if r.Method != http.MethodGet && r.Method != http.MethodPatch {
		message(w, 404, "Not Found")
		return
	}
	v, err := s.pullByNumber(r, repo.ID, number)
	if err != nil {
		handleError(w, err)
		return
	}
	reply(w, 200, v)
}

type pullFile struct {
	SHA              string `json:"sha"`
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename,omitempty"`
	Status           string `json:"status"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	Changes          int    `json:"changes"`
	BlobURL          string `json:"blob_url"`
	RawURL           string `json:"raw_url"`
	ContentsURL      string `json:"contents_url"`
	Patch            string `json:"patch,omitempty"`
}

// diffRange picks the merge base so files reflect the pull request only.
// base is a branch resolved live; head is a commit SHA, so merged pulls whose
// head branch was deleted on merge still serve their diff.
func (s *Server) diffRange(ctx context.Context, owner, name, base, headSHA string) (string, string, error) {
	baseSHA, err := s.refSHA(ctx, owner, name, base)
	if err != nil {
		return "", "", err
	}
	if !validSHA(headSHA) {
		return "", "", errors.New("invalid sha")
	}
	out, err := s.git.Run(ctx, owner, name, "merge-base", baseSHA, headSHA)
	if err == nil {
		if mb := strings.TrimSpace(string(out)); validSHA(mb) {
			return mb, headSHA, nil
		}
	}
	return baseSHA, headSHA, nil
}

// mergedRange pins a merged pull's diff to the squash commit's parent (the
// base at merge time) and the persisted head commit, so files stay stable
// after the base advances and the head branch is deleted.
func (s *Server) mergedRange(ctx context.Context, owner, name, mergeSHA, headSHA string) (string, string, error) {
	if !validSHA(mergeSHA) || !validSHA(headSHA) {
		return "", "", errors.New("invalid sha")
	}
	out, err := s.git.Run(ctx, owner, name, "rev-parse", "--verify", "--end-of-options", mergeSHA+"^", "--")
	if err != nil {
		return "", "", errors.New("merge parent unavailable")
	}
	baseSHA := strings.TrimSpace(string(out))
	if !validSHA(baseSHA) {
		return "", "", errors.New("merge parent unavailable")
	}
	// Three-dot diff against the base as it stood at merge time, so the
	// files reflect the pull request, not the base's later history.
	if mb, e := s.git.Run(ctx, owner, name, "merge-base", baseSHA, headSHA); e == nil {
		if mbSHA := strings.TrimSpace(string(mb)); validSHA(mbSHA) {
			return mbSHA, headSHA, nil
		}
	}
	return baseSHA, headSHA, nil
}

func (s *Server) pullFiles(w http.ResponseWriter, r *http.Request, owner, name string, repo store.Repo, number int64) {
	v, err := s.pullByNumber(r, repo.ID, number)
	if err != nil {
		handleError(w, err)
		return
	}
	// v.Head.SHA is the live head commit for open pulls and the persisted
	// head commit once merged (or once the head branch is deleted).
	var base, head string
	if v.Merged && v.MergeCommitSHA != nil && *v.MergeCommitSHA != "" {
		base, head, err = s.mergedRange(r.Context(), owner, name, *v.MergeCommitSHA, v.Head.SHA)
	}
	if !v.Merged || err != nil {
		base, head, err = s.diffRange(r.Context(), owner, name, v.Base.Ref, v.Head.SHA)
	}
	if err != nil {
		handleError(w, err)
		return
	}
	out, err := s.git.Run(r.Context(), owner, name, "diff", "--numstat", "-z", base, head, "--")
	if err != nil {
		handleError(w, err)
		return
	}
	statuses, _ := s.git.Run(r.Context(), owner, name, "diff", "--name-status", "-z", base, head, "--")
	statusByPath := parseNameStatusZ(statuses)
	_, origin := apiOrigins(r)
	repoURL := apiRoot(r, owner, name)
	files := []pullFile{}
	for _, entry := range parseNumstatZ(out) {
		file := pullFile{Filename: entry.path, PreviousFilename: entry.previous, Additions: entry.additions, Deletions: entry.deletions, Changes: entry.additions + entry.deletions, Status: "modified"}
		if st, ok := statusByPath[diffKey(entry.previous, entry.path)]; ok {
			switch st[0] {
			case 'A':
				file.Status = "added"
			case 'D':
				file.Status = "removed"
			case 'R':
				file.Status = "renamed"
			}
		}
		args := []string{"diff", "--unified=3", base, head, "--", ":(literal)" + file.Filename}
		if file.PreviousFilename != "" {
			args = append(args, ":(literal)"+file.PreviousFilename)
		}
		if raw, err := s.git.Run(r.Context(), owner, name, args...); err == nil {
			patch := string(raw)
			if len(patch) > 10000 {
				patch = patch[:10000] + "\n[patch truncated]"
			}
			file.Patch = patch
		}
		file.BlobURL = fmt.Sprintf("%s/%s/blob/%s/%s", origin, url.PathEscape(owner)+"/"+url.PathEscape(name), head, file.Filename)
		file.RawURL = file.BlobURL + "?raw=true"
		file.ContentsURL = fmt.Sprintf("%s/contents/%s?ref=%s", repoURL, file.Filename, head)
		if len(files) >= 300 {
			break
		}
		files = append(files, file)
	}
	reply(w, 200, files)
}

// numstatEntry is one record of `git diff --numstat -z`: the line counts and
// the destination path, plus the source path when the record is a rename.
type numstatEntry struct {
	additions int
	deletions int
	path      string
	previous  string
}

// nulFields splits NUL-delimited git output, dropping the trailing terminator.
func nulFields(out []byte) []string {
	fields := strings.Split(string(out), "\x00")
	if n := len(fields); n > 0 && fields[n-1] == "" {
		fields = fields[:n-1]
	}
	return fields
}

// diffKey identifies a file in both numstat and name-status output. Renames
// are keyed by source and destination so the two records can be joined.
func diffKey(previous, path string) string {
	if previous == "" {
		return path
	}
	return previous + "\x00" + path
}

// parseNumstatZ reads `git diff --numstat -z`. A plain record is
// "<add>\t<del>\t<path>", while a rename record leaves the path field empty and
// follows it with the source and destination paths as separate NUL-terminated
// records. Reading records instead of lines keeps tabs and newlines in paths
// out of the field separator.
func parseNumstatZ(out []byte) []numstatEntry {
	fields := nulFields(out)
	entries := []numstatEntry{}
	for i := 0; i < len(fields); i++ {
		parts := strings.SplitN(fields[i], "\t", 3)
		if len(parts) != 3 {
			continue
		}
		additions, _ := strconv.Atoi(parts[0])
		deletions, _ := strconv.Atoi(parts[1])
		entry := numstatEntry{additions: additions, deletions: deletions, path: parts[2]}
		if entry.path == "" {
			if i+2 >= len(fields) {
				break
			}
			entry.previous, entry.path = fields[i+1], fields[i+2]
			i += 2
		}
		entries = append(entries, entry)
	}
	return entries
}

// parseNameStatusZ reads `git diff --name-status -z` into a map keyed by
// diffKey. Rename and copy records carry status, source and destination as
// three NUL-terminated records; every other record carries status and path.
func parseNameStatusZ(out []byte) map[string]string {
	fields := nulFields(out)
	byPath := map[string]string{}
	for i := 0; i < len(fields); i++ {
		status := fields[i]
		if status == "" {
			continue
		}
		if status[0] == 'R' || status[0] == 'C' {
			if i+2 >= len(fields) {
				break
			}
			byPath[diffKey(fields[i+1], fields[i+2])] = status
			i += 2
			continue
		}
		if i+1 >= len(fields) {
			break
		}
		byPath[fields[i+1]] = status
		i++
	}
	return byPath
}

type pullReview struct {
	ID                int64  `json:"id"`
	User              user   `json:"user"`
	Body              string `json:"body"`
	State             string `json:"state"`
	CommitID          string `json:"commit_id"`
	SubmittedAt       string `json:"submitted_at"`
	HTMLURL           string `json:"html_url"`
	PullRequestURL    string `json:"pull_request_url"`
	AuthorAssociation string `json:"author_association"`
}

func (s *Server) pullReviews(w http.ResponseWriter, r *http.Request, owner, name string, repo store.Repo, number int64) {
	v, err := s.pullByNumber(r, repo.ID, number)
	if err != nil {
		handleError(w, err)
		return
	}
	if r.Method == http.MethodPost {
		var in struct {
			Event    string `json:"event"`
			Body     string `json:"body"`
			CommitID string `json:"commit_id"`
			Comments []struct {
				Path     string `json:"path"`
				Line     *int64 `json:"line"`
				Position *int64 `json:"position"`
				Side     string `json:"side"`
				Body     string `json:"body"`
			} `json:"comments"`
		}
		if !decode(w, r, &in) {
			return
		}
		in.Event = strings.ToUpper(in.Event)
		states := map[string]string{"COMMENT": "COMMENTED", "APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED"}
		state, ok := states[in.Event]
		if !ok {
			message(w, 422, "Validation Failed")
			return
		}
		if in.Event == "REQUEST_CHANGES" && strings.TrimSpace(in.Body) == "" {
			message(w, 422, "Validation Failed")
			return
		}
		commitID := in.CommitID
		if commitID == "" {
			commitID = v.Head.SHA
		}
		if !validSHA(commitID) {
			message(w, 422, "Validation Failed")
			return
		}
		for _, c := range in.Comments {
			if !gitstore.ValidPath(c.Path) || strings.TrimSpace(c.Body) == "" {
				message(w, 422, "Validation Failed")
				return
			}
		}
		login := s.adminUser
		if login == "" {
			login = repo.Owner.Login
		}
		t := now()
		tx, err := s.store.DB.BeginTx(r.Context(), nil)
		if err != nil {
			handleError(w, err)
			return
		}
		defer tx.Rollback()
		var id int64
		err = tx.QueryRow(`INSERT INTO pr_reviews(pull_request_id,body,state,commit_id,user_login,created_at,updated_at) VALUES(?,?,?,?,?,?,?) RETURNING id`, v.ID, in.Body, state, commitID, login, t, t).Scan(&id)
		for _, c := range in.Comments {
			if err != nil {
				break
			}
			var line, position any
			if c.Line != nil {
				line = *c.Line
			}
			if c.Position != nil {
				position = *c.Position
			}
			side := c.Side
			if side == "" {
				side = "RIGHT"
			}
			_, err = tx.Exec(`INSERT INTO pr_review_comments(pull_request_id,review_id,body,path,position,line,side,commit_id,user_login,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, v.ID, id, c.Body, c.Path, position, line, side, commitID, login, t, t)
		}
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			handleError(w, err)
			return
		}
		review, err := s.review(r, owner, name, v.Number, id)
		if err != nil {
			handleError(w, err)
			return
		}
		reply(w, 201, review)
		return
	}
	if r.Method != http.MethodGet {
		message(w, 404, "Not Found")
		return
	}
	list, err := ids(s.store.DB, `SELECT id FROM pr_reviews WHERE pull_request_id=? ORDER BY id`, v.ID)
	if err != nil {
		handleError(w, err)
		return
	}
	out := []pullReview{}
	for _, id := range paginate(w, r, list) {
		review, err := s.review(r, owner, name, v.Number, id)
		if err != nil {
			handleError(w, err)
			return
		}
		out = append(out, review)
	}
	reply(w, 200, out)
}

func (s *Server) review(r *http.Request, owner, name string, number, id int64) (pullReview, error) {
	var v pullReview
	err := s.store.DB.QueryRow(`SELECT r.id,COALESCE(r.user_login,''),r.body,r.state,COALESCE(r.commit_id,''),COALESCE(r.created_at,'') FROM pr_reviews r WHERE r.id=?`, id).Scan(&v.ID, &v.User.Login, &v.Body, &v.State, &v.CommitID, &v.SubmittedAt)
	v.AuthorAssociation = "OWNER"
	_, origin := apiOrigins(r)
	repoURL := apiRoot(r, owner, name)
	v.HTMLURL = fmt.Sprintf("%s/%s/pull/%d#pullrequestreview-%d", origin, url.PathEscape(owner)+"/"+url.PathEscape(name), number, v.ID)
	v.PullRequestURL = repoURL + fmt.Sprintf("/pulls/%d", number)
	return v, err
}

type reviewComment struct {
	ID                int64  `json:"id"`
	Path              string `json:"path"`
	Position          *int64 `json:"position"`
	Line              *int64 `json:"line"`
	Side              string `json:"side"`
	Body              string `json:"body"`
	User              user   `json:"user"`
	CreatedAt         string `json:"created_at"`
	UpdatedAt         string `json:"updated_at"`
	HTMLURL           string `json:"html_url"`
	PullRequestURL    string `json:"pull_request_url"`
	CommitID          string `json:"commit_id"`
	AuthorAssociation string `json:"author_association"`
}

func (s *Server) pullComments(w http.ResponseWriter, r *http.Request, owner, name string, repo store.Repo, number int64) {
	v, err := s.pullByNumber(r, repo.ID, number)
	if err != nil {
		handleError(w, err)
		return
	}
	if r.Method == http.MethodPost {
		var in struct {
			Body     string  `json:"body"`
			Path     *string `json:"path"`
			Line     *int64  `json:"line"`
			Position *int64  `json:"position"`
			Side     string  `json:"side"`
			CommitID string  `json:"commit_id"`
		}
		if !decode(w, r, &in) {
			return
		}
		if strings.TrimSpace(in.Body) == "" || (in.Path != nil && !gitstore.ValidPath(*in.Path)) {
			message(w, 422, "Validation Failed")
			return
		}
		commitID := in.CommitID
		if commitID == "" {
			commitID = v.Head.SHA
		}
		if !validSHA(commitID) {
			message(w, 422, "Validation Failed")
			return
		}
		login := s.adminUser
		if login == "" {
			login = repo.Owner.Login
		}
		t := now()
		path := ""
		if in.Path != nil {
			path = *in.Path
		}
		var line, position any
		if in.Line != nil {
			line = *in.Line
		}
		if in.Position != nil {
			position = *in.Position
		}
		side := in.Side
		if side == "" {
			side = "RIGHT"
		}
		var id int64
		err = s.store.DB.QueryRow(`INSERT INTO pr_review_comments(pull_request_id,body,path,position,line,side,commit_id,user_login,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?) RETURNING id`, v.ID, in.Body, path, position, line, side, commitID, login, t, t).Scan(&id)
		if err != nil {
			handleError(w, err)
			return
		}
		c, err := s.reviewComment(r, owner, name, v.Number, id)
		if err != nil {
			handleError(w, err)
			return
		}
		reply(w, 201, c)
		return
	}
	if r.Method != http.MethodGet {
		message(w, 404, "Not Found")
		return
	}
	list, err := ids(s.store.DB, `SELECT id FROM pr_review_comments WHERE pull_request_id=? ORDER BY id`, v.ID)
	if err != nil {
		handleError(w, err)
		return
	}
	out := []reviewComment{}
	for _, id := range paginate(w, r, list) {
		c, err := s.reviewComment(r, owner, name, v.Number, id)
		if err != nil {
			handleError(w, err)
			return
		}
		out = append(out, c)
	}
	reply(w, 200, out)
}

func (s *Server) reviewComment(r *http.Request, owner, name string, number, id int64) (reviewComment, error) {
	var v reviewComment
	err := s.store.DB.QueryRow(`SELECT id,path,position,line,side,body,user_login,created_at,updated_at,commit_id FROM pr_review_comments WHERE id=?`, id).Scan(&v.ID, &v.Path, &v.Position, &v.Line, &v.Side, &v.Body, &v.User.Login, &v.CreatedAt, &v.UpdatedAt, &v.CommitID)
	v.AuthorAssociation = "OWNER"
	_, origin := apiOrigins(r)
	v.HTMLURL = fmt.Sprintf("%s/%s/pull/%d#discussion_r%d", origin, url.PathEscape(owner)+"/"+url.PathEscape(name), number, v.ID)
	v.PullRequestURL = apiRoot(r, owner, name) + fmt.Sprintf("/pulls/%d", number)
	return v, err
}

var fixPattern = regexp.MustCompile(`(?i)\b(?:fix(?:es|ed)?|close(?:s|d)?|resolve(?:s|d)?)\s+#(\d+)`)

func (s *Server) mergePull(w http.ResponseWriter, r *http.Request, owner, name string, repo store.Repo, number int64) {
	v, err := s.pullByNumber(r, repo.ID, number)
	if err != nil {
		handleError(w, err)
		return
	}
	var in struct {
		SHA           string `json:"sha"`
		MergeMethod   string `json:"merge_method"`
		CommitTitle   string `json:"commit_title"`
		CommitMessage string `json:"commit_message"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.MergeMethod != "" && in.MergeMethod != "squash" {
		message(w, 422, "Validation Failed")
		return
	}
	if v.State != "open" || v.Merged {
		message(w, 405, "Pull Request is not mergeable")
		return
	}
	headSHA, err := s.refSHA(r.Context(), owner, name, v.Head.Ref)
	if err != nil {
		message(w, 409, "Head branch was modified. Review and try the merge again.")
		return
	}
	if in.SHA != "" && in.SHA != headSHA {
		message(w, 409, "Head branch was modified. Review and try the merge again.")
		return
	}
	baseSHA, err := s.refSHA(r.Context(), owner, name, v.Base.Ref)
	if err != nil {
		message(w, 409, "Base branch was modified. Review and try the merge again.")
		return
	}
	if ok, _ := s.mergeability(r.Context(), owner, name, baseSHA, headSHA); !ok {
		message(w, 409, "Merge conflict")
		return
	}
	tree, err := s.git.Run(r.Context(), owner, name, "merge-tree", "--write-tree", baseSHA, headSHA)
	if err != nil {
		if isExit(err) {
			message(w, 409, "Merge conflict")
		} else {
			handleError(w, err)
		}
		return
	}
	treeSHA := strings.TrimSpace(string(tree))
	if !validSHA(treeSHA) {
		message(w, 409, "Merge conflict")
		return
	}
	title := strings.TrimSpace(in.CommitTitle)
	if title == "" {
		title = v.Title
	}
	bodyText := in.CommitMessage
	if bodyText == "" {
		bodyText = v.Body
	}
	commitMessage := title
	if strings.TrimSpace(bodyText) != "" {
		commitMessage += "\n\n" + bodyText
	}
	commit, err := s.git.RunInput(r.Context(), owner, name, commitMessage, []string{
		"GIT_AUTHOR_NAME=DryDock", "GIT_AUTHOR_EMAIL=drydock@localhost",
		"GIT_COMMITTER_NAME=DryDock", "GIT_COMMITTER_EMAIL=drydock@localhost",
	}, "commit-tree", treeSHA, "-p", baseSHA, "-F", "-")
	if err != nil {
		handleError(w, err)
		return
	}
	newSHA := strings.TrimSpace(string(commit))
	if !validSHA(newSHA) {
		handleError(w, errors.New("invalid commit"))
		return
	}
	mergedAt := now()
	tx, err := s.store.DB.BeginTx(r.Context(), nil)
	defer func() {
		if tx != nil {
			tx.Rollback()
		}
	}()
	if err == nil {
		// The first write acquires SQLite's write lock before checking the
		// state and target, serializing this decision with PATCH.
		var result sql.Result
		result, err = tx.Exec(`UPDATE pull_requests SET state='closed' WHERE id=? AND state='open' AND EXISTS (SELECT 1 FROM pull_request_details WHERE pull_request_id=? AND merged=0 AND base_ref=?)`, v.ID, v.ID, v.Base.Ref)
		if err == nil {
			var affected int64
			affected, err = result.RowsAffected()
			if err == nil && affected == 0 {
				message(w, 405, "Pull Request is not mergeable")
				return
			}
		}
	}
	if err == nil {
		_, err = tx.Exec(`UPDATE pull_request_details SET merged=1,merged_at=?,merge_commit_sha=?,head_sha=? WHERE pull_request_id=?`, mergedAt, newSHA, headSHA, v.ID)
	}
	if err == nil {
		for _, issueNumber := range referencedIssues(v.Title + "\n" + v.Body) {
			_, err = tx.Exec(`UPDATE issues SET state='closed' WHERE repo_id=? AND number=? AND NOT EXISTS (SELECT 1 FROM pull_requests p WHERE p.repo_id=issues.repo_id AND p.number=issues.number)`, repo.ID, issueNumber)
			if err == nil {
				_, err = tx.Exec(`UPDATE issue_details SET state_reason='completed',closed_at=? WHERE issue_id IN (SELECT id FROM issues WHERE repo_id=? AND number=?) AND closed_at IS NULL`, mergedAt, repo.ID, issueNumber)
			}
			if err != nil {
				break
			}
		}
	}
	if err == nil {
		// Advance the base to the squash commit while pinning the head to the
		// reviewed SHA in one atomic git transaction, so a concurrent push to
		// either ref aborts the whole merge.
		err = s.updateMergeRefs(r.Context(), owner, name, v.Base.Ref, baseSHA, newSHA, v.Head.Ref, headSHA)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		if errors.Is(err, errHeadModified) {
			message(w, 409, "Head branch was modified. Review and try the merge again.")
			return
		}
		if errors.Is(err, errBaseModified) {
			message(w, 409, "Base branch was modified. Review and try the merge again.")
			return
		}
		// The base may already carry the squash commit while the database
		// commit failed; rewind it so the pull request stays open and the
		// merge stays retryable.
		s.rewindMergeBase(context.Background(), owner, name, v.Base.Ref, baseSHA, newSHA)
		handleError(w, err)
		return
	}
	if repo.DeleteBranchOnMerge && v.Head.Ref != v.Base.Ref && v.Head.Ref != repo.DefaultBranch {
		_, _ = s.git.Run(r.Context(), owner, name, "update-ref", "-d", "--", "refs/heads/"+v.Head.Ref, headSHA)
	}
	reply(w, 200, map[string]any{"sha": newSHA, "merged": true, "message": "Pull Request successfully merged"})
}

var (
	errBaseModified = errors.New("base branch was modified")
	errHeadModified = errors.New("head branch was modified")
)

// updateMergeRefs advances the base branch to the squash commit and pins the
// head branch to the reviewed SHA in a single atomic git transaction. If any
// expected old value no longer matches — a concurrent push to either ref —
// the transaction aborts and no ref moves.
func (s *Server) updateMergeRefs(ctx context.Context, owner, name, baseRef, baseSHA, newSHA, headRef, headSHA string) error {
	stdin := fmt.Sprintf("update refs/heads/%s %s %s\n", baseRef, newSHA, baseSHA)
	if headRef != baseRef {
		stdin += fmt.Sprintf("update refs/heads/%s %s %s\n", headRef, headSHA, headSHA)
	}
	// A content-addressed ref is safe to reuse across pull requests and retries.
	// Create it atomically with the branch updates, before branch deletion.
	stdin += fmt.Sprintf("update refs/drydock/merged-heads/%s %s\n", headSHA, headSHA)
	if _, err := s.git.RunInput(ctx, owner, name, stdin, nil, "update-ref", "--stdin"); err != nil {
		// A canceled subprocess may have committed the transaction before it
		// was killed. Let the caller attempt the compare-and-swap rewind.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isExit(err) {
			stderr := gitStderr(err)
			if headRef != baseRef && strings.Contains(stderr, "refs/heads/"+headRef) {
				return errHeadModified
			}
			if strings.Contains(stderr, "refs/heads/"+baseRef) {
				return errBaseModified
			}
			return err
		}
		return err
	}
	return nil
}

// rewindMergeBase restores the base branch after a merge whose database commit
// failed once the refs had already advanced, keeping git and the pull request
// consistent. It only moves the base if it still sits at newSHA.
func (s *Server) rewindMergeBase(ctx context.Context, owner, name, baseRef, baseSHA, newSHA string) {
	_, _ = s.git.Run(ctx, owner, name, "update-ref", "--", "refs/heads/"+baseRef, baseSHA, newSHA)
}

func gitStderr(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(exit.Stderr)
	}
	return ""
}

func referencedIssues(text string) []int64 {
	seen := map[int64]bool{}
	out := []int64{}
	for _, m := range fixPattern.FindAllStringSubmatch(text, -1) {
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err == nil && n > 0 && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}
