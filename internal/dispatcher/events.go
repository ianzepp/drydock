package dispatcher

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ianzepp/drydock/internal/gitstore"
	"github.com/ianzepp/drydock/internal/store"
)

// eventLoop retries persisted receipts independently of the originating request.
func (d *Dispatcher) eventLoop() {
	defer d.wg.Done()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var lastLog time.Time
	for {
		if d.ctx.Err() != nil {
			return
		}
		d.reconcileIntents(d.ctx)
		var cursor int64
		logged := false
		for d.ctx.Err() == nil {
			next, err := d.deliverEvent(d.ctx, cursor)
			if next == 0 {
				break
			}
			cursor = next
			if err != nil && !logged && d.ctx.Err() == nil && time.Since(lastLog) > 5*time.Second {
				lastLog = time.Now()
				log.Printf("drydock: event %d delivery failed: %v", next, err)
				logged = true
			}
		}
		select {
		case <-d.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (d *Dispatcher) deliverEvent(ctx context.Context, after int64) (next int64, result error) {
	var id, repoID, subject, number int64
	var kind, label, ref, sha, owner, name, branch string
	err := d.cfg.Store.DB.QueryRowContext(ctx, `SELECT e.id,e.repo_id,e.kind,e.subject_id,e.label,e.head_ref,e.head_sha,r.owner,r.name,r.default_branch FROM event_outbox e JOIN repos r ON r.id=e.repo_id WHERE e.delivered=0 AND e.id>? ORDER BY e.id LIMIT 1`, after).Scan(&id, &repoID, &kind, &subject, &label, &ref, &sha, &owner, &name, &branch)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return id, err
	}
	repo := store.Repo{ID: repoID, Name: name, DefaultBranch: branch}
	repo.Owner.Login = owner
	var requests []Request
	switch kind {
	case "issue_label":
		if err = d.cfg.Store.DB.QueryRowContext(ctx, `SELECT number FROM issues WHERE id=?`, subject).Scan(&number); err != nil {
			return id, err
		}
		w, ok := LookupLabel(label)
		if !ok {
			break
		}
		req := Request{Workflow: w.Path, Event: "issues", Ref: branch, Issue: number, Inputs: map[string]string{"issue": strconv.FormatInt(number, 10), "trigger_label": label}}
		if err = d.resolve(ctx, repo, &req); err != nil {
			return id, err
		}
		requests = append(requests, req)
	case "branch_push":
		requests = append(requests, Request{Workflow: "ci.yml", Event: "push", Ref: ref, Branch: ref, HeadSHA: sha, Check: true})
	case "pull_open", "pull_push", "pull_label":
		if err = d.cfg.Store.DB.QueryRowContext(ctx, `SELECT number FROM pull_requests WHERE id=?`, subject).Scan(&number); err != nil {
			return id, err
		}
		req := Request{Event: "pull_request", Ref: ref, Branch: ref, HeadSHA: sha, Pull: number, Check: true, Inputs: map[string]string{"pr": strconv.FormatInt(number, 10)}}
		req.Workflow = "ci.yml"
		requests = append(requests, req)
		if kind == "pull_label" {
			req.Workflow = "status-stuck.yml"
		} else {
			req.Workflow = "pr-review.yml"
		}
		requests = append(requests, req)
	}
	tx, err := d.cfg.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return id, err
	}
	defer tx.Rollback()
	var pending int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM event_outbox WHERE id=? AND delivered=0`, id).Scan(&pending); err != nil {
		return id, err
	}
	if pending == 0 {
		return id, nil
	}
	for _, req := range requests {
		if err = d.insertRun(ctx, tx, repo, req, id); err != nil {
			return id, err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE event_outbox SET delivered=1 WHERE id=?`, id); err != nil {
		return id, err
	}
	if err = tx.Commit(); err != nil {
		return id, err
	}
	d.notify()
	return id, nil
}

// BeginReceive persists intent before git can accept refs.
func (d *Dispatcher) BeginReceive(ctx context.Context, repoID int64, owner, name string) (int64, error) {
	d.receiveMu.Lock()
	defer d.receiveMu.Unlock()
	before, err := d.branchHeads(ctx, owner, name)
	if err != nil {
		return 0, err
	}
	payload, err := json.Marshal(before)
	if err != nil {
		return 0, err
	}
	var id int64
	err = d.cfg.Store.DB.QueryRowContext(ctx, `INSERT INTO receive_intents(repo_id,before_refs) VALUES(?,?) RETURNING id`, repoID, string(payload)).Scan(&id)
	if err == nil {
		d.activeReceives[repoID]++
	}
	return id, err
}
func (d *Dispatcher) EndReceive(repoID int64) {
	d.receiveMu.Lock()
	d.activeReceives[repoID]--
	d.receiveMu.Unlock()
	if d.enabled() {
		d.reconcileIntents(d.ctx)
	}
}

