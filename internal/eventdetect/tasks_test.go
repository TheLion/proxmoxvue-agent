package eventdetect

import (
	"context"
	"encoding/json"
	"testing"
)

// fakeLister returns a fixed payload per call, repeating the last one
// once exhausted, so a test can script successive polls.
type fakeLister struct {
	payloads []json.RawMessage
	i        int
}

func (f *fakeLister) ClusterTasks(ctx context.Context) (json.RawMessage, error) {
	p := f.payloads[f.i]
	if f.i < len(f.payloads)-1 {
		f.i++
	}
	return p, nil
}

func tasks(entries ...map[string]any) json.RawMessage {
	b, err := json.Marshal(entries)
	if err != nil {
		panic(err)
	}
	return b
}

func task(upid, typ, status string, endtime int64, id string) map[string]any {
	return map[string]any{
		"upid": upid, "type": typ, "node": "pve-01",
		"status": status, "endtime": endtime, "id": id,
	}
}

func TestTasksWatcher_FirstPollNoEvents(t *testing.T) {
	w := NewTasksWatcher(&fakeLister{payloads: []json.RawMessage{
		tasks(task("UPID:pve-01:001", "vzdump", "some error", 1700, "101")),
	}})
	events, err := w.Poll(context.Background())
	if err != nil {
		t.Fatalf("Poll error: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("first poll must emit no events, got %d", len(events))
	}
}

func TestTasksWatcher_FailedTaskEmitsEvent(t *testing.T) {
	w := NewTasksWatcher(&fakeLister{payloads: []json.RawMessage{
		tasks(), // baseline poll: empty
		tasks(task("UPID:pve-01:002", "vzdump", "job failed: target full", 1800, "101")),
	}})
	w.Poll(context.Background())
	events, _ := w.Poll(context.Background())
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	if events[0].Kind != KindBackupFailed {
		t.Errorf("expected backup.failed, got %s", events[0].Kind)
	}
	if events[0].Detail["exit_status"] != "job failed: target full" {
		t.Errorf("expected exit_status in detail, got %v", events[0].Detail["exit_status"])
	}
}

func TestTasksWatcher_OKTaskNoEvent(t *testing.T) {
	w := NewTasksWatcher(&fakeLister{payloads: []json.RawMessage{
		tasks(),
		tasks(task("UPID:pve-01:003", "vzdump", "OK", 1900, "101")),
	}})
	w.Poll(context.Background())
	events, _ := w.Poll(context.Background())
	if len(events) != 0 {
		t.Fatalf("a successful backup must emit no event, got %d", len(events))
	}
}

func TestTasksWatcher_WarningsTaskNoEvent(t *testing.T) {
	w := NewTasksWatcher(&fakeLister{payloads: []json.RawMessage{
		tasks(),
		tasks(task("UPID:pve-01:003", "vzdump", "WARNINGS: 1", 1900, "101")),
	}})
	w.Poll(context.Background())
	events, _ := w.Poll(context.Background())
	if len(events) != 0 {
		t.Fatalf("a backup that succeeded with warnings must emit no event, got %d", len(events))
	}
}

func TestTasksWatcher_AlreadySeenTaskNoEvent(t *testing.T) {
	failed := tasks(task("UPID:pve-01:004", "vzdump", "error", 2000, "101"))
	w := NewTasksWatcher(&fakeLister{payloads: []json.RawMessage{
		tasks(), // baseline
		failed,  // first real poll: emits
		failed,  // same task again: already seen
	}})
	w.Poll(context.Background())
	first, _ := w.Poll(context.Background())
	second, _ := w.Poll(context.Background())
	if len(first) != 1 {
		t.Fatalf("expected 1 event on first sighting, got %d", len(first))
	}
	if len(second) != 0 {
		t.Fatalf("an already-seen task must not re-emit, got %d", len(second))
	}
}

func TestTasksWatcher_NonVzdumpTaskIgnored(t *testing.T) {
	w := NewTasksWatcher(&fakeLister{payloads: []json.RawMessage{
		tasks(),
		tasks(task("UPID:pve-01:005", "qmstart", "error", 2100, "101")),
	}})
	w.Poll(context.Background())
	events, _ := w.Poll(context.Background())
	if len(events) != 0 {
		t.Fatalf("a non-vzdump task must be ignored, got %d", len(events))
	}
}
