// Package sample builds a small, deterministic Static-CT archive part laid out
// the way photocamera-archiver writes them (Stored metadata and hash tiles,
// Deflate data tiles), for the extended end-to-end tests. The seed command
// uploads it and the tests rebuild it to know the expected bytes.
package sample

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
)

// Folder is the archive folder (matched by the default CT_ARCHIVE_FOLDER_PATTERN
// ct_*), and Log the log name it is served as.
const (
	Folder = "ct_extended_sample"
	Log    = "extended_sample"
)

// Entry is one file in the sample part.
type Entry struct {
	Name   string
	Data   []byte
	Method uint16 // zip.Store or zip.Deflate
}

// IssuerFingerprint is the hex SHA-256 of the sample issuer certificate.
func IssuerFingerprint() string {
	sum := sha256.Sum256(issuerCert())
	return hex.EncodeToString(sum[:])
}

func issuerCert() []byte { return pseudoRandom(7, 900) }

// Entries returns the entries of part 000.zip, in write order.
func Entries() []Entry {
	logID := sha256.Sum256([]byte("ct-archive-serve extended sample log"))
	logV3 := fmt.Sprintf(`{"description":"ct-archive-serve extended test log","log_id":%q,`+
		`"key":%q,"mmd":86400,"log_type":"test","state":{"readonly":{"timestamp":"2026-01-01T00:00:00Z"}}}`,
		base64.StdEncoding.EncodeToString(logID[:]), base64.StdEncoding.EncodeToString(pseudoRandom(1, 91)))
	checkpoint := fmt.Sprintf("extended.sample.example/log\n261\n%s\n\n— extended.sample.example AAAA\n",
		base64.StdEncoding.EncodeToString(pseudoRandom(2, 32)))

	return []Entry{
		{"checkpoint", []byte(checkpoint), zip.Store},
		{"log.v3.json", []byte(logV3), zip.Store},
		{"issuer/" + IssuerFingerprint(), issuerCert(), zip.Store},
		{"tile/0/000", pseudoRandom(3, 256*32), zip.Store},
		{"tile/0/001.p/5", pseudoRandom(4, 5*32), zip.Store},
		{"tile/1/000.p/1", pseudoRandom(5, 32), zip.Store},
		{"tile/data/000", DataTile(256, 0), zip.Deflate},
		{"tile/data/001.p/5", DataTile(5, 256), zip.Deflate},
	}
}

// Build returns the bytes of part 000.zip.
func Build() ([]byte, error) {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, e := range Entries() {
		fw, err := w.CreateHeader(&zip.FileHeader{Name: e.Name, Method: e.Method})
		if err != nil {
			return nil, fmt.Errorf("create %s: %w", e.Name, err)
		}
		if _, err := fw.Write(e.Data); err != nil {
			return nil, fmt.Errorf("write %s: %w", e.Name, err)
		}
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("close zip: %w", err)
	}
	return buf.Bytes(), nil
}

// Lookup returns the data of the named entry.
func Lookup(name string) ([]byte, bool) {
	for _, e := range Entries() {
		if e.Name == name {
			return e.Data, true
		}
	}
	return nil, false
}

// DataTile returns n tile leaves starting at leaf index first: each a
// length-prefixed, certificate-like record whose repeated structure makes it
// compress the way real data tiles do.
func DataTile(n, first int) []byte {
	var b []byte
	for i := first; i < first+n; i++ {
		leaf := make([]byte, 0, 1200)
		leaf = binary.BigEndian.AppendUint64(leaf, uint64(1767225600000+i)) //nolint:gosec // small
		leaf = append(leaf, []byte(fmt.Sprintf("CN=leaf-%06d.extended.sample.example,O=ct-archive-serve test", i))...)
		leaf = append(leaf, bytes.Repeat([]byte("subjectAltName=DNS:www.example.test;"), 12)...)
		leaf = append(leaf, pseudoRandom(uint64(100+i), 256)...) //nolint:gosec // small
		b = binary.BigEndian.AppendUint16(b, uint16(len(leaf)))  //nolint:gosec // < 64 KiB
		b = append(b, leaf...)
	}
	return b
}

func pseudoRandom(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)) //nolint:gosec // deterministic test data
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.UintN(256)) //nolint:gosec // < 256
	}
	return b
}
