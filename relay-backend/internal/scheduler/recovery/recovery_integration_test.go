//go:build integration

package recovery_test

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/marcisebestyen/relay/relay-backend/internal/domain"
	"github.com/marcisebestyen/relay/relay-backend/internal/jobs/claim"
	"github.com/marcisebestyen/relay/relay-backend/internal/persistence/attemptsrepo"
	"github.com/marcisebestyen/relay/relay-backend/internal/persistence/eventsrepo"
	"github.com/marcisebestyen/relay/relay-backend/internal/persistence/jobsrepo"
	"github.com/marcisebestyen/relay/relay-backend/internal/persistence/queuesrepo"
	"github.com/marcisebestyen/relay/relay-backend/internal/scheduler/recovery"
	"github.com/marcisebestyen/relay/relay-backend/internal/testutil/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }

const (
	testLease = 30 * time.Second
	handler   = "demo.echo"
	retryBase = time.Hour
	retryMax  = 2 * time.Hour
)

func insertPendingJob(t *testing.T, pool *pgxpool.Pool, maxAttempts int) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	if err := queuesrepo.Ensure(ctx, pool, "default"); err != nil {
		t.Fatalf("ensure queue: %v", err)
	}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	job := domain.Job{
		ID:          uuid.New(),
		Handler:     handler,
		Payload:     json.RawMessage(`{}`),
		Queue:       "default",
		Status:      domain.JobPending,
		Priority:    50,
		ScheduledAt: now.Add(-time.Hour),
		MaxAttempts: maxAttempts,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := jobsrepo.Create(ctx, pool, job); err != nil {
		t.Fatalf("insert job: %v", err)
	}
	return job.ID
}

func claimJob(t *testing.T, pool *pgxpool.Pool) (*claim.ClaimedJob, uuid.UUID) {
	t.Helper()
	c, err := claim.NewClaimer(pool, testLease)
	if err != nil {
		t.Fatalf("NewClaimer: %v", err)
	}
	workerID := uuid.New()
	got, err := c.Claim(context.Background(), workerID, []string{"default"}, []string{handler})
	if err != nil || got == nil {
		t.Fatalf("Claim = (%v, %v), want a job", got, err)
	}
	return got, workerID
}

// expire makes the lease of a running job run out, as if its worker died.
func expire(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE jobs SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, id); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
}

func newRecoverer(t *testing.T, pool *pgxpool.Pool) *recovery.Recoverer {
	t.Helper()
	r, err := recovery.New(pool, retryBase, retryMax, recovery.WithRand(func() *rand.Rand {
		return rand.New(rand.NewPCG(7, 7))
	}))
	if err != nil {
		t.Fatalf("New recoverer: %v", err)
	}
	return r
}

func recoverAll(t *testing.T, r *recovery.Recoverer) int {
	t.Helper()
	n, err := r.Recover(context.Background())
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	return n
}

func ownership(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) (workerID, claimToken *uuid.UUID, lease *time.Time) {
	t.Helper()
	err := pool.QueryRow(context.Background(),
		`SELECT worker_id, claim_token, lease_expires_at FROM jobs WHERE id = $1`, id).
		Scan(&workerID, &claimToken, &lease)
	if err != nil {
		t.Fatalf("read ownership: %v", err)
	}
	return workerID, claimToken, lease
}

func eventTypes(t *testing.T, pool *pgxpool.Pool, jobID uuid.UUID) []string {
	t.Helper()
	events, err := eventsrepo.ListByJob(context.Background(), pool, jobID, 0, 100)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	types := make([]string, 0, len(events))
	for _, e := range events {
		types = append(types, e.Type)
	}
	return types
}

func getJob(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) domain.Job {
	t.Helper()
	job, err := jobsrepo.GetByID(context.Background(), pool, id)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	return job
}

