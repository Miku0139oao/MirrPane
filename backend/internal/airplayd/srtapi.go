package airplayd

import (
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	srt "github.com/datarhei/gosrt"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/Miku0139oao/MirrPane/backend/internal/config"
)

// maxSRTClientLimit is the largest caller limit the API accepts (0 means no
// limit). It matches the config normalization bound.
const maxSRTClientLimit = 64

// srtAPI owns the SRT output setting: it serves the srt.set control method
// and persists the bound port, passphrase, caller limit and bind address in
// config.json so the output starts again on the next launch.
type srtAPI struct {
	mu  *sync.Mutex
	cfg *config.Config
	dir string
	out *srtOutput
	ip  func() string
}

// srtState is the JSON contract of srt.set and the SRT fields of state. The passphrase is never returned; Encrypted reports whether one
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
	return &srtAPI{mu: &sync.Mutex{}, cfg: cfg, dir: dir, out: out, ip: ip}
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
	if port > 0 {
		// A listener pinned to one address answers on that address only.
		ip := opts.BindAddress
		if bind := net.ParseIP(ip); bind == nil || bind.IsUnspecified() {
			ip = ""
			if a.ip != nil {
				ip = a.ip()
			}
		}
		if ip != "" {
			st.URL = "srt://" + net.JoinHostPort(ip, strconv.Itoa(port))
		}
	}
	return st
}

func (a *srtAPI) set(params json.RawMessage) (srtState, error) {
	var req struct {
		Enabled     *bool   `json:"enabled"`
		Passphrase  *string `json:"passphrase"`
		MaxClients  *int    `json:"maxClients"`
		BindAddress *string `json:"bindAddress"`
	}
	if err := decodeParams(params, &req, maxSmallParams); err != nil {
		return srtState{}, err
	}
	if req.Enabled == nil {
		return srtState{}, airplayrpc.BadRequest("missing 'enabled'")
	}
	if a == nil || a.out == nil {
		return srtState{}, airplayrpc.Unavailable("SRT output unavailable")
	}

	if req.Passphrase != nil {
		pass := *req.Passphrase
		if pass != "" {
			if len(pass) < srt.MIN_PASSPHRASE_SIZE || len(pass) > srt.MAX_PASSPHRASE_SIZE {
				return srtState{}, airplayrpc.BadRequest("invalid 'passphrase': must be 10-80 bytes or empty")
			}
			if !utf8.ValidString(pass) || strings.ContainsRune(pass, 0) {
				return srtState{}, airplayrpc.BadRequest("invalid 'passphrase': contains invalid characters")
			}
		}
	}
	if req.MaxClients != nil {
		if *req.MaxClients < 0 || *req.MaxClients > maxSRTClientLimit {
			return srtState{}, airplayrpc.BadRequest("invalid 'maxClients': must be 0-64")
		}
	}
	var normalizedBind string
	if req.BindAddress != nil {
		bind := strings.TrimSpace(*req.BindAddress)
		if bind != "" {
			ip := net.ParseIP(bind)
			if ip == nil || strings.ContainsAny(bind, "% \t\r\n\x00") {
				return srtState{}, airplayrpc.BadRequest("invalid 'bindAddress': must be an IP address or empty")
			}
			bind = ip.String()
		}
		normalizedBind = bind
	}

	if a.mu == nil {
		a.mu = &sync.Mutex{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	opts := srtOptionsFromConfig(a.cfg)
	if a.cfg == nil {
		opts = a.out.Options()
	}
	if req.Passphrase != nil {
		opts.Passphrase = *req.Passphrase
	}
	if req.MaxClients != nil {
		opts.MaxClients = *req.MaxClients
	}
	if req.BindAddress != nil {
		opts.BindAddress = normalizedBind
	}

	prevOpts := a.out.Options()
	prevPort, _, _ := a.out.Status()
	wasRunning := prevPort > 0
	var prevCfg config.Config
	if a.cfg != nil {
		prevCfg = *a.cfg
	}
	restoreOutput := func() {
		_ = a.out.Configure(prevOpts)
		if wasRunning {
			if p, _, _ := a.out.Status(); p == 0 {
				_, _ = a.out.Start(prevPort)
			}
		} else {
			a.out.Stop()
		}
	}

	if err := a.out.Configure(opts); err != nil {
		restoreOutput()
		return srtState{}, airplayrpc.BadRequest("configure SRT output: %s", err.Error())
	}
	port := 0
	if *req.Enabled {
		p, err := a.out.Start(defaultSRTPort)
		if err != nil {
			restoreOutput()
			return srtState{}, airplayrpc.Internal("start SRT output: %s", err.Error())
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
		if a.cfg != nil {
			*a.cfg = prevCfg
		}
		restoreOutput()
		return srtState{}, airplayrpc.Internal("save config: %s", saveErr.Error())
	}
	return a.snapshot(), nil
}
