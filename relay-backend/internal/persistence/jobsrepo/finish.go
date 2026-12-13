package jobsrepo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/marcisebestyen/relay/relay-backend/internal/domain"
	"github.com/marcisebestyen/relay/relay-backend/internal/persistence/db"
)

// FinishOwned moves a running job to status completed or failed and clears
// ownership. It only matches while claimToken is still the job's token. It
// returns false when no row matched, so the caller's claim is stale.
func FinishOwned(ctx context.Context, q db.Querier, id, claimToken uuid.UUID, status domain.JobStatus, lastError *string) (bool, error) {
	tag, err := q.Exec(ctx, `
		UPDATE jobs SET
			status = $3,
			last_error = $4,
			completed_at = CASE WHEN $3 = 'completed' THEN now() ELSE completed_at END,
			worker_id = NULL,
			lease_expires_at = NULL,
			claim_token = NULL,
			updated_at = now()
		WHERE id = $1 AND status = 'running' AND claim_token = $2`,
		id, claimToken, string(status), lastError)
	if err != nil {
		return false, fmt.Errorf("finish job %s: %w", id, err)
	}
	return tag.RowsAffected() == 1, nil
}

// RescheduleOwned puts a running job back to pending for a retry, due delay
// from now by the database clock, and clears ownership. It only matches while
// claimToken is still the job's token. It returns the new scheduled_at, or
// false when no row matched, so the caller's claim is stale.
func RescheduleOwned(ctx context.Context, q db.Querier, id, claimToken uuid.UUID, delay time.Duration, lastError *string) (time.Time, bool, error) {
	var scheduledAt time.Time
	err := q.QueryRow(ctx, `
		UPDATE jobs SET
			status = 'pending',
			scheduled_at = now() + make_interval(secs => $3),
			last_error = $4,
			worker_id = NULL,
			lease_expires_at = NULL,
			claim_token = NULL,
			updated_at = now()
		WHERE id = $1 AND status = 'running' AND claim_token = $2
		RETURNING scheduled_at`,
		id, claimToken, delay.Seconds(), lastError).Scan(&scheduledAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("reschedule job %s: %w", id, err)
	}
	return scheduledAt.UTC(), true, nil
}