func onlyAttempt(t *testing.T, pool *pgxpool.Pool, jobID uuid.UUID) (domain.JobAttempt, *string) {
	t.Helper()
	attempts, err := attemptsrepo.ListByJob(context.Background(), pool, jobID, 0, 10)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("ListByJob = (%d attempts, %v), want 1", len(attempts), err)
	}
	var kind *string
	if err := pool.QueryRow(context.Background(),
		`SELECT error_kind FROM job_attempts WHERE id = $1`, attempts[0].ID).Scan(&kind); err != nil {
		t.Fatalf("read error_kind: %v", err)
	}
	return attempts[0], kind
}

func requireLastError(t *testing.T, job domain.Job, want string) {
	t.Helper()
	if job.LastError == nil || *job.LastError != want {
		t.Fatalf("last_error = %v, want %q", job.LastError, want)
	}
}

func requireEvents(t *testing.T, pool *pgxpool.Pool, id uuid.UUID, want ...string) {
	t.Helper()
	if got := eventTypes(t, pool, id); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func requireOwnershipCleared(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) {
	t.Helper()
	if w, tok, lease := ownership(t, pool, id); w != nil || tok != nil || lease != nil {
		t.Fatalf("ownership not cleared: worker=%v token=%v lease=%v", w, tok, lease)
	}
}

func TestRecover_ExpiredLeaseWithBudget_MarksAttemptLostAndSchedulesRetry(t *testing.T) {
	pool := pgtest.NewPool(t)
	id := insertPendingJob(t, pool, 3)
	claimJob(t, pool)
	expire(t, pool, id)

	if n := recoverAll(t, newRecoverer(t, pool)); n != 1 {
		t.Fatalf("recovered = %d, want 1", n)
	}

	job := getJob(t, pool, id)
	if job.Status != domain.JobPending || job.CompletedAt != nil {
		t.Fatalf("job = status %s completed_at %v, want pending without completion", job.Status, job.CompletedAt)
	}
	requireLastError(t, job, "lease expired")
	requireOwnershipCleared(t, pool, id)
	var future bool
	if err := pool.QueryRow(context.Background(),
		`SELECT scheduled_at > now() AND scheduled_at <= now() + $2 * interval '1 second' FROM jobs WHERE id = $1`,
		id, retryMax.Seconds()).Scan(&future); err != nil || !future {
		t.Fatalf("scheduled_at not in the backoff window: %v, %v", future, err)
	}
	attempt, kind := onlyAttempt(t, pool, id)
	if attempt.Status != domain.AttemptLost || attempt.FinishedAt == nil || kind == nil || *kind != "lost" {
		t.Fatalf("attempt = status %s finished %v kind %v, want lost with timestamp and kind lost", attempt.Status, attempt.FinishedAt, kind)
	}
	requireEvents(t, pool, id, eventsrepo.TypeAttemptStarted, eventsrepo.TypeAttemptLost,
		eventsrepo.TypeRetryScheduled, eventsrepo.TypeJobStatusChanged)
}

func TestRecover_LostAttemptCountsAgainstBudget(t *testing.T) {
	pool := pgtest.NewPool(t)
	id := insertPendingJob(t, pool, 3)
	claimJob(t, pool)
	expire(t, pool, id)
	recoverAll(t, newRecoverer(t, pool))

	var cycle, total int
	if err := pool.QueryRow(context.Background(),
		`SELECT cycle_attempt_count, attempt_count FROM jobs WHERE id = $1`, id).Scan(&cycle, &total); err != nil {
		t.Fatalf("read counters: %v", err)
	}
	if cycle != 1 || total != 1 {
		t.Fatalf("attempt counts = cycle %d total %d, want 1 and 1", cycle, total)
	}
}

func TestRecover_BudgetSpent_FailsJobWithLeaseExpired(t *testing.T) {
	pool := pgtest.NewPool(t)
	id := insertPendingJob(t, pool, 1)
	claimJob(t, pool)
	expire(t, pool, id)

	if n := recoverAll(t, newRecoverer(t, pool)); n != 1 {
		t.Fatalf("recovered = %d, want 1", n)
	}

	job := getJob(t, pool, id)
	if job.Status != domain.JobFailed {
		t.Fatalf("status = %s, want failed", job.Status)
	}
	requireLastError(t, job, "lease expired")
	requireOwnershipCleared(t, pool, id)
	if attempt, _ := onlyAttempt(t, pool, id); attempt.Status != domain.AttemptLost {
		t.Fatalf("attempt status = %s, want lost", attempt.Status)
	}
	requireEvents(t, pool, id, eventsrepo.TypeAttemptStarted, eventsrepo.TypeAttemptLost, eventsrepo.TypeJobStatusChanged)
}

func TestRecover_CancelRequested_CancelsJobInsteadOfRetry(t *testing.T) {
	pool := pgtest.NewPool(t)
	id := insertPendingJob(t, pool, 3)
	claimJob(t, pool)
	if _, err := pool.Exec(context.Background(),
		`UPDATE jobs SET cancel_requested_at = now() WHERE id = $1`, id); err != nil {
		t.Fatalf("request cancel: %v", err)
	}
	expire(t, pool, id)

	if n := recoverAll(t, newRecoverer(t, pool)); n != 1 {
		t.Fatalf("recovered = %d, want 1", n)
	}

	job := getJob(t, pool, id)
	if job.Status != domain.JobCancelled || job.CompletedAt == nil {
		t.Fatalf("job = status %s completed_at %v, want cancelled with completion time", job.Status, job.CompletedAt)
	}
	requireOwnershipCleared(t, pool, id)
	requireEvents(t, pool, id, eventsrepo.TypeAttemptStarted, eventsrepo.TypeAttemptLost, eventsrepo.TypeJobStatusChanged)
}

func TestRecover_StatusChangedEvent_RecordsRunningToNewStatus(t *testing.T) {
	pool := pgtest.NewPool(t)
	id := insertPendingJob(t, pool, 3)
	claimJob(t, pool)
	expire(t, pool, id)
	recoverAll(t, newRecoverer(t, pool))

	events, err := eventsrepo.ListByJob(context.Background(), pool, id, 0, 100)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	last := events[len(events)-1]
	if last.Type != eventsrepo.TypeJobStatusChanged || string(last.Data) != `{"to": "pending", "from": "running"}` {
		t.Fatalf("last event = %s %s, want job.status_changed running -> pending", last.Type, last.Data)
	}
	if last.AttemptID == nil {
		t.Fatal("status event has no attempt id")
	}
}

func TestRecover_LeaseStillValid_LeavesJobAlone(t *testing.T) {
	pool := pgtest.NewPool(t)
	id := insertPendingJob(t, pool, 3)
	claimJob(t, pool)

	if n := recoverAll(t, newRecoverer(t, pool)); n != 0 {
		t.Fatalf("recovered = %d, want 0", n)
	}
	if job := getJob(t, pool, id); job.Status != domain.JobRunning {
		t.Fatalf("status = %s, want running", job.Status)
	}
	requireEvents(t, pool, id, eventsrepo.TypeAttemptStarted)
}

func TestRecover_RecoveredJobCanBeClaimedAgainByAnotherWorker(t *testing.T) {
	pool := pgtest.NewPool(t)
	id := insertPendingJob(t, pool, 3)
	first, _ := claimJob(t, pool)
	expire(t, pool, id)
	recoverAll(t, newRecoverer(t, pool))
	if _, err := pool.Exec(context.Background(), `UPDATE jobs SET scheduled_at = now() WHERE id = $1`, id); err != nil {
		t.Fatalf("pull retry forward: %v", err)
	}

	second, _ := claimJob(t, pool)
	if second.Job.ID != id || second.AttemptNumber != 2 || second.CycleAttemptCount != 2 || second.ClaimToken == first.ClaimToken {
		t.Fatalf("second claim = %+v, want attempt 2 with a new token", second)
	}
}

func TestRecover_RenewRacesRecovery_NeverRecoversRenewedLease(t *testing.T) {
	pool := pgtest.NewPool(t)
	renewer, err := claim.NewRenewer(pool, testLease)
	if err != nil {
		t.Fatalf("NewRenewer: %v", err)
	}
	r := newRecoverer(t, pool)
	for i := range 40 {
		id := insertPendingJob(t, pool, 3)
		cj, workerID := claimJob(t, pool)
		expire(t, pool, id)

		var wg sync.WaitGroup
		var owned map[uuid.UUID]*time.Time
		var renewErr, recoverErr error
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			owned, renewErr = renewer.Renew(context.Background(), workerID, []claim.Lease{{JobID: id, ClaimToken: cj.ClaimToken}})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, recoverErr = r.Recover(context.Background())
		}()
		close(start)
		wg.Wait()
		if renewErr != nil || recoverErr != nil {
			t.Fatalf("round %d: renew %v, recover %v", i, renewErr, recoverErr)
		}

		job := getJob(t, pool, id)
		if _, renewed := owned[id]; renewed {
			if job.Status != domain.JobRunning {
				t.Fatalf("round %d: renewed lease was recovered, status %s", i, job.Status)
			}
		} else if job.Status != domain.JobPending {
			t.Fatalf("round %d: renew lost but status %s, want pending", i, job.Status)
		}
		if _, err := pool.Exec(context.Background(), `DELETE FROM jobs WHERE id = $1`, id); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
	}
}

