package replay_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/api/qbit"
	"github.com/sirrobot01/decypharr/internal/core/api/sabnzbd"
	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/realdebrid"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const (
	tvCategory    = "tv"
	booksCategory = "books"
	sonarrProfile = "sonarr"
	booksProfile  = "bindery"
	apiUser       = "admin"
	apiPassword   = "replay-password"
	apiToken      = "replay-token"
	sonarrKeyEnv  = "SONARR_KEY"
	step          = 5 * time.Second
	cdnAddress    = "93.184.216.34"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// journal remembers every phase each grab entered, as the runtime reports its moves.
type journal struct {
	mu      sync.Mutex
	phases  map[string][]grab.Phase
	changed chan struct{}
}

func (j *journal) moved(_, to grab.State) {
	j.mu.Lock()
	j.phases[to.ID] = append(j.phases[to.ID], to.Phase)
	if j.changed != nil {
		close(j.changed)
		j.changed = make(chan struct{})
	}
	j.mu.Unlock()
}

func (j *journal) next() <-chan struct{} {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.changed == nil {
		j.changed = make(chan struct{})
	}
	return j.changed
}

func (j *journal) visited(grabID string, phase grab.Phase) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Contains(j.phases[grabID], phase)
}

// qbitTorrent is the part of a qBittorrent torrents/info row an Arr reads.
type qbitTorrent struct {
	Hash        string `json:"hash"`
	Name        string `json:"name"`
	State       string `json:"state"`
	Category    string `json:"category"`
	SavePath    string `json:"save_path"`
	ContentPath string `json:"content_path"`
}

// stack is one Decypharr process: the real store, runtime and client APIs, wired to fake servers.
type stack struct {
	tb        testing.TB
	dir       string
	db        string
	downloads string
	mount     string
	staging   string
	net       *network
	rd        *debrid
	arr       *sonarr
	logs      *syncBuffer
	moves     *journal
	profiles  profile.Registry
	timing    runtime.Timing
	limits    runtime.Limits
	breaker   outbox.BreakerConfig
	adjust    func(config *runtime.Config)
	ids       atomic.Int64

	store   *store.Store
	runtime *runtime.Runtime
	qbit    http.Handler
	sab     http.Handler
	halt    func()
}

func defaultProfiles(tb testing.TB, uncached bool) profile.Registry {
	tb.Helper()
	registry, err := profile.NewRegistry([]profile.Profile{
		{
			Name:             sonarrProfile,
			Category:         tvCategory,
			DownloadAction:   profile.ActionSymlink,
			DownloadUncached: uncached,
			Arr: &profile.ArrConfig{
				Type: profile.ArrSonarr, Host: arrURL, APIKeyEnv: sonarrKeyEnv, AutoFailBadReleases: true,
			},
		},
		{Name: booksProfile, Category: booksCategory, DownloadAction: profile.ActionDownload},
	})
	if err != nil {
		tb.Fatal(err)
	}
	return registry
}

func newStack(tb testing.TB) *stack {
	tb.Helper()
	dir := tb.TempDir()
	s := &stack{
		tb: tb, dir: dir, db: filepath.Join(dir, "decypharr.db"), downloads: filepath.Join(dir, "downloads"),
		mount: filepath.Join(dir, "mount", "__all__"), staging: filepath.Join(dir, "staging"),
		net: newNetwork(), rd: newDebrid(), arr: newSonarr(), logs: &syncBuffer{},
		moves: &journal{phases: map[string][]grab.Phase{}}, profiles: defaultProfiles(tb, true),
	}
	s.net.serve(rdHost, s.rd)
	s.net.serve(cdnHost, s.rd)
	s.net.serve(arrHost, s.arr)
	return s
}

// replay runs body against a started stack inside a synctest bubble, so every wait is on a virtual clock.
func replay(t *testing.T, setup func(s *stack), body func(t *testing.T, s *stack)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		s := newStack(t)
		defer s.close()
		if setup != nil {
			setup(s)
		}
		s.start()
		settle()
		body(t, s)
	})
}

