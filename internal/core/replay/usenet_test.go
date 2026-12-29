package replay_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
)

const (
	nzbPartSize             = 8 << 10
	nzbWaitLimit            = 15 * time.Second
	nzbBudget               = 80 * time.Millisecond
	sabArticlesMissingLabel = "Download failed - Not on your server(s) - "
	sabMissingFragment      = "not on your server(s)"
	sabCompletedStatus      = "Completed"
	sabFailedStatus         = "Failed"
	mobiMagicOffset         = 60
	yencOverheadDivisor     = 32
	yencOverheadFixed       = 128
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

type nntpProviderSpec struct {
	backbone string
	reply    func(command, messageID string) string
}

type nntpRig struct {
	stack     *stack
	servers   []*nntpd.Server
	manifests *meta.Store
	root      *task.Group
}

type nntpFileDownloader struct {
	manifests *meta.Store
	articles  usenet.Articles
}

func (d nntpFileDownloader) Download(ctx context.Context, req runtime.DownloadRequest, into io.Writer) error {
	manifest, err := d.manifests.Read(req.NZBMetaID)
	if err != nil {
		return err
	}
	matched := runtime.MatchManifest(manifest, []store.LibraryFileSnapshot{{
		ID: req.File.ID, Name: req.File.Name, RelPath: req.File.RelPath, SizeBytes: req.File.SizeBytes,
	}})
	file, found := matched[req.File.ID]
	if !found {
		return fmt.Errorf("file %s not in manifest %s", req.File.ID, req.NZBMetaID)
	}
	for _, seg := range file.Segments {
		article, _, fetchErr := d.articles.Fetch(ctx, seg.MessageID)
		if fetchErr != nil {
			return fetchErr
		}
		start := seg.SegmentDataStart
		end := start + seg.Bytes
		if start < 0 || end > int64(len(article.Data)) {
			return fmt.Errorf("segment %s out of range [%d:%d] for %d bytes",
				seg.MessageID, start, end, len(article.Data))
		}
		if _, writeErr := into.Write(article.Data[start:end]); writeErr != nil {
			return writeErr
		}
	}
	return nil
}

func newNNTPRig(tb testing.TB, budget time.Duration, specs ...nntpProviderSpec) *nntpRig {
	tb.Helper()
	s := newStack(tb)
	manifests, err := meta.Open(filepath.Join(s.dir, "nzb-meta"))
	if err != nil {
		tb.Fatal(err)
	}
	servers := make([]*nntpd.Server, 0, len(specs))
	providers := make([]config.UsenetProvider, 0, len(specs))
	for _, spec := range specs {
		srv, srvErr := nntpd.New(nntpd.Config{Reply: spec.reply})
		if srvErr != nil {
			tb.Fatal(srvErr)
		}
		host, port := srv.Addr()
		servers = append(servers, srv)
		providers = append(providers, config.UsenetProvider{
			Host: host, Port: port, Backbone: spec.backbone, MaxConnections: 4,
		})
	}
	root := task.NewRoot(tb.Context(), "replay-nntp", zerolog.Nop())
	client, err := nntp.NewClient(root.Child("nntp"), &config.Config{
		Usenet: config.Usenet{Providers: providers},
	}, zerolog.Nop())
	if err != nil {
		tb.Fatal(err)
	}
	articles := usenet.NewNNTPArticles(client)
	pipeline, err := usenet.NewPipeline(articles, manifests, usenet.Config{Budget: budget, Connections: 4})
	if err != nil {
		tb.Fatal(err)
	}
	s.adjust = func(cfg *runtime.Config) {
		cfg.Usenet = pipeline
		cfg.Manifests = manifests
		cfg.UsenetDownloader = nntpFileDownloader{manifests: manifests, articles: articles}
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
	return &nntpRig{stack: s, servers: servers, manifests: manifests, root: root}
}

func (r *nntpRig) close() {
	r.stack.close()
	r.root.Close()
	<-r.root.Done()
	_ = r.manifests.Close()
	for _, srv := range r.servers {
		srv.Close()
	}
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

// buildValidEPUB builds a real valid ZIP archive with EPUB structure and enough bytes to span multiple segments.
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

func syntheticPayload(prefix string, total int) []byte {
	out := make([]byte, total)
	copy(out, prefix)
	for i := len(prefix); i < len(out); i++ {
		out[i] = byte('A' + i%26)
	}
	return out
}

func syntheticMobi(total int) []byte {
	out := syntheticPayload("SyntheticBookHeader", total)
	copy(out[mobiMagicOffset:], "BOOKMOBI")
	return out
}

func TestBookNZBsAndMixedFilesStayIntact(t *testing.T) {
	t.Parallel()
	rig := newNNTPRig(t, 0, nntpProviderSpec{backbone: "primary"})
	defer rig.close()
	s := rig.stack
	s.start()

	standardEPUB := buildValidEPUB(t, true)
	genericZIPBook := buildValidEPUB(t, false)
	pdfBytes := syntheticPayload("%PDF-1.7\n", 2*nzbPartSize+123)
	mobiBytes := syntheticMobi(nzbPartSize + 511)
	azw3Bytes := syntheticMobi(nzbPartSize + 777)

	bookCases := []struct {
		key      string
		nzbName  string
		fileName string
		data     []byte
		isZIP    bool
	}{
		{"epub-std", "Author.Synthetic.Novel.nzb", "Author.Synthetic.Novel.epub", standardEPUB, true},
		{"epub-zip", "Author.Deflated.Novel.nzb", "Author.Deflated.Novel.epub", genericZIPBook, true},
		{"pdf", "Author.Manual.nzb", "Author.Manual.pdf", pdfBytes, false},
		{"mobi", "Author.Pocket.nzb", "Author.Pocket.mobi", mobiBytes, false},
		{"azw3", "Author.Kindle.nzb", "Author.Kindle.azw3", azw3Bytes, false},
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

	mkvBytes := syntheticPayload("\x1a\x45\xdf\xa3", 2*nzbPartSize+333)
	companionPDF := syntheticPayload("%PDF-1.7\n", nzbPartSize+222)
	mixed := &nzbBuilder{prefix: "mixed"}
	mixed.add("Movie.mkv", mkvBytes, nil)
	mixed.add("Movie.pdf", companionPDF, nil)
	mixed.publish(rig.servers...)

	mixedID := s.sabAdd("Movie.2026.Pack.nzb", tvCategory, mixed.document())
	s.waitMoved("mixed release completes", func() bool {
		held, found := s.grab(mixedID)
		return found && held.State.Phase == grab.PhaseComplete
	})
	assertMixedPublished(t, rig, mixedID, map[string]int64{
		"Movie.mkv": int64(len(mkvBytes)),
		"Movie.pdf": int64(len(companionPDF)),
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

func assertMixedPublished(t *testing.T, rig *nntpRig, nzoID string, wantSizes map[string]int64) {
	t.Helper()
	s := rig.stack
	slot, found := s.sabHistorySlot(nzoID)
	if !found || slot.Status != sabCompletedStatus || slot.FailMessage != "" {
		t.Fatalf("SAB history for mixed %s = %+v (found %t), want Completed", nzoID, slot, found)
	}
	held, _ := s.grab(nzoID)
	item, found := s.item(nzoID)
	if !found || len(item.Files) != len(wantSizes) {
		t.Fatalf("SQLite library item for mixed %s = %+v (found %t), want %d distinct files",
			nzoID, item, found, len(wantSizes))
	}
	for _, file := range item.Files {
		if want, ok := wantSizes[file.Name]; !ok || file.SizeBytes != want {
			t.Errorf("SQLite library file %q has %d bytes, want %d (known %t)",
				file.Name, file.SizeBytes, want, ok)
		}
	}
	manifest, err := rig.manifests.Read(held.State.NZBMetaID)
	if err != nil {
		t.Fatalf("read mixed .meta manifest %s: %v", held.State.NZBMetaID, err)
	}
	if len(manifest.Files) != len(wantSizes) {
		t.Fatalf("mixed .meta manifest has %d files, want %d: %+v", len(manifest.Files), len(wantSizes), manifest.Files)
	}
	for _, file := range manifest.Files {
		if want, ok := wantSizes[file.Name]; !ok || file.Size != want || file.Type != meta.TypeMedia {
			t.Errorf("manifest file %+v does not match expected plain file (%d bytes)", file, want)
		}
	}
	linked := files(t, s.grabDir(tvCategory, nzoID))
	if len(linked) != len(wantSizes) {
		t.Fatalf("tv output dir linked %q, want %d separate files", linked, len(wantSizes))
	}
	for name := range wantSizes {
		if !slices.Contains(linked, name) {
			t.Errorf("tv output dir %q is missing %q", linked, name)
		}
	}
}

func TestAmbiguousNumberingAndBudgetTimeoutFailPlainlyWithoutBlocklistPrefix(t *testing.T) {
	t.Parallel()
	t.Run("ambiguous segment numbering 1 1 3", func(t *testing.T) {
		t.Parallel()
		rig := newNNTPRig(t, 0,
			nntpProviderSpec{backbone: "backbone-a"},
			nntpProviderSpec{backbone: "backbone-b"},
		)
		defer rig.close()
		s := rig.stack
		s.start()

		builder := &nzbBuilder{prefix: "ambig"}
		builder.add("Show.S01E01.mkv", syntheticPayload("\x1a\x45\xdf\xa3", 3*nzbPartSize), []int{1, 1, 3})
		// Deliberately publish nothing to fake NNTP so every provider answers 430; ambiguity must still
		// withhold ArticlesMissing.
		nzoID := s.sabAdd("Show.S01E01.Ambiguous.nzb", tvCategory, builder.document())
		s.waitMoved("ambiguous NZB fails", func() bool {
			held, found := s.grab(nzoID)
			return found && held.State.Phase == grab.PhaseFailed
		})
		assertPlainSABFailure(t, rig, nzoID)
	})

	t.Run("probe budget timeout", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})

		builder := &nzbBuilder{prefix: "timeout"}
		builder.add("Show.S01E01.mkv", syntheticPayload("\x1a\x45\xdf\xa3", 2*nzbPartSize), nil)
		stalled := builder.add("Show.S01E02.mkv", syntheticPayload("\x1a\x45\xdf\xa3", 2*nzbPartSize), nil)

		stallOnSecond := func(_, msgID string) string {
			for _, id := range stalled.ids {
				if strings.Contains(msgID, id) {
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
		defer rig.close()
		defer close(release)
		s := rig.stack
		s.limits.UsenetAttempts = 1
		s.start()

		nzoID := s.sabAdd("Show.S01.BudgetTimeout.nzb", tvCategory, builder.document())
		s.waitMoved("budget-timed-out NZB fails", func() bool {
			held, found := s.grab(nzoID)
			return found && held.State.Phase == grab.PhaseFailed
		})
		assertPlainSABFailure(t, rig, nzoID)
	})
}

func assertPlainSABFailure(t *testing.T, rig *nntpRig, nzoID string) {
	t.Helper()
	s := rig.stack
	held, found := s.grab(nzoID)
	if !found || held.State.Phase != grab.PhaseFailed {
		t.Fatalf("grab %s = %+v (found %t), want failed", nzoID, held.State, found)
	}
	if held.State.FailureVerdict.Kind() != outcome.VerdictNone {
		t.Errorf("grab %s verdict = %s, want plain failure (VerdictNone)", nzoID, held.State.FailureVerdict)
	}
	slot, found := s.sabHistorySlot(nzoID)
	if !found || slot.Status != sabFailedStatus {
		t.Fatalf("SAB history for %s = %+v (found %t), want Failed", nzoID, slot, found)
	}
	if slot.FailMessage == "" {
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
	if failed := s.arr.allFailed(); len(failed) > 0 {
		t.Errorf("Sonarr was told %v failed on a plain NZB failure", failed)
	}
}

func TestDeadNZBOnAllProvidersEmitsArticlesMissingBlocklistPrefix(t *testing.T) {
	t.Parallel()
	rig := newNNTPRig(t, 0,
		nntpProviderSpec{backbone: "backbone-a"},
		nntpProviderSpec{backbone: "backbone-b"},
	)
	defer rig.close()
	s := rig.stack
	s.start()

	builder := &nzbBuilder{prefix: "dead"}
	// Filtered service file is present, while the post-filter video file is 430 on every provider.
	nfo := builder.add("Show.S01E01.nfo", []byte("release notes"), nil)
	builder.add("Show.S01E01.mkv", syntheticPayload("\x1a\x45\xdf\xa3", 2*nzbPartSize), nil)
	publishFile(nfo, rig.servers...)

	nzoID := s.sabAdd("Show.S01E01.Dead.nzb", tvCategory, builder.document())
	s.waitMoved("dead NZB fails", func() bool {
		held, found := s.grab(nzoID)
		return found && held.State.Phase == grab.PhaseFailed
	})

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
