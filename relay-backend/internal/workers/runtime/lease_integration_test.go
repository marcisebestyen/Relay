//go:build integration

package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/marcisebestyen/relay/relay-backend/internal/domain"
	"github.com/marcisebestyen/relay/relay-backend/internal/jobs/claim"
	"github.com/marcisebestyen/relay/relay-backend/internal/jobs/finalize"
	"github.com/marcisebestyen/relay/relay-backend/internal/testutil/pgtest"
	rt "github.com/marcisebestyen/relay/relay-backend/internal/workers/runtime"
	"github.com/marcisebestyen/relay/relay-backend/pkg/relay"
)

const (
	itLease     = 2 * time.Second
	itHeartbeat = 500 * time.Millisecond
)

// flakyRenewer wraps the real renewer and fails on demand.
type flakyRenewer struct {
	inner   rt.LeaseRenewer
	failing atomic.Bool
}

func (f *flakyRenewer) Renew(ctx context.Context, workerID uuid.UUID, leases []claim.Lease) (map[uuid.UUID]*time.Time, error) {
	if f.failing.Load() {
		return nil, errors.New("injected database outage")
	}
	return f.inner.Renew(ctx, workerID, leases)
}

type jobRow struct {
	status string
	worker *uuid.UUID
	token  *uuid.UUID
	lease  time.Time
}

func readJob(t *testing.T, pool *pgxpool.Pool) jobRow {
	t.Helper()
	var r jobRow
	err := pool.QueryRow(context.Background(),
		`SELECT status, worker_id, claim_token, lease_expires_at FROM jobs`).Scan(&r.status, &r.worker, &r.token, &r.lease)
	if err != nil {
		t.Fatalf("read job: %v", err)
	}
	return r
}

// leaseRun is a runtime with a short lease and one blocking job.
type leaseRun struct {
	pool     *pgxpool.Pool
	logs     *syncBuffer
	started  chan struct{}
	causes   chan error
	release  chan struct{}
	workerID uuid.UUID
	flaky    *flakyRenewer
	cancel   context.CancelFunc
	done     chan error
}

func startLeaseJob(t *testing.T) *leaseRun {
	t.Helper()
	pool := pgtest.NewPool(t)
	createJobs(t, pool, 1)
	lr := &leaseRun{
		pool:    pool,
		logs:    &syncBuffer{},
		started: make(chan struct{}, 4),
		causes:  make(chan error, 4),
		release: make(chan struct{}),
	}
	handler := relay.HandlerFunc(func(ctx context.Context, p json.RawMessage) (json.RawMessage, error) {
		lr.started <- struct{}{}
		select {
		case <-ctx.Done():
			lr.causes <- context.Cause(ctx)
			return nil, ctx.Err()
		case <-lr.release:
			return p, nil
		}
	})
	lr.flaky = &flakyRenewer{inner: newRealRenewer(t, pool, itLease)}
	r, workerID := newIntegrationRuntime(t, pool, 1, handler, func(c *rt.Config) {
		c.HeartbeatInterval = itHeartbeat
		c.LeaseDuration = itLease
		c.Renewer = lr.flaky
		c.Logger = slog.New(slog.NewTextHandler(lr.logs, nil))
	})
	lr.workerID = workerID
	ctx, cancel := context.WithCancel(context.Background())
	lr.cancel = cancel
	lr.done = make(chan error, 1)
	go func() { lr.done <- r.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-lr.done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(15 * time.Second):
		}
	})
	select {
	case <-lr.started:
	case <-time.After(10 * time.Second):
		t.Fatal("handler did not start")
	}
	return lr
}

func (lr *leaseRun) waitCause(t *testing.T, within time.Duration) error {
	t.Helper()
	select {
	case err := <-lr.causes:
		return err
	case <-time.After(within):
		t.Fatalf("handler context not cancelled within %s", within)
		return nil
	}
}

func TestLongJobKeepsItsLeaseAndStaysRunning(t *testing.T) {
	lr := startLeaseJob(t)
	first := readJob(t, lr.pool)

	waitUntil := time.Now().Add(2*itLease + itHeartbeat)
	waitFor(t, "two lease durations to pass", func() bool { return time.Now().After(waitUntil) })

	later := readJob(t, lr.pool)
	if later.status != "running" || later.token == nil || *later.token != *first.token ||
		later.worker == nil || *later.worker != lr.workerID {
		t.Fatalf("job after two leases = %+v, want running with the same owner and token as %+v", later, first)
	}
	if !later.lease.After(first.lease.Add(itLease)) {
		t.Fatalf("lease_expires_at = %v, want well after the first lease %v", later.lease, first.lease)
	}
	close(lr.release)
	waitForCount(t, lr.pool, domain.JobCompleted, 1)
}

func TestStolenOwnershipCancelsHandlerAndBlocksFinalize(t *testing.T) {
	lr := startLeaseJob(t)
	if _, err := lr.pool.Exec(context.Background(), `UPDATE jobs SET claim_token = gen_random_uuid()`); err != nil {
		t.Fatalf("swap token: %v", err)
	}
	swapped := readJob(t, lr.pool)

	if cause := lr.waitCause(t, 2*itHeartbeat+time.Second); !errors.Is(cause, finalize.ErrOwnershipLost) {
		t.Fatalf("cancel cause = %v, want ErrOwnershipLost", cause)
	}
	waitFor(t, "finalize to be rejected", func() bool { return lr.logs.count("attempt ownership lost") == 1 })

	after := readJob(t, lr.pool)
	if after.status != "running" || *after.token != *swapped.token {
		t.Fatalf("job after rejected finalize = %+v, want untouched %+v", after, swapped)
	}
}

func TestLongOutageSelfFencesHandlerAndLogsIt(t *testing.T) {
	lr := startLeaseJob(t)

	lr.flaky.failing.Store(true)

	if cause := lr.waitCause(t, itLease+time.Second); !errors.Is(cause, rt.ErrSelfFenced) {
		t.Fatalf("cancel cause = %v, want ErrSelfFenced", cause)
	}
	if n := lr.logs.count("lease renewal failing, self-fencing: cancelling all handlers"); n != 1 {
		t.Fatalf("self-fence message logged %d times, want 1; logs:\n%s", n, lr.logs.String())
	}
}
