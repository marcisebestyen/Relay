// Package retry computes how long a failed job waits before its next attempt.
package retry

import (
	"math/rand/v2"
	"time"
)

// NextDelay returns a full-jitter delay: a random value in [0, cap), where
// cap = min(maxDelay, base * 2^(cycleAttempt-1)). cycleAttempt below 1 counts as 1.
// A base or maxDelay that is not positive gives no delay.
func NextDelay(cycleAttempt int, base, maxDelay time.Duration, rnd *rand.Rand) time.Duration {
	if base <= 0 || maxDelay <= 0 {
		return 0
	}
	ceiling := base
	// Stop doubling once the cap is hit, so a huge attempt number cannot overflow.
	for n := 1; n < cycleAttempt && ceiling < maxDelay; n++ {
		if ceiling > maxDelay/2 {
			ceiling = maxDelay
			break
		}
		ceiling *= 2
	}
	ceiling = min(ceiling, maxDelay)
	return time.Duration(rnd.Int64N(int64(ceiling)))
}
