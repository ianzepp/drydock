package server

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"

	"github.com/ianzepp/drydock/internal/gitstore"
	"github.com/ianzepp/drydock/internal/store"
	"github.com/ianzepp/drydock/internal/webui"
)

// uiBackend gives the web UI the same validated git, log and write paths the
// REST API uses, so a browser change fires the same events as a Shipyard call.
type uiBackend struct{ s *Server }
type uiResponse struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (w *uiResponse) Header() http.Header { return w.header }
func (w *uiResponse) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}
func (w *uiResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	return w.body.Write(p)
}

// API runs one REST request in-process on behalf of an authenticated UI user.
func (b uiBackend) API(r *http.Request, method, path string, body any) (int, []byte) {
	var reader io.Reader = http.NoBody
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return http.StatusInternalServerError, nil
		}
		reader = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(r.Context(), method, path, reader)
	if err != nil {
		return http.StatusInternalServerError, nil
	}
	req.Host = r.Host
	req.RemoteAddr = r.RemoteAddr
	req.TLS = r.TLS
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	w := &uiResponse{header: make(http.Header)}
	b.s.api(w, req)
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.status, w.body.Bytes()
}

func (b uiBackend) Files(r *http.Request, repo store.Repo, n int64) ([]webui.File, error) {
	w := &uiResponse{header: make(http.Header)}
	b.s.pullFiles(w, r, repo.Owner.Login, repo.Name, repo, n)
	if w.status != http.StatusOK {
		return nil, fmt.Errorf("%w: pull files: status %d", webui.ErrDiffUnavailable, w.status)
	}
	var files []webui.File
	err := json.Unmarshal(w.body.Bytes(), &files)
	return files, err
}
func (b uiBackend) Log(r *http.Request, repo store.Repo, id int64) (string, error) {
	w := &uiResponse{header: make(http.Header)}
	b.s.actionJobLogs(w, r, repo, fmt.Sprint(id))
	if w.status == http.StatusNotFound {
		return "", sql.ErrNoRows
	}
	if w.status != http.StatusOK {
		return "", fmt.Errorf("job log: status %d", w.status)
	}
	return w.body.String(), nil
}

// HeadSHA resolves a pull's live head without the cost of a mergeability check,
// so list pages can show check status for every row.
func (b uiBackend) HeadSHA(r *http.Request, repo store.Repo, n int64) (string, error) {
	var headRef, stored, mergeSHA string
	var merged bool
	err := b.s.store.DB.QueryRowContext(r.Context(), `SELECT d.head_ref,d.head_sha,d.merged,COALESCE(d.merge_commit_sha,'') FROM pull_requests p JOIN pull_request_details d ON d.pull_request_id=p.id WHERE p.repo_id=? AND p.number=?`, repo.ID, n).Scan(&headRef, &stored, &merged, &mergeSHA)
	if err != nil {
		return "", err
	}
	if !merged {
		if sha, e := b.s.refSHA(r.Context(), repo.Owner.Login, repo.Name, headRef); e == nil {
			return sha, nil
		}
	}
	if stored == "" {
		stored = mergeSHA
	}
	return stored, nil
}

func (b uiBackend) Pull(r *http.Request, repo store.Repo, n int64) (webui.Pull, error) {
	var p webui.Pull
	v, err := b.s.pullByNumber(r, repo.ID, n)
	if err != nil {
		return p, err
	}
	p.HeadRef, p.HeadSHA, p.BaseRef, p.BaseSHA = v.Head.Ref, v.Head.SHA, v.Base.Ref, v.Base.SHA
	p.Merged, p.Draft, p.Mergeable, p.MergeableState = v.Merged, v.Draft, v.Mergeable, v.MergeableState
	if v.MergeCommitSHA != nil {
		p.MergeCommitSHA = *v.MergeCommitSHA
	}
	return p, nil
}

