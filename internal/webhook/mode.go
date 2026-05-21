// Package webhook delivers eventdetect.Events to user-configured
// notification targets. Two modes run side by side, routed on the URL
// scheme: Shoutrrr-mode for native providers (slack://, teams://, ...)
// and generic-mode for http(s):// endpoints that receive a JSON payload.
package webhook

import "net/url"

// Mode is the delivery path selected for a webhook URL.
type Mode int

const (
	ModeUnknown  Mode = iota
	ModeGeneric       // http(s):// — agent POSTs a JSON payload itself
	ModeShoutrrr      // slack://, teams://, pushover://, ... via Shoutrrr
)

// shoutrrrSchemes is the explicit set of provider schemes we support.
// Keeping it explicit (rather than "anything Shoutrrr can parse") means
// a scheme Shoutrrr adds in a future release needs a deliberate update
// here — no silent acceptance of an untested delivery path.
var shoutrrrSchemes = map[string]bool{
	"slack": true, "teams": true, "discord": true, "mattermost": true,
	"rocketchat": true, "pushover": true, "ntfy": true, "matrix": true,
	"telegram": true, "gotify": true, "opsgenie": true, "smtp": true,
	"zulip": true, "bark": true, "join": true, "pushbullet": true,
	"ifttt": true, "googlechat": true, "generic": true, "logger": true,
}

// DetectMode classifies a webhook URL by its scheme. An unparseable URL
// or an unrecognised scheme yields ModeUnknown; config validation
// rejects those before they ever reach the dispatcher.
func DetectMode(rawURL string) Mode {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" {
		return ModeUnknown
	}
	switch u.Scheme {
	case "http", "https":
		return ModeGeneric
	}
	if shoutrrrSchemes[u.Scheme] {
		return ModeShoutrrr
	}
	return ModeUnknown
}
