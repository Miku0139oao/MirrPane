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
| 0.10.10 | Performance work: lower latency and CPU use across the picture, UI, Android input and recording paths; GPU shared textures are released when a stream ends; the decoder opens in the background (API ready in about 0.04–0.06 s); portable builds shrink by about 1.5 MB. Measured numbers are in [Benchmarks](benchmarks.en.md). |
| 0.10.11 | Fixes the washed-out OBS plugin picture on the GPU zero-copy path (the shared texture is now TYPELESS so OBS samples it through an sRGB view); streamlines the Recording & OBS settings tab: long explanations move into tooltips and expandable 檔名參數說明 / OBS 設定說明 panels, and the duplicate video-only window button is gone. |
| 0.10.12 | Built-in DirectShow virtual camera, 鏡屏 MirrPane: 64-bit apps such as 抖音直播伴侶 can use the MirrPane picture directly, installed with one click under Settings → Recording & OBS (writes only to HKCU, no admin rights) without going through OBS; performance and experience work: the OBS plugin caches opened shared textures, GPU completion timeouts retry after 200 ms, default audio device switches are followed in about 250 ms while playing, volume / mute changes apply immediately, Android pushes several files in one go, plus a round of UI and shutdown fixes; measured numbers are in [Benchmarks](benchmarks.en.md). |

## New in 0.10.12

These features, performance work and fixes were added in 0.10.12; see the [v0.10.12 release notes](https://github.com/Miku0139oao/MirrPane/releases/tag/v0.10.12) for the full list.

- **Built-in virtual camera**: a new DirectShow source filter, `virtual-camera\MirrPaneVirtualCamera.dll` (no BaseClasses dependency), offers NV12 / YUY2 / RGB24 at 1080p / 720p / 480p (30 / 60 fps, or a custom size) straight from the decoded picture in shared memory. Settings → Recording & OBS → Virtual camera installs, updates, reinstalls or removes it per user under `HKCU\Software\Classes` with one click (no admin rights) and shows installed, update available, in use and component missing states. It outputs black when no picture is published or the mirror resets; while the OBS plugin is also in use the receiver serves CPU RGBA, so OBS keeps working. Video only (pick system audio in the app), 64-bit DirectShow apps only; see [User Guide 5.6](guide.en.md#56-virtual-camera-other-streaming-apps).
- **Performance**: the OBS plugin caches up to 8 opened shared textures by (handle, width, height) instead of calling `gs_texture_open_shared` every frame (a texture epoch guards against reused handles showing a stale picture); a GPU completion timeout is treated as a busy GPU and retried after 200 ms, and the first wait after device creation is 50 → 250 ms; banded NV12→RGBA conversion runs on the persistent row-worker pool; while audio plays the default output device is probed every 250 ms, and volume / mute changes apply immediately to audio already queued; Android frame delivery and scrcpy reads do less work per frame, several files go in one `adb push`, and the FFmpeg runtime is verified once at startup. Measured numbers are in [Benchmarks](benchmarks.en.md).
- **Stability and experience fixes**: startup failures are shown with their reason in the UI, a failed first mDNS registration keeps retrying, and only a live AirPlay session interrupts Android (unpaired `/fp-setup` and pair-setup probes no longer do); the receiver now shuts down gracefully (mDNS goodbye, recording finalised) through the new loopback-only `POST /api/quit`; the recording quality setting reaches the receiver immediately, and a recording started mid-stream adopts the pre-opened encoder at the configured quality; SRT relay clients no longer count as OBS clients. UI: resetting picture preferences resets only picture fields, logs and failure screens follow the newest entry, the Android dialog refreshes devices while open with busy states (Enter submits), dropped files show a transfer progress badge, update-check failures back off at 1 / 5 / 30 minutes, error messages are readable Chinese, preference writes are coalesced, a left click on the tray icon restores the window, and a window pushed outside the work area by the automatic orientation resize is moved back into view.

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
| OBS SRT / NDI output | SRT output supported (experimental); NDI not planned | Settings → Recording & OBS → SRT output starts an SRT listener (UDP 47822) that remuxes the live output to MPEG-TS (H.264 + AAC) for VLC, ffmpeg or mpv to connect to as `srt://<IP>:47822`; it listens on all interfaces without encryption, so enable it only on a trusted LAN (see [User Guide 5.5](guide.en.md#55-obs-output-native-quality)). NDI needs a licensed SDK and runtime and is not planned. |
| Built-in virtual camera | Supported (DirectShow, 64-bit) | A built-in DirectShow virtual camera, 鏡屏 MirrPane: install it with one click in Settings → Recording & OBS → Virtual camera; by default it writes the machine-wide `HKLM\Software\Classes` registration through an administrator prompt (if you decline, it writes the current user's `HKCU\Software\Classes`, the card reads **已安裝（僅目前使用者）** and offers **安裝到全系統**), and 64-bit apps such as 抖音直播伴侶 can pick it directly (no signing needed). Pictures come from decoded shared memory; video only, no audio; 32-bit DirectShow apps may still list the camera but cannot open it. A Media Foundation Virtual Camera variant (which needs packaging and signing) is not implemented. See [User Guide 5.6](guide.en.md#56-virtual-camera-other-streaming-apps). |

**OBS Virtual Camera**: add a Media Source in OBS pointing at the MirrPane live output (Network Buffering 0, FFmpeg Options `fpsprobesize=0`), then press **Start Virtual Camera** in OBS so other apps can also use the MirrPane picture as a camera (OBS Virtual Camera carries video only; choose system audio in the app for sound). Step-by-step instructions are in [User Guide 5.5](guide.en.md#55-obs-output-native-quality).

## Known issues

### Known limitations (not supported)

- **No AirPlay 2, HEVC or HDR**: mirroring is AirPlay 1-style H.264, SDR, with an advertised maximum of 60 fps; see “HEVC / HDR / high refresh rates” above.
- **AirPlay is display-only**: you cannot control an iPhone or iPad from the PC; mouse and keyboard control applies to Android only.
- **Android text input forwards navigation keys only**: letters and IME input are not supported yet; type directly on the phone when needed.
- **One source at a time**: AirPlay and Android are mutually exclusive, and multiple simultaneous devices are not supported.

### Known performance limitations (known behaviour or planned improvements)

- **AirPlay audio-only to OBS probes slowly in FFmpeg** (known limitation, player-side behaviour): an audio-only session's FLV has a single audio track and no video track, so OBS's bundled FFmpeg takes longer to finish probing before playback starts. Streams with video are unaffected (every stream carries an audio track, filled with silence when the source is silent). This is treated as FFmpeg-side behaviour; no change is scheduled.
- **Without a hardware H.264 encoder, the first picture is delayed** (known limitation, software encoder behaviour): AirPlay recordings started mid-stream, or an AirPlay live output (OBS / SRT) with a consumer watching, need re-encoding; on a machine with no usable hardware H.264 encoder the software Media Foundation encoder is used, and it buffers about 16 pictures before its first output, so the first picture appears later. With a hardware encoder there is no such buffering.

---

- [Benchmarks & Comparison](benchmarks.en.md)
- [User Guide](guide.en.md) · [Project home](../README.en.md)
