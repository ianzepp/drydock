package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/ianzepp/drydock/internal/store"
	"github.com/ianzepp/drydock/internal/webui"
)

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

func (b uiBackend) HeadSHA(r *http.Request, repo store.Repo, n int64) (string, error) {
	pull, err := b.s.pullByNumber(r, repo.ID, n)
	return pull.Head.SHA, err
}