func (s *stack) newID() string { return "grab-" + strconv.FormatInt(s.ids.Add(1), 10) }

func (s *stack) downloader() runtime.HTTPDownloader {
	return runtime.NewHTTPDownloader(
		runtime.WithResolver(func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr(cdnAddress)}, nil
		}),
		runtime.WithDialer(func(ctx context.Context, network, _ string) (net.Conn, error) {
			return s.net.dial(ctx, network, cdnHost)
		}),
		runtime.WithLocalAddrs(func() ([]netip.Addr, error) { return nil, nil }),
	)
}

func (s *stack) config(held *store.Store) runtime.Config {
	s.tb.Helper()
	rd, err := realdebrid.New(provider.Config{
		Name: rdName, AccountID: rdAccount, APIKey: rdKey, BaseURL: rdBase, HTTP: s.net.client(),
	})
	if err != nil {
		s.tb.Fatal(err)
	}
	logger := zerolog.New(s.logs).With().Timestamp().Logger()
	client, err := arr.NewClient(arr.Config{
		Name: sonarrProfile, Type: profile.ArrSonarr, Host: arrURL, APIKey: arrKey, HTTP: s.net.client(),
		Logger: logger,
	})
	if err != nil {
		s.tb.Fatal(err)
	}
	prober, err := runtime.NewProber(runtime.ProberConfig{Providers: []provider.Client{rd}})
	if err != nil {
		s.tb.Fatal(err)
	}
	return runtime.Config{
		Store: held, Profiles: s.profiles, DownloadRoot: s.downloads, MountRoot: s.mount,
		Stager: api.NewFileStager(s.staging), Providers: []provider.Client{rd},
		Arrs: map[string]outbox.ArrClient{sonarrProfile: client},
		StreamURL: func(itemID string, file store.LibraryFile) string {
			return "http://decypharr.test/strm/" + itemID + "/" + file.ID
		},
		LinkDownloader: s.downloader(), Prober: prober,
		Outbox: runtime.OutboxConfig{Breaker: s.breaker}, Timing: s.timing, Limits: s.limits,
		OnMove: s.moves.moved, NewID: s.newID, Logger: logger,
		CommandLogger: slog.New(slog.NewJSONHandler(s.logs, nil)),
	}
}

// start opens the database file and starts a fresh runtime and fresh client APIs on it, as a process start does.
func (s *stack) start() {
	s.tb.Helper()
	held, err := store.Open(s.tb.Context(), s.db)
	if err != nil {
		s.tb.Fatal(err)
	}
	config := s.config(held)
	if s.adjust != nil {
		s.adjust(&config)
	}
	s.tb.Cleanup(s.stop)
	built, err := runtime.New(config)
	if err != nil {
		_ = held.Close()
		s.tb.Fatal(err)
	}
	s.store, s.runtime = held, built
	s.serveAPIs()
	ctx, cancel := context.WithCancel(s.tb.Context())
	var running sync.WaitGroup
	running.Go(func() {
		if runErr := built.Run(ctx); runErr != nil {
			s.tb.Errorf("Run = %v", runErr)
		}
	})
	s.halt = func() {
		cancel()
		running.Wait()
	}
}

func (s *stack) serveAPIs() {
	s.tb.Helper()
	keys := func(name string) string {
		if name == sonarrKeyEnv {
			return arrKey
		}
		return ""
	}
	gate, err := api.NewGate(api.StaticVerifier{Username: apiUser, Password: apiPassword, Token: apiToken},
		s.profiles, keys)
	if err != nil {
		s.tb.Fatal(err)
	}
	sessions, err := api.NewSessions([]byte("replay-sessions"), 0, nil)
	if err != nil {
		s.tb.Fatal(err)
	}
	logger := slog.New(slog.NewJSONHandler(s.logs, nil))
	if s.qbit, err = qbit.New(qbit.Config{
		Reader: s.store, Commander: s.runtime.Commander(), Profiles: s.profiles, Gate: gate, Sessions: sessions,
		DownloadRoot: s.downloads, Logger: logger,
	}); err != nil {
		s.tb.Fatal(err)
	}
	if s.sab, err = sabnzbd.New(sabnzbd.Config{
		Reader: s.store, Commander: s.runtime.Commander(), Profiles: s.profiles, Gate: gate,
		DownloadRoot: s.downloads, Logger: logger,
	}); err != nil {
		s.tb.Fatal(err)
	}
}

