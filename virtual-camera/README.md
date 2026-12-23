# MirrPane Virtual Camera

An in-process DirectShow source filter that exposes MirrPane's mirrored picture
as the video capture device **鏡屏 MirrPane**. Streaming apps that only accept a
camera source (for example 抖音直播伴侶) can pick it directly, without OBS.

The filter reads the receiver's shared-memory pictures: its own dedicated
section `Local\MirrPaneVCam` (created by the receiver next to the OBS
plugin's `Local\MirrPaneOBS`, same protocol, slots sized for NV12; see
[`obs-plugin/src/mirrpane_shm.h`](../obs-plugin/src/mirrpane_shm.h)), falling
back to the OBS section when no live receiver owns that section (an older
receiver, or one that exited). Pictures come straight from the receiver's
decoder: no re-encoding, no FLV stream and no FFmpeg probing. It is video only;
sound stays with the app's system-audio source.

## Layout

| Path | Contents |
| :--- | :--- |
| `src/mirrpane_vircam.cpp` | COM source filter: `IBaseFilter`, output pin (`IPin`, `IAMStreamConfig`, `IKsPropertySet`), `IMemAllocator` / `IMediaSample2` allocator, `IEnumPins`, `IEnumMediaTypes`, `IClassFactory`, and the COM exports (`DllGetClassObject`, `DllCanUnloadNow`, `DllRegisterServer`, `DllUnregisterServer`) |
| `src/vircam_format.cpp`, `.h` | Pixel conversion and scaling: RGBA/BGRA → NV12 (BT.709 studio range), YUY2 or RGB24 with aspect-preserving letterbox, plus the NV12 fast path (copy to NV12, interleave to YUY2, inverse BT.709 to RGB24) and the NV12 → RGBA inverse |
| `src/mirrpane_vircam.def` | Export table (the DLL links no DirectShow BaseClasses) |
| `test/test_vircam.cpp` | Self-test: format math, a full COM session against a private shared-memory section and a fake downstream pin (own and peer-owned allocators, Stop with an empty pool, reconnect with a larger format, `Receive` failure, `IMediaSample` media types), the real filter graph with the Smart Tee that `ICaptureGraphBuilder2` inserts, filter-graph lifetime, and `DllRegisterServer` / `DllUnregisterServer` against a scratch per-user key |
| `build.ps1` | Builds `build\MirrPaneVirtualCamera.dll` and `build\test_vircam.exe`, then runs the self-test |

## Formats

- **Media types**: `FORMAT_VideoInfo` with `VIDEOINFOHEADER`; NV12 (preferred),
  YUY2 (16-bit), RGB24 (bottom-up).
- **Standard sizes / frame rates**: 1920×1080, 1280×720 and 640×480 at 30 fps
  (`333333`) and 60 fps (`166667`), 18 capability entries in total
  (`IAMStreamConfig::GetNumberOfCapabilities` / `GetStreamCaps`).
- **Custom formats**: even sizes from 2×2 to 4096×2304 and average frame times
  from `166666` (60 fps) to `10000000` (1 fps) are accepted by `SetFormat` /
  `QueryAccept`. RGB24 widths must be a multiple of 4, because BI_RGB rows are
  4-byte aligned.
- **The producer pre-scales**: the filter stamps its negotiated output in the
  request word (`Reserved1[3]`) and the receiver publishes NV12 already scaled
  bilinearly into the fit rectangle with the rest filled black (BT.709
  video-range black: Y=16, U=V=128), never stretched. NV12 and YUY2 are
  top-down; RGB24 is bottom-up, as DirectShow renderers expect. The RGBA
  fallback path applies the same fit rectangle (`vircam_fit_rect`, mirrored by
  `obsfeed.FitRect` in Go).

## Capture graph compatibility

The output pin follows the DirectShow base-class contract that intermediary
filters rely on:

- `IMemInputPin::NotifyAllocator` is called for the downstream pin after the
  allocator is configured, both when the filter creates the allocator and when
  it streams through the allocator the downstream pin supplied.
- `IPin::QueryAccept` answers `S_OK` for every format the filter can produce
  (`ParseMediaType`), even while connected: a connected pin switches formats
  through `Disconnect` + `Connect`.

Graphs that route the capture pin through the Smart Tee filter, which
`ICaptureGraphBuilder2::RenderStream` inserts before a renderer (Discord builds
its camera this way with `SampleGrabber`), read the allocator announced by
`NotifyAllocator` and fail to connect their output with `E_POINTER` when none
was announced.

## Data path

