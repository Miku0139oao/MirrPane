package receiver

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/Miku0139oao/MirrPane/backend/internal/dmap"
)

// NowPlayingInfo is the track identity the owning sender announced for the
// stream, as the UI should show it.
type NowPlayingInfo struct {
	Title       string
	Artist      string
	Album       string
	AlbumArtist string
	Genre       string
	// ArtworkID names the current picture (a short hex digest); "" means the
	// sender announced no picture. The bytes themselves come from Artwork.
	ArtworkID   string
	ArtworkType string
}

// Empty reports whether nothing is announced.
func (n NowPlayingInfo) Empty() bool {
	return n.Title == "" && n.Artist == "" && n.Album == "" &&
		n.AlbumArtist == "" && n.Genre == "" && n.ArtworkID == ""
}

// SetParameter receives the SET_PARAMETER bodies the control server does not
// interpret itself. AirPlay senders announce the playing track as a DMAP tree
// (application/x-dmap-tagged) on the connection that owns the stream; a body
// from any other connection is ignored so a probe cannot relabel the UI.
func (r *Receiver) SetParameter(remote, contentType string, body []byte) {
	if contentType != "application/x-dmap-tagged" {
		return
	}
	md := dmap.Parse(body)
	r.mu.Lock()
	if r.activeConn == "" || r.activeConn == remote {
		r.applyNowPlayingLocked(md)
	}
	r.mu.Unlock()
}

// applyNowPlayingLocked folds one announcement into the state. A tree that
// names the track replaces the identity; a picture arriving alone updates the
// artwork; a new track without a new picture drops the old one rather than
// showing it beside the wrong title.
func (r *Receiver) applyNowPlayingLocked(md dmap.Metadata) {
	identity := md.Title != "" || md.Artist != "" || md.Album != "" ||
		md.AlbumArtist != "" || md.Genre != ""
	if !identity && md.Artwork == nil {
		return
	}
	trackChanged := md.Title != r.nowPlaying.Title ||
		md.Artist != r.nowPlaying.Artist ||
		md.Album != r.nowPlaying.Album
	if identity {
		r.nowPlaying.Title, r.nowPlaying.Artist, r.nowPlaying.Album = md.Title, md.Artist, md.Album
		r.nowPlaying.AlbumArtist, r.nowPlaying.Genre = md.AlbumArtist, md.Genre
	}
	if md.Artwork != nil {
		art := append([]byte(nil), md.Artwork...)
		sum := sha256.Sum256(art)
		r.artwork = art
		r.nowPlaying.ArtworkID = hex.EncodeToString(sum[:8])
		r.nowPlaying.ArtworkType = md.ArtworkType
	} else if identity && trackChanged {
		r.artwork = nil
		r.nowPlaying.ArtworkID, r.nowPlaying.ArtworkType = "", ""
	}
}

// clearNowPlayingLocked forgets the announced track. Called wherever the
// session that owned the metadata ends.
func (r *Receiver) clearNowPlayingLocked() {
	r.nowPlaying = NowPlayingInfo{}
	r.artwork = nil
}

// NowPlaying returns the track the owning sender announced.
func (r *Receiver) NowPlaying() NowPlayingInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.nowPlaying
}

// Artwork returns the announced picture and its MIME type. The bytes are a
// copy, so the caller may use them on any goroutine.
func (r *Receiver) Artwork() ([]byte, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.artwork) == 0 {
		return nil, ""
	}
	return append([]byte(nil), r.artwork...), r.nowPlaying.ArtworkType
}
