//go:build windows

package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
)

// Manifest records what the installer placed in the install folder so the
// uninstaller (which carries no payload) can remove exactly the release files
// while keeping user data. It is stored next to the uninstaller as
// unins000.dat, the same name the previous Inno Setup installer used for its
// uninstall data; an upgrade replaces the old binary file with this JSON.
type Manifest struct {
	Version    string   `json:"version"`
	InstallDir string   `json:"installDir,omitempty"`
	Files      []string `json:"files"`
	Dirs       []string `json:"dirs,omitempty"`
	SizeKB     uint64   `json:"sizeKB,omitempty"`
	Tasks      []string `json:"tasks,omitempty"`
	Language   string   `json:"language,omitempty"`
}

// LoadManifest reads the uninstall manifest. A missing or unreadable file
// returns an error; callers uninstalling a legacy install fall back to the
// known release file names.
func LoadManifest(file string) (*Manifest, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	return &m, nil
}

// Write stores the manifest as compact JSON.
func (m *Manifest) Write(file string) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(file, data, 0o644)
}

// HasTask reports whether the recorded tasks include name (for the
// uninstaller: the installer records desktopicon only when it created the
// desktop shortcut).
func (m *Manifest) HasTask(name string) bool {
	if m == nil {
		return false
	}
	name = strings.ToLower(name)
	for _, t := range m.Tasks {
		if strings.ToLower(t) == name {
			return true
		}
	}
	return false
}

// ValidRelativePath reports whether a manifest or archive entry is a clean
// relative path that stays inside the install folder.
func ValidRelativePath(p string) bool {
	if p == "" || strings.ContainsRune(p, 0) {
		return false
	}
	p = strings.ReplaceAll(p, `\`, "/")
	if strings.HasPrefix(p, "/") || strings.Contains(p, ":") {
		return false
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return false
	}
	return true
}

// ErrNoManifest reports that no uninstall manifest exists.
var ErrNoManifest = errors.New("uninstall manifest missing")
