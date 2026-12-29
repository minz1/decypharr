package alldebrid

import (
	"encoding/json"
	"fmt"
)

type errorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type MagnetFile struct {
	Name     string       `json:"n"`
	Size     int64        `json:"s"`
	Link     string       `json:"l"`
	Elements []MagnetFile `json:"e"`
}

type magnetInfo struct {
	ID             int          `json:"id"`
	Filename       string       `json:"filename"`
	Size           int64        `json:"size"`
	Hash           string       `json:"hash"`
	Status         string       `json:"status"`
	StatusCode     int          `json:"statusCode"`
	UploadDate     int64        `json:"uploadDate"`
	Downloaded     int64        `json:"downloaded"`
	Uploaded       int64        `json:"uploaded"`
	DownloadSpeed  int64        `json:"downloadSpeed"`
	UploadSpeed    int64        `json:"uploadSpeed"`
	Seeders        int          `json:"seeders"`
	CompletionDate int64        `json:"completionDate"`
	Type           string       `json:"type"`
	Notified       bool         `json:"notified"`
	Version        int          `json:"version"`
	NbLinks        int          `json:"nbLinks"`
	Files          []MagnetFile `json:"files"`
}

type Magnets []magnetInfo

type TorrentInfoResponse struct {
	Status string `json:"status"`
	Data   struct {
		Magnets Magnets `json:"magnets"`
	} `json:"data"`
	Error *errorResponse `json:"error"`
}

type TorrentsListResponse struct {
	Status string `json:"status"`
	Data   struct {
		Magnets Magnets `json:"magnets"`
	} `json:"data"`
	Error *errorResponse `json:"error"`
}

type UploadMagnetResponse struct {
	Status string `json:"status"`
	Data   struct {
		Magnets []struct {
			Magnet           string `json:"magnet"`
			Hash             string `json:"hash"`
			Name             string `json:"name"`
			FilenameOriginal string `json:"filename_original"`
			Size             int64  `json:"size"`
			Ready            bool   `json:"ready"`
			ID               int    `json:"id"`

			Error *errorResponse `json:"error"`
		} `json:"magnets"`
	} `json:"data"`
	Error *errorResponse `json:"error"`
}

type UploadFileResponse struct {
	Status string `json:"status"`
	Data   struct {
		Files []struct {
			File  string         `json:"file"`
			Name  string         `json:"name"`
			Hash  string         `json:"hash"`
			ID    int            `json:"id"`
			Size  int64          `json:"size"`
			Ready bool           `json:"ready"`
			Error *errorResponse `json:"error"`
		} `json:"files"`
	} `json:"data"`
	Error *errorResponse `json:"error"`
}

type DownloadLink struct {
	Status string `json:"status"`
	Data   struct {
		Link      string `json:"link"`
		Host      string `json:"host"`
		Filename  string `json:"filename"`
		Streaming []any  `json:"streaming"`
		Paws      bool   `json:"paws"`
		Filesize  int    `json:"filesize"`
		ID        string `json:"id"`
		Path      []struct {
			Name string `json:"n"`
			Size int    `json:"s"`
		} `json:"path"`
	} `json:"data"`
	Error *errorResponse `json:"error"`
}

// UnmarshalJSON implements custom unmarshaling for Magnets.
// It handles an array, a map with string keys, or a single magnetInfo object.
func (m *Magnets) UnmarshalJSON(data []byte) error {
	var arr []magnetInfo
	if err := json.Unmarshal(data, &arr); err == nil {
		*m = arr
		return nil
	}

	var obj map[string]magnetInfo
	if err := json.Unmarshal(data, &obj); err == nil {
		for _, v := range obj {
			*m = append(*m, v)
		}
		return nil
	}

	var magnet magnetInfo
	if err := json.Unmarshal(data, &magnet); err == nil {
		*m = Magnets{magnet}
		return nil
	}

	return fmt.Errorf("magnets: unsupported JSON format")
}
