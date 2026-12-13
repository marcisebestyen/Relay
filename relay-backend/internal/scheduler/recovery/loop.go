package recovery

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// Loop recovers expired leases on every Interval tick until its context ends.
// A failed run is logged and retried on the next tick.
type Loop struct {
	Interval time.Duration
	// Logger receives failed runs. Nil means slog.Default.
	Logger *slog.Logger
	// Recover runs one recovery pass and returns how many jobs it recovered.
	Recover func(ctx context.Context) (int, error)
}

// Run blocks until ctx ends. It returns an error only when Interval is not
// positive or Recover is nil.
func (l Loop) Run(ctx context.Context) error {
	if l.Interval <= 0 {
		return errors.New("recovery interval must be > 0")
	}
	if l.Recover == nil {
		return errors.New("recovery loop needs a Recover function")
	}
	ticker := time.NewTicker(l.Interval)
	defer ticker.Stop()
	l.run(ctx, ticker.C)
	return nil
}

func (l Loop) run(ctx context.Context, ticks <-chan time.Time) {
	logger := l.Logger
	if logger == nil {
		logger = slog.Default()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		if _, err := l.Recover(ctx); err != nil && ctx.Err() == nil {
			logger.Warn("lease recovery failed, will retry on next tick", "error", err)
		}
	}
}
