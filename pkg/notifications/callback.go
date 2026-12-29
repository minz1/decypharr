package notifications

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// CallbackPayload represents the HTTP callback payload.
type CallbackPayload struct {
	Hash        string `json:"hash,omitempty"`
	Name        string `json:"name,omitempty"`
	Status      string `json:"status"`
	Event       string `json:"event"`
	Category    string `json:"category,omitempty"`
	Debrid      string `json:"debrid,omitempty"`
	ContentPath string `json:"content_path,omitempty"`
	Error       string `json:"error,omitempty"`
	Message     string `json:"message,omitempty"`
}

// CallbackNotifier sends HTTP callbacks to a configured URL.
type CallbackNotifier struct {
	callbackURL string
	client      *http.Client
}

// NewCallback creates a new callback notifier with the specified URL.
func NewCallback(callbackURL string, client *http.Client) *CallbackNotifier {
	return &CallbackNotifier{
		callbackURL: callbackURL,
		client:      client,
	}
}

// Name returns the name of this notifier.
func (c *CallbackNotifier) Name() string {
	return "callback"
}

// Send dispatches the notification via HTTP POST.
func (c *CallbackNotifier) Send(ctx context.Context, event Event) error {
	if c.callbackURL == "" {
		return nil
	}

	payload := CallbackPayload{
		Status:  event.Status,
		Event:   string(event.Type),
		Message: event.Message,
	}

	if event.Release != nil {
		payload.Hash = event.Release.Hash
		payload.Name = event.Release.Name
		payload.Category = event.Release.Category
		payload.Debrid = event.Release.Provider
		payload.ContentPath = event.Release.ContentPath
	}

	if event.Error != nil {
		payload.Error = event.Error.Error()
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return permanent(fmt.Errorf("failed to marshal callback payload: %w", err))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.callbackURL, bytes.NewReader(body))
	if err != nil {
		return permanent(fmt.Errorf("failed to create callback request: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return sendError("callback request", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("callback: %w", newStatusError(resp, time.Now()))
	}

	return nil
}
