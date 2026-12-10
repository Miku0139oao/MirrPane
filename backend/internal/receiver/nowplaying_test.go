package receiver

import (
	"bytes"
	"encoding/binary"
	"testing"

	"howett.net/plist"
)

// dmapItem encodes one DMAP item; dmapTree wraps items in the mlit container
// AirPlay senders use.
func dmapItem(tag string, payload []byte) []byte {
	b := make([]byte, 8, 8+len(payload))
	copy(b, tag)
	binary.BigEndian.PutUint32(b[4:8], uint32(len(payload)))
	return append(b, payload...)
}

func dmapTree(items ...[]byte) []byte {
	var body []byte
	for _, it := range items {
		body = append(body, it...)
	}
	return dmapItem("mlit", body)
}

var testJPEG = []byte("\xff\xd8\xff\xe0fakejpeg")

func TestSetParameterStoresAnnouncedTrack(t *testing.T) {
	r, _, _ := bindingReceiver(t)
	r.activeConn = "conn-a"
	body := dmapTree(
		dmapItem("minm", []byte("晴天")),
		dmapItem("asar", []byte("周杰倫")),
		dmapItem("asal", []byte("葉惠美")),
	)
	r.SetParameter("conn-a", "application/x-dmap-tagged", body)
	np := r.NowPlaying()
	if np.Title != "晴天" || np.Artist != "周杰倫" || np.Album != "葉惠美" {
		t.Fatalf("now playing = %+v", np)
	}
	if np.ArtworkID != "" {
		t.Fatalf("unexpected artwork id %q", np.ArtworkID)
	}
}

func TestSetParameterIgnoresNonOwnerAndOtherContentTypes(t *testing.T) {
	r, _, _ := bindingReceiver(t)
	r.activeConn = "conn-a"
	r.SetParameter("conn-b", "application/x-dmap-tagged",
		dmapTree(dmapItem("minm", []byte("intruder"))))
	if !r.NowPlaying().Empty() {
		t.Fatal("a non-owner connection changed the announced track")
	}
	r.SetParameter("conn-a", "text/parameters", []byte("volume: -10"))
	if !r.NowPlaying().Empty() {
		t.Fatal("a text/parameters body was parsed as metadata")
	}
	r.SetParameter("conn-a", "application/x-dmap-tagged",
		dmapTree(dmapItem("minm", []byte("owner"))))
	if got := r.NowPlaying().Title; got != "owner" {
		t.Fatalf("owner metadata rejected: %q", got)
	}
}

func TestNewTrackWithoutArtworkDropsOldPicture(t *testing.T) {
	r, _, _ := bindingReceiver(t)
	r.activeConn = "conn-a"
	r.SetParameter("conn-a", "application/x-dmap-tagged", dmapTree(
		dmapItem("minm", []byte("track one")),
		dmapItem("apic", append([]byte{0, 0, 0, 0}, testJPEG...)),
	))
	np := r.NowPlaying()
	if np.ArtworkID == "" || np.ArtworkType != "image/jpeg" {
		t.Fatalf("artwork not stored: %+v", np)
	}
	if art, mime := r.Artwork(); !bytes.Equal(art, testJPEG) || mime != "image/jpeg" {
		t.Fatalf("artwork bytes %d mime %q", len(art), mime)
	}

	// The next track announces no picture: the old one must not linger.
	r.SetParameter("conn-a", "application/x-dmap-tagged",
		dmapTree(dmapItem("minm", []byte("track two"))))
	np = r.NowPlaying()
	if np.Title != "track two" || np.ArtworkID != "" {
		t.Fatalf("after track change = %+v", np)
	}
	if art, _ := r.Artwork(); len(art) != 0 {
		t.Fatalf("stale artwork kept (%d bytes)", len(art))
	}
}

func TestPictureOnlyUpdateKeepsAnnouncedFields(t *testing.T) {
	r, _, _ := bindingReceiver(t)
	r.activeConn = "conn-a"
	r.SetParameter("conn-a", "application/x-dmap-tagged",
		dmapTree(dmapItem("minm", []byte("same song"))))
	r.SetParameter("conn-a", "application/x-dmap-tagged",
		dmapTree(dmapItem("apic", testJPEG)))
	np := r.NowPlaying()
	if np.Title != "same song" || np.ArtworkID == "" {
		t.Fatalf("picture-only update lost fields: %+v", np)
	}
}

