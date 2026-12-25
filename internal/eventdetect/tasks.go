package eventdetect

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/TheLion/proxmoxvue-agent/internal/proxmox"
)

// maxSeenUPIDs caps the dedup set so a long-lived agent cannot grow
// memory without bound. On overflow the oldest UPID is evicted; a
// re-emitted event for a very old task is acceptable and, given the
// 5-minute dispatch throttle, astronomically unlikely in practice.
const maxSeenUPIDs = 1000

// TaskLister is the slice of the Proxmox client the watcher needs.
// *proxmox.Client satisfies it; tests inject a fake.
type TaskLister interface {
	ClusterTasks(ctx context.Context) (json.RawMessage, error)
}

// rawTask mirrors the subset of /cluster/tasks fields the watcher reads.
type rawTask struct {
	UPID    string `json:"upid"`
	Type    string `json:"type"`
	Node    string `json:"node"`
	ID      string `json:"id"`
	Status  string `json:"status"`
	EndTime int64  `json:"endtime"`
}

// TasksWatcher polls /cluster/tasks for finished vzdump backups and
// emits a backup.failed event for each one that failed.
type TasksWatcher struct {
	pve         TaskLister
	seen        map[string]bool
	order       []string // FIFO of seen UPIDs, for the maxSeenUPIDs cap
	initialised bool
}

func NewTasksWatcher(pve TaskLister) *TasksWatcher {
	return &TasksWatcher{pve: pve, seen: map[string]bool{}}
}

// Poll fetches vzdump tasks and emits a backup.failed event for each
// newly-seen task that failed (see proxmox.TaskSucceeded). The first poll only
// records every existing UPID as a baseline and emits nothing. Tasks
// still running (endtime == 0) are left unmarked so a later poll can
// re-evaluate them once they finish.
func (w *TasksWatcher) Poll(ctx context.Context) ([]Event, error) {
	raw, err := w.pve.ClusterTasks(ctx)
	if err != nil {
		return nil, err
	}
	var tasks []rawTask
	if err := json.Unmarshal(raw, &tasks); err != nil {
		return nil, fmt.Errorf("parse cluster/tasks: %w", err)
	}

	if !w.initialised {
		for _, t := range tasks {
			if t.UPID != "" && t.Type == "vzdump" {
				w.markSeen(t.UPID)
			}
		}
		w.initialised = true
		return nil, nil
	}

	var events []Event
	now := time.Now().UTC()
	for _, t := range tasks {
		// /cluster/tasks has no server-side type filter (its schema
		// rejects a typefilter param), so vzdump tasks are selected
		// here, client-side.
		if t.UPID == "" || t.Type != "vzdump" {
			continue
		}
		if w.seen[t.UPID] {
			continue
		}
		if t.EndTime <= 0 {
			continue // still running; re-evaluate on a later poll
		}
		if !proxmox.TaskSucceeded(t.Status) {
			events = append(events, Event{
				Kind:      KindBackupFailed,
				SubjectID: t.ID,
				Subject:   backupSubject(t),
				Detail: map[string]any{
					"upid": t.UPID, "node": t.Node, "exit_status": t.Status,
				},
				OccurredAt: now,
			})
		}
		w.markSeen(t.UPID)
	}
	return events, nil
}

func (w *TasksWatcher) markSeen(upid string) {
	if w.seen[upid] {
		return
	}
	w.seen[upid] = true
	w.order = append(w.order, upid)
	if len(w.order) > maxSeenUPIDs {
		oldest := w.order[0]
		w.order = w.order[1:]
		delete(w.seen, oldest)
	}
}

func backupSubject(t rawTask) string {
	if t.ID != "" {
		return "guest " + t.ID
	}
	return "node " + t.Node
}
