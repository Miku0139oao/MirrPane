package adb

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type fakeFileInfo struct {
	name string
	dir  bool
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() os.FileMode  { return 0o755 }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }

func TestFindOrderAndEnvOverride(t *testing.T) {
	norm := func(p string) string {
		return strings.ToLower(filepath.Clean(p))
	}

	t.Run("MIRRPANE_ADB authoritative valid", func(t *testing.T) {
		want := filepath.Join("D:", "tools", "adb.exe")
		got, err := findWith(findDeps{
			goos:   "windows",
			getenv: func(k string) string { return map[string]string{"MIRRPANE_ADB": want}[k] },
			lookPath: func(string) (string, error) {
				return `C:\other\adb.exe`, nil
			},
			executable: func() (string, error) { return `C:\app\mirrpane.exe`, nil },
			stat: func(p string) (os.FileInfo, error) {
				if norm(p) == norm(want) {
					return fakeFileInfo{name: "adb.exe"}, nil
				}
				return nil, os.ErrNotExist
			},
			glob: func(string) ([]string, error) { return nil, nil },
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if norm(got) != norm(want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("MIRRPANE_ADB bad path does not fall back", func(t *testing.T) {
		_, err := findWith(findDeps{
			goos:   "windows",
			getenv: func(k string) string { return map[string]string{"MIRRPANE_ADB": `Z:\missing\adb.exe`}[k] },
			lookPath: func(string) (string, error) {
				return `C:\path\adb.exe`, nil
			},
			executable: func() (string, error) { return `C:\app\mirrpane.exe`, nil },
			stat: func(p string) (os.FileInfo, error) {
				if norm(p) == norm(`C:\path\adb.exe`) {
					return fakeFileInfo{name: "adb.exe"}, nil
				}
				return nil, os.ErrNotExist
			},
			glob: func(string) ([]string, error) { return nil, nil },
		})
		if err == nil {
			t.Fatal("expected error for invalid MIRRPANE_ADB, got nil")
		}
		if !strings.Contains(err.Error(), "MIRRPANE_ADB") {
			t.Fatalf("error %q should mention MIRRPANE_ADB", err.Error())
		}
	})

	t.Run("PATH before WinGet and SDK", func(t *testing.T) {
		pathADB := filepath.Join("C:", "bin", "adb.exe")
		wingetADB := filepath.Join("C:", "Users", "u", "AppData", "Local", "Microsoft", "WinGet", "Packages", "Google.PlatformTools_1", "platform-tools", "adb.exe")
		got, err := findWith(findDeps{
			goos:       "windows",
			getenv:     func(k string) string { return map[string]string{"LOCALAPPDATA": `C:\Users\u\AppData\Local`}[k] },
			lookPath:   func(string) (string, error) { return pathADB, nil },
			executable: func() (string, error) { return "", os.ErrNotExist },
			stat: func(p string) (os.FileInfo, error) {
				if norm(p) == norm(pathADB) || norm(p) == norm(wingetADB) {
					return fakeFileInfo{name: "adb.exe"}, nil
				}
				return nil, os.ErrNotExist
			},
			glob: func(string) ([]string, error) { return []string{wingetADB}, nil },
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if norm(got) != norm(pathADB) {
			t.Fatalf("got %q, want %q", got, pathADB)
		}
	})

	t.Run("WinGet glob then SDK then UserProfile then ExeDir then C:\\platform-tools", func(t *testing.T) {
		localApp := filepath.Join("C:", "Users", "u", "AppData", "Local")
		userProf := filepath.Join("C:", "Users", "u2")
		exePath := filepath.Join("D:", "MirrPane", "mirrpane.exe")

		wingetADB := filepath.Join(localApp, "Microsoft", "WinGet", "Packages", "Google.PlatformTools_abc", "platform-tools", "adb.exe")
		sdkADB := filepath.Join(localApp, "Android", "Sdk", "platform-tools", "adb.exe")
		profSDKADB := filepath.Join(userProf, "AppData", "Local", "Android", "Sdk", "platform-tools", "adb.exe")
		exeADB := filepath.Join(filepath.Dir(exePath), "platform-tools", "adb.exe")
		rootADB := `C:\platform-tools\adb.exe`

		ordered := []string{wingetADB, sdkADB, profSDKADB, exeADB, rootADB}
		for i, target := range ordered {
			present := map[string]bool{}
			for _, candidate := range ordered[i:] {
				present[norm(candidate)] = true
			}
			got, err := findWith(findDeps{
				goos: "windows",
				getenv: func(k string) string {
					return map[string]string{
						"LOCALAPPDATA": localApp,
						"USERPROFILE":  userProf,
					}[k]
				},
				lookPath:   func(string) (string, error) { return "", errors.New("not in PATH") },
				executable: func() (string, error) { return exePath, nil },
				stat: func(p string) (os.FileInfo, error) {
					if present[norm(p)] {
						return fakeFileInfo{name: "adb.exe"}, nil
					}
					return nil, os.ErrNotExist
				},
				glob: func(string) ([]string, error) {
					if present[norm(wingetADB)] {
						return []string{wingetADB}, nil
					}
					return nil, nil
				},
			})
			if err != nil {
				t.Fatalf("step %d: unexpected error: %v", i, err)
			}
			if norm(got) != norm(target) {
				t.Fatalf("step %d: got %q, want %q", i, got, target)
			}
		}
	})
}

func TestParseDevicesOutput(t *testing.T) {
	fixture := strings.Join([]string{
		"* daemon not running; starting now at tcp:5037",
		"* daemon started successfully",
		"adb server version (41) doesn't match this client (39); killing...",
		"List of devices attached",
		"R5CT123456A            device product:dm1q model:SM_S911B device:dm1q transport_id:1",
		"192.168.1.42:5555      device product:husky model:Pixel 8 Pro device:husky transport_id:2",
		"adb-R5CT123456A-aBcDeF._adb-tls-connect._tcp\tdevice product:panther model:Pixel 7 device:panther transport_id:3",
		"emulator-5554          offline transport_id:4",
		"FA79X1A00123           unauthorized usb:1-2 transport_id:5",
		"0123 4567              device model:Space Serial Phone transport_id:6",
		"",
	}, "\r\n")

	devices, err := ParseDevicesOutput(fixture)
	if err != nil {
		t.Fatalf("ParseDevicesOutput failed: %v", err)
	}

	want := []Device{
		{Serial: "R5CT123456A", State: "device", Model: "SM_S911B"},
		{Serial: "192.168.1.42:5555", State: "device", Model: "Pixel 8 Pro"},
		{Serial: "adb-R5CT123456A-aBcDeF._adb-tls-connect._tcp", State: "device", Model: "Pixel 7"},
		{Serial: "emulator-5554", State: "offline", Model: ""},
		{Serial: "FA79X1A00123", State: "unauthorized", Model: ""},
		{Serial: "0123 4567", State: "device", Model: "Space Serial Phone"},
	}

	if len(devices) != len(want) {
		t.Fatalf("got %d devices (%+v), want %d (%+v)", len(devices), devices, len(want), want)
	}
	for i := range want {
		if devices[i] != want[i] {
			t.Errorf("device[%d] = %+v, want %+v", i, devices[i], want[i])
		}
	}
}

func TestParseDevicesOutputEmptyAndErrors(t *testing.T) {
	emptyFixture := "List of devices attached\n\n"
	devs, err := ParseDevicesOutput(emptyFixture)
	if err != nil {
		t.Fatalf("unexpected error for empty list: %v", err)
	}
	if len(devs) != 0 {
		t.Fatalf("got %d devices, want 0", len(devs))
	}

	if _, err := ParseDevicesOutput("garbage output without header\n"); err == nil {
		t.Fatal("expected error when header is missing")
	}
}

func TestParseMdnsServicesOutput(t *testing.T) {
	out := "List of discovered mdns services\r\n" +
		"adb-AAAA-BBBB\t_adb-tls-pairing._tcp\t192.168.1.50:37123\r\n" +
		"adb-AAAA-BBBB\t_adb-tls-connect._tcp\t192.168.1.50:5555\r\n"
	services, err := ParseMdnsServicesOutput(out)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(services) != 2 || services[0].Name != "adb-AAAA-BBBB" ||
		services[0].Type != "_adb-tls-pairing._tcp" || services[1].Address != "192.168.1.50:5555" {
		t.Fatalf("unexpected services: %+v", services)
	}

	// An instance name with spaces keeps everything before the type column.
	spaced := "List of discovered mdns services\nmy phone\t_adb._tcp\t10.0.0.2:5555\n"
	services, err = ParseMdnsServicesOutput(spaced)
	if err != nil || len(services) != 1 || services[0].Name != "my phone" || services[0].Address != "10.0.0.2:5555" {
		t.Fatalf("spaced name parse: %+v, %v", services, err)
	}

	if services, err := ParseMdnsServicesOutput("List of discovered mdns services\n\n"); err != nil || len(services) != 0 {
		t.Fatalf("empty list: %+v, %v", services, err)
	}

	if _, err := ParseMdnsServicesOutput("garbage without header\n"); err == nil {
		t.Fatal("expected error when header is missing")
	}
}

func TestParsePairGuid(t *testing.T) {
	if got := parsePairGuid("Successfully paired to 192.168.1.50:37123 [guid=adb-2C1A-3Q9F]\n"); got != "adb-2C1A-3Q9F" {
		t.Fatalf("guid = %q, want adb-2C1A-3Q9F", got)
	}
	if got := parsePairGuid("Already paired to this device.\n"); got != "" {
		t.Fatalf("guid = %q, want empty", got)
	}
}

func buildFakeADBBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	bin := filepath.Join(dir, "adb")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	code := `package main

import (
	"os"
	"os/exec"
	"strings"
	"time"
)

func main() {
	mode := os.Getenv("FAKE_ADB_MODE")
	args := os.Args[1:]
	joined := strings.Join(args, " ")
	switch {
	case joined == "devices -l":
		if mode == "devices_fail" {
			os.Stderr.WriteString("adb: failed to check server version\n")
			os.Exit(1)
		}
		if mode == "devices_daemon_holds_pipe" {
			daemon := exec.Command(os.Args[0], "sleep")
			daemon.Stdout, daemon.Stderr = os.Stdout, os.Stderr
			if err := daemon.Start(); err != nil {
				os.Exit(3)
			}
		}
		os.Stdout.WriteString("* daemon not running; starting now at tcp:5037\n")
		os.Stdout.WriteString("* daemon started successfully\n")
		os.Stdout.WriteString("List of devices attached\n")
		os.Stdout.WriteString("SER123\tdevice usb:1-1 model:Pixel 9 device:tokay transport_id:7\n")
	case len(args) >= 2 && args[0] == "connect":
		switch mode {
		case "connect_already":
			os.Stdout.WriteString("already connected to " + args[1] + "\n")
		case "connect_exit0_fail":
			os.Stdout.WriteString("cannot connect to " + args[1] + ": connection refused\n")
		case "connect_exit1_stderr":
			os.Stderr.WriteString("adb: connection refused by peer\n")
			os.Exit(1)
		default:
			os.Stdout.WriteString("connected to " + args[1] + "\n")
		}
	case len(args) >= 3 && args[0] == "pair":
		if mode == "pair_fail" {
			os.Stderr.WriteString("Failed: Wrong pairing code\n")
			os.Exit(1)
		}
		os.Stdout.WriteString("Successfully paired to " + args[1] + " [guid=adb-123]\n")
	case joined == "mdns services":
		if mode == "mdns_fail" {
			os.Stderr.WriteString("adb: mdns services unavailable\n")
			os.Exit(1)
		}
		os.Stdout.WriteString("List of discovered mdns services\n")
		os.Stdout.WriteString("adb-123\t_adb-tls-pairing._tcp\t192.168.1.50:37123\n")
		os.Stdout.WriteString("adb-123\t_adb-tls-connect._tcp\t192.168.1.50:5555\n")
	case len(args) >= 2 && args[0] == "disconnect":
		if mode == "disconnect_fail" {
			os.Stderr.WriteString("error: no such device '" + args[1] + "'\n")
			os.Exit(1)
		}
		os.Stdout.WriteString("disconnected " + args[1] + "\n")
	case len(args) >= 5 && args[0] == "-s" && args[2] == "forward" && args[3] == "tcp:0":
		os.Stdout.WriteString("27183\n")
	case len(args) >= 4 && args[0] == "-s" && args[2] == "forward" && args[3] == "--list":
		os.Stdout.WriteString(args[1] + " tcp:27183 localabstract:scrcpy_12345678\n")
	case len(args) >= 5 && args[0] == "-s" && args[2] == "forward" && args[3] == "--remove":
		os.Exit(0)
	case len(args) >= 5 && args[0] == "-s" && args[2] == "push":
		if mode == "push_fail" {
			os.Stderr.WriteString("adb: error: failed to copy\n")
			os.Exit(1)
		}
		if out := os.Getenv("FAKE_ADB_PUSH_OUT"); out != "" {
			_ = os.WriteFile(out, []byte(strings.Join(args, "\n")), 0o600)
		}
		os.Stdout.WriteString("pushed\n")
	case len(args) >= 5 && args[0] == "-s" && args[2] == "install" && args[3] == "-r":
		if out := os.Getenv("FAKE_ADB_INSTALL_OUT"); out != "" {
			_ = os.WriteFile(out, []byte(strings.Join(args, "\n")), 0o600)
		}
		switch mode {
		case "install_fail":
			os.Stdout.WriteString("Performing Streamed Install\n")
			os.Stderr.WriteString("adb: failed to install " + args[4] + ": Failure [INSTALL_FAILED_VERSION_DOWNGRADE: Downgrade detected: Update version code 1 is older than current 2]\n")
			os.Exit(1)
		case "install_failure_exit0":
			os.Stdout.WriteString("Performing Streamed Install\nFailure [INSTALL_FAILED_INSUFFICIENT_STORAGE]\n")
		case "install_parse_fail":
			os.Stdout.WriteString("Performing Streamed Install\n")
			os.Stderr.WriteString("adb: failed to install " + args[4] + ": Failure [INSTALL_PARSE_FAILED_MANIFEST_MALFORMED: Failed parse during installPackageLI]\n")
			os.Exit(1)
		case "install_plain_error":
			os.Stderr.WriteString("adb: failed to install: Error: Unknown option -r\n")
			os.Exit(1)
		default:
			os.Stdout.WriteString("Performing Streamed Install\nSuccess\n")
		}
	case len(args) >= 1 && args[0] == "sleep":
		time.Sleep(5 * time.Second)
	default:
		os.Stderr.WriteString("unexpected args: " + joined + "\n")
		os.Exit(2)
	}
}
`
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatalf("write fake adb: %v", err)
	}
	cmd := exec.Command("go", "build", "-o", bin, src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake adb: %v\n%s", err, out)
	}
	return bin
}

func TestClientWithFakeADB(t *testing.T) {
	// Build the fake adb before the deadline starts: a loaded machine can
	// spend most of it inside go build.
	bin := buildFakeADBBinary(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	client, err := New(bin)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	devs, err := client.Devices(ctx)
	if err != nil {
		t.Fatalf("Devices: %v", err)
	}
	if len(devs) != 1 || devs[0].Serial != "SER123" || devs[0].Model != "Pixel 9" || devs[0].State != "device" {
		t.Fatalf("unexpected devices: %+v", devs)
	}

	t.Run("Devices error surfaces stderr", func(t *testing.T) {
		t.Setenv("FAKE_ADB_MODE", "devices_fail")
		_, err := client.Devices(ctx)
		if err == nil || !strings.Contains(err.Error(), "failed to check server version") {
			t.Fatalf("expected stderr in error, got: %v", err)
		}
	})

	// A daemon started by the command can inherit its output pipes; the call
	// must still return with the output instead of waiting for the daemon.
	t.Run("Devices returns while a daemon holds the pipes", func(t *testing.T) {
		t.Setenv("FAKE_ADB_MODE", "devices_daemon_holds_pipe")
		start := time.Now()
		// The fake daemon lives 5 seconds; let it exit before the temp folder
		// holding its executable is removed.
		t.Cleanup(func() { time.Sleep(time.Until(start.Add(5500 * time.Millisecond))) })
		devs, err := client.Devices(ctx)
		if err != nil || len(devs) != 1 {
			t.Fatalf("Devices = %+v, %v", devs, err)
		}
		if elapsed := time.Since(start); elapsed > 4*time.Second {
			t.Fatalf("Devices waited %v for the daemon to release its pipes", elapsed)
		}
	})

	t.Run("Connect success and already connected", func(t *testing.T) {
		t.Setenv("FAKE_ADB_MODE", "")
		if err := client.Connect(ctx, "192.168.1.10:5555"); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		t.Setenv("FAKE_ADB_MODE", "connect_already")
		if err := client.Connect(ctx, "192.168.1.10:5555"); err != nil {
			t.Fatalf("Connect already connected: %v", err)
		}
	})

	t.Run("Connect failure exit 0 and exit 1", func(t *testing.T) {
		t.Setenv("FAKE_ADB_MODE", "connect_exit0_fail")
		if err := client.Connect(ctx, "192.168.1.10:5555"); err == nil || !strings.Contains(err.Error(), "cannot connect") {
			t.Fatalf("expected error on exit 0 cannot connect, got: %v", err)
		}

		t.Setenv("FAKE_ADB_MODE", "connect_exit1_stderr")
		if err := client.Connect(ctx, "192.168.1.10:5555"); err == nil || !strings.Contains(err.Error(), "connection refused by peer") {
			t.Fatalf("expected stderr in error, got: %v", err)
		}
	})

	t.Run("Pair returns the guid and Disconnect", func(t *testing.T) {
		t.Setenv("FAKE_ADB_MODE", "")
		guid, err := client.Pair(ctx, "192.168.1.10:37123", "123456")
		if err != nil {
			t.Fatalf("Pair: %v", err)
		}
		if guid != "adb-123" {
			t.Fatalf("Pair guid = %q, want adb-123", guid)
		}
		if err := client.Disconnect(ctx, "192.168.1.10:5555"); err != nil {
			t.Fatalf("Disconnect: %v", err)
		}

		t.Setenv("FAKE_ADB_MODE", "pair_fail")
		if guid, err := client.Pair(ctx, "192.168.1.10:37123", "000000"); err == nil || guid != "" || !strings.Contains(err.Error(), "Wrong pairing code") {
			t.Fatalf("expected pair stderr error with empty guid, got guid=%q err=%v", guid, err)
		}

		t.Setenv("FAKE_ADB_MODE", "disconnect_fail")
		if err := client.Disconnect(ctx, "192.168.1.10:5555"); err == nil || !strings.Contains(err.Error(), "no such device") {
			t.Fatalf("expected disconnect stderr error, got: %v", err)
		}
	})

	t.Run("MdnsServices", func(t *testing.T) {
		t.Setenv("FAKE_ADB_MODE", "")
		services, err := client.MdnsServices(ctx)
		if err != nil {
			t.Fatalf("MdnsServices: %v", err)
		}
		if len(services) != 2 {
			t.Fatalf("got %d services, want 2: %+v", len(services), services)
		}
		if services[0].Name != "adb-123" || services[0].Type != "_adb-tls-pairing._tcp" || services[0].Address != "192.168.1.50:37123" {
			t.Fatalf("unexpected pairing service: %+v", services[0])
		}
		if services[1].Type != "_adb-tls-connect._tcp" || services[1].Address != "192.168.1.50:5555" {
			t.Fatalf("unexpected connect service: %+v", services[1])
		}

		t.Setenv("FAKE_ADB_MODE", "mdns_fail")
		if _, err := client.MdnsServices(ctx); err == nil || !strings.Contains(err.Error(), "mdns services unavailable") {
			t.Fatalf("expected mdns stderr error, got: %v", err)
		}
	})

	t.Run("Forward helpers", func(t *testing.T) {
		t.Setenv("FAKE_ADB_MODE", "")
		port, err := client.Forward(ctx, "SER123", "tcp:0", "localabstract:scrcpy_12345678")
		if err != nil || port != 27183 {
			t.Fatalf("Forward = (%d, %v), want (27183, nil)", port, err)
		}
		entries, err := client.ForwardList(ctx, "SER123")
		if err != nil || len(entries) != 1 || entries[0].Local != "tcp:27183" {
			t.Fatalf("ForwardList = (%+v, %v)", entries, err)
		}
		if err := client.ForwardRemove(ctx, "SER123", "tcp:27183"); err != nil {
			t.Fatalf("ForwardRemove: %v", err)
		}
	})

	t.Run("PushMany", func(t *testing.T) {
		t.Setenv("FAKE_ADB_MODE", "")
		record := filepath.Join(t.TempDir(), "push-args.txt")
		t.Setenv("FAKE_ADB_PUSH_OUT", record)

		locals := []string{`C:\tmp\a.jpg`, `C:\tmp\b.jpg`}
		if err := client.PushMany(ctx, "SER123", locals, "/sdcard/Download/"); err != nil {
			t.Fatalf("PushMany: %v", err)
		}
		raw, err := os.ReadFile(record)
		if err != nil {
			t.Fatalf("read recorded push args: %v", err)
		}
		want := strings.Join([]string{"-s", "SER123", "push", locals[0], locals[1], "/sdcard/Download/"}, "\n")
		if got := string(raw); got != want {
			t.Fatalf("push args = %q, want %q", got, want)
		}

		t.Setenv("FAKE_ADB_MODE", "push_fail")
		err = client.PushMany(ctx, "SER123", []string{"a.jpg"}, "/sdcard/Download/")
		if err == nil || !strings.Contains(err.Error(), "failed to copy") {
			t.Fatalf("PushMany failure = %v, want adb stderr", err)
		}

		t.Setenv("FAKE_ADB_MODE", "")
		if err := client.PushMany(ctx, "", locals, "/sdcard/Download/"); err == nil || !strings.Contains(err.Error(), "empty serial") {
			t.Fatalf("PushMany empty serial = %v", err)
		}
		if err := client.PushMany(ctx, "SER123", nil, "/sdcard/Download/"); err == nil || !strings.Contains(err.Error(), "no local files") {
			t.Fatalf("PushMany empty locals = %v", err)
		}
	})

	t.Run("Install", func(t *testing.T) {
		t.Setenv("FAKE_ADB_MODE", "")
		record := filepath.Join(t.TempDir(), "install-args.txt")
		t.Setenv("FAKE_ADB_INSTALL_OUT", record)

		if err := client.Install(ctx, "SER123", `C:\tmp\app.apk`); err != nil {
			t.Fatalf("Install: %v", err)
		}
		raw, err := os.ReadFile(record)
		if err != nil {
			t.Fatalf("read recorded install args: %v", err)
		}
		want := strings.Join([]string{"-s", "SER123", "install", "-r", `C:\tmp\app.apk`}, "\n")
		if got := string(raw); got != want {
			t.Fatalf("install args = %q, want %q", got, want)
		}

		// A device-side rejection is a typed InstallError carrying the status
		// code and adb's explanation, even though adb also exited nonzero.
		t.Setenv("FAKE_ADB_MODE", "install_fail")
		err = client.Install(ctx, "SER123", `C:\tmp\app.apk`)
		var ie *InstallError
		if !errors.As(err, &ie) {
			t.Fatalf("Install failure = %v, want *InstallError", err)
		}
		if ie.Code != "INSTALL_FAILED_VERSION_DOWNGRADE" {
			t.Fatalf("InstallError.Code = %q", ie.Code)
		}
		if !strings.Contains(ie.Detail, "Downgrade detected") {
			t.Fatalf("InstallError.Detail = %q, want adb's explanation", ie.Detail)
		}
		if !strings.Contains(err.Error(), "INSTALL_FAILED_VERSION_DOWNGRADE") {
			t.Fatalf("error text = %q", err.Error())
		}

		// Parse failures carry their own INSTALL_PARSE_FAILED_* code.
		t.Setenv("FAKE_ADB_MODE", "install_parse_fail")
		err = client.Install(ctx, "SER123", `C:\tmp\app.apk`)
		var pe *InstallError
		if !errors.As(err, &pe) || pe.Code != "INSTALL_PARSE_FAILED_MANIFEST_MALFORMED" || !strings.Contains(pe.Detail, "Failed parse") {
			t.Fatalf("parse failure = %#v (%v)", pe, err)
		}

		// Some adb builds exit 0 while printing Failure [...]; that is still a
		// failure, with no detail when the bracket carries only the code.
		t.Setenv("FAKE_ADB_MODE", "install_failure_exit0")
		err = client.Install(ctx, "SER123", `C:\tmp\app.apk`)
		var ze *InstallError
		if !errors.As(err, &ze) || ze.Code != "INSTALL_FAILED_INSUFFICIENT_STORAGE" || ze.Detail != "" {
			t.Fatalf("exit-0 failure = %#v (%v)", ze, err)
		}

		// An error without any Failure summary is reported as a command error,
		// not an InstallError with a made-up code.
		t.Setenv("FAKE_ADB_MODE", "install_plain_error")
		err = client.Install(ctx, "SER123", `C:\tmp\app.apk`)
		var other *InstallError
		if err == nil || errors.As(err, &other) {
			t.Fatalf("plain error = %v, want a non-InstallError", err)
		}
		if !strings.Contains(err.Error(), "Unknown option") {
			t.Fatalf("plain error = %v, want adb stderr", err)
		}

		t.Setenv("FAKE_ADB_MODE", "")
		if err := client.Install(ctx, "", `C:\tmp\app.apk`); err == nil || !strings.Contains(err.Error(), "empty serial") {
			t.Fatalf("empty serial = %v", err)
		}
		if err := client.Install(ctx, "SER123", "  "); err == nil || !strings.Contains(err.Error(), "empty apk path") {
			t.Fatalf("empty path = %v", err)
		}
	})

	t.Run("Context timeout kills command", func(t *testing.T) {
		shortCtx, shortCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer shortCancel()
		_, _, err := client.run(shortCtx, "sleep")
		if err == nil {
			t.Fatal("expected timeout error")
		}
	})
}

func TestClientRejectsOptionLikeArgs(t *testing.T) {
	client := &Client{Path: "adb"}
	ctx := context.Background()
	if err := client.Connect(ctx, "-H"); err == nil {
		t.Error("Connect accepted option-like address")
	}
	if _, err := client.Pair(ctx, "-H", "123456"); err == nil {
		t.Error("Pair accepted option-like address")
	}
	if _, err := client.Pair(ctx, "127.0.0.1:37123", "-v"); err == nil {
		t.Error("Pair accepted option-like code")
	}
	if err := client.Disconnect(ctx, "--all"); err == nil {
		t.Error("Disconnect accepted option-like address")
	}
	if err := client.PushMany(ctx, "SER123", []string{"-z"}, "/sdcard/"); err == nil {
		t.Error("PushMany accepted option-like local path")
	}
	if err := client.PushMany(ctx, "SER123", []string{"a.jpg"}, "-r"); err == nil {
		t.Error("PushMany accepted option-like remote path")
	}
	if err := client.Install(ctx, "SER123", "-d"); err == nil {
		t.Error("Install accepted option-like apk path")
	}
}
