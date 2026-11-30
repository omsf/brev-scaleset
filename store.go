package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// store is the one piece of state that has to survive a restart: which jobs
// have instances, and which repository each belongs to. Without it the sweep
// cannot ask GitHub about an instance it finds in brev, and a restart between
// create and completed orphans a running instance it can only log.
//
// It replaces what used to be two in-memory maps, and is deliberately one row
// per in-flight job rather than a log.
type store struct {
	db *sql.DB
}

type instance struct {
	jobID   int64
	repo    string // "owner/name"
	started time.Time
}

func openStore(path string) (*store, error) {
	// _pragma applies to every connection, so these survive the pool
	// recycling them.
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}

	// One connection: the table is tiny and low-traffic, and a single
	// connection sidesteps SQLITE_BUSY entirely.
	db.SetMaxOpenConns(1)

	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS instances (
			job_id  INTEGER PRIMARY KEY,
			repo    TEXT    NOT NULL,
			started INTEGER NOT NULL
		)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}

	return &store{db: db}, nil
}

func (s *store) Close() error { return s.db.Close() }

// add records an instance and reports whether the row was new.
//
// The insert is the dedup: a redelivered queued event loses the race and gets
// false. Doing it in the database rather than in memory means it also holds
// across a restart, which is what stops a restart mid-provision from starting
// a second instance for the same job.
func (s *store) add(ctx context.Context, jobID int64, repo string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO instances (job_id, repo, started) VALUES (?, ?, ?)
		 ON CONFLICT(job_id) DO NOTHING`,
		jobID, repo, time.Now().Unix())
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

func (s *store) get(ctx context.Context, jobID int64) (instance, bool, error) {
	var (
		repo    string
		started int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT repo, started FROM instances WHERE job_id = ?`, jobID,
	).Scan(&repo, &started)

	if errors.Is(err, sql.ErrNoRows) {
		return instance{}, false, nil
	}
	if err != nil {
		return instance{}, false, err
	}

	return instance{jobID: jobID, repo: repo, started: time.Unix(started, 0)}, true, nil
}

func (s *store) list(ctx context.Context) ([]instance, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT job_id, repo, started FROM instances`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []instance
	for rows.Next() {
		var (
			inst    instance
			started int64
		)
		if err := rows.Scan(&inst.jobID, &inst.repo, &started); err != nil {
			return nil, err
		}
		inst.started = time.Unix(started, 0)
		out = append(out, inst)
	}
	return out, rows.Err()
}

func (s *store) delete(ctx context.Context, jobID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM instances WHERE job_id = ?`, jobID)
	return err
}
