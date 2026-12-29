// Package capacity is fleet's one admission gate per tool account (ADR-218,
// ADR-363): spawn, the queue, wake and route steering all ask it whether an
// account may take another agent, so part of every account stays free for the
// user's own sessions. An account is held while its usage limit is hit
// (a circuit breaker opened by the tool's own reset time), while its measured
// 5-hour use is in the reserve, while its active agents' remaining token
// budgets fill [account] token_budget, or while its login is dead (ADR-353).
// Idle agents consume 0 tokens and never block new spawns (ADR-363).
package capacity

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sturlabragason/fleet/internal/board"
	"github.com/sturlabragason/fleet/internal/prefs"
	"github.com/sturlabragason/fleet/internal/spend"
	"github.com/sturlabragason/fleet/internal/status"
	"github.com/sturlabragason/fleet/internal/tools"
)

// StartTimeout is how long a just-started "unknown" agent counts as active
// before its screen is classified, matching fleet's queue busy window.
const StartTimeout = 2 * time.Minute

// Active reports whether an agent is actively consuming tokens and holding a
// token-budget reservation at now (ADR-363). Idle, waiting, error, limited,
// queued, parked, lost and gone agents consume 0 tokens and never block
// admission.
func Active(a *board.Agent, now time.Time) bool {
	switch status.Status(a.Status) {
	case status.Working, status.Starting, status.Stuck:
		return true
	case status.Unknown:
		since := a.StatusSince
		if since.IsZero() {
			since = a.Created
		}
		return now.Sub(since) < StartTimeout
	}
	return false
}

// ResumeGrace is how long after a reset fleet waits for the tool to resume
// by itself before it sends a continue. PROPOSED by us.
const ResumeGrace = 2 * time.Minute

// ScreenAhead is how far ahead a reset read off the screen may be: a
// 5-hour window resets at most that long after the hit.
const ScreenAhead = 5*time.Hour + 5*time.Minute

// ResumeMax is how old a reset may be for fleet still to send a continue:
// past it the agent's task is stale, and a continue would surprise.
const ResumeMax = 12 * time.Hour

// UsageFresh is how long a usage reading counts; an older one is ignored.
const UsageFresh = 30 * time.Minute

// Of is the account a profile runs on: the [account.<name>] that lists it
// in profiles, else the base name of its *_CONFIG_DIR or *_HOME env value
// without the leading dot (CLAUDE_CONFIG_DIR=$HOME/.claude-personal is
// "claude-personal"), else the profile name.
func Of(name string, p tools.Profile, cfg map[string]prefs.Account) string {
	for _, acct := range slices.Sorted(maps.Keys(cfg)) {
		if slices.Contains(cfg[acct].Profiles, name) {
			return acct
		}
	}
	for _, k := range slices.Sorted(maps.Keys(p.Env)) {
		if !strings.HasSuffix(k, "_CONFIG_DIR") && !strings.HasSuffix(k, "_HOME") {
			continue
		}
		if b := strings.TrimPrefix(filepath.Base(strings.TrimRight(p.Env[k], "/")), "."); b != "" {
			return b
		}
	}
	return name
}

// limitText matches the tool's screen when it stops on a usage limit:
// Claude's "You've hit your 5-hour limit · resets 11:30pm (Europe/Copenhagen)"
// and "Usage limit reached · continuing automatically at 11:30pm".
var limitText = regexp.MustCompile(`(?i)(?:hit your [\w-]* ?limit|usage limit reached) · (?:resets(?: at)?|continuing automatically at) (\d{1,2})(?::(\d{2}))?\s*([ap]m)?(?:\s*\(([^)]+)\))?`)

