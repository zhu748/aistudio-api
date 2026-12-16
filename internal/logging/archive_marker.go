package logging

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"hash"
	"sync"
)

// Do not expose file names, offsets or a reusable digest of log contents.
// The secret lives for this process only. Neither it nor the marks are logged.
var archiveMarkerKey = sync.OnceValue(func() []byte {
	key := make([]byte, 32)
	rand.Read(key)
	return key
})

type archiveMarker struct {
	mac   hash.Hash
	input [24]byte
	sum   [sha256.Size]byte
}

func newArchiveMarker(open, lineage uint64) *archiveMarker {
	m := new(archiveMarker)
	m.mac = hmac.New(sha256.New, archiveMarkerKey())
	binary.BigEndian.PutUint64(m.input[:8], open)
	binary.BigEndian.PutUint64(m.input[8:16], lineage)
	return m
}

func (m *archiveMarker) row(offset int64, line []byte) string {
	binary.BigEndian.PutUint64(m.input[16:], uint64(offset))
	m.mac.Reset()
	m.mac.Write(m.input[:])
	m.mac.Write(line)
	m.mac.Sum(m.sum[:0])
	var encoded [22]byte
	base64.RawURLEncoding.Encode(encoded[:], m.sum[:16])
	return string(encoded[:])
}
