# MirrPane OBS plugin

`MirrPaneOBS.dll` is a native OBS Studio source that shows the MirrPane
receiver's pictures and plays its audio straight from shared memory. Nothing is
encoded, sent over a socket, probed or decoded again on this path: the receiver
writes decoded frames into a named section and the plugin draws them.

- **CPU path** — the receiver converts each picture to RGBA in shared memory and
  the plugin uploads it into a dynamic texture.
- **GPU zero-copy path** — when D3D11VA decoding is active and OBS runs on the
  same adapter as the decoder, the receiver renders NV12 into a DXGI shared
  BGRA texture and the plugin samples it with `gs_texture_open_shared()`. No
  CPU copy of the picture is made, whether or not the MirrPane window also
  shows the picture (when both are visible the window gets the same decoded
  picture downloaded as NV12). If OBS cannot open the shared texture (for
  example a laptop with two GPUs), the decoder falls back to software, or a
  virtual camera still reads the OBS section (an older filter; a current
  camera uses its own dedicated section, see Protocol), the plugin falls back
  to CPU pictures.
- **Audio** — 48 kHz stereo PCM records from a ring buffer in the same section
  are forwarded to `obs_source_output_audio()`, so OBS mixes and records the
  sound like any other audio source.

The source is synchronous: `video_render` stamps the plugin heartbeat, adopts
the newest published picture and draws it. The receiver publishes into the
OBS section only while that heartbeat is fresh or a legacy DirectShow virtual
camera attached to the OBS section is alive (it keeps its own heartbeat in
`Reserved1[1..2]`, see Protocol), so an OBS that is not showing the source
costs nothing when no camera is in use (one probe picture per second for the
UI window only). A current virtual camera reads its own dedicated section
(`Local\MirrPaneVCam`) and never affects the OBS section, so the plugin keeps
GPU slots while that camera is attached. While a legacy camera is attached to
the OBS section the receiver keeps that section on CPU RGBA pictures when the
plugin is attached too (both then read the same CPU pictures), even if the
plugin asked for GPU slots; without the plugin attached the section carries
what that legacy camera asked for (scaled NV12 on a newer receiver, CPU RGBA
on an older one).

## Installing

Release archives carry the DLL as `obs-plugin\MirrPaneOBS.dll` next to
`MirrPane.exe`.

- **Normal OBS**: in MirrPane open **設定 → 錄影與 OBS → OBS 輸出** and press
  **安裝 OBS 外掛** (close OBS first), or copy the DLL to
  `%ProgramData%\obs-studio\plugins\MirrPaneOBS\bin\64bit\MirrPaneOBS.dll`
  yourself. OBS looks for user plugins under ProgramData, not `%APPDATA%`.
  Restart OBS, then add the source **鏡屏 MirrPane（低延遲）**.
