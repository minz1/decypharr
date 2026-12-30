package replay_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/realdebrid"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/core/usenet"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/core/usenet/verdict"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
	pkgusenet "github.com/sirrobot01/decypharr/pkg/usenet"
)

const (
	nzbPartSize              = 8 << 10
	nzbWaitLimit             = 15 * time.Second
	nzbBudget                = 400 * time.Millisecond
	outboxPollStep           = 10 * time.Millisecond
	sabArticlesMissingLabel  = "Download failed - Not on your server(s) - "
	sabMissingFragment       = "not on your server(s)"
	sabCompletedStatus       = "Completed"
	sabFailedStatus          = "Failed"
	reasonAmbiguousSegments  = "the release content was rejected: Show.S01E01.mkv (the NZB numbers its segments ambiguously)"
	reasonNoVerdictBlocklist = "no verdict authorizes a blocklist"
	mobiMagicOffset          = 60
	yencOverheadDivisor      = 32
	yencOverheadFixed        = 128
	nntpConnsPerProvider     = 4
)

type sabHistorySlot struct {
	Status      string `json:"status"`
	Name        string `json:"name"`
	NzoID       string `json:"nzo_id"`
	Category    string `json:"category"`
	FailMessage string `json:"fail_message"`
	Bytes       int64  `json:"bytes"`
	Storage     string `json:"storage"`
}

func (s *stack) sabHistorySlot(nzoID string) (sabHistorySlot, bool) {
	s.tb.Helper()
	var reply struct {
		History struct {
			Slots []sabHistorySlot `json:"slots"`
		} `json:"history"`
	}
	body := s.sabGet(url.Values{"mode": {"history"}})
	if err := json.Unmarshal(body, &reply); err != nil {
		s.tb.Fatalf("sabnzbd history = %s: %v", body, err)
	}
	for _, slot := range reply.History.Slots {
		if slot.NzoID == nzoID {
			return slot, true
		}
	}
	return sabHistorySlot{}, false
}

// waitMoved waits for done using the runtime's OnMove notification channel without sleeping.
func (s *stack) waitMoved(what string, done func() bool) {
	s.tb.Helper()
	timer := time.NewTimer(nzbWaitLimit)
	defer timer.Stop()
	for {
		ch := s.moves.next()
		if done() {
			return
		}
		select {
		case <-ch:
		case <-timer.C:
			s.tb.Fatalf("%s did not happen within %s\n%s", what, nzbWaitLimit, s.logs)
		case <-s.tb.Context().Done():
			s.tb.Fatalf("%s cancelled: %v", what, s.tb.Context().Err())
		}
	}
}

func (s *stack) waitOutbox(what string, done func() bool) {
	s.tb.Helper()
	timer := time.NewTimer(nzbWaitLimit)
	defer timer.Stop()
	ticker := time.NewTicker(outboxPollStep)
	defer ticker.Stop()
	for {
		if done() {
			return
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			s.tb.Fatalf("%s did not happen within %s\n%s", what, nzbWaitLimit, s.logs)
		case <-s.tb.Context().Done():
			s.tb.Fatalf("%s cancelled: %v", what, s.tb.Context().Err())
		}
	}
}

type nntpProviderSpec struct {
	backbone string
	reply    func(command, messageID string) string
	onReply  func(command, messageID, line string)
}

type nntpRig struct {
	stack      *stack
	servers    []*nntpd.Server
	manifests  *meta.Store
	prodUsenet *pkgusenet.Usenet
}

// prodUsenetDownloader mirrors pkg/service/runtime.go's articleDownloader using the real pkg/usenet.Usenet.
type prodUsenetDownloader struct {
	usenet *pkgusenet.Usenet
}

func (d prodUsenetDownloader) Download(ctx context.Context, req runtime.DownloadRequest, into io.Writer) error {
	if req.NZBMetaID == "" {
		return errors.New("the release has no manifest")
	}
	return d.usenet.Download(ctx, pkgusenet.Source{
		MetaID: req.NZBMetaID,
		FileID: req.File.ID,
		Files: []store.LibraryFileSnapshot{{
			ID:        req.File.ID,
			Name:      req.File.Name,
			RelPath:   req.File.RelPath,
			SizeBytes: req.File.SizeBytes,
		}},
	}, into, nil)
}

