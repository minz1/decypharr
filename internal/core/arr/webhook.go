package arr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/rs/zerolog"
)

const maxWebhookBytes = 4 << 20

type WebhookKind uint8

const (
	WebhookIgnored WebhookKind = iota
	WebhookGrab
	WebhookImport
	WebhookImportComplete
	WebhookHealth
	WebhookTest
)

type WebhookFile struct {
	ID           int    `json:"id"`
	Path         string `json:"path"`
	RelativePath string `json:"relativePath"`
	SourcePath   string `json:"sourcePath"`
}

type HealthIssue struct {
	Level    string
	Type     string
	Message  string
	Restored bool
}

type WebhookEvent struct {
	Kind            WebhookKind
	EventType       string
	Instance        string
	DownloadID      string
	MediaIDs        []int
	Files           []WebhookFile
	SourcePath      string
	DestinationPath string
	Upgrade         bool
	Health          HealthIssue
}

type webhookMedia struct {
	ID int `json:"id"`
}

type webhookPayload struct {
	EventType       string         `json:"eventType"`
	InstanceName    string         `json:"instanceName"`
	DownloadID      string         `json:"downloadId"`
	Episodes        []webhookMedia `json:"episodes"`
	Movie           *webhookMedia  `json:"movie"`
	Album           *webhookMedia  `json:"album"`
	Albums          []webhookMedia `json:"albums"`
	Book            *webhookMedia  `json:"book"`
	Books           []webhookMedia `json:"books"`
	EpisodeFile     *WebhookFile   `json:"episodeFile"`
	EpisodeFiles    []WebhookFile  `json:"episodeFiles"`
	MovieFile       *WebhookFile   `json:"movieFile"`
	TrackFiles      []WebhookFile  `json:"trackFiles"`
	BookFile        *WebhookFile   `json:"bookFile"`
	BookFiles       []WebhookFile  `json:"bookFiles"`
	SourcePath      string         `json:"sourcePath"`
	DestinationPath string         `json:"destinationPath"`
	IsUpgrade       bool           `json:"isUpgrade"`
	Level           string         `json:"level"`
	Type            string         `json:"type"`
	Message         string         `json:"message"`
}

func ParseWebhook(data []byte) (WebhookEvent, error) {
	var payload webhookPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return WebhookEvent{}, fmt.Errorf("decode the webhook: %w", err)
	}
	if payload.EventType == "" {
		return WebhookEvent{}, errors.New("decode the webhook: no event type")
	}
	event := WebhookEvent{
		Kind: payload.kind(), EventType: payload.EventType, Instance: payload.InstanceName,
		DownloadID: payload.DownloadID, MediaIDs: payload.mediaIDs(), Files: payload.files(),
		SourcePath: payload.SourcePath, DestinationPath: payload.DestinationPath, Upgrade: payload.IsUpgrade,
	}
	if event.Kind == WebhookHealth {
		event.Health = HealthIssue{
			Level: payload.Level, Type: payload.Type, Message: payload.Message,
			Restored: strings.EqualFold(payload.EventType, "HealthRestored"),
		}
	}
	return event, nil
}

func (p webhookPayload) kind() WebhookKind {
	switch strings.ToLower(p.EventType) {
	case "grab":
		return WebhookGrab
	case "download":
		if len(p.EpisodeFiles) > 0 {
			return WebhookImportComplete
		}
		return WebhookImport
	case "importcomplete":
		return WebhookImportComplete
	case "health", "healthrestored":
		return WebhookHealth
	case "test":
		return WebhookTest
	}
	return WebhookIgnored
}

func (p webhookPayload) mediaIDs() []int {
	media := slices.Concat(p.Episodes, p.Albums, p.Books)
	for _, single := range []*webhookMedia{p.Movie, p.Album, p.Book} {
		if single != nil {
			media = append(media, *single)
		}
	}
	var ids []int
	seen := make(map[int]struct{}, len(media))
	for _, m := range media {
		if _, known := seen[m.ID]; m.ID > 0 && !known {
			seen[m.ID] = struct{}{}
			ids = append(ids, m.ID)
		}
	}
	return ids
}

func (p webhookPayload) files() []WebhookFile {
	files := slices.Concat(p.EpisodeFiles, p.TrackFiles, p.BookFiles)
	for _, single := range []*WebhookFile{p.EpisodeFile, p.MovieFile, p.BookFile} {
		if single != nil {
			files = append(files, *single)
		}
	}
	return files
}

func NewWebhookHandler(deliver func(context.Context, WebhookEvent) error, logger zerolog.Logger) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost && request.Method != http.MethodPut {
			writer.Header().Set("Allow", "POST, PUT")
			writer.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		data, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, maxWebhookBytes))
		if err != nil {
			status := http.StatusBadRequest
			if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
				status = http.StatusRequestEntityTooLarge
			}
			writer.WriteHeader(status)
			return
		}
		event, err := ParseWebhook(data)
		if err != nil {
			logger.Warn().Err(err).Msg("Rejected an arr webhook")
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		if err = deliver(request.Context(), event); err != nil {
			logger.Error().Err(err).Str("event_type", event.EventType).Str("download_id", event.DownloadID).
				Msg("Could not handle an arr webhook")
			writer.WriteHeader(http.StatusInternalServerError)
			return
		}
		writer.WriteHeader(http.StatusOK)
	})
}