// stop stops the runtime and closes the database, as a process exit does.
func (s *stack) stop() {
	if s.halt != nil {
		s.halt()
		s.halt = nil
	}
	if s.store != nil {
		if err := s.store.Close(); err != nil {
			s.tb.Errorf("close the store: %v", err)
		}
	}
	s.store, s.runtime, s.qbit, s.sab = nil, nil, nil, nil
}

func (s *stack) restart() {
	s.tb.Helper()
	s.stop()
	s.start()
}

func (s *stack) close() {
	s.stop()
	s.net.close()
}

// settle lets every goroutine of the bubble run until it waits, then lets a second of virtual time pass.
func settle() {
	synctest.Wait()
	<-time.After(time.Second)
	synctest.Wait()
}

// await moves the virtual clock in steps until done holds, and fails the test once limit has passed.
func (s *stack) await(what string, limit time.Duration, done func() bool) {
	s.tb.Helper()
	deadline := time.Now().Add(limit)
	for {
		synctest.Wait()
		if done() {
			return
		}
		if !time.Now().Before(deadline) {
			s.tb.Fatalf("%s did not happen within %s\n%s", what, limit, s.logs)
		}
		<-time.After(step)
	}
}

// pass lets d of virtual time go by.
func pass(d time.Duration) {
	<-time.After(d)
	synctest.Wait()
}

func magnet(hash, name string) string {
	return "magnet:?xt=urn:btih:" + hash + "&dn=" + url.QueryEscape(name)
}

