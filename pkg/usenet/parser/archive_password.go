package parser

import (
	"hash/crc32"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const (
	maxKeyProbes  = 4
	keyProbeBytes = 512
	maxSummedFile = 1 << 20
)

type keyTrust uint8

const (
	keyRejected keyTrust = iota
	keyWrong
	keyUnproven
	keySettled
)

type openedArchive struct {
	contents *archiveContents
	key      keyTrust
	proof    proof
	err      error
}

func (p *NZBParser) openArchive(reader io.ReaderAt, set *archiveSet, passwords []string) openedArchive {
	several := len(passwords) > 1
	best := p.openWith(reader, set, firstPassword(passwords), several)
	for _, password := range passwords[min(1, len(passwords)):] {
		if best.key == keySettled {
			break
		}
		if next := p.openWith(reader, set, password, several); next.key > best.key {
			best = next
		}
	}
	return best
}

func firstPassword(passwords []string) string {
	if len(passwords) == 0 {
		return ""
	}
	return passwords[0]
}

func (p *NZBParser) trustOf(reader io.ReaderAt, entries []archive.Entry, several bool) (keyTrust, error) {
	trust := keySettled
	probes := 0
	for _, entry := range entries {
		switch {
		case !entry.Encrypted || !p.wantsEntry(path.Base(NormalizeArchivePath(entry.Path)), entry.Size):
			continue
		case entry.Refused:
			return keyWrong, nil
		case !several || entry.Verified || !entry.Streamable() || entry.Size <= 0 || probes == maxKeyProbes:
			continue
		}
		probes++
		found, err := probeKey(reader, entry)
		if err != nil || found != keyUnproven {
			return found, err
		}
		trust = keyUnproven
	}
	return trust, nil
}

func probeKey(reader io.ReaderAt, entry archive.Entry) (keyTrust, error) {
	if entry.CRC != nil && entry.Size <= maxSummedFile {
		plain, err := decryptedHead(reader, entry, entry.Size)
		if err != nil {
			return keySettled, err
		}
		if int64(len(plain)) == entry.Size && crc32.ChecksumIEEE(plain) == *entry.CRC {
			return keySettled, nil
		}
		return keyWrong, nil
	}
	plain, err := decryptedHead(reader, entry, min(entry.Size, keyProbeBytes))
	if err != nil {
		return keySettled, err
	}
	known := false
	for _, sig := range contentSignatures() {
		if sig.matches(plain) {
			return keySettled, nil
		}
		known = known || sig.fileType == storage.NZBFileTypeMedia &&
			strings.EqualFold(sig.extension, path.Ext(entry.Path))
	}
	if known {
		return keyWrong, nil
	}
	return keyUnproven, nil
}

func decryptedHead(reader io.ReaderAt, entry archive.Entry, size int64) ([]byte, error) {
	sealed := (size + crypto.BlockSize - 1) / crypto.BlockSize * crypto.BlockSize
	data := make([]byte, 0, sealed)
	for _, run := range entry.Ranges {
		part := make([]byte, min(run.Length, sealed-int64(len(data))))
		if err := archive.ReadFull(reader, part, run.Offset); err != nil {
			return nil, err
		}
		if data = append(data, part...); int64(len(data)) == sealed {
			break
		}
	}
	data = data[:len(data)/crypto.BlockSize*crypto.BlockSize]
	if err := crypto.DecryptBlock(data, entry.AES.Key, slices.Clone(entry.AES.IV)); err != nil {
		return nil, err
	}
	return data[:min(size, int64(len(data)))], nil
}
