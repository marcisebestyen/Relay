//go:build integration

package claim_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/marcisebestyen/relay/relay-backend/internal/jobs/claim"
	"github.com/marcisebestyen/relay/relay-backend/internal/testutil/pgtest"
)

func newRenewer(t *testing.T, pool *pgxpool.Pool, lease time.Duration) *claim.Renewer {
	t.Helper()
	r, err := claim.NewRenewer(pool, lease)
	if err != nil {
		t.Fatalf("NewRenewer: %v", err)
	}
	return r
}

func leaseExpiry(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) time.Time {
	t.Helper()
	var at time.Time
	if err := pool.QueryRow(context.Background(),
		`SELECT lease_expires_at FROM jobs WHERE id = $1`, id).Scan(&at); err != nil {
		t.Fatalf("read lease: %v", err)
	}
	return at
}

func claimOne(t *testing.T, pool *pgxpool.Pool, worker uuid.UUID) *claim.ClaimedJob {
	t.Helper()
	insertJob(t, pool, defaultSpec("demo.echo"))
	got := mustClaim(t, newClaimer(t, pool), worker, allQueues, []string{"demo.echo"})
	if got == nil {
		t.Fatal("expected a claimed job")
	}
	return got
}

func leaseOf(cj *claim.ClaimedJob) claim.Lease {
	return claim.Lease{JobID: cj.Job.ID, ClaimToken: cj.ClaimToken}
}

func TestRenewExtendsLeaseOfOwnedJob(t *testing.T) {
	pool := pgtest.NewPool(t)
	worker := uuid.New()
	cj := claimOne(t, pool, worker)
	before := leaseExpiry(t, pool, cj.Job.ID)

	got, err := newRenewer(t, pool, time.Hour).Renew(context.Background(), worker, []claim.Lease{leaseOf(cj)})
	if err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if cancelAt, ok := got[cj.Job.ID]; !ok || cancelAt != nil {
		t.Fatalf("Renew result = %v, want job present with nil cancel_requested_at", got)
	}
	if after := leaseExpiry(t, pool, cj.Job.ID); !after.After(before.Add(30 * time.Minute)) {
		t.Fatalf("lease_expires_at = %v, want well after %v", after, before)
	}
}

func TestRenewSkipsJobsWithWrongTokenWorkerOrStatus(t *testing.T) {
	pool := pgtest.NewPool(t)
	worker := uuid.New()
	swapped := claimOne(t, pool, worker)
	other := claimOne(t, pool, worker)
	done := claimOne(t, pool, worker)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `UPDATE jobs SET claim_token = gen_random_uuid() WHERE id = $1`, swapped.Job.ID); err != nil {
		t.Fatalf("swap token: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE jobs SET status = 'completed' WHERE id = $1`, done.Job.ID); err != nil {
		t.Fatalf("complete job: %v", err)
	}

	r := newRenewer(t, pool, time.Hour)
	leases := []claim.Lease{leaseOf(swapped), leaseOf(done), leaseOf(other)}
	got, err := r.Renew(ctx, uuid.New(), leases)
	if err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("Renew by another worker = %v, want empty", got)
	}

	got, err = r.Renew(ctx, worker, leases)
	if err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if _, ok := got[other.Job.ID]; !ok || len(got) != 1 {
		t.Fatalf("Renew = %v, want only job %s", got, other.Job.ID)
	}
}

func TestRenewReturnsCancelRequestedAt(t *testing.T) {
	pool := pgtest.NewPool(t)
	worker := uuid.New()
	cj := claimOne(t, pool, worker)
	if _, err := pool.Exec(context.Background(),
		`UPDATE jobs SET cancel_requested_at = now() WHERE id = $1`, cj.Job.ID); err != nil {
		t.Fatalf("set cancel_requested_at: %v", err)
	}

	got, err := newRenewer(t, pool, time.Hour).Renew(context.Background(), worker, []claim.Lease{leaseOf(cj)})
	if err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if at := got[cj.Job.ID]; at == nil || at.IsZero() {
		t.Fatalf("cancel_requested_at = %v, want a time", at)
	}
}
