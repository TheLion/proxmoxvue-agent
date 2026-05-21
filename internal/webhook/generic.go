package webhook

import (
	"encoding/json"
	"time"

	"github.com/TheLion/proxmoxvue-agent/internal/eventdetect"
)

// GenericPayload is the JSON body POSTed to a generic-mode (http(s)://)
// webhook. These field names are a STABLE CONTRACT for Apprise / n8n /
// PagerDuty-incoming workflows that parse them — any rename or removal
// counts as a breaking change.
type GenericPayload struct {
	Kind       string         `json:"kind"`        // e.g. "node.offline"
	Subject    string         `json:"subject"`     // human-readable, e.g. "pve-01"
	SubjectID  string         `json:"subject_id"`  // stable id, e.g. "qemu/101"
	Severity   string         `json:"severity"`    // critical | error | warning
	Message    string         `json:"message"`     // human-readable line
	OccurredAt time.Time      `json:"occurred_at"` // marshals as RFC3339
	Detail     map[string]any `json:"detail"`      // event-specific extras
	Source     string         `json:"source"`      // always "proxmoxvue-agent"
	Version    string         `json:"version"`     // agent version
}

// severityFor maps an event kind to a severity label. node.offline is
// critical (a host is gone), backup.failed is an error (data-protection
// gap), vm.stopped is a warning (often expected, sometimes not).
func severityFor(k eventdetect.Kind) string {
	switch k {
	case eventdetect.KindNodeOffline:
		return "critical"
	case eventdetect.KindBackupFailed:
		return "error"
	case eventdetect.KindVMStopped:
		return "warning"
	}
	return "info"
}

// BuildPayload renders an event as the generic-mode JSON body.
func BuildPayload(ev eventdetect.Event, agentVersion string) ([]byte, error) {
	message, _ := formatMessage(ev)
	return json.Marshal(GenericPayload{
		Kind:       string(ev.Kind),
		Subject:    ev.Subject,
		SubjectID:  ev.SubjectID,
		Severity:   severityFor(ev.Kind),
		Message:    message,
		OccurredAt: ev.OccurredAt,
		Detail:     ev.Detail,
		Source:     "proxmoxvue-agent",
		Version:    agentVersion,
	})
}
