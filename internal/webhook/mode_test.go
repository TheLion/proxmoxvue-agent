package webhook

import "testing"

func TestMode_DetectsHTTPSAsGeneric(t *testing.T) {
	for _, u := range []string{"https://apprise.local/notify", "http://localhost:8000/x"} {
		if got := DetectMode(u); got != ModeGeneric {
			t.Errorf("DetectMode(%q) = %v, want ModeGeneric", u, got)
		}
	}
}

func TestMode_DetectsSlackAsShoutrrr(t *testing.T) {
	if got := DetectMode("slack://hook:token@webhook"); got != ModeShoutrrr {
		t.Errorf("DetectMode(slack://...) = %v, want ModeShoutrrr", got)
	}
}

func TestMode_DetectsTeamsAsShoutrrr(t *testing.T) {
	if got := DetectMode("teams://group@tenant/altId/owner"); got != ModeShoutrrr {
		t.Errorf("DetectMode(teams://...) = %v, want ModeShoutrrr", got)
	}
}

func TestMode_DetectsUnknownSchemeAsUnknown(t *testing.T) {
	for _, u := range []string{"ftp://host/file", "notascheme", "ssh://host"} {
		if got := DetectMode(u); got != ModeUnknown {
			t.Errorf("DetectMode(%q) = %v, want ModeUnknown", u, got)
		}
	}
}
