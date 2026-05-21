package eventdetect

import (
	"encoding/json"
	"strconv"
	"testing"
)

// snapshot builds a raw /cluster/resources payload from a compact list
// of entries. Each entry is {id, type, node, name, status, vmid}.
func snapshot(entries ...map[string]any) json.RawMessage {
	b, err := json.Marshal(entries)
	if err != nil {
		panic(err)
	}
	return b
}

func node(name, status string) map[string]any {
	return map[string]any{"id": "node/" + name, "type": "node", "node": name, "status": status}
}

func guest(kind string, vmid int, name, status, on string) map[string]any {
	return map[string]any{
		"id": kind + "/" + strconv.Itoa(vmid), "type": kind, "node": on,
		"name": name, "status": status, "vmid": vmid,
	}
}

func TestDiffer_FirstCallNoEvents(t *testing.T) {
	d := NewDiffer()
	// Cluster already "abnormal" on the first poll — still no events.
	events, err := d.Diff(snapshot(node("pve-01", "offline"), guest("qemu", 101, "nc", "stopped", "pve-01")))
	if err != nil {
		t.Fatalf("Diff returned error: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("first call must emit no events, got %d", len(events))
	}
}

func TestDiffer_NodeOnlineToOffline_EmitsEvent(t *testing.T) {
	d := NewDiffer()
	d.Diff(snapshot(node("pve-01", "online")))
	events, _ := d.Diff(snapshot(node("pve-01", "offline")))
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	if events[0].Kind != KindNodeOffline {
		t.Errorf("expected node.offline, got %s", events[0].Kind)
	}
	if events[0].Subject != "pve-01" {
		t.Errorf("expected subject pve-01, got %q", events[0].Subject)
	}
}

func TestDiffer_NodeOfflineToOnline_NoEvent(t *testing.T) {
	d := NewDiffer()
	d.Diff(snapshot(node("pve-01", "offline")))
	events, _ := d.Diff(snapshot(node("pve-01", "online")))
	if len(events) != 0 {
		t.Fatalf("recovery must emit no event in v1, got %d", len(events))
	}
}

func TestDiffer_VMRunningToStopped_EmitsEvent(t *testing.T) {
	d := NewDiffer()
	d.Diff(snapshot(guest("qemu", 101, "nextcloud", "running", "pve-01")))
	events, _ := d.Diff(snapshot(guest("qemu", 101, "nextcloud", "stopped", "pve-01")))
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	if events[0].Kind != KindVMStopped {
		t.Errorf("expected vm.stopped, got %s", events[0].Kind)
	}
	if events[0].Detail["node"] != "pve-01" {
		t.Errorf("expected node pve-01 in detail, got %v", events[0].Detail["node"])
	}
}

func TestDiffer_VMStoppedToRunning_NoEvent(t *testing.T) {
	d := NewDiffer()
	d.Diff(snapshot(guest("lxc", 200, "db", "stopped", "pve-01")))
	events, _ := d.Diff(snapshot(guest("lxc", 200, "db", "running", "pve-01")))
	if len(events) != 0 {
		t.Fatalf("start must emit no event, got %d", len(events))
	}
}

func TestDiffer_NoStateChange_NoEvent(t *testing.T) {
	d := NewDiffer()
	snap := snapshot(node("pve-01", "online"), guest("qemu", 101, "nc", "running", "pve-01"))
	d.Diff(snap)
	events, _ := d.Diff(snap)
	if len(events) != 0 {
		t.Fatalf("unchanged state must emit no events, got %d", len(events))
	}
}

func TestDiffer_NewEntry_NoEvent(t *testing.T) {
	d := NewDiffer()
	d.Diff(snapshot(node("pve-01", "online")))
	// A guest that did not exist in the baseline appears already stopped.
	events, _ := d.Diff(snapshot(node("pve-01", "online"), guest("qemu", 999, "fresh", "stopped", "pve-01")))
	if len(events) != 0 {
		t.Fatalf("a brand-new entry must emit no events, got %d", len(events))
	}
}

func TestDiffer_RemovedEntry_NoEvent(t *testing.T) {
	d := NewDiffer()
	d.Diff(snapshot(node("pve-01", "online"), guest("qemu", 101, "nc", "running", "pve-01")))
	// The guest is deleted from the cluster — must not look like an offline.
	events, _ := d.Diff(snapshot(node("pve-01", "online")))
	if len(events) != 0 {
		t.Fatalf("a removed entry must emit no events, got %d", len(events))
	}
}
