package webhook

import (
	"fmt"

	"github.com/TheLion/proxmoxvue-agent/internal/eventdetect"
	"github.com/containrrr/shoutrrr"
	"github.com/containrrr/shoutrrr/pkg/types"
)

// formatMessage produces a plain-text message + title for an event.
// Shoutrrr wraps the text in a provider-specific payload (Slack
// attachment, Teams MessageCard, Pushover text, ...), so the raw
// message stays icon-free: each provider's formatter picks its own
// severity icon / theme colour. The title is passed to Shoutrrr's
// TitleKey param, which most providers honour for scanability.
func formatMessage(ev eventdetect.Event) (text, title string) {
	switch ev.Kind {
	case eventdetect.KindNodeOffline:
		return fmt.Sprintf("Node %s is offline", ev.Subject), "ProxmoxVue: node offline"
	case eventdetect.KindVMStopped:
		return fmt.Sprintf("VM %s stopped on %v", ev.Subject, ev.Detail["node"]), "ProxmoxVue: VM stopped"
	case eventdetect.KindBackupFailed:
		return fmt.Sprintf("Backup of %s failed (%v)", ev.Subject, ev.Detail["exit_status"]), "ProxmoxVue: backup failed"
	}
	return fmt.Sprintf("Unknown event: %s", ev.Kind), "ProxmoxVue"
}

// sendShoutrrr delivers text+title to a Shoutrrr URL. CreateSender does
// the provider-specific URL parse; ServiceRouter.Send returns one error
// per service — with a single URL that is at most one, which we flatten.
func sendShoutrrr(rawURL, text, title string) error {
	sender, err := shoutrrr.CreateSender(rawURL)
	if err != nil {
		return fmt.Errorf("create sender: %w", err)
	}
	params := types.Params{"title": title}
	for _, e := range sender.Send(text, &params) {
		if e != nil {
			return e
		}
	}
	return nil
}
