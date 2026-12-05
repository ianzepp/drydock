package server

import (
	"database/sql"
	"strings"

	"github.com/ianzepp/drydock/internal/dispatcher"
)

// labelIDs is called within the mutation transaction, before replacing labels.
func labelIDs(tx *sql.Tx, id int64, pull bool) (map[int64]bool, error) {
	table, column := "issue_labels", "issue_id"
	if pull {
		table, column = "pull_request_labels", "pull_request_id"
	}
	rows, err := tx.Query(`SELECT label_id FROM `+table+` WHERE `+column+`=?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[int64]bool{}
	for rows.Next() {
		var n int64
		if err = rows.Scan(&n); err != nil {
			return nil, err
		}
		ids[n] = true
	}
	return ids, rows.Err()
}

func (s *Server) recordLabelEvents(tx *sql.Tx, repo, id int64, pull bool, old map[int64]bool) error {
	table, column, kind := "issue_labels", "issue_id", "issue_label"
	if pull {
		table, column, kind = "pull_request_labels", "pull_request_id", "pull_label"
	}
	rows, err := tx.Query(`SELECT l.id,l.name FROM labels l JOIN `+table+` x ON x.label_id=l.id WHERE x.`+column+`=?`, id)
	if err != nil {
		return err
	}
	type pair struct {
		id   int64
		name string
	}
	var added []pair
	for rows.Next() {
		var p pair
		if err = rows.Scan(&p.id, &p.name); err != nil {
			break
		}
		if !old[p.id] {
			added = append(added, p)
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	for _, p := range added {
		p.name = strings.ToLower(p.name)
		if pull && p.name != "status:stuck" {
			continue
		}
		if !pull {
			if _, ok := dispatcher.LookupLabel(p.name); !ok {
				continue
			}
		}
		if pull {
			_, err = tx.Exec(`INSERT INTO event_outbox(repo_id,kind,subject_id,label,head_ref,head_sha) SELECT ?,?,?,?,head_ref,head_sha FROM pull_request_details WHERE pull_request_id=?`, repo, kind, id, p.name, id)
		} else {
			_, err = tx.Exec(`INSERT INTO event_outbox(repo_id,kind,subject_id,label) VALUES(?,?,?,?)`, repo, kind, id, p.name)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