func (s *stack) call(
	handler http.Handler, method, target string, body io.Reader, kind string,
) *httptest.ResponseRecorder {
	s.tb.Helper()
	request := httptest.NewRequestWithContext(s.tb.Context(), method, target, body)
	request.Header.Set("Authorization", "Bearer "+apiToken)
	if kind != "" {
		request.Header.Set("Content-Type", kind)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func (s *stack) qbitPost(target string, form url.Values) *httptest.ResponseRecorder {
	s.tb.Helper()
	return s.call(s.qbit, http.MethodPost, "/api/v2/"+target, strings.NewReader(form.Encode()),
		"application/x-www-form-urlencoded")
}

// submit hands a magnet to the qBittorrent API the way an Arr does: Sonarr records the grab first.
func (s *stack) submit(hash, name, category string) {
	s.tb.Helper()
	if category == tvCategory {
		s.arr.grabbed(hash)
	}
	got := s.qbitPost("torrents/add", url.Values{"urls": {magnet(hash, name)}, "category": {category}})
	if got.Code != http.StatusOK {
		s.tb.Fatalf("qbit add %s: %d %s", name, got.Code, got.Body)
	}
}

func (s *stack) remove(hash string) {
	s.tb.Helper()
	got := s.qbitPost("torrents/delete", url.Values{"hashes": {hash}, "deleteFiles": {"true"}})
	if got.Code != http.StatusOK {
		s.tb.Fatalf("qbit delete %s: %d %s", hash, got.Code, got.Body)
	}
}

func (s *stack) listed() []qbitTorrent {
	s.tb.Helper()
	got := s.call(s.qbit, http.MethodGet, "/api/v2/torrents/info", nil, "")
	if got.Code != http.StatusOK {
		s.tb.Fatalf("qbit info: %d %s", got.Code, got.Body)
	}
	var out []qbitTorrent
	if err := json.Unmarshal(got.Body.Bytes(), &out); err != nil {
		s.tb.Fatalf("qbit info: %v in %s", err, got.Body)
	}
	return out
}

func (s *stack) listing(hash string) (qbitTorrent, bool) {
	s.tb.Helper()
	for _, row := range s.listed() {
		if strings.EqualFold(row.Hash, hash) {
			return row, true
		}
	}
	return qbitTorrent{}, false
}

func (s *stack) sabGet(query url.Values) []byte {
	s.tb.Helper()
	query.Set("apikey", apiToken)
	query.Set("output", "json")
	got := s.call(s.sab, http.MethodGet, "/api?"+query.Encode(), nil, "")
	if got.Code != http.StatusOK {
		s.tb.Fatalf("sabnzbd %s: %d %s", query.Get("mode"), got.Code, got.Body)
	}
	return got.Body.Bytes()
}

// sabAdd uploads an NZB through mode=addfile the way an Arr does and returns its nzo id.
func (s *stack) sabAdd(filename, category string, document []byte) string {
	s.tb.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("name", filename)
	if err == nil {
		_, err = part.Write(document)
	}
	if err == nil {
		err = writer.Close()
	}
	if err != nil {
		s.tb.Fatal(err)
	}
	query := url.Values{"mode": {"addfile"}, "cat": {category}, "apikey": {apiToken}, "output": {"json"}}
	got := s.call(s.sab, http.MethodPost, "/api?"+query.Encode(), &body, writer.FormDataContentType())
	var added struct {
		Status bool     `json:"status"`
		NzoIDs []string `json:"nzo_ids"`
		Error  string   `json:"error"`
	}
	if err = json.Unmarshal(got.Body.Bytes(), &added); err != nil || !added.Status || len(added.NzoIDs) != 1 {
		s.tb.Fatalf("sabnzbd addfile %s: %d %s", filename, got.Code, got.Body)
	}
	return added.NzoIDs[0]
}

func (s *stack) grabOf(hash string) store.GrabSnapshot {
	s.tb.Helper()
	held, err := s.store.FindGrabsByLookupKey(s.tb.Context(), strings.ToLower(hash))
	if err != nil || len(held) == 0 {
		s.tb.Fatalf("no grab holds %s: %v\n%s", hash, err, s.logs)
	}
	return slices.MaxFunc(held, func(a, b store.GrabSnapshot) int {
		return a.State.CreatedAt.Compare(b.State.CreatedAt)
	})
}

func (s *stack) grab(id string) (store.GrabSnapshot, bool) {
	s.tb.Helper()
	held, found, err := s.store.GetGrab(s.tb.Context(), id)
	if err != nil {
		s.tb.Fatal(err)
	}
	return held, found
}

func (s *stack) phaseOf(hash string) grab.Phase { return s.grabOf(hash).State.Phase }

func (s *stack) intents(kinds ...grab.IntentKind) []store.OutboxIntent {
	s.tb.Helper()
	held, err := s.store.ListIntents(s.tb.Context(), store.OutboxFilter{Kinds: kinds})
	if err != nil {
		s.tb.Fatal(err)
	}
	return held
}

func (s *stack) item(id string) (store.LibraryItemSnapshot, bool) {
	s.tb.Helper()
	item, found, err := s.store.GetLibraryItem(s.tb.Context(), strings.ToLower(id))
	if err != nil {
		s.tb.Fatal(err)
	}
	return item, found
}

// files lists the regular files and symlinks below dir, relative to it.
func files(tb testing.TB, dir string) []string {
	tb.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(at string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative, err := filepath.Rel(dir, at)
		out = append(out, relative)
		return err
	})
	if err != nil {
		tb.Fatal(err)
	}
	return out
}

// noDeletes fails the test if the fake Real-Debrid received any DELETE.
func (s *stack) noDeletes() {
	s.tb.Helper()
	if deleted := s.rd.deleted(); len(deleted) > 0 {
		s.tb.Errorf("Real-Debrid was asked to delete %q\n%s", deleted, s.logs)
	}
}

// noBlocklists fails the test if the database owes or owed any Arr fail.
func (s *stack) noBlocklists() {
	s.tb.Helper()
	if owed := s.intents(grab.IntentArrFail); len(owed) > 0 {
		s.tb.Errorf("the outbox holds %d arr_fail intents: %+v", len(owed), owed)
	}
	if failed := s.arr.allFailed(); len(failed) > 0 {
		s.tb.Errorf("Sonarr was told %v failed", failed)
	}
}
