package server

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"strings"

	"github.com/ianzepp/drydock/internal/gitstore"
)

type gitObject struct {
	SHA  string `json:"sha"`
	Type string `json:"type"`
	URL  string `json:"url"`
}
type gitRef struct {
	Ref    string    `json:"ref"`
	URL    string    `json:"url"`
	Object gitObject `json:"object"`
}

func apiRoot(r *http.Request, owner, name string) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	prefix := ""
	if strings.HasPrefix(r.URL.Path, "/api/v3/") {
		prefix = "/api/v3"
	}
	return scheme + "://" + r.Host + prefix + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
}
func (s *Server) refs(r *http.Request, owner, name string) ([]gitRef, error) {
	out, err := s.git.Run(r.Context(), owner, name, "for-each-ref", "--format=%(refname)%00%(objectname)%00%(objecttype)", "--", "refs/heads/")
	if err != nil {
		return nil, err
	}
	refs := make([]gitRef, 0)
	root := apiRoot(r, owner, name)
	for _, line := range strings.Split(strings.TrimSuffix(string(out), "\n"), "\n") {
		fields := strings.Split(line, "\x00")
		if len(fields) != 3 {
			continue
		}
		ref, sha, kind := fields[0], fields[1], fields[2]
		components := strings.Split(strings.TrimPrefix(ref, "refs/"), "/")
		for i := range components {
			components[i] = url.PathEscape(components[i])
		}
		refs = append(refs, gitRef{Ref: ref, URL: root + "/git/refs/" + strings.Join(components, "/"), Object: gitObject{SHA: sha, Type: kind, URL: root + "/git/commits/" + sha}})
	}
	return refs, nil
}
func (s *Server) gitAPI(w http.ResponseWriter, r *http.Request, owner, name string, parts []string) {
	repo, err := s.store.Repo(r.Context(), owner, name)
	if err != nil {
		handleError(w, err)
		return
	}
	owner, name = repo.Owner.Login, repo.Name
	if parts[0] == "contents" && r.Method == http.MethodGet {
		file := strings.Join(parts[1:], "/")
		ref := r.URL.Query().Get("ref")
		if ref == "" {
			ref = repo.DefaultBranch
		}
		if !gitstore.ValidPath(file) || !gitstore.ValidRef(ref) {
			message(w, 400, "Invalid ref or path")
			return
		}
		// Resolve only a validated ref or object ID; --end-of-options prevents revision option injection.
		out, err := s.git.Run(r.Context(), owner, name, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}", "--")
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				message(w, 404, "Not Found")
			} else {
				handleError(w, err)
			}
			return
		}
		sha := strings.TrimSpace(string(out))
		tree, err := s.git.Run(r.Context(), owner, name, "ls-tree", "-z", sha, "--", ":(literal)"+file)
		if err != nil {
			handleError(w, err)
			return
		}
		entry := strings.SplitN(strings.TrimSuffix(string(tree), "\x00"), "\t", 2)
		if len(entry) != 2 || entry[1] != file {
			message(w, 404, "Not Found")
			return
		}
		meta := strings.Fields(entry[0])
		if len(meta) != 3 || meta[1] != "blob" {
			message(w, 404, "Not Found")
			return
		}
		blob, err := s.git.Run(r.Context(), owner, name, "cat-file", "blob", "--", meta[2])
		if err != nil {
			handleError(w, err)
			return
		}
		reply(w, 200, map[string]any{"type": "file", "encoding": "base64", "name": path.Base(file), "path": file, "sha": meta[2], "size": len(blob), "content": base64.StdEncoding.EncodeToString(blob)})
		return
	}
	var requested string
	matching := false
	branch := false
	switch {
	case parts[0] == "branches" && r.Method == http.MethodGet:
		branch = true
		requested = strings.Join(parts[1:], "/")
	case len(parts) >= 3 && parts[0] == "git" && parts[1] == "refs" && parts[2] == "heads" && (r.Method == http.MethodGet || r.Method == http.MethodDelete):
		requested = strings.Join(parts[3:], "/")
	case len(parts) >= 3 && parts[0] == "git" && parts[1] == "matching-refs" && parts[2] == "heads" && r.Method == http.MethodGet:
		matching = true
		requested = strings.Join(parts[3:], "/")
	default:
		message(w, 404, "Not Found")
		return
	}
	if (matching && !gitstore.ValidRefPrefix(requested)) || (!matching && !gitstore.ValidRef(requested)) {
		message(w, 400, "Invalid ref")
		return
	}
	refs, err := s.refs(r, owner, name)
	if err != nil {
		handleError(w, err)
		return
	}
	full := "refs/heads/" + requested
	if matching {
		found := make([]gitRef, 0)
		for _, ref := range refs {
			if strings.HasPrefix(ref.Ref, full) {
				found = append(found, ref)
			}
		}
		reply(w, 200, found)
		return
	}
	for _, ref := range refs {
		if ref.Ref == full {
			if r.Method == http.MethodDelete {
				if ref.Ref == "refs/heads/"+repo.DefaultBranch {
					message(w, 422, "Reference does not exist")
					return
				}
				if _, err := s.git.Run(r.Context(), owner, name, "update-ref", "-d", "--", ref.Ref, ref.Object.SHA); err != nil {
					handleError(w, fmt.Errorf("delete ref: %w", err))
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if branch {
				reply(w, 200, map[string]any{"name": requested, "commit": map[string]string{"sha": ref.Object.SHA}})
			} else {
				reply(w, 200, ref)
			}
			return
		}
	}
	message(w, 404, "Not Found")
}
