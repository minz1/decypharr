package replay_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	rdHost     = "api.rd.test:80"
	rdBase     = "http://api.rd.test/rest/1.0"
	rdPrefix   = "/rest/1.0"
	rdKey      = "rd-secret"
	rdName     = "realdebrid"
	rdAccount  = "main"
	cdnHost    = "cdn.test:80"
	cdnName    = "cdn.test"
	linkPrefix = "https://real-debrid.example/d/"
	percent    = 100
	defaultMKV = 1 << 10

	routeAdd    = "POST /torrents/addMagnet"
	routeInfo   = "GET /torrents/info/"
	routeSelect = "POST /torrents/selectFiles/"
	routeList   = "GET /torrents"
	routeDelete = "DELETE /torrents/delete/"
	routeLink   = "POST /unrestrict/link"

	statusSelecting   = "waiting_files_selection"
	statusDownloading = "downloading"
	statusDownloaded  = "downloaded"
	statusDead        = "dead"

	unknownResource = `{"error":"unknown_ressource","error_code":7}`
	infringingFile  = `{"error":"infringing_file","error_code":35}`
)

// release scripts how the fake Real-Debrid treats one infohash.
type release struct {
	files    []releaseFile
	uncached int  // info reads spent downloading after the files are chosen; 0 means cached
	dead     bool // the torrent dies once its files are chosen
	reject   bool // the add is refused as an infringing file
	blocked  bool
	hidden   time.Duration // the torrent answers 404 and is left out of listings this long after its add
}

type releaseFile struct {
	path string
	size int64
}

type rdTorrent struct {
	id            string
	hash          string
	name          string
	release       release
	added         time.Time
	selected      bool
	selectedFiles map[int]bool
	reads         int
	deleted       bool
}

// outage makes the fake answer status to every request whose route starts with route, for left requests or until
// the clock reaches until, whichever is set.
type outage struct {
	route  string
	status int
	left   int
	until  time.Time
}

type rdInfoFile struct {
	ID       int    `json:"id"`
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes"`
	Selected int    `json:"selected"`
}

type rdInfo struct {
	ID       string       `json:"id"`
	Filename string       `json:"filename"`
	Hash     string       `json:"hash"`
	Bytes    int64        `json:"bytes"`
	Progress int          `json:"progress"`
	Status   string       `json:"status"`
	Files    []rdInfoFile `json:"files"`
	Links    []string     `json:"links"`
}

type rdRow struct {
	ID       string    `json:"id"`
	Filename string    `json:"filename"`
	Hash     string    `json:"hash"`
	Bytes    int64     `json:"bytes"`
	Status   string    `json:"status"`
	Added    time.Time `json:"added"`
}

// debrid is a fake Real-Debrid REST API and the CDN its unrestricted links point at.
type debrid struct {
	mu          sync.Mutex
	next        int
	releases    map[string]release
	torrents    []*rdTorrent
	outages     []outage
	faults      map[string]int
	names       []string
	seen        []string
	deletes     []string
	rejected    []string
	addHoldHash string
	addHeld     chan struct{}
	addWaiting  chan struct{}
}

func newDebrid() *debrid { return &debrid{releases: map[string]release{}, faults: map[string]int{}} }

func (d *debrid) script(hash string, plan release) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.releases[strings.ToLower(hash)] = plan
}

func (d *debrid) fail(route string, status, times int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.outages = append(d.outages, outage{route: route, status: status, left: times})
}

func (d *debrid) failUntil(route string, status int, until time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.outages = append(d.outages, outage{route: route, status: status, until: until})
}

func (d *debrid) heal() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.outages = nil
}

func (d *debrid) nameNext(ids ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.names = append(d.names, ids...)
}

func (d *debrid) kill(hash string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, held := range d.torrents {
		if strings.EqualFold(held.hash, hash) {
			held.release.dead = true
		}
	}
}

func (d *debrid) block(hash string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, held := range d.torrents {
		if strings.EqualFold(held.hash, hash) {
			held.release.blocked = true
		}
	}
}

func (d *debrid) deleted() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.deletes)
}

func (d *debrid) requests(route string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	count := 0
	for _, seen := range d.seen {
		if strings.HasPrefix(seen, route) {
			count++
		}
	}
	return count
}

// idsOf lists the torrent ids the fake handed out for hash, deleted or not.
func (d *debrid) idsOf(hash string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, held := range d.torrents {
		if strings.EqualFold(held.hash, hash) {
			out = append(out, held.id)
		}
	}
	return out
}

// live reports whether the torrent id still exists at the provider.
func (d *debrid) live(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	held := d.find(id)
	return held != nil && !held.deleted
}

// liveIDs lists every non-deleted torrent id currently held by the fake provider.
func (d *debrid) liveIDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, held := range d.torrents {
		if !held.deleted {
			out = append(out, held.id)
		}
	}
	slices.Sort(out)
	return out
}

