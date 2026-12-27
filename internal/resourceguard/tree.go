package resourceguard

import (
	"fmt"
	"sort"
	"sync"
)

// Identity binds a PID to the OS-reported process creation time. A PID alone
// is not ownership: it can be reused after a process has exited.
type Identity struct {
	PID   int
	Start uint64
}

// Process is the non-sensitive metadata needed for ancestry and accounting.
// Command lines, environments, file paths and process names are not collected.
type Process struct {
	Identity
	Parent int
	Group  int
}

// Tree remembers previously observed descendants after their parent exits.
// Sampling cannot discover a descendant that detached before the first sample;
// a caller must report that platform limitation rather than claim isolation.
type Tree struct {
	mu       sync.Mutex
	root     Identity
	group    int
	seenRoot bool
	known    map[int]Identity
}

func NewTree(root Identity, group int) (*Tree, error) {
	if root.PID <= 1 || root.Start == 0 || group < 0 || group == 1 {
		return nil, fmt.Errorf("resourceguard: invalid root identity")
	}
	return &Tree{root: root, group: group, known: map[int]Identity{root.PID: root}}, nil
}

func (t *Tree) knownIdentities() []Identity {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Identity, 0, len(t.known))
	for _, id := range t.known {
		out = append(out, id)
	}
	return out
}

// Observe returns the currently visible identities this tree can attest. It
// accepts process-group members only while an already attested group member is
// still present, preventing an empty, reused PGID from conferring ownership.
func (t *Tree) Observe(snapshot []Process) ([]Process, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	byPID := make(map[int]Process, len(snapshot))
	children := make(map[int][]Process)
	var group []Process
	for _, p := range snapshot {
		if p.PID <= 1 || p.Start == 0 {
			continue
		}
		if _, duplicate := byPID[p.PID]; duplicate {
			// An inconsistent snapshot cannot prove ownership of either PID.
			return nil, fmt.Errorf("resourceguard: duplicate PID in process snapshot")
		}
		byPID[p.PID] = p
		children[p.Parent] = append(children[p.Parent], p)
		if t.group > 1 && p.Group == t.group && p.Start >= t.root.Start {
			group = append(group, p)
		}
	}
	if !t.seenRoot {
		if root, ok := byPID[t.root.PID]; !ok || root.Identity != t.root {
			return nil, fmt.Errorf("resourceguard: root identity was not observed")
		}
		t.seenRoot = true
	}
	alive := make(map[int]bool, len(t.known))
	queue := make([]int, 0, len(t.known))
	anchored := false
	for pid, id := range t.known {
		p, ok := byPID[pid]
		if !ok || p.Identity != id {
			delete(t.known, pid)
			continue
		}
		alive[pid] = true
		queue = append(queue, pid)
		anchored = anchored || (t.group > 1 && p.Group == t.group)
	}
	add := func(p Process) {
		if alive[p.PID] || p.Start < t.root.Start {
			return
		}
		t.known[p.PID] = p.Identity
		alive[p.PID] = true
		queue = append(queue, p.PID)
		anchored = anchored || (t.group > 1 && p.Group == t.group)
	}
	groupAdded := false
	for i := 0; i < len(queue) || (anchored && !groupAdded); i++ {
		if anchored && !groupAdded {
			groupAdded = true
			for _, p := range group {
				add(p)
			}
		}
		if i < len(queue) {
			for _, p := range children[queue[i]] {
				add(p)
			}
		}
	}
	out := make([]Process, 0, len(alive))
	for pid := range alive {
		out = append(out, byPID[pid])
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out, nil
}
