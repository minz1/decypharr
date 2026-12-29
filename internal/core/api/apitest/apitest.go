package apitest

import (
	"bytes"
	"context"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const (
	Root       = "/data/downloads"
	Username   = "admin"
	Password   = "hunter2"
	Token      = "global-token"
	SonarrHost = "http://sonarr:8989"
	SonarrKey  = "sonarr-key"
	RadarrHost = "http://radarr:7878"
	RadarrKey  = "radarr-key"
	epoch      = 1_700_000_000
	Hash       = "0123456789abcdef0123456789abcdef01234567"
	Magnet     = "magnet:?xt=urn:btih:" + Hash + "&dn=Show.S01E01&tr=udp%3A%2F%2Ftracker.example%3A80"
	NZB        = `<?xml version="1.0" encoding="iso-8859-1"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
 <file subject="one"><segments><segment bytes="1048576" number="1">a@b</segment>
 <segment bytes="1048576" number="2">c@d</segment></segments></file>
</nzb>`
)

func Registry(tb testing.TB) profile.Registry {
	tb.Helper()
	registry, err := profile.NewRegistry([]profile.Profile{
		{
			Name: "sonarr", Category: "tv", DownloadAction: profile.ActionSymlink, DownloadUncached: true,
			Arr: &profile.ArrConfig{Type: "sonarr", Host: SonarrHost, APIKeyEnv: "SONARR_KEY"},
		},
		{
			Name: "radarr", Category: "Movies", DownloadAction: profile.ActionSTRM,
			Arr: &profile.ArrConfig{Type: "radarr", Host: RadarrHost, APIKeyEnv: "RADARR_KEY"},
		},
		{Name: "books", Category: "books", DownloadAction: profile.ActionDownload},
	})
	if err != nil {
		tb.Fatalf("registry: %v", err)
	}
	return registry
}

func Gate(tb testing.TB, verifier api.Verifier) api.Gate {
	tb.Helper()
	keys := map[string]string{"SONARR_KEY": SonarrKey, "RADARR_KEY": RadarrKey}
	gate, err := api.NewGate(verifier, Registry(tb), func(name string) string { return keys[name] })
	if err != nil {
		tb.Fatalf("gate: %v", err)
	}
	return gate
}

func Verifier() api.StaticVerifier {
	return api.StaticVerifier{Username: Username, Password: Password, Token: Token}
}

type Rig struct {
	Store     *store.Store
	Commander *api.StoreCommander
	Profiles  profile.Registry
	StageDir  string
	Woken     *atomic.Int64
}

func NewRig(tb testing.TB) Rig {
	tb.Helper()
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		tb.Fatalf("store: %v", err)
	}
	tb.Cleanup(func() {
		if closeErr := db.Close(); closeErr != nil {
			tb.Errorf("close the store: %v", closeErr)
		}
	})
	rig := Rig{Store: db, Profiles: Registry(tb), StageDir: tb.TempDir(), Woken: new(atomic.Int64)}
	ids, ticks := new(atomic.Int64), new(atomic.Int64)
	rig.Commander, err = api.NewStoreCommander(api.CommanderConfig{
		Store: db, Profiles: rig.Profiles, DownloadRoot: Root, Stager: api.NewFileStager(rig.StageDir),
		Wake:  func(string) { rig.Woken.Add(1) },
		NewID: func() string { return "grab-" + strconv.FormatInt(ids.Add(1), 10) },
		Now:   func() time.Time { return time.Unix(epoch+ticks.Add(1), 0).UTC() },
	})
	if err != nil {
		tb.Fatalf("commander: %v", err)
	}
	return rig
}

func (r Rig) Snapshot(tb testing.TB, grabID string) store.GrabSnapshot {
	tb.Helper()
	snapshot, found, err := r.Store.GetGrab(context.Background(), grabID)
	if err != nil || !found {
		tb.Fatalf("grab %s: found %v, %v", grabID, found, err)
	}
	return snapshot
}

func (r Rig) Apply(tb testing.TB, grabID string, event grab.Event) {
	tb.Helper()
	held := r.Snapshot(tb, grabID).State
	next, intents, err := grab.Transition(held, event)
	if err != nil {
		tb.Fatalf("transition %s: %v", grabID, err)
	}
	_, err = r.Store.CommitTransition(context.Background(), store.CommitTransitionParams{
		From: held, Next: next, Intents: intents, At: next.UpdatedAt,
	})
	if err != nil {
		tb.Fatalf("commit %s: %v", grabID, err)
	}
}

func (r Rig) CleanupsOwed(tb testing.TB) []string {
	tb.Helper()
	intents, err := r.Store.ListIntents(context.Background(), store.OutboxFilter{
		Kinds: []grab.IntentKind{grab.IntentDirCleanup},
	})
	if err != nil {
		tb.Fatalf("intents: %v", err)
	}
	owed := make([]string, 0, len(intents))
	for _, owes := range intents {
		owed = append(owed, owes.Intent.GrabID)
	}
	return owed
}

func (r Rig) At(tb testing.TB, grabID string) time.Time {
	tb.Helper()
	return r.Snapshot(tb, grabID).State.UpdatedAt.Add(time.Second)
}

func (r Rig) FailNZB(tb testing.TB, grabID string, verdict outcome.ReleaseVerdict, reason string) {
	tb.Helper()
	r.Apply(tb, grabID, grab.UsenetFailed{Verdict: verdict, Reason: reason, At: r.At(tb, grabID)})
}

func (r Rig) CompleteNZB(tb testing.TB, grabID string) {
	tb.Helper()
	r.Apply(tb, grabID, grab.UsenetReady{NZBMetaID: "manifest", At: r.At(tb, grabID)})
	r.Apply(tb, grabID, grab.ActionCompleted{At: r.At(tb, grabID)})
}

func (r Rig) RejectTorrent(tb testing.TB, grabID, reason string) {
	tb.Helper()
	r.Apply(tb, grabID, grab.SubmitStarted{At: r.At(tb, grabID)})
	observed := outcome.ProviderRejected(outcome.PlacementContext{Provider: "realdebrid"}, reason)
	r.Apply(tb, grabID, grab.SubmitObserved{Observation: observed, At: r.At(tb, grabID)})
}

type Request struct {
	Method string
	Target string
	Header http.Header
	Form   url.Values
	Files  []api.Upload
}

func Do(tb testing.TB, handler http.Handler, request Request) *httptest.ResponseRecorder {
	tb.Helper()
	body, contentType := encode(tb, request)
	method := request.Method
	if method == "" {
		method = http.MethodGet
		if body != nil {
			method = http.MethodPost
		}
	}
	req := httptest.NewRequestWithContext(context.Background(), method, request.Target, body)
	maps.Copy(req.Header, request.Header)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder
}

func encode(tb testing.TB, request Request) (io.Reader, string) {
	tb.Helper()
	if len(request.Files) == 0 {
		if request.Form == nil {
			return nil, ""
		}
		return strings.NewReader(request.Form.Encode()), "application/x-www-form-urlencoded"
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for key, values := range request.Form {
		for _, value := range values {
			if err := writer.WriteField(key, value); err != nil {
				tb.Fatalf("field: %v", err)
			}
		}
	}
	for _, file := range request.Files {
		part, err := writer.CreateFormFile(file.Field, file.Filename)
		if err != nil {
			tb.Fatalf("file: %v", err)
		}
		if _, err = part.Write(file.Content); err != nil {
			tb.Fatalf("file: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		tb.Fatalf("form: %v", err)
	}
	return &body, writer.FormDataContentType()
}
