package config

import (
	"strings"
	"testing"
	"time"
)

func TestLoadGlobal_GatePolicyAndParkStaleWarning(t *testing.T) {
	defaults := writeGlobalConfig(t, "log_level: info\n")
	if defaults.GatePolicy != GatePolicyPark || defaults.GatePolicy.SafeAuto() {
		t.Fatalf("gate_policy default = %q, want park", defaults.GatePolicy)
	}
	if defaults.ParkStaleWarning != 0 {
		t.Fatalf("park_stale_warning default = %v, want off", defaults.ParkStaleWarning)
	}
	if merged := Merge(defaults, &RepoConfig{}); merged.GatePolicy != GatePolicyPark || merged.ParkStaleWarning != 0 {
		t.Fatalf("merged defaults = %q/%v", merged.GatePolicy, merged.ParkStaleWarning)
	}

	set := writeGlobalConfig(t, "gate_policy: safe_auto\npark_stale_warning: 30m\n")
	if !set.GatePolicy.SafeAuto() || set.ParkStaleWarning != 30*time.Minute {
		t.Fatalf("parsed = %q/%v, want safe_auto/30m", set.GatePolicy, set.ParkStaleWarning)
	}
	if merged := Merge(set, &RepoConfig{}); !merged.GatePolicy.SafeAuto() || merged.ParkStaleWarning != 30*time.Minute {
		t.Fatalf("Merge dropped the global values: %q/%v", merged.GatePolicy, merged.ParkStaleWarning)
	}
	if off := writeGlobalConfig(t, "park_stale_warning: off\n"); off.ParkStaleWarning != 0 {
		t.Fatalf("park_stale_warning: off = %v, want 0", off.ParkStaleWarning)
	}
	for _, bad := range []string{"gate_policy: yolo\n", "park_stale_warning: soon\n"} {
		if err := loadGlobalConfigError(t, bad); err == nil {
			t.Fatalf("LoadGlobal accepted %q", bad)
		}
	}
}

// gate_policy is global-only: a repository config can never opt a run into
// automatic gate resolution.
func TestLoadRepo_RejectsGatePolicy(t *testing.T) {
	cfg, err := LoadRepoFromBytes([]byte("gate_policy: safe_auto\n"))
	if err == nil {
		if merged := Merge(writeGlobalConfig(t, "log_level: info\n"), cfg); merged.GatePolicy.SafeAuto() {
			t.Fatal("a repository config turned on gate_policy: safe_auto")
		}
	}
}

func TestTestInconclusivePolicyAndRetryOnFailure(t *testing.T) {
	merged := Merge(writeGlobalConfig(t, "log_level: info\n"), &RepoConfig{})
	if merged.Test.InconclusivePolicy != "" || merged.Test.InconclusiveWarns() || merged.Test.RetryOnFailure != 0 {
		t.Fatalf("defaults = %+v, want park and no retry", merged.Test)
	}
	global := writeGlobalConfig(t, "test:\n  inconclusive_policy: warn\n  retry_on_failure: 1\n")
	if merged := Merge(global, &RepoConfig{}); !merged.Test.InconclusiveWarns() || merged.Test.RetryOnFailure != 1 {
		t.Fatalf("global test block = %+v, want warn and retry 1", merged.Test)
	}
	for _, bad := range []string{"test:\n  inconclusive_policy: ignore\n", "test:\n  retry_on_failure: 3\n", "test:\n  retry_on_failure: -1\n"} {
		if _, err := LoadRepoFromBytes([]byte(bad)); err == nil {
			t.Fatalf("LoadRepoFromBytes accepted %q", bad)
		} else if !strings.Contains(err.Error(), "test.") {
			t.Fatalf("error for %q does not name the key: %v", bad, err)
		}
	}
}

// Both keys relax the Test gate, so a pushed branch can never set them: only
// the trusted default-branch copy counts.
func TestEffectiveRepoConfig_TestGateRelaxationsTrustedOnly(t *testing.T) {
	warn, retry := TestInconclusiveWarn, 1
	relaxed := &RepoConfig{Test: TestRaw{InconclusivePolicy: &warn, RetryOnFailure: &retry}}
	plain := &RepoConfig{}
	for _, tc := range []struct {
		name            string
		pushed, trusted *RepoConfig
		allow           bool
		want            bool
	}{
		{"pushed-only is ignored", relaxed, plain, false, false},
		{"pushed-only with no trusted copy is ignored", relaxed, nil, false, false},
		{"the commands opt-in does not let a pushed value through", relaxed, plain, true, false},
		{"a trusted value survives", plain, relaxed, false, true},
		{"a trusted value survives the commands opt-in", plain, relaxed, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := EffectiveRepoConfig(tc.pushed, tc.trusted, tc.allow)
			gotWarn := got.Test.InconclusivePolicy != nil && *got.Test.InconclusivePolicy == TestInconclusiveWarn
			gotRetry := got.Test.RetryOnFailure != nil && *got.Test.RetryOnFailure == 1
			if gotWarn != tc.want || gotRetry != tc.want {
				t.Fatalf("effective test = %+v, want relaxed=%t", got.Test, tc.want)
			}
		})
	}
}