func newNNTPRig(tb testing.TB, budget time.Duration, specs ...nntpProviderSpec) *nntpRig {
	tb.Helper()
	servers := make([]*nntpd.Server, 0, len(specs))
	providers := make([]config.UsenetProvider, 0, len(specs))
	for _, spec := range specs {
		srv, srvErr := nntpd.New(nntpd.Config{Reply: spec.reply, OnReply: spec.onReply})
		if srvErr != nil {
			tb.Fatal(srvErr)
		}
		tb.Cleanup(srv.Close)
		host, port := srv.Addr()
		servers = append(servers, srv)
		providers = append(providers, config.UsenetProvider{
			Host: host, Port: port, Backbone: spec.backbone, MaxConnections: nntpConnsPerProvider,
		})
	}
	metaDir := filepath.Join(tb.TempDir(), "nzb-meta")
	manifests, err := meta.Open(metaDir)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = manifests.Close() })

	root := task.NewRoot(tb.Context(), "replay-nntp", zerolog.Nop())
	tb.Cleanup(func() {
		root.Close()
		<-root.Done()
	})
	prodUsenet, err := pkgusenet.New(
		root.Child("usenet"),
		&config.Config{
			Usenet: config.Usenet{
				Providers:                providers,
				ProcessingMaxConnections: nntpConnsPerProvider,
			},
		},
		manifests,
		logger.NewJSONFactory("error", io.Discard),
	)
	if err != nil {
		tb.Fatal(err)
	}
	articles := usenet.NewNNTPArticles(prodUsenet.Client())
	pipeline, err := usenet.NewPipeline(articles, manifests, usenet.Config{
		Budget: budget, Connections: nntpConnsPerProvider,
	})
	if err != nil {
		tb.Fatal(err)
	}

	s := newStack(tb)
	tb.Cleanup(s.close)
	s.adjust = func(cfg *runtime.Config) {
		cfg.Usenet = pipeline
		cfg.Manifests = manifests
		cfg.UsenetDownloader = prodUsenetDownloader{usenet: prodUsenet}
		cfg.UsenetRules = func(grab.Admission) usenet.Rules {
			return usenet.Rules{Allowed: []string{"mkv", "pdf", "epub", "mobi", "azw3"}}
		}
		rd, rdErr := realdebrid.New(provider.Config{
			Name: rdName, AccountID: rdAccount, APIKey: rdKey, BaseURL: rdBase, HTTP: s.net.client(),
		})
		if rdErr != nil {
			tb.Fatal(rdErr)
		}
		prober, proberErr := runtime.NewProber(runtime.ProberConfig{
			Providers: []provider.Client{rd}, Manifests: manifests, Articles: articles,
		})
		if proberErr != nil {
			tb.Fatal(proberErr)
		}
		cfg.Prober = prober
	}
	return &nntpRig{stack: s, servers: servers, manifests: manifests, prodUsenet: prodUsenet}
}

type nzbFileSpec struct {
	name    string
	data    []byte
	numbers []int
	ids     []string
}

type nzbBuilder struct {
	prefix string
	files  []nzbFileSpec
}

func (b *nzbBuilder) add(name string, data []byte, numbers []int) nzbFileSpec {
	parts := slices.Collect(slices.Chunk(data, nzbPartSize))
	idx := len(b.files) + 1
	ids := make([]string, len(parts))
	nums := numbers
	if len(nums) == 0 {
		nums = make([]int, len(parts))
		for i := range parts {
			nums[i] = i + 1
		}
	}
	for i := range parts {
		ids[i] = fmt.Sprintf("%s-f%d-p%d@replay.test", b.prefix, idx, i+1)
	}
	spec := nzbFileSpec{name: name, data: data, numbers: nums, ids: ids}
	b.files = append(b.files, spec)
	return spec
}

func (b *nzbBuilder) publish(servers ...*nntpd.Server) {
	for _, file := range b.files {
		publishFile(file, servers...)
	}
}

func publishFile(file nzbFileSpec, servers ...*nntpd.Server) {
	parts := slices.Collect(slices.Chunk(file.data, nzbPartSize))
	var offset int64
	for i, part := range parts {
		encoded := nntpd.Encode(part, file.name, i+1, int64(len(file.data)), offset)
		for _, srv := range servers {
			srv.AddArticle("<"+file.ids[i]+">", encoded)
		}
		offset += int64(len(part))
	}
}

func (b *nzbBuilder) document() []byte {
	var out strings.Builder
	out.WriteString(`<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">`)
	for i, file := range b.files {
		parts := slices.Collect(slices.Chunk(file.data, nzbPartSize))
		subject := fmt.Sprintf(`[%d/%d] - "%s" yEnc (1/%d)`, i+1, len(b.files), file.name, len(parts))
		fmt.Fprintf(&out, `<file poster="p@test" date="1700000000" subject="%s">`, html.EscapeString(subject))
		out.WriteString(`<groups><group>alt.binaries.test</group></groups><segments>`)
		for j, part := range parts {
			encodedBytes := len(part) + len(part)/yencOverheadDivisor + yencOverheadFixed
			fmt.Fprintf(&out, `<segment bytes="%d" number="%d">%s</segment>`,
				encodedBytes, file.numbers[j], file.ids[j])
		}
		out.WriteString(`</segments></file>`)
	}
	out.WriteString(`</nzb>`)
	return []byte(out.String())
}

