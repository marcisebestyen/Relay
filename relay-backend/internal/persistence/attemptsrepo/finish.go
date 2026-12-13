package attemptsrepo

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/marcisebestyen/relay/relay-backend/internal/domain"
	"github.com/marcisebestyen/relay/relay-backend/internal/persistence/db"
)

// Finish sets a running attempt to a final status. result and errText may be
// nil (stored as NULL). It returns false when the attempt is not running.
func Finish(ctx context.Context, q db.Querier, id uuid.UUID, status domain.AttemptStatus, errText, errorKind *string, result []byte) (bool, error) {
	var res any
	if result != nil {
		res = result
	}
	tag, err := q.Exec(ctx, `
		UPDATE job_attempts SET
			status = $2,
			finished_at = now(),
			error = $3,
			error_kind = $4,
			result = $5
		WHERE id = $1 AND status = 'running'`,
		id, string(status), errText, errorKind, res)
	if err != nil {
		return false, fmt.Errorf("finish attempt %s: %w", id, err)
	}
	return tag.RowsAffected() == 1, nil
}

// FinishRunningForJob sets the running attempt of a job to a final status and
// returns its id and number. found is false when the job has no running attempt.
func FinishRunningForJob(ctx context.Context, q db.Querier, jobID uuid.UUID, status domain.AttemptStatus, errText, errorKind *string) (id uuid.UUID, number int, found bool, err error) {
	err = q.QueryRow(ctx, `
		UPDATE job_attempts SET
			status = $2,
			finished_at = now(),
			error = $3,
			error_kind = $4
		WHERE job_id = $1 AND status = 'running'
		RETURNING id, attempt_number`,
		jobID, string(status), errText, errorKind).Scan(&id, &number)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, 0, false, nil
	}
	if err != nil {
		return uuid.Nil, 0, false, fmt.Errorf("finish running attempt of job %s: %w", jobID, err)
	}
	return id, number, true, nil
}