- **Portable OBS**: copy the DLL into `<OBS folder>\obs-plugins\64bit\`.
  Portable installs ignore the plugins folder under ProgramData.

The source's properties have a single switch, **輸出音訊**, to turn the audio
output off.

## Building

```
.\obs-plugin\build.ps1
```

Needs the MSVC x64 toolchain (Visual Studio 2022 Build Tools with the C++
workload) and PowerShell 7. OBS Studio is not needed to build: the plugin
links against an import library generated from `src\mirrpane_obs.def` and
imports `obs.dll` only when OBS loads it. The script also builds and runs the C
self-test (`test\test_shm.c`) against a fake section.

Output: `obs-plugin\build\MirrPaneOBS.dll` (statically linked CRT, depends on
`obs.dll` and `KERNEL32.dll` only). By default `package.ps1` fetches the prebuilt
DLL pinned in `native-dlls.lock` with `scripts\native-dlls.ps1` and stages it into
the release archives (CI falls back to this script's build only when the pinned
package cannot be fetched); `build.ps1` is the local rebuild entry point.

## Layout

| Path | Contents |
| --- | --- |
| `src\mirrpane_obs.c` | OBS module and the `mirrpane_source` source (render, GPU/CPU adoption, audio worker, properties) |
| `src\mirrpane_shm.c/.h` | Shared-memory protocol reader; offsets pinned by compile-time assertions |
| `src\mirrpane_obs.def` | `obs.dll` import list |
| `include\obs\` | libobs headers from OBS Studio 31.0.3 (GPL-2.0-or-later, see `LICENSE-OBS.txt`) |
| `test\test_shm.c` | Self-test for the picture claim protocol and the audio ring |
| `build.ps1` | Builds the plugin and runs the self-test |

## Protocol

The section is `Local\MirrPaneOBS` with the wake-up event
`Local\MirrPaneOBS.frame`; the receiver side lives in
`backend/internal/obsfeed/obsfeed.go`, which documents the layout: a 4 KiB
control page, a 256 KiB audio ring, and three 64 KiB-aligned picture slots.
`obsfeed_test.go` and `test\test_shm.c` pin the same offsets from both sides.

- A slot is claimed with a compare-and-swap (free → writer / reader) before it
  is written or read and released afterwards; the publish word names the newest
  slot so a reader never sees a half-written picture. A reader stamps its PID
  into the slot before claiming it and puts the old value back if the claim
  fails, so a claim left behind by a force-killed OBS is taken back by the
  receiver once that process is gone — the receiver checks for dead claims on
  every acquire, even while other slots are free.
- The plugin attaches by stamping `ConsumerPID`, `ConsumerFlags` (attached,
  and want-GPU when it will try the shared texture) and `ConsumerNS` in every
  `video_render`, and re-stamps the flags whenever the header word differs
  (another source instance detaching clears it). The receiver publishes only
  while that heartbeat is younger than 2 seconds.
- The DirectShow virtual camera (`virtual-camera/src/mirrpane_vircam.cpp`)
  keeps its own words instead of sharing `ConsumerFlags`: `Reserved1[1]` holds
  the camera process's PID in the low 32 bits and its flags in the high 32 bits
  (`MIRRPANE_VCAM_ATTACHED`, bit 0), `Reserved1[2]` holds its heartbeat in QPC
  nanoseconds and `Reserved1[3]` the output it requested. The receiver creates
  a second section, `Local\MirrPaneVCam`, with the same control page, magic,
  version and slot protocol, but each of its three slots is sized for the
  tightly packed NV12 picture of the full capacity (`0xD80000` bytes; the OBS
  section's slots hold RGBA capacity) and no audio is written into it. A
  current camera attaches, heartbeats and requests there; the receiver
  publishes only the camera's picture into that section, so the OBS section is
  independent and the plugin keeps its GPU slots. Without a valid request word
  the dedicated section carries the source-size NV12 picture when the decoded
  dimensions are even and fit the slot, and CPU RGBA at the source size
  otherwise; the filter scales either itself. The receiver still honours the
  same words in the OBS section as the legacy path for an older filter, or for
  a filter that started before a live receiver created the dedicated section:
  while the OBS plugin is not attached, a newer receiver honours a request word
  there (scaled NV12 for the camera) and publishes CPU RGBA at the source size
  without one; an older receiver always publishes CPU RGBA there; while the
  OBS plugin is attached too, the OBS section carries CPU RGBA for both. A new
  filter that finds no dedicated section (an older receiver, or a dedicated
  section whose producer is not alive while the OBS section's is) uses that
  OBS-section path. Each camera process
  re-stamps its PID/flags word on every frame when another process replaced
  it; a process clears the word only when its last camera instance stops,
  using a compare-and-swap on the exact word so a word another process wrote
  is left untouched.
- The OBS plugin never reads or writes the dedicated virtual-camera section.
- A restarted receiver reuses the section and bumps `Generation`; the plugin
  resets its read state when it sees the new value. The plugin keeps the
  section alive while OBS runs, and checks the producer process so a closed
  receiver clears the picture instead of leaving a frozen frame.
- Audio records are self-describing (32-byte header: magic `AUDR`, timestamp,
  frames, channels, rate) followed by 16-bit PCM padded to 8 bytes; a skip
  record pads the tail when the next record would wrap. The reader copies each
  record's PCM out of the ring, and once half a ring is unread it drops the
  backlog and restarts at the producer's write position, so a stalled reader
  never reads a record the producer is already overwriting. Timestamps are
  nanoseconds on the QueryPerformanceCounter clock, the same clock as OBS's
  `os_gettime_ns()`.
- A CPU commit clears the header's `AdapterLUID`, so the plugin only retries a
  failed shared-texture open when a non-zero adapter LUID different from the
  one that failed appears (a decoder on another adapter).

Known limitation: ownership is checked by process ID only. If Windows recycles
a dead receiver's PID for an unrelated live process while OBS still holds the
section open, a new receiver refuses to reuse the section and the plugin path
stays off until OBS and MirrPane are restarted; a recycled reader PID likewise
leaves that one slot unreclaimed (the other slots keep rotating).

## Licence

The plugin is part of MirrPane and licensed under GPL-3.0 (see `..\LICENSE`).
It is built against libobs headers from OBS Studio, licensed GPL-2.0-or-later
(`LICENSE-OBS.txt`).
