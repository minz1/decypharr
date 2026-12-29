package notifications

import (
	"context"

	"github.com/sirrobot01/decypharr/internal/config"
)

// Event represents a notification event to be dispatched.
type Event struct {
	// Type is the event type (e.g., download_complete, repair_failed)
	Type config.NotificationEvent

	// Status indicates the outcome (success, error, warning, pending)
	Status string

	// Release is the release this event is about (optional)
	Release *Release

	// Message is the human-readable notification message
	Message string

	// Error is the error that occurred, if any
	Error error
}

type Release struct {
	Hash        string
	Name        string
	Category    string
	Provider    string
	ContentPath string
}

// Notifier is the interface for sending notifications.
type Notifier interface {
	// Send dispatches the notification event; ctx bounds the delivery.
	Send(ctx context.Context, event Event) error

	// Name returns the name of this notifier
	Name() string
}
