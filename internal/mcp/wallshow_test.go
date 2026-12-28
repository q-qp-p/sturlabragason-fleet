package mcp

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sturlabragason/fleet/internal/board"
	"github.com/sturlabragason/fleet/internal/fleet"
	"github.com/sturlabragason/fleet/internal/tmux"
	"github.com/sturlabragason/fleet/internal/wall"
)

// wallRPC is an admiral server over a window that fits four panes, with
// agents a1..an off the wall.
func wallRPC(t *testing.T, n int) (*rpc, *wall.Wall) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("FLEET_CONFIG", filepath.Join(home, "no-config.toml"))
	tc := &tmux.Client{Socket: fmt.Sprintf("fleet-test-%d", rand.Int63()), Config: "/dev/null"}
	t.Cleanup(func() { tc.KillServer() })
	f, err := fleet.New(tc, home, "/nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	ov, err := tc.Run("new-session", "-d", "-s", fleet.Session, "-n", "main", "-x", "300", "-y", "80", "-P", "-F", "#{pane_id}", "cat")
	if err != nil {
		t.Skipf("tmux unavailable: %v", err)
	}
	tc.SetPaneOption(ov, "@role", "ov")
	// Panes and board entries, not spawns: the spawn cap would queue some.
	if err := f.Store.Update(func(b *board.Board) error {
		for i := range n {
			name := fmt.Sprintf("a%d", i+1)
			p, err := tc.Spawn(fleet.Session, "ag-"+name, home, nil, "cat")
			if err != nil {
				return err
			}
			tc.SetPaneOption(p, "@fleet_agent", name)
			b.Agents[name] = &board.Agent{Name: name, Profile: "fake", Dir: home, PaneID: p}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := wall.New(tc, fleet.Session)
	r := startRPC(t, New(f, w))
	r.call("initialize", map[string]any{"protocolVersion": ProtocolVersion})
	return r, w
}

// wantWall checks the panes in tmux and the wall column of fleet_status.
func wantWall(t *testing.T, r *rpc, w *wall.Wall, want ...string) {
	t.Helper()
	if got := slices.Sorted(maps.Keys(w.OnWall())); !slices.Equal(got, want) {
		t.Errorf("on the wall: %v, want %v", got, want)
	}
	out, _ := r.tool("fleet_status", map[string]any{"fields": []string{"name", "wall"}})
	var got []string
	for line := range strings.Lines(out) {
		if f := strings.Fields(strings.ReplaceAll(line, "|", " ")); len(f) == 2 && f[1] == "yes" {
			got = append(got, f[0])
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("fleet_status wall=yes: %v, want %v in\n%s", got, want, out)
	}
}

// Shows one after another fill the wall; one more says whom it replaced (#88).
func TestWallShowKeepsEarlierShows(t *testing.T) {
	r, w := wallRPC(t, 5)
	for _, n := range []string{"a1", "a2", "a3", "a4"} {
		if msg, isErr := r.tool("fleet_wall", map[string]any{"action": "show", "name": n}); isErr || !strings.HasPrefix(msg, n+" on wall; ") {
			t.Fatalf("show %s: %q", n, msg)
		}
	}
	wantWall(t, r, w, "a1", "a2", "a3", "a4")
	if msg, _ := r.tool("fleet_wall", map[string]any{"action": "show", "name": "a5"}); msg != "a5 on wall, replaced a1; wall now: a2, a3, a4, a5" {
		t.Errorf("show on a full wall: %q", msg)
	}
	wantWall(t, r, w, "a2", "a3", "a4", "a5")
}

// A client sends preset and shows without waiting for a reply: every agent it
// named is on the wall, whoever the preset filled in first (#88).
func TestWallParallelPresetAndShows(t *testing.T) {
	r, w := wallRPC(t, 7)
	calls := []map[string]any{{"action": "preset", "preset": "4"}}
	for _, n := range []string{"a4", "a5", "a6", "a7"} {
		calls = append(calls, map[string]any{"action": "show", "name": n})
	}
	var batch []byte
	for i, a := range calls {
		b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 100 + i, "method": "tools/call", "params": map[string]any{"name": "fleet_wall", "arguments": a}})
		if err != nil {
			t.Fatal(err)
		}
		batch = append(append(batch, b...), '\n')
	}
	go r.in.Write(batch)
	_, text := r.replies("104")
	if !strings.HasPrefix(text["100"], "wall preset 4; wall now: ") {
		t.Errorf("preset: %q", text["100"])
	}
	wantWall(t, r, w, "a4", "a5", "a6", "a7")
}
