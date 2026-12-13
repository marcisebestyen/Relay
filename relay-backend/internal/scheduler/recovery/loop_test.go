package recovery

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)) }

func runAsync(ctx context.Context, l Loop, ticks <-chan time.Time) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		l.run(ctx, ticks)
		close(done)
	}()
	return done
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not return after context was cancelled")
	}
}

func TestLoop_RecoversOncePerTick(t *testing.T) {
	ticks := make(chan time.Time)
	calls := make(chan struct{}, 10)
	l := Loop{Logger: discardLogger(), Recover: func(context.Context) (int, error) {
		calls <- struct{}{}
		return 0, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, l, ticks)

	for range 3 {
		ticks <- time.Time{}
		<-calls
	}
	cancel()
	waitDone(t, done)
}

func TestLoop_FailedRecoveryIsLoggedAndNextTickRuns(t *testing.T) {
	var buf bytes.Buffer
	ticks := make(chan time.Time)
	calls := make(chan struct{}, 10)
	n := 0
	l := Loop{
		Logger: slog.New(slog.NewTextHandler(&buf, nil)),
		Recover: func(context.Context) (int, error) {
			n++
			calls <- struct{}{}
			if n == 1 {
				return 0, errors.New("db down")
			}
			return 0, nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, l, ticks)

	ticks <- time.Time{}
	<-calls
	ticks <- time.Time{}
	<-calls
	cancel()
	waitDone(t, done)
	if !strings.Contains(buf.String(), "db down") {
		t.Fatalf("log = %q, want it to hold the error", buf.String())
	}
}

func TestLoop_ErrorAfterCancelIsNotLogged(t *testing.T) {
	var buf bytes.Buffer
	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	l := Loop{
		Logger: slog.New(slog.NewTextHandler(&buf, nil)),
		Recover: func(ctx context.Context) (int, error) {
			cancel()
			return 0, ctx.Err()
		},
	}
	done := runAsync(ctx, l, ticks)
	ticks <- time.Time{}
	waitDone(t, done)
	if buf.Len() != 0 {
		t.Fatalf("log = %q, want empty", buf.String())
	}
}

func TestLoopRun_InvalidSetup_ReturnsError(t *testing.T) {
	ok := func(context.Context) (int, error) { return 0, nil }
	if err := (Loop{Interval: 0, Recover: ok}).Run(t.Context()); err == nil {
		t.Error("Run with zero interval returned nil, want error")
	}
	if err := (Loop{Interval: time.Second}).Run(t.Context()); err == nil {
		t.Error("Run without Recover returned nil, want error")
	}
}

func TestLoopRun_StopsWhenContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l := Loop{Interval: time.Hour, Logger: discardLogger(), Recover: func(context.Context) (int, error) { return 0, nil }}
	if err := l.Run(ctx); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
}

func TestNew_InvalidArguments_ReturnError(t *testing.T) {
	if _, err := New(nil, time.Second, time.Minute); err == nil {
		t.Error("New(nil pool) returned nil error")
	}
	cases := map[string][2]time.Duration{
		"zero base":      {0, time.Minute},
		"zero max":       {time.Second, 0},
		"max below base": {time.Minute, time.Second},
	}
	for name, d := range cases {
		if _, err := New(&pgxpool.Pool{}, d[0], d[1]); err == nil {
			t.Errorf("New(%s) returned nil error", name)
		}
	}
}
