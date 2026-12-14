package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Worker statuses stored in workers.status. They mirror
// internal/worker's Status* constants; the store keeps its own copies so the
// persistence layer does not depend on the worker package (AGENTS.md
// dependency rule: adapters depend on interfaces, never the reverse).
const (
	WorkerStatusOnline   = "online"
	WorkerStatusDraining = "draining"
	WorkerStatusOffline  = "offline"
)

// regLivenessIntervals is how many missed heartbeats the read side tolerates
// before reporting a worker offline: a worker that is merely mid-flight on a
// slow database round trip keeps its online status, one that is gone does not.
const regLivenessIntervals = 3

// regDefaultHeartbeat matches internal/worker.DefaultHeartbeat; the store may
// not import that package, so the default is mirrored and pinned by a test.
const regDefaultHeartbeat = 10 * time.Second

// Worker is a row of the workers table as the read side reports it: Status is
// the *effective* status, with a stale heartbeat downgraded to offline, and
// DBStatus is what the row itself says (02-system-architecture.md recovery
// table: a lost worker host must be visible without waiting for a write).
type Worker struct {
	ID              string
	Name            string
	Hostname        string
	Version         string
	Status          string
	DBStatus        string
	StartedAt       time.Time
	LastHeartbeatAt time.Time
	// LivenessWindow is the staleness bound this read applied, echoed so the
	// API can render "no heartbeat for X" without recomputing it.
	LivenessWindow time.Duration
	// LocalProfile is the row's own statement of ADR-0096 § 2.4's fact, read
	// from workers.local_profile — never inferred from the sandbox columns,
	// which a team lab may legitimately share with the local profile.
	LocalProfile bool
}

// WorkerRegistry is the workers-table face of the store: it implements the
// registration, heartbeat and status writes the execution worker performs,
// and the liveness-aware read the API's GET /api/v1/workers will use.
// A *WorkerRegistry satisfies internal/worker.Registry.
type WorkerRegistry struct {
	Pool *pgxpool.Pool

	// Capacity is this worker process's attempt capacity, published by
	// Register and re-published by Heartbeat (docs/m4-contract.md § 4 step 1:
	// the claim predicate's wr.active_attempts < wr.capacity is only real if
	// the row carries the configured capacity). Zero — the M2 default — means
	// "this caller does not run attempts": neither column is touched and the
	// workers.capacity CHECK default (1) stands, so every M2 registration path
	// behaves exactly as before. active_attempts is NEVER written here: it is
	// bumped by the claim transaction and released only by the attempt's
	// terminal write, the same transaction that lands it (§ 4 step 1).
	Capacity int

	// LocalProfile is ADR-0096 § 2.4's deployment fact as THIS worker process
	// states it: true only for the one worker `communication local` started
	// inside its own process. It arrives as a Go value from `runLocal` — never
	// from an environment variable — because a team operator must not be able
	// to turn a shared runner into the machine's own `os_user` runner by
	// exporting a name.
	//
	// Register writes it and UpdateSandboxState refreshes it, so the Runners
	// listing and the turn-claim predicate (`trnClaimSQL`) read one column and
	// cannot disagree. `false` widens nothing: the profile-write guard (guard 1)
	// still refuses an `os_user` row on a non-local deployment, and the claim
	// guard is what stops a shared worker leasing one that exists.
	LocalProfile bool
}

// regValidateCapacity refuses an out-of-range capacity before Postgres does,
// naming the CHECK instead of leaking a 23514 through a registration failure.
func regValidateCapacity(c int) error {
	if c < 1 || c > 16 {
		return fmt.Errorf("postgres: worker capacity %d is outside the workers.capacity CHECK bound 1..16 (docs/m4-contract.md § 6)", c)
	}
	return nil
}

// regWorkerColumns is the workers projection returned by every read.
// local_profile rides it because the read side is how the fleet view learns
// which runner is the installation's own — the same column the claim predicate
// reads (ADR-0096 § 2.4).
const regWorkerColumns = `id::text, name, hostname, version, status,
	started_at, last_heartbeat_at, local_profile`

