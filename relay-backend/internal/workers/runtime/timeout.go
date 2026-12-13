package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/marcisebestyen/relay/relay-backend/internal/jobs/claim"
	"github.com/marcisebestyen/relay/relay-backend/pkg/relay"
)

// errTimeout marks an attempt whose handler ran past its deadline.
var errTimeout = errors.New("execution timed out")

// Watchdog states for one attempt.
const (
	wdRunning int32 = iota // handler still within deadline + grace
	wdStuck                // grace ran out, handler still running
	wdDone                 // handler returned
)

// timeoutFor returns the limit for cj: its own timeout_seconds, else the
// worker default. Zero means no limit.
func (r *Runtime) timeoutFor(cj claim.ClaimedJob) time.Duration {
	if cj.Job.TimeoutSeconds > 0 {
		return time.Duration(cj.Job.TimeoutSeconds) * time.Second
	}
	return r.cfg.DefaultTimeout
}

// runHandler calls h under the attempt's timeout.
//
// Timeouts are cooperative. Relay cannot kill a goroutine, so it only cancels
// the handler context and a handler that ignores it keeps its slot busy. Such
// a handler is logged once and counted in StuckSlots once the grace period
// after the deadline has passed.
//
// When the deadline was hit, the result is errTimeout, even if the handler
// returned nil or another error after it.
func (r *Runtime) runHandler(ctx context.Context, h relay.Handler, cj claim.ClaimedJob) (json.RawMessage, error) {
	limit := r.timeoutFor(cj)
	if limit <= 0 {
		return invoke(ctx, h, cj.Job.Payload)
	}
	tctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	var state atomic.Int32
	timer := time.AfterFunc(limit+r.cfg.CancelGracePeriod, func() {
		if state.CompareAndSwap(wdRunning, wdStuck) {
			r.stuck.Add(1)
			r.cfg.Logger.Error(stuckMessage,
				"job_id", cj.Job.ID.String(),
				"attempt_id", cj.AttemptID.String(),
				"handler", cj.Job.Handler,
				"timeout", limit.String(),
				"grace", r.cfg.CancelGracePeriod.String())
		}
	})
	result, err := invoke(tctx, h, cj.Job.Payload)
	timer.Stop()
	if !state.CompareAndSwap(wdRunning, wdDone) {
		r.stuck.Add(-1)
	}

	if errors.Is(tctx.Err(), context.DeadlineExceeded) {
		if err != nil {
			return nil, fmt.Errorf("%w after %s: handler returned: %w", errTimeout, limit, err)
		}
		return nil, fmt.Errorf("%w after %s", errTimeout, limit)
	}
	return result, err
}

// StuckSlots is the number of execution slots held by handlers that kept
// running past their deadline and the cancel grace period.
func (r *Runtime) StuckSlots() int64 {
	return r.stuck.Load()
}

const stuckMessage = "handler did not stop"
