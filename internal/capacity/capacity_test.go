package capacity

import (
	"strings"
	"testing"
	"time"

	"github.com/sturlabragason/fleet/internal/board"
	"github.com/sturlabragason/fleet/internal/prefs"
	"github.com/sturlabragason/fleet/internal/tools"
)

func TestOf(t *testing.T) {
	cfg := map[string]prefs.Account{"work": {Profiles: []string{"copilot-work"}}}
	tests := []struct {
		name string
		p    tools.Profile
		want string
	}{
		{"claude-personal", tools.Profile{Env: map[string]string{"CLAUDE_CONFIG_DIR": "$HOME/.claude-personal"}}, "claude-personal"},
		{"claude-personal-admiral", tools.Profile{Env: map[string]string{"CLAUDE_CONFIG_DIR": "$HOME/.claude-personal/"}}, "claude-personal"},
		{"codex-x", tools.Profile{Env: map[string]string{"CODEX_HOME": "/h/.codex-x", "TERM": "x"}}, "codex-x"},
		{"copilot-work", tools.Profile{}, "work"},
		{"copilot", tools.Profile{}, "copilot"},
	}
	for _, tc := range tests {
		if got := Of(tc.name, tc.p, cfg); got != tc.want {
			t.Errorf("Of(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestParseLimitText(t *testing.T) {
	cph, _ := time.LoadLocation("Europe/Copenhagen")
	at := func(d, h, m int) time.Time { return time.Date(2026, 11, d, h, m, 0, 0, cph) }
	tests := []struct {
		s    string
		now  time.Time
		want time.Time
		ok   bool
	}{
		{"You've hit your 5-hour limit · resets 11:30pm (Europe/Copenhagen)", at(27, 18, 49), at(27, 23, 30), true},
		{"Usage limit reached · continuing automatically at 11:30pm · esc to cancel", at(27, 18, 49), at(27, 23, 30), true},
		{"You've hit your limit · resets 23:30", at(28, 0, 10), at(27, 23, 30), true}, // read after midnight: past
		{"You've hit your weekly limit · resets 3am", at(27, 23, 0), at(28, 3, 0), true},
		{"You've hit your limit · resets 12am", at(27, 22, 0), at(28, 0, 0), true},
		{"the rate limit resets every hour", at(27, 12, 0), time.Time{}, false},
		{"hit your limit · resets 13pm", at(27, 12, 0), time.Time{}, false},
	}
	for _, tc := range tests {
		got, ok := ParseLimitText(tc.s, tc.now)
		if ok != tc.ok || !got.Equal(tc.want) {
			t.Errorf("ParseLimitText(%q) = %v %v, want %v %v", tc.s, got, ok, tc.want, tc.ok)
		}
	}
}

func TestHeld(t *testing.T) {
	now := time.Date(2026, 11, 27, 20, 0, 0, 0, time.UTC)
	profiles := map[string]tools.Profile{
		"cp":  {Env: map[string]string{"CLAUDE_CONFIG_DIR": "/h/.claude-personal"}},
		"csb": {Env: map[string]string{"CLAUDE_CONFIG_DIR": "/h/.claude-sb"}},
		"cop": {},
	}
	cfg := map[string]prefs.Account{
		"claude-personal": {MaxAgents: 2},
		"claude-sb":       {TokenBudget: 6_000_000, Reserve: 25, UsageBar: "anthropic@sb"},
	}
	ag := func(p, st string, budget int64) *board.Agent {
		return &board.Agent{Profile: p, Status: st, TokenBudget: budget, Created: now}
	}
	tests := []struct {
		name     string
		agents   map[string]*board.Agent
		spent    map[string]int64
		st       State
		prof     string
		incoming int64
		want     string // "" = admitted
	}{
		{"under budget", map[string]*board.Agent{"a": ag("cp", "working", 0), "q": ag("cp", "queued", 0)}, nil, State{}, "cp", 2_000_000, ""},
		{"idle never blocks legacy max_agents", map[string]*board.Agent{"a": ag("cp", "idle", 0), "b": ag("cp", "idle", 0), "c": ag("cp", "waiting", 0)}, nil, State{}, "cp", 2_000_000, ""},
		{"pro keeps full concurrency under legacy max_agents", map[string]*board.Agent{"a": {Profile: "cp", Status: "working", Effort: "pro", TokenBudget: 5_000_000, Created: now}}, nil, State{}, "cp", 5_000_000, ""},
		{"active fills legacy max_agents cap", map[string]*board.Agent{"a": ag("cp", "working", 0), "b": ag("cp", "working", 0), "p": ag("cp", "parked", 0)}, nil, State{}, "cp", 2_000_000, "account claude-personal: 2/2 active (max_agents deprecated)"},
		{"light fits alongside active standard", map[string]*board.Agent{"a": ag("csb", "working", 5_000_000)}, nil, State{}, "csb", 500_000, ""},
		{"pro waits when remaining budget is too small", map[string]*board.Agent{"a": ag("csb", "working", 4_000_000)}, nil, State{}, "csb", 5_000_000, "account claude-sb: 4.0M+5.0M/6.0M tok budget (1 active)"},
		{"spend reduces remaining reservation", map[string]*board.Agent{"a": ag("csb", "working", 5_000_000)}, map[string]int64{"a": 3_000_000}, State{}, "csb", 2_000_000, ""},
		{"empty account never deadlocks on big incoming", nil, nil, State{}, "csb", 10_000_000, ""},
		{"limited from board", map[string]*board.Agent{"a": {Profile: "cop", Status: "limited", LimitUntil: now.Add(time.Hour)}}, nil, State{}, "cop", 0, "account cop: limited until 21:00"},
		{"limited from state", nil, nil, State{Limited: map[string]Episode{"claude-sb": {Until: now.Add(2 * time.Hour)}}}, "csb", 0, "account claude-sb: limited until 22:00"},
		{"limit over", nil, nil, State{Limited: map[string]Episode{"claude-sb": {Until: now.Add(-time.Minute)}}}, "csb", 0, ""},
		{"in reserve", nil, nil, State{Usage: map[string]Reading{"claude-sb": {Used: 80, At: now}}}, "csb", 0, "account claude-sb: 80% of 5h used, reserve 25%"},
		{"under reserve", nil, nil, State{Usage: map[string]Reading{"claude-sb": {Used: 70, At: now}}}, "csb", 0, ""},
		{"stale reading", nil, nil, State{Usage: map[string]Reading{"claude-sb": {Used: 99, At: now.Add(-time.Hour)}}}, "csb", 0, ""},
		{"other account free", map[string]*board.Agent{"a": ag("cp", "working", 0), "b": ag("cp", "working", 0)}, nil, State{}, "csb", 2_000_000, ""},
	}
	for _, tc := range tests {
		g := New(now, cfg, profiles, tc.st)
		if tc.spent != nil {
			g.SetSpend(func(a *board.Agent) int64 { return tc.spent[a.Name] })
			for name, a := range tc.agents {
				a.Name = name
			}
		}
		g.Count(tc.agents)
		got, held := g.HeldFor(tc.prof, tc.incoming)
		if held != (tc.want != "") || got != tc.want {
			t.Errorf("%s: HeldFor = %q %v, want %q", tc.name, got, held, tc.want)
		}
	}
}

func TestLinesAndState(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 11, 27, 20, 0, 0, 0, time.UTC)
	if err := Update(home, func(s *State) bool {
		s.Limited = map[string]Episode{"claude-sb": {Until: now.Add(time.Hour)}}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	g := New(now, map[string]prefs.Account{"claude-personal": {MaxAgents: 2}}, nil, Load(home))
	g.Count(map[string]*board.Agent{"a": {Profile: "claude-personal", Status: "idle"}})
	got := strings.Join(g.Lines(), "\n")
	want := "account claude-personal: 0/2 active (max_agents deprecated)\naccount claude-sb: 0 active, limited until 21:00"
	if got != want {
		t.Fatalf("Lines:\n%s\nwant:\n%s", got, want)
	}
}

func TestEstimate(t *testing.T) {
	const gib = 1 << 30
	tests := []struct {
		name          string
		m             Machine
		safe, ceiling int
		binding       string
		adaptive      int
	}{
		{"cpu binds: 6 cores, 12 GiB spare", Machine{Busy: 8, Avail: 16 * gib, MinFree: 4 * gib, Cores: 6, Pressure: 5}, 12, 30, "cpu", 12},
		{"ram binds: 2 GiB spare", Machine{Busy: 4, Avail: 6 * gib, MinFree: 4 * gib, Cores: 8, Pressure: 5}, 6, 30, "ram", 6},
		{"under the floor holds at busy", Machine{Busy: 5, Avail: 3 * gib, MinFree: 4 * gib, Cores: 8, Pressure: 5}, 5, 30, "ram", 5},
		{"hot cpu holds at busy", Machine{Busy: 14, Avail: 16 * gib, MinFree: 4 * gib, Cores: 6, Pressure: 37}, 12, 30, "cpu", 12},
		{"hot cpu below the core budget", Machine{Busy: 3, Avail: 16 * gib, MinFree: 4 * gib, Cores: 6, Pressure: 30}, 3, 30, "cpu", 3},
		{"no memory reading: cpu only", Machine{Busy: 2, Cores: 4, Pressure: -1}, 8, 30, "cpu", 8},
		{"ceiling caps the adaptive cap", Machine{Busy: 1, Avail: 32 * gib, Cores: 16, Pressure: 0}, 32, 10, "cpu", 10},
		{"never under one", Machine{Avail: gib, MinFree: 4 * gib, Cores: 4}, 1, 30, "ram", 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := Estimate(tc.m)
			if s.Safe != tc.safe || s.Binding != tc.binding {
				t.Errorf("Estimate = %d bound by %s (%s), want %d by %s", s.Safe, s.Binding, s.Why, tc.safe, tc.binding)
			}
			if got := Adaptive(s, tc.ceiling); got != tc.adaptive {
				t.Errorf("Adaptive = %d, want %d", got, tc.adaptive)
			}
		})
	}
}
