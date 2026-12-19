package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// refusingRespondClient serves an IPC socket whose respond handler counts and
// refuses every call, so a test can prove --yes sent nothing.
func refusingRespondClient(t *testing.T) (*ipc.Client, *atomic.Int32) {
	t.Helper()
	socketPath := filepath.Join(makeSocketSafeTempDir(t), "yes-stands-aside.sock")
	srv := ipc.NewServer()
	responses := &atomic.Int32{}
	srv.Handle(ipc.MethodRespond, func(_ context.Context, _ json.RawMessage) (interface{}, error) {
		responses.Add(1)
		return nil, errors.New("unexpected automatic response")
	})
	done := make(chan error, 1)
	go func() { done <- srv.Serve(socketPath) }()
	t.Cleanup(func() {
		srv.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("IPC server did not stop")
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		client, err := ipc.Dial(socketPath)
		if err == nil {
			t.Cleanup(func() { client.Close() })
			return client, responses
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("IPC server did not become ready")
	return nil, nil
}

// --yes has no standing consent for a decision that needs a person: it never
// hands an ask-user finding to the fixer, never approves around one, and never
// approves a Test gate over a failure (that needs an operator's --reason).
func TestAxiDrive_YesNeverAutoFixesAskUser(t *testing.T) {
	for _, tc := range []struct {
		name     string
		step     types.StepName
		status   types.StepStatus
		findings string
		want     string
	}{
		{"ask-user beside auto-fix", types.StepReview, types.StepStatusAwaitingApproval,
			`{"findings":[{"id":"f1","severity":"warning","description":"objective","action":"auto-fix"},{"id":"f2","severity":"warning","description":"is this wanted?","action":"ask-user"}]}`,
			"ask-user finding needs a human decision"},
		{"ask-user left at fix review", types.StepReview, types.StepStatusFixReview,
			`{"findings":[{"id":"f2","severity":"warning","description":"is this wanted?","action":"ask-user"}]}`,
			"ask-user finding needs a human decision"},
		{"unset action defaults to ask-user", types.StepDocument, types.StepStatusAwaitingApproval,
			`{"findings":[{"id":"d1","severity":"warning","description":"docs conflict"}]}`,
			"ask-user finding needs a human decision"},
		{"test command failure after its fix", types.StepTest, types.StepStatusFixReview,
			`{"findings":[{"id":"test-1","severity":"error","category":"test-command","description":"configured test command failed","action":"auto-fix"}]}`,
			"never approves over a Test failure"},
		{"test no-go after its fix", types.StepTest, types.StepStatusFixReview,
			`{"findings":[{"id":"test-1","severity":"error","category":"test-verdict","description":"live validation verdict: no-go","action":"auto-fix"}],"verdict":"no-go"}`,
			"never approves over a Test failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, responses := refusingRespondClient(t)
			findings := tc.findings
			parked := &ipc.RunInfo{
				ID: "run-1", Status: types.RunRunning,
				Steps: []ipc.StepResultInfo{{StepName: tc.step, Status: tc.status, FindingsJSON: &findings}},
			}
			source := &scriptedRunStateSource{
				subscriptions: []scriptedSubscription{{events: make(chan ipc.Event)}},
				runs:          []*ipc.RunInfo{parked},
			}
			reconciler := newRunReconciler(source, parked.ID)
			defer reconciler.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var progress bytes.Buffer
			run, ciReady, err := driveRunWithReconciler(ctx, &progress, client, reconciler, parked.ID, true)
			if err != nil || run != parked || ciReady || responses.Load() != 0 {
				t.Fatalf("--yes resolved the gate: run=%+v ciReady=%v responses=%d err=%v", run, ciReady, responses.Load(), err)
			}
			if !strings.Contains(progress.String(), tc.want) {
				t.Fatalf("progress missing %q: %s", tc.want, progress.String())
			}
		})
	}
}

// axi status reports park_stale once a parked gate has waited past
// park_stale_warning, and never when the setting is off or the run is not at
// a gate.
func TestAxiStatusParkStaleField(t *testing.T) {
	const now = int64(10_000)
	since := func(ago int64) *int64 { v := now - ago; return &v }
	for _, tc := range []struct {
		name      string
		threshold time.Duration
		since     *int64
		atGate    bool
		want      bool
	}{
		{"past the threshold", 30 * time.Minute, since(31 * 60), true, true},
		{"under the threshold", 30 * time.Minute, since(29 * 60), true, false},
		{"off by default", 0, since(24 * 3600), true, false},
		{"not at a gate", 30 * time.Minute, since(31 * 60), false, false},
		{"never parked", 30 * time.Minute, nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := nowUnix
			nowUnix = func() int64 { return now }
			defer func() { nowUnix = old }()
			env := &axiEnv{cfg: &config.GlobalConfig{ParkStaleWarning: tc.threshold}}
			field := parkStaleField(env, &db.Run{AwaitingAgentSince: tc.since}, "review", tc.atGate)
			if (field != nil) != tc.want {
				t.Fatalf("park_stale field = %+v, want present=%t", field, tc.want)
			}
			if field != nil && (field.Key != "park_stale" || !strings.Contains(field.Value.(string), "review gate")) {
				t.Fatalf("park_stale field = %+v", field)
			}
		})
	}
}
