package prefs

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/sturlabragason/fleet/internal/conf"
	"github.com/sturlabragason/fleet/internal/spend"
)

// Default per-agent token budgets by effort level (ADR-363): total billed
// tokens (input + output + cache read + cache write) as reported by
// internal/spend. PROPOSED by us.
const (
	DefaultLightBudget    int64 = 500_000   // 500k tokens
	DefaultStandardBudget int64 = 2_000_000 // 2M tokens
	DefaultProBudget      int64 = 5_000_000 // 5M tokens
)

// Account is one [account.<name>] section: the capacity fleet may use on
// one tool account, so the rest stays free for the user's own sessions
// (ADR-218, ADR-363).
type Account struct {
	// TokenBudget caps the total remaining token budget reserved across
	// active (working/starting/stuck) agents on the account; 0 = no cap.
	// Idle agents hold 0 reservation and never block new spawns (ADR-363).
	TokenBudget int64
	// AgentBudget is the default per-agent token budget for spawns on this
	// account; 0 = effort default (light 500k, standard 2M, pro 5M).
	AgentBudget int64
	// MaxAgents is deprecated (ADR-363): kept for backward-compatible
	// parsing of existing config.toml files. When TokenBudget is 0 and
	// MaxAgents > 0, it caps active (working/starting/stuck) agents only
	// so idle panes never block spawns and pro agents keep full concurrency.
	MaxAgents int
	// Reserve is the percent of the 5-hour window kept free; checked
	// against the UsageBar reading. 0 = none.
	Reserve float64
	// UsageBar is the ai-usagebar entry that measures the account, e.g.
	// "anthropic@work". Empty = no reading, Reserve can't apply.
	UsageBar string
	// Profiles names the tool profiles on this account when their config
	// dir doesn't say it.
	Profiles []string
	// Contexts are the task contexts ([integrations.task.contexts]) whose
	// dirs may run on this account; empty = any. A launch in another
	// context's dir is refused (ADR-354).
	Contexts []string
}

// DefaultAgentBudget is the default per-agent token budget for an effort
// level on this account: AgentBudget when set, else the effort default
// (light 500k, standard 2M, pro 5M).
func (a Account) DefaultAgentBudget(effort string) int64 {
	if a.AgentBudget > 0 {
		return a.AgentBudget
	}
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "light":
		return DefaultLightBudget
	case "pro":
		return DefaultProBudget
	default:
		return DefaultStandardBudget
	}
}

// HasBudget reports whether the account has explicit token-budget
// configuration (token_budget or agent_budget).
func (a Account) HasBudget() bool {
	return a.TokenBudget > 0 || a.AgentBudget > 0
}

// Accounts is the [account.<name>] sections by name; nil when there are none.
func (p *Prefs) Accounts() map[string]Account {
	if p == nil {
		return nil
	}
	return p.accounts
}

func applyAccount(sec map[string]conf.Value, path, name string) (Account, error) {
	a := Account{UsageBar: strings.TrimSpace(conf.Str(sec, "usagebar")), Profiles: conf.List(sec, "profiles"), Contexts: conf.List(sec, "contexts")}
	if v := strings.TrimSpace(conf.Str(sec, "token_budget")); v != "" {
		n, err := spend.ParseTokens(v)
		if err != nil {
			return a, fmt.Errorf("%s: [account.%s] token_budget: %w", path, name, err)
		}
		a.TokenBudget = n
	}
	if v := strings.TrimSpace(conf.Str(sec, "agent_budget")); v != "" {
		n, err := spend.ParseTokens(v)
		if err != nil {
			return a, fmt.Errorf("%s: [account.%s] agent_budget: %w", path, name, err)
		}
		a.AgentBudget = n
	}
	if v := strings.TrimSpace(conf.Str(sec, "max_agents")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return a, fmt.Errorf("%s: [account.%s] max_agents %q: want a whole number >= 0", path, name, v)
		}
		a.MaxAgents = n
	}
	if v := strings.TrimSpace(strings.TrimSuffix(conf.Str(sec, "reserve"), "%")); v != "" {
		n, err := strconv.ParseFloat(v, 64)
		if err != nil || n < 0 || n >= 100 {
			return a, fmt.Errorf("%s: [account.%s] reserve %q: want a percent from 0 to 99", path, name, v)
		}
		a.Reserve = n
	}
	return a, nil
}
