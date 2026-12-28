package mcp

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sturlabragason/fleet/internal/wall"
)

// wallShow is fleet_wall action=show. The reply comes from the panes on the
// wall after the show, not from the request.
func (s *Server) wallShow(name string) (string, error) {
	p, err := s.F.Pane(name)
	if err != nil {
		return "", err
	}
	before := s.W.OnWall()
	ok, err := s.W.Put(p)
	if err != nil {
		return "", err
	}
	on := s.W.OnWall()
	if !ok {
		return wall.FullMsg + "; " + wallNow(on), nil
	}
	if !on[name] {
		return "", fmt.Errorf("%s is not on the wall after the show; %s", name, wallNow(on))
	}
	maps.DeleteFunc(before, func(n string, _ bool) bool { return on[n] })
	out := name + " on wall"
	if len(before) > 0 {
		out += ", replaced " + strings.Join(slices.Sorted(maps.Keys(before)), ", ")
	}
	return out + "; " + wallNow(on), nil
}

// wallNow lists the agents on the wall.
func wallNow(on map[string]bool) string {
	if len(on) == 0 {
		return "wall now: empty"
	}
	return "wall now: " + strings.Join(slices.Sorted(maps.Keys(on)), ", ")
}
