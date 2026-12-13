package runtime

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/marcisebestyen/relay/relay-backend/internal/jobs/claim"
	"github.com/marcisebestyen/relay/relay-backend/internal/jobs/finalize"
)

// ErrSelfFenced is the cancel cause of handlers stopped because lease renewal
// kept failing. Their leases may have expired and another worker may run the
// jobs again, so this worker stops first.
var ErrSelfFenced = errors.New("lease renewal failing: worker fenced itself")

// LeaseRenewer extends the leases of jobs a worker runs. It returns the jobs
// still owned, each with its cancel_requested_at (nil when unset).
type LeaseRenewer interface {
	Renew(ctx context.Context, workerID uuid.UUID, leases []claim.Lease) (map[uuid.UUID]*time.Time, error)
}

const selfFenceMessage = "lease renewal failing, self-fencing: cancelling all handlers"

// leaseAttempt is one running attempt the runtime renews a lease for.
type leaseAttempt struct {
	token  uuid.UUID
	cancel context.CancelCauseFunc
}

// leaseSet tracks the running attempts and when renewal last worked.
// The zero value is ready to use.
type leaseSet struct {
	mu     sync.Mutex
	active map[uuid.UUID]leaseAttempt
	lastOK time.Time
	fenced bool
}

// add starts tracking an attempt. Idle time does not count as a renewal
// outage, so the clock starts when the set goes from empty to non-empty.
func (s *leaseSet) add(jobID uuid.UUID, a leaseAttempt, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.active) == 0 {
		s.lastOK = now
		s.fenced = false
	}
	if s.active == nil {
		s.active = make(map[uuid.UUID]leaseAttempt)
	}
	s.active[jobID] = a
}

func (s *leaseSet) remove(jobID uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, jobID)
}

// snapshot returns the leases to renew, or nil when nothing runs.
func (s *leaseSet) snapshot() []claim.Lease {
	s.mu.Lock()
	defer s.mu.Unlock()
	leases := make([]claim.Lease, 0, len(s.active))
	for id, a := range s.active {
		leases = append(leases, claim.Lease{JobID: id, ClaimToken: a.token})
	}
	return leases
}

// renewLeases runs once per heartbeat tick. It never waits on handlers, so a
// stuck handler cannot hold back the renewal of the others.
func (r *Runtime) renewLeases(ctx context.Context) {
	leases := r.leases.snapshot()
	if len(leases) == 0 {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, r.cfg.HeartbeatInterval)
	owned, err := r.cfg.Renewer.Renew(rctx, r.cfg.WorkerID, leases)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			r.renewFailed(err)
		}
		return
	}
	r.renewSucceeded(leases, owned)
}

func (r *Runtime) renewSucceeded(leases []claim.Lease, owned map[uuid.UUID]*time.Time) {
	r.leases.mu.Lock()
	r.leases.lastOK = r.cfg.Now()
	r.leases.fenced = false
	lost := make(map[uuid.UUID]leaseAttempt)
	for _, l := range leases {
		if _, ok := owned[l.JobID]; !ok {
			if a, still := r.leases.active[l.JobID]; still {
				lost[l.JobID] = a
				delete(r.leases.active, l.JobID)
			}
		}
	}
	r.leases.mu.Unlock()

	for id, a := range lost {
		r.cfg.Logger.Warn("job ownership lost, cancelling handler", "job_id", id.String(), "worker_id", r.cfg.WorkerID.String())
		a.cancel(finalize.ErrOwnershipLost)
	}
	if r.cfg.OnCancelRequested == nil {
		return
	}
	for id, at := range owned {
		if at != nil {
			r.cfg.OnCancelRequested(id, *at)
		}
	}
}

// renewFailed logs the failure and, once the lease is about to run out,
// cancels every handler. Cancelling again on later ticks is harmless and
// also covers attempts that started during the outage.
func (r *Runtime) renewFailed(err error) {
	r.cfg.Logger.Warn("lease renewal failed, will retry on next tick", "error", err)

	r.leases.mu.Lock()
	since := r.cfg.Now().Sub(r.leases.lastOK)
	if since < r.cfg.LeaseDuration-r.cfg.HeartbeatInterval {
		r.leases.mu.Unlock()
		return
	}
	first := !r.leases.fenced
	r.leases.fenced = true
	cancels := make([]context.CancelCauseFunc, 0, len(r.leases.active))
	for _, a := range r.leases.active {
		cancels = append(cancels, a.cancel)
	}
	r.leases.mu.Unlock()

	if first {
		r.cfg.Logger.Error(selfFenceMessage,
			"since_last_renewal", since.String(),
			"lease", r.cfg.LeaseDuration.String(),
			"worker_id", r.cfg.WorkerID.String(),
			"running", len(cancels))
	}
	for _, cancel := range cancels {
		cancel(ErrSelfFenced)
	}
}
