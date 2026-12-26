# MirrPane Benchmarks & Comparison

[繁體中文](benchmarks.md)

> This page collects the measurements MirrPane has published and a feature comparison. The numbers come from the v0.10.5 change notes (PR #54 and the commit message) and the 0.10.x change messages; **no** performance measurements were made for other software.

## Test environment and notes

- **Machine**: the maintainer's PC, Windows 11 x64 with an NVIDIA GPU.
- **4K landscape receive path**: synthetic stream, 3840×1768 at about 34 fps, 100 consecutive frames.
- **OBS probing and first picture**: OBS 31.0.3's bundled FFmpeg libavformat (`avformat-61`) reading MirrPane's FLV output directly, standing in for an OBS Media Source connection.
- **Caveat**: these are single-machine measurements, not a formal benchmark suite; results vary with CPU, GPU, driver, encoder, resolution, content and OBS version. Items without numbers were not measured publicly and do not imply there is no difference.

## Live output and 4K landscape latency (v0.10.5)

v0.10.5 aimed to stop the “receive → window” path and the “receive → OBS live output” path from holding each other back. Changes: live H.264 encoding moved to a worker goroutine (only the newest pending picture is kept; older ones are skipped), large 1:1 NV12/YUV420P→RGBA conversion runs in horizontal bands across goroutines, the encoder is pre-opened and kept warm for 15 seconds, IDRs are forced every 500 ms of wall-clock time, and every FLV stream carries an AAC track.

| Item | Before | After | Notes |
| :--- | :--- | :--- | :--- |
| Average receive-path time per frame (4K 3840×1768, ~34 fps, synthetic stream) | ~35.7 ms | ~11.5 ms | Before included 15.8 ms of synchronous encoding and 11.6 ms of RGBA conversion; the frame period at 34 fps is about 29 ms, so the whole pipeline fell behind |
| └ Decode | — | 0.6 ms | Averages of the after-change breakdown |
| └ GPU download | — | 7.5 ms | Same |
| └ Submit picture | — | 0.7 ms | Same |
| └ RGBA conversion | 11.6 ms | 2.7 ms | Horizontal bands across goroutines; output is byte-identical to a single swscale pass |
| Backlog after 100 frames (drift) | +485 ms | −55 ms | 100 frames with no backlog after the change |
| Live output keyframe interval | 30-frame GOP (~0.9 s at 34 fps; 2 s before 0.10.4) | Every 500 ms (wall clock) + immediate IDR on join | A new request is not issued while the previous IDR is still encoding; recordings keep the 2 s GOP |
| Encoder pre-open | Opened when the stream starts or OBS connects (~0.5 s startup) | Opened in the background once an AirPlay stream passes its opening keyframe; kept 15 s after the last consumer leaves | Saves about 0.5 s of encoder startup |

### OBS first-picture wait (v0.10.5)

Measured with OBS 31.0.3's bundled FFmpeg libavformat reading the FLV directly:

| Scenario | Before | After (`fpsprobesize=0`) | Notes |
| :--- | :--- | :--- | :--- |
| Warm re-encoded stream: connect to first keyframe | ~1.04 s (open 50 ms, analysis 711 ms) | ~0.56 s (analysis 129 ms) | About 1.0 s → about 0.5 s |
| Silent / idle-started stream: analysis completes | ~0.66 s by default (~40 frames) | ~0.05 s | Every FLV carries an AAC track (silence is filled on the picture clock), so FFmpeg can finish probing quickly |

- With OBS **Network Buffering** at 0, frames read during analysis are discarded and OBS starts at the first keyframe after analysis, so analysis time does not become a permanent delay.
- `fpsprobesize=0` lets FFmpeg skip reading about 40 frames to determine the H.264 frame rate; analysis needs only a few frames.
- Both settings are shown on MirrPane's OBS output page and in [User Guide 5.5](guide.en.md#55-obs-output-native-quality).

## Performance work (v0.10.10)

These numbers come from the commit messages of the 2026-12-22 to 2026-12-23 performance series and Go benchmarks, released in v0.10.10. Items that reuse the environment above say so.

| Item | Figure | Notes |
| :--- | :--- | :--- |
| UI showing a 4K picture (NV12 path) | Sidecar skips swscale NV12→RGBA (~2.7 ms/frame); upload drops from ~27.2 to ~10.2 MB per frame (4 → 1.5 bytes/pixel) | The UI receives NV12 planes and the GPU converts while sampling; when the window is smaller than half the picture, the per-frame downscale mip rebuild (~8–15 ms/frame) is gone too. Non-default colour adjustment still converts back to RGBA on the CPU |
| D3D11 shared textures (OBS plugin GPU zero-copy, 2K) | 3.47–8.96 ms/frame → 0.19 ms/frame | Two shared textures cached per slot and fence-based completion instead of creating and releasing a 27 MB texture every frame and polling GetData (`BenchmarkD3D11SharedTexture2K`). In v0.10.11 the shared texture became TYPELESS with a CopyResource through an intermediate texture to fix the washed-out picture; after that it is about 0.6–0.8 ms/frame (see the next section) |
| Decoder reset (ResetStream) | ~235 ms → ~0 ms | A healthy hardware decoder is reset in place; software fallback still reopens the whole decoder to recover hardware |
| Screen-recording re-encode (4K, recording started mid-AirPlay) | ~16 ms/frame removed from the receive thread | Encoded by a background worker; up to 2 pictures wait for encoding, the oldest is dropped |
| FLV video tag assembly (300 KB keyframe) | 127.6 µs, 3 allocations → 31.8 µs, 1 allocation | The tag is built in a single allocation straight from Annex-B NALs |
| Colour adjustment (1440p) | ~2.8 ms/frame → ~2.0 ms/frame | Each worker takes contiguous row blocks; opaque pixels take a fast path |
| MPEG-TS muxing (SRT output) | P frame 60 KB 5.7 µs/op, IDR 1 MB 104 µs/op, AAC 0.47 µs/op, all 0 allocs/op | Reused PES/output buffers, cached PAT/PMT and avcC parse (`BenchmarkMuxerVideo`, `BenchmarkMuxerAudio`) |
| FLV reading (SRT relay) | 0 allocs/op per tag | `FLVReader.NextInto` reuses its read buffer (`BenchmarkFLVReaderNextInto`) |
| Mirror video packets | 0 allocs/op per frame in steady state | Packet buffer and Frame are reused |
| Pure-Go NV12→RGBA (colour-adjust fallback only) | 4K ~55 ms single-thread, ~5.7 ms on 24 threads | Same coefficients, range and chroma siting as the mygo shader; the normal display path does not use it |
| OBS plugin and UI window both live (4K) | ~1.3–2.6 ms/frame less on the receive thread | OBS GPU zero-copy no longer requires the UI to be inactive: after the GPU blit the same picture is downloaded directly as NV12 for the UI, skipping swscale NV12→RGBA and the plugin's RGBA upload |
| D3D11VA picture downloaded straight into the shared slot (4K) | ~0.7 ms/frame saved | A staging texture and CopySubresourceRegion copy into the UI's NV12 slot instead of FFmpeg's transfer |
| AVPacket buffer pool (large packets ≥ 1016 KiB) | allocation 407–475 µs → 43–112 µs | Four pooled av_malloc buffers avoid FFmpeg's reallocation cliff above 1 MiB |
| Idle recording tap | Scans only the NAL headers (~10 µs typical; 0.33–0.95 ms saved on big frames) | No full split or sample copy while nothing records |
| UI state-poll latency (Android connect) | ~145 ms less on average (up to 345 ms) | 50 ms polling while connecting; an idle UI is woken at once by the shared-memory picture-published event |
| Android drag | No full view rebuild per pointer step | Pointer moves no longer report handled |
| MKV recording writes (4K P frame, 60 KB) | 44–50 µs / 190 KB → 16–20 µs / <1 KB | `AddVideoOwned` takes the sample as is and clusters are built in place; the 2 MB cluster file write (0.55–1.1 ms) moved to a background goroutine |
| Recording started mid-AirPlay | ~0.75 s less missing picture and sound | A hardware H.264 encoder (~20 MB) is pre-opened in the background once the stream is past its opening keyframe, and adopted when recording starts |
| Audio startup cushion | Steady-state buffered audio 38.6 ms → 29.6 ms | Idle start still waits for two device buffers (20 ms) of data; the time cushion drops from 20 ms to 10 ms |
| Android connect waiting for the scrcpy server | ~35 ms less on average (70–90 ms worst case) | Backoff cap 100 ms → 25 ms, attempt budget raised to 400 to keep the ~10 s total |
| OBS plugin status check (settings tab open) | Two 112 KB DLL reads per second → metadata stats only | The DLLs are re-read only when size or modification time changes |
| Receiver start to control channel ready (ready event) / mDNS advertising | ~0.31–0.47 s → ~0.04–0.06 s | The D3D11VA decoder opens in the background; the first access unit waits for it before decoding |
| GPU zero-copy shared textures (after a stream ends) | 84–190 MiB VRAM freed (1440p–4K) | Both picture rings' textures are released after a 2 s grace period |
| Android window open / refresh | ~44 ms saved | `adb devices -l` and `adb mdns services` run concurrently |
| Colour adjustment (NV12, 4K) | ~12 ms/frame → 8.2 ms/frame | The colour matrix is fused into the NV12→RGB conversion (bit-exact), converter tables are cached and row workers reused (`BenchmarkNV12ToRGBAAdjusted4K`) |
| FLV opening-keyframe burst | ~30 MB allocated → ~15 MB | Single-allocation video tags; the silence fill ticks every fourth copy |
| Android pointer-move burst (64 moves) | ~15–25 ms → one android.input request | Consecutive queued moves are collapsed to the newest position; presses and releases keep their order |

## Performance work (v0.10.12)

These numbers come from the 2026-12-23 performance/experience series of Go benchmarks and code changes, released in v0.10.12. Items that reuse the environment above say so.

| Item | Figure | Notes |
| :--- | :--- | :--- |
| D3D11 shared textures (after the v0.10.11 colour fix, 2K) | ~0.6–0.8 ms/frame (conversion ~0.56–0.77 ms) | A TYPELESS shared texture filled through an intermediate texture with CopyResource; the 0.19 ms in v0.10.10 above was the direct UNORM output (which looked washed out) (`BenchmarkD3D11SharedTexture2K`) |
| Banded NV12→RGBA conversion (4K, OBS CPU fallback and UI second-display path) | ~2.5 ms/frame (same before and after) | Now runs on the persistent row-worker pool; no goroutines spawned and no per-band result slice allocated per frame (`BenchmarkNV12ToRGBABands4K`) |
| OBS plugin opening shared textures | One `gs_texture_open_shared` per frame → only for a new handle | Up to 8 opened textures are cached by (handle, width, height); the receiver bumps an epoch whenever it releases or replaces textures so the plugin flushes the cache |
| GPU zero-copy after a completion timeout | Disabled for 1 s and escalating (up to 60 s) → retried after 200 ms | A timeout is treated as a busy GPU and no longer escalates the hard-error backoff; the first wait after device creation is 50 ms → 250 ms, so the first frame less often falls back to CPU RGBA |
| Default audio endpoint switch while playing | Up to 2 s → ~250 ms | The default endpoint is probed every 250 ms while audio is playing; idle stays at 2 s |
| Volume / mute changes | Applied immediately to audio already queued | The ring holds raw PCM; gain and mute are applied when the pump takes samples, and muting clears the queue |
| scrcpy read cancellation watcher | One `context.AfterFunc` per packet → one per session | Video and audio reads with the same context share one cancellation watcher |
| Mirror frame delivery | No per-frame socket read-deadline reset; the common path takes the lock once | The deadline is cleared once when a connection commits; frame accounting and state update under one lock |
| FFmpeg runtime verification | Each DLL hashed once per startup (was twice) | The executable's own directory and its `ffmpeg` subdirectory are checked first; a complete runtime skips the cache directory |
| Android multi-file push | Several files in one `adb push` | The batch falls back to one push per file only on failure, keeping per-file errors; the UI shows the count and current file |
| Recording started mid-stream (quality setting) | The pre-opened encoder uses the configured recording quality | Quality changes reach the receiver immediately (the `record.quality` method), so a mid-stream recording adopts the warm encoder at the right target |
| Receiver shutdown | Graceful close instead of killing the child process | The `quit` method answers first, then runs the shutdown path: mDNS goodbye and recording finalisation |

## Encoder and frame pipeline (v0.10.3 change notes)

| Item | Figure | Notes |
| :--- | :--- | :--- |
| Software Media Foundation H.264 encoder (no hardware encoder) | Reserves ~580 MB at portrait phone sizes; buffers 16 frames (~270 ms) of lookahead | This is why the first picture arrives later without a hardware encoder (see [Known issues](roadmap.en.md#known-issues)) |
| Hardware H.264 encoder | ~20 MB, no buffering | Preferred when available |
| D3D11VA download frame reuse | Avoids reallocating ~3 MB per picture | Removes periodic frame stalls |

## Feature comparison (not a performance benchmark)

The table lists only well-known, relatively stable public facts to help you choose; **no** performance measurements were made for the other tools and no speed ranking is claimed. Features and licences may change between versions; check each project's official documentation.

| Tool | Platform | What it receives | Licence / open source | Mouse & keyboard control | Built-in recording | OBS output |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **MirrPane (鏡屏)** | Windows 10/11 x64 | AirPlay screen mirroring (iPhone/iPad) + Android (ADB / scrcpy) | GPL-3.0, open source | Full control for Android (mouse, wheel, keyboard); AirPlay is display-only | MP4 (H.264 + AAC) / MKV (lossless PCM) | Native OBS plugin (shared memory, GPU zero-copy, lowest latency); local HTTP-FLV (OBS Media Source) and SRT output; built-in DirectShow virtual camera; plus a frameless video-only window for Window Capture |
| **UxPlay** | Linux, macOS, Windows (build it yourself), BSD | AirPlay screen mirroring and audio | GPL-3.0, open source | No (receiver/display only) | None built in | No native output (OBS Window Capture) |
| **scrcpy** | Windows, macOS, Linux | Android (USB or wireless ADB) | Apache-2.0, open source | Yes (mouse, keyboard, copy-paste, etc.) | Yes (command line `--record`, MP4/MKV) | None built in (OBS Window Capture; on Linux can pair with v4l2loopback and similar virtual cameras) |
| **QtScrcpy** | Windows, macOS, Linux | Android (GUI built on scrcpy) | Apache-2.0, open source | Yes (custom key mapping, multiple devices) | Yes (built-in recording) | None built in |
| **AirServer** | Windows, macOS | AirPlay (the Universal edition adds Miracast / Google Cast) | Closed-source commercial software | No (AirPlay itself carries no input) | Depends on the edition (see official docs) | No native stream output (OBS Window Capture) |

Notes:

- MirrPane's columns are confirmed from this project's code and docs; the other tools follow their official documentation.
- AirPlay itself has no mouse/keyboard return channel, so every AirPlay receiver is display-only for iPhone/iPad.
- OBS Window Capture receives a window-scaled picture; for original quality MirrPane recommends the native OBS plugin or a Media Source (see [User Guide 5.5](guide.en.md#55-obs-output-native-quality)).
- This page has no performance numbers for the other tools and makes no latency or quality ranking.

## Rerunning the benchmarks

`scripts\run-benchmarks.ps1` records the machine and toolchain, reruns the repository's existing Go benchmarks (`go test -run '^$' -bench . -benchmem -count=5`, captured with `-json`), and writes three files:

```powershell
.\scripts\run-benchmarks.ps1                                   # default: -benchmem -count=5, all benchmarks
.\scripts\run-benchmarks.ps1 -Count 3 -Bench 'BenchmarkMuxer'  # only benchmarks whose name matches
.\scripts\run-benchmarks.ps1 -Packages './internal/record,./internal/yuv' -OutputDir .\benchmarks
```

- Output defaults to `dist\benchmarks\benchmark-<timestamp>.md` (median table and environment info), `.json` (structured results and every sample), and `.raw.jsonl` (the complete `go test -json` stream).
- Options: `-Count` (default 5), `-Bench` (default `.`), `-Packages`, `-Benchtime`, `-Timeout`, `-OutputDir`, `-FfmpegDir`.
- Decode benchmarks need the FFmpeg runtime; when neither `-FfmpegDir` nor `MIRRPANE_FFMPEG_DIR` is set, the script fetches and verifies the pinned runtime through `scripts\fetch-ffmpeg.ps1 -Pinned`.
- These are single-machine numbers: use them to compare commits on the same PC, not directly against the tables above from another machine or power profile. Benchmarks that need a hardware encoder or the runtime are skipped or fail; check `.raw.jsonl`.
- What each benchmark measures (for example `BenchmarkMuxerVideo`, `BenchmarkNV12ToRGBABands4K`, `BenchmarkD3D11SharedTexture2K`) is described in the sections above.

## Observing performance yourself

- Press `I` while mirroring to open the performance HUD: current fps, decode latency (average / p95), audio buffer and dropped frames.
- The receiver's `state` reply exposes fps, mean/p95 timings for decode / GPU download / colour conversion / publish, adoption progress and audio buffer metrics; OBS connection status is shown under Settings → Recording & OBS → OBS output.

---

- [Roadmap & Known Issues](roadmap.en.md)
- [User Guide](guide.en.md) · [Project home](../README.en.md)
