package config

import (
	"strings"
	"testing"
)

func TestLoadGlobal_MaxBuildJobs(t *testing.T) {
	for _, tc := range []struct {
		yaml  string
		want  int
		valid bool
	}{
		{yaml: "agent: claude\n", want: 0, valid: true},
		{yaml: "max_build_jobs: 0\n", want: 0, valid: true},
		{yaml: "max_build_jobs: 6\n", want: 6, valid: true},
		{yaml: "max_build_jobs: -1\n"},
	} {
		cfg, err := LoadGlobalFromBytes([]byte(tc.yaml))
		if !tc.valid {
			if err == nil || !strings.Contains(err.Error(), "max_build_jobs must be 0 (disabled) or positive, got -1") {
				t.Fatalf("%q: error = %v, want one naming max_build_jobs", tc.yaml, err)
			}
			continue
		}
		if err != nil || cfg.MaxBuildJobs != tc.want {
			t.Fatalf("%q: cfg = %+v, err = %v, want max_build_jobs %d", tc.yaml, cfg, err, tc.want)
		}
		if got := Merge(cfg, &RepoConfig{}).MaxBuildJobs; got != tc.want {
			t.Fatalf("%q: merged max_build_jobs = %d, want %d", tc.yaml, got, tc.want)
		}
	}
}