// buildValidEPUB builds a real valid ZIP archive with EPUB structure spanning multiple segments.
func buildValidEPUB(tb testing.TB, standardMimetype bool) []byte {
	tb.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if standardMimetype {
		header := &zip.FileHeader{Name: "mimetype", Method: zip.Store}
		w, err := zw.CreateHeader(header)
		if err != nil {
			tb.Fatal(err)
		}
		if _, err = io.WriteString(w, "application/epub+zip"); err != nil {
			tb.Fatal(err)
		}
	}
	entries := []struct {
		name string
		body string
	}{
		{
			name: "META-INF/container.xml",
			body: `<?xml version="1.0"?><container version="1.0">` +
				`<rootfiles><rootfile full-path="OEBPS/content.opf" ` +
				`media-type="application/oebps-package+xml"/></rootfiles></container>`,
		},
		{
			name: "OEBPS/content.opf",
			body: `<?xml version="1.0"?><package version="3.0"><metadata><dc:title>Synthetic Novel</dc:title></metadata></package>`,
		},
		{
			name: "OEBPS/chapter1.xhtml",
			body: "<html><body>" +
				strings.Repeat("Chapter one synthetic prose for replay validation. ", 400) +
				"</body></html>",
		},
	}
	for _, entry := range entries {
		var (
			w   io.Writer
			err error
		)
		if standardMimetype {
			w, err = zw.CreateHeader(&zip.FileHeader{Name: entry.name, Method: zip.Store})
		} else {
			w, err = zw.Create(entry.name)
		}
		if err != nil {
			tb.Fatal(err)
		}
		if _, err = io.WriteString(w, entry.body); err != nil {
			tb.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		tb.Fatal(err)
	}
	data := buf.Bytes()
	verifyZIP(tb, data)
	return data
}

func verifyZIP(tb testing.TB, data []byte) {
	tb.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		tb.Fatalf("not a valid ZIP archive: %v", err)
	}
	if len(zr.File) < 3 {
		tb.Fatalf("ZIP archive has %d entries, want at least 3", len(zr.File))
	}
}

// headerFixture returns a multi-segment payload carrying a minimal file-type header/signature prefix.
func headerFixture(prefix string, total int) []byte {
	out := make([]byte, total)
	copy(out, prefix)
	for i := len(prefix); i < len(out); i++ {
		out[i] = byte('A' + i%26)
	}
	return out
}

// mobiHeaderFixture returns a minimal BOOKMOBI signature fixture (not a full PalmDB container).
func mobiHeaderFixture(total int) []byte {
	out := headerFixture("SyntheticBookHeader", total)
	copy(out[mobiMagicOffset:], "BOOKMOBI")
	return out
}

func TestBookNZBsAndMixedFilesStayIntact(t *testing.T) {
	t.Parallel()
	rig := newNNTPRig(t, 0, nntpProviderSpec{backbone: "primary"})
	s := rig.stack
	s.start()

	// EPUB fixtures are valid ZIP archives; PDF/MOBI/AZW3 use minimal header/signature fixtures.
	standardEPUB := buildValidEPUB(t, true)
	genericZIPBook := buildValidEPUB(t, false)
	pdfFixture := headerFixture("%PDF-1.7\n", 2*nzbPartSize+123)
	mobiFixture := mobiHeaderFixture(nzbPartSize + 511)
	azw3Fixture := mobiHeaderFixture(nzbPartSize + 777)

	bookCases := []struct {
		key      string
		nzbName  string
		fileName string
		data     []byte
		isZIP    bool
	}{
		{"epub-std", "Author.Synthetic.Novel.nzb", "Author.Synthetic.Novel.epub", standardEPUB, true},
		{"epub-zip", "Author.Deflated.Novel.nzb", "Author.Deflated.Novel.epub", genericZIPBook, true},
		{"pdf", "Author.Manual.nzb", "Author.Manual.pdf", pdfFixture, false},
		{"mobi", "Author.Pocket.nzb", "Author.Pocket.mobi", mobiFixture, false},
		{"azw3", "Author.Kindle.nzb", "Author.Kindle.azw3", azw3Fixture, false},
	}

	for _, tc := range bookCases {
		builder := &nzbBuilder{prefix: tc.key}
		builder.add(tc.fileName, tc.data, nil)
		builder.publish(rig.servers...)
		nzoID := s.sabAdd(tc.nzbName, booksCategory, builder.document())
		s.waitMoved("book "+tc.key+" completes", func() bool {
			held, found := s.grab(nzoID)
			return found && held.State.Phase == grab.PhaseComplete
		})
		assertBookPublished(t, rig, nzoID, tc.fileName, tc.data, tc.isZIP)
	}

	mkvFixture := headerFixture("\x1a\x45\xdf\xa3", 2*nzbPartSize+333)
	companionPDFFixture := headerFixture("%PDF-1.7\n", nzbPartSize+222)
	mixed := &nzbBuilder{prefix: "mixed"}
	mixed.add("Movie.mkv", mkvFixture, nil)
	mixed.add("Movie.pdf", companionPDFFixture, nil)
	mixed.publish(rig.servers...)

	mixedID := s.sabAdd("Movie.2026.Pack.nzb", tvCategory, mixed.document())
	s.waitMoved("mixed release completes", func() bool {
		held, found := s.grab(mixedID)
		return found && held.State.Phase == grab.PhaseComplete
	})
	assertMixedPublished(t, rig, mixedID, map[string][]byte{
		"Movie.mkv": mkvFixture,
		"Movie.pdf": companionPDFFixture,
	})
	s.noBlocklists()
}

