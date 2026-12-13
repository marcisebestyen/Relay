package runtime_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcisebestyen/relay/relay-backend/internal/jobs/finalize"
	rt "github.com/marcisebestyen/relay/relay-backend/internal/workers/runtime"
	"github.com/marcisebestyen/relay/relay-backend/pkg/relay"
)

const stuckLog = "handler did not stop"

// syncBuffer is a log sink that is safe to write from many goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) count(s string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Count(b.buf.String(), s)
}

// runOne starts a runtime with h, waits for n finalize calls, then stops it.
func runOne(t *testing.T, h *harness, n int) {
	t.Helper()
	r, err := rt.New(h.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := startRun(ctx, r)
	waitFor(t, "outcome", func() bool { return len(h.finalizer.list()) == n })
	cancel()
	if err := waitRun(t, done, 2*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func registerHandler(t *testing.T, h *harness, id string, fn relay.HandlerFunc) {
	t.Helper()
	if err := h.registry.Register(id, fn); err != nil {
		t.Fatalf("register %s: %v", id, err)
	}
}

func TestNewRejectsInvalidTimeoutConfig(t *testing.T) {
	cases := map[string]func(h *harness){
		"zero cancel grace":     func(h *harness) { h.cfg.CancelGracePeriod = 0 },
		"negative default":      func(h *harness) { h.cfg.DefaultTimeout = -time.Second },
		"negative cancel grace": func(h *harness) { h.cfg.CancelGracePeriod = -time.Second },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			mutate(h)
			if _, err := rt.New(h.cfg); err == nil {
				t.Fatal("want error, got nil")
			}
		})
	}
}

func TestCooperativeHandlerPastDefaultTimeoutIsTimedOut(t *testing.T) {
	job := newJob("demo.slow")
	h := newHarness(t, job)
	h.cfg.DefaultTimeout = 20 * time.Millisecond
	registerHandler(t, h, "demo.slow", func(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})

	runOne(t, h, 1)

	o := h.finalizer.list()[0]
	if o.kind != finalize.KindTimeout || o.jobID != job.Job.ID {
		t.Fatalf("outcome = %+v, want timeout for %s", o, job.Job.ID)
	}
}

func TestHandlerReturningNilAfterDeadlineIsStillTimedOut(t *testing.T) {
	h := newHarness(t, newJob("demo.late"))
	h.cfg.DefaultTimeout = 20 * time.Millisecond
	registerHandler(t, h, "demo.late", func(ctx context.Context, p json.RawMessage) (json.RawMessage, error) {
		<-ctx.Done()
		return p, nil
	})

	runOne(t, h, 1)

	if o := h.finalizer.list()[0]; o.kind != finalize.KindTimeout {
		t.Fatalf("outcome = %+v, want timeout", o)
	}
}

func TestHandlerReturningOtherErrorAfterDeadlineIsStillTimedOut(t *testing.T) {
	h := newHarness(t, newJob("demo.late"))
	h.cfg.DefaultTimeout = 20 * time.Millisecond
	registerHandler(t, h, "demo.late", func(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
		<-ctx.Done()
		return nil, errBoom
	})

	runOne(t, h, 1)

	if o := h.finalizer.list()[0]; o.kind != finalize.KindTimeout {
		t.Fatalf("outcome = %+v, want timeout", o)
	}
}

func TestNoTimeoutMeansNoDeadline(t *testing.T) {
	h := newHarness(t, newJob("demo.watch"))
	got := make(chan bool, 1)
	registerHandler(t, h, "demo.watch", func(ctx context.Context, p json.RawMessage) (json.RawMessage, error) {
		_, has := ctx.Deadline()
		got <- has
		return p, nil
	})

	runOne(t, h, 1)

	if has := <-got; has {
		t.Fatal("handler context has a deadline, want none")
	}
	if o := h.finalizer.list()[0]; o.kind != "" {
		t.Fatalf("outcome = %+v, want completion", o)
	}
}

func TestJobTimeoutOverridesDefault(t *testing.T) {
	job := newJob("demo.watch")
	job.Job.TimeoutSeconds = 1
	h := newHarness(t, job)
	h.cfg.DefaultTimeout = time.Hour
	left := make(chan time.Duration, 1)
	registerHandler(t, h, "demo.watch", func(ctx context.Context, p json.RawMessage) (json.RawMessage, error) {
		d, _ := ctx.Deadline()
		left <- time.Until(d)
		return p, nil
	})

	runOne(t, h, 1)

	if d := <-left; d <= 0 || d > time.Second {
		t.Fatalf("time to deadline = %s, want within (0, 1s]", d)
	}
}

func TestJobWithoutTimeoutUsesDefault(t *testing.T) {
	h := newHarness(t, newJob("demo.watch"))
	h.cfg.DefaultTimeout = time.Hour
	left := make(chan time.Duration, 1)
	registerHandler(t, h, "demo.watch", func(ctx context.Context, p json.RawMessage) (json.RawMessage, error) {
		d, ok := ctx.Deadline()
		if !ok {
			left <- 0
			return p, nil
		}
		left <- time.Until(d)
		return p, nil
	})

	runOne(t, h, 1)

	if d := <-left; d <= 59*time.Minute || d > time.Hour {
		t.Fatalf("time to deadline = %s, want about 1h", d)
	}
}

func TestNonCooperativeHandlerLogsOnceAndCountsStuckSlot(t *testing.T) {
	h := newHarness(t, newJob("demo.stuck"))
	logs := &syncBuffer{}
	h.cfg.Logger = slog.New(slog.NewTextHandler(logs, nil))
	h.cfg.DefaultTimeout = 10 * time.Millisecond
	h.cfg.CancelGracePeriod = 10 * time.Millisecond
	release := make(chan struct{})
	registerHandler(t, h, "demo.stuck", func(context.Context, json.RawMessage) (json.RawMessage, error) {
		<-release
		return nil, nil
	})
	r, err := rt.New(h.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(ctx, r)

	waitFor(t, "stuck log", func() bool { return logs.count(stuckLog) == 1 })
	if got := r.StuckSlots(); got != 1 {
		t.Fatalf("StuckSlots = %d, want 1", got)
	}
	time.Sleep(60 * time.Millisecond)
	if n := logs.count(stuckLog); n != 1 {
		t.Fatalf("stuck log count = %d, want 1", n)
	}

	close(release)
	waitFor(t, "outcome", func() bool { return len(h.finalizer.list()) == 1 })
	if o := h.finalizer.list()[0]; o.kind != finalize.KindTimeout {
		t.Fatalf("outcome = %+v, want timeout", o)
	}
	waitFor(t, "stuck slot cleared", func() bool { return r.StuckSlots() == 0 })
	cancel()
	if err := waitRun(t, done, 2*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestHandlerThatStopsInGraceIsNotStuck(t *testing.T) {
	h := newHarness(t, newJob("demo.slow"))
	logs := &syncBuffer{}
	h.cfg.Logger = slog.New(slog.NewTextHandler(logs, nil))
	h.cfg.DefaultTimeout = 10 * time.Millisecond
	h.cfg.CancelGracePeriod = time.Hour
	registerHandler(t, h, "demo.slow", func(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})

	runOne(t, h, 1)

	if n := logs.count(stuckLog); n != 0 {
		t.Fatalf("stuck log count = %d, want 0", n)
	}
}
