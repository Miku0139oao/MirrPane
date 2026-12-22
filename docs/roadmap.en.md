# MirrPane Roadmap & Known Issues

[繁體中文](roadmap.md)

> This page collects the current state of MirrPane, what is new in the latest release, near-term plans, large wishlist items that are under evaluation or not planned, and known issues. Items and priorities may change between releases; shipped behaviour is defined by [Releases](https://github.com/Miku0139oao/MirrPane/releases) and the [User Guide](guide.en.md).

## Current state: what 0.10.x delivered

The recent 0.10.x releases grew MirrPane from an AirPlay-only receiver into a desktop tool that can record and feed OBS:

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

## New in 0.10.10

These changes were added in 0.10.10; see the [v0.10.10 release notes](https://github.com/Miku0139oao/MirrPane/releases/tag/v0.10.10) for the full list.

- **Smoother picture and UI**: the UI receives NV12 planes and the GPU converts while sampling, dropping the CPU NV12→RGBA conversion and the per-frame downscale mip rebuild; colour adjustment is fused into the NV12→RGB conversion in one pass (4K ~12 → 8.2 ms/frame); OBS zero-copy and the UI display run in parallel, D3D11 downloads straight into shared slots, and the decoder reuses its reset state; status polling speeds up per phase and wakes on picture-publish events (Android connect latency drops by ~145 ms on average); dragging on Android no longer rebuilds the UI per step, and bursts of pointer moves are coalesced to the latest position before sending.
- **Faster start and connect**: the decoder opens in the background while the API and mDNS announcement come up first (~0.31–0.47 s → 0.04–0.06 s); the adapter list is a single snapshot and mDNS is event-driven; Android window adb-device and mDNS queries run in parallel (~44 ms saved), and the scrcpy server connect backoff caps at 25 ms; the audio startup cushion drops from 20 to 10 ms (steady-state buffered audio 38.6 → 29.6 ms); the OBS plugin status revalidates by file metadata instead of re-reading DLLs every second.
- **Recording and conversion**: MKV clusters are written to the file by a dedicated goroutine so the receive thread never blocks; starting an AirPlay recording mid-stream adopts a pre-opened hardware encoder (about 0.75 s less picture and audio missed); screen-recording re-encode moves off the receive thread; MP4 conversion reads and copies video samples once.
- **Less resource use**: GPU zero-copy shared textures are released when a stream ends (84–190 MiB VRAM back on 1440p–4K); an FFmpeg packet buffer pool, reused buffers for mirror packets and MPEG-TS/FLV reads, and an idle recording tap that only scans NAL headers.
- **Smaller portable builds**: the scrcpy server is rebuilt without Gradle (embedded jar 733 KB → 99.8 KB) and the mygo shader compiler dependency is gone; portable full 11.3 → 9.8 MB, lite 8.9 → 7.4 MB, installer 10.7 → 9.6 MB.

## Planned (near term)

- **Virtual camera integration guide**: a dedicated write-up of the “OBS Media Source → MirrPane live output → OBS Virtual Camera” setup, its latency and its limits (currently covered in [User Guide 5.5](guide.en.md#55-obs-output-native-quality)).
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
| Built-in virtual camera | Not planned | A Windows virtual camera requires registering a Media Foundation Virtual Camera and implementing its COM interfaces, with high install and signing cost; see the workaround below. |

**OBS Virtual Camera workaround**: add a Media Source in OBS pointing at the MirrPane live output (Network Buffering 0, FFmpeg Options `fpsprobesize=0`), then press **Start Virtual Camera** in OBS so other apps can use the MirrPane picture as a camera. Step-by-step instructions are in [User Guide 5.5](guide.en.md#55-obs-output-native-quality).

## Known issues

### Known limitations (not supported)

- **No AirPlay 2, HEVC or HDR**: mirroring is AirPlay 1-style H.264, SDR, with an advertised maximum of 60 fps; see “HEVC / HDR / high refresh rates” above.
- **AirPlay is display-only**: you cannot control an iPhone or iPad from the PC; mouse and keyboard control applies to Android only.
- **Android text input forwards navigation keys only**: letters and IME input are not supported yet; type directly on the phone when needed.
- **One source at a time**: AirPlay and Android are mutually exclusive, and multiple simultaneous devices are not supported.

### Known performance limitations (known behaviour or planned improvements)

- **AirPlay audio-only to OBS probes slowly in FFmpeg** (known limitation, player-side behaviour): an audio-only session's FLV has a single audio track and no video track, so OBS's bundled FFmpeg takes longer to finish probing before playback starts. Streams with video are unaffected (every stream carries an audio track, filled with silence when the source is silent). This is treated as FFmpeg-side behaviour; no change is scheduled.
- **Without a hardware H.264 encoder, the first picture is delayed** (known limitation, software encoder behaviour): AirPlay recordings started mid-stream, or an AirPlay live output (OBS / SRT) with a consumer watching, need re-encoding; on a machine with no usable hardware H.264 encoder the software Media Foundation encoder is used, and it buffers about 16 pictures before its first output, so the first picture appears later. With a hardware encoder there is no such buffering.
- **Re-encoded screen recording still runs synchronously on the receive thread** (planned improvement, not scheduled): Android recordings and AirPlay recordings started before the first picture pass the original H.264 through and are unaffected; an AirPlay recording started mid-stream re-encodes on the same thread that receives pictures, so recording while mirroring 4K landscape can be demanding. 0.10.5 moved OBS live encoding onto a worker goroutine; the same change for recording is listed under Planned.

---

- [Benchmarks & Comparison](benchmarks.en.md)
- [User Guide](guide.en.md) · [Project home](../README.en.md)