func assertBookPublished(
	t *testing.T, rig *nntpRig, nzoID, wantFile string, wantData []byte, wantZIP bool,
) {
	t.Helper()
	s := rig.stack
	slot, found := s.sabHistorySlot(nzoID)
	if !found || slot.Status != sabCompletedStatus || slot.FailMessage != "" {
		t.Fatalf("SAB history for %s = %+v (found %t), want Completed with no fail_message",
			nzoID, slot, found)
	}
	held, found := s.grab(nzoID)
	if !found || held.State.NZBMetaID == "" {
		t.Fatalf("grab %s = %+v (found %t), want NZBMetaID", nzoID, held.State, found)
	}
	item, found := s.item(nzoID)
	if !found || len(item.Files) != 1 || item.Files[0].Name != wantFile ||
		item.Files[0].SizeBytes != int64(len(wantData)) {
		t.Fatalf("SQLite library item for %s = %+v (found %t), want 1 file %q (%d bytes)",
			nzoID, item, found, wantFile, len(wantData))
	}
	manifest, err := rig.manifests.Read(held.State.NZBMetaID)
	if err != nil {
		t.Fatalf("read .meta manifest %s: %v", held.State.NZBMetaID, err)
	}
	if len(manifest.Files) != 1 || manifest.Files[0].Name != wantFile ||
		manifest.Files[0].Type != meta.TypeMedia || manifest.Files[0].Size != int64(len(wantData)) {
		t.Fatalf(".meta manifest for %s = %+v, want 1 media file %q (%d bytes)",
			nzoID, manifest.Files, wantFile, len(wantData))
	}
	dir := s.grabDir(booksCategory, nzoID)
	written := files(t, dir)
	if !slices.Equal(written, []string{wantFile}) {
		t.Fatalf("books output dir wrote %q, want single intact file %q", written, wantFile)
	}
	gotBytes, err := os.ReadFile(filepath.Join(dir, wantFile))
	if err != nil {
		t.Fatalf("read downloaded book %s: %v", wantFile, err)
	}
	if !bytes.Equal(gotBytes, wantData) {
		t.Fatalf("downloaded %s has %d bytes and differs from posted content (%d bytes)",
			wantFile, len(gotBytes), len(wantData))
	}
	if wantZIP {
		verifyZIP(t, gotBytes)
	}
}

func assertMixedPublished(t *testing.T, rig *nntpRig, nzoID string, wantData map[string][]byte) {
	t.Helper()
	s := rig.stack
	slot, found := s.sabHistorySlot(nzoID)
	if !found || slot.Status != sabCompletedStatus || slot.FailMessage != "" {
		t.Fatalf("SAB history for mixed %s = %+v (found %t), want Completed", nzoID, slot, found)
	}
	held, _ := s.grab(nzoID)
	item, found := s.item(nzoID)
	if !found || len(item.Files) != len(wantData) {
		t.Fatalf("SQLite library item for mixed %s = %+v (found %t), want %d distinct files",
			nzoID, item, found, len(wantData))
	}
	filesByName := make(map[string]store.LibraryFileSnapshot, len(item.Files))
	for _, file := range item.Files {
		want, ok := wantData[file.Name]
		if !ok || file.SizeBytes != int64(len(want)) {
			t.Errorf("SQLite library file %q has %d bytes, want %d (known %t)",
				file.Name, file.SizeBytes, len(want), ok)
			continue
		}
		filesByName[file.Name] = file
	}
	manifest, err := rig.manifests.Read(held.State.NZBMetaID)
	if err != nil {
		t.Fatalf("read mixed .meta manifest %s: %v", held.State.NZBMetaID, err)
	}
	if len(manifest.Files) != len(wantData) {
		t.Fatalf("mixed .meta manifest has %d files, want %d: %+v", len(manifest.Files), len(wantData), manifest.Files)
	}
	for _, file := range manifest.Files {
		want, ok := wantData[file.Name]
		if !ok || file.Size != int64(len(want)) || file.Type != meta.TypeMedia {
			t.Errorf("manifest file %+v does not match expected plain file (%d bytes)", file, len(want))
		}
	}
	assertMixedSymlinksAndPayloads(t, rig, held.State.NZBMetaID, item, filesByName, wantData)
}

