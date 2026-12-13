package runtime_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/marcisebestyen/relay/relay-backend/internal/jobs/claim"
	"github.com/marcisebestyen/relay/relay-backend/internal/jobs/finalize"
	rt "github.com/marcisebestyen/relay/relay-backend/internal/workers/runtime"
	"github.com/marcisebestyen/relay/relay-backend/pkg/relay"
)

const (
	leaseTestHeartbeat = 10 * time.Millisecond
	leaseTestLease     = 600 * time.Millisecond
)

// leaseHarness runs jobs whose handler blocks until release is closed. It
// reports the cancel cause of its context, then keeps running until release,
// like a handler that is slow to stop.
type leaseHarness struct {
	*harness
	release chan struct{}
	once    sync.Once
	causes  chan error
	logs    *syncBuffer
	cancel  context.CancelFunc
	done    <-chan error
}

func startLeaseRun(t *testing.T, jobs ...claim.ClaimedJob) *leaseHarness {
	t.Helper()
	return startLeaseRunWith(t, nil, jobs...)
}

func startLeaseRunWith(t *testing.T, mutate func(*rt.Config), jobs ...claim.ClaimedJob) *leaseHarness {
	t.Helper()
	lh := &leaseHarness{
		harness: newHarness(t, jobs...),
		release: make(chan struct{}),
		causes:  make(chan error, 8),
		logs:    &syncBuffer{},
	}
	lh.registry = relay.NewRegistry()
	err := lh.registry.Register("demo.echo", relay.HandlerFunc(func(ctx context.Context, p json.RawMessage) (json.RawMessage, error) {
		select {
		case <-ctx.Done():
			lh.causes <- context.Cause(ctx)
			<-lh.release
			return nil, ctx.Err()
		case <-lh.release:
			return p, nil
		}
	}))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	lh.cfg.Registry = lh.registry
	lh.cfg.Concurrency = 2
	lh.cfg.HeartbeatInterval = leaseTestHeartbeat
	lh.cfg.LeaseDuration = leaseTestLease
	lh.cfg.Logger = slog.New(slog.NewTextHandler(lh.logs, nil))
	if mutate != nil {
		mutate(&lh.cfg)
	}
	r, err := rt.New(lh.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	lh.cancel = cancel
	lh.done = startRun(ctx, r)
	t.Cleanup(func() {
		lh.releaseAll()
		cancel()
		select {
		case err := <-lh.done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(10 * time.Second):
		}
	})
	return lh
}

func (lh *leaseHarness) releaseAll() { lh.once.Do(func() { close(lh.release) }) }

func (lh *leaseHarness) waitCause(t *testing.T) error {
	t.Helper()
	select {
	case err := <-lh.causes:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("handler context was not cancelled")
		return nil
	}
}

func TestRenewsActiveJobsEveryTick(t *testing.T) {
	job := newJob("demo.echo")
	lh := startLeaseRun(t, job)

	waitFor(t, "three renewals", func() bool { return lh.renewer.callCount() >= 3 })
	last := lh.renewer.lastCall()
	if len(last) != 1 || last[0].JobID != job.Job.ID || last[0].ClaimToken != job.ClaimToken {
		t.Fatalf("renewed leases = %+v, want job %s with its claim token", last, job.Job.ID)
	}
	lh.releaseAll()
}

func TestOwnershipLostCancelsHandlerWithCause(t *testing.T) {
	job := newJob("demo.echo")
	lh := startLeaseRun(t, job)
	waitFor(t, "first renewal", func() bool { return lh.renewer.callCount() >= 1 })

	lh.renewer.loseOwnership(job.Job.ID)

	if cause := lh.waitCause(t); cause != finalize.ErrOwnershipLost {
		t.Fatalf("cancel cause = %v, want ErrOwnershipLost", cause)
	}
}

func TestOwnershipLostCancelsOnlyThatJob(t *testing.T) {
	lost, kept := newJob("demo.echo"), newJob("demo.echo")
	lh := startLeaseRun(t, lost, kept)
	waitFor(t, "both jobs renewed", func() bool { return len(lh.renewer.lastCall()) == 2 })

	lh.renewer.loseOwnership(lost.Job.ID)
	if cause := lh.waitCause(t); cause != finalize.ErrOwnershipLost {
		t.Fatalf("cancel cause = %v, want ErrOwnershipLost", cause)
	}

	waitFor(t, "lost job leaves the renewal set", func() bool {
		last := lh.renewer.lastCall()
		return len(last) == 1 && last[0].JobID == kept.Job.ID
	})
	select {
	case cause := <-lh.causes:
		t.Fatalf("second handler was cancelled too: %v", cause)
	default:
	}
	lh.releaseAll()
}

func TestCancelRequestedHookGetsTime(t *testing.T) {
	job := newJob("demo.echo")
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	got := make(chan time.Time, 1)
	run := startLeaseRunWith(t, func(c *rt.Config) {
		c.OnCancelRequested = func(id uuid.UUID, when time.Time) {
			if id == job.Job.ID {
				select {
				case got <- when:
				default:
				}
			}
		}
	}, job)
	run.renewer.requestCancel(job.Job.ID, at)

	select {
	case when := <-got:
		if !when.Equal(at) {
			t.Fatalf("hook time = %v, want %v", when, at)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OnCancelRequested was not called")
	}
	run.releaseAll()
}

func TestSelfFencesAllHandlersAfterLongOutageAndLogsOnce(t *testing.T) {
	lh := startLeaseRun(t, newJob("demo.echo"), newJob("demo.echo"))
	waitFor(t, "both jobs renewed", func() bool { return len(lh.renewer.lastCall()) == 2 })

	lh.renewer.setFailures(-1)

	for range 2 {
		if cause := lh.waitCause(t); cause != rt.ErrSelfFenced {
			t.Fatalf("cancel cause = %v, want ErrSelfFenced", cause)
		}
	}
	// Renewal keeps retrying after the fence, and the message is not repeated.
	calls := lh.renewer.callCount()
	waitFor(t, "renewal retries after fence", func() bool { return lh.renewer.callCount() >= calls+5 })
	if n := lh.logs.count("self-fencing"); n != 1 {
		t.Fatalf("self-fence message logged %d times, want 1; logs:\n%s", n, lh.logs.String())
	}
	if !strings.Contains(lh.logs.String(), "level=ERROR") {
		t.Fatalf("self-fence message is not an error log:\n%s", lh.logs.String())
	}
}

func TestSingleRenewalFailureDoesNotSelfFence(t *testing.T) {
	lh := startLeaseRun(t, newJob("demo.echo"))
	waitFor(t, "first renewal", func() bool { return lh.renewer.callCount() >= 1 })

	lh.renewer.setFailures(1)
	calls := lh.renewer.callCount()
	waitFor(t, "renewal recovers", func() bool { return lh.renewer.callCount() >= calls+5 })

	select {
	case cause := <-lh.causes:
		t.Fatalf("handler cancelled after one transient failure: %v", cause)
	default:
	}
	lh.releaseAll()
}

func TestNoRenewalWhenNoJobsRun(t *testing.T) {
	h := newHarness(t)
	h.cfg.HeartbeatInterval = leaseTestHeartbeat
	h.cfg.LeaseDuration = leaseTestLease
	r, err := rt.New(h.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := startRun(ctx, r)
	waitFor(t, "several heartbeats", func() bool {
		h.lifecycle.mu.Lock()
		defer h.lifecycle.mu.Unlock()
		return h.lifecycle.beats >= 3
	})
	cancel()
	if err := waitRun(t, done, 2*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if n := h.renewer.callCount(); n != 0 {
		t.Fatalf("Renew called %d times with no running job, want 0", n)
	}
}

func TestFinishedJobIsNoLongerRenewed(t *testing.T) {
	job := newJob("demo.echo")
	lh := startLeaseRun(t, job)
	waitFor(t, "first renewal", func() bool { return lh.renewer.callCount() >= 1 })

	lh.releaseAll()
	waitFor(t, "job finalized", func() bool { return len(lh.finalizer.list()) == 1 })
	calls := lh.renewer.callCount()
	lh.lifecycle.mu.Lock()
	beats := lh.lifecycle.beats
	lh.lifecycle.mu.Unlock()
	waitFor(t, "more heartbeats", func() bool {
		lh.lifecycle.mu.Lock()
		defer lh.lifecycle.mu.Unlock()
		return lh.lifecycle.beats >= beats+4
	})

	if got := lh.renewer.callCount(); got > calls+1 {
		t.Fatalf("Renew calls grew from %d to %d after the job finished", calls, got)
	}
}
