// Package recovery finds running jobs whose lease expired, marks their attempt
// lost and retries or fails the job. Many instances can run it at once.
package recovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/marcisebestyen/relay/relay-backend/internal/domain"
	"github.com/marcisebestyen/relay/relay-backend/internal/jobs/finalize"
	"github.com/marcisebestyen/relay/relay-backend/internal/jobs/retry"
	"github.com/marcisebestyen/relay/relay-backend/internal/persistence/attemptsrepo"
	"github.com/marcisebestyen/relay/relay-backend/internal/persistence/db"
	"github.com/marcisebestyen/relay/relay-backend/internal/persistence/eventsrepo"
	"github.com/marcisebestyen/relay/relay-backend/internal/persistence/jobsrepo"
)

const (
	batchSize = 100
	// leaseExpired is stored as the job's last_error and the lost attempt's error.
	leaseExpired = "lease expired"
)

// Recoverer recovers jobs with expired leases.
type Recoverer struct {
	pool      *pgxpool.Pool
	retryBase time.Duration
	retryMax  time.Duration
	newRand   func() *rand.Rand
	logger    *slog.Logger
}

// Option changes how a Recoverer is built.
type Option func(*Recoverer)

// WithRand sets the source of retry jitter. Tests use it to get fixed delays.
func WithRand(newRand func() *rand.Rand) Option {
	return func(r *Recoverer) { r.newRand = newRand }
}

// WithLogger sets the logger for recovered jobs. The default is slog.Default.
func WithLogger(logger *slog.Logger) Option {
	return func(r *Recoverer) { r.logger = logger }
}

// New builds a Recoverer. Retry delays grow from retryBase up to retryMax, like
// the ones the Finalizer schedules.
func New(pool *pgxpool.Pool, retryBase, retryMax time.Duration, opts ...Option) (*Recoverer, error) {
	if pool == nil {
		return nil, errors.New("recoverer needs a database pool")
	}
	if retryBase <= 0 || retryMax < retryBase {
		return nil, errors.New("recoverer retry delays need 0 < base <= max")
	}
	r := &Recoverer{
		pool: pool, retryBase: retryBase, retryMax: retryMax,
		// A fresh generator per call, because *rand.Rand is not safe across goroutines.
		newRand: func() *rand.Rand { return rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())) },
		logger:  slog.Default(),
	}
	for _, opt := range opts {
		opt(r)
	}
	return r, nil
}

// recovered is one job handled in a batch, kept for logging after the commit.
type recovered struct {
	jobID, workerID uuid.UUID
	to              domain.JobStatus
}

// Recover handles every expired lease, one short transaction per batch of
// up to 100 jobs. It returns how many jobs it recovered.
func (r *Recoverer) Recover(ctx context.Context) (int, error) {
	total := 0
	for {
		var done []recovered
		var locked int
		err := db.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
			leases, err := jobsrepo.LockExpired(ctx, tx, batchSize)
			if err != nil {
				return err
			}
			locked = len(leases)
			done = make([]recovered, 0, len(leases))
			for _, l := range leases {
				to, err := r.recoverOne(ctx, tx, l)
				if err != nil {
					return err
				}
				done = append(done, recovered{jobID: l.JobID, workerID: l.WorkerID, to: to})
			}
			return nil
		})
		if err != nil {
			return total, err
		}
		for _, d := range done {
			r.logger.Info("recovered job with expired lease",
				"job_id", d.jobID, "worker_id", d.workerID, "status", d.to)
		}
		total += locked
		if locked < batchSize {
			return total, nil
		}
	}
}

// recoverOne marks the running attempt lost and moves the job on. The writes
// are fenced by the claim token read under the row lock.
func (r *Recoverer) recoverOne(ctx context.Context, tx pgx.Tx, l jobsrepo.ExpiredLease) (domain.JobStatus, error) {
	text, kind := leaseExpired, string(finalize.KindLost)
	attemptID, attemptNumber, found, err := attemptsrepo.FinishRunningForJob(ctx, tx, l.JobID, domain.AttemptLost, &text, &kind)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("job %s has no running attempt", l.JobID)
	}

	to := domain.JobFailed
	var delay time.Duration
	switch {
	case l.CancelRequestedAt != nil:
		to = domain.JobCancelled
	case finalize.ShouldRetry(l.CycleAttemptCount, l.MaxAttempts, finalize.KindLost):
		to = domain.JobPending
		delay = retry.NextDelay(l.CycleAttemptCount, r.retryBase, r.retryMax, r.newRand())
	}

	var retryAt time.Time
	var owned bool
	switch to {
	case domain.JobPending:
		retryAt, owned, err = jobsrepo.RescheduleOwned(ctx, tx, l.JobID, l.ClaimToken, delay, &text)
	case domain.JobCancelled:
		owned, err = jobsrepo.FinishOwned(ctx, tx, l.JobID, l.ClaimToken, to, nil)
	default:
		owned, err = jobsrepo.FinishOwned(ctx, tx, l.JobID, l.ClaimToken, to, &text)
	}
	if err != nil {
		return "", err
	}
	if !owned {
		return "", fmt.Errorf("job %s changed while locked", l.JobID)
	}
	if err := appendEvents(ctx, tx, l.JobID, attemptID, attemptNumber, to, delay, retryAt); err != nil {
		return "", err
	}
	return to, nil
}

// appendEvents writes the same event shapes the finalizer writes for a failed attempt.
func appendEvents(ctx context.Context, tx pgx.Tx, jobID, attemptID uuid.UUID, attemptNumber int, to domain.JobStatus, delay time.Duration, retryAt time.Time) error {
	type step struct {
		typ  string
		data any
	}
	steps := []step{{eventsrepo.TypeAttemptLost, map[string]any{
		"attempt_number": attemptNumber, "error_kind": string(finalize.KindLost),
	}}}
	if to == domain.JobPending {
		steps = append(steps, step{eventsrepo.TypeRetryScheduled, map[string]any{
			"attempt_number": attemptNumber,
			"retry_at":       retryAt,
			"delay_ms":       delay.Milliseconds(),
		}})
	}
	steps = append(steps, step{eventsrepo.TypeJobStatusChanged, map[string]string{
		"from": string(domain.JobRunning), "to": string(to),
	}})
	for _, s := range steps {
		data, err := json.Marshal(s.data)
		if err != nil {
			return fmt.Errorf("marshal %s data: %w", s.typ, err)
		}
		if err := eventsrepo.Append(ctx, tx, eventsrepo.Event{JobID: jobID, AttemptID: &attemptID, Type: s.typ, Data: data}); err != nil {
			return err
		}
	}
	return nil
}
