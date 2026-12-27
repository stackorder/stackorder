package store

import (
	"context"
	"time"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// Backlog is the work that has not finished: runs, run stacks and
// dispatches by mode and status, and the orchestration locks held.
type Backlog struct {
	// Runs holds the runs whose status is pending, planning or applying,
	// and the apply runs that are planned; a planned plan or drift run has
	// finished.
	Runs []Unfinished
	// Stacks holds the run stacks planning or applying whose run still
	// accepts their results: any run that is pending, planning or
	// applying, and an apply run of any other status but superseded.
	Stacks []Unfinished
	// Dispatches holds the dispatches whose workflow run has not been seen
	// to complete, by mode; Status is empty.
	Dispatches []Unfinished
	// Locks counts every orchestration lock; Mode and Status are empty.
	Locks Unfinished
}

// Unfinished counts the rows of one mode and status that have not finished
// and gives the age of the oldest, zero when Count is zero.
type Unfinished struct {
	Mode   v1.RunMode
	Status string
	Count  int64
	Oldest time.Duration
}

type backlogRow struct {
	Kind   string `db:"kind"`
	Mode   string `db:"mode"`
	Status string `db:"status"`
	Count  int64  `db:"count"`
	Micros int64  `db:"micros"`
}

// Backlog returns the work that has not finished, its ages measured
// against the database clock, so every instance reads the same values.
// Only the modes and statuses that have such rows are listed.
func (s *Store) Backlog(ctx context.Context) (Backlog, error) {
	rows, err := queryAll[backlogRow](ctx, s.db, `
		SELECT 'run' AS kind, mode, status, count(*) AS count,
		       `+ageMicros("min(created_at)")+` AS micros
		FROM runs
		WHERE status IN ('pending', 'planning', 'applying') OR (mode = 'apply' AND status = 'planned')
		GROUP BY mode, status
		UNION ALL
		SELECT 'stack', rs.mode, rs.status, count(*),
		       `+ageMicros("min(COALESCE(rs.started_at, rs.updated_at))")+`
		FROM run_stacks rs JOIN runs r ON r.id = rs.run_id
		WHERE rs.status IN ('planning', 'applying')
		  AND (r.status IN ('pending', 'planning', 'applying') OR (r.mode = 'apply' AND r.status <> 'superseded'))
		GROUP BY rs.mode, rs.status
		UNION ALL
		SELECT 'dispatch', mode, '', count(*), `+ageMicros("min(dispatched_at)")+`
		FROM dispatches WHERE completed_at IS NULL
		GROUP BY mode
		UNION ALL
		SELECT 'lock', '', '', count(*), `+ageMicros("min(taken_at)")+`
		FROM locks`)
	if err != nil {
		return Backlog{}, wrap("backlog", err)
	}
	var b Backlog
	for _, r := range rows {
		u := Unfinished{Mode: v1.RunMode(r.Mode), Status: r.Status, Count: r.Count, Oldest: time.Duration(r.Micros) * time.Microsecond}
		switch r.Kind {
		case "run":
			b.Runs = append(b.Runs, u)
		case "stack":
			b.Stacks = append(b.Stacks, u)
		case "dispatch":
			b.Dispatches = append(b.Dispatches, u)
		case "lock":
			b.Locks = u
		}
	}
	return b, nil
}

func ageMicros(oldest string) string {
	return `COALESCE(GREATEST((EXTRACT(EPOCH FROM now() - ` + oldest + `) * 1000000)::bigint, 0), 0)`
}
