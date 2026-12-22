package airplayd

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"sync"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
)

// srtAPI owns the SRT output setting: it serves POST /api/srt and persists
// the bound port in config.json so the output starts again on the next launch.
type srtAPI struct {
	mu  sync.Mutex
	cfg *config.Config
	dir string
	out *srtOutput
	ip  func() string
}

// srtState is the JSON contract of POST /api/srt and the SRT fields of
// /api/state.
type srtState struct {
	Enabled bool   `json:"enabled"`
	Port    int    `json:"port,omitempty"`
	URL     string `json:"url,omitempty"`
	Clients int    `json:"clients,omitempty"`
	Error   string `json:"error,omitempty"`
}

func newSRTAPI(cfg *config.Config, dir string, out *srtOutput, ip func() string) *srtAPI {
	return &srtAPI{cfg: cfg, dir: dir, out: out, ip: ip}
}

func (a *srtAPI) snapshot() srtState {
	if a == nil || a.out == nil {
		return srtState{}
	}
	port, clients, errMsg := a.out.Status()
	st := srtState{Enabled: port > 0, Port: port, Clients: clients, Error: errMsg}
	if port > 0 && a.ip != nil {
		if ip := a.ip(); ip != "" {
			st.URL = "srt://" + net.JoinHostPort(ip, strconv.Itoa(port))
		}
	}
	return st
}

func (a *srtAPI) handleSet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if !decodeAPIJSON(w, r, &req) {
		return
	}
	if req.Enabled == nil {
		http.Error(w, "missing 'enabled'", http.StatusBadRequest)
		return
	}
	if a == nil || a.out == nil {
		http.Error(w, "SRT output unavailable", http.StatusServiceUnavailable)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	port := 0
	if *req.Enabled {
		p, err := a.out.Start(defaultSRTPort)
		if err != nil {
			http.Error(w, "start SRT output: "+err.Error(), http.StatusInternalServerError)
			return
		}
		port = p
	} else {
		a.out.Stop()
	}
	if a.cfg != nil {
		a.cfg.SRTPort = port
	}
	var saveErr error
	switch {
	case a.cfg == nil:
		saveErr = errors.New("config unavailable")
	case a.dir == "":
		saveErr = errors.New("config directory unavailable")
	default:
		saveErr = a.cfg.Save(a.dir)
	}
	if saveErr != nil {
		http.Error(w, "save config: "+saveErr.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(a.snapshot())
}
