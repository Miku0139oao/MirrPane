# MirrPane Roadmap & Known Issues

[繁體中文](roadmap.md)

> This page collects the current state of MirrPane, what is new in the latest release, near-term plans, large wishlist items that are under evaluation or not planned, and known issues. Items and priorities may change between releases; shipped behaviour is defined by [Releases](https://github.com/Miku0139oao/MirrPane/releases) and the [User Guide](guide.en.md).

## Current state: what 0.10.x delivered

The recent 0.10.x releases grew MirrPane from an AirPlay-only receiver into a desktop tool that can record, feed OBS and act as a virtual camera:

| Version | Highlights |
| :--- | :--- |
| 0.10.0 | Screen recording: lossless H.264 + PCM capture for AirPlay and Android (written to Matroska first). |
| 0.10.1 | Choose the recording folder; AirPlay recordings started mid-stream re-encode with the Media Foundation H.264 encoder; the FFmpeg runtime includes the Media Foundation encoder. |
| 0.10.2 | Recordings default to MP4 (H.264 + AAC-LC) with quality presets (高 / 標準 / 精簡) and conversion progress; new native-quality local HTTP-FLV stream for OBS (Media Source). |
| 0.10.3 | Hardware H.264 encoder (software fallback), smoother AirPlay frames (reusable D3D11VA download frame), MP4 compatibility fix for Windows Media Player, refreshed UI (graphite palette, card-based settings, dedicated Recording & OBS tab). |
| 0.10.4 | Shorter keyframe interval for the live OBS stream (0.5 s), MKV cleanup retries, custom recording filename templates. |
| 0.10.5 | Lower live-output and landscape latency: asynchronous encoding, parallel NV12/YUV420P→RGBA conversion, encoder pre-open, wall-clock keyframes every 500 ms, and an AAC track in every FLV stream; also fixes a crash when encoders were opened concurrently on machines without a hardware encoder. Measured numbers are in [Benchmarks](benchmarks.en.md). |
| 0.10.6 | Audio output device selection, one-click Android `adb` download, frameless OBS video-only window, snapshots copied to the clipboard, automatic window aspect on rotation, tray residency and launch at sign-in, and the new System settings tab. |
| 0.10.7 | SRT output (experimental), Android clipboard sync and drag-and-drop file transfer, and a shorter wait before OBS shows its first picture: the keyframe burst starts at the consumer's first keyframe, Android passthrough keeps asking the phone for keyframes, and the hardware encoder makes a keyframe every 0.25 s. |
| 0.10.8 | Shorter OBS / SRT start wait: AirPlay repeats its opening keyframe for a consumer that is already connected (first picture in about 0.05 s, without waiting for the encoder), the encoder is pre-opened in the background, the keyframe burst is counted in pictures (48), and the SRT settings card now updates as soon as SRT is enabled. |
| 0.10.9 | Native OBS plugin (`MirrPaneOBS.dll`): OBS reads MirrPane's pictures and audio straight from shared memory, with no encoding, network or FFmpeg probing; GPU zero-copy when D3D11VA decoding runs on the same adapter as OBS and the MirrPane window is not displaying the picture; one-click install under Settings → Recording & OBS. |
| 0.10.10 | Performance work: lower latency and CPU use across the picture, UI, Android input and recording paths; GPU shared textures are released when a stream ends; the decoder opens in the background (control channel ready (ready event) in about 0.04–0.06 s); portable builds shrink by about 1.5 MB. Measured numbers are in [Benchmarks](benchmarks.en.md). |
| 0.10.11 | Fixes the washed-out OBS plugin picture on the GPU zero-copy path (the shared texture is now TYPELESS so OBS samples it through an sRGB view); streamlines the Recording & OBS settings tab: long explanations move into tooltips and expandable 檔名參數說明 / OBS 設定說明 panels, and the duplicate video-only window button is gone. |
| 0.10.12 | Built-in DirectShow virtual camera, 鏡屏 MirrPane: 64-bit apps can use the MirrPane picture directly, installed with one click under Settings → Recording & OBS (writes only to HKCU, no admin rights; apps that read only machine-wide registrations, such as 抖音直播伴侶, could not see it until 0.10.13) without going through OBS; performance and experience work: the OBS plugin caches opened shared textures, GPU completion timeouts retry after 200 ms, default audio device switches are followed in about 250 ms while playing, volume / mute changes apply immediately, Android pushes several files in one go, plus a round of UI and shutdown fixes; measured numbers are in [Benchmarks](benchmarks.en.md). |
| 0.10.13 | Virtual camera installs now default to the machine-wide `HKLM\Software\Classes` registration through a UAC prompt (the same location as OBS Virtual Camera), so 抖音直播伴侶 can find and use 鏡屏 MirrPane after a restart; declining the prompt on a fresh install (no machine-wide registration yet) falls back to the current user's `HKCU\Software\Classes`, shown as 已安裝（僅目前使用者） with an 安裝到全系統 button; updating, reinstalling or removing a machine-wide registration also needs administrator rights and declining leaves it unchanged; every successful change asks running apps to re-enumerate devices. |
| 0.10.14 | Dedicated virtual camera shared-memory section with NV12 straight through; recording worker and crash recovery, audio-only, auto-record and instant replay buffer; English interface and Android text input; SRT passphrase and client limit; one-click update and beta channel; stdio JSON-RPC control channel; installer rewritten in pure Go + MyGo. |

## New in 0.10.14

The main 0.10.14 changes (pre-releases started at v0.10.14-beta.1; see the [release notes on GitHub Releases](https://github.com/Miku0139oao/MirrPane/releases) for the full list):

- **Virtual camera and native components**: the virtual camera now reads its own shared-memory section `Local\MirrPaneVCam` (independent of the OBS plugin, which keeps GPU zero-copy), and the receiver pre-scales to the camera's requested size and publishes NV12 straight through (the filter converts it to the negotiated YUY2/RGB24); fixes Discord failing to use the virtual camera (Smart Tee graphs: `NotifyAllocator` and `QueryAccept`); the OBS plugin and virtual camera are built ahead of time by the Native DLLs workflow with pinned SHA-256, so Go-only or docs-only changes no longer trigger MSVC builds in CI.
- **Recording and streaming**: recording writes to disk through a dedicated worker; a journal restores recordings left by a crash or an interrupted update; new audio-only recording, always re-encode at recording quality, and auto-record on connect; MP4 encodes AAC while capturing; new instant replay buffer (15 / 30 / 60 s, `Ctrl+Shift+R` saves at once); SRT passphrase encryption (DPAPI-protected), client limit and bind interface.
- **Android**: `F2` text input box and `Ctrl+Shift+V` paste, drag-and-drop APK install, mirroring quality settings, auto-reconnect, batched input events, IPv6 wireless debugging and remembered wireless addresses, resumed/retried/cancelled `adb` downloads.
- **UI and updates**: English interface (Settings → General → Language); one-click update (downloads `setup.exe`, verifies SHA-256, silent install and relaunch) with an opt-in beta channel; background update notices; virtual camera removal and OBS plugin install move to a background worker.
- **Control channel**: the UI and receiver now talk over stdio JSON-RPC on stdin/stdout; the receiver's loopback HTTP control API (`/api/*`), its random token and `-api-port` were removed (OBS HTTP-FLV, SRT and the UI's existing command-line control listener on `127.0.0.1` with its `config\control.json` token are unchanged).
- **Installer**: the setup wizard and uninstaller were rewritten in pure Go + MyGo (no more Inno Setup); updates ask MirrPane in the same folder to exit normally through the update event and move a loaded virtual camera DLL aside; compatible switches include `/VERYSILENT`, `/SILENT`, `/SUPPRESSMSGBOXES`, `/DIR=`, `/TASKS=`, `/LOG=`, `/DELETEUSERDATA`, `/LANG=`; the installer is about 26 MB.

## Planned (near term)

- **More benchmarks**: reproducible measurements and methodology for more resolutions, Android sessions and players (OBS / VLC / ffplay); see [Benchmarks](benchmarks.en.md) for what exists today.
- **More troubleshooting cases**: expand the firewall, router and VPN notes from real reports (see [Firewall and VPN](guide.en.md#firewall-and-vpn) for what exists today).

## Under evaluation / not planned

These are the large wishlist items and where each stands (what is supported, the concrete reason for the rest, and any workaround):

| Request | Status | Why, and what you can do instead |
| :--- | :--- | :--- |
| Wired iOS mirroring (USB Lightning / USB-C) | Not planned | Would require talking to the device over usbmux and implementing a QuickTime receiver (media stream and H.264 packaging) — a project of its own. Nothing is scheduled; wireless AirPlay covers most cases. |
| Multiple devices mirroring at once / split screen | Not planned | The receiver and shared-memory frame pipeline are designed around a single source (AirPlay and Android are mutually exclusive); concurrent sessions would need a new decode, display and audio-mixing architecture. |
| Miracast / Google Cast | Not planned | Different protocol stacks (Wi-Fi Direct, the Cast protocols) that share almost nothing with the AirPlay implementation; only AirPlay and Android ADB are supported. |
| HEVC / HDR / high refresh rates (e.g. 120 Hz) | Under evaluation, not implemented | The whole chain (capability advertisement, decoding, colour conversion, recording and OBS muxing) is built around H.264 8-bit SDR at an advertised maximum of 60 fps; supporting more needs end-to-end negotiation and packaging work, not a local change. |
| Two-way audio / microphone | Not planned | AirPlay microphone input is not implemented, and there is no Windows microphone capture or return path; Android microphone forwarding is not implemented either. |
| Cross-device clipboard and drag-and-drop | Android supported; iOS not planned | During Android mirroring, text is synced both ways between the PC and phone clipboards, and files dropped on the mirroring window are copied straight into the phone's `Download` folder (see [User Guide 4.5](guide.en.md#45-operating-android-with-mouse-and-keyboard)). iOS has no system-level path without a companion app on the phone, which conflicts with the “no app on your phone” product direction. |
| OBS SRT / NDI output | SRT output supported (experimental); NDI not planned | Settings → Recording & OBS → SRT output starts an SRT listener (UDP 47822) that remuxes the live output to MPEG-TS (H.264 + AAC) for VLC, ffmpeg or mpv to connect to as `srt://<IP>:47822`; by default it listens on all interfaces without encryption, so enable it only on a trusted LAN; SRT advanced options add passphrase encryption (DPAPI-protected), a client limit and a bind interface (see [User Guide 5.5](guide.en.md#55-obs-output-native-quality)). NDI needs a licensed SDK and runtime and is not planned. |
| Built-in virtual camera | Supported (DirectShow, 64-bit) | A built-in DirectShow virtual camera, 鏡屏 MirrPane: install it with one click in Settings → Recording & OBS → Virtual camera; by default it writes the machine-wide `HKLM\Software\Classes` registration through an administrator prompt (declining on a fresh install writes the current user's `HKCU\Software\Classes`, the card reads **已安裝（僅目前使用者）** and offers **安裝到全系統**; updating, reinstalling or removing a machine-wide registration also needs administrator rights), and 64-bit apps such as 抖音直播伴侶 can pick it after a restart (no signing needed). Pictures come from decoded shared memory; video only, no audio; 32-bit DirectShow apps may still list the camera but cannot open it. A Media Foundation Virtual Camera variant (which needs packaging and signing) is not implemented. See [User Guide 5.6](guide.en.md#56-virtual-camera-other-streaming-apps). |
| Event-driven WASAPI audio backend | Under evaluation, not implemented | Audio output currently uses `winmm waveOut`; the evaluation and design for an event-driven WASAPI backend (`IAudioClient3`, `IMMNotificationClient`) is in [docs/design/wasapi-audio.md](design/wasapi-audio.md) and is not implemented yet. |
| AirPlay timing (NTP responder) | Under evaluation, not implemented | The timing port advertised in `/info` currently only receives and discards packets (a placeholder UDP socket) and does not answer NTP time queries yet; AirPlay mirroring and audio playback work without it. |

**OBS Virtual Camera**: add a Media Source in OBS pointing at the MirrPane live output (Network Buffering 0, FFmpeg Options `fpsprobesize=0`), then press **Start Virtual Camera** in OBS so other apps can also use the MirrPane picture as a camera (OBS Virtual Camera carries video only; choose system audio in the app for sound). Step-by-step instructions are in [User Guide 5.5](guide.en.md#55-obs-output-native-quality).

## Known issues

### Known limitations (not supported)

- **No AirPlay 2, HEVC or HDR**: mirroring is AirPlay 1-style H.264, SDR, with an advertised maximum of 60 fps; see “HEVC / HDR / high refresh rates” above.
- **AirPlay is display-only**: you cannot control an iPhone or iPad from the PC; mouse and keyboard control applies to Android only.
- **Android text input**: `F2` opens a text box and `Ctrl+Shift+V` pastes into the focused field; short ASCII is injected directly while Chinese and longer text is pasted through the phone clipboard. Some apps (banking, games, certain WebView login forms) may ignore injected text or block pasting.
- **One source at a time**: AirPlay and Android are mutually exclusive, and multiple simultaneous devices are not supported.

### Known performance limitations (known behaviour or planned improvements)

- **AirPlay audio-only to OBS probes slowly in FFmpeg** (known limitation, player-side behaviour): an audio-only session's FLV has a single audio track and no video track, so OBS's bundled FFmpeg takes longer to finish probing before playback starts. Streams with video are unaffected (every stream carries an audio track, filled with silence when the source is silent). This is treated as FFmpeg-side behaviour; no change is scheduled.
- **Without a hardware H.264 encoder, the first picture is delayed** (known limitation, software encoder behaviour): AirPlay recordings started mid-stream, or an AirPlay live output (OBS / SRT) with a consumer watching, need re-encoding; on a machine with no usable hardware H.264 encoder the software Media Foundation encoder is used, and it buffers about 16 pictures before its first output, so the first picture appears later. With a hardware encoder there is no such buffering.

---

- [Benchmarks & Comparison](benchmarks.en.md)
- [User Guide](guide.en.md) · [Project home](../README.en.md)
