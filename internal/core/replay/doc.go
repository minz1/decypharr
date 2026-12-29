// Package replay replays the incidents of the November bugfix week as black-box tests. Each test wires the real
// SQLite store, runtime, outbox, provider adapters, Arr client and Usenet pipeline, and the real qBittorrent and
// SABnzbd handlers, against fake Real-Debrid, Arr, CDN and NNTP servers, and judges only what an outside observer
// sees: the replies of the client APIs, the requests the fake servers received, the files on disk and the rows of
// the database.
//
// The package holds no production code; everything lives in its external test package.
package replay
