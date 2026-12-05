// Package server implements the DryDock HTTP API.
package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/ianzepp/drydock/internal/store"
	sqlite "modernc.org/sqlite"
)

type Server struct {
	store     *store.Store
	tokenHash [32]byte
	adminUser string
}

func New(s *store.Store, token string, adminUser ...string) *Server {
	srv := &Server{store: s, tokenHash: sha256.Sum256([]byte(token))}
	if len(adminUser) > 0 {
		srv.adminUser = adminUser[0]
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
		message(w, 401, "Requires authentication")
		return
	}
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
	if p == nil {
		return true
	}
	name := *p
	if name == "" || name == "@" || strings.HasPrefix(name, "-") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") || strings.Contains(name, "@{") {
		return false
	}
	for _, r := range name {
		if r <= ' ' || r == 127 || strings.ContainsRune("~^:?*[\\", r) {
			return false
		}
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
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
	repo, err := s.store.CreateRepo(r.Context(), in.Owner, in.Name, private, branch, del)
	if err != nil {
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
	repo, err := s.store.UpdateRepo(r.Context(), owner, name, in.Name, in.Private, in.DefaultBranch, in.DeleteBranchOnMerge)
	if err != nil {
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
