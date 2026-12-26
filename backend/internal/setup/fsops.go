//go:build windows

package setup

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

// ProgressFunc reports extraction progress: bytes written so far, total
// bytes, and the current file's relative path.
type ProgressFunc func(done, total int64, name string)

// ExtractPayload unpacks the installer payload zip into destDir, creating
// directories and replacing existing files. It returns the relative
// slash-separated file list, the directory list and the total uncompressed
// bytes. Files are written to a temporary name in the target folder and
// renamed into place so an interrupted copy never leaves a truncated file.
func ExtractPayload(payload []byte, destDir string, onProgress ProgressFunc) (files, dirs []string, totalBytes int64, err error) {
	zr, err := zip.NewReader(bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		return nil, nil, 0, fmt.Errorf("open payload: %w", err)
	}
	type entry struct {
		file *zip.File
		rel  string
	}
	var entries []entry
	dirSet := map[string]struct{}{}
	for _, f := range zr.File {
		rel := strings.ReplaceAll(f.Name, `\`, "/")
		if f.FileInfo().IsDir() {
			rel = strings.TrimSuffix(rel, "/")
			if rel == "" {
				continue
			}
			if !ValidRelativePath(rel) {
				return nil, nil, 0, fmt.Errorf("unsafe payload directory %q", f.Name)
			}
			dirSet[rel] = struct{}{}
			continue
		}
		if !ValidRelativePath(rel) {
			return nil, nil, 0, fmt.Errorf("unsafe payload path %q", f.Name)
		}
		entries = append(entries, entry{file: f, rel: rel})
		totalBytes += int64(f.UncompressedSize64)
		for d := path.Dir(rel); d != "." && d != ""; d = path.Dir(d) {
			dirSet[d] = struct{}{}
		}
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, nil, 0, err
	}
	var done int64
	for _, e := range entries {
		target := filepath.Join(destDir, filepath.FromSlash(e.rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return files, dirs, totalBytes, fmt.Errorf("%s: %w", e.rel, err)
		}
		if err := extractZipFile(e.file, target, &done, totalBytes, e.rel, onProgress); err != nil {
			return files, dirs, totalBytes, fmt.Errorf("%s: %w", e.rel, err)
		}
		files = append(files, e.rel)
	}
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	sort.Strings(files)
	sort.Strings(dirs)
	return files, dirs, totalBytes, nil
}

func extractZipFile(f *zip.File, target string, done *int64, total int64, rel string, onProgress ProgressFunc) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	tmp := target + ".tmp-install"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	buf := make([]byte, 128<<10)
	for {
		n, rerr := rc.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				out.Close()
				_ = os.Remove(tmp)
				return werr
			}
			*done += int64(n)
			if onProgress != nil {
				onProgress(*done, total, rel)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			out.Close()
			_ = os.Remove(tmp)
			return rerr
		}
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		// The destination can be replaced unless another process holds it open
		// (a MirrPane started with higher rights, a shell extension, a scanner,
		// or an old virtual camera image the rename above could not take). A
		// locked file cannot be overwritten or deleted, but it can be renamed
		// in place: move it aside, put the new file at the real name and have
		// the old image removed on the next boot (best effort; it needs
		// administrator rights) or by the next Setup or uninstall run.
		if _, statErr := os.Stat(target); statErr == nil {
			if aside, aerr := renameInstallAside(target); aerr == nil {
				if rerr := os.Rename(tmp, target); rerr == nil {
					_ = scheduleDeleteOnReboot(aside)
					return nil
				}
				_ = os.Rename(aside, target)
			}
		}
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// installAsideTag marks a file the installer moved out of the way because the
// destination was locked: <name>.old-install, then <name>.old-install.2, ...
const installAsideTag = ".old-install"

// renameInstallAside moves target to the first free aside name and returns the
// new path.
func renameInstallAside(target string) (string, error) {
	for n := 1; n <= 1000; n++ {
		aside := target + installAsideTag
		if n > 1 {
			aside = fmt.Sprintf("%s%s.%d", target, installAsideTag, n)
		}
		if _, err := os.Stat(aside); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if err := os.Rename(target, aside); err != nil {
			return "", err
		}
		return aside, nil
	}
	return "", errors.New("no free aside name")
}

// scheduleDeleteOnReboot asks Windows to delete path at the next restart
// (PendingFileRenameOperations). It needs administrator rights; without them
// the aside file stays until the next Setup run or the uninstaller removes it.
func scheduleDeleteOnReboot(path string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(p, nil, windows.MOVEFILE_DELAY_UNTIL_REBOOT)
}

// isInstallAsideName reports whether name is a file moved aside by
// renameInstallAside: <name>.old-install or <name>.old-install.<n>.
func isInstallAsideName(name string) bool {
	lower := strings.ToLower(name)
	i := strings.LastIndex(lower, installAsideTag)
	if i <= 0 {
		return false
	}
	rest := lower[i+len(installAsideTag):]
	if rest == "" {
		return true
	}
	if len(rest) < 2 || rest[0] != '.' {
		return false
	}
	for _, r := range rest[1:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// removeInstallAsides removes leftover files a previous install moved aside
// after finding them locked. A file that is still locked is skipped and
// removed on a later run.
func removeInstallAsides(appDir string, log *Logger) {
	_ = filepath.WalkDir(appDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if !strings.EqualFold(filepath.Clean(p), filepath.Clean(appDir)) {
				switch strings.ToLower(d.Name()) {
				case "config", "logs", "screenshots", "recordings":
					return filepath.SkipDir
				}
			}
			return nil
		}
		if isInstallAsideName(d.Name()) {
			removeFileLogged(p, log)
		}
		return nil
	})
}

// VcamAside records the previous virtual camera DLL moved out of the way
// before an upgrade, so a cancelled or failed install can put it back.
type VcamAside struct {
	DllPath string
	OldPath string
}

// PrepareVcamAside moves an existing virtual camera DLL aside. The filter DLL
// lives inside the install folder and stays mapped in every application that
// opened the camera (Discord, browsers, OBS). Such a process cannot release
// it while it runs: the file cannot be overwritten or deleted, but it can be
// renamed in place. The running applications keep the old code until they
// restart, and the app removes the stale image on a later launch.
func PrepareVcamAside(appDir, version string, log *Logger) (*VcamAside, error) {
	v := &VcamAside{DllPath: AppendPath(AppendPath(appDir, "virtual-camera"), "MirrPaneVirtualCamera.dll")}
	if _, err := os.Stat(v.DllPath); err != nil {
		return v, nil
	}
	dir := filepath.Dir(v.DllPath)
	counter := 1
	var old string
	for {
		if counter == 1 {
			old = filepath.Join(dir, "MirrPaneVirtualCamera.dll.old-"+version)
		} else {
			old = filepath.Join(dir, fmt.Sprintf("MirrPaneVirtualCamera.dll.old-%s.%d", version, counter))
		}
		if _, err := os.Stat(old); errors.Is(err, os.ErrNotExist) {
			break
		}
		counter++
		if counter > 1000 {
			return nil, userErr(ErrKeyVcamRename, v.DllPath, "Setup cannot update the virtual camera component because %s cannot be moved aside. Close the application using it and run Setup again.", v.DllPath)
		}
	}
	if err := os.Rename(v.DllPath, old); err != nil {
		return nil, userErr(ErrKeyVcamRename, v.DllPath, "Setup cannot update the virtual camera component because %s cannot be moved aside. Close the application using it and run Setup again.", v.DllPath)
	}
	v.OldPath = old
	log.Printf("Moved the previous virtual camera DLL aside to %s", old)
	return v, nil
}

// PostInstall removes the previous image if no process still has it loaded; a
// locked image stays until the app's next launch.
func (v *VcamAside) PostInstall(log *Logger) {
	if v == nil || v.OldPath == "" {
		return
	}
	if _, err := os.Stat(v.OldPath); err != nil {
		return
	}
	if err := os.Remove(v.OldPath); err == nil {
		log.Printf("Removed the previous virtual camera DLL %s", v.OldPath)
		v.OldPath = ""
	} else {
		log.Printf("Virtual camera DLL is loaded by another process; kept the previous image at %s", v.OldPath)
	}
}

// Rollback puts the previous image back when the install was cancelled or
// failed before the new files were fully in place.
func (v *VcamAside) Rollback(log *Logger) {
	if v == nil || v.OldPath == "" {
		return
	}
	if _, err := os.Stat(v.OldPath); err != nil {
		return
	}
	if _, err := os.Stat(v.DllPath); err == nil {
		if err := os.Remove(v.DllPath); err != nil {
			log.Printf("Could not remove the partial virtual camera DLL for rollback: %v", err)
			return
		}
	}
	if err := os.Rename(v.OldPath, v.DllPath); err == nil {
		log.Printf("Restored the previous virtual camera DLL: %s", v.DllPath)
		v.OldPath = ""
	} else {
		log.Printf("Could not restore the previous virtual camera DLL: %v", err)
	}
}

// ReleaseVcamDllForUninstall frees the live virtual camera DLL path. A
// streaming app may still have the filter loaded: the live DLL cannot be
// deleted then, but it can be renamed in place and left for the apps using it
// to exit. Previously moved-aside images that are no longer locked are
// removed here (the previous installer did this with an [UninstallDelete]
// .old-* rule).
func ReleaseVcamDllForUninstall(appDir, version string, log *Logger) {
	dir := AppendPath(appDir, "virtual-camera")
	live := AppendPath(dir, "MirrPaneVirtualCamera.dll")
	if _, err := os.Stat(live); err == nil {
		if err := os.Remove(live); err == nil {
			log.Printf("Deleted the virtual camera DLL before uninstall.")
		} else {
			counter := 1
			var aside string
			for {
				name := "MirrPaneVirtualCamera.dll.old-uninstall-" + version
				if counter > 1 {
					name = fmt.Sprintf("%s.%d", name, counter)
				}
				aside = AppendPath(dir, name)
				if _, err := os.Stat(aside); errors.Is(err, os.ErrNotExist) {
					break
				}
				counter++
				if counter > 1000 {
					aside = ""
					break
				}
			}
			if aside != "" {
				if err := os.Rename(live, aside); err == nil {
					log.Printf("Moved the loaded virtual camera DLL aside to %s", aside)
				} else {
					log.Printf("The virtual camera DLL is in use and could not be moved aside: %s", live)
				}
			}
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "MirrPaneVirtualCamera.dll.old-") {
			continue
		}
		if err := os.Remove(AppendPath(dir, e.Name())); err == nil {
			log.Printf("Removed previous virtual camera image %s", e.Name())
		}
	}
}

// removeFileLogged removes one file. Missing files are ignored; other
// failures are logged and reported.
func removeFileLogged(file string, log *Logger) bool {
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("Could not remove %s: %v", file, err)
		return false
	}
	return true
}

// removeFileRetry removes file, retrying briefly for a few seconds. The
// uninstaller needs it for its original unins000.exe, whose process exits
// right after spawning the temp copy.
func removeFileRetry(file string, timeout time.Duration, log *Logger) bool {
	deadline := time.Now().Add(timeout)
	for {
		err := os.Remove(file)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return true
		}
		if time.Now().After(deadline) {
			log.Printf("Could not remove %s: %v", file, err)
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// pruneDir removes dir only when it is already empty.
func pruneDir(dir string, log *Logger) {
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("Left %s in place: %v", dir, err)
	}
}