`mirrpane_shm.c` (shared with the OBS plugin) is the section reader; the
section choice lives in `mirrpane_vircam.cpp`. The `MIRRPANE_VCAM_SECTION` and
`MIRRPANE_VIRCAM_SECTION` environment variables override the two names
(`Local\MirrPaneVCam` and `Local\MirrPaneOBS`) for tests. The filter opens the
dedicated section when it exists and its recorded producer is alive; otherwise
it uses the OBS section when that exists (a receiver that does not create the
dedicated section, or a new receiver that takes over the existing OBS section),
and retries every 250 ms while neither is available. A dedicated section left
behind by a receiver that exited never shadows a live OBS section. While open
the filter re-checks once a second and moves to the other section when its
producer is alive: onto the dedicated section once a receiver that owns one is
running (a receiver upgrade needs no restart of the camera's host process), or
back to the OBS section if the dedicated receiver exits while a live producer
publishes on the OBS section. Every frame the filter:

1. checks the receiver's liveness (`OpenProcess`), stamps the request word
   (`Reserved1[3]`: negotiated width, height, format and the low 16 bits of
   its pid, see `mirrpane_vcam_request_word`; the receiver only honours it
   while the attach word carries the same pid, so a request left behind by a
   crashed camera is ignored) and the virtual-camera attach word and
   heartbeat (`mirrpane_vcam_attach` on the first frame or a new receiver
   generation, `mirrpane_vcam_heartbeat` afterwards) in the section it reads;
2. locks the newest CPU picture through the shared-memory slot claim
   (`mirrpane_lock_picture`); a DXGI shared-texture (BGRA) slot is released
   without rendering and shown as black;
3. renders the picture into the filter's internal frame buffer only when the
   sequence number or output format changed, then unlocks the picture with
   `mirrpane_unlock_picture(..., true)` (which updates the adoption counters
   and releases the slot claim). Two formats can arrive:
   - **NV12** (`MIRRPANE_FORMAT_NV12`, BT.709 studio range in `slot->flags`):
     the producer already scaled and letterboxed the picture to the requested
     output size, so the filter copies it (NV12), interleaves luma and chroma
     (YUY2) or converts it back to bottom-up RGB (RGB24) with
     `vircam_render_nv12` — no scaling and no colour-matrix work for NV12/YUY2.
     On the dedicated section the same format also carries the source-size
     picture while no valid request is stamped (even decoded dimensions that
     fit the slot), and an NV12 picture of another size (that case, or a second
     camera instance that requested a different format) goes through
     `vircam_nv12_to_rgba` and the RGBA scaler.
   - **RGBA** (an older receiver; the first frame before a valid request is
     stamped; an odd decoded size, or a source too large for the NV12 slot, on
     the dedicated section; the OBS section while the OBS plugin is attached
     too): `vircam_render` scales and letterboxes it as before.
4. copies the internal frame into the output sample in `DeliverFrame`. A
   missing picture (no mirroring, receiver offline, receiver dead) is shown as
   black.

While a virtual camera is attached, the filter advertises its pid and flags in
the header (`Reserved1[1]`: low 32 bits pid, high 32 bits
`MIRRPANE_VCAM_ATTACHED`), a heartbeat timestamp in `Reserved1[2]` and the
request word in `Reserved1[3]`. Every frame's heartbeat re-stamps the pid/flags
word when another camera process (or a detach) replaced it, so several apps
can open the camera and any one stopping never leaves the others detached;
detach uses a compare-and-swap on the exact word and leaves a word another
process wrote untouched (it also clears the request word when it clears the
attach word). Instances in the same process are counted per section (OBS
section and dedicated section separately), so a section's word is cleared only
when the last instance attached to that section stops or migrates away, and a
migration from the OBS section leaves another instance still reading it
attached. The receiver treats a camera as attached while the heartbeat is
fresh (2 s window). A camera on the dedicated section is independent of the
OBS section: the receiver publishes its requested NV12 picture into the
dedicated section (or, without a valid request, the source-size NV12 picture
when the even decoded dimensions fit the slot and CPU RGBA otherwise), so the
OBS plugin keeps its GPU zero-copy path while it is attached. A camera on the
OBS section is the legacy path: an older receiver ignores the request word and
publishes CPU RGBA at the source size; a newer receiver honours the request
word there while the OBS plugin is not attached (NV12 scaled and letterboxed
for the camera), and while the OBS plugin is attached too the OBS section
carries CPU RGBA for both consumers. The filter detaches on Stop, Disconnect
and in its destructor. On the dedicated section an RGBA fallback picture
larger than the slot budget (an odd decoded picture over about 3.5 MP) is not
published and the camera shows black.

Frame pacing follows the graph clock (`IReferenceClock` when the graph
provides one, QPC otherwise): targets are `runStart + n × frameDuration`, long
sleeps are split to stay responsive to Stop, and a lag of more than four frames
skips ahead. While paused, one preroll sample is delivered; Run resumes from
frame 0. A missing picture (no mirroring, receiver offline, receiver dead) is
delivered as black.

## Registration

`DllRegisterServer` writes under `HKEY_CURRENT_USER\Software\Classes` (no
administrator rights, no signing; the self-test points
`MIRRPANE_VIRCAM_CLASSES_ROOT` at a scratch key so it can exercise the
registration without touching the real one):

- `CLSID\{7C4E2B1A-5D3F-4A96-9E2C-1B8F6D3A4E57}` (default value `鏡屏 MirrPane`)
- `...\InprocServer32` (the DLL path, `ThreadingModel = Both`)
- `CLSID\{860BB310-5D01-11d0-BD3B-00A0C911CE86}\Instance\{7C4E2B1A-5D3F-4A96-9E2C-1B8F6D3A4E57}`
  (`CLSID`, `FriendlyName`, and the 88-byte `FilterData` blob DirectShow's
  video input category expects)

`DllUnregisterServer` removes the same keys. In the app, **Settings → Recording
& OBS → Virtual camera** writes the same keys through Go
(`backend/cmd/mirrpane/vircam_windows.go`), pointing at the DLL bundled beside
`MirrPane.exe` in `virtual-camera\MirrPaneVirtualCamera.dll`. Installing prefers
the machine-wide root `HKEY_LOCAL_MACHINE\Software\Classes`: the app
re-executes itself with `--mirrpane-vircam-install -dll <path>` through the UAC
prompt (the hidden helper only touches HKLM and only registers a file named
`MirrPaneVirtualCamera.dll`), then drops the signed-in user's `HKCU` keys. Apps
that do not read the per-user class root — 抖音直播伴侶 enumerates only the
machine-wide cameras (OBS Virtual Camera, WebcastMate) — need this machine-wide
registration; the per-user root is what Discord, browsers and ffmpeg see. If
the user declines the UAC prompt, a fresh install falls back to the per-user
keys, which the card marks **已安裝（僅目前使用者）** and offers **安裝到全系統**
for. Updating, reinstalling or removing a machine-wide registration runs
`--mirrpane-vircam-install` / `--mirrpane-vircam-remove` elevated and is left
unchanged when the prompt is declined. After every successful change the app
broadcasts `WM_DEVICECHANGE` (`DBT_DEVNODES_CHANGED`) so running apps
re-enumerate devices. The card reports four states: **installed** when every
registered value (class name, `InprocServer32` path and `ThreadingModel`, and
the Instance key's `CLSID`, `FriendlyName` and `FilterData`) matches what this
build writes and the path is the bundled DLL; **update available** when the
path differs, one of the two keys is missing, or any value is missing or
differs (a partial install, or a registration from an older build) — pressing
the button rewrites every key; **component missing** when the bundled DLL is
absent (only **移除** is offered for a leftover registration); and **not
installed**. An existing per-user registration is the effective one in the
merged class view (it shadows HKLM). The status shows **使用中** while the
receiver reports the camera is pulling frames. No `regsvr32` is needed for
normal use.

## Building and testing

```powershell
.\virtual-camera\build.ps1            # builds the DLL + self-test and runs it
.\virtual-camera\build.ps1 -SkipTest  # build only
```

Needs the MSVC x64 toolchain (Visual Studio 2022 Build Tools, C++ workload). It
compiles `obs-plugin\src\mirrpane_shm.c` as C alongside the C++ filter and links
only against the Windows SDK (`strmiids.lib` and system DLLs).

Manual check with FFmpeg (after registering, for example with the app's install
button or `regsvr32`):

```powershell
ffmpeg -list_devices true -f dshow -i dummy
# "鏡屏 MirrPane" (video)
ffmpeg -f dshow -i video="鏡屏 MirrPane" -frames:v 5 out%d.png
```

## Limits

- 64-bit DirectShow applications only; 32-bit DirectShow apps may still list
  "鏡屏 MirrPane" when the per-user registration exists but cannot open the
  64-bit DLL. Media Foundation apps do not see the camera.
- The camera is enumerable as soon as it is registered, before any AirPlay or
  Android session; without a published picture it outputs black. Apps that
  cache their device list (抖音直播伴侶) may need a restart after installing.
- Video only (no audio pin).
- One picture source per process; several apps may each open the camera and
  receive the same shared-memory frames.
