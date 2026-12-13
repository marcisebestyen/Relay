package claim

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Lease names one job a worker holds, with the token that proves it.
type Lease struct {
	JobID      uuid.UUID
	ClaimToken uuid.UUID
}

// Renewer extends the leases of jobs a worker is running. Lease times use the database clock.
type Renewer struct {
	pool  *pgxpool.Pool
	lease time.Duration
}

// NewRenewer builds a Renewer that sets each lease to lease length from now.
func NewRenewer(pool *pgxpool.Pool, lease time.Duration) (*Renewer, error) {
	if pool == nil {
		return nil, errors.New("renewer needs a database pool")
	}
	if lease <= 0 {
		return nil, errors.New("renewer lease must be > 0")
	}
	return &Renewer{pool: pool, lease: lease}, nil
}

// renewSQL extends every lease whose job is still running, owned by this
// worker and carries the same claim token, in one statement. Jobs that
// fail any of these checks are simply not returned. updated_at is left alone
// because a lease extension is not a change to the job.
const renewSQL = `
UPDATE jobs SET lease_expires_at = now() + make_interval(secs => $1)
WHERE status = 'running'
  AND worker_id = $2
  AND (id, claim_token) IN (SELECT * FROM unnest($3::uuid[], $4::uuid[]))
RETURNING id, cancel_requested_at`

// Renew extends the leases in leases. The result holds the jobs still owned,
// each with its cancel_requested_at (nil when unset). A job missing from the
// result is no longer owned by this worker.
func (r *Renewer) Renew(ctx context.Context, workerID uuid.UUID, leases []Lease) (map[uuid.UUID]*time.Time, error) {
	owned := make(map[uuid.UUID]*time.Time, len(leases))
	if len(leases) == 0 {
		return owned, nil
	}
	ids := make([]uuid.UUID, len(leases))
	tokens := make([]uuid.UUID, len(leases))
	for i, l := range leases {
		ids[i], tokens[i] = l.JobID, l.ClaimToken
	}
	rows, err := r.pool.Query(ctx, renewSQL, r.lease.Seconds(), workerID, ids, tokens)
	if err != nil {
		return nil, fmt.Errorf("renew leases: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var cancelAt *time.Time
		if err := rows.Scan(&id, &cancelAt); err != nil {
			return nil, fmt.Errorf("scan renewed lease: %w", err)
		}
		owned[id] = cancelAt
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("renew leases: %w", err)
	}
	return owned, nil
}