func TestAudioTeardownClearsAnnouncedTrack(t *testing.T) {
	r, _, _ := bindingReceiver(t)
	r.activeConn = "conn-a"
	r.SetParameter("conn-a", "application/x-dmap-tagged", dmapTree(
		dmapItem("minm", []byte("ending")),
		dmapItem("apic", testJPEG),
	))
	if r.NowPlaying().Empty() {
		t.Fatal("metadata was not stored")
	}
	body, err := plist.Marshal(map[string]any{
		"streams": []any{map[string]any{"type": uint64(96)}},
	}, plist.BinaryFormat)
	if err != nil {
		t.Fatal(err)
	}
	r.Teardown("conn-a", body)
	if !r.NowPlaying().Empty() {
		t.Fatalf("metadata survived the audio teardown: %+v", r.NowPlaying())
	}
	if art, _ := r.Artwork(); len(art) != 0 {
		t.Fatal("artwork survived the audio teardown")
	}
}

func TestDisconnectClearsAnnouncedTrack(t *testing.T) {
	r, _, _ := bindingReceiver(t)
	r.activeConn = "conn-a"
	r.SetParameter("conn-a", "application/x-dmap-tagged",
		dmapTree(dmapItem("minm", []byte("stopping"))))
	r.Disconnect()
	if !r.NowPlaying().Empty() {
		t.Fatal("metadata survived the disconnect")
	}
}

// A SET_PARAMETER body carries no authentication: an announcement that arrives
// while no sender owns the receiver must stay hidden until the connection that
// sent it commits a stream setup.
func TestIdleAnnouncementDoesNotFollowAnotherSender(t *testing.T) {
	r, _, _ := bindingReceiver(t)
	r.SetParameter("192.168.1.99", "application/x-dmap-tagged",
		dmapTree(dmapItem("minm", []byte("probe"))))
	if !r.NowPlaying().Empty() {
		t.Fatal("an idle announcement reached the UI without a committed setup")
	}
	startSender(t, r, "192.168.1.20", 1)
	if !r.NowPlaying().Empty() {
		t.Fatalf("a probe's announcement applied to another sender: %+v", r.NowPlaying())
	}
}

func TestPendingAnnouncementAppliesWhenItsConnectionCommits(t *testing.T) {
	r, _, _ := bindingReceiver(t)
	const remote = "192.168.1.20"
	r.SetParameter(remote, "application/x-dmap-tagged", dmapTree(
		dmapItem("minm", []byte("early")),
		dmapItem("apic", testJPEG),
	))
	if !r.NowPlaying().Empty() {
		t.Fatal("metadata was shown before its connection committed")
	}
	startSender(t, r, remote, 1)
	np := r.NowPlaying()
	if np.Title != "early" || np.ArtworkID == "" {
		t.Fatalf("pending announcement lost at commit: %+v", np)
	}
	if art, mime := r.Artwork(); !bytes.Equal(art, testJPEG) || mime != "image/jpeg" {
		t.Fatalf("pending artwork lost: %d bytes, mime %q", len(art), mime)
	}
}

// A different sender taking over the receiver must not inherit the previous
// owner's announced track.
func TestHandoffDoesNotInheritPreviousSendersTrack(t *testing.T) {
	r, m, a := bindingReceiver(t)
	const owner, other = "192.168.1.20", "192.168.1.21"
	startSender(t, r, owner, 1)
	r.SetParameter(owner, "application/x-dmap-tagged",
		dmapTree(dmapItem("minm", []byte("owner track"))))
	if r.NowPlaying().Title != "owner track" {
		t.Fatal("owner announcement was not stored")
	}

	verifySender(t, r, other)
	if _, err := r.Setup(other, streamKeys(t, r, other, 2)); err != nil {
		t.Fatal(err)
	}
	m.pending, m.client, a.busy = false, false, false
	if _, err := r.Setup(other, streamRequest(110, 96)); err != nil {
		t.Fatal(err)
	}
	if !r.NowPlaying().Empty() {
		t.Fatalf("the new owner inherited the previous sender's track: %+v", r.NowPlaying())
	}
}

// The track must clear when the mirror session ends even if the sender never
// named itself, so clearClientLocked had nothing to clear.
func TestMirrorDisconnectClearsTrackWithoutNamedSender(t *testing.T) {
	r, _, _ := bindingReceiver(t)
	r.activeConn = "conn-a"
	r.SetParameter("conn-a", "application/x-dmap-tagged",
		dmapTree(dmapItem("minm", []byte("unnamed"))))
	r.mu.Lock()
	r.videoSession = 7
	r.liveSource = "video"
	r.mu.Unlock()
	r.handleMirrorDisconnected(7)
	if !r.NowPlaying().Empty() {
		t.Fatalf("the track survived the mirror session end: %+v", r.NowPlaying())
	}
}
