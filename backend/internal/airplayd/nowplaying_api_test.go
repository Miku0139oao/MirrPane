package airplayd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
)

func loopbackRequest(method, target string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	req.Host = "127.0.0.1:54321"
	req.RemoteAddr = "127.0.0.1:1234"
	return req
}

func TestAPIStateExposesNowPlaying(t *testing.T) {
	control := &trustResetControl{nowPlaying: receiver.NowPlayingInfo{
		Title: "晴天", Artist: "周杰倫", Album: "葉惠美", ArtworkID: "0123456789abcdef", ArtworkType: "image/jpeg",
	}}
	h := newTestAPIHandler(control)
	req := loopbackRequest(http.MethodGet, "/api/state")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("state = %d", rec.Code)
	}
	var body struct {
		NowPlaying *struct {
			Title     string `json:"title"`
			Artist    string `json:"artist"`
			Album     string `json:"album"`
			ArtworkID string `json:"artworkId"`
		} `json:"nowPlaying"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	np := body.NowPlaying
	if np == nil || np.Title != "晴天" || np.Artist != "周杰倫" || np.Album != "葉惠美" ||
		np.ArtworkID != "0123456789abcdef" {
		t.Fatalf("nowPlaying = %+v (%s)", np, rec.Body.String())
	}
}

func TestAPIStateOmitsNowPlayingWhenEmpty(t *testing.T) {
	h := newTestAPIHandler(&trustResetControl{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, loopbackRequest(http.MethodGet, "/api/state"))
	if got := rec.Body.String(); containsJSONKey(got, "nowPlaying") {
		t.Fatalf("empty state still names nowPlaying: %s", got)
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

func TestAPIArtworkServesAnnouncedPicture(t *testing.T) {
	pic := []byte("\xff\xd8\xff\xe0jpegbytes")
	control := &trustResetControl{artwork: pic, artworkType: "image/jpeg"}
	h := newTestAPIHandler(control)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, loopbackRequest(http.MethodGet, "/api/artwork"))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" ||
		string(rec.Body.Bytes()) != string(pic) {
		t.Fatalf("artwork = %d %q %d bytes", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}

	empty := newTestAPIHandler(&trustResetControl{})
	rec = httptest.NewRecorder()
	empty.ServeHTTP(rec, loopbackRequest(http.MethodGet, "/api/artwork"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("empty artwork returned %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, loopbackRequest(http.MethodPost, "/api/artwork"))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST artwork returned %d", rec.Code)
	}
}