func assertMixedSymlinksAndPayloads(
	t *testing.T,
	rig *nntpRig,
	metaID string,
	item store.LibraryItemSnapshot,
	filesByName map[string]store.LibraryFileSnapshot,
	wantData map[string][]byte,
) {
	t.Helper()
	dir := rig.stack.grabDir(tvCategory, item.ID)
	linked := files(t, dir)
	if len(linked) != len(wantData) {
		t.Fatalf("tv output dir linked %q, want %d separate symlinks", linked, len(wantData))
	}
	for name, expectedBytes := range wantData {
		if !slices.Contains(linked, name) {
			t.Errorf("tv output dir %q is missing %q", linked, name)
			continue
		}
		linkPath := filepath.Join(dir, name)
		info, statErr := os.Lstat(linkPath)
		if statErr != nil || info.Mode()&fs.ModeSymlink == 0 {
			t.Errorf("%s is not a symlink (info=%v, err=%v)", linkPath, info, statErr)
			continue
		}
		target, readErr := os.Readlink(linkPath)
		wantTarget := filepath.Join(item.MountPath, name)
		if readErr != nil || target != wantTarget ||
			!strings.HasPrefix(target, rig.stack.mount+string(filepath.Separator)) {
			t.Errorf("%s symlink target = %q (err=%v), want %q below mount %q",
				name, target, readErr, wantTarget, rig.stack.mount)
		}
		libFile := filesByName[name]
		var downloaded bytes.Buffer
		dlErr := rig.prodUsenet.Download(t.Context(), pkgusenet.Source{
			MetaID: metaID,
			FileID: libFile.ID,
			Files:  []store.LibraryFileSnapshot{libFile},
		}, &downloaded, nil)
		if dlErr != nil || !bytes.Equal(downloaded.Bytes(), expectedBytes) {
			t.Errorf("production usenet download for %s got %d bytes (err=%v), want %d exact bytes",
				name, downloaded.Len(), dlErr, len(expectedBytes))
		}
	}
}

func TestContentRejectionAuthorizesArrFailWhileBudgetTimeoutStaysPlain(t *testing.T) {
	t.Parallel()
	t.Run("ambiguous segment numbering 1 1 3", testContentRejectedAmbiguousNumbering)
	t.Run("compressed archive", testContentRejectedCompressedArchive)
	t.Run("no eligible release files", testContentRejectedNoEligibleFiles)
	t.Run("probe budget timeout", testBudgetTimeoutStaysPlainFailure)
}

func testContentRejectedAmbiguousNumbering(t *testing.T) {
	t.Parallel()
	rig := newNNTPRig(t, 0,
		nntpProviderSpec{backbone: "backbone-a"},
		nntpProviderSpec{backbone: "backbone-b"},
	)
	builder := &nzbBuilder{prefix: "ambig"}
	builder.add("Show.S01E01.mkv", headerFixture("\x1a\x45\xdf\xa3", 3*nzbPartSize), []int{1, 1, 3})
	// Deliberately publish nothing to fake NNTP so every provider answers 430; ambiguity must still
	// report VerdictContentRejected (never ArticlesMissing).
	nzoID := submitAndWaitNZBFailed(t, rig.stack, "Show.S01E01.Ambiguous.nzb", builder.document())
	assertContentRejectedSABFailure(t, rig, nzoID, reasonAmbiguousSegments)
}

func testContentRejectedCompressedArchive(t *testing.T) {
	t.Parallel()
	rig := newNNTPRig(t, 0, nntpProviderSpec{backbone: "backbone-a"})
	builder := &nzbBuilder{prefix: "deflated"}
	builder.add("Show.S01E01.zip", makeDeflatedZIP(t, "Show.S01E01.mkv"), nil)
	builder.publish(rig.servers...)
	nzoID := submitAndWaitNZBFailed(t, rig.stack, "Show.S01E01.Compressed.nzb", builder.document())
	assertContentRejectedSABFailure(t, rig, nzoID, "")
}

func testContentRejectedNoEligibleFiles(t *testing.T) {
	t.Parallel()
	rig := newNNTPRig(t, 0, nntpProviderSpec{backbone: "backbone-a"})
	builder := &nzbBuilder{prefix: "nfo-only"}
	builder.add("readme.nfo", []byte("release notes only"), nil)
	builder.publish(rig.servers...)
	nzoID := submitAndWaitNZBFailed(t, rig.stack, "Show.S01E01.NFOOnly.nzb", builder.document())
	assertContentRejectedSABFailure(t, rig, nzoID, verdict.ReasonNothingLeft)
}

