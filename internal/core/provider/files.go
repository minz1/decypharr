package provider

import (
	"encoding/json"
	"fmt"
	"path"

	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

type File struct {
	ID      string   `json:"id,omitempty"`
	Name    string   `json:"name"`
	Path    string   `json:"path"`
	Size    int64    `json:"size"`
	Link    string   `json:"link,omitempty"`
	Archive bool     `json:"archive,omitempty"`
	Members []string `json:"members,omitempty"`
}

func NewFile(id, rawPath string, size int64, link string) File {
	return File{ID: id, Path: types.SafeFilePath(rawPath, id), Size: size, Link: link}
}

func AssignNames(files []File) {
	named := make([]types.File, len(files))
	for i := range files {
		named[i] = types.File{Path: files[i].Path}
	}
	types.AssignNames(named)
	for i := range files {
		files[i].Name = named[i].Name
	}
}

func SafeName(raw, id string) string { return types.SafeName(raw, id) }

func EncodeFiles(files []File) (string, error) {
	if files == nil {
		files = []File{}
	}
	encoded, err := json.Marshal(files)
	if err != nil {
		return "", fmt.Errorf("provider: encode files: %w", err)
	}
	return string(encoded), nil
}

func DecodeFiles(text string) ([]File, error) {
	var files []File
	if err := json.Unmarshal([]byte(text), &files); err != nil {
		return nil, fmt.Errorf("provider: decode files: %w", err)
	}
	return files, nil
}

func (f File) base() string { return path.Base(f.Path) }