var reconcileMu sync.Mutex

func (d *Dispatcher) reconcileIntents(ctx context.Context) {
	reconcileMu.Lock()
	defer reconcileMu.Unlock()
	rows, err := d.cfg.Store.DB.QueryContext(ctx, `SELECT DISTINCT i.repo_id,r.owner,r.name FROM receive_intents i JOIN repos r ON r.id=i.repo_id ORDER BY i.repo_id`)
	if err != nil {
		return
	}
	type repoRow struct {
		id          int64
		owner, name string
	}
	var repos []repoRow
	for rows.Next() {
		var r repoRow
		if rows.Scan(&r.id, &r.owner, &r.name) != nil {
			rows.Close()
			return
		}
		repos = append(repos, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return
	}
	for _, repo := range repos {
		d.receiveMu.Lock()
		if d.activeReceives[repo.id] > 0 {
			d.receiveMu.Unlock()
			continue
		}
		// Keep the mutex until intents are cleared, so another receive cannot begin midway.
		d.reconcileRepo(ctx, repo.id, repo.owner, repo.name)
		d.receiveMu.Unlock()
	}
}
func (d *Dispatcher) reconcileRepo(ctx context.Context, repoID int64, owner, name string) {
	rows, err := d.cfg.Store.DB.QueryContext(ctx, `SELECT p.id,d.head_ref FROM pull_requests p JOIN pull_request_details d ON d.pull_request_id=p.id WHERE p.repo_id=? AND p.state='open'`, repoID)
	if err != nil {
		return
	}
	type head struct {
		id       int64
		ref, sha string
	}
	var heads []head
	for rows.Next() {
		var h head
		if rows.Scan(&h.id, &h.ref) != nil {
			rows.Close()
			return
		}
		heads = append(heads, h)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return
	}
	current, err := d.branchHeads(ctx, owner, name)
	if err != nil {
		return
	}
	for i := range heads {
		if !gitstore.ValidRef(heads[i].ref) {
			return
		}
		heads[i].sha = current[heads[i].ref]
	}
	rows, err = d.cfg.Store.DB.QueryContext(ctx, `SELECT before_refs FROM receive_intents WHERE repo_id=?`, repoID)
	if err != nil {
		return
	}
	var previous []map[string]string
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) != nil {
			rows.Close()
			return
		}
		var m map[string]string
		if json.Unmarshal([]byte(raw), &m) != nil {
			rows.Close()
			return
		}
		previous = append(previous, m)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return
	}
	tx, err := d.cfg.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	for branch, sha := range current {
		changed := false
		for _, before := range previous {
			if before[branch] != sha {
				changed = true
				break
			}
		}
		if !changed {
			continue
		}
		hasPR := false
		for _, h := range heads {
			if h.ref == branch {
				hasPR = true
				break
			}
		}
		if hasPR {
			continue
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO event_outbox(repo_id,kind,subject_id,head_ref,head_sha) VALUES(?,'branch_push',0,?,?)`, repoID, branch, sha); err != nil {
			return
		}
	}
	for _, h := range heads {
		if h.sha == "" {
			continue
		}
		// The details row tracks the last reconciled head. Update it and enqueue
		// the event in the same transaction so retries cannot duplicate a transition.
		res, e := tx.ExecContext(ctx, `UPDATE pull_request_details SET head_sha=? WHERE pull_request_id=? AND head_sha<>?`, h.sha, h.id, h.sha)
		if e != nil {
			return
		}
		n, e := res.RowsAffected()
		if e != nil {
			return
		}
		if n > 0 {
			if _, e = tx.ExecContext(ctx, `INSERT INTO event_outbox(repo_id,kind,subject_id,head_ref,head_sha) VALUES(?,'pull_push',?,?,?)`, repoID, h.id, h.ref, h.sha); e != nil {
				return
			}
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM receive_intents WHERE repo_id=?`, repoID); err != nil {
		return
	}
	if err = tx.Commit(); err != nil {
		log.Printf("drydock: receive reconciliation commit failed: %v", err)
	}
}

func (d *Dispatcher) branchHeads(ctx context.Context, owner, name string) (map[string]string, error) {
	out, err := d.cfg.Git.Run(ctx, owner, name, "for-each-ref", "--format=%(refname)%00%(objectname)", "--", "refs/heads/")
	if err != nil {
		return nil, err
	}
	heads := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(string(out), "\n"), "\n") {
		parts := strings.SplitN(line, "\x00", 2)
		if len(parts) == 2 && strings.HasPrefix(parts[0], "refs/heads/") && validSHA(parts[1]) {
			branch := strings.TrimPrefix(parts[0], "refs/heads/")
			if gitstore.ValidRef(branch) {
				heads[branch] = parts[1]
			}
		}
	}
	return heads, nil
}
