package agent

import (
	"testing"
)

func TestClaudeAgent_PurposeEnvGuardrails(t *testing.T) {
	t.Run("review-fix disables background tasks and caps bash timeouts", func(t *testing.T) {
		t.Setenv(ClaudeDisableBackgroundTasksEnvVar, "")
		t.Setenv(ClaudeBashDefaultTimeoutEnvVar, "")
		t.Setenv(ClaudeBashMaxTimeoutEnvVar, "")

		ca := &claudeAgent{bin: "/usr/bin/claude"}
		resolved := resolveAgentEnv(ca.claudeEnv(RunOpts{CWD: "/work/dir", Purpose: "review-fix"}))

		if got := resolved[ClaudeDisableBackgroundTasksEnvVar]; got != "1" {
			t.Errorf("%s = %q, want 1", ClaudeDisableBackgroundTasksEnvVar, got)
		}
		if got := resolved[ClaudeBashDefaultTimeoutEnvVar]; got != "120000" {
			t.Errorf("%s = %q, want 120000", ClaudeBashDefaultTimeoutEnvVar, got)
		}
		if got := resolved[ClaudeBashMaxTimeoutEnvVar]; got != "180000" {
			t.Errorf("%s = %q, want 180000", ClaudeBashMaxTimeoutEnvVar, got)
		}
	})

	t.Run("review-fix caps looser user timeouts and preserves tighter overrides", func(t *testing.T) {
		ca := &claudeAgent{bin: "/usr/bin/claude"}

		// Looser overrides are capped to 120000 / 180000.
		looser := resolveAgentEnv(ca.claudeEnv(RunOpts{
			CWD:     "/work/dir",
			Purpose: "review-fix",
			Env: []string{
				ClaudeDisableBackgroundTasksEnvVar + "=0",
				ClaudeBashDefaultTimeoutEnvVar + "=600000",
				ClaudeBashMaxTimeoutEnvVar + "=900000",
			},
		}))
		if got := looser[ClaudeDisableBackgroundTasksEnvVar]; got != "1" {
			t.Errorf("looser %s = %q, want 1", ClaudeDisableBackgroundTasksEnvVar, got)
		}
		if got := looser[ClaudeBashDefaultTimeoutEnvVar]; got != "120000" {
			t.Errorf("looser %s = %q, want 120000", ClaudeBashDefaultTimeoutEnvVar, got)
		}
		if got := looser[ClaudeBashMaxTimeoutEnvVar]; got != "180000" {
			t.Errorf("looser %s = %q, want 180000", ClaudeBashMaxTimeoutEnvVar, got)
		}

		// Tighter user overrides are preserved.
		tighter := resolveAgentEnv(ca.claudeEnv(RunOpts{
			CWD:     "/work/dir",
			Purpose: "review-fix",
			Env: []string{
				ClaudeBashDefaultTimeoutEnvVar + "=30000",
				ClaudeBashMaxTimeoutEnvVar + "=60000",
			},
		}))
		if got := tighter[ClaudeBashDefaultTimeoutEnvVar]; got != "30000" {
			t.Errorf("tighter %s = %q, want 30000", ClaudeBashDefaultTimeoutEnvVar, got)
		}
		if got := tighter[ClaudeBashMaxTimeoutEnvVar]; got != "60000" {
			t.Errorf("tighter %s = %q, want 60000", ClaudeBashMaxTimeoutEnvVar, got)
		}

		// A tighter max timeout also bounds the default timeout so default <= max.
		tightMaxOnly := resolveAgentEnv(ca.claudeEnv(RunOpts{
			CWD:     "/work/dir",
			Purpose: "review-fix",
			Env: []string{
				ClaudeBashMaxTimeoutEnvVar + "=45000",
			},
		}))
		if got := tightMaxOnly[ClaudeBashDefaultTimeoutEnvVar]; got != "45000" {
			t.Errorf("tightMaxOnly %s = %q, want 45000", ClaudeBashDefaultTimeoutEnvVar, got)
		}
		if got := tightMaxOnly[ClaudeBashMaxTimeoutEnvVar]; got != "45000" {
			t.Errorf("tightMaxOnly %s = %q, want 45000", ClaudeBashMaxTimeoutEnvVar, got)
		}
	})

	t.Run("test-fix disables background tasks without capping bash timeouts", func(t *testing.T) {
		t.Setenv(ClaudeDisableBackgroundTasksEnvVar, "")
		t.Setenv(ClaudeBashDefaultTimeoutEnvVar, "")
		t.Setenv(ClaudeBashMaxTimeoutEnvVar, "")

		ca := &claudeAgent{bin: "/usr/bin/claude"}
		resolved := resolveAgentEnv(ca.claudeEnv(RunOpts{CWD: "/work/dir", Purpose: "test-fix"}))

		if got := resolved[ClaudeDisableBackgroundTasksEnvVar]; got != "1" {
			t.Errorf("%s = %q, want 1", ClaudeDisableBackgroundTasksEnvVar, got)
		}
		if got := resolved[ClaudeBashMaxTimeoutEnvVar]; got != "" {
			t.Errorf("test-fix should not set %s, got %q", ClaudeBashMaxTimeoutEnvVar, got)
		}
	})

	t.Run("non-fix purposes do not add review-fix caps", func(t *testing.T) {
		t.Setenv(ClaudeDisableBackgroundTasksEnvVar, "")
		t.Setenv(ClaudeBashDefaultTimeoutEnvVar, "")
		t.Setenv(ClaudeBashMaxTimeoutEnvVar, "")

		ca := &claudeAgent{bin: "/usr/bin/claude"}
		for _, purpose := range []string{"", "review", "document", "lint"} {
			resolved := resolveAgentEnv(ca.claudeEnv(RunOpts{CWD: "/work/dir", Purpose: purpose}))
			if got := resolved[ClaudeDisableBackgroundTasksEnvVar]; got != "" {
				t.Errorf("purpose=%q unexpectedly set %s=%q", purpose, ClaudeDisableBackgroundTasksEnvVar, got)
			}
			if got := resolved[ClaudeBashMaxTimeoutEnvVar]; got != "" {
				t.Errorf("purpose=%q unexpectedly set %s=%q", purpose, ClaudeBashMaxTimeoutEnvVar, got)
			}
		}
	})
}