func testBudgetTimeoutStaysPlainFailure(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	stalledHit := make(chan struct{})
	var hitOnce sync.Once

	builder := &nzbBuilder{prefix: "timeout"}
	builder.add("Show.S01E01.mkv", headerFixture("\x1a\x45\xdf\xa3", 2*nzbPartSize), nil)
	stalled := builder.add("Show.S01E02.mkv", headerFixture("\x1a\x45\xdf\xa3", 2*nzbPartSize), nil)

	stallOnSecond := func(command, msgID string) string {
		if command != "STAT" && command != "BODY" {
			return ""
		}
		for _, id := range stalled.ids {
			if strings.Contains(msgID, id) {
				hitOnce.Do(func() { close(stalledHit) })
				<-release
				return ""
			}
		}
		return ""
	}
	rig := newNNTPRig(t, nzbBudget,
		nntpProviderSpec{backbone: "backbone-a", reply: stallOnSecond},
		nntpProviderSpec{backbone: "backbone-b", reply: stallOnSecond},
	)
	// Register release cleanup AFTER newNNTPRig so LIFO cleanup unblocks handlers before srv.Close().
	t.Cleanup(func() { close(release) })
	s := rig.stack
	s.limits.UsenetAttempts = 1
	s.start()

	const expectedID = "grab-1"
	s.arr.grabbed(expectedID)
	nzoID := s.sabAdd("Show.S01.BudgetTimeout.nzb", tvCategory, builder.document())
	if nzoID != expectedID {
		t.Fatalf("sabAdd nzoID = %q, want %q", nzoID, expectedID)
	}
	waitSignal(t, "stalled NNTP request reaches fake server", nzbWaitLimit, stalledHit)
	s.waitMoved("budget-timed-out NZB fails", func() bool {
		held, found := s.grab(nzoID)
		return found && held.State.Phase == grab.PhaseFailed
	})
	assertPlainSABFailure(t, rig, nzoID, verdict.ReasonBudgetExpired)
}

func makeDeflatedZIP(t *testing.T, name string) []byte {
	t.Helper()
	var compressed bytes.Buffer
	zw := zip.NewWriter(&compressed)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
	if err != nil {
		t.Fatalf("create deflated zip header: %v", err)
	}
	if _, err = w.Write(headerFixture("\x1a\x45\xdf\xa3", 2*nzbPartSize)); err != nil {
		t.Fatalf("write deflated zip payload: %v", err)
	}
	if err = zw.Close(); err != nil {
		t.Fatalf("close deflated zip: %v", err)
	}
	return compressed.Bytes()
}

func submitAndWaitNZBFailed(t *testing.T, s *stack, nzbName string, doc []byte) string {
	t.Helper()
	s.start()
	const expectedID = "grab-1"
	s.arr.grabbed(expectedID)
	nzoID := s.sabAdd(nzbName, tvCategory, doc)
	if nzoID != expectedID {
		t.Fatalf("sabAdd nzoID = %q, want %q", nzoID, expectedID)
	}
	s.waitMoved(nzbName+" fails", func() bool {
		held, found := s.grab(nzoID)
		return found && held.State.Phase == grab.PhaseFailed
	})
	return nzoID
}

func assertContentRejectedSABFailure(t *testing.T, rig *nntpRig, nzoID, wantReason string) {
	t.Helper()
	s := rig.stack
	assertFailedGrabVerdict(t, rig, nzoID, outcome.VerdictContentRejected, wantReason)
	assertNonMissingSABHistory(t, s, nzoID, wantReason)
	s.waitOutbox("arr_fail intent delivers for "+nzoID, func() bool {
		for _, intent := range s.intents(grab.IntentArrFail) {
			if intent.Intent.GrabID == nzoID && intent.State == store.IntentDone {
				return true
			}
		}
		return false
	})
	if failed := s.arr.allFailed(); failed[nzoID] != 1 {
		t.Errorf("Sonarr failed = %v, want %q delivered once on VerdictContentRejected", failed, nzoID)
	}
}

func assertFailedGrabVerdict(
	t *testing.T, rig *nntpRig, nzoID string, wantKind outcome.VerdictKind, wantReason string,
) {
	t.Helper()
	s := rig.stack
	held, found := s.grab(nzoID)
	if !found || held.State.Phase != grab.PhaseFailed {
		t.Fatalf("grab %s = %+v (found %t), want failed", nzoID, held.State, found)
	}
	if held.State.FailureVerdict.Kind() != wantKind {
		t.Errorf("grab %s verdict = %s, want %s", nzoID, held.State.FailureVerdict, wantKind)
	}
	if wantReason != "" && held.State.FailureReason != wantReason {
		t.Errorf("grab %s failure_reason = %q, want %q", nzoID, held.State.FailureReason, wantReason)
	}
	if _, exists := s.item(nzoID); exists {
		t.Errorf("failed grab %s published a library item", nzoID)
	}
	if exists, err := rig.manifests.Exists(nzoID); err != nil || exists {
		t.Errorf("failed grab %s left a .meta manifest (exists=%t, err=%v)", nzoID, exists, err)
	}
}

func assertNonMissingSABHistory(t *testing.T, s *stack, nzoID, wantReason string) {
	t.Helper()
	slot, found := s.sabHistorySlot(nzoID)
	if !found || slot.Status != sabFailedStatus {
		t.Fatalf("SAB history for %s = %+v (found %t), want Failed", nzoID, slot, found)
	}
	if wantReason != "" && slot.FailMessage != wantReason {
		t.Errorf("SAB history fail_message = %q, want %q", slot.FailMessage, wantReason)
	}
	if wantReason == "" && slot.FailMessage == "" {
		t.Errorf("SAB history fail_message is empty for %s", nzoID)
	}
	if strings.HasPrefix(slot.FailMessage, sabArticlesMissingLabel) ||
		strings.Contains(strings.ToLower(slot.FailMessage), sabMissingFragment) {
		t.Errorf("SAB history fail_message %q must not carry the ArticlesMissing blocklist prefix", slot.FailMessage)
	}
}

