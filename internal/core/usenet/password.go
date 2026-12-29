package usenet

import (
	"hash/crc32"
	"io"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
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

func passwordCandidates(sources ...string) []string {
	out := manifest.Passwords(sources...)
	for _, password := range slices.Clone(out) {
		if trimmed := strings.TrimSpace(password); trimmed != "" && !slices.Contains(out, trimmed) {
			out = append(out, trimmed)
		}
	}
	return out
}

func trustOf(reader io.ReaderAt, entries []archive.Entry, rules Rules) (keyTrust, error) {
	trust := keySettled
	probes := 0
	for _, entry := range entries {
		switch {
		case !entry.Encrypted || !rules.wantsEntry(entryName(entry.Path), entry.Size):
			continue
		case entry.Refused:
			return keyWrong, nil
		case entry.Verified || !entry.Streamable() || entry.Size <= 0 || probes == maxKeyProbes:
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
	if _, found := sniffMagic(plain); found {
		return keySettled, nil
	}
	ext := extension(entry.Path)
	if slices.ContainsFunc(signatures(), func(s signature) bool { return s.ext != "" && s.ext == ext }) {
		return keyWrong, nil
	}
	return keyUnproven, nil
}

func decryptedHead(reader io.ReaderAt, entry archive.Entry, size int64) ([]byte, error) {
	sealed := (size + crypto.BlockSize - 1) / crypto.BlockSize * crypto.BlockSize
	data := make([]byte, 0, sealed)
	for _, span := range entry.Ranges {
		part := make([]byte, min(span.Length, sealed-int64(len(data))))
		if err := archive.ReadFull(reader, part, span.Offset); err != nil {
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
