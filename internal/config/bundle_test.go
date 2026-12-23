package config

import (
	"strings"
	"testing"
	"time"
)

func TestBundleForRemote(t *testing.T) {
	const listed = "git@github.com:acme/app.git"
	for _, tc := range []struct {
		name, yaml, remote string
		want               Bundle
	}{
		{"nothing set", "log_level: info\n", listed, Bundle{3, 600, 2 * time.Hour, false}},
		{"no remote", "log_level: info\n", "", Bundle{3, 600, 2 * time.Hour, false}},
		{"a partial global block keeps the other defaults", "bundle:\n  max_tasks: 5\n", listed, Bundle{5, 600, 2 * time.Hour, false}},
		{"every global field", "bundle: {max_tasks: 1, max_production_lines: 1, max_wait: 90m, merging_deploys: true}\n", listed, Bundle{1, 1, 90 * time.Minute, true}},
		{"zero disables waiting", "bundle: {max_wait: \"0\"}\n", listed, Bundle{3, 600, 0, false}},
		{"zero seconds disables waiting", "bundle: {max_wait: 0s}\n", listed, Bundle{3, 600, 0, false}},
		{"override without a global block", "repository_overrides:\n  https://github.com/acme/app:\n    bundle: {max_tasks: 2, merging_deploys: true}\n", listed, Bundle{2, 600, 2 * time.Hour, true}},
		{"override inherits what it omits", "bundle: {max_tasks: 4, max_wait: 3h, merging_deploys: true}\nrepository_overrides:\n  https://github.com/acme/app:\n    bundle: {max_production_lines: 200}\n", listed, Bundle{4, 200, 3 * time.Hour, true}},
		{"override can restore zero values", "bundle: {max_wait: 3h, merging_deploys: true}\nrepository_overrides:\n  https://github.com/acme/app:\n    bundle: {max_wait: \"0\", merging_deploys: false}\n", listed, Bundle{3, 600, 0, false}},
		{"unlisted project inherits the global block", "bundle: {max_tasks: 4}\nrepository_overrides:\n  https://github.com/acme/app:\n    bundle: {max_tasks: 2}\n", "https://github.com/acme/other", Bundle{4, 600, 2 * time.Hour, false}},
		{"unusable remote inherits the global block", "bundle: {max_tasks: 4}\n", "/srv/git/app.git", Bundle{4, 600, 2 * time.Hour, false}},
		// Generated configs wrote the retired key, so it must keep loading.
		{"retired bundle_hold_max is ignored", "bundle_hold_max: off\n", listed, Bundle{3, 600, 2 * time.Hour, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadGlobalFromBytes([]byte(tc.yaml))
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.BundleForRemote(tc.remote); got != tc.want {
				t.Fatalf("bundle = %+v, want %+v", got, tc.want)
			}
		})
	}
	var none *GlobalConfig
	if got := none.BundleForRemote(listed); got != DefaultBundle() {
		t.Fatalf("nil config bundle = %+v", got)
	}
}

func TestBundleRejectsInvalidValues(t *testing.T) {
	for _, tc := range []struct{ field, want string }{
		{"max_tasks: 0", "max_tasks must be 1"},
		{"max_tasks: -1", "max_tasks must be 1"},
		{"max_production_lines: 0", "max_production_lines must be 1"},
		{"max_wait: -1h", "max_wait must be 0"},
		{"max_wait: later", "parse max_wait"},
		{"max_wait: \"\"", "parse max_wait"},
		{"max_wait: off", "parse max_wait"},
		{"merging_deploys: maybe", "merging_deploys"},
		{"max_task: 2", "max_task"},
	} {
		for name, yaml := range map[string]string{
			"global":   "bundle:\n  " + tc.field + "\n",
			"override": "repository_overrides:\n  https://github.com/acme/app:\n    bundle:\n      " + tc.field + "\n",
		} {
			t.Run(name+" "+tc.field, func(t *testing.T) {
				_, err := LoadGlobalFromBytes([]byte(yaml))
				if err == nil {
					t.Fatalf("accepted %q", yaml)
				}
				// Decoding errors name the Go type or line, not always the key.
				if strings.HasPrefix(tc.want, "max_") && !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error = %v, want %q", err, tc.want)
				}
				if name == "override" && strings.Contains(tc.want, " ") && !strings.Contains(err.Error(), "repository_overrides.github.com/acme/app.bundle") {
					t.Fatalf("error does not name the override: %v", err)
				}
			})
		}
	}
}
