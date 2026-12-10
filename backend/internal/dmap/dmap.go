// Package dmap decodes the DAAP/DMAP metadata trees AirPlay senders attach to
// SET_PARAMETER requests (Content-Type: application/x-dmap-tagged).
//
// The wire format is a flat list of items: a 4-byte tag code (ASCII), a 4-byte
// big-endian payload length, then the payload. Container tags (mlit and
// friends) hold another such list. Strings are raw UTF-8; artwork is a picture
// led by a few bytes of framing whose exact shape varies between senders, so
// the picture is located by its own file magic instead.
package dmap

import (
	"bytes"
	"encoding/binary"
	"strings"
	"unicode/utf8"
)

// maxDepth bounds container recursion so a malicious body cannot recurse the
// stack. Real senders nest two or three levels.
const maxDepth = 8

// Metadata is the subset of a DMAP tree MirrPane shows: the track identity and
// the embedded artwork.
type Metadata struct {
	Title       string
	Artist      string
	Album       string
	AlbumArtist string
	Genre       string
	// Artwork is a JPEG or PNG picture with the DMAP framing removed, or nil
	// when the tree carried none.
	Artwork []byte
	// ArtworkType is "image/jpeg" or "image/png", matching Artwork.
	ArtworkType string
}

// Empty reports whether the tree carried nothing worth showing. A tree that
// only makes existing fields emptier still counts as a change, so callers
// decide replacement by what was present, not by this method alone.
func (m Metadata) Empty() bool {
	return m.Title == "" && m.Artist == "" && m.Album == "" &&
		m.AlbumArtist == "" && m.Genre == "" && len(m.Artwork) == 0
}

// Parse walks a DMAP body. Unknown tags are skipped by their own length and a
// truncated item ends the walk quietly: senders include fields we do not model,
// and rejecting the whole tree over one would lose the track name.
func Parse(body []byte) Metadata {
	var m Metadata
	walk(body, &m, 0)
	return m
}

func walk(b []byte, m *Metadata, depth int) {
	if depth > maxDepth {
		return
	}
	for len(b) >= 8 {
		tag := string(b[0:4])
		n := binary.BigEndian.Uint32(b[4:8])
		b = b[8:]
		if uint64(n) > uint64(len(b)) {
			return
		}
		item := b[:n]
		b = b[n:]
		switch tag {
		case "mlit", "cmst", "dmcp", "mcon", "msrv":
			walk(item, m, depth+1)
		case "minm":
			m.Title = text(item)
		case "asar":
			m.Artist = text(item)
		case "asal":
			m.Album = text(item)
		case "asaa":
			m.AlbumArtist = text(item)
		case "asgn":
			m.Genre = text(item)
		case "apic":
			if img, typ, ok := artwork(item); ok {
				m.Artwork, m.ArtworkType = img, typ
			}
		}
	}
}

// text interprets a string item: UTF-8, optionally NUL-terminated.
func text(b []byte) string {
	b = bytes.TrimRight(b, "\x00")
	if len(b) == 0 || !utf8.Valid(b) {
		return ""
	}
	return strings.TrimSpace(string(b))
}

var jpegMagic = []byte{0xFF, 0xD8, 0xFF}
var pngMagic = []byte("\x89PNG\r\n\x1a\n")

// artworkPrefixScan is how far into an apic payload the file magic may sit.
// Senders put a 4-byte format field, an 8-byte length + format pair, or
// nothing in front of the picture; 32 bytes covers every observed shape.
const artworkPrefixScan = 32

// artwork returns the picture inside an apic payload and its MIME type.
func artwork(b []byte) ([]byte, string, bool) {
	head := b
	if len(head) > artworkPrefixScan {
		head = head[:artworkPrefixScan]
	}
	if i := bytes.Index(head, jpegMagic); i >= 0 {
		return b[i:], "image/jpeg", true
	}
	if i := bytes.Index(head, pngMagic); i >= 0 {
		return b[i:], "image/png", true
	}
	return nil, "", false
}
