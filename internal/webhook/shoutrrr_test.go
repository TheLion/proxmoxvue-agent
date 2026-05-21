package webhook

import (
	"strings"
	"testing"

	"github.com/TheLion/proxmoxvue-agent/internal/eventdetect"
)

func TestShoutrrr_FormatMessage_NodeOffline_ContainsHostname(t *testing.T) {
	ev := eventdetect.Event{Kind: eventdetect.KindNodeOffline, Subject: "pve-01"}
	text, title := formatMessage(ev)
	if !strings.Contains(text, "pve-01") {
		t.Errorf("message %q does not contain the hostname", text)
	}
	if title == "" {
		t.Error("expected a non-empty title")
	}
}

func TestShoutrrr_FormatMessage_BackupFailed_ContainsExitStatus(t *testing.T) {
	ev := eventdetect.Event{
		Kind:    eventdetect.KindBackupFailed,
		Subject: "guest 101",
		Detail:  map[string]any{"exit_status": "target storage full"},
	}
	text, _ := formatMessage(ev)
	if !strings.Contains(text, "target storage full") {
		t.Errorf("message %q does not contain the exit status", text)
	}
}
