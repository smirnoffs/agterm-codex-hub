package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite" // SQLite driver
)

type turn struct {
	ID, Task, Updated                               int64
	Prompt, Reply, State, Thread, Session, Activity string
}

type ledger struct {
	*sqlx.DB
	project, window string
}

const schema = `
CREATE TABLE IF NOT EXISTS turns(
 id INTEGER PRIMARY KEY,
 task INTEGER NOT NULL,
 project TEXT NOT NULL, window TEXT NOT NULL,
 prompt TEXT NOT NULL, reply TEXT NOT NULL DEFAULT '',
 thread TEXT NOT NULL, session TEXT NOT NULL DEFAULT '',
 activity TEXT NOT NULL DEFAULT '', state TEXT NOT NULL,
 updated INTEGER NOT NULL DEFAULT (unixepoch()),
 request TEXT NOT NULL UNIQUE
);
CREATE INDEX IF NOT EXISTS scope ON turns(project,window,task,id);
CREATE UNIQUE INDEX IF NOT EXISTS active_turn ON turns(task)
 WHERE state IN ('starting','running','stopping') AND task<>0;`

func connect(ctx context.Context, dir, project, window string) (*ledger, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("state directory: %w", err)
	}
	path := filepath.Join(dir, "tasks.sqlite")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // private application state path
	if err != nil {
		return nil, fmt.Errorf("state file: %w", err)
	}
	if err = f.Close(); err != nil {
		return nil, fmt.Errorf("close state: %w", err)
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_txlock=immediate"}
	db, err := sqlx.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open state: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err = db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize tasks: %w", err)
	}
	return &ledger{db, project, window}, nil
}

const fields = "id,task,updated,prompt,reply,state,thread,session,activity"

func (l *ledger) list(ctx context.Context, task int64) ([]turn, error) {
	var rows []turn
	query := "SELECT " + fields + " FROM turns WHERE project=? AND window=? AND task=? ORDER BY id DESC"
	args := []any{l.project, l.window, task}
	if task == 0 {
		query = "SELECT " + fields + " FROM turns WHERE id IN (SELECT max(id) FROM turns WHERE project=? AND window=? GROUP BY task) ORDER BY id DESC"
		args = args[:2]
	}
	if err := l.SelectContext(ctx, &rows, query, args...); err != nil {
		return nil, fmt.Errorf("read tasks: %w", err)
	}
	return rows, nil
}

var errChanged = errors.New("task changed or is already active, refresh and try again")

// queue uses the exact last turn the operator reviewed. A stale page cannot append
// to another conversation or replay a request after the first run finishes.
func (l *ledger) queue(ctx context.Context, previous int64, prompt, request string) (int64, error) {
	if strings.TrimSpace(prompt) == "" || len(prompt) > 32768 || request == "" {
		return 0, errors.New("provide a message of 1–32768 bytes and a request ID")
	}
	tx, err := l.BeginTxx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin task: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var task int64
	var thread string
	if previous != 0 {
		err = tx.QueryRowContext(ctx, `SELECT task,thread FROM turns t WHERE id=? AND project=? AND window=?
 AND thread<>'' AND state NOT IN ('starting','running','stopping')
 AND NOT EXISTS(SELECT 1 FROM turns WHERE task=t.task AND id>t.id)`, previous, l.project, l.window).Scan(&task, &thread)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, errChanged
		}
		if err != nil {
			return 0, fmt.Errorf("find thread: %w", err)
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO turns(task,project,window,prompt,thread,state,request)
 VALUES(?,?,?,?,?,'starting',?) ON CONFLICT(request) DO NOTHING`, task, l.project, l.window, prompt, thread, request)
	if err != nil {
		return 0, fmt.Errorf("queue task: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, errChanged
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("task number: %w", err)
	}
	if task == 0 {
		if _, err = tx.ExecContext(ctx, "UPDATE turns SET task=id WHERE id=?", id); err != nil {
			return 0, fmt.Errorf("assign task: %w", err)
		}
	}
	if err = tx.Commit(); err != nil {
		return 0, fmt.Errorf("save task: %w", err)
	}
	return id, nil
}

func (l *ledger) change(ctx context.Context, id int64, statement string, args ...any) error {
	res, err := l.ExecContext(ctx, statement+" AND id=? AND project=? AND window=?", append(args, id, l.project, l.window)...)
	if err != nil {
		return fmt.Errorf("update task: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errChanged
	}
	return nil
}

func (l *ledger) stop(ctx context.Context, id int64) error {
	return l.change(ctx, id, `UPDATE turns SET state=CASE state WHEN 'starting' THEN 'canceled' ELSE 'stopping' END
 WHERE state IN ('starting','running')`)
}

func (l *ledger) finish(ctx context.Context, id int64, state, activity string) error {
	return l.change(ctx, id, `UPDATE turns SET state=CASE state WHEN 'stopping' THEN 'canceled' ELSE ? END,
 activity=?,updated=unixepoch() WHERE state IN ('running','stopping')`, state, activity)
}

// Workers renew every second. Never replay a lost turn automatically.
func (l *ledger) recoverLost(ctx context.Context) error {
	_, err := l.ExecContext(ctx, `UPDATE turns SET state='interrupted',activity='Worker stopped responding'
 WHERE project=? AND window=? AND state IN ('starting','running','stopping') AND updated<?`, l.project, l.window, time.Now().Add(-90*time.Second).Unix())
	if err != nil {
		return fmt.Errorf("recover tasks: %w", err)
	}
	return nil
}
