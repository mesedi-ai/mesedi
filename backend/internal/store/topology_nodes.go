package store

import "sort"

// oneNodePerRun keeps each run once, at the depth nearest the run asked
// about (an ancestor before a descendant at the same distance), so
// parent links that loop show each run once rather than up to the
// depth cap. The result is ordered by depth, then start time.
func oneNodePerRun(nodes []TopologyNode) []TopologyNode {
	abs := func(d int) int {
		if d < 0 {
			return -d
		}
		return d
	}
	best := make(map[string]int, len(nodes)) // max: one entry per row the capped query returned
	for i, n := range nodes {
		j, seen := best[n.ExecutionID]
		if !seen || abs(n.Depth) < abs(nodes[j].Depth) || (abs(n.Depth) == abs(nodes[j].Depth) && n.Depth < nodes[j].Depth) {
			best[n.ExecutionID] = i
		}
	}
	out := make([]TopologyNode, 0, len(best))
	for i, n := range nodes {
		if best[n.ExecutionID] == i {
			out = append(out, n)
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].Depth != out[b].Depth {
			return out[a].Depth < out[b].Depth
		}
		return out[a].StartedAt.Before(out[b].StartedAt)
	})
	return out
}
