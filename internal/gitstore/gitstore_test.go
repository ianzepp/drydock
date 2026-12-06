package gitstore

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ianzepp/drydock/internal/store"
)

// initFixture creates an existing repository independently of publication.
func initFixture(t *testing.T, g *Store, owner, repo, branch string) {
	t.Helper()
	path := g.Path(owner, repo)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "--bare", "--initial-branch="+branch, "--", path).CombinedOutput(); err != nil {
		t.Fatalf("init fixture: %s: %v", out, err)
	}
}

func publicationUnsupported() bool { return runtime.GOOS != "linux" && runtime.GOOS != "darwin" }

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
	err := s.Init(ctx, "owner", "repo", "main")
	if publicationUnsupported() {
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("expected unsupported publication, got %v", err)
		}
		if _, err := os.Lstat(s.Path("owner", "repo")); !os.IsNotExist(err) {
			t.Fatalf("unexpected destination: %v", err)
		}
		initFixture(t, s, "owner", "repo", "main")
	} else if err != nil {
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
	if publicationUnsupported() {
		initFixture(t, g, "owner", "existing", "different")
		if err := g.ProvisionExisting(ctx, db); !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("expected unsupported publication, got %v", err)
		}
		if _, err := os.Lstat(g.Path("owner", "missing")); !os.IsNotExist(err) {
			t.Fatalf("unexpected destination: %v", err)
		}
		initFixture(t, g, "owner", "missing", "release/v1")
	} else if err := g.Init(ctx, "owner", "existing", "different"); err != nil {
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

func TestProvisionExistingRejectsEmptyDirectory(t *testing.T) {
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
	path := g.Path("owner", "repo")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	err = g.ProvisionExisting(ctx, db)
	if err == nil {
		t.Fatal("accepted an empty directory as a repository")
	}
	if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "usable bare repository") {
		t.Fatalf("error is not actionable: %v", err)
	}
	entries, err := os.ReadDir(path)
	if err != nil || len(entries) != 0 {
		t.Fatalf("invalid path was overwritten: %v %v", entries, err)
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	err = g.ProvisionExisting(ctx, db)
	if publicationUnsupported() {
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("expected unsupported publication, got %v", err)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("unexpected destination: %v", err)
		}
	} else if err != nil {
		t.Fatal(err)
	} else {
		head, err := os.ReadFile(filepath.Join(path, "HEAD"))
		if err != nil || string(head) != "ref: refs/heads/main\n" {
			t.Fatalf("HEAD: %q %v", head, err)
		}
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
	err = g.ProvisionExisting(ctx, db)
	if publicationUnsupported() {
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("expected unsupported publication, got %v", err)
		}
		if _, err := os.Lstat(g.Path("owner", "repo")); !os.IsNotExist(err) {
			t.Fatalf("unexpected destination: %v", err)
		}
	} else {
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(g.Path("owner", "repo"), "HEAD")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInterruptedInitIsNotPublished(t *testing.T) {
	if os.Getenv("DRYDOCK_INIT_HELPER") == "1" {
		_ = New(os.Getenv("DRYDOCK_INIT_DIR")).Init(context.Background(), "owner", "repo", "main")
		os.Exit(0)
	}
	dir := t.TempDir()
	bin := t.TempDir()
	marker := filepath.Join(dir, "started")
	script := "#!/bin/sh\necho $$ > \"$DRYDOCK_INIT_MARKER\"\nexec /bin/sleep 60\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestInterruptedInitIsNotPublished$")
	cmd.Env = append(os.Environ(), "DRYDOCK_INIT_HELPER=1", "DRYDOCK_INIT_DIR="+dir, "DRYDOCK_INIT_MARKER="+marker, "PATH="+bin)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	var pidBytes []byte
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		pidBytes, err = os.ReadFile(marker)
		if err == nil && len(strings.TrimSpace(string(pidBytes))) > 0 {
			break
		}
	}
	if err != nil || len(strings.TrimSpace(string(pidBytes))) == 0 {
		t.Fatalf("initialization did not start: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
	}()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	g := New(dir)
	if _, err := os.Lstat(g.Path("owner", "repo")); !os.IsNotExist(err) {
		t.Fatalf("interrupted initialization published final path: %v", err)
	}
	db, err := store.Open(filepath.Join(dir, "drydock.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.CreateRepo(context.Background(), "owner", "repo", false, "release/v1", false); err != nil {
		t.Fatal(err)
	}
	err = g.ProvisionExisting(context.Background(), db)
	if publicationUnsupported() {
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("expected unsupported publication, got %v", err)
		}
		if _, err := os.Lstat(g.Path("owner", "repo")); !os.IsNotExist(err) {
			t.Fatalf("unexpected destination: %v", err)
		}
	} else {
		if err != nil {
			t.Fatal(err)
		}
		head, err := os.ReadFile(filepath.Join(g.Path("owner", "repo"), "HEAD"))
		if err != nil || string(head) != "ref: refs/heads/release/v1\n" {
			t.Fatalf("HEAD: %q %v", head, err)
		}
	}
}

func TestPublishDoesNotReplaceEmptyDirectory(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source"), filepath.Join(dir, "destination")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dst, 0700); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplace(src, dst); !os.IsExist(err) {
		t.Fatalf("expected existing destination error, got %v", err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("source was moved: %v", err)
	}
}

func TestRenameNoReplaceFallbackDoesNotReplace(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source"), filepath.Join(dir, "destination")
	for path, marker := range map[string]string{src: "source", dst: "destination"} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "marker"), []byte(marker), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := renameNoReplaceFallback(src, dst); !os.IsExist(err) {
		t.Fatalf("expected existing destination error, got %v", err)
	}
	for path, want := range map[string]string{src: "source", dst: "destination"} {
		marker, err := os.ReadFile(filepath.Join(path, "marker"))
		if err != nil || string(marker) != want {
			t.Fatalf("%s marker: %q %v", path, marker, err)
		}
	}
}

