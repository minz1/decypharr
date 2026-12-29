package notifications

import (
	"testing"

	"github.com/sirrobot01/decypharr/internal/config"
)

func TestDiscordHeaderNamesTheReacquireEvent(t *testing.T) {
	t.Parallel()
	got := (&DiscordNotifier{}).getHeader(config.EventRepairBreaker)
	if want := "[Decypharr] Repair Held: provider outage suspected"; got != want {
		t.Fatalf("getHeader() = %q, want %q", got, want)
	}
}

func TestDiscordHeaderTitleCasesUnknownEvents(t *testing.T) {
	t.Parallel()
	got := (&DiscordNotifier{}).getHeader(config.NotificationEvent("download_started"))
	if want := "[Decypharr] Download Started"; got != want {
		t.Fatalf("getHeader() = %q, want %q", got, want)
	}
}
