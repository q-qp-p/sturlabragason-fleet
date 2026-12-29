package mcp

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sturlabragason/fleet/internal/fleet"
	"github.com/sturlabragason/fleet/internal/spend"
	"github.com/sturlabragason/fleet/internal/tmux"
	"github.com/sturlabragason/fleet/internal/wall"
)

// fleet_status carries a spend column per agent and one fleet-wide total,
// read from the agent's own session file (ADR-46).
func TestStatusSpendColumnAndTotal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FLEET_CONFIG", filepath.Join(home, "no-config.toml"))
	tc := &tmux.Client{Socket: fmt.Sprintf("fleet-test-%d", rand.Int63()), Config: "/dev/null"}
	t.Cleanup(func() { tc.KillServer() })
	os.WriteFile(filepath.Join(home, "tools.toml"), fmt.Appendf(nil, `[cop]
command = "sh"
args = ["-c", "cat"]
launch_id = ["{id}"]
subagent_log = "%s/{id}.jsonl"
patterns = "copilot"
`, home), 0o644)
	f, err := fleet.New(tc, home, "/nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	a, err := f.Spawn("one", "cop", home, "")
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(filepath.Join("..", "spend", "testdata", "copilot-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(home, a.SessionID+".jsonl"), log, 0o644)

	s := New(f, wall.New(tc, fleet.Session))
	s.Fill = func() (int, int, bool) { return 0, 0, false }
	st, isErr := callText(t, s, "fleet_status", nil)
	if isErr {
		t.Fatalf("fleet_status: %s", st)
	}
	if !regexp.MustCompile(`(?m)^one \|.*\| 12\.8 AIC \|`).MatchString(st) {
		t.Errorf("spend column: %q", st)
	}
	if !strings.Contains(st, "fleet spend so far: 12.8 AIC over 3 model calls (61k tokens)") {
		t.Errorf("fleet total: %q", st)
	}
	if !strings.Contains(st, "not attributable") {
		t.Errorf("summariser note missing: %q", st)
	}
}

func TestSpendCellBudget(t *testing.T) {
	tests := []struct {
		name   string
		x      spend.Spend
		budget int64
		want   string
	}{
		{"no budget keeps Short", spend.Spend{Calls: 2, Input: 500_000}, 0, "500k tok"},
		{"token budget shown", spend.Spend{Calls: 2, Input: 500_000}, 2_000_000, "500k/2.0M tok"},
		{"aic with token budget", spend.Spend{Calls: 3, Input: 61_000, AIC: 12.8, HasAIC: true}, 2_000_000, "12.8 AIC · 61k/2.0M"},
		{"compactions preserved", spend.Spend{Calls: 4, Input: 1_200_000, Compactions: 2}, 2_000_000, "1.2M/2.0M tok ⟲2"},
	}
	for _, tc := range tests {
		if got := spendCell(tc.x, tc.budget); got != tc.want {
			t.Errorf("%s: spendCell = %q, want %q", tc.name, got, tc.want)
		}
	}
}
