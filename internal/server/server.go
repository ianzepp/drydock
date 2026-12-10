// Package server implements the DryDock HTTP API.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cgi"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/ianzepp/drydock/internal/dispatcher"
	"github.com/ianzepp/drydock/internal/gitstore"
	"github.com/ianzepp/drydock/internal/store"
	"github.com/ianzepp/drydock/internal/webui"
	sqlite "modernc.org/sqlite"
)

type Server struct {
	uiNoAuth   bool
	uiCSRF     string
	store      *store.Store
	tokenHash  [32]byte
	adminUser  string
	git        *gitstore.Store
	dispatcher *dispatcher.Dispatcher
	receiver   *dispatcher.Dispatcher
	mu         sync.RWMutex
}

func New(s *store.Store, token string, adminUser ...string) *Server {
	srv := &Server{store: s, git: gitstore.New(s.DataDir), tokenHash: sha256.Sum256([]byte(token)), uiCSRF: webui.NewCSRFToken()}
	srv.receiver = dispatcher.NewPaused(dispatcher.Config{Store: s, Git: srv.git, DataDir: s.DataDir})
	if len(adminUser) > 0 {
		srv.adminUser = adminUser[0]
	}
	return srv
}

// SetUINoAuth enables unauthenticated UI requests from 127.0.0.1. The caller
// must also bind the listener to 127.0.0.1 only. Configure before serving.
func (s *Server) SetUINoAuth(enabled bool) { s.uiNoAuth = enabled }

// NewWithDispatcher attaches the native Shipyard event dispatcher.
func NewWithDispatcher(s *store.Store, token string, d *dispatcher.Dispatcher, adminUser ...string) *Server {
	srv := New(s, token, adminUser...)
	srv.dispatcher = d
	if d != nil {
		srv.receiver = d
	}
	return srv
}

func reply(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func message(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]string{"message": msg})
}
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && (r.URL.Path == "/healthz" || r.URL.Path == "/api/v3/healthz") {
		reply(w, 200, map[string]string{"status": "ok"})
		return
	}
	auth := strings.Fields(r.Header.Get("Authorization"))
	valid := false
	if len(auth) == 2 && (strings.EqualFold(auth[0], "Bearer") || strings.EqualFold(auth[0], "token")) {
		hash := sha256.Sum256([]byte(auth[1]))
		valid = subtle.ConstantTimeCompare(hash[:], s.tokenHash[:]) == 1
	}
	if !valid {
		if _, password, ok := r.BasicAuth(); ok {
			hash := sha256.Sum256([]byte(password))
			valid = subtle.ConstantTimeCompare(hash[:], s.tokenHash[:]) == 1
		}
	}
	tokenAuthenticated := valid
	uiPath := webui.IsUIPath(r)
	if !valid && s.uiNoAuth && uiPath {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		requestHost := r.Host
		if h, _, e := net.SplitHostPort(r.Host); e == nil {
			requestHost = h
		}
		valid = err == nil && host == "127.0.0.1" && (requestHost == "127.0.0.1" || strings.EqualFold(requestHost, "localhost"))
	}
	if !valid {
		w.Header().Set("WWW-Authenticate", `Basic realm="DryDock"`)
		message(w, 401, "Requires authentication")
		return
	}
	if uiPath {
		// Only a request carrying the API token may change data through the UI;
		// --ui-no-auth grants loopback browsers read access alone.
		webui.Handler{Store: s.store, Backend: uiBackend{s}, Writable: tokenAuthenticated, CSRF: s.uiCSRF, Viewer: s.adminUser}.ServeHTTP(w, r)
		return
	}
	s.api(w, r)
}

