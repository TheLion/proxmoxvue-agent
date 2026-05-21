// Package eventdetect turns successive Proxmox cluster snapshots into a
// small set of notification-worthy events. It holds no persistent
// state: an agent restart resets every baseline, so an offline event
// that spans a restart is lost — a documented v1 limitation.
package eventdetect

import (
	"encoding/json"
	"fmt"
	"time"
)

// Kind identifies an event type. The string values are a stable
// contract: they appear verbatim in webhook payloads and config files.
type Kind string

const (
	KindNodeOffline  Kind = "node.offline"
	KindBackupFailed Kind = "backup.failed"
	KindVMStopped    Kind = "vm.stopped"
)

// Event is one notification-worthy occurrence detected from cluster
// state. Detail carries event-specific extra fields (prev_status, node,
// exit_status, ...) that flow into the webhook payload.
type Event struct {
	Kind       Kind
	SubjectID  string         // stable id, e.g. "pve-01" or "qemu/101"
	Subject    string         // human-readable, e.g. "nextcloud (101)"
	Detail     map[string]any // payload extras
	OccurredAt time.Time
}

// entryState is the slice of a /cluster/resources entry the differ
// compares between snapshots.
type entryState struct {
	kind   string // proxmox "type": node | qemu | lxc
	status string
	node   string
	name   string
	vmid   int
}

// rawEntry mirrors the subset of /cluster/resources fields the differ
// reads. Proxmox flattens nodes / guests / storage into one array.
type rawEntry struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Node   string `json:"node"`
	Name   string `json:"name"`
	Status string `json:"status"`
	VMID   int    `json:"vmid"`
}

// Differ holds the previous snapshot in memory (per-process, not
// persisted) and emits the events implied by the next one.
type Differ struct {
	last        map[string]entryState
	initialised bool
}

func NewDiffer() *Differ {
	return &Differ{last: map[string]entryState{}}
}

// Diff parses a raw /cluster/resources payload and returns the events
// implied by the transition from the previous snapshot. The first call
// only records a baseline and returns no events, regardless of the
// cluster state at that moment (documented baseline rule).
func (d *Differ) Diff(raw json.RawMessage) ([]Event, error) {
	var entries []rawEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("parse cluster/resources: %w", err)
	}
	current := make(map[string]entryState, len(entries))
	for _, e := range entries {
		if e.Type != "node" && e.Type != "qemu" && e.Type != "lxc" {
			continue
		}
		if e.ID == "" {
			continue
		}
		current[e.ID] = entryState{
			kind: e.Type, status: e.Status, node: e.Node, name: e.Name, vmid: e.VMID,
		}
	}

	if !d.initialised {
		d.last = current
		d.initialised = true
		return nil, nil
	}

	var events []Event
	now := time.Now().UTC()
	for key, cur := range current {
		prev, seen := d.last[key]
		if !seen {
			// New entry: previous state unknown, treat like a baseline.
			continue
		}
		switch cur.kind {
		case "node":
			// online -> not-online. The inverse (recovery) emits no
			// node.online event in v1: every agent/node restart would
			// otherwise produce a spurious recovery notification.
			if prev.status == "online" && cur.status != "online" {
				events = append(events, Event{
					Kind:       KindNodeOffline,
					SubjectID:  cur.node,
					Subject:    cur.node,
					Detail:     map[string]any{"prev_status": prev.status, "status": cur.status},
					OccurredAt: now,
				})
			}
		case "qemu", "lxc":
			// running -> stopped. v1 does NOT distinguish a user-
			// initiated stop from a crash — that needs correlation with
			// the commands table and is explicitly out of scope.
			if prev.status == "running" && cur.status == "stopped" {
				events = append(events, Event{
					Kind:       KindVMStopped,
					SubjectID:  key,
					Subject:    guestSubject(cur),
					Detail:     map[string]any{"node": cur.node, "prev_status": prev.status},
					OccurredAt: now,
				})
			}
		}
	}
	// Entries that vanished from `current` emit nothing: a deleted guest
	// would otherwise be a false-positive offline event.
	d.last = current
	return events, nil
}

func guestSubject(s entryState) string {
	if s.name != "" {
		return fmt.Sprintf("%s (%d)", s.name, s.vmid)
	}
	return fmt.Sprintf("%d", s.vmid)
}
