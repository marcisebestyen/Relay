package config_test

import (
	"testing"
	"time"

	"github.com/marcisebestyen/relay/relay-backend/internal/config"
)

func TestRecoveryIntervalDefaultsTo15s(t *testing.T) {
	cfg, err := config.Load(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Recovery.Interval != 15*time.Second {
		t.Fatalf("Recovery.Interval = %s, want 15s", cfg.Recovery.Interval)
	}
}

func TestRecoveryIntervalReadsOverride(t *testing.T) {
	cfg, err := config.Load(func(key string) (string, bool) {
		if key == "RELAY_RECOVERY_INTERVAL" {
			return "5s", true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Recovery.Interval != 5*time.Second {
		t.Fatalf("Recovery.Interval = %s, want 5s", cfg.Recovery.Interval)
	}
}

func TestValidateRejectsNonPositiveRecoveryInterval(t *testing.T) {
	cfg, err := config.Load(func(key string) (string, bool) {
		switch key {
		case "RELAY_DATABASE_URL":
			return "postgres://x", true
		case "RELAY_RECOVERY_INTERVAL":
			return "0s", true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.Validate(config.RoleWorker); err == nil {
		t.Fatal("Validate: want error for RELAY_RECOVERY_INTERVAL=0s")
	}
}
