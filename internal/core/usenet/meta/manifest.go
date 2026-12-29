package meta

import (
	"fmt"
	"time"
)

type FileType string

const (
	TypeMedia    FileType = "media"
	TypeRAR      FileType = "rar"
	TypeSevenZip FileType = "7z"
	TypeZIP      FileType = "zip"
)

type Manifest struct {
	ID         string
	Name       string
	Title      string
	Password   string
	TotalSize  int64
	DatePosted time.Time
	Groups     []string
	Files      []File
}

type File struct {
	Name          string
	InternalPath  string
	Size          int64
	StartOffset   int64
	Groups        []string
	Type          FileType
	Password      string
	Deleted       bool
	Stored        bool
	SegmentSize   int64
	EncryptionKey []byte
	EncryptionIV  []byte
	Encrypted     bool
	Segments      []Segment
}

type Segment struct {
	Number           int
	MessageID        string
	Bytes            int64
	StartOffset      int64
	EndOffset        int64
	SegmentDataStart int64
	Group            string
}

type NotFoundError struct {
	ID string
}

func (e *NotFoundError) Error() string { return fmt.Sprintf("no NZB manifest %q", e.ID) }

type CorruptError struct {
	ID    string
	Cause error
}

func (e *CorruptError) Error() string {
	return fmt.Sprintf("corrupt NZB manifest %q: %v", e.ID, e.Cause)
}

func (e *CorruptError) Unwrap() error { return e.Cause }