func TestRenameNoReplaceFallbackPublishesMissingDestination(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source"), filepath.Join(dir, "destination")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "marker"), []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplaceFallback(src, dst); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("expected unsupported, got %v", err)
	}
	if _, err := os.Lstat(dst); !os.IsNotExist(err) {
		t.Fatalf("destination was created: %v", err)
	}
	marker, err := os.ReadFile(filepath.Join(src, "marker"))
	if err != nil || string(marker) != "source" {
		t.Fatalf("source marker: %q %v", marker, err)
	}
}

func TestRenameNoReplaceFallbackDoesNotReplaceEmptyDestination(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source"), filepath.Join(dir, "destination")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dst, 0700); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplaceFallback(src, dst); !os.IsExist(err) {
		t.Fatalf("expected existing destination error, got %v", err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("source was moved: %v", err)
	}
}

func TestRenameNoReplaceFallbackDoesNotExposePlaceholder(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source"), filepath.Join(dir, "destination")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	called := false
	err := publishFallback(src, dst, func() {
		called = true
		if _, err := os.Lstat(dst); !os.IsNotExist(err) {
			t.Fatalf("destination visible before publication: %v", err)
		}
	})
	if !called || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("called=%v, expected unsupported, got %v", called, err)
	}
	if _, err := os.Lstat(dst); !os.IsNotExist(err) {
		t.Fatalf("destination left behind: %v", err)
	}
	if _, err := os.Lstat(src); err != nil {
		t.Fatalf("source changed: %v", err)
	}
}

