package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReconnectDefaults_AreTodaysLadder(t *testing.T) {
	d, n, problems := Default().Reconnect.Resolve()
	if d != 5*time.Minute || n != 0 || len(problems) != 0 {
		t.Fatalf("Default().Reconnect.Resolve() = %v, %d, %v; want 5m0s, 0, none", d, n, problems)
	}
	if DefaultReconnectMaxDelay != 5*time.Minute {
		t.Fatalf("DefaultReconnectMaxDelay = %v, want the pre-config plateau 5m", DefaultReconnectMaxDelay)
	}
}

func TestReconnectResolve_ClampsAndFallsBack(t *testing.T) {
	tests := []struct {
		name         string
		in           ReconnectConfig
		wantDelay    time.Duration
		wantAttempts int
		wantProblems int
	}{
		{"valid minutes", ReconnectConfig{MaxDelay: "10m", MaxAttempts: 20}, 10 * time.Minute, 20, 0},
		{"valid seconds", ReconnectConfig{MaxDelay: "90s"}, 90 * time.Second, 0, 0},
		{"the floor itself", ReconnectConfig{MaxDelay: "30s"}, 30 * time.Second, 0, 0},
		{"the ceiling itself", ReconnectConfig{MaxDelay: "1h"}, time.Hour, 0, 0},
		{"empty is the default, silently", ReconnectConfig{MaxDelay: ""}, DefaultReconnectMaxDelay, 0, 0},
		{"blank is the default, silently", ReconnectConfig{MaxDelay: "  "}, DefaultReconnectMaxDelay, 0, 0},
		{"below the floor clamps up", ReconnectConfig{MaxDelay: "5s"}, MinReconnectMaxDelay, 0, 1},
		{"above the ceiling clamps down", ReconnectConfig{MaxDelay: "3h"}, MaxReconnectMaxDelay, 0, 1},
		{"garbage falls back", ReconnectConfig{MaxDelay: "soon"}, DefaultReconnectMaxDelay, 0, 1},
		{"a bare number has no unit", ReconnectConfig{MaxDelay: "300"}, DefaultReconnectMaxDelay, 0, 1},
		{"zero falls back", ReconnectConfig{MaxDelay: "0s"}, DefaultReconnectMaxDelay, 0, 1},
		{"negative falls back", ReconnectConfig{MaxDelay: "-5m"}, DefaultReconnectMaxDelay, 0, 1},
		{"negative attempts read as never", ReconnectConfig{MaxDelay: "5m", MaxAttempts: -3}, DefaultReconnectMaxDelay, 0, 1},
		{"a large count is kept", ReconnectConfig{MaxDelay: "5m", MaxAttempts: 100000}, DefaultReconnectMaxDelay, 100000, 0},
		{"two problems, two lines", ReconnectConfig{MaxDelay: "x", MaxAttempts: -1}, DefaultReconnectMaxDelay, 0, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, n, problems := tt.in.Resolve()
			if d != tt.wantDelay || n != tt.wantAttempts || len(problems) != tt.wantProblems {
				t.Errorf("Resolve(%+v) = %v, %d, %q; want %v, %d, %d problem(s)",
					tt.in, d, n, problems, tt.wantDelay, tt.wantAttempts, tt.wantProblems)
			}
		})
	}
}

// A config.toml written before [reconnect] existed must keep today's ladder:
// Load starts from Default() and the decoder only overwrites keys it finds.
func TestLoad_ConfigWithoutReconnectTableKeepsDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[ui]\ntheme = \"default\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Reconnect != Default().Reconnect {
		t.Fatalf("Reconnect = %+v, want the defaults %+v", c.Reconnect, Default().Reconnect)
	}
}

func TestLoad_ReconnectTableParses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	body := "[reconnect]\nmax_delay = \"90s\"\nmax_attempts = 7\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	d, n, problems := c.Reconnect.Resolve()
	if d != 90*time.Second || n != 7 || len(problems) != 0 {
		t.Fatalf("Resolve() = %v, %d, %v; want 1m30s, 7, none", d, n, problems)
	}
}

func TestSaveLoad_ReconnectRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	in := Default()
	in.Reconnect = ReconnectConfig{MaxDelay: "15m", MaxAttempts: 12}
	if err := Save(path, in); err != nil {
		t.Fatal(err)
	}
	out, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if out.Reconnect != in.Reconnect {
		t.Fatalf("round trip = %+v, want %+v", out.Reconnect, in.Reconnect)
	}
}