// Register upserts the worker row keyed by name, so a restart keeps the same
// identity (and the history hanging off it) while refreshing hostname,
// version, started_at and last_heartbeat_at, and returns the row id.
//
// An interrupted worker that never reached its offline write comes back
// online here — its previous process is gone by definition, because the name
// is unique per worker. When the process publishes a capacity (the M4 attempt
// loop), the upsert also writes workers.capacity and zeroes active_attempts:
// a fresh process holds no attempts, and the leases a dead process left are
// still fenced — a re-register does not revive their tokens. A zero Capacity
// (every M2 caller) writes no capacity columns.
//
// Both statements write workers.local_profile from the caller's Go-side fact,
// true OR false, and the ON CONFLICT arm updates it too: the row must say what
// this process is, so a name last held by the local worker and re-registered by
// a team `communication worker` clears the stale true rather than inheriting
// someone else's identity. The local fact is not a capacity claim, which is why
// it rides the zero-Capacity statement as well.
func (r *WorkerRegistry) Register(ctx context.Context, name, hostname, version string) (string, error) {
	if r == nil || r.Pool == nil {
		return "", errors.New("postgres: worker registry has no pool")
	}
	if name == "" || hostname == "" || version == "" {
		return "", errors.New("postgres: Register requires name, hostname and version")
	}
	if r.Capacity != 0 {
		if err := regValidateCapacity(r.Capacity); err != nil {
			return "", err
		}
	}

	var id string
	var err error
	if r.Capacity > 0 {
		err = r.Pool.QueryRow(ctx, `
			INSERT INTO workers (name, hostname, version, started_at, last_heartbeat_at, status,
			                   capacity, local_profile)
			VALUES ($1, $2, $3, now(), now(), '`+WorkerStatusOnline+`', $4, $5)
			ON CONFLICT (name) DO UPDATE SET
				hostname          = EXCLUDED.hostname,
				version           = EXCLUDED.version,
				started_at        = now(),
				last_heartbeat_at = now(),
				status            = '`+WorkerStatusOnline+`',
				capacity          = EXCLUDED.capacity,
				local_profile     = EXCLUDED.local_profile,
				active_attempts   = 0
			RETURNING id::text`, name, hostname, version, r.Capacity, r.LocalProfile).Scan(&id)
	} else {
		err = r.Pool.QueryRow(ctx, `
			INSERT INTO workers (name, hostname, version, started_at, last_heartbeat_at, status,
			                   local_profile)
			VALUES ($1, $2, $3, now(), now(), '`+WorkerStatusOnline+`', $4)
			ON CONFLICT (name) DO UPDATE SET
				hostname          = EXCLUDED.hostname,
				version           = EXCLUDED.version,
				started_at        = now(),
				last_heartbeat_at = now(),
				status            = '`+WorkerStatusOnline+`',
				local_profile     = EXCLUDED.local_profile
			RETURNING id::text`, name, hostname, version, r.LocalProfile).Scan(&id)
	}
	if err != nil {
		return "", fmt.Errorf("postgres: register worker %q: %w", name, err)
	}
	return id, nil
}

// Heartbeat refreshes last_heartbeat_at — and, for a worker that publishes
// one, the capacity the claim predicate reads, so § 4 step 1's "register and
// heartbeat publish capacity" is literally what the statement does. It
// touches no other column: a heartbeat must stay cheap enough to run every
// few seconds, and active_attempts belongs to the claim/terminal
// transactions, never here.
func (r *WorkerRegistry) Heartbeat(ctx context.Context, name string) error {
	if r == nil || r.Pool == nil {
		return errors.New("postgres: worker registry has no pool")
	}
	if name == "" {
		return errors.New("postgres: Heartbeat requires a worker name")
	}
	var err error
	var rows int64
	if r.Capacity != 0 {
		if verr := regValidateCapacity(r.Capacity); verr != nil {
			return verr
		}
		tag, herr := r.Pool.Exec(ctx, `
			UPDATE workers SET last_heartbeat_at = now(), capacity = $2
			WHERE name = $1 AND status <> '`+WorkerStatusOffline+`'`, name, r.Capacity)
		err, rows = herr, tag.RowsAffected()
	} else {
		tag, herr := r.Pool.Exec(ctx, `
			UPDATE workers SET last_heartbeat_at = now()
			WHERE name = $1 AND status <> '`+WorkerStatusOffline+`'`, name)
		err, rows = herr, tag.RowsAffected()
	}
	if err != nil {
		return fmt.Errorf("postgres: heartbeat worker %q: %w", name, err)
	}
	if rows == 0 {
		return fmt.Errorf("postgres: heartbeat worker %q: %w", name, ErrNotFound)
	}
	return nil
}

