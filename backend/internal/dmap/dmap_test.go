package dmap

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
	"unicode/utf8"
)

// item encodes one DMAP item.
func item(tag string, payload []byte) []byte {
	b := make([]byte, 8, 8+len(payload))
	copy(b, tag)
	binary.BigEndian.PutUint32(b[4:8], uint32(len(payload)))
	return append(b, payload...)
}

func mlit(items ...[]byte) []byte {
	var body []byte
	for _, it := range items {
		body = append(body, it...)
	}
	return item("mlit", body)
}

func picture(t *testing.T, format string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for i := 0; i < 16; i++ {
		img.Set(i%4, i/4, color.RGBA{uint8(i * 16), 80, 160, 255})
	}
	var buf bytes.Buffer
	var err error
	switch format {
	case "jpeg":
		err = jpeg.Encode(&buf, img, nil)
	default:
		err = png.Encode(&buf, img)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestParseTrackFields(t *testing.T) {
	body := mlit(
		item("minm", []byte("晴天")),
		item("asar", []byte("周杰倫")),
		item("asal", []byte("葉惠美")),
		item("asaa", []byte("周杰倫")),
		item("asgn", []byte("華語流行")),
		item("astm", []byte{0, 0, 0x6d, 0x60}),
	)
	m := Parse(body)
	if m.Title != "晴天" || m.Artist != "周杰倫" || m.Album != "葉惠美" ||
		m.AlbumArtist != "周杰倫" || m.Genre != "華語流行" {
		t.Fatalf("fields = %+v", m)
	}
	if m.Empty() {
		t.Fatal("track with a title reported empty")
	}
}

func TestParseNestedContainers(t *testing.T) {
	inner := mlit(item("minm", []byte("Nested")))
	body := item("cmst", inner)
	if m := Parse(body); m.Title != "Nested" {
		t.Fatalf("title = %q", m.Title)
	}
}

func TestParseArtworkWithFormatPrefix(t *testing.T) {
	img := picture(t, "jpeg")
	for _, prefix := range [][]byte{
		nil,
		{0, 0, 0, 0},
		{0, 0, 0, 2, 0, 0, 0, 13},
		[]byte("jpeg"),
	} {
		payload := append(append([]byte(nil), prefix...), img...)
		m := Parse(mlit(item("minm", []byte("x")), item("apic", payload)))
		if !bytes.Equal(m.Artwork, img) || m.ArtworkType != "image/jpeg" {
			t.Fatalf("prefix %v: artwork %d bytes type %q", prefix, len(m.Artwork), m.ArtworkType)
		}
	}
}

func TestParsePNGArtwork(t *testing.T) {
	img := picture(t, "png")
	m := Parse(mlit(item("apic", append([]byte{0, 0, 0, 1}, img...))))
	if !bytes.Equal(m.Artwork, img) || m.ArtworkType != "image/png" {
		t.Fatalf("png artwork %d bytes type %q", len(m.Artwork), m.ArtworkType)
	}
}

func TestParseRejectsTruncatedAndOversizedItems(t *testing.T) {
	// A declared length larger than the remaining body ends the walk.
	truncated := append(item("minm", []byte("first")), 0, 0, 0, 0, 'm', 'i', 'n', 'm', 0xFF, 0xFF, 0xFF, 0xFF)
	m := Parse(truncated)
	if m.Title != "first" {
		t.Fatalf("title = %q, want the item before the truncation", m.Title)
	}

	// A length that wraps in 32 bits must not panic or loop.
	bad := []byte{'m', 'l', 'i', 't', 0xFF, 0xFF, 0xFF, 0xFF}
	if m := Parse(bad); !m.Empty() {
		t.Fatalf("wrapped length produced %+v", m)
	}
}

func TestParseDepthIsBounded(t *testing.T) {
	body := item("minm", []byte("deep"))
	for i := 0; i < 32; i++ {
		body = item("mlit", body)
	}
	// No panic; the depth bound may hide the title, which is acceptable.
	_ = Parse(body)
}

func TestParseInvalidUTF8StringIsDropped(t *testing.T) {
	m := Parse(mlit(item("minm", []byte{0xff, 0xfe, 0xfa})))
	if m.Title != "" {
		t.Fatalf("invalid UTF-8 title = %q", m.Title)
	}
}

func TestParseArtworkWithoutMagicIsIgnored(t *testing.T) {
	m := Parse(mlit(item("apic", []byte("not a picture"))))
	if m.Artwork != nil || m.ArtworkType != "" {
		t.Fatalf("junk artwork accepted: %+v", m)
	}
}

func TestParseCapsAndSanitizesText(t *testing.T) {
	long := strings.Repeat("界", maxTextRunes+200)
	m := Parse(mlit(item("minm", []byte(long))))
	if got := utf8.RuneCountInString(m.Title); got != maxTextRunes {
		t.Fatalf("long title runes = %d, want %d", got, maxTextRunes)
	}
	// ASCII strings hit the same rune cap, and the byte cap holds for 4-byte
	// runes too (512 * 4 == maxTextBytes).
	m = Parse(mlit(item("asar", []byte(strings.Repeat("a", maxTextBytes+100)))))
	if len(m.Artist) != maxTextRunes {
		t.Fatalf("long artist bytes = %d, want %d", len(m.Artist), maxTextRunes)
	}
	m = Parse(mlit(item("asal", []byte(strings.Repeat("😀", maxTextRunes+10)))))
	if len(m.Album) > maxTextBytes || utf8.RuneCountInString(m.Album) != maxTextRunes {
		t.Fatalf("4-byte rune album = %d bytes, %d runes", len(m.Album), utf8.RuneCountInString(m.Album))
	}

	m = Parse(mlit(item("minm", []byte("  A\nB\tC\x00\x1b[31m\u202eD  "))))
	if m.Title != "ABC[31mD" {
		t.Fatalf("sanitized title = %q", m.Title)
	}
	// NUL terminator padding is still accepted.
	m = Parse(mlit(item("asal", []byte("Album\x00\x00"))))
	if m.Album != "Album" {
		t.Fatalf("NUL-terminated album = %q", m.Album)
	}
}

func TestParseBoundsRepeatedTextAndArtwork(t *testing.T) {
	var body []byte
	for i := range maxTextItems + 20 {
		body = append(body, item("minm", []byte(fmt.Sprintf("title-%02d", i)))...)
	}
	m := Parse(mlit(body))
	if m.Title != fmt.Sprintf("title-%02d", maxTextItems-1) {
		t.Fatalf("title = %q, want the last accepted text item", m.Title)
	}

	img := picture(t, "jpeg")
	var art []byte
	for i := range maxArtworkItems + 5 {
		payload := append([]byte{byte(i)}, img...)
		art = append(art, item("apic", payload)...)
	}
	m = Parse(mlit(art))
	if !bytes.Equal(m.Artwork, img) || m.ArtworkType != "image/jpeg" {
		t.Fatalf("artwork after cap = %d bytes %q", len(m.Artwork), m.ArtworkType)
	}

	// A body with far more items than the budget ends promptly and ignores the
	// remainder rather than walking all of it.
	var flood []byte
	unit := item("minm", []byte("x"))
	for range maxItems * 4 {
		flood = append(flood, unit...)
	}
	if m := Parse(mlit(flood)); len(m.Title) > maxTextBytes {
		t.Fatalf("flooded tree produced a %d-byte title", len(m.Title))
	}
}

func TestParseDropsOversizedArtwork(t *testing.T) {
	img := picture(t, "jpeg")
	huge := make([]byte, maxArtworkBytes+1)
	copy(huge, img)
	m := Parse(mlit(item("apic", huge)))
	if m.Artwork != nil || m.ArtworkType != "" {
		t.Fatalf("oversized artwork accepted: %d bytes", len(m.Artwork))
	}
}
