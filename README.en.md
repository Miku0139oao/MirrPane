<div align="center">

<img src="assets/logo.png" width="88" height="88" alt="MirrPane (鏡屏)">

# MirrPane (鏡屏)

**Turn your Windows PC into a wireless screen for iPhone and iPad — and mirror and control your Android phone in the same window.**

![Platform: Windows x64](https://img.shields.io/badge/Platform-Windows%20x64-0078D4?style=flat-square)
[![Release v0.10.13](https://img.shields.io/badge/Release-v0.10.13-2DA44E?style=flat-square)][release]
[![License: GPL-3.0](https://img.shields.io/badge/License-GPL--3.0-blue?style=flat-square)](https://github.com/Miku0139oao/MirrPane/blob/main/LICENSE)
[![Listed on Awesome MyGo](https://awesomemygo.dev/badge.svg)](https://awesomemygo.dev/apps/mirrpane)

[繁體中文](README.md) | **English**

**[Download Installer v0.10.13 (Recommended)][setup]** · [Portable, Full][win64] · [Portable, Lite][lite] · [User Guide](docs/guide.en.md) · [Roadmap & Known Issues](docs/roadmap.en.md) · [Benchmarks & Comparison](docs/benchmarks.en.md) · [Release Notes][release]

<sub>No admin rights · Portable writes no registry keys by default · Hardware-accelerated · Free &amp; open source</sub>

</div>

<p align="center">
  <img src="docs/images/waiting.png" width="90%" alt="MirrPane waiting screen showing the AirPlay and Android switcher on the left, the LAN address, and a three-step mirroring guide in the center">
</p>

---

## What MirrPane Can Do

No companion app on your phone, no ads, no clunky setup. Open MirrPane and your Windows PC is ready to receive your screen and audio.

| Feature | Why It's Handy |
| :--- | :--- |
| **iPhone / iPad Wireless Mirroring** | On the same Wi-Fi, open Control Center → Screen Mirroring and pick the receiver. AAC-ELD audio plays through native Windows `winmm waveOut` with live volume, mute, three jitter profiles (low latency / balanced / stable), and an output-device selector under Settings → Audio. |
| **Android Mirroring & Control** | Connect over USB debugging or Android 11+ wireless debugging, then tap, drag, scroll, and navigate right from your PC. Android 11+ audio plays in sync. **Screen-off control** (`Ctrl+O`) blanks the phone panel while mirroring and input keep working, and keeps the phone awake by default. Embeds scrcpy server 5.0.1; when `adb` is missing, the Android devices dialog downloads Google Platform Tools in one click (verified against the checksum in Google's repository manifest). Text clipboards sync both ways while mirroring, and files dropped on the window are copied to the phone's `Download` folder. |
| **Screen Recording (MP4 / MKV)** | Record from the toolbar or `Ctrl+R`. While recording, the button expands into a stop pill with a timer, and a `REC mm:ss` pill over the bottom of the picture shows live size and filename (visible even when the toolbar is hidden). Saves **MP4** (H.264 + AAC-LC 256 kbps) by default or **MKV** (lossless PCM; play it in VLC or MPV), with quality presets (高 / 標準 / 精簡), a custom filename template (e.g. `{date:yyyy-MM-dd}-{source}`) and a custom save folder. |
| **Native-Quality OBS Output** | Ships a native OBS plugin, `obs-plugin\MirrPaneOBS.dll`: install it with one click in Settings → Recording & OBS, then add the source **鏡屏 MirrPane（低延遲）** in OBS to receive the picture and sound straight from shared memory (GPU zero-copy when D3D11VA and OBS share the display adapter, even while the MirrPane window also shows the picture), with no encoding, network stream or FFmpeg probing — the lowest latency available. While mirroring it also serves a local HTTP-FLV stream on `127.0.0.1` (default `http://127.0.0.1:47821/live.flv`). Point an OBS Media Source at it to receive original H.264 + AAC-LC (192 kbps) instead of re-capturing a scaled window. A frameless video-only window is also available for OBS Window Capture (and can feed OBS Virtual Camera too). Strictly loopback-only. When nobody is watching (no OBS or SRT player connected), the live output itself does no encoding or sending; the default-on instant replay buffer, however, keeps re-encoding AirPlay pictures with the hardware H.264 encoder while mirroring (Android passthrough is unaffected; without a hardware encoder or with instant replay turned off nothing is encoded — see [User Guide 5.5](docs/guide.en.md#55-obs-output-native-quality)). Settings → Recording & OBS can also enable an SRT output (experimental; MPEG-TS on UDP 47822, with an optional SRT passphrase, client limit and bind interface). |
| **Virtual Camera (Douyin Live Companion and other apps)** | Built-in DirectShow virtual camera `virtual-camera\MirrPaneVirtualCamera.dll`: install it with one click in Settings → Recording & OBS → Virtual camera (by default it writes the machine-wide `HKLM\Software\Classes` registration through an administrator prompt, which apps running elevated such as 抖音直播伴侶 require; if you decline on a first install, it falls back to the current user's `HKCU\Software\Classes`), and **64-bit** DirectShow apps such as 抖音直播伴侶 can pick **鏡屏 MirrPane** straight from their camera source list without OBS. Pictures come from the same decoded shared memory with no re-encoding and no window capture. Video only (choose system audio in the app); the virtual camera reads its own dedicated `Local\MirrPaneVCam` shared-memory section (pre-scaled NV12), so the OBS plugin keeps its GPU zero-copy path and both run side by side (only an older filter that still reads the OBS section falls back to CPU-copied frames). See [User Guide: Virtual camera](docs/guide.en.md#56-virtual-camera-other-streaming-apps). |
| **Fast, Clean Native UI** | D3D11VA hardware decoding (with software fallback), native MyGo UI, and a single CGO-free `MirrPane.exe`. The interface is available in Traditional Chinese (default) and English; switch instantly under Settings → General → Language without restarting. Hide the toolbar in one click (`B`; hover within 40 DIP of the top edge or press `F10` to bring it back), with a six-tab Settings window (General, Graphics &amp; decoding, Picture, Audio, Recording &amp; OBS, and System), remembered window placement and size, automatic window aspect adjustment on rotation (can be turned off), snapshots (`Ctrl+S`) copied to the clipboard, and full keyboard shortcuts. |
| **Simple Install & Peace of Mind** | Choose a per-user installer or portable archives (settings stay in the app folder; no registry keys by default, only the HKCU Run entry when Launch at sign-in is enabled and the camera registration written when you press 安裝虛擬攝影機: machine-wide under `HKLM\Software\Classes` through an administrator prompt, or the current user's `HKCU\Software\Classes` if you decline a first install), with optional minimize-to-tray on close and launch at sign-in. Uninstalling keeps settings, logs, and screenshots by default (you can choose to delete them; recordings are always kept). Pinned FFmpeg runtime management auto-downloads and SHA-256-verifies on first launch for the lite build. Includes update checks, single-instance locking, optional manual approval, and a trusted-device list. |

> A quick note on encoding: Android video and AirPlay recordings started before the first picture **pass the original H.264 through unchanged**. Because iPhones only send keyframes when mirroring starts or rotates, mid-stream AirPlay recording re-encodes with Windows Media Foundation (selectable 高 / 標準 / 精簡 quality). On the live output (OBS / SRT), Android stays a passthrough; an AirPlay stream stays passthrough too for players already connected when mirroring starts (the opening keyframe is repeated 48 times so playback starts as soon as OBS finishes analysing, with no encoder wait), and only players that join later or reconnect are served by the pre-opened high-quality encoder, so a fresh keyframe can be sent on demand. MP4 recording converts in the background after you stop and keeps the `.mkv` file with a notice if conversion fails.

---

## Screenshots

<table>
  <tr>
    <td width="50%" align="center">
      <img src="docs/images/android-devices.png" alt="Android devices dialog listing USB device states and wireless debugging pairing fields">
      <br><sub><b>Android Devices</b> — USB status list and wireless debugging pairing</sub>
    </td>
    <td width="50%" align="center">
      <img src="docs/images/settings.png" alt="Settings window with six tabs: General, Graphics and decoding, Picture, Audio, Recording &amp; OBS, and System (screenshot from v0.10.3, before the System tab was added)">
      <br><sub><b>Settings</b> — General, Graphics &amp; decoding, Picture, Audio, Recording &amp; OBS, and System: six tabs (screenshot from v0.10.3)</sub>
    </td>
  </tr>
</table>

<p align="center">
  <img src="docs/images/android-live.png" width="76%" alt="Floating live toolbar with Android navigation controls over the built-in demo test pattern">
  <br><sub><b>Live Toolbar</b> — Android Back, Home, Recents, and Rotate controls (built-in demo test pattern)</sub>
</p>

<sub>* Screenshots are from v0.10.3; the mirrored picture uses the built-in demo test pattern. Starting with v0.10.6, Settings gains an additional System tab.</sub>

---

## Quick Start

Mirror in three steps:

1. **Download and launch** — Run the [Windows installer][setup] (recommended, no admin rights), or extract the [full portable][win64] / [lite portable][lite] archive and launch `MirrPane.exe`.
2. **Stay on the same network** — Allow **private networks** when Windows Firewall prompts you, and make sure your phone and PC share the same Wi-Fi / LAN.
3. **Select “鏡屏”** — On your iPhone or iPad, open **Control Center → Screen Mirroring** and pick **鏡屏**. Paired devices are trusted on first use automatically, so no PC confirmation is needed by default.

- **For Android**: enable USB or wireless debugging on the phone and pick it under **Android 裝置** on the waiting screen; if `adb` is missing, the dialog offers a one-click download (or install it with `winget install --id Google.PlatformTools -e`).
- **For OBS**: the native OBS plugin is the lowest-latency route — in **Settings → Recording & OBS → OBS output** press **安裝 OBS 外掛** (close OBS first), restart OBS, and add the source **鏡屏 MirrPane（低延遲）**; the picture and sound come straight from shared memory. Alternatively start mirroring first, then add a **Media Source** in OBS, uncheck **Local file**, and paste the URL from **Settings → Recording & OBS → OBS output** (default `http://127.0.0.1:47821/live.flv`, one-click copy; set Network Buffering to 0 and put `fpsprobesize=0` in FFmpeg Options). To use OBS's own virtual camera, feed the same Media Source into OBS and start **OBS Virtual Camera**; for Window Capture, open the frameless video-only window. See [User Guide: OBS Output](docs/guide.en.md#55-obs-output-native-quality) for setup and the latency notes.
- **For Douyin Live Companion and other streaming apps**: press **安裝虛擬攝影機** under Settings → Recording & OBS → Virtual camera (it asks for administrator rights to write the machine-wide registration; if you decline on a first install, it installs for the current user only), then pick **鏡屏 MirrPane** as the camera source in the app — no OBS needed (64-bit DirectShow apps only; video only, no audio; restart the app after installing). See [User Guide: Virtual camera](docs/guide.en.md#56-virtual-camera-other-streaming-apps).

---

## Which Download Should I Pick?

| Build | File | Best For |
| :--- | :--- | :--- |
| **Windows Installer (Recommended)** | [`MirrPane-0.10.13-setup.exe`][setup] | Most users. Per-user install to `%LOCALAPPDATA%\Programs\MirrPane` with no admin rights, a Start Menu shortcut, and an uninstall entry; uninstalling keeps settings by default (you can choose to delete them). |
| **Portable, Full** | [`MirrPane-0.10.13-win64.zip`][win64] | Zero install, writes no registry keys by default. Bundles the FFmpeg runtime so it runs offline straight after extracting. |
| **Portable, Lite** | [`MirrPane-0.10.13-win64-lite.zip`][lite] | Smallest download (~8 MB). Automatically fetches and SHA-256-verifies the pinned FFmpeg runtime on first launch, then runs offline. |

<sub>To verify a download, compare `Get-FileHash` output against the `.sha256` file beside it (for example, [`MirrPane-0.10.13-win64.zip.sha256`][checksum]). See [v0.10.13 Release Notes][release] or the [v0.10.13 Tagged Source][source-tag].</sub>

---

## Handy Shortcuts

| Key | Action | Key | Action |
| :--- | :--- | :--- | :--- |
| `F11` | Fullscreen | `Ctrl+R` | Start / stop recording |
| `Ctrl+T` | Always on top | `Ctrl+S` | Snapshot (also copied to the clipboard) |
| `B` | Hide / show toolbar (top 40 DIP or `F10` restores) | `Ctrl+O` | Android screen-off toggle |
| `M` | Mute | `Ctrl+,` / `Ctrl+K` | Open Settings |
| `I` | Performance HUD | `Ctrl+L` | Open Logs |
| `R` / `H` / `Z` | Rotate 90° / Flip / Fill window | `F1` / `?` | Full shortcut reference |

Full controls and UI walkthrough live in the [User Guide](docs/guide.en.md).

---

## Troubleshooting & FAQ

Quick links to the relevant sections of the [User Guide](docs/guide.en.md):

- **Phone cannot find MirrPane under Screen Mirroring?** Check same subnet, firewall access for private networks & UDP 5353, and VPN TUN mode → [Troubleshooting](docs/guide.en.md#8-troubleshooting) · [Firewall and VPN](docs/guide.en.md#firewall-and-vpn)
- **No sound or frequent disconnects?** Check the output device, toolbar mute, Windows volume mixer, Bluetooth headphones, or switch the jitter profile to **stable** → [Audio help](docs/guide.en.md#no-sound)
- **Android can't find `adb`, or shows unauthorized / offline?** Download `adb` in one click from the dialog, or verify Platform Tools, try a data-capable USB cable, or regenerate the wireless pairing code → [Android help](docs/guide.en.md#the-android-dialog-cannot-find-adb)
- **Where are files saved, and how do updates/uninstall work?** → [File locations](docs/guide.en.md#7-file-locations) · [Updating & uninstalling](docs/guide.en.md#9-updating-and-uninstalling)
- **Curious about future plans, known limitations, or how it compares?** → [Roadmap & Known Issues](docs/roadmap.en.md) · [Benchmarks & Comparison](docs/benchmarks.en.md)
- **Still stuck or found a bug?** → [GitHub Issues](https://github.com/Miku0139oao/MirrPane/issues) (include recent lines from `Ctrl+L` logs)

---

## Technical Details & Developer Info

Regular users can skip this section; expand below for architecture, CLI flags, local builds, and security details.

<details>
<summary><b>Architecture &amp; Core Design</b></summary>

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/mirrpane-architecture-dark.svg">
  <img src="assets/mirrpane-architecture-light.svg" alt="MirrPane system architecture: the iPhone reaches the MirrPane.exe receiver process (--airplayd) over RTSP control and a TCP mirror stream; decoded pictures reach the MyGo UI process of the same executable through shared memory, audio arrives as UDP RTP and plays through waveOut, and the UI talks to the receiver over stdio JSON-RPC on the child's stdin/stdout pipes" width="100%">
</picture>

- **One executable, two processes**: Both the MyGo UI and the AirPlay receiver live in the same `MirrPane.exe` (`CGO_ENABLED=0`). On launch the UI self-re-executes with `--airplayd` to run the receiver child, which exits alongside the UI.
- **Shared-memory frame pipeline**: FFmpeg DLLs are bound at runtime via `purego`. Decoded frames are published as NV12 planes into `Local\MirrPaneFrames-<pid>` (on the OBS plugin's GPU zero-copy path a DXGI shared texture is published instead and the UI is served the downloaded NV12 picture; RGBA is only the CPU fallback; a three-slot mailbox with event wake-ups, manual `--airplayd` runs default to `Local\MirrPaneFrames`). Minimizing or idling past one second pauses download, conversion, and publishing while keeping reference decoding and a 1 Hz probe frame alive.
- **Audio & live telemetry**: AAC-ELD audio plays via Windows `winmm waveOut`, with a ring buffer that gently catches up after Wi-Fi bursts. The receiver's `state` reply (fetched over stdio JSON-RPC) exposes fps, mean/p95 timings for decode/download/conversion/publish, adoption progress, and audio buffer metrics.
- **Recording & OBS output**: Pure-Go Matroska (MKV) and MP4 muxers write headers immediately and flush clusters as they close. OBS output streams HTTP-FLV over loopback to one or more clients (slow clients drop and restart from a keyframe) without interfering with recording.
- **Android**: Embeds the pinned [scrcpy](https://github.com/Genymobile/scrcpy) server 5.0.1 (Apache-2.0) and communicates over the system's `adb`.

</details>

<details>
<summary><b>Project Layout</b></summary>

<br>

```text
MirrPane/
├── .github/workflows/          # CI and release workflows
├── backend/                    # Go module: github.com/Miku0139oao/MirrPane/backend
│   ├── cmd/
│   │   ├── ffmpeg-setup/       # Shared FFmpeg DLL download, verification, and install
│   │   ├── mirrpane/           # Native MyGo desktop UI and self re-exec
│   │   ├── mirrpane-setup/     # Native MyGo setup wizard (embedded payload)
│   │   ├── mirrpane-unsetup/   # Native MyGo uninstaller (unins000.exe)
│   │   └── native-dll-check/   # Shared-memory protocol version check for native DLLs
│   ├── internal/
│   │   ├── adb/                # Android Platform Tools (adb) process and device discovery
│   │   ├── airplayd/           # Receiver entry point (--airplayd, recording, HTTP-FLV liveout)
│   │   ├── airplayrpc/         # stdio JSON-RPC control channel between UI and receiver
│   │   ├── audio/              # Audio stream reception, decryption, and AAC-ELD decoding
│   │   ├── audioout/           # Windows waveOut playback and jitter buffering
│   │   ├── config/             # config.json persistence
│   │   ├── decode/             # purego FFmpeg bindings and video/audio decoding
│   │   ├── dmap/               # AirPlay DAAP/DMAP metadata parsing
│   │   ├── fairplay/           # FairPlay key exchange and decryption
│   │   ├── ffmpeg/             # Runtime discovery, download, verification, and cache
│   │   ├── framefeed/          # Shared-memory frame reader used by the UI
│   │   ├── frames/             # Frame publication and shared-memory layout
│   │   ├── mdns/               # AirPlay mDNS / Bonjour advertisements and discovery
│   │   ├── mirror/             # Screen mirroring stream reception and Annex-B processing
│   │   ├── mpegts/             # MPEG-TS muxing (SRT output)
│   │   ├── obsfeed/            # Shared-memory feed for the OBS plugin and virtual camera
│   │   ├── pairing/            # AirPlay pair-setup / pair-verify
│   │   ├── platformtools/      # Android Platform Tools download and verification
│   │   ├── protocol/           # Device info, feature flags, and LAN interface selection
│   │   ├── receiver/           # Receiver coordination
│   │   ├── recname/            # Recording filename template expansion
│   │   ├── record/             # Pure-Go Matroska (MKV) / MP4 muxers and H.264 parsing
│   │   ├── rtsp/               # AirPlay RTSP control endpoints and packet parsing
│   │   ├── scrcpy/             # Android scrcpy v5.0.1 client and embedded server jar
│   │   ├── setup/              # Install/uninstall engine (extraction, process close, shortcuts, registry)
│   │   ├── trust/              # Trusted sender list persistence
│   │   ├── updatecheck/        # GitHub Releases version lookup and selection
│   │   └── yuv/                # CPU YCbCr→RGBA colour conversion
│   ├── go.mod
│   └── go.sum
├── assets/                     # Logo, Windows icon, and architecture diagrams
├── docs/                       # User guides, roadmap, benchmarks (zh-TW / en), and screenshots
├── installer/                  # installer build script (the MyGo setup wizard and uninstaller live in backend/cmd/mirrpane-setup and mirrpane-unsetup)
├── native-dlls.lock            # Pinned prebuilt OBS plugin and virtual camera DLL version and SHA-256
├── obs-plugin/                 # Native OBS plugin (C, libobs shared-memory source)
├── virtual-camera/             # DirectShow virtual camera (C++, shared-memory source filter)
├── scripts/                    # FFmpeg fetch, ABI gen, icon, license, installer build/test, benchmark, and capture scripts
├── third_party/                # Third-party notices and FFmpeg ABI maintenance docs
├── LICENSE                     # GPL-3.0 license
├── VERSION                     # Release version read by package.ps1
└── package.ps1                 # Build, package, and SHA256 script
```

</details>

<details>
<summary><b>Local Development &amp; Builds</b></summary>

<br>

Requirements: **Go `1.27.3+`** (`go.mod` selects the toolchain via `GOTOOLCHAIN=auto`) and Windows x64 PowerShell. Both the UI and receiver compile with `CGO_ENABLED=0` — no Visual Studio C++ or MinGW needed. Packaging uses the prebuilt OBS plugin and virtual camera DLLs pinned in `native-dlls.lock` by default (`scripts\native-dlls.ps1` downloads them and verifies the archive SHA-256, per-file hashes and shared-memory protocol version), so no C++ toolchain is required; only when changing `obs-plugin\` or `virtual-camera\` sources do you rebuild locally with `.\package.ps1 -RebuildNative`, which uses the MSVC x64 toolchain from Visual Studio 2022 Build Tools with the C++ workload.

1. **Fetch the pinned shared FFmpeg libraries** (SHA-256 verified):

   ```powershell
   .\scripts\fetch-ffmpeg.ps1 -Pinned
   ```

2. **Build and test the UI and backend**:

   ```powershell
   $env:CGO_ENABLED = '0'
   $env:MIRRPANE_FFMPEG_DIR = @(.\scripts\fetch-ffmpeg.ps1 -Pinned -PassThru)[-1]
   cd backend
   go build ./...
   go vet ./...
   go test ./...
   cd ..
   ```

   Launch the UI against any packaged folder containing a source-built `MirrPane.exe`:

   ```powershell
   cd backend
   $version = (Get-Content ..\VERSION -Raw).Trim()
   go run ./cmd/mirrpane -install-dir "..\dist\鏡屏-$version"
   ```

3. **Fetch or rebuild the OBS plugin and the virtual camera** (only needed when changing native sources):

   ```powershell
   .\scripts\native-dlls.ps1    # downloads the prebuilt DLLs pinned in native-dlls.lock and verifies them (package.ps1 calls this by default)
   .\obs-plugin\build.ps1      # builds obs-plugin\build\MirrPaneOBS.dll with MSVC and runs its C self-test
   .\virtual-camera\build.ps1  # builds virtual-camera\build\MirrPaneVirtualCamera.dll with MSVC and runs its C++ self-test
   ```

   Both `build.ps1` scripts need Visual Studio 2022 Build Tools (C++ workload) and remain the local manual rebuild entry points. When `obs-plugin\` or `virtual-camera\` sources change, the Native DLLs workflow (`.github\workflows\native.yml`) builds and self-tests them with MSVC, publishes an immutable `MirrPane-native-<fingerprint>-win64.zip`, and pins its checksum in `native-dlls.lock`. When loading, installing or detecting the bundled DLLs the app reads their exported shared-memory protocol identity (`MirrPaneShmProtocol` / `MirrPaneShmMagic`) and reports an explicit "incompatible version" state on a mismatch instead of silently failing. `package.ps1` stages the DLLs into the release archives under `obs-plugin\` and `virtual-camera\`; Settings → Recording & OBS installs them into OBS or installs the virtual camera with one click (machine-wide under `HKLM\Software\Classes` through a UAC prompt by default; the current user's `HKCU\Software\Classes` if you decline a first install).

4. **Package the release**:

   ```powershell
   .\package.ps1          # Full portable: dist\鏡屏-<version>\ and dist\MirrPane-<version>-win64.zip
   .\package.ps1 -Lite    # Lite portable: dist\MirrPane-<version>-win64-lite.zip
   ```

   Use `-Version 0.0.0-test1` for an isolated test build. `-RebuildNative` ignores the prebuilt package and rebuilds both DLLs from source with local MSVC before packaging (fails when the protocol version does not match). `installer\build-installer.ps1 -Version <version>` builds `MirrPane-<version>-setup.exe` with pure Go + MyGo (the packaged folder and the MyGo uninstaller are embedded; no external installer toolchain is needed). `scripts\test-installer.ps1` builds isolated test installers from the same sources and checks silent install, upgrade, a locked DLL, and uninstall in a temporary folder without touching a real installation.

   Portable zip entries are sorted by path and carry fixed timestamps, so rebuilding the same version with the same pinned dependencies produces the same archive bytes and SHA-256 (the installer still varies with the embedded Go build). Packaging builds in a unique `dist\.staging` directory and never overwrites a running folder; re-packaging preserves `config\`, `logs\`, `screenshots\`, and unknown user files, backing up the previous install to `dist\.staging\previous-*`. `-SkipBuild` is accepted for backwards compatibility and still runs cached builds.

5. **Refresh documentation screenshots (optional)**:

   ```powershell
   cd backend
   $version = (Get-Content ..\VERSION -Raw).Trim()
   go build -ldflags "-X main.appVersion=$version" -o ..\dist\MirrPane-demo\MirrPane.exe ./cmd/mirrpane
   cd ..
   .\scripts\capture-docs.ps1
   ```

   Demo mode skips starting the receiver so it can run alongside a live MirrPane window.

6. **CI validation**: Windows CI builds, tests, and packages with `CGO_ENABLED=0` using the prebuilt native DLLs pinned in `native-dlls.lock` (falling back to an MSVC source build only when they cannot be fetched), so Go-only or docs-only changes never trigger MSVC; native source changes are built, self-tested and published as a new prebuilt package by the Native DLLs workflow. CI then builds the installer and uninstaller with pure Go + MyGo and runs `scripts\test-installer.ps1` (isolated silent install/upgrade/uninstall smoke test). Linux CI runs protocol and crypto tests (including a 1,024-case FairPlay reference corpus) and cross-compiles the Windows binary. To rerun the Go benchmarks, run `.\scripts\run-benchmarks.ps1` (defaults to `-benchmem -count=5`, writing Markdown/JSON to `dist\benchmarks\`; see [Benchmarks](docs/benchmarks.en.md#rerunning-the-benchmarks)).

7. **Releases**: pushing a `v<version>` tag (matching `VERSION`) triggers the Release workflow, which builds and publishes an official release. Test builds push a `v<version>-beta.<n>` tag instead (for example `v0.10.12-beta.1`, with `VERSION` holding the upcoming official version `0.10.12`): they publish as a GitHub Pre-release, never become Latest, and are not offered by the default in-app update check (enable 接收測試版 under Settings → General to include them). One `VERSION` can carry any number of `-beta.1`, `-beta.2`… tags without spending official version numbers.

</details>

<details>
<summary><b>CLI Options (<code>--airplayd</code> &amp; UI)</b></summary>

<br>

**Receiver mode (`MirrPane.exe --airplayd`)** — can also be run directly for testing or offline replay captures (e.g. `MirrPane.exe --airplayd -v -record C:\temp\capture`):

| Option | Default | Description |
| :--- | :--- | :--- |
| `-name` | `"鏡屏"` | Receiver name used when creating the config for the first time |
| `-data` | `config` beside the exe | Directory for `config.json` and pairing keys |
| `-port` | `0` (prefers `7000`) | AirPlay control port (`0` tries `7000` first, then picks any free port) |
| `-live-port` | `47821` | Local HTTP-FLV port for OBS output (`0` picks a free one; falls back automatically if occupied) |
| `-width` | `0` | Virtual display width (`0` reads `config.json`) |
| `-height` | `0` | Virtual display height (`0` reads `config.json`) |
| `-fps` | `0` | Maximum advertised frame rate (`0` reads `config.json`) |
| `-record` | Empty | Save the raw H.264 mirroring stream to this folder for offline replay |
| `-shm` | `Local\MirrPaneFrames` | Shared-memory section name; the UI passes `Local\MirrPaneFrames-<pid>` |
| `-log` | Empty | Log file path (implies `-v`); defaults to `logs/airplayd.log` when unset |
| `-parent-pid` | `0` | Parent process ID (set by the UI so the receiver exits with it) |
| `-v` | `false` | Enable verbose logging |
| `-self-check` | `false` | Read-only system check (FFmpeg / hardware encoder / audio devices / adb / virtual camera / OBS plugin / ports / network); starts no receiver, downloads nothing and changes no settings |
| `-json` | `false` | With `-self-check`, print the report as JSON |
| `-self-check-log` | `false` | With `-self-check`, also write `logs\self-check.txt` |

**UI mode (`MirrPane.exe`)**:

| Option | Default | Description |
| :--- | :--- | :--- |
| `-install-dir` | Executable folder | Override install root (`config\` and `logs\`); required for `go run ./cmd/mirrpane` |
| `-shm` | `Local\MirrPaneFrames-<pid>` | Shared-memory section shared with the receiver child |
| `-demo` | `false` | Show a synthetic test picture without starting the receiver (bypasses single-instance lock) |
| `-demo-android` | `false` | With `-demo`, present the session as Android (scrcpy) |
| `-demo-waiting` | `false` | With `-demo`, start on the waiting screen |
| `-demo-devices` | `false` | With `-demo`, open the Android devices dialog with sample entries |
| `-demo-settings` | `false` | Open the Settings window on launch |
| `--version` | — | Print the version and exit |
| `--show` / `--hide` | — | Control the running window without focusing it |
| `--status` | — | Print the running instance's state as JSON (phase, source, recording, OBS, …) |
| `--toggle-record` / `--start-record` / `--stop-record` | — | Control recording in the running instance |
| `--screenshot` / `--disconnect` / `--mute` / `--unmute` | — | Control snapshot, disconnect and mute in the running instance |

Control commands read `config\control.json` (a per-user token file) and talk to the running instance; give one command at a time (an error is returned when MirrPane is not running). Examples: `MirrPane.exe --status`, `MirrPane.exe --toggle-record`.

</details>

<details>
<summary><b>FFmpeg Discovery &amp; Network Troubleshooting</b></summary>

<br>

**FFmpeg search order**: Shared DLLs are resolved only from explicit trusted locations — **never** `PATH` or the current working directory (DLL-planting defence):

1. `MIRRPANE_FFMPEG_DIR` (authoritative; an invalid path fails loudly with no fallback)
2. The executable's directory, its `ffmpeg/` subfolder, and the verified cache inside `ffmpeg/`
3. (Development) point `MIRRPANE_FFMPEG_DIR` explicitly at `third_party/ffmpeg/`

A static `ffmpeg.exe` alone does not supply the required DLLs. Supported DLL versions and ABI maintenance notes are in the [third-party runtime guide](third_party/README.md).

**TUN / VPN & device discovery**: MirrPane prefers Ethernet or Wi-Fi LAN interfaces with an IPv4 gateway (including Hyper-V external switches) and skips TUN adapters, `198.18.0.0/15`, and CGNAT ranges. If discovery fails, confirm both devices share a LAN, allow `MirrPane.exe` and UDP `5353` through Windows Firewall, and try pausing VPN TUN mode.

</details>

<details>
<summary><b>Security &amp; Privacy</b></summary>

<br>

- **Pairing & trust list**: Verifies sender pairing public keys and trusts new paired devices on first use in `config\trusted_senders.json` ([implementation](backend/internal/trust/store.go)). Enable manual approval in Settings (or `"requireApproval": true` in `config.json`) to confirm each new device; clear trusted devices anytime.
- **Key protection**: Windows DPAPI protects the receiver's pairing key seed, and file permissions restrict access to config and trust files.
- **Private control channel**: the UI controls the receiver over the child process's stdin/stdout pipes (newline-delimited JSON-RPC), so only the parent UI holding the pipes can control the receiver; OBS HTTP-FLV output binds `127.0.0.1` and rejects non-local requests. The UI process itself also runs a loopback HTTP listener for command-line control (`--status` etc.): a random port on `127.0.0.1` with a per-launch random token in the user-only file `config\control.json`, accepting only local `POST /control` requests carrying the right token, so it is unreachable from the LAN.
- **Android & updates**: Android sessions talk only to the selected device via local `adb`, validating serials and wireless addresses. Update checks read only public GitHub release metadata, upload nothing local, and can be disabled.
- **Portable footprint**: Portable builds keep settings, preferences, and keys inside the app folder. The exceptions are MyGo's shader cache under `%LOCALAPPDATA%\MyGo\ShaderCache`, the OBS plugin DLL written to `%ProgramData%\obs-studio\plugins\MirrPaneOBS\` when you press 安裝 OBS 外掛, the filter DLL copied to `%ProgramData%\MirrPane\virtual-camera\` and the DirectShow registration written when you press 安裝虛擬攝影機 (machine-wide under `HKLM\Software\Classes`, which needs administrator rights; the current user's `HKCU\Software\Classes` if you decline a first install). Enabling Launch at sign-in writes a single HKCU Run entry for the current user.

</details>

---

## License & Acknowledgements

MirrPane is licensed under [GPL-3.0](https://github.com/Miku0139oao/MirrPane/blob/main/LICENSE). Source lives at [Miku0139oao/MirrPane](https://github.com/Miku0139oao/MirrPane). Third-party notices are shipped in `THIRD_PARTY_LICENSES.txt` and documented in [third_party/README.md](third_party/README.md).

- **Main dependencies**: [`mygo`](https://github.com/egoist/mygo), [`purego`](https://github.com/ebitengine/purego), [`zeroconf`](https://github.com/grandcat/zeroconf), `howett.net/plist`, `golang.org/x/sys`, `github.com/google/uuid`, and the embedded [scrcpy](https://github.com/Genymobile/scrcpy) v5.0.1 server jar (Apache-2.0)
- **Thanks to**: [UxPlay](https://github.com/FDH2/UxPlay), [FFmpeg](https://ffmpeg.org/), [BtbN/FFmpeg-Builds](https://github.com/BtbN/FFmpeg-Builds), [scrcpy](https://github.com/Genymobile/scrcpy), and [MyGo](https://github.com/egoist/mygo)

[release]: https://github.com/Miku0139oao/MirrPane/releases/tag/v0.10.13
[win64]: https://github.com/Miku0139oao/MirrPane/releases/download/v0.10.13/MirrPane-0.10.13-win64.zip
[checksum]: https://github.com/Miku0139oao/MirrPane/releases/download/v0.10.13/MirrPane-0.10.13-win64.zip.sha256
[setup]: https://github.com/Miku0139oao/MirrPane/releases/download/v0.10.13/MirrPane-0.10.13-setup.exe
[lite]: https://github.com/Miku0139oao/MirrPane/releases/download/v0.10.13/MirrPane-0.10.13-win64-lite.zip
[source-tag]: https://github.com/Miku0139oao/MirrPane/tree/v0.10.13
