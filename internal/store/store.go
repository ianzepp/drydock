// Package store provides DryDock's SQLite persistence.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

type Store struct {
	DB      *sql.DB
	DataDir string
}

// Open configures every connection with foreign keys and a busy timeout.
func Open(path string) (*Store, error) {
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// Serialize writers within this process; SQLite's busy timeout handles other processes.
	db.SetMaxOpenConns(1)
	s := &Store{DB: db, DataDir: filepath.Dir(path)}
	if err = s.Migrate(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}
func (s *Store) Close() error { return s.DB.Close() }

const schema = `
CREATE TABLE IF NOT EXISTS repos (id INTEGER PRIMARY KEY AUTOINCREMENT, owner TEXT NOT NULL COLLATE NOCASE, name TEXT NOT NULL COLLATE NOCASE, private INTEGER NOT NULL DEFAULT 0, default_branch TEXT NOT NULL DEFAULT 'main', delete_branch_on_merge INTEGER NOT NULL DEFAULT 0, next_number INTEGER NOT NULL DEFAULT 1, UNIQUE(owner,name));
CREATE TABLE IF NOT EXISTS labels (id INTEGER PRIMARY KEY AUTOINCREMENT, repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE, name TEXT NOT NULL, color TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '', UNIQUE(repo_id,name));
CREATE TABLE IF NOT EXISTS issues (id INTEGER PRIMARY KEY AUTOINCREMENT, repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE, number INTEGER NOT NULL, title TEXT NOT NULL DEFAULT '', body TEXT NOT NULL DEFAULT '', state TEXT NOT NULL DEFAULT 'open', UNIQUE(repo_id,number));
CREATE TABLE IF NOT EXISTS pull_requests (id INTEGER PRIMARY KEY AUTOINCREMENT, repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE, number INTEGER NOT NULL, title TEXT NOT NULL DEFAULT '', body TEXT NOT NULL DEFAULT '', state TEXT NOT NULL DEFAULT 'open', UNIQUE(repo_id,number));
CREATE TRIGGER IF NOT EXISTS issues_number_check BEFORE INSERT ON issues BEGIN
 SELECT CASE WHEN NEW.number != (SELECT next_number FROM repos WHERE id=NEW.repo_id) THEN RAISE(ABORT, 'invalid issue number') END;
END;
CREATE TRIGGER IF NOT EXISTS issues_number_advance AFTER INSERT ON issues BEGIN
 UPDATE repos SET next_number=next_number+1 WHERE id=NEW.repo_id;
END;
CREATE TRIGGER IF NOT EXISTS pulls_number_check BEFORE INSERT ON pull_requests BEGIN
 SELECT CASE WHEN NEW.number != (SELECT next_number FROM repos WHERE id=NEW.repo_id) THEN RAISE(ABORT, 'invalid pull request number') END;
END;
CREATE TRIGGER IF NOT EXISTS pulls_number_advance AFTER INSERT ON pull_requests BEGIN
 UPDATE repos SET next_number=next_number+1 WHERE id=NEW.repo_id;
END;
CREATE TRIGGER IF NOT EXISTS issues_number_immutable BEFORE UPDATE OF repo_id, number ON issues BEGIN SELECT RAISE(ABORT, 'number is immutable'); END;
CREATE TRIGGER IF NOT EXISTS pulls_number_immutable BEFORE UPDATE OF repo_id, number ON pull_requests BEGIN SELECT RAISE(ABORT, 'number is immutable'); END;
CREATE TABLE IF NOT EXISTS issue_labels (issue_id INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE, label_id INTEGER NOT NULL REFERENCES labels(id) ON DELETE CASCADE, PRIMARY KEY(issue_id,label_id));
CREATE TABLE IF NOT EXISTS issue_comments (id INTEGER PRIMARY KEY AUTOINCREMENT, issue_id INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE, body TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS pull_issue_comments (id INTEGER PRIMARY KEY AUTOINCREMENT, pull_request_id INTEGER NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE, body TEXT NOT NULL DEFAULT '', user_login TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS issue_dependencies (issue_id INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE, depends_on_id INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE, PRIMARY KEY(issue_id,depends_on_id));
CREATE TABLE IF NOT EXISTS sub_issues (parent_id INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE, child_id INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE, PRIMARY KEY(parent_id,child_id));
CREATE TABLE IF NOT EXISTS pull_issue_assignees (pull_request_id INTEGER NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE, login TEXT NOT NULL, PRIMARY KEY(pull_request_id,login));
CREATE TABLE IF NOT EXISTS pull_issue_details (pull_request_id INTEGER PRIMARY KEY REFERENCES pull_requests(id) ON DELETE CASCADE, state_reason TEXT);
CREATE TABLE IF NOT EXISTS pull_request_labels (pull_request_id INTEGER NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE, label_id INTEGER NOT NULL REFERENCES labels(id) ON DELETE CASCADE, PRIMARY KEY(pull_request_id,label_id));
CREATE TABLE IF NOT EXISTS pull_request_details (pull_request_id INTEGER PRIMARY KEY REFERENCES pull_requests(id) ON DELETE CASCADE, user_login TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL, closed_at TEXT);
CREATE TABLE IF NOT EXISTS pr_review_comments (id INTEGER PRIMARY KEY AUTOINCREMENT, pull_request_id INTEGER NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE, review_id INTEGER REFERENCES pr_reviews(id) ON DELETE CASCADE, body TEXT NOT NULL DEFAULT '', path TEXT NOT NULL DEFAULT '', position INTEGER, line INTEGER, side TEXT NOT NULL DEFAULT '', commit_id TEXT NOT NULL DEFAULT '', user_login TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TRIGGER IF NOT EXISTS pull_request_details_create AFTER INSERT ON pull_requests BEGIN
 INSERT INTO pull_request_details(pull_request_id,user_login,created_at,updated_at,closed_at) SELECT NEW.id,owner,strftime('%Y-%m-%dT%H:%M:%SZ','now'),strftime('%Y-%m-%dT%H:%M:%SZ','now'),CASE WHEN NEW.state='closed' THEN strftime('%Y-%m-%dT%H:%M:%SZ','now') END FROM repos WHERE id=NEW.repo_id;
END;
CREATE TRIGGER IF NOT EXISTS pull_request_details_update AFTER UPDATE ON pull_requests BEGIN
 UPDATE pull_request_details SET updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now'),closed_at=CASE WHEN NEW.state='open' THEN NULL WHEN NEW.state='closed' AND OLD.state!='closed' THEN strftime('%Y-%m-%dT%H:%M:%SZ','now') ELSE closed_at END WHERE pull_request_id=NEW.id;
END;
INSERT OR IGNORE INTO pull_request_details(pull_request_id,user_login,created_at,updated_at,closed_at) SELECT p.id,r.owner,strftime('%Y-%m-%dT%H:%M:%SZ','now'),strftime('%Y-%m-%dT%H:%M:%SZ','now'),CASE WHEN p.state='closed' THEN strftime('%Y-%m-%dT%H:%M:%SZ','now') END FROM pull_requests p JOIN repos r ON r.id=p.repo_id;
CREATE TABLE IF NOT EXISTS issue_details (issue_id INTEGER PRIMARY KEY REFERENCES issues(id) ON DELETE CASCADE, state_reason TEXT, user_login TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL, closed_at TEXT);
CREATE TABLE IF NOT EXISTS issue_assignees (issue_id INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE, login TEXT NOT NULL, PRIMARY KEY(issue_id,login));
CREATE TABLE IF NOT EXISTS comment_details (comment_id INTEGER PRIMARY KEY REFERENCES issue_comments(id) ON DELETE CASCADE, user_login TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TRIGGER IF NOT EXISTS issues_details_create AFTER INSERT ON issues BEGIN
 INSERT INTO issue_details(issue_id,user_login,created_at,updated_at,closed_at) SELECT NEW.id,owner,strftime('%Y-%m-%dT%H:%M:%SZ','now'),strftime('%Y-%m-%dT%H:%M:%SZ','now'),CASE WHEN NEW.state='closed' THEN strftime('%Y-%m-%dT%H:%M:%SZ','now') END FROM repos WHERE id=NEW.repo_id;
END;
CREATE TRIGGER IF NOT EXISTS comments_details_create AFTER INSERT ON issue_comments BEGIN
 INSERT INTO comment_details(comment_id,user_login,created_at,updated_at) SELECT NEW.id,r.owner,strftime('%Y-%m-%dT%H:%M:%SZ','now'),strftime('%Y-%m-%dT%H:%M:%SZ','now') FROM issues i JOIN repos r ON r.id=i.repo_id WHERE i.id=NEW.issue_id;
END;
INSERT OR IGNORE INTO issue_details(issue_id,user_login,created_at,updated_at,closed_at) SELECT i.id,r.owner,strftime('%Y-%m-%dT%H:%M:%SZ','now'),strftime('%Y-%m-%dT%H:%M:%SZ','now'),CASE WHEN i.state='closed' THEN strftime('%Y-%m-%dT%H:%M:%SZ','now') END FROM issues i JOIN repos r ON r.id=i.repo_id;
INSERT OR IGNORE INTO comment_details(comment_id,user_login,created_at,updated_at) SELECT c.id,r.owner,strftime('%Y-%m-%dT%H:%M:%SZ','now'),strftime('%Y-%m-%dT%H:%M:%SZ','now') FROM issue_comments c JOIN issues i ON i.id=c.issue_id JOIN repos r ON r.id=i.repo_id;
CREATE TABLE IF NOT EXISTS pr_reviews (id INTEGER PRIMARY KEY AUTOINCREMENT, pull_request_id INTEGER NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE, body TEXT NOT NULL DEFAULT '', state TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS check_runs (id INTEGER PRIMARY KEY AUTOINCREMENT, repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE, name TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS commit_statuses (id INTEGER PRIMARY KEY AUTOINCREMENT, repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE, sha TEXT NOT NULL DEFAULT '', state TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS workflow_runs (id INTEGER PRIMARY KEY AUTOINCREMENT, repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE, name TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS workflow_jobs (id INTEGER PRIMARY KEY AUTOINCREMENT, workflow_run_id INTEGER NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE, name TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS event_outbox (id INTEGER PRIMARY KEY AUTOINCREMENT, repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE, kind TEXT NOT NULL, subject_id INTEGER NOT NULL, label TEXT NOT NULL DEFAULT '', head_ref TEXT NOT NULL DEFAULT '', head_sha TEXT NOT NULL DEFAULT '', delivered INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS receive_intents (id INTEGER PRIMARY KEY AUTOINCREMENT, repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS observed_pull_heads (pull_id INTEGER NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE, sha TEXT NOT NULL, PRIMARY KEY(pull_id,sha));

`

func (s *Store) Migrate(ctx context.Context) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	// Additive columns keep older databases usable without rebuilding tables.
	for _, stmt := range []string{
		`ALTER TABLE pull_request_details ADD COLUMN head_ref TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE pull_request_details ADD COLUMN head_sha TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE pull_request_details ADD COLUMN base_ref TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE pull_request_details ADD COLUMN draft INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE pull_request_details ADD COLUMN merged INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE pull_request_details ADD COLUMN merged_at TEXT`,
		`ALTER TABLE pull_request_details ADD COLUMN merge_commit_sha TEXT`,
		`ALTER TABLE pr_reviews ADD COLUMN commit_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE pr_reviews ADD COLUMN user_login TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE pr_reviews ADD COLUMN created_at TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE pr_reviews ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE check_runs ADD COLUMN head_sha TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE check_runs ADD COLUMN conclusion TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE check_runs ADD COLUMN details_url TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE check_runs ADD COLUMN external_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE check_runs ADD COLUMN output_title TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE check_runs ADD COLUMN output_summary TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE check_runs ADD COLUMN output_text TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE check_runs ADD COLUMN user_login TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE check_runs ADD COLUMN started_at TEXT`,
		`ALTER TABLE check_runs ADD COLUMN completed_at TEXT`,
		`ALTER TABLE check_runs ADD COLUMN created_at TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE check_runs ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE commit_statuses ADD COLUMN context TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE commit_statuses ADD COLUMN description TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE commit_statuses ADD COLUMN target_url TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE commit_statuses ADD COLUMN creator_login TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE commit_statuses ADD COLUMN created_at TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE commit_statuses ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE receive_intents ADD COLUMN before_refs TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE workflow_runs ADD COLUMN event_id INTEGER`,
		`ALTER TABLE workflow_runs ADD COLUMN workflow_path TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_runs ADD COLUMN event TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_runs ADD COLUMN branch TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_runs ADD COLUMN head_sha TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_runs ADD COLUMN conclusion TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_runs ADD COLUMN run_number INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE workflow_runs ADD COLUMN run_attempt INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE workflow_runs ADD COLUMN html_url TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_runs ADD COLUMN url TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_runs ADD COLUMN display_title TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_runs ADD COLUMN actor_login TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_runs ADD COLUMN inputs TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_runs ADD COLUMN log_path TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_runs ADD COLUMN check_run_id INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE workflow_runs ADD COLUMN created_at TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_runs ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_runs ADD COLUMN started_at TEXT`,
		`ALTER TABLE workflow_runs ADD COLUMN completed_at TEXT`,
		`ALTER TABLE workflow_jobs ADD COLUMN head_sha TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_jobs ADD COLUMN conclusion TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_jobs ADD COLUMN log_path TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_jobs ADD COLUMN html_url TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_jobs ADD COLUMN created_at TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_jobs ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workflow_jobs ADD COLUMN started_at TEXT`,
		`ALTER TABLE workflow_jobs ADD COLUMN completed_at TEXT`,
	} {
		if _, err = tx.ExecContext(ctx, stmt); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS workflow_event_identity ON workflow_runs(event_id,workflow_path) WHERE event_id IS NOT NULL`); err != nil {
		return err
	}
	// Earlier stores allocated issue and pull IDs independently. Preserve issue IDs
	// and move colliding pulls before exposing IDs to the graph API.
	rows, err := tx.QueryContext(ctx, `SELECT p.id FROM pull_requests p JOIN issues i ON i.id=p.id ORDER BY p.id`)
	if err != nil {
		return err
	}
	var collisions []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			break
		}
		collisions = append(collisions, id)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	if len(collisions) > 0 {
		if _, err = tx.ExecContext(ctx, `PRAGMA defer_foreign_keys=ON`); err != nil {
			return err
		}
		var next int64
		if err = tx.QueryRowContext(ctx, `SELECT MAX(COALESCE((SELECT seq FROM sqlite_sequence WHERE name='issues'),0),COALESCE((SELECT seq FROM sqlite_sequence WHERE name='pull_requests'),0))`).Scan(&next); err != nil {
			return err
		}
		for _, old := range collisions {
			next++
			for _, q := range []string{`UPDATE pull_requests SET id=? WHERE id=?`, `UPDATE pr_reviews SET pull_request_id=? WHERE pull_request_id=?`, `UPDATE pull_request_details SET pull_request_id=? WHERE pull_request_id=?`, `UPDATE pull_request_labels SET pull_request_id=? WHERE pull_request_id=?`, `UPDATE pull_issue_assignees SET pull_request_id=? WHERE pull_request_id=?`, `UPDATE pull_issue_details SET pull_request_id=? WHERE pull_request_id=?`, `UPDATE pull_issue_comments SET pull_request_id=? WHERE pull_request_id=?`} {
				if _, err = tx.ExecContext(ctx, q, next, old); err != nil {
					return err
				}
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE sqlite_sequence SET seq=? WHERE name='pull_requests'`, next); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type Repo struct {
	ID                  int64  `json:"id"`
	Name                string `json:"name"`
	FullName            string `json:"full_name"`
	Owner               Owner  `json:"owner"`
	Private             bool   `json:"private"`
	DefaultBranch       string `json:"default_branch"`
	DeleteBranchOnMerge bool   `json:"delete_branch_on_merge"`
}
type Owner struct {
	Login string `json:"login"`
}

func scanRepo(row *sql.Row) (Repo, error) {
	var r Repo
	err := row.Scan(&r.ID, &r.Owner.Login, &r.Name, &r.Private, &r.DefaultBranch, &r.DeleteBranchOnMerge)
	r.FullName = r.Owner.Login + "/" + r.Name
	return r, err
}
func (s *Store) Repo(ctx context.Context, owner, name string) (Repo, error) {
	return scanRepo(s.DB.QueryRowContext(ctx, `SELECT id,owner,name,private,default_branch,delete_branch_on_merge FROM repos WHERE owner=? AND name=?`, owner, name))
}
func (s *Store) CreateRepo(ctx context.Context, owner, name string, private bool, branch string, deleteBranch bool) (Repo, error) {
	return scanRepo(s.DB.QueryRowContext(ctx, `INSERT INTO repos(owner,name,private,default_branch,delete_branch_on_merge) VALUES(?,?,?,?,?) RETURNING id,owner,name,private,default_branch,delete_branch_on_merge`, owner, name, private, branch, deleteBranch))
}

// CreateRepoInitialized keeps the row invisible until its repository is initialized.
func (s *Store) CreateRepoInitialized(ctx context.Context, owner, name string, private bool, branch string, deleteBranch bool, init func(Repo) error) (Repo, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Repo{}, err
	}
	defer tx.Rollback()
	r, err := scanRepo(tx.QueryRowContext(ctx, `INSERT INTO repos(owner,name,private,default_branch,delete_branch_on_merge) VALUES(?,?,?,?,?) RETURNING id,owner,name,private,default_branch,delete_branch_on_merge`, owner, name, private, branch, deleteBranch))
	if err != nil {
		return Repo{}, err
	}
	if err = init(r); err != nil {
		return Repo{}, err
	}
	if err = tx.Commit(); err != nil {
		return Repo{}, err
	}
	return r, nil
}