func assertPlainSABFailure(t *testing.T, rig *nntpRig, nzoID, wantReason string) {
	t.Helper()
	s := rig.stack
	held, found := s.grab(nzoID)
	if !found || held.State.Phase != grab.PhaseFailed {
		t.Fatalf("grab %s = %+v (found %t), want failed", nzoID, held.State, found)
	}
	if held.State.FailureVerdict.Kind() != outcome.VerdictNone {
		t.Errorf("grab %s verdict = %s, want plain failure (VerdictNone)", nzoID, held.State.FailureVerdict)
	}
	if wantReason != "" && held.State.FailureReason != wantReason {
		t.Errorf("grab %s failure_reason = %q, want %q", nzoID, held.State.FailureReason, wantReason)
	}
	slot, found := s.sabHistorySlot(nzoID)
	if !found || slot.Status != sabFailedStatus {
		t.Fatalf("SAB history for %s = %+v (found %t), want Failed", nzoID, slot, found)
	}
	if wantReason != "" {
		if slot.FailMessage != wantReason {
			t.Errorf("SAB history fail_message = %q, want %q", slot.FailMessage, wantReason)
		}
	} else if slot.FailMessage == "" {
		t.Errorf("SAB history fail_message is empty for %s", nzoID)
	}
	if strings.HasPrefix(slot.FailMessage, sabArticlesMissingLabel) ||
		strings.Contains(strings.ToLower(slot.FailMessage), sabMissingFragment) {
		t.Errorf("SAB history fail_message %q must not carry the ArticlesMissing blocklist prefix", slot.FailMessage)
	}
	if _, exists := s.item(nzoID); exists {
		t.Errorf("failed grab %s published a library item", nzoID)
	}
	if exists, err := rig.manifests.Exists(nzoID); err != nil || exists {
		t.Errorf("failed grab %s left a .meta manifest (exists=%t, err=%v)", nzoID, exists, err)
	}
	assertArrFailSuppressed(t, s, nzoID)
}

func assertArrFailSuppressed(t *testing.T, s *stack, nzoID string) {
	t.Helper()
	var settled []store.OutboxIntent
	s.waitOutbox("arr_fail intent settles for "+nzoID, func() bool {
		all := s.intents(grab.IntentArrFail)
		settled = nil
		for _, intent := range all {
			if intent.Intent.GrabID != nzoID {
				continue
			}
			if intent.State == store.IntentPending || intent.State == store.IntentRunning {
				return false
			}
			settled = append(settled, intent)
		}
		return len(settled) > 0
	})
	if len(settled) != 1 || settled[0].State != store.IntentCancelled {
		t.Errorf("arr_fail intents for %s = %+v, want 1 cancelled intent", nzoID, settled)
	} else if settled[0].LastError != reasonNoVerdictBlocklist {
		t.Errorf("arr_fail cancel reason for %s = %q, want %q",
			nzoID, settled[0].LastError, reasonNoVerdictBlocklist)
	}
	if failed := s.arr.allFailed(); len(failed) > 0 {
		t.Errorf("Sonarr was told %v failed on a plain NZB failure", failed)
	}
}

func containsAnyID(msgID string, ids []string) bool {
	for _, id := range ids {
		if strings.Contains(msgID, id) {
			return true
		}
	}
	return false
}

func fixedWireReply(ids []string, reply string) func(command, msgID string) string {
	return func(command, msgID string) string {
		if (command == "STAT" || command == "BODY") && containsAnyID(msgID, ids) {
			return reply
		}
		return ""
	}
}

type wireReplyLog struct {
	mu      sync.Mutex
	replies map[string][]string
}

func newWireReplyLog() *wireReplyLog {
	return &wireReplyLog{replies: map[string][]string{}}
}

func (l *wireReplyLog) record(command, msgID, line string) {
	if command != "STAT" && command != "BODY" {
		return
	}
	id := strings.Trim(msgID, "<>")
	l.mu.Lock()
	l.replies[id] = append(l.replies[id], line)
	l.mu.Unlock()
}

func (l *wireReplyLog) has(id, want string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Contains(l.replies[strings.Trim(id, "<>")], want)
}

func (l *wireReplyLog) snapshot() map[string][]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string][]string, len(l.replies))
	for k, v := range l.replies {
		out[k] = slices.Clone(v)
	}
	return out
}

func hasSharedArticleReplies(ids []string, a *wireReplyLog, wantA string, b *wireReplyLog, wantB string) bool {
	for _, id := range ids {
		if a.has(id, wantA) && b.has(id, wantB) {
			return true
		}
	}
	return false
}

