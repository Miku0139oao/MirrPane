package airplayd

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	srt "github.com/datarhei/gosrt"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
)

// maxSRTClientLimit is the largest caller limit the API accepts (0 means no
// limit). It matches the config normalization bound.
const maxSRTClientLimit = 64

// srtAPI owns the SRT output setting: it serves POST /api/srt and persists
// the bound port, passphrase, caller limit and bind address in config.json so
// the output starts again on the next launch.
type srtAPI struct {
	mu  sync.Mutex
	cfg *config.Config
	dir string
	out *srtOutput
	ip  func() string
}

// srtState is the JSON contract of POST /api/srt and the SRT fields of
// /api/state. The passphrase is never returned; Encrypted reports whether one
// is configured.
type srtState struct {
	Enabled     bool   `json:"enabled"`
	Port        int    `json:"port,omitempty"`
	URL         string `json:"url,omitempty"`
	Clients     int    `json:"clients,omitempty"`
	Encrypted   bool   `json:"encrypted,omitempty"`
	MaxClients  int    `json:"maxClients,omitempty"`
	BindAddress string `json:"bindAddress,omitempty"`
	Error       string `json:"error,omitempty"`
}

func newSRTAPI(cfg *config.Config, dir string, out *srtOutput, ip func() string) *srtAPI {
	if out != nil && cfg != nil {
		// Apply the persisted SRT options before main.go starts the output for
		// a non-zero saved port. Invalid values were already normalized by
		// config.Load; a closed output fails Configure, which Start reports.
		_ = out.Configure(srtOptionsFromConfig(cfg))
	}
	return &srtAPI{cfg: cfg, dir: dir, out: out, ip: ip}
}

// srtOptionsFromConfig maps the persisted SRT settings onto listener options.
func srtOptionsFromConfig(cfg *config.Config) srtOptions {
	if cfg == nil {
		return srtOptions{}
	}
	return srtOptions{
		Passphrase:  cfg.SRTPassphrase,
		MaxClients:  cfg.SRTMaxClients,
		BindAddress: cfg.SRTBindAddress,
	}
}

func (a *srtAPI) snapshot() srtState {
	if a == nil || a.out == nil {
		return srtState{}
	}
	port, clients, errMsg := a.out.Status()
	opts := a.out.Options()
	st := srtState{
		Enabled:     port > 0,
		Port:        port,
		Clients:     clients,
		Encrypted:   opts.Passphrase != "",
		MaxClients:  opts.MaxClients,
		BindAddress: opts.BindAddress,
		Error:       errMsg,
	}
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
		Enabled     *bool   `json:"enabled"`
		Passphrase  *string `json:"passphrase"`
		MaxClients  *int    `json:"maxClients"`
		BindAddress *string `json:"bindAddress"`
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

	opts := srtOptionsFromConfig(a.cfg)
	if a.cfg == nil {
		opts = a.out.Options()
	}
	if req.Passphrase != nil {
		pass := *req.Passphrase
		if pass != "" {
			if len(pass) < srt.MIN_PASSPHRASE_SIZE || len(pass) > srt.MAX_PASSPHRASE_SIZE {
				http.Error(w, "invalid 'passphrase': must be 10-80 bytes or empty", http.StatusBadRequest)
				return
			}
			if !utf8.ValidString(pass) || strings.ContainsRune(pass, 0) {
				http.Error(w, "invalid 'passphrase': contains invalid characters", http.StatusBadRequest)
				return
			}
		}
		opts.Passphrase = pass
	}
	if req.MaxClients != nil {
		if *req.MaxClients < 0 || *req.MaxClients > maxSRTClientLimit {
			http.Error(w, "invalid 'maxClients': must be 0-64", http.StatusBadRequest)
			return
		}
		opts.MaxClients = *req.MaxClients
	}
	if req.BindAddress != nil {
		bind := strings.TrimSpace(*req.BindAddress)
		if bind != "" {
			ip := net.ParseIP(bind)
			if ip == nil || strings.ContainsAny(bind, "% \t\r\n\x00") {
				http.Error(w, "invalid 'bindAddress': must be an IP address or empty", http.StatusBadRequest)
				return
			}
			bind = ip.String()
		}
		opts.BindAddress = bind
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.out.Configure(opts); err != nil {
		http.Error(w, "configure SRT output: "+err.Error(), http.StatusBadRequest)
		return
	}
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
		a.cfg.SRTPassphrase = opts.Passphrase
		a.cfg.SRTMaxClients = opts.MaxClients
		a.cfg.SRTBindAddress = opts.BindAddress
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
