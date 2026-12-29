package arr_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/arr"
)

func TestParseWebhook(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		payload string
		want    arr.WebhookEvent
	}{
		"sonarr grab": {
			`{"eventType":"Grab","instanceName":"Sonarr","downloadId":"ABC","episodes":[{"id":4},{"id":5}]}`,
			arr.WebhookEvent{
				Kind: arr.WebhookGrab, EventType: "Grab", Instance: "Sonarr", DownloadID: "ABC", MediaIDs: []int{4, 5},
			},
		},
		"sonarr import": {
			`{"eventType":"Download","downloadId":"ABC","isUpgrade":true,"episodes":[{"id":4}],
				"episodeFile":{"id":7,"path":"/tv/a.mkv","relativePath":"a.mkv","sourcePath":"/dl/a.mkv"}}`,
			arr.WebhookEvent{
				Kind: arr.WebhookImport, EventType: "Download", DownloadID: "ABC", MediaIDs: []int{4}, Upgrade: true,
				Files: []arr.WebhookFile{{ID: 7, Path: "/tv/a.mkv", RelativePath: "a.mkv", SourcePath: "/dl/a.mkv"}},
			},
		},
		"sonarr import complete": {
			`{"eventType":"Download","downloadId":"ABC","episodes":[{"id":4},{"id":4}],
				"episodeFiles":[{"id":7},{"id":8}],"sourcePath":"/dl","destinationPath":"/tv"}`,
			arr.WebhookEvent{
				Kind: arr.WebhookImportComplete, EventType: "Download", DownloadID: "ABC", MediaIDs: []int{4},
				Files: []arr.WebhookFile{{ID: 7}, {ID: 8}}, SourcePath: "/dl", DestinationPath: "/tv",
			},
		},
		"radarr import": {
			`{"eventType":"Download","movie":{"id":2},"movieFile":{"id":9},"downloadId":"DEF"}`,
			arr.WebhookEvent{
				Kind: arr.WebhookImport, EventType: "Download", DownloadID: "DEF", MediaIDs: []int{2},
				Files: []arr.WebhookFile{{ID: 9}},
			},
		},
		"lidarr import": {
			`{"eventType":"Download","albums":[{"id":3}],"trackFiles":[{"id":1}]}`,
			arr.WebhookEvent{
				Kind: arr.WebhookImport, EventType: "Download", MediaIDs: []int{3},
				Files: []arr.WebhookFile{{ID: 1}},
			},
		},
		"readarr import": {
			`{"eventType":"Download","book":{"id":6},"bookFiles":[{"id":2}]}`,
			arr.WebhookEvent{
				Kind: arr.WebhookImport, EventType: "Download", MediaIDs: []int{6},
				Files: []arr.WebhookFile{{ID: 2}},
			},
		},
		"health": {
			`{"eventType":"Health","level":"warning","type":"DownloadClientCheck","message":"down"}`,
			arr.WebhookEvent{
				Kind: arr.WebhookHealth, EventType: "Health",
				Health: arr.HealthIssue{Level: "warning", Type: "DownloadClientCheck", Message: "down"},
			},
		},
		"health restored": {
			`{"eventType":"HealthRestored","type":"X"}`,
			arr.WebhookEvent{
				Kind: arr.WebhookHealth, EventType: "HealthRestored",
				Health: arr.HealthIssue{Type: "X", Restored: true},
			},
		},
		"test":  {`{"eventType":"Test"}`, arr.WebhookEvent{Kind: arr.WebhookTest, EventType: "Test"}},
		"other": {`{"eventType":"Rename"}`, arr.WebhookEvent{Kind: arr.WebhookIgnored, EventType: "Rename"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := arr.ParseWebhook([]byte(test.payload))
			if err != nil || !reflect.DeepEqual(got, test.want) {
				t.Errorf("ParseWebhook = %+v, %v; want %+v", got, err, test.want)
			}
		})
	}
}

func TestWebhookHandler(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		method, body string
		fail         error
		status       int
		delivered    int
	}{
		"post":        {http.MethodPost, `{"eventType":"Test"}`, nil, http.StatusOK, 1},
		"put":         {http.MethodPut, `{"eventType":"Test"}`, nil, http.StatusOK, 1},
		"get":         {http.MethodGet, "", nil, http.StatusMethodNotAllowed, 0},
		"not json":    {http.MethodPost, `{`, nil, http.StatusBadRequest, 0},
		"no event":    {http.MethodPost, `{}`, nil, http.StatusBadRequest, 0},
		"too large":   {http.MethodPost, strings.Repeat("x", 5<<20), nil, http.StatusRequestEntityTooLarge, 0},
		"sink failed": {http.MethodPost, `{"eventType":"Test"}`, errors.New("x"), http.StatusInternalServerError, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			delivered := 0
			handler := arr.NewWebhookHandler(func(context.Context, arr.WebhookEvent) error {
				delivered++
				return test.fail
			}, zerolog.Nop())
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder,
				httptest.NewRequestWithContext(t.Context(), test.method, "/hook", strings.NewReader(test.body)))
			if recorder.Code != test.status || delivered != test.delivered {
				t.Errorf("status = %d, delivered = %d", recorder.Code, delivered)
			}
		})
	}
}
