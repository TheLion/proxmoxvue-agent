package webhook

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/TheLion/proxmoxvue-agent/internal/eventdetect"
)

func decodePayload(t *testing.T, ev eventdetect.Event, version string) GenericPayload {
	t.Helper()
	b, err := BuildPayload(ev, version)
	if err != nil {
		t.Fatalf("BuildPayload error: %v", err)
	}
	var p GenericPayload
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatalf("payload is not valid JSON: %v", err)
	}
	return p
}

func TestGeneric_BuildPayload_NodeOffline_SeverityCritical(t *testing.T) {
	p := decodePayload(t, eventdetect.Event{Kind: eventdetect.KindNodeOffline, Subject: "pve-01"}, "1.0.0")
	if p.Severity != "critical" {
		t.Errorf("node.offline severity = %q, want critical", p.Severity)
	}
	if p.Kind != "node.offline" {
		t.Errorf("kind = %q, want node.offline", p.Kind)
	}
}

func TestGeneric_BuildPayload_VMStopped_SeverityWarning(t *testing.T) {
	p := decodePayload(t, eventdetect.Event{Kind: eventdetect.KindVMStopped, Subject: "nc (101)"}, "1.0.0")
	if p.Severity != "warning" {
		t.Errorf("vm.stopped severity = %q, want warning", p.Severity)
	}
}

func TestGeneric_BuildPayload_BackupFailed_SeverityError(t *testing.T) {
	p := decodePayload(t, eventdetect.Event{Kind: eventdetect.KindBackupFailed, Subject: "guest 101"}, "1.0.0")
	if p.Severity != "error" {
		t.Errorf("backup.failed severity = %q, want error", p.Severity)
	}
}

func TestGeneric_BuildPayload_IncludesAgentVersion(t *testing.T) {
	p := decodePayload(t, eventdetect.Event{Kind: eventdetect.KindNodeOffline, Subject: "pve-01"}, "2.3.4")
	if p.Version != "2.3.4" {
		t.Errorf("version = %q, want 2.3.4", p.Version)
	}
	if p.Source != "proxmoxvue-agent" {
		t.Errorf("source = %q, want proxmoxvue-agent", p.Source)
	}
}

func TestGeneric_BuildPayload_OccurredAtIsRFC3339(t *testing.T) {
	ev := eventdetect.Event{
		Kind:       eventdetect.KindNodeOffline,
		Subject:    "pve-01",
		OccurredAt: time.Date(2026, 5, 21, 14, 30, 0, 0, time.UTC),
	}
	b, err := BuildPayload(ev, "1.0.0")
	if err != nil {
		t.Fatalf("BuildPayload error: %v", err)
	}
	var wire struct {
		OccurredAt string `json:"occurred_at"`
	}
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, err := time.Parse(time.RFC3339, wire.OccurredAt); err != nil {
		t.Errorf("occurred_at %q is not RFC3339: %v", wire.OccurredAt, err)
	}
}