// Branches lists branch names, default branch first.
func (b uiBackend) Branches(r *http.Request, repo store.Repo) ([]string, error) {
	refs, err := b.s.refs(r, repo.Owner.Login, repo.Name)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, ref := range refs {
		name := strings.TrimPrefix(ref.Ref, "refs/heads/")
		if name == repo.DefaultBranch {
			out = append([]string{name}, out...)
		} else {
			out = append(out, name)
		}
	}
	return out, nil
}

// commitFor resolves a validated branch name or full object ID to a commit.
func (b uiBackend) commitFor(r *http.Request, repo store.Repo, ref string) (string, error) {
	if !gitstore.ValidRef(ref) && !validSHA(ref) {
		return "", sql.ErrNoRows
	}
	out, err := b.s.git.Run(r.Context(), repo.Owner.Login, repo.Name, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}", "--")
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", sql.ErrNoRows
		}
		return "", err
	}
	sha := strings.TrimSpace(string(out))
	if !validSHA(sha) {
		return "", sql.ErrNoRows
	}
	return sha, nil
}

func (b uiBackend) Tree(r *http.Request, repo store.Repo, ref, dir string) ([]webui.TreeEntry, error) {
	if dir != "" && !gitstore.ValidPath(dir) {
		return nil, sql.ErrNoRows
	}
	sha, err := b.commitFor(r, repo, ref)
	if err != nil {
		return nil, err
	}
	treeish := sha
	if dir != "" {
		// The object name starts with the commit ID, so it can never read as an option.
		treeish = sha + ":" + dir
	}
	out, err := b.s.git.Run(r.Context(), repo.Owner.Login, repo.Name, "ls-tree", "-z", "--long", treeish)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, sql.ErrNoRows
		}
		return nil, err
	}
	entries := []webui.TreeEntry{}
	for _, record := range nulFields(out) {
		meta, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 {
			continue
		}
		e := webui.TreeEntry{Name: name, Type: fields[1], Mode: fields[0]}
		if size, err := strconv.ParseInt(fields[3], 10, 64); err == nil {
			e.Size = size
		}
		entries = append(entries, e)
	}
	return entries, nil
}

func (b uiBackend) Blob(r *http.Request, repo store.Repo, ref, file string) ([]byte, error) {
	if !gitstore.ValidPath(file) || (!gitstore.ValidRef(ref) && !validSHA(ref)) {
		return nil, sql.ErrNoRows
	}
	segments := strings.Split(file, "/")
	for i := range segments {
		segments[i] = url.PathEscape(segments[i])
	}
	path := "/repos/" + url.PathEscape(repo.Owner.Login) + "/" + url.PathEscape(repo.Name) + "/contents/" + strings.Join(segments, "/") + "?ref=" + url.QueryEscape(ref)
	status, body := b.API(r, http.MethodGet, path, nil)
	if status == http.StatusNotFound || status == http.StatusBadRequest {
		return nil, sql.ErrNoRows
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("contents: status %d", status)
	}
	var v struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(v.Content)
}

func (b uiBackend) LastCommit(r *http.Request, repo store.Repo, ref, path string) (webui.Commit, error) {
	var c webui.Commit
	if path != "" && !gitstore.ValidPath(path) {
		return c, sql.ErrNoRows
	}
	sha, err := b.commitFor(r, repo, ref)
	if err != nil {
		return c, err
	}
	args := []string{"log", "-1", "--format=%H%x00%s%x00%an%x00%aI", sha}
	if path != "" {
		args = append(args, "--", ":(literal)"+path)
	}
	out, err := b.s.git.Run(r.Context(), repo.Owner.Login, repo.Name, args...)
	if err != nil {
		return c, err
	}
	fields := strings.Split(strings.TrimSuffix(string(out), "\n"), "\x00")
	if len(fields) != 4 {
		return c, sql.ErrNoRows
	}
	c.SHA, c.Subject, c.Author, c.Date = fields[0], fields[1], fields[2], fields[3]
	if path == "" {
		if count, err := b.s.git.Run(r.Context(), repo.Owner.Login, repo.Name, "rev-list", "--count", sha); err == nil {
			c.Count, _ = strconv.Atoi(strings.TrimSpace(string(count)))
		}
	}
	return c, nil
}
