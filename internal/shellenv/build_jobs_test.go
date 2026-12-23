package shellenv

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestWithBuildJobs_NonPositiveChangesNothing(t *testing.T) {
	inherited := []string{"MAVEN_OPTS=-Xmx1g"}
	overrides := []string{"FOO=bar"}
	for _, jobs := range []int{0, -1} {
		if got := WithBuildJobs(inherited, overrides, jobs); !reflect.DeepEqual(got, overrides) {
			t.Fatalf("jobs %d: got %v, want the overrides unchanged", jobs, got)
		}
		if got := WithBuildJobs(inherited, nil, jobs); got != nil {
			t.Fatalf("jobs %d: got %v, want nil so the environment stays inherited", jobs, got)
		}
	}
}

func TestWithBuildJobs_SetsEveryCap(t *testing.T) {
	got := WithBuildJobs([]string{"GOMAXPROCS=64", "PATH=/bin"}, nil, 6)
	want := []string{
		"CARGO_BUILD_JOBS=6",
		"RUST_TEST_THREADS=6",
		"RAYON_NUM_THREADS=6",
		"GOMAXPROCS=6",
		"CMAKE_BUILD_PARALLEL_LEVEL=6",
		"OMP_NUM_THREADS=6",
		"OPENBLAS_NUM_THREADS=6",
		"ORG_GRADLE_WORKERS_MAX=6",
		"NM_BUILD_JOBS=6",
		"MAVEN_OPTS=-XX:ActiveProcessorCount=6",
		"GRADLE_OPTS=-Dorg.gradle.workers.max=6 -XX:ActiveProcessorCount=6",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
	for _, entry := range got {
		switch key, _, _ := strings.Cut(entry, "="); key {
		case "JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS", "MAKEFLAGS":
			t.Fatalf("%s must never be set", key)
		}
	}
}

func TestWithBuildJobs_KeepsInheritedJVMFlags(t *testing.T) {
	for _, tc := range []struct {
		name, inherited, key, want string
	}{
		{"maven appends", "MAVEN_OPTS=-Xmx2g -Dfoo=bar", "MAVEN_OPTS", "-Xmx2g -Dfoo=bar -XX:ActiveProcessorCount=4"},
		{"maven already capped", "MAVEN_OPTS=-XX:ActiveProcessorCount=2 -Xmx2g", "MAVEN_OPTS", "-XX:ActiveProcessorCount=2 -Xmx2g"},
		{"gradle appends both", "GRADLE_OPTS=-Xmx2g", "GRADLE_OPTS", "-Xmx2g -Dorg.gradle.workers.max=4 -XX:ActiveProcessorCount=4"},
		{"gradle has workers", "GRADLE_OPTS=-Dorg.gradle.workers.max=2", "GRADLE_OPTS", "-Dorg.gradle.workers.max=2 -XX:ActiveProcessorCount=4"},
		{"gradle has processors", "GRADLE_OPTS=-XX:ActiveProcessorCount=2", "GRADLE_OPTS", "-XX:ActiveProcessorCount=2 -Dorg.gradle.workers.max=4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inherited := []string{tc.inherited}
			got, _ := lastEnvValue(WithBuildJobs(inherited, nil, 4), tc.key)
			if got != tc.want {
				t.Fatalf("%s = %q, want %q", tc.key, got, tc.want)
			}
			if inherited[0] != tc.inherited {
				t.Fatalf("inherited environment was modified: %v", inherited)
			}
		})
	}
}

func TestWithBuildJobs_ExplicitOverridesWin(t *testing.T) {
	overrides := []string{"GOMAXPROCS=1", "MAVEN_OPTS=-Xmx1g", "CARGO_BUILD_JOBS="}
	got := WithBuildJobs([]string{"MAVEN_OPTS=-Xmx9g"}, overrides, 4)
	for _, want := range overrides {
		key, _, _ := strings.Cut(want, "=")
		var entries []string
		for _, entry := range got {
			if strings.HasPrefix(entry, key+"=") {
				entries = append(entries, entry)
			}
		}
		if !reflect.DeepEqual(entries, []string{want}) {
			t.Fatalf("%s entries = %v, want only %q", key, entries, want)
		}
	}
	if !slices.Contains(got, "RUST_TEST_THREADS=4") {
		t.Fatalf("variables without an override must still be capped: %v", got)
	}
}
