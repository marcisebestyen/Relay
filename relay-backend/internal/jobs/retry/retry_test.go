package retry_test

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/marcisebestyen/relay/relay-backend/internal/jobs/retry"
)

const (
	base     = time.Second
	maxDelay = 5 * time.Minute
)

func newRand() *rand.Rand { return rand.New(rand.NewPCG(1, 2)) }

func TestNextDelay_FirstAttempt_StaysWithinBase(t *testing.T) {
	rnd := newRand()
	for range 1000 {
		if d := retry.NextDelay(1, base, maxDelay, rnd); d < 0 || d > base {
			t.Fatalf("NextDelay(1) = %s, want within [0, %s]", d, base)
		}
	}
}

func TestNextDelay_GrowsExponentiallyUntilCap(t *testing.T) {
	for n, ceiling := range map[int]time.Duration{
		1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 4: 8 * time.Second,
	} {
		rnd := newRand()
		for range 1000 {
			if d := retry.NextDelay(n, base, maxDelay, rnd); d < 0 || d > ceiling {
				t.Fatalf("NextDelay(%d) = %s, want within [0, %s]", n, d, ceiling)
			}
		}
	}
}

func TestNextDelay_MeanGrowsWithAttempt(t *testing.T) {
	mean := func(n int) time.Duration {
		rnd := newRand()
		var sum time.Duration
		const samples = 5000
		for range samples {
			sum += retry.NextDelay(n, base, maxDelay, rnd)
		}
		return sum / samples
	}
	if m1, m4 := mean(1), mean(4); m4 <= m1*4 {
		t.Fatalf("mean(4) = %s, mean(1) = %s, want mean(4) > 4*mean(1)", m4, m1)
	}
}

func TestNextDelay_NeverExceedsMax(t *testing.T) {
	rnd := newRand()
	for _, n := range []int{5, 10, 20, 62, 63, 64, 65, 1000, math.MaxInt} {
		for range 200 {
			if d := retry.NextDelay(n, base, maxDelay, rnd); d < 0 || d > maxDelay {
				t.Fatalf("NextDelay(%d) = %s, want within [0, %s]", n, d, maxDelay)
			}
		}
	}
}

func TestNextDelay_HugeBase_DoesNotOverflow(t *testing.T) {
	rnd := newRand()
	huge := time.Duration(math.MaxInt64 / 2)
	for range 200 {
		if d := retry.NextDelay(3, huge, huge, rnd); d < 0 || d > huge {
			t.Fatalf("NextDelay = %s, want within [0, %s]", d, huge)
		}
	}
}

func TestNextDelay_AttemptBelowOne_TreatedAsFirst(t *testing.T) {
	rnd := newRand()
	for _, n := range []int{0, -3} {
		if d := retry.NextDelay(n, base, maxDelay, rnd); d < 0 || d > base {
			t.Fatalf("NextDelay(%d) = %s, want within [0, %s]", n, d, base)
		}
	}
}

func TestNextDelay_SameSeed_SameDelay(t *testing.T) {
	a := retry.NextDelay(4, base, maxDelay, newRand())
	b := retry.NextDelay(4, base, maxDelay, newRand())
	if a != b {
		t.Fatalf("same seed gave %s and %s", a, b)
	}
}

func TestNextDelay_NonPositiveBounds_ReturnZero(t *testing.T) {
	rnd := newRand()
	if d := retry.NextDelay(2, 0, maxDelay, rnd); d != 0 {
		t.Fatalf("zero base: NextDelay = %s, want 0", d)
	}
	if d := retry.NextDelay(2, base, 0, rnd); d != 0 {
		t.Fatalf("zero maxDelay: NextDelay = %s, want 0", d)
	}
}
