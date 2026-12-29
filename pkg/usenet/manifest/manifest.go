// Package manifest decodes NZB XML into a network-independent description of
// its posted files and segments.
package manifest

import (
	"cmp"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/Tensai75/subjectparser"
	"golang.org/x/net/html/charset"
)

// Manifest is the local, network-independent representation of an NZB.
// Analyzer stages treat a Manifest as immutable after Decode returns.
type Manifest struct {
	Comment   string
	Metadata  map[string]string
	Passwords []string
	Files     []File
	Stats     Statistics

	NewestDate int
}

// Statistics describes the topology reported by the NZB document. Bytes are
// the encoded article byte counts from the XML, not decoded yEnc sizes.
type Statistics struct {
	TotalFiles        int
	AvailableSegments int
	TotalSegments     int
	Bytes             int64
}

// File describes one posted file after the compatibility subject parser has
// derived its filename, base filename, and file number.
type File struct {
	Order         int
	Groups        []string
	Segments      []Segment
	Poster        string
	Date          int
	Subject       string
	Number        int
	Filename      string
	BaseFilename  string
	TotalSegments int
	Bytes         int64
	Rewritten     bool
	Repeated      bool
}

// Segment is one article reference from an NZB file entry. Bytes is the
// encoded size reported by the NZB document.
type Segment struct {
	Bytes     int64
	Number    int
	MessageID string
}

type rawSegment struct {
	Bytes  int64  `xml:"bytes,attr"`
	Number int    `xml:"number,attr"`
	Text   string `xml:",chardata"`
	Markup string `xml:",innerxml"`
}

type rawFile struct {
	Groups   []string     `xml:"groups>group"`
	Segments []rawSegment `xml:"segments>segment"`
	Poster   string       `xml:"poster,attr"`
	Date     int          `xml:"date,attr"`
	Subject  string       `xml:"subject,attr"`
}

type rawMetadata struct {
	Type   string `xml:"type,attr"`
	Text   string `xml:",chardata"`
	Markup string `xml:",innerxml"`
}

type rawHead struct {
	Metadata []rawMetadata `xml:"meta"`
}

// Decode parses an NZB in one streaming pass without retaining a duplicate XML
// object graph. Duplicate and subject-derived fields intentionally match the
// historic nzbparser contract used by the rest of the application.
func Decode(reader io.Reader) (*Manifest, error) {
	if reader == nil {
		return nil, errors.New("decode NZB manifest: reader is nil")
	}

	decoder := xml.NewDecoder(reader)
	decoder.CharsetReader = charset.NewReaderLabel
	decoder.Strict = false
	state := &manifestDecoder{
		xml:           decoder,
		manifest:      &Manifest{Metadata: make(map[string]string)},
		fileBySubject: make(map[string]int),
	}

	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode NZB manifest: unable to parse NZB file: %w", err)
		}
		if handleErr := state.handle(token); handleErr != nil {
			return nil, handleErr
		}
	}

	if !state.rootSeen || !state.rootClosed {
		return nil, fmt.Errorf("decode NZB manifest: unable to parse NZB file: unexpected EOF")
	}
	finalize(state.manifest)
	return state.manifest, nil
}

// manifestDecoder tracks the streaming position within the <nzb> document.
type manifestDecoder struct {
	xml           *xml.Decoder
	manifest      *Manifest
	fileBySubject map[string]int
	rootSeen      bool
	rootClosed    bool
	depth         int
}

func (d *manifestDecoder) handle(token xml.Token) error {
	switch value := token.(type) {
	case xml.StartElement:
		return d.start(value)
	case xml.EndElement:
		d.end(value)
	case xml.Comment:
		if d.rootSeen && !d.rootClosed && d.depth == 1 {
			d.manifest.Comment += string(value)
		}
	}
	return nil
}

func (d *manifestDecoder) start(value xml.StartElement) error {
	if !d.rootSeen {
		if value.Name.Local != "nzb" {
			return fmt.Errorf("decode NZB manifest: expected element type <nzb> but have <%s>", value.Name.Local)
		}
		d.rootSeen = true
		d.depth = 1
		return nil
	}
	if d.rootClosed {
		return fmt.Errorf("decode NZB manifest: unexpected element <%s> after </nzb>", value.Name.Local)
	}
	if d.depth == 1 {
		switch value.Name.Local {
		case "file":
			return d.decodeFile(&value)
		case "head":
			return d.decodeHead(&value)
		}
	}
	d.depth++
	return nil
}

func (d *manifestDecoder) end(value xml.EndElement) {
	if d.rootSeen && d.depth == 1 && value.Name.Local == "nzb" {
		d.rootClosed = true
		d.depth = 0
		return
	}
	if d.depth > 0 {
		d.depth--
	}
}

