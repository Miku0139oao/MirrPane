package airplayd

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
)

func TestControlStateExposesNowPlaying(t *testing.T) {
	control := &trustResetControl{nowPlaying: receiver.NowPlayingInfo{
		Title: "晴天", Artist: "周杰倫", Album: "葉惠美", ArtworkID: "0123456789abcdef", ArtworkType: "image/jpeg",
	}}
	raw := mustControl(t, newTestAPIHandler(control), "state", nil)
	var body struct {
		NowPlaying *struct {
			Title     string `json:"title"`
			Artist    string `json:"artist"`
			Album     string `json:"album"`
			ArtworkID string `json:"artworkId"`
		} `json:"nowPlaying"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	np := body.NowPlaying
	if np == nil || np.Title != "晴天" || np.Artist != "周杰倫" || np.Album != "葉惠美" ||
		np.ArtworkID != "0123456789abcdef" {
		t.Fatalf("nowPlaying = %+v (%s)", np, raw)
	}
}

func TestControlStateOmitsNowPlayingWhenEmpty(t *testing.T) {
	raw := mustControl(t, newTestAPIHandler(&trustResetControl{}), "state", nil)
	if containsJSONKey(string(raw), "nowPlaying") {
		t.Fatalf("empty state still names nowPlaying: %s", raw)
	}
}

func containsJSONKey(body, key string) bool {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		return false
	}
	_, ok := m[key]
	return ok
}

func TestArtworkMethodServesAnnouncedPicture(t *testing.T) {
	pic := []byte("\xff\xd8\xff\xe0jpegbytes")
	control := &trustResetControl{artwork: pic, artworkType: "image/jpeg"}
	api := newTestAPIHandler(control)

	raw := mustControl(t, api, "artwork", nil)
	var out struct {
		Data string `json:"data"`
		Mime string `json:"mime"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("artwork result: %v (%s)", err, raw)
	}
	decoded, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil || !bytes.Equal(decoded, pic) {
		t.Fatalf("artwork data = %q (%v), want %q", decoded, err, pic)
	}
	if out.Mime != "image/jpeg" {
		t.Fatalf("artwork mime = %q, want image/jpeg", out.Mime)
	}

	empty := newTestAPIHandler(&trustResetControl{})
	raw = mustControl(t, empty, "artwork", nil)
	if strings := string(raw); strings != "{}" {
		t.Fatalf("empty artwork result = %s, want {}", strings)
	}

	noRecv := newTestAPIHandler()
	raw = mustControl(t, noRecv, "artwork", nil)
	if string(raw) != "{}" {
		t.Fatalf("no-receiver artwork result = %s, want {}", raw)
	}
}
