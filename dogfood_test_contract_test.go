package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
)

// Local Test dogfoods the machine-wide owner rule (2026-12-21): the
// configured test command runs this repository's existing suite, fast (no
// -race: the race-enabled walk stays in remote CI, .github/workflows/ci.yml,
// and must not return as a local Test override), and trusted
// test.live_evidence: false makes the passing configured suite the whole Test
// step, so no already-passing test runs a second time and no evidence agent
// invents validation the existing suite does not already cover.
func TestDogfoodConfig_LocalTestRunsTheExistingSuiteFast(t *testing.T) {
	t.Parallel()

	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadRepo(root)
	if err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
	if got := strings.TrimSpace(cfg.Commands.Test); got != "go test ./..." {
		t.Fatalf("dogfood commands.test = %q, want the repository's existing suite without -race; the race-enabled walk stays in remote CI", got)
	}
	if cfg.Test.LiveEvidence == nil || *cfg.Test.LiveEvidence {
		t.Fatal("dogfood test.live_evidence must be false so the passing configured suite is the whole Test step")
	}

	raw, err := os.ReadFile(filepath.Join(root, ".no-mistakes.yaml"))
	if err != nil {
		t.Fatalf("read .no-mistakes.yaml: %v", err)
	}
	content := string(raw)
	for _, forbid := range []string{
		`test: "go test -race ./..."`,
		`test: 'go test -race ./...'`,
		`test: go test -race ./...`,
	} {
		if strings.Contains(content, forbid) {
			t.Fatalf(".no-mistakes.yaml still configures the race-enabled walk as local Test %q; remote CI owns that walk", forbid)
		}
	}
}

// commands.test contract ownership lives in repo-config.md: targeted local
// validation, not CI-parity complete-suite configuration, and no brittle
// shell-heuristics claiming to detect "broad" commands.
func TestRepoConfigDocs_CommandsTestIsTargetedContract(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile(filepath.Join("docs", "src", "content", "docs", "reference", "repo-config.md"))
	if err != nil {
		t.Fatalf("read repo-config.md: %v", err)
	}
	content := string(data)
	for _, want := range []string{
		"### commands.test",
		"targeted validation",
		"not a CI-parity repository-wide regression command",
		"broad regression belongs in remote CI",
		"does not guess whether an arbitrary shell string is \"too broad\"",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("repo-config.md commands.test contract missing %q", want)
		}
	}
}

// Remote CI must keep the complete race-enabled Go suite as the broad
// regression owner after local Test stops duplicating it.
func TestCIWorkflow_RetainsFullRaceSuiteAsBroadRegressionOwner(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatalf("read ci.yml: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "run: go test -race ./...") {
		t.Fatal("CI workflow must still run go test -race ./... as the broad regression owner")
	}
	if !strings.Contains(content, "if: runner.os != 'Windows'") {
		t.Fatal("CI workflow must keep the Unix race-test branch")
	}
}