// hashOf returns the lowercase infohash of torrent id, or "" if unknown.
func (d *debrid) hashOf(id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	held := d.find(id)
	if held == nil {
		return ""
	}
	return strings.ToLower(held.hash)
}

// consumedFaults returns the number of times each injected outage route:status fired.
func (d *debrid) consumedFaults() map[string]int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return maps.Clone(d.faults)
}

// holdAdd pauses POST /torrents/addMagnet after creating the torrent and before replying.
func (d *debrid) holdAdd() <-chan struct{} {
	return d.holdAddFor("")
}

// holdAddFor pauses POST /torrents/addMagnet only for hash (or any hash when empty).
func (d *debrid) holdAddFor(hash string) <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.addHoldHash = strings.ToLower(hash)
	d.addHeld = make(chan struct{})
	d.addWaiting = make(chan struct{})
	return d.addWaiting
}

func (d *debrid) releaseAdd() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.addHoldHash = ""
	if d.addHeld != nil {
		close(d.addHeld)
		d.addHeld = nil
	}
	if d.addWaiting != nil {
		close(d.addWaiting)
		d.addWaiting = nil
	}
}

func (d *debrid) rejections() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.rejected)
}

func (d *debrid) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host == cdnName {
		d.serveFile(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+rdKey {
		reply(w, http.StatusUnauthorized, `{"error":"bad_token","error_code":8}`)
		return
	}
	if err := r.ParseForm(); err != nil {
		reply(w, http.StatusBadRequest, `{"error":"bad_request","error_code":2}`)
		return
	}
	route := r.Method + " " + strings.TrimPrefix(r.URL.Path, rdPrefix)
	id := path.Base(r.URL.Path)
	d.mu.Lock()
	d.seen = append(d.seen, route)
	if r.Method == http.MethodDelete {
		d.deletes = append(d.deletes, id)
	}
	if d.interrupted(w, route) {
		d.mu.Unlock()
		return
	}
	if route == routeAdd {
		status, body, held := d.add(r.PostForm.Get("magnet"))
		d.mu.Unlock()
		if held != nil && !hang(r, held) {
			return
		}
		reply(w, status, body)
		return
	}
	defer d.mu.Unlock()
	switch {
	case strings.HasPrefix(route, routeInfo):
		d.info(w, id)
	case strings.HasPrefix(route, routeSelect):
		d.choose(w, id, r.PostForm.Get("files"))
	case route == routeList:
		d.list(w)
	case strings.HasPrefix(route, routeDelete):
		d.remove(w, id)
	case route == routeLink:
		d.unrestrict(w, r.PostForm.Get("link"))
	default:
		reply(w, http.StatusNotFound, unknownResource)
	}
}

func (d *debrid) interrupted(w http.ResponseWriter, route string) bool {
	now := time.Now()
	for i := range d.outages {
		cut := &d.outages[i]
		if !strings.HasPrefix(route, cut.route) || (cut.left <= 0 && !now.Before(cut.until)) {
			continue
		}
		if cut.left > 0 {
			cut.left--
		}
		d.faults[fmt.Sprintf("%s:%d", cut.route, cut.status)]++
		switch cut.status {
		case http.StatusFound:
			w.Header().Set("Location", rdPrefix+"/elsewhere")
			w.WriteHeader(http.StatusFound)
		case http.StatusNotFound:
			reply(w, cut.status, unknownResource)
		case http.StatusTooManyRequests:
			reply(w, cut.status, `{"error":"too_many_requests","error_code":34}`)
		default:
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(cut.status)
			_, _ = fmt.Fprintf(w, "<html><body>error code: %d</body></html>", cut.status)
		}
		return true
	}
	return false
}

func (d *debrid) add(magnet string) (int, string, chan struct{}) {
	if len(d.names) > 0 {
		answer := d.names[0]
		d.names = d.names[1:]
		return http.StatusCreated, `{"id":"` + answer + `","uri":""}`, nil
	}
	link, err := url.Parse(magnet)
	if err != nil {
		return http.StatusBadRequest, `{"error":"magnet_invalid","error_code":30}`, nil
	}
	query := link.Query()
	hash := strings.ToLower(strings.TrimPrefix(query.Get("xt"), "urn:btih:"))
	plan, scripted := d.releases[hash]
	if plan.reject {
		d.rejected = append(d.rejected, hash)
		return http.StatusUnavailableForLegalReasons, infringingFile, nil
	}
	name := query.Get("dn")
	if !scripted || len(plan.files) == 0 {
		plan.files = []releaseFile{{path: name + "/" + name + ".mkv", size: defaultMKV}}
	}
	d.next++
	held := &rdTorrent{
		id: fmt.Sprintf("RD%04d", d.next), hash: hash, name: name, release: plan, added: time.Now(),
	}
	d.torrents = append(d.torrents, held)
	var wait chan struct{}
	if d.addHeld != nil && (d.addHoldHash == "" || d.addHoldHash == hash) {
		wait = d.addHeld
		if d.addWaiting != nil {
			close(d.addWaiting)
			d.addWaiting = nil
		}
	}
	return http.StatusCreated, `{"id":"` + held.id + `","uri":"` + rdBase + `/torrents/info/` + held.id + `"}`, wait
}

func (d *debrid) find(id string) *rdTorrent {
	for _, held := range d.torrents {
		if held.id == id {
			return held
		}
	}
	return nil
}

func (d *debrid) visible(held *rdTorrent) bool {
	return held != nil && !held.deleted && !time.Now().Before(held.added.Add(held.release.hidden))
}

func (d *debrid) info(w http.ResponseWriter, id string) {
	held := d.find(id)
	if !d.visible(held) {
		reply(w, http.StatusNotFound, unknownResource)
		return
	}
	answer := rdInfo{ID: held.id, Filename: held.name, Hash: held.hash, Status: statusSelecting}
	for i, file := range held.release.files {
		answer.Bytes += file.size
		answer.Files = append(answer.Files, rdInfoFile{ID: i + 1, Path: "/" + file.path, Bytes: file.size})
		if held.selectedFiles[i+1] {
			answer.Files[i].Selected = 1
		}
	}
	switch {
	case !held.selected:
	case held.release.dead:
		answer.Status = statusDead
	case held.reads < held.release.uncached:
		held.reads++
		answer.Status, answer.Progress = statusDownloading, held.reads*percent/(held.release.uncached+1)
	default:
		answer.Status, answer.Progress = statusDownloaded, percent
		for i := range held.release.files {
			if held.selectedFiles[i+1] {
				answer.Links = append(answer.Links, linkPrefix+held.id+"/"+strconv.Itoa(i+1))
			}
		}
	}
	replyJSON(w, answer)
}

func (d *debrid) choose(w http.ResponseWriter, id, rawFiles string) {
	held := d.find(id)
	if !d.visible(held) {
		reply(w, http.StatusNotFound, unknownResource)
		return
	}
	chosen, ok := parseSelectedFiles(rawFiles, len(held.release.files))
	if !ok {
		reply(w, http.StatusBadRequest, `{"error":"bad_request","error_code":2}`)
		return
	}
	held.selectedFiles = chosen
	held.selected = true
	w.WriteHeader(http.StatusNoContent)
}

func parseSelectedFiles(raw string, total int) (map[int]bool, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || total <= 0 {
		return nil, false
	}
	chosen := make(map[int]bool, total)
	if strings.EqualFold(raw, "all") {
		for i := 1; i <= total; i++ {
			chosen[i] = true
		}
		return chosen, true
	}
	for part := range strings.SplitSeq(raw, ",") {
		fileID, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || fileID < 1 || fileID > total {
			return nil, false
		}
		chosen[fileID] = true
	}
	return chosen, len(chosen) > 0
}

func (d *debrid) list(w http.ResponseWriter) {
	rows := []rdRow{}
	for _, held := range d.torrents {
		if !d.visible(held) {
			continue
		}
		rows = append(rows, rdRow{
			ID: held.id, Filename: held.name, Hash: held.hash, Status: statusDownloaded, Added: held.added,
		})
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(len(rows)))
	if len(rows) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	replyJSON(w, rows)
}

func (d *debrid) remove(w http.ResponseWriter, id string) {
	held := d.find(id)
	if held == nil || held.deleted {
		reply(w, http.StatusNotFound, unknownResource)
		return
	}
	held.deleted = true
	w.WriteHeader(http.StatusNoContent)
}

func (d *debrid) unrestrict(w http.ResponseWriter, link string) {
	rest, found := strings.CutPrefix(link, linkPrefix)
	if !found {
		reply(w, http.StatusNotFound, unknownResource)
		return
	}
	id, _ := path.Split(rest)
	if held := d.find(strings.TrimSuffix(id, "/")); held != nil && held.release.blocked {
		reply(w, http.StatusUnavailableForLegalReasons, infringingFile)
		return
	}
	replyJSON(w, map[string]string{"download": "http://" + cdnName + "/" + rest})
}

// content is what the CDN serves for file number n of a torrent.
func content(n int, size int64) []byte {
	return bytes.Repeat([]byte{byte('a' + n%26)}, int(size))
}

func (d *debrid) serveFile(w http.ResponseWriter, r *http.Request) {
	id, number := path.Split(strings.TrimPrefix(r.URL.Path, "/"))
	n, err := strconv.Atoi(number)
	d.mu.Lock()
	held := d.find(strings.TrimSuffix(id, "/"))
	d.mu.Unlock()
	if err != nil || held == nil || n < 1 || n > len(held.release.files) {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write(content(n, held.release.files[n-1].size))
}

func reply(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func replyJSON(w http.ResponseWriter, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		reply(w, http.StatusInternalServerError, `{"error":"internal","error_code":-1}`)
		return
	}
	reply(w, http.StatusOK, string(body))
}