// api routes an authenticated GitHub REST v3 or smart-HTTP git request.
func (s *Server) api(w http.ResponseWriter, r *http.Request) {
	escaped := r.URL.EscapedPath()
	lower := strings.ToLower(escaped)
	if strings.Contains(lower, "%5c") || strings.Contains(lower, "%00") {
		message(w, 400, "Invalid repository name")
		return
	}
	if strings.HasPrefix(escaped, "/api/v3/") {
		escaped = strings.TrimPrefix(escaped, "/api/v3")
	}
	parts := strings.Split(strings.TrimPrefix(escaped, "/"), "/")
	for i := range parts {
		var err error
		parts[i], err = url.PathUnescape(parts[i])
		if err != nil {
			message(w, 400, "Invalid path")
			return
		}
	}
	if len(parts) == 2 && parts[0] == "search" && parts[1] == "issues" && r.Method == http.MethodGet {
		s.searchIssues(w, r)
		return
	}
	service := ""
	if len(parts) >= 3 {
		service = strings.Join(parts[2:], "/")
	}
	smartService := (service == "info/refs" && r.Method == http.MethodGet) || ((service == "git-upload-pack" || service == "git-receive-pack") && r.Method == http.MethodPost)
	if len(parts) >= 3 && strings.HasSuffix(parts[1], ".git") && (parts[0] != "repos" || smartService) {
		if strings.Contains(lower, "%2f") {
			message(w, 400, "Invalid repository name")
			return
		}
		if !smartService {
			message(w, 404, "Not Found")
			return
		}
		s.mu.RLock()
		defer s.mu.RUnlock()
		owner, name := parts[0], strings.TrimSuffix(parts[1], ".git")
		if !store.ValidName(owner) || !store.ValidName(name) {
			message(w, 400, "Invalid repository name")
			return
		}
		repo, err := s.store.Repo(r.Context(), owner, name)
		if err != nil {
			handleError(w, err)
			return
		}
		// Use the canonical database spelling for case-insensitive lookups.
		r2 := r.Clone(r.Context())
		u := *r.URL
		r2.URL = &u
		r2.URL.Path = "/" + repo.Owner.Login + "/" + repo.Name + ".git/" + strings.Join(parts[2:], "/")
		r2.URL.RawPath = ""
		// CGI requires a known length; git uses chunked requests for large pushes.
		if r2.ContentLength < 0 {
			tmp, err := os.CreateTemp("", "drydock-git-*")
			if err != nil {
				handleError(w, err)
				return
			}
			defer func() { tmp.Close(); os.Remove(tmp.Name()) }()
			n, err := io.Copy(tmp, r2.Body)
			if err != nil {
				message(w, 400, "Invalid request body")
				return
			}
			if _, err = tmp.Seek(0, io.SeekStart); err != nil {
				handleError(w, err)
				return
			}
			r2.Body = tmp
			r2.ContentLength = n
			r2.TransferEncoding = nil
		}
		gitPath, err := exec.LookPath("git")
		if err != nil {
			handleError(w, err)
			return
		}
		handler := &cgi.Handler{Path: gitPath, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + s.git.Root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=drydock"}}
		if service != "git-receive-pack" {
			handler.ServeHTTP(w, r2)
			return
		}
		if _, err = s.receiver.BeginReceive(r.Context(), repo.ID, repo.Owner.Login, repo.Name); err != nil {
			handleError(w, err)
			return
		}
		defer s.receiver.EndReceive(repo.ID)
		handler.ServeHTTP(w, r2)
		return
	}
	if len(parts) == 1 && parts[0] == "repos" && r.Method == http.MethodPost {
		s.create(w, r)
		return
	}
	if len(parts) >= 3 && parts[0] == "repos" {
		owner, name := parts[1], parts[2]
		if !store.ValidName(owner) || !store.ValidName(name) {
			message(w, 400, "Invalid repository name")
			return
		}
		if len(parts) >= 4 && (parts[3] == "issues" || parts[3] == "labels") {
			s.issueRoutes(w, r, owner, name, parts[3:])
			return
		}
		if len(parts) >= 4 && parts[3] == "pulls" {
			s.pullRoutes(w, r, owner, name, parts[3:])
			return
		}
		if len(parts) >= 4 && parts[3] == "actions" {
			s.actionRoutes(w, r, owner, name, parts[3:])
			return
		}
		if len(parts) >= 5 && parts[3] == "commits" && len(parts) == 6 {
			switch parts[5] {
			case "check-runs":
				s.checkRunRoutes(w, r, owner, name, parts[4])
				return
			case "statuses":
				if r.Method == http.MethodGet {
					s.statusesList(w, r, owner, name, parts[4])
				} else {
					s.statusRoutes(w, r, owner, name, parts[4])
				}
				return
			case "status":
				if r.Method == http.MethodGet {
					s.statusRoutes(w, r, owner, name, parts[4])
					return
				}
			}
		}
		if len(parts) == 5 && parts[3] == "check-runs" && (r.Method == http.MethodGet || r.Method == http.MethodPatch) {
			s.checkRunItem(w, r, owner, name, parts[4])
			return
		}
		if len(parts) > 3 && (parts[3] == "git" || parts[3] == "branches" || parts[3] == "contents") {
			// Branches and refs are ref paths whose slashes may arrive percent-encoded;
			// the ref validators reject traversal and option injection. Contents stay
			// segment-based, so an encoded slash there remains ambiguous.
			if parts[3] == "contents" && strings.Contains(lower, "%2f") {
				message(w, 400, "Invalid repository name")
				return
			}
			s.mu.RLock()
			defer s.mu.RUnlock()
			s.gitAPI(w, r, owner, name, parts[3:])
			return
		}
		if len(parts) == 3 {
			switch r.Method {
			case http.MethodGet:
				s.get(w, r, owner, name)
				return
			case http.MethodPatch:
				s.patch(w, r, owner, name)
				return
			}
		}
		if len(parts) == 6 && parts[3] == "collaborators" && parts[5] == "permission" && r.Method == http.MethodGet {
			if !store.ValidName(parts[4]) {
				message(w, 400, "Invalid username")
				return
			}
			if _, err := s.store.Repo(r.Context(), owner, name); err != nil {
				handleError(w, err)
				return
			}
			permission := "none"
			if s.adminUser != "" && strings.EqualFold(parts[4], s.adminUser) {
				permission = "admin"
			}
			reply(w, 200, map[string]string{"permission": permission})
			return
		}
	}
	message(w, 404, "Not Found")
}

var errNameTaken = errors.New("repository path already exists")

type input struct {
	Owner               string  `json:"owner"`
	Name                string  `json:"name"`
	Private             *bool   `json:"private"`
	DefaultBranch       *string `json:"default_branch"`
	DeleteBranchOnMerge *bool   `json:"delete_branch_on_merge"`
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	d := json.NewDecoder(r.Body)
	if err := d.Decode(v); err != nil {
		message(w, 400, "Invalid JSON")
		return false
	}
	if err := d.Decode(&struct{}{}); err != io.EOF {
		message(w, 400, "Invalid JSON")
		return false
	}
	return true
}
func validBranch(p *string) bool {
	return p == nil || gitstore.ValidRef(*p)
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var in input
	if !decode(w, r, &in) {
		return
	}
	if !store.ValidName(in.Owner) || !store.ValidName(in.Name) || !validBranch(in.DefaultBranch) {
		message(w, 422, "Validation Failed")
		return
	}
	branch := "main"
	if in.DefaultBranch != nil {
		branch = *in.DefaultBranch
	}
	private := in.Private != nil && *in.Private
	del := in.DeleteBranchOnMerge != nil && *in.DeleteBranchOnMerge
	s.mu.Lock()
	defer s.mu.Unlock()
	initialized := false
	repo, err := s.store.CreateRepoInitialized(r.Context(), in.Owner, in.Name, private, branch, del, func(repo store.Repo) error {
		err := s.git.Init(r.Context(), repo.Owner.Login, repo.Name, repo.DefaultBranch)
		initialized = err == nil
		return err
	})
	if err != nil {
		if initialized {
			_ = os.RemoveAll(s.git.Path(in.Owner, in.Name))
		}
		handleError(w, err)
		return
	}
	reply(w, 201, repo)
}
func (s *Server) get(w http.ResponseWriter, r *http.Request, owner, name string) {
	repo, err := s.store.Repo(r.Context(), owner, name)
	if err != nil {
		handleError(w, err)
		return
	}
	reply(w, 200, repo)
}
func (s *Server) patch(w http.ResponseWriter, r *http.Request, owner, name string) {
	var in struct {
		Name                *string `json:"name"`
		Private             *bool   `json:"private"`
		DefaultBranch       *string `json:"default_branch"`
		DeleteBranchOnMerge *bool   `json:"delete_branch_on_merge"`
	}
	if !decode(w, r, &in) {
		return
	}
	if (in.Name != nil && !store.ValidName(*in.Name)) || !validBranch(in.DefaultBranch) {
		message(w, 422, "Validation Failed")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldPath, newPath string
	var previousBranch, headOwner, headRepo string
	changedHead := false
	moved := false
	repo, err := s.store.UpdateRepoPrepared(r.Context(), owner, name, in.Name, in.Private, in.DefaultBranch, in.DeleteBranchOnMerge, func(old, updated store.Repo) error {
		if old.DefaultBranch != updated.DefaultBranch {
			if err := s.git.SetHEAD(r.Context(), old.Owner.Login, old.Name, updated.DefaultBranch); err != nil {
				return err
			}
			previousBranch, headOwner, headRepo = old.DefaultBranch, old.Owner.Login, old.Name
			changedHead = true
		}
		if old.Name == updated.Name {
			return nil
		}
		oldPath, newPath = s.git.Path(old.Owner.Login, old.Name), s.git.Path(updated.Owner.Login, updated.Name)
		// Never overwrite another repository, including a stale on-disk directory.
		if info, err := os.Stat(newPath); err == nil {
			oldInfo, oldErr := os.Stat(oldPath)
			if oldErr != nil || !os.SameFile(info, oldInfo) {
				return errNameTaken
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := os.Rename(oldPath, newPath); err != nil {
			return err
		}
		moved = true
		return nil
	})
	if err != nil {
		if moved {
			_ = os.Rename(newPath, oldPath)
		}
		if changedHead {
			_ = s.git.SetHEAD(context.Background(), headOwner, headRepo, previousBranch)
		}
		if errors.Is(err, errNameTaken) {
			message(w, 422, "Validation Failed")
			return
		}
		handleError(w, err)
		return
	}
	reply(w, 200, repo)
}
func handleError(w http.ResponseWriter, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		message(w, 404, "Not Found")
		return
	}
	var se *sqlite.Error
	if errors.As(err, &se) && se.Code()&255 == 19 {
		message(w, 422, "Validation Failed")
		return
	}
	message(w, 500, "Internal Server Error")
}
