package library

import (
	"cmp"
	"slices"
	"sync"
	"time"
)

type ActiveStream struct {
	ID         string `json:"id"`
	EntryID    string `json:"entry_id"`
	FileID     string `json:"file_id"`
	EntryName  string `json:"entry_name"`
	FileName   string `json:"file_name"`
	FileSize   int64  `json:"file_size"`
	Source     string `json:"source"`
	StartedAt  int64  `json:"started_at"`
	LastActive int64  `json:"last_active"`
	Resumes    int64  `json:"resumes"`
	Debrid     string `json:"debrid,omitempty"`
	Client     string `json:"client,omitempty"`
}

type trackedStream struct {
	ActiveStream

	users int
}

type streams struct {
	mu   *sync.Mutex
	held map[string]*trackedStream
}

func newStreams() streams { return streams{mu: &sync.Mutex{}, held: map[string]*trackedStream{}} }

func (s streams) register(stream ActiveStream) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if known, found := s.held[stream.ID]; found {
		known.users++
		return
	}
	s.held[stream.ID] = &trackedStream{ActiveStream: stream, users: 1}
}

func (s streams) release(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if known, found := s.held[id]; found {
		if known.users--; known.users == 0 {
			delete(s.held, id)
		}
	}
}

func (s streams) touch(id string, now time.Time, resumes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if known, found := s.held[id]; found {
		known.LastActive, known.Resumes = now.Unix(), resumes
	}
}

func (s streams) list() []ActiveStream {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ActiveStream, 0, len(s.held))
	for _, known := range s.held {
		out = append(out, known.ActiveStream)
	}
	slices.SortFunc(out, func(a, b ActiveStream) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

func (l *Library) ActiveStreams() []ActiveStream { return l.streams.list() }

func (l *Library) TrackStream(entry *Entry, filename, client string) string {
	file, found := entry.File(filename)
	if !found {
		return ""
	}
	now := l.now().Unix()
	stream := ActiveStream{
		ID: entry.ID + ":" + file.ID, EntryID: entry.ID, FileID: file.ID, EntryName: entry.Folder,
		FileName: file.Name, FileSize: file.SizeBytes, Source: string(entry.Protocol), StartedAt: now, LastActive: now,
		Debrid: entry.Active.Provider, Client: client,
	}
	l.streams.register(stream)
	return stream.ID
}

func (l *Library) UntrackStream(id string) { l.streams.release(id) }