func TestRenameNoReplaceFallbackConcurrentRecreation(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source"), filepath.Join(dir, "destination")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "marker"), []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	var replacement os.FileInfo
	err := publishFallback(src, dst, func() {
		if err := os.Mkdir(dst, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(dst); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dst, 0700); err != nil {
			t.Fatal(err)
		}
		var err error
		replacement, err = os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("expected unsupported, got %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil || replacement == nil || !os.SameFile(replacement, info) {
		t.Fatalf("replacement directory changed: %v", err)
	}
	entries, err := os.ReadDir(dst)
	if err != nil || len(entries) != 0 {
		t.Fatalf("destination not empty: %v %v", entries, err)
	}
	marker, err := os.ReadFile(filepath.Join(src, "marker"))
	if err != nil || string(marker) != "source" {
		t.Fatalf("source marker: %q %v", marker, err)
	}
}

func TestRenameNoReplaceFallbackConcurrentNonemptyDestination(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source"), filepath.Join(dir, "destination")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "marker"), []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	err := publishFallback(src, dst, func() {
		if err := os.Mkdir(dst, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, "marker"), []byte("racing"), 0600); err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("expected unsupported, got %v", err)
	}
	for path, want := range map[string]string{src: "source", dst: "racing"} {
		marker, err := os.ReadFile(filepath.Join(path, "marker"))
		if err != nil || string(marker) != want {
			t.Fatalf("%s marker: %q %v", path, marker, err)
		}
	}
}

func TestInitDoesNotOverwriteConcurrentPath(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := t.TempDir()
	g := New(dir)
	script := "#!/bin/sh\n\"$REAL_GIT\" \"$@\" || exit $?\n/bin/mkdir \"$DEST\"\nprintf preserved > \"$DEST/marker\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("REAL_GIT", realGit)
	t.Setenv("DEST", g.Path("owner", "repo"))
	err = g.Init(context.Background(), "owner", "repo", "main")
	if !os.IsExist(err) || !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected existing path error, got %v", err)
	}
	pathErr, ok := err.(*os.PathError)
	if !ok || pathErr.Op != "publish" || pathErr.Path != g.Path("owner", "repo") || pathErr.Err != os.ErrExist {
		t.Fatalf("expected single publish PathError wrapping os.ErrExist, got %#v", err)
	}
	marker, err := os.ReadFile(filepath.Join(g.Path("owner", "repo"), "marker"))
	if err != nil || string(marker) != "preserved" {
		t.Fatalf("marker: %q %v", marker, err)
	}
	entries, err := os.ReadDir(filepath.Dir(g.Path("owner", "repo")))
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary initialization not cleaned up: %v %v", entries, err)
	}
}

func TestProvisionExistingConcurrentPath(t *testing.T) {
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
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	g := New(dir)
	bin := t.TempDir()
	script := "#!/bin/sh\n\"$REAL_GIT\" \"$@\" || exit $?\nif [ \"$1\" = init ]; then\n  \"$REAL_GIT\" init --bare \"$DEST\" || exit $?\n  printf preserved > \"$DEST/marker\"\nfi\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("REAL_GIT", realGit)
	t.Setenv("DEST", g.Path("owner", "repo"))
	if err := g.ProvisionExisting(ctx, db); err != nil {
		t.Fatalf("provision concurrent destination: %v", err)
	}
	out, err := exec.Command(realGit, "--git-dir="+g.Path("owner", "repo"), "rev-parse", "--is-bare-repository").Output()
	if err != nil || strings.TrimSpace(string(out)) != "true" {
		t.Fatalf("destination is not a bare repository: %q %v", out, err)
	}
	marker, err := os.ReadFile(filepath.Join(g.Path("owner", "repo"), "marker"))
	if err != nil || string(marker) != "preserved" {
		t.Fatalf("marker: %q %v", marker, err)
	}
	entries, err := os.ReadDir(filepath.Dir(g.Path("owner", "repo")))
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary initialization not cleaned up: %v %v", entries, err)
	}
}

func TestInitPreservesPublishFailure(t *testing.T) {
	dir := t.TempDir()
	bin := t.TempDir()
	script := "#!/bin/sh\nfor arg do :; done\n/bin/rm -rf \"$arg\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	g := New(dir)
	err := g.Init(context.Background(), "owner", "repo", "main")
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != "publish" || pathErr.Path != g.Path("owner", "repo") || !errors.Is(err, os.ErrNotExist) || os.IsExist(err) {
		t.Fatalf("expected preserved missing-source publish error, got %v", err)
	}
}
