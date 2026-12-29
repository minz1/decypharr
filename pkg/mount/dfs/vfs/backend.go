package vfs

import (
	"context"

	"github.com/sirrobot01/decypharr/pkg/library"
)

// Backend is the slice of the library the streaming path uses. It is an
// interface so the read path can be driven end to end in tests against a fake
// origin — measuring time to first byte needs the whole chain, not its parts.
type Backend interface {
	EntryWithFile(entryName, filename string) (*library.Entry, error)
	TrackStream(entry *library.Entry, filename, client string) string
	UntrackStream(streamID string)
	// OpenStream opens a tracked stream, as direct (uncached) reads do.
	OpenStream(
		ctx context.Context,
		entry *library.Entry,
		filename string,
		offset int64,
		client string,
	) (library.StreamReader, error)
	OpenStreamUntrackedForCache(
		ctx context.Context,
		entry *library.Entry,
		filename string,
		offset int64,
	) (library.StreamReader, error)
}

var _ Backend = (*library.Library)(nil)
