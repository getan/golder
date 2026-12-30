package managerworker

import (
	"fmt"

	"github.com/getan/golder/internal/grants"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/trust"
)

// applyTaskPathGrants installs the manager's task-scoped decisions in this
// worker process. The process starts from the ordinary golder grants, then
// overlays only the snapshot captured for this attempt. A later task rebuilds
// the table, so a revoked manager grant cannot linger in a long-lived worker.
func (w *worker) applyTaskPathGrants(task manager.Task) (*trust.Manager, error) {
	entries := grants.Entries{
		Remembered: append([]grants.Grant(nil), w.baseGrants.Remembered...),
		Session:    append([]grants.Grant(nil), w.baseGrants.Session...),
	}
	allGrants := append(append([]manager.PathGrant(nil), task.PathGrants...), task.WorktreeGrants...)
	for _, row := range allGrants {
		caps, ok := grants.ParseCapability(row.Allow)
		if !ok {
			return nil, fmt.Errorf("manager-worker: invalid path grant for %s", row.Path)
		}
		scope := grants.Subtree
		if row.Scope == "file" {
			scope = grants.Exact
		}
		entries.Session = append(entries.Session, grants.Grant{
			Path: row.Path, Allow: caps, Scope: scope, Lifetime: grants.Session, Source: "manager",
		})
	}
	if task.WriteScope.Mode == "write" && task.WriteScope.Repo != "" {
		entries.Session = append(entries.Session, grants.Grant{
			Path: task.WriteScope.Repo, Allow: grants.ReadWrite, Scope: grants.Subtree, Lifetime: grants.Session, Source: "manager write lease",
		})
	}
	store, err := grants.FromSnapshot(entries)
	if err != nil {
		return nil, err
	}
	grants.SetProcess(store)
	if len(task.PathGrants) == 0 {
		return nil, nil
	}
	trustMgr, err := trust.NewManager("")
	if err != nil {
		return nil, err
	}
	// Project-local reads are the worker's baseline workspace. External reads
	// are still fenced by the grants table and Ask mode; StrictReads would make
	// granting one external path accidentally block every ordinary project read.
	trustMgr.StrictReads = false
	for _, row := range task.PathGrants {
		caps, _ := grants.ParseCapability(row.Allow)
		if row.Scope == "file" {
			continue
		}
		if caps.Has(grants.Execute) {
			trustMgr.SetSessionTrust(row.Path)
		}
	}
	return trustMgr, nil
}
