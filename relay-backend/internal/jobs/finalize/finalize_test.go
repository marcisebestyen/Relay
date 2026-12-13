package finalize

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/marcisebestyen/relay/relay-backend/internal/jobs/claim"
)

func TestTruncateText_ShorterThanLimit_ReturnsUnchanged(t *testing.T) {
	if got := truncateText("short", 10); got != "short" {
		t.Fatalf("truncateText = %q, want unchanged", got)
	}
}

func TestTruncateText_LongerThanLimit_CutsToLimit(t *testing.T) {
	got := truncateText(strings.Repeat("a", 100), 10)
	if len(got) != 10 {
		t.Fatalf("len = %d, want 10", len(got))
	}
}

func TestTruncateText_MultiByteAtCut_KeepsValidUTF8(t *testing.T) {
	// "é" is 2 bytes. A limit of 5 would split the 3rd rune, so the cut must back off.
	got := truncateText(strings.Repeat("é", 10), 5)
	if !utf8.ValidString(got) {
		t.Fatalf("truncateText produced invalid UTF-8: %q", got)
	}
	if len(got) > 5 {
		t.Fatalf("len = %d, want <= 5", len(got))
	}
}

func TestParseErrorKind_KnownKinds_Accepted(t *testing.T) {
	for _, k := range []ErrorKind{KindHandlerError, KindNonRetryable, KindPanic, KindMissingHandler, KindTimeout, KindLost} {
		if !k.valid() {
			t.Errorf("kind %q rejected, want accepted", k)
		}
	}
}

func TestParseErrorKind_UnknownKind_Rejected(t *testing.T) {
	if ErrorKind("bogus").valid() {
		t.Fatal("unknown kind accepted")
	}
}

func TestFail_NilError_ReturnsErrorWithoutTouchingDB(t *testing.T) {
	f := &Finalizer{}
	if err := f.Fail(t.Context(), claim.ClaimedJob{}, nil, KindHandlerError); err == nil {
		t.Fatal("Fail(nil err) returned nil, want error")
	}
}

func TestFail_UnknownKind_ReturnsErrorWithoutTouchingDB(t *testing.T) {
	f := &Finalizer{}
	err := f.Fail(t.Context(), claim.ClaimedJob{}, errors.New("boom"), ErrorKind("bogus"))
	if err == nil {
		t.Fatal("Fail(unknown kind) returned nil, want error")
	}
}

func TestBoundResult_UnderLimit_KeepsResult(t *testing.T) {
	in := json.RawMessage(`{"ok":true}`)
	got, note := boundResult(in, 100)
	if string(got) != `{"ok":true}` || note != "" {
		t.Fatalf("boundResult = (%s, %q), want result kept with no note", got, note)
	}
}

func TestBoundResult_OverLimit_DropsResultWithNote(t *testing.T) {
	in := json.RawMessage(`{"big":"` + strings.Repeat("x", 50) + `"}`)
	got, note := boundResult(in, 10)
	if got != nil {
		t.Fatalf("result = %s, want nil (dropped)", got)
	}
	if !strings.Contains(note, "result dropped") {
		t.Fatalf("note = %q, want it to say result dropped", note)
	}
}

func TestBoundResult_EmptyResult_ReturnsNil(t *testing.T) {
	got, note := boundResult(nil, 10)
	if got != nil || note != "" {
		t.Fatalf("boundResult(nil) = (%v, %q), want (nil, \"\")", got, note)
	}
}

func TestDecideAfterFailure_KindAndBudget(t *testing.T) {
	cases := []struct {
		name     string
		kind     ErrorKind
		cycle    int
		max      int
		expected decision
	}{
		{"handler error with budget left", KindHandlerError, 1, 3, decisionRetry},
		{"handler error on last attempt", KindHandlerError, 3, 3, decisionFail},
		{"handler error over budget", KindHandlerError, 4, 3, decisionFail},
		{"panic with budget left", KindPanic, 2, 3, decisionRetry},
		{"panic on last attempt", KindPanic, 3, 3, decisionFail},
		{"timeout with budget left", KindTimeout, 1, 3, decisionRetry},
		{"timeout on last attempt", KindTimeout, 3, 3, decisionFail},
		{"single attempt allowed", KindHandlerError, 1, 1, decisionFail},
		{"non retryable with budget left", KindNonRetryable, 1, 3, decisionFail},
		{"missing handler with budget left", KindMissingHandler, 1, 3, decisionFail},
		{"lost with budget left", KindLost, 1, 3, decisionRetry},
		{"lost on last attempt", KindLost, 3, 3, decisionFail},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := decideAfterFailure(tc.cycle, tc.max, tc.kind); got != tc.expected {
				t.Fatalf("decideAfterFailure(%d, %d, %s) = %v, want %v", tc.cycle, tc.max, tc.kind, got, tc.expected)
			}
		})
	}
}

func TestShouldRetry_MatchesDecision(t *testing.T) {
	if !ShouldRetry(1, 3, KindLost) {
		t.Error("ShouldRetry(1, 3, lost) = false, want true")
	}
	if ShouldRetry(3, 3, KindLost) {
		t.Error("ShouldRetry(3, 3, lost) = true, want false")
	}
	if ShouldRetry(1, 3, KindNonRetryable) {
		t.Error("ShouldRetry(1, 3, non_retryable) = true, want false")
	}
}

func TestNew_InvalidRetryDelays_ReturnsError(t *testing.T) {
	cases := map[string][2]time.Duration{
		"zero base":      {0, time.Minute},
		"zero max":       {time.Second, 0},
		"max below base": {time.Minute, time.Second},
	}
	for name, d := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := New(&pgxpool.Pool{}, 1, d[0], d[1]); err == nil {
				t.Fatal("New returned nil error, want error")
			}
		})
	}
}
