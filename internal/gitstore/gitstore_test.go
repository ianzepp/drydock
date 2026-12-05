package gitstore

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ianzepp/drydock/internal/store"
)

func TestValidationAndInit(t *testing.T) {
	for _, v := range []string{"", "-x", "/a", "a..b", "a//b", "a/.b", "a.lock", "a@{b", "a\x00b", "a\\b", "a b", "a~b"} {
		if ValidRef(v) {
			t.Errorf("accepted ref %q", v)
		}
	}
	for _, v := range []string{"main", "feature/nested", "refs/heads/main", "0123456789abcdef0123456789abcdef01234567"} {
		if !ValidRef(v) {
			t.Errorf("rejected ref %q", v)
		}
	}
	for _, v := range []string{"", "feature/", "feature.", "feature.lock", "@"} {
		if !ValidRefPrefix(v) {
			t.Errorf("rejected prefix %q", v)
		}
	}
	for _, v := range []string{"/", "a//", "a.lock/", "-x", "a..b"} {
		if ValidRefPrefix(v) {
			t.Errorf("accepted prefix %q", v)
		}
	}
	for _, v := range []string{"", "/a", "../a", "a..b", "-x", "a/-x", "a//b", "a\x00b", "a\\b"} {
		if ValidPath(v) {
			t.Errorf("accepted path %q", v)
		}
	}
	for _, v := range []string{"file", "docs/a b.txt", "a/[x]"} {
		if !ValidPath(v) {
			t.Errorf("rejected path %q", v)
		}
	}
	s := New(t.TempDir())
	ctx := context.Background()
	for _, v := range []string{"../bad", "-bad", "a/b", "a\x00b"} {
		if s.Init(ctx, v, "repo", "main") == nil {
			t.Errorf("accepted owner %q", v)
		}
		if _, err := s.Run(ctx, "owner", v, "status"); err == nil {
			t.Errorf("accepted repo %q", v)
		}
	}
	if err := s.Init(ctx, "owner", "repo", "main"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(s.Path("owner", "repo"), "HEAD"))
	if err != nil || string(b) != "ref: refs/heads/main\n" {
		t.Fatalf("HEAD: %q %v", b, err)
	}
	if err := s.Init(ctx, "owner", "repo", "main"); err == nil {
		t.Fatal("reinitialized existing repo")
	}
}

func TestProvisionExisting(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "drydock.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, r := range []struct{ name, branch string }{{"missing", "release/v1"}, {"existing", "main"}} {
		if _, err := db.CreateRepo(ctx, "owner", r.name, false, r.branch, false); err != nil {
			t.Fatal(err)
		}
	}
	g := New(dir)
	if err := g.Init(ctx, "owner", "existing", "different"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := g.ProvisionExisting(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]string{"missing": "ref: refs/heads/release/v1\n", "existing": "ref: refs/heads/different\n"} {
		head, err := os.ReadFile(filepath.Join(g.Path("owner", name), "HEAD"))
		if err != nil || string(head) != want {
			t.Fatalf("%s HEAD: %q %v", name, head, err)
		}
	}
	if _, err := db.CreateRepo(ctx, "bad", "repo", false, "main", false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.Root, "bad"), []byte("block"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := g.ProvisionExisting(ctx, db); err == nil {
		t.Fatal("expected parent path error")
	}
}

func TestProvisionExistingInitFailureCanRetry(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "drydock.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.CreateRepo(ctx, "owner", "repo", false, "main", false); err != nil {
		t.Fatal(err)
	}
	g := New(dir)
	path := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir())
	if err := g.ProvisionExisting(ctx, db); err == nil {
		t.Fatal("expected git initialization to fail")
	}
	if _, err := os.Lstat(g.Path("owner", "repo")); !os.IsNotExist(err) {
		t.Fatalf("failed initialization left a path: %v", err)
	}
	t.Setenv("PATH", path)
	if err := g.ProvisionExisting(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(g.Path("owner", "repo"), "HEAD")); err != nil {
		t.Fatal(err)
	}
}
