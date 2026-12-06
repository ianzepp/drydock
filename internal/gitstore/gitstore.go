// Package gitstore manages bare git repositories.
package gitstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ianzepp/drydock/internal/store"
)

type Store struct{ Root string }

func New(dir string) *Store {
	root, err := filepath.Abs(filepath.Join(dir, "repos"))
	if err != nil {
		root = filepath.Join(dir, "repos")
	}
	return &Store{Root: root}
}
func (s *Store) Path(owner, repo string) string { return filepath.Join(s.Root, owner, repo+".git") }
func (s *Store) Init(ctx context.Context, owner, repo, branch string) error {
	if !store.ValidName(owner) || !store.ValidName(repo) || !ValidRef(branch) {
		return errors.New("invalid name or branch")
	}
	p := s.Path(owner, repo)
	if _, err := os.Lstat(p); err == nil {
		return &os.PathError{Op: "publish", Path: p, Err: os.ErrExist}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(p), ".drydock-init-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := exec.CommandContext(ctx, "git", "init", "--bare", "--initial-branch="+branch, "--", tmp).Run(); err != nil {
		return err
	}
	if err := renameNoReplace(tmp, p); err != nil {
		if errors.Is(err, os.ErrExist) {
			err = os.ErrExist
		}
		return &os.PathError{Op: "publish", Path: p, Err: err}
	}
	return nil
}

// ProvisionExisting initializes missing repositories retained in the metadata database.
// Init publishes atomically without replacing an existing path, so an occupied path is
// accepted only when git can use it as a bare repository.
func (s *Store) ProvisionExisting(ctx context.Context, db *store.Store) error {
	rows, err := db.DB.QueryContext(ctx, `SELECT owner, name, default_branch FROM repos`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var owner, name, branch string
		if err := rows.Scan(&owner, &name, &branch); err != nil {
			return err
		}
		if err := s.Init(ctx, owner, name, branch); err != nil {
			var pathErr *os.PathError
			if errors.As(err, &pathErr) && pathErr.Op == "publish" && pathErr.Path == s.Path(owner, name) && os.IsExist(err) {
				if err := s.checkBare(ctx, owner, name); err != nil {
					return fmt.Errorf("provision repository %s/%s: %s is not a usable bare repository: %w", owner, name, s.Path(owner, name), err)
				}
				continue
			}
			return fmt.Errorf("provision repository %s/%s: %w", owner, name, err)
		}
	}
	return rows.Err()
}

// checkBare reports whether an existing path is a bare repository git can operate on.
// It only inspects the path; an invalid repository is left untouched for an operator to fix.
func (s *Store) checkBare(ctx context.Context, owner, repo string) error {
	out, err := s.Run(ctx, owner, repo, "rev-parse", "--is-bare-repository")
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return fmt.Errorf("%s: %w", strings.TrimSpace(string(exitErr.Stderr)), err)
		}
		return err
	}
	if strings.TrimSpace(string(out)) != "true" {
		return errors.New("git reports the path is not a bare repository")
	}
	cmd := exec.CommandContext(ctx, "git", "--git-dir="+s.Path(owner, repo), "for-each-ref", "--format=%(refname)", "refs/heads/")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err = cmd.Output()
	if err != nil {
		return fmt.Errorf("list branch tips: %s: %w", strings.TrimSpace(stderr.String()), err)
	}
	// Git can skip broken refs with only a warning and a successful exit status.
	if stderr.Len() != 0 {
		return fmt.Errorf("list branch tips: %s", strings.TrimSpace(stderr.String()))
	}
	for _, ref := range strings.Fields(string(out)) {
		if _, err := s.Run(ctx, owner, repo, "cat-file", "commit", ref+"^{commit}"); err != nil {
			return fmt.Errorf("branch %s does not resolve to a readable commit: %w", ref, err)
		}
	}
	return nil
}

// SetHEAD points the bare repository at its configured default branch.
func (s *Store) SetHEAD(ctx context.Context, owner, repo, branch string) error {
	if !ValidRef(branch) {
		return errors.New("invalid branch")
	}
	_, err := s.Run(ctx, owner, repo, "symbolic-ref", "--", "HEAD", "refs/heads/"+branch)
	return err
}
func ValidRef(s string) bool {
	if s == "" || s == "@" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "/") || strings.HasSuffix(s, ".") || strings.Contains(s, "..") || strings.Contains(s, "@{") {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r == 127 || strings.ContainsRune("~^:?*[\\", r) {
			return false
		}
	}
	for _, p := range strings.Split(s, "/") {
		if p == "" || strings.HasPrefix(p, ".") || strings.HasSuffix(p, ".lock") {
			return false
		}
	}
	return true
}

// ValidRefPrefix accepts partial final components while rejecting invalid complete components.
func ValidRefPrefix(s string) bool {
	if s == "" {
		return true
	}
	if strings.HasSuffix(s, "/") {
		return ValidRef(strings.TrimSuffix(s, "/"))
	}
	return ValidRef(s + "x")
}
func ValidPath(s string) bool {
	if s == "" || strings.HasPrefix(s, "/") || strings.Contains(s, "..") || strings.ContainsAny(s, "\x00\\") {
		return false
	}
	for _, p := range strings.Split(s, "/") {
		if p == "" || p == "." || strings.HasPrefix(p, "-") {
			return false
		}
	}
	return true
}
func (s *Store) Run(ctx context.Context, owner, repo string, args ...string) ([]byte, error) {
	return s.RunInput(ctx, owner, repo, "", nil, args...)
}

// RunInput runs a git command with optional stdin and additional environment.
func (s *Store) RunInput(ctx context.Context, owner, repo, stdin string, env []string, args ...string) ([]byte, error) {
	if !store.ValidName(owner) || !store.ValidName(repo) {
		return nil, errors.New("invalid name")
	}
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir=" + s.Path(owner, repo)}, args...)...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	return cmd.Output()
}
