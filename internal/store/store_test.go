package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func TestMigrationAndPragmas(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err = s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"repos", "labels", "issues", "issue_labels", "issue_comments", "issue_dependencies", "sub_issues", "pull_requests", "pr_reviews", "check_runs", "commit_statuses", "workflow_runs", "workflow_jobs"} {
		var n int
		if err := s.DB.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n); err != nil || n != 1 {
			t.Fatalf("table %s: %d %v", name, n, err)
		}
	}
	for pragma, want := range map[string]string{"journal_mode": "wal", "foreign_keys": "1", "busy_timeout": "5000"} {
		var got string
		if err := s.DB.QueryRow("PRAGMA " + pragma).Scan(&got); err != nil || got != want {
			t.Fatalf("%s: %q %v", pragma, got, err)
		}
	}
	if _, err := s.DB.Exec(`INSERT INTO labels(repo_id,name) VALUES (999,'x')`); err == nil {
		t.Fatal("foreign key not enforced")
	}
}
func TestNumberingConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	ctx := context.Background()
	r, err := s.CreateRepo(ctx, "owner", "repo", false, "main", false)
	if err != nil {
		t.Fatal(err)
	}
	const count = 50
	numbers := make(chan int64, count)
	errs := make(chan error, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			kind := "issue"
			db := s
			if i%2 == 1 {
				kind = "pull_request"
				db = other
			}
			_, n, err := db.CreateNumbered(ctx, r.ID, kind, fmt.Sprint(i))
			if err != nil {
				errs <- err
				return
			}
			numbers <- n
		}(i)
	}
	wg.Wait()
	close(errs)
	close(numbers)
	for err := range errs {
		t.Error(err)
	}
	seen := map[int64]bool{}
	for n := range numbers {
		if n < 1 || n > count || seen[n] {
			t.Errorf("bad number %d", n)
		}
		seen[n] = true
	}
	if len(seen) != count {
		t.Fatalf("got %d numbers", len(seen))
	}
	var pullNumber int64
	if err := s.DB.QueryRow(`SELECT number FROM pull_requests LIMIT 1`).Scan(&pullNumber); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO issues(repo_id,number) VALUES (?,?)`, r.ID, pullNumber); err == nil {
		t.Fatal("duplicate shared number accepted")
	}
	if _, err := s.DB.Exec(`INSERT INTO issues(repo_id,number) VALUES (?,?)`, r.ID, count+2); err == nil {
		t.Fatal("skipped number accepted")
	}
	if _, err := s.DB.Exec(`UPDATE issues SET number=? WHERE repo_id=?`, count+1, r.ID); err == nil {
		t.Fatal("number mutation accepted")
	}

	if _, _, err := s.CreateNumbered(ctx, 999, "issue", "x"); err != sql.ErrNoRows {
		t.Fatalf("missing repo: %v", err)
	}
	r2, err := s.CreateRepo(ctx, "owner", "other", false, "main", false)
	if err != nil {
		t.Fatal(err)
	}
	_, n, err := s.CreateNumbered(ctx, r2.ID, "issue", "x")
	if err != nil || n != 1 {
		t.Fatalf("second repo: %d %v", n, err)
	}
}