// UpdateRepoPrepared serializes the filesystem preparation with the metadata update.
func (s *Store) UpdateRepoPrepared(ctx context.Context, owner, name string, newName *string, private *bool, branch *string, deleteBranch *bool, prepare func(Repo, Repo) error) (Repo, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Repo{}, err
	}
	defer tx.Rollback()
	old, err := scanRepo(tx.QueryRowContext(ctx, `SELECT id,owner,name,private,default_branch,delete_branch_on_merge FROM repos WHERE owner=? AND name=?`, owner, name))
	if err != nil {
		return Repo{}, err
	}
	r, err := scanRepo(tx.QueryRowContext(ctx, `UPDATE repos SET name=COALESCE(?,name), private=COALESCE(?,private), default_branch=COALESCE(?,default_branch), delete_branch_on_merge=COALESCE(?,delete_branch_on_merge) WHERE id=? RETURNING id,owner,name,private,default_branch,delete_branch_on_merge`, newName, private, branch, deleteBranch, old.ID))
	if err != nil {
		return Repo{}, err
	}
	if err = prepare(old, r); err != nil {
		return Repo{}, err
	}
	if err = tx.Commit(); err != nil {
		return Repo{}, err
	}
	return r, nil
}
func (s *Store) UpdateRepo(ctx context.Context, owner, name string, newName *string, private *bool, branch *string, deleteBranch *bool) (Repo, error) {
	return scanRepo(s.DB.QueryRowContext(ctx, `UPDATE repos SET name=COALESCE(?,name), private=COALESCE(?,private), default_branch=COALESCE(?,default_branch), delete_branch_on_merge=COALESCE(?,delete_branch_on_merge) WHERE owner=? AND name=? RETURNING id,owner,name,private,default_branch,delete_branch_on_merge`, newName, private, branch, deleteBranch, owner, name))
}

// CreateNumbered atomically allocates a number shared by issues and pull requests.
func (s *Store) CreateNumbered(ctx context.Context, repoID int64, kind, title string) (id, number int64, err error) {
	if kind != "issue" && kind != "pull_request" {
		return 0, 0, fmt.Errorf("invalid kind")
	}
	table := "issues"
	if kind == "pull_request" {
		table = "pull_requests"
	}
	err = s.DB.QueryRowContext(ctx, `INSERT INTO `+table+`(id,repo_id,number,title) SELECT MAX(COALESCE((SELECT seq FROM sqlite_sequence WHERE name='issues'),0),COALESCE((SELECT seq FROM sqlite_sequence WHERE name='pull_requests'),0))+1,id,next_number,? FROM repos WHERE id=? RETURNING id,number`, title, repoID).Scan(&id, &number)
	return
}

// ValidName excludes traversal and characters unsafe in repository paths.
func ValidName(s string) bool {
	if s == "" || strings.Contains(s, "..") || strings.HasPrefix(s, "-") || s == "." {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}