// ParseLimitText reads the reset time from a usage-limit line, as the
// instance of that clock time nearest to now (within 12 hours either way),
// so a reset shown before midnight and read after it is not tomorrow.
func ParseLimitText(s string, now time.Time) (time.Time, bool) {
	m := limitText.FindStringSubmatch(s)
	if m == nil {
		return time.Time{}, false
	}
	h, _ := strconv.Atoi(m[1])
	mi, _ := strconv.Atoi(m[2])
	switch ampm := strings.ToLower(m[3]); {
	case h > 23 || mi > 59 || ampm != "" && (h < 1 || h > 12):
		return time.Time{}, false
	case ampm == "pm" && h != 12:
		h += 12
	case ampm == "am" && h == 12:
		h = 0
	}
	loc := now.Location()
	if m[4] != "" {
		if l, err := time.LoadLocation(m[4]); err == nil {
			loc = l
		}
	}
	n := now.In(loc)
	t := time.Date(n.Year(), n.Month(), n.Day(), h, mi, 0, 0, loc)
	switch d := t.Sub(now); {
	case d > 12*time.Hour:
		t = t.AddDate(0, 0, -1)
	case d < -12*time.Hour:
		t = t.AddDate(0, 0, 1)
	}
	return t, true
}

// Gate answers for every account at one moment. Build it with New outside
// the board lock (it holds the config and the state file), then Count the
// board under it.
type Gate struct {
	now      time.Time
	cfg      map[string]prefs.Account
	profiles map[string]tools.Profile
	limited  map[string]time.Time
	out      map[string]bool // profiles whose login is dead: a login belongs to a config dir, not to the account
	usage    map[string]Reading
	active   map[string]int
	reserved map[string]int64
	spent    map[string]int64
	spendFn  func(*board.Agent) int64
}

// New is the gate for now from the [account] config, the tool profiles and
// the shared state file.
func New(now time.Time, cfg map[string]prefs.Account, profiles map[string]tools.Profile, st State) *Gate {
	g := &Gate{
		now:      now,
		cfg:      cfg,
		profiles: profiles,
		limited:  map[string]time.Time{},
		out:      map[string]bool{},
		usage:    st.Usage,
		active:   map[string]int{},
		reserved: map[string]int64{},
		spent:    map[string]int64{},
	}
	for acct, e := range st.Limited {
		if e.Until.After(now) {
			g.limited[acct] = e.Until
		}
	}
	return g
}

// SetSpend attaches a per-agent live token spend reader used by Count to
// compute remaining token-budget reservations and account spend totals.
func (g *Gate) SetSpend(fn func(*board.Agent) int64) { g.spendFn = fn }

// LoggedOut marks a profile whose login is dead: it is held until a gate is
// built without the mark (ADR-353).
func (g *Gate) LoggedOut(profile string) { g.out[profile] = true }

// Account is the account of a profile.
func (g *Gate) Account(profile string) string { return Of(profile, g.profiles[profile], g.cfg) }

// Active reports whether the gate can hold anything before the board is
// counted: an account is configured, limited or logged out.
func (g *Gate) Active() bool { return len(g.cfg)+len(g.limited)+len(g.out) > 0 }

// Count reads the board: active agents and their remaining token-budget
// reservations per account (idle agents reserve 0 and never block spawns),
// live token spend across open agents, and limits the agents report.
func (g *Gate) Count(as map[string]*board.Agent) {
	clear(g.active)
	clear(g.reserved)
	clear(g.spent)
	for _, a := range as {
		acct := g.Account(a.Profile)
		if a.LimitUntil.After(g.now) && a.LimitUntil.After(g.limited[acct]) {
			g.limited[acct] = a.LimitUntil
		}
		switch status.Status(a.Status) {
		case status.Queued, status.Parked, status.Lost, status.Gone:
			continue
		}
		var used int64
		if g.spendFn != nil {
			used = max(int64(0), g.spendFn(a))
		}
		g.spent[acct] += used
		if Active(a, g.now) {
			g.active[acct]++
			budget := a.TokenBudget
			if budget <= 0 {
				budget = g.cfg[acct].DefaultAgentBudget(a.Effort)
			}
			if rem := budget - used; rem > 0 {
				g.reserved[acct] += rem
			}
		}
	}
}

// Held reports whether a profile's account must not take another agent now,
// and why, as one line.
func (g *Gate) Held(profile string) (string, bool) { return g.HeldFor(profile, 0) }