// seedExpiredRunning inserts n running jobs, each with a running attempt and an expired lease.
func seedExpiredRunning(t *testing.T, pool *pgxpool.Pool, n int) []uuid.UUID {
	t.Helper()
	ctx := context.Background()
	if err := queuesrepo.Ensure(ctx, pool, "default"); err != nil {
		t.Fatalf("ensure queue: %v", err)
	}
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = uuid.New()
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO jobs (id, handler, payload, queue, status, max_attempts, attempt_count, cycle_attempt_count,
			worker_id, claim_token, lease_expires_at)
		SELECT id, 'demo.echo', '{}', 'default', 'running', 3, 1, 1,
			gen_random_uuid(), gen_random_uuid(), now() - interval '1 minute'
		FROM unnest($1::uuid[]) AS id`, ids); err != nil {
		t.Fatalf("seed jobs: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO job_attempts (id, job_id, attempt_number, worker_id, status)
		SELECT gen_random_uuid(), id, 1, worker_id, 'running' FROM jobs WHERE id = ANY($1)`, ids); err != nil {
		t.Fatalf("seed attempts: %v", err)
	}
	return ids
}

func TestRecover_TwoRecoverersInParallel_RecoverEachJobOnce(t *testing.T) {
	pool := pgtest.NewPool(t)
	ids := seedExpiredRunning(t, pool, 30)
	a, b := newRecoverer(t, pool), newRecoverer(t, pool)

	var wg sync.WaitGroup
	counts := make([]int, 2)
	errs := make([]error, 2)
	start := make(chan struct{})
	for i, r := range []*recovery.Recoverer{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			counts[i], errs[i] = r.Recover(context.Background())
		}()
	}
	close(start)
	wg.Wait()

	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("Recover errors: %v, %v", errs[0], errs[1])
	}
	if counts[0]+counts[1] != len(ids) {
		t.Fatalf("recovered = %d + %d, want %d in total", counts[0], counts[1], len(ids))
	}
	for _, id := range ids {
		lost := 0
		for _, typ := range eventTypes(t, pool, id) {
			if typ == eventsrepo.TypeAttemptLost {
				lost++
			}
		}
		if lost != 1 {
			t.Fatalf("job %s has %d attempt.lost events, want 1", id, lost)
		}
	}
}

func TestRecover_MoreThanOneBatch_RecoversAll(t *testing.T) {
	pool := pgtest.NewPool(t)
	ids := seedExpiredRunning(t, pool, 250)

	if n := recoverAll(t, newRecoverer(t, pool)); n != len(ids) {
		t.Fatalf("recovered = %d, want %d", n, len(ids))
	}
	var running int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM jobs WHERE status = 'running'`).Scan(&running); err != nil || running != 0 {
		t.Fatalf("running jobs left = %d, %v, want 0", running, err)
	}
}

func TestRecover_NothingExpired_ReturnsZero(t *testing.T) {
	pool := pgtest.NewPool(t)
	if n := recoverAll(t, newRecoverer(t, pool)); n != 0 {
		t.Fatalf("recovered = %d, want 0", n)
	}
}