// SetStatus moves a worker between the lifecycle statuses. Valid transitions
// are enforced in SQL, not by the caller: only the worker itself writes these
// rows and a bug must not be able to resurrect an offline worker as online
// without going through Register.
func (r *WorkerRegistry) SetStatus(ctx context.Context, name, status string) error {
	if r == nil || r.Pool == nil {
		return errors.New("postgres: worker registry has no pool")
	}
	from, ok := regAllowedStatusTransitions[status]
	if !ok {
		if status == WorkerStatusOnline {
			return errors.New("postgres: SetStatus cannot set online: only Register (an upsert) brings a worker online")
		}
		return fmt.Errorf("postgres: SetStatus unknown worker status %q", status)
	}
	if name == "" {
		return errors.New("postgres: SetStatus requires a worker name")
	}

	tag, err := r.Pool.Exec(ctx, `
		UPDATE workers SET status = $1
		WHERE name = $2 AND status = ANY($3)`, status, name, from)
	if err != nil {
		return fmt.Errorf("postgres: set worker status %q: %w", status, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("postgres: set worker %q status %q: no matching row: %w", name, status, ErrNotFound)
	}
	return nil
}

// regAllowedStatusTransitions maps a target status to the statuses it may be
// reached from. online is deliberately absent: it is reachable only through
// Register's upsert, so no status write can revive a worker.
var regAllowedStatusTransitions = map[string][]string{
	WorkerStatusDraining: {WorkerStatusOnline, WorkerStatusDraining},
	WorkerStatusOffline:  {WorkerStatusOnline, WorkerStatusDraining, WorkerStatusOffline},
}

// ListWorkersWithLiveness returns every worker, reporting a row whose
// heartbeat is older than heartbeatInterval * 3 as offline even while its
// stored status still says online — a worker that died without a graceful
// exit never writes its own offline row. The same holds for draining: a
// draining worker keeps heartbeating, so a silent one was killed mid-drain
// (a pod deleted during rollout) and would otherwise read "draining" forever
// (Runners showed workers 3 hours silent as draining; screenshot review).
//
// A zero heartbeatInterval falls back to internal/worker's 10s default; the
// store does not import that package, so the number is repeated here and
// pinned by a test.
func (r *WorkerRegistry) ListWorkersWithLiveness(ctx context.Context, heartbeatInterval time.Duration) ([]Worker, error) {
	if r == nil || r.Pool == nil {
		return nil, errors.New("postgres: worker registry has no pool")
	}
	if heartbeatInterval <= 0 {
		heartbeatInterval = regDefaultHeartbeat
	}
	window := heartbeatInterval * regLivenessIntervals

	rows, err := r.Pool.Query(ctx, `
		SELECT `+regWorkerColumns+`,
			CASE
				WHEN status IN ('`+WorkerStatusOnline+`', '`+WorkerStatusDraining+`') AND last_heartbeat_at < now() - $1::interval THEN '`+WorkerStatusOffline+`'
				ELSE status
			END
		FROM workers
		ORDER BY name`, regIntervalString(window))
	if err != nil {
		return nil, fmt.Errorf("postgres: list workers: %w", err)
	}
	defer rows.Close()

	var out []Worker
	for rows.Next() {
		var w Worker
		if err := rows.Scan(&w.ID, &w.Name, &w.Hostname, &w.Version, &w.DBStatus,
			&w.StartedAt, &w.LastHeartbeatAt, &w.LocalProfile, &w.Status); err != nil {
			return nil, fmt.Errorf("postgres: scan worker: %w", err)
		}
		w.LivenessWindow = window
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: list workers: %w", err)
	}
	return out, nil
}

// ListWorkers is ListWorkersWithLiveness at the default heartbeat interval.
func (r *WorkerRegistry) ListWorkers(ctx context.Context) ([]Worker, error) {
	return r.ListWorkersWithLiveness(ctx, regDefaultHeartbeat)
}

// regIntervalSecond is one second expressed as Postgres interval syntax, the
// unit regIntervalString multiplies.
const regIntervalSecond = 1000 * time.Millisecond

// regIntervalString renders a duration as a Postgres interval literal
// ("30 seconds", "235 seconds" — Postgres parses any count) because
// make_interval(secs => $1) would need a float8 and Postgres has no
// float8-to-interval cast. Durations here are whole seconds, and Round makes
// that explicit.
func regIntervalString(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return fmt.Sprintf("%d seconds", int64(d.Round(time.Second)/regIntervalSecond))
}