func (d *manifestDecoder) decodeFile(start *xml.StartElement) error {
	var raw rawFile
	if err := d.xml.DecodeElement(&raw, start); err != nil {
		return fmt.Errorf("decode NZB manifest: unable to parse NZB file: %w", err)
	}
	d.manifest.NewestDate = max(d.manifest.NewestDate, raw.Date)
	appendRawFile(d.manifest, d.fileBySubject, raw)
	return nil
}

func (d *manifestDecoder) decodeHead(start *xml.StartElement) error {
	var head rawHead
	if err := d.xml.DecodeElement(&head, start); err != nil {
		return fmt.Errorf("decode NZB manifest: unable to parse NZB metadata: %w", err)
	}
	for _, metadata := range head.Metadata {
		d.manifest.Metadata[metadata.Type] = elementText(metadata.Text, metadata.Markup)
		if strings.EqualFold(metadata.Type, passwordType) {
			d.manifest.Passwords = Passwords(append(d.manifest.Passwords, metadata.password())...)
		}
	}
	return nil
}

func elementText(text, markup string) string {
	if strings.TrimSpace(text) == "" {
		return markup
	}
	return text
}

func (m rawMetadata) password() string {
	if strings.ContainsAny(m.Markup, "\r\n") {
		return strings.TrimSpace(m.Text)
	}
	return cmp.Or(m.Text, m.Markup)
}

type distinctSegments struct {
	segments           []Segment
	sameID, sameNumber bool
}

func distinct(raw []rawSegment) distinctSegments {
	out := distinctSegments{segments: make([]Segment, 0, len(raw))}
	numbers := make(map[int]struct{}, len(raw))
	ids := make(map[string]int, len(raw))
	for _, segment := range raw {
		id := strings.TrimSpace(elementText(segment.Text, segment.Markup))
		if number, repeated := ids[id]; repeated {
			out.sameID = out.sameID || number != segment.Number
			out.sameNumber = out.sameNumber || number == segment.Number
			continue
		}
		if _, repeated := numbers[segment.Number]; repeated {
			out.sameNumber = true
			continue
		}
		ids[id], numbers[segment.Number] = segment.Number, struct{}{}
		out.segments = append(out.segments, Segment{Bytes: segment.Bytes, Number: segment.Number, MessageID: id})
	}
	return out
}

func appendRawFile(manifest *Manifest, fileBySubject map[string]int, raw rawFile) {
	found := distinct(raw.Segments)
	if index, ok := fileBySubject[raw.Subject]; ok {
		file := &manifest.Files[index]
		file.Segments = append(file.Segments, found.segments...)
		file.Rewritten = true
		file.Repeated = file.Repeated || found.sameNumber
		return
	}
	fileBySubject[raw.Subject] = len(manifest.Files)
	manifest.Files = append(manifest.Files, File{
		Groups:    raw.Groups,
		Segments:  found.segments,
		Poster:    raw.Poster,
		Date:      raw.Date,
		Subject:   raw.Subject,
		Rewritten: found.sameID,
		Repeated:  found.sameNumber,
	})
}

func finalize(manifest *Manifest) {
	maxTotalFiles := 0
	for fileIndex := range manifest.Files {
		file := &manifest.Files[fileIndex]
		unique := file.Segments[:0]
		seen := make(map[string]struct{}, len(file.Segments))
		for _, segment := range file.Segments {
			if _, exists := seen[segment.MessageID]; exists {
				file.Rewritten = true
				continue
			}
			seen[segment.MessageID] = struct{}{}
			unique = append(unique, segment)
		}
		file.Segments = unique

		totalSegments := 0
		if subject, err := subjectparser.Parse(file.Subject); err == nil {
			file.Number = subject.File
			file.Filename = subject.Filename
			file.BaseFilename = subject.Basefilename
			totalSegments = subject.TotalSegments
			maxTotalFiles = max(maxTotalFiles, subject.TotalFiles)
		}
		for _, segment := range file.Segments {
			totalSegments = max(totalSegments, segment.Number)
			file.Bytes += segment.Bytes
			manifest.Stats.Bytes += segment.Bytes
		}
		file.TotalSegments = totalSegments
		manifest.Stats.AvailableSegments += len(file.Segments)
		manifest.Stats.TotalSegments += totalSegments
	}

	manifest.Stats.TotalFiles = max(maxTotalFiles, len(manifest.Files))
	// Stable: a subject the subject parser cannot read still parses as file 1
	// of 1, so every obfuscated file in a release carries the same Number and
	// they all tie here. An unstable sort ordered those arbitrarily and
	// file.Order below made that order permanent - the same shape as the
	// wrong-order assembly that serves a garbage head. Document order is the
	// tiebreak.
	sort.SliceStable(manifest.Files, func(i, j int) bool {
		return manifest.Files[i].Number < manifest.Files[j].Number
	})
	for fileIndex := range manifest.Files {
		file := &manifest.Files[fileIndex]
		sort.SliceStable(file.Segments, func(i, j int) bool {
			return file.Segments[i].Number < file.Segments[j].Number
		})
		file.Order = fileIndex
	}
}
