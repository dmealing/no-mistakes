package cli

import (
	"slices"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

func TestParseSkipSteps_QuickTestAliases(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		input string
		want  []types.StepName
	}{
		{"quick_test", []types.StepName{types.StepQuickTest}},
		{"quick-test", []types.StepName{types.StepQuickTest}},
		{"quick-test,quick_test", []types.StepName{types.StepQuickTest}},
		{"test", []types.StepName{types.StepTest}},
		{"quick-test,lint", []types.StepName{types.StepQuickTest, types.StepLint}},
	} {
		got, err := parseSkipSteps(tc.input)
		if err != nil {
			t.Fatalf("parseSkipSteps(%q) unexpected error: %v", tc.input, err)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("parseSkipSteps(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}

	if !validStep(types.StepQuickTest) {
		t.Fatal("validStep(StepQuickTest) = false, want true")
	}
}