func TestDeadNZBOnAllProvidersEmitsArticlesMissingBlocklistPrefix(t *testing.T) {
	t.Parallel()
	t.Run("all backbones return wire 430", runDeadNZBAllBackbones430)
	t.Run("one backbone 430 and one transient error withholds blocklist prefix", runDeadNZBOneBackboneTransient)
}

func runDeadNZBAllBackbones430(t *testing.T) {
	t.Parallel()
	builder := &nzbBuilder{prefix: "dead"}
	// Filtered service file is present, while the post-filter video file is 430 on every provider.
	nfo := builder.add("Show.S01E01.nfo", []byte("release notes"), nil)
	video := builder.add("Show.S01E01.mkv", headerFixture("\x1a\x45\xdf\xa3", 2*nzbPartSize), nil)

	const reply430 = "430 no such article"
	logA, logB := newWireReplyLog(), newWireReplyLog()
	rig := newNNTPRig(
		t,
		0,
		nntpProviderSpec{
			backbone: "backbone-a",
			reply:    fixedWireReply(video.ids, reply430),
			onReply:  logA.record,
		},
		nntpProviderSpec{
			backbone: "backbone-b",
			reply:    fixedWireReply(video.ids, reply430),
			onReply:  logB.record,
		},
	)
	s := rig.stack
	s.start()
	publishFile(nfo, rig.servers...)

	nzoID := s.sabAdd("Show.S01E01.Dead.nzb", tvCategory, builder.document())
	s.waitMoved("dead NZB fails", func() bool {
		held, found := s.grab(nzoID)
		return found && held.State.Phase == grab.PhaseFailed
	})

	if !hasSharedArticleReplies(video.ids, logA, reply430, logB, reply430) {
		t.Errorf("no shared video article flushed %q on both backbones (a=%v, b=%v)",
			reply430, logA.snapshot(), logB.snapshot())
	}
	held, found := s.grab(nzoID)
	if !found || held.State.FailureVerdict.Kind() != outcome.VerdictArticlesMissing {
		t.Fatalf("grab %s verdict = %s (found %t), want ArticlesMissing",
			nzoID, held.State.FailureVerdict, found)
	}
	slot, found := s.sabHistorySlot(nzoID)
	if !found || slot.Status != sabFailedStatus {
		t.Fatalf("SAB history for %s = %+v (found %t), want Failed", nzoID, slot, found)
	}
	if !strings.HasPrefix(slot.FailMessage, sabArticlesMissingLabel) {
		t.Errorf("SAB history fail_message = %q, want prefix %q", slot.FailMessage, sabArticlesMissingLabel)
	}
	if _, exists := s.item(nzoID); exists {
		t.Errorf("dead NZB %s published a library item", nzoID)
	}
	if exists, err := rig.manifests.Exists(nzoID); err != nil || exists {
		t.Errorf("dead NZB %s left a .meta manifest (exists=%t, err=%v)", nzoID, exists, err)
	}
}

func runDeadNZBOneBackboneTransient(t *testing.T) {
	t.Parallel()
	builder := &nzbBuilder{prefix: "partial"}
	nfo := builder.add("Show.S01E02.nfo", []byte("release notes"), nil)
	video := builder.add("Show.S01E02.mkv", headerFixture("\x1a\x45\xdf\xa3", 2*nzbPartSize), nil)

	const (
		reply430 = "430 no such article"
		reply503 = "503 temporary maintenance"
	)
	logA, logB := newWireReplyLog(), newWireReplyLog()
	rig := newNNTPRig(
		t,
		0,
		nntpProviderSpec{
			backbone: "backbone-a",
			reply:    fixedWireReply(video.ids, reply430),
			onReply:  logA.record,
		},
		nntpProviderSpec{
			backbone: "backbone-b",
			reply:    fixedWireReply(video.ids, reply503),
			onReply:  logB.record,
		},
	)
	s := rig.stack
	s.limits.UsenetAttempts = 1
	s.start()
	publishFile(nfo, rig.servers...)

	const expectedID = "grab-1"
	s.arr.grabbed(expectedID)
	nzoID := s.sabAdd("Show.S01E02.Transient.nzb", tvCategory, builder.document())
	if nzoID != expectedID {
		t.Fatalf("sabAdd nzoID = %q, want %q", nzoID, expectedID)
	}
	s.waitMoved("one-backbone transient NZB fails", func() bool {
		held, found := s.grab(nzoID)
		return found && held.State.Phase == grab.PhaseFailed
	})

	if !hasSharedArticleReplies(video.ids, logA, reply430, logB, reply503) {
		t.Errorf("no shared video article flushed %q on backbone-a and %q on backbone-b (a=%v, b=%v)",
			reply430, reply503, logA.snapshot(), logB.snapshot())
	}
	assertPlainSABFailure(t, rig, nzoID, "")
}
