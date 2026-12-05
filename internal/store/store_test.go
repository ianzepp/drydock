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
	recordIDs := make(chan int64, count)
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
			id, n, err := db.CreateNumbered(ctx, r.ID, kind, fmt.Sprint(i))
			if err != nil {
				errs <- err
				return
			}
			recordIDs <- id
			numbers <- n
		}(i)
	}
	wg.Wait()
	close(errs)
	close(numbers)
	close(recordIDs)
	idsSeen := map[int64]bool{}
	for id := range recordIDs {
		if idsSeen[id] {
			t.Errorf("duplicate issue/pull ID %d", id)
		}
		idsSeen[id] = true
	}
	if len(idsSeen) != count {
		t.Errorf("got %d IDs, want %d", len(idsSeen), count)
	}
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

func TestIssueMetadataMigrationBackfillsExistingRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{`DROP TRIGGER issues_details_create`, `DROP TRIGGER comments_details_create`, `DROP TRIGGER pull_request_details_create`, `DROP TRIGGER pull_request_details_update`, `DROP TABLE issue_details`, `DROP TABLE comment_details`, `DROP TABLE pull_request_details`, `DROP TABLE pull_request_labels`} {
		if _, err = s.DB.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	repo, err := s.CreateRepo(t.Context(), "acme", "demo", false, "main", false)
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := s.CreateNumbered(t.Context(), repo.ID, "issue", "old")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB.Exec(`INSERT INTO issue_comments(issue_id,body) VALUES(?,?)`, id, "old comment"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.CreateNumbered(t.Context(), repo.ID, "pull_request", "old pull"); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, table := range []string{"issue_details", "comment_details", "pull_request_details"} {
		var user, created string
		if err = s.DB.QueryRow(`SELECT user_login,created_at FROM `+table).Scan(&user, &created); err != nil || user != "acme" || created == "" {
			t.Fatalf("%s: %q %q %v", table, user, created, err)
		}
	}
	if err = s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = s.DB.QueryRow(`SELECT count(*) FROM issue_details`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("migration not idempotent: %d %v", count, err)
	}
}

func TestMigrationSeparatesLegacyIssueAndPullIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.CreateRepo(t.Context(), "acme", "demo", false, "main", false)
	if err != nil {
		t.Fatal(err)
	}
	issueID, _, err := s.CreateNumbered(t.Context(), repo.ID, "issue", "issue")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB.Exec(`INSERT INTO pull_requests(id,repo_id,number,title) VALUES(?,?,2,'pull')`, issueID, repo.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB.Exec(`INSERT INTO pr_reviews(pull_request_id,body) VALUES(?,'review')`, issueID); err != nil {
		t.Fatal(err)
	}
	var labelID int64
	if err = s.DB.QueryRow(`INSERT INTO labels(repo_id,name) VALUES(?,'bug') RETURNING id`, repo.ID).Scan(&labelID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB.Exec(`INSERT INTO pull_request_labels VALUES(?,?)`, issueID, labelID); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var pullID int64
	if err = s.DB.QueryRow(`SELECT id FROM pull_requests`).Scan(&pullID); err != nil || pullID == issueID {
		t.Fatalf("pull id %d issue id %d: %v", pullID, issueID, err)
	}
	for _, query := range []string{`SELECT pull_request_id FROM pr_reviews`, `SELECT pull_request_id FROM pull_request_labels`, `SELECT pull_request_id FROM pull_request_details`} {
		var got int64
		if err = s.DB.QueryRow(query).Scan(&got); err != nil || got != pullID {
			t.Fatalf("%s: %d want %d: %v", query, got, pullID, err)
		}
	}
	newID, _, err := s.CreateNumbered(t.Context(), repo.ID, "issue", "new")
	if err != nil || newID <= pullID {
		t.Fatalf("new issue id %d after %d: %v", newID, pullID, err)
	}
}