// HeldFor reports whether a profile's account must not take an incoming agent
// with token budget incoming now, and why, as one line (ADR-363). When no
// agent is active on the account (reserved == 0), token budget never deadlocks
// a single spawn even if incoming exceeds the account's token_budget.
func (g *Gate) HeldFor(profile string, incoming int64) (string, bool) {
	acct := g.Account(profile)
	if g.out[profile] {
		return "account " + acct + ": logged out, needs /login", true
	}
	if u, ok := g.limited[acct]; ok {
		return fmt.Sprintf("account %s: limited until %s", acct, u.Format("15:04")), true
	}
	c := g.cfg[acct]
	if r, ok := g.reading(acct); ok && c.Reserve > 0 && r.Used >= 100-c.Reserve {
		return fmt.Sprintf("account %s: %.0f%% of 5h used, reserve %.0f%%", acct, r.Used, c.Reserve), true
	}
	if c.TokenBudget > 0 {
		res := g.reserved[acct]
		if res >= c.TokenBudget {
			return fmt.Sprintf("account %s: %s/%s tok budget reserved (%d active)", acct, spend.Tokens(res), spend.Tokens(c.TokenBudget), g.active[acct]), true
		}
		if incoming > 0 && res > 0 && res+incoming > c.TokenBudget {
			return fmt.Sprintf("account %s: %s+%s/%s tok budget (%d active)", acct, spend.Tokens(res), spend.Tokens(incoming), spend.Tokens(c.TokenBudget), g.active[acct]), true
		}
	} else if c.MaxAgents > 0 && g.active[acct] >= c.MaxAgents {
		return fmt.Sprintf("account %s: %d/%d active (max_agents deprecated)", acct, g.active[acct], c.MaxAgents), true
	}
	return "", false
}

func (g *Gate) reading(acct string) (Reading, bool) {
	r, ok := g.usage[acct]
	if !ok || g.now.Sub(r.At) > UsageFresh || !r.Reset.IsZero() && r.Reset.Before(g.now) {
		return Reading{}, false
	}
	return r, true
}

// Headroom is one account's state as a line: "account X: 1 active (2.0M/10M
// tok budget, 1.2M spent), 40% of 5h used (reserve 25%), limited until 23:30".
func (g *Gate) Headroom(acct string) string {
	c := g.cfg[acct]
	head := fmt.Sprintf("%d active", g.active[acct])
	if c.TokenBudget > 0 {
		b := fmt.Sprintf("%s/%s tok budget", spend.Tokens(g.reserved[acct]), spend.Tokens(c.TokenBudget))
		if g.spent[acct] > 0 {
			b += ", " + spend.Tokens(g.spent[acct]) + " spent"
		}
		head += " (" + b + ")"
	} else if c.MaxAgents > 0 {
		b := "max_agents deprecated"
		if g.spent[acct] > 0 {
			b = spend.Tokens(g.spent[acct]) + " spent, " + b
		}
		head = fmt.Sprintf("%d/%d active (%s)", g.active[acct], c.MaxAgents, b)
	} else if g.spent[acct] > 0 {
		head += fmt.Sprintf(" (%s spent)", spend.Tokens(g.spent[acct]))
	}
	parts := []string{head}
	if r, ok := g.reading(acct); ok {
		parts = append(parts, fmt.Sprintf("%.0f%% of 5h used (reserve %.0f%%)", r.Used, c.Reserve))
	} else if c.Reserve > 0 && c.UsageBar != "" {
		parts = append(parts, fmt.Sprintf("reserve %.0f%% (no reading yet)", c.Reserve))
	}
	for _, name := range slices.Sorted(maps.Keys(g.out)) {
		if g.Account(name) == acct {
			parts = append(parts, name+" logged out, needs /login")
		}
	}
	if u, ok := g.limited[acct]; ok {
		parts = append(parts, "limited until "+u.Format("15:04"))
	}
	return "account " + acct + ": " + strings.Join(parts, ", ")
}

// Lines is Headroom for every configured or limited account, by name. A dead
// login alone adds no line: a profile nobody uses is often logged out.
func (g *Gate) Lines() []string {
	accts := map[string]bool{}
	for a := range g.cfg {
		accts[a] = true
	}
	for a := range g.limited {
		accts[a] = true
	}
	var out []string
	for _, a := range slices.Sorted(maps.Keys(accts)) {
		out = append(out, g.Headroom(a))
	}
	return out
}
