package config

import (
	"maps"
	"strings"
	"testing"
)

func TestLoadGlobal_ReservedSlots(t *testing.T) {
	const key = "github.com/acme/priority-app"
	for _, tc := range []struct {
		name, yaml string
		want       map[string]int
	}{
		{"unset", "max_concurrent_runs: 4\n", nil},
		{"ssh", "reserved_slots:\n  git@github.com:acme/priority-app.git: 1\n", map[string]int{key: 1}},
		{"https", "reserved_slots:\n  https://github.com/Acme/Priority-App: 2\n", map[string]int{key: 2}},
		{"zero reserves nothing", "reserved_slots:\n  git@github.com:acme/priority-app.git: 0\n", nil},
		{"up to both caps", "max_concurrent_runs: 2\ntest_slots: 2\nreserved_slots:\n  git@github.com:acme/a.git: 1\n  git@github.com:acme/b.git: 1\n",
			map[string]int{"github.com/acme/a": 1, "github.com/acme/b": 1}},
		{"no caps", "test_slots: 0\nreserved_slots:\n  git@github.com:acme/priority-app.git: 9\n", map[string]int{key: 9}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadGlobalFromBytes([]byte(tc.yaml))
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(cfg.ReservedSlots, tc.want) {
				t.Fatalf("reserved slots = %v, want %v", cfg.ReservedSlots, tc.want)
			}
		})
	}
}

func TestLoadGlobal_RejectsInvalidReservedSlots(t *testing.T) {
	for _, tc := range []struct{ name, yaml, want string }{
		{"invalid remote", "reserved_slots:\n  priority-app: 1\n", "invalid reserved_slots remote"},
		{"duplicate", "reserved_slots:\n  git@github.com:acme/a.git: 1\n  https://github.com/acme/a: 0\n", "duplicate remote"},
		{"negative", "reserved_slots:\n  git@github.com:acme/a.git: -1\n", "got -1"},
		{"over max_concurrent_runs", "max_concurrent_runs: 1\ntest_slots: 4\nreserved_slots:\n  git@github.com:acme/a.git: 1\n  git@github.com:acme/b.git: 1\n", "max_concurrent_runs allows (1)"},
		{"over test_slots", "max_concurrent_runs: 8\ntest_slots: 3\nreserved_slots:\n  git@github.com:acme/a.git: 4\n", "test_slots allows (3)"},
		{"over default test_slots", "reserved_slots:\n  git@github.com:acme/a.git: 3\n", "test_slots allows (2)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadGlobalFromBytes([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// Runs find their reservation by this key, so it must match what the config
// was normalized to for every form a repository's remote can take.
func TestRepositoryRemoteKey(t *testing.T) {
	for _, remote := range []string{
		"git@github.com:acme/priority-app.git",
		"ssh://git@github.com/acme/priority-app",
		"https://github.com/Acme/Priority-App.git",
	} {
		if got := RepositoryRemoteKey(remote); got != "github.com/acme/priority-app" {
			t.Errorf("RepositoryRemoteKey(%q) = %q", remote, got)
		}
	}
	for _, remote := range []string{"", "/srv/git/app.git"} {
		if got := RepositoryRemoteKey(remote); got != "" {
			t.Errorf("RepositoryRemoteKey(%q) = %q, want no key", remote, got)
		}
	}
}
