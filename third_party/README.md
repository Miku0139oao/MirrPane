# FFmpeg runtime

MirrPane uses FFmpeg for H.264/AAC-ELD decoding, color conversion and resampling,
the Media Foundation H.264 encoder (re-encoded recordings) and the native AAC
encoder (MP4 recording audio).
The Go backend calls its shared libraries using [purego](https://github.com/ebitengine/purego)
and the Windows x64 ABI. The native MyGo UI and the receiver both build with
`CGO_ENABLED=0`. Packaging needs Go, PowerShell, and the shared runtime DLLs.

## Detecting and downloading

`scripts/fetch-ffmpeg.ps1 -Pinned` verifies the four DLLs and their licence
against the [pinned file hashes](../backend/internal/ffmpeg/pinned-files.sha256).
When the cache needs repair, the Go `cmd/ffmpeg-setup` helper downloads the
pinned Windows x64 runtime archive built by this repository's
`ffmpeg-runtime` workflow and checks its size and SHA-256 before
installing the runtime. Use `-Force` to fetch the pinned build again and
`-PassThru` to return the DLL directory to a build script.

The application performs the same setup automatically if no shared runtime can
be found beside the executable or in its `ffmpeg/` cache. Set
`MIRRPANE_FFMPEG_DIR` to an explicit directory to override discovery. `PATH`
and the current working directory are never consulted. An invalid override is
reported as an error so it cannot silently use another installation. A static
`ffmpeg.exe` alone does not provide the required DLLs.

Normal release archives include the four DLLs in `ffmpeg/` beside `MirrPane.exe`
and work offline. First-run downloads, when needed, stay under `ffmpeg/`.
Existing installations are reused without an automatic update on each launch.

## Supported ABI

| Library | DLL | Minimum version |
| --- | --- | --- |
| libavcodec | `avcodec-63.dll` | 63.28.100 |
| libavutil | `avutil-61.dll` | 61.21.100 |
| libswscale | `swscale-10.dll` | 10.6.100 |
| libswresample | `swresample-7.dll` | 7.7.100 |

The checked-in layouts were generated from the FFmpeg `ae9f4540cb` headers the
pinned runtime (`N-129166-gae9f4540cb-20261223`) was built from. Matching major
versions are required and
older minor versions are rejected before any native structure is accessed.
Missing exports and incompatible runtimes return ordinary Go errors. DLLs are
loaded with absolute paths and scoped dependency lookup; no global PATH or
system-wide installation is modified. `decode.Version()` reports the loaded build.

FFmpeg's public API is documented in the upstream
[AVCodecContext](https://ffmpeg.org/doxygen/trunk/structAVCodecContext.html) and
[AVFrame](https://ffmpeg.org/doxygen/trunk/structAVFrame.html) references.

## Maintainer ABI upgrades

This is an optional maintenance operation, not part of a normal build:

1. Obtain the FFmpeg source matching the runtime's pinned commit (the
   `FFMPEG_COMMIT` in `.github/workflows/ffmpeg-runtime.yml`) and its headers.
2. Run `scripts/generate-ffmpeg-abi.ps1 -Headers <include-directory> -Compiler <gcc.exe>`.
   The generator compiles a temporary layout probe and emits Go structure padding,
   constants, and compile-time assertions for every accessed offset and structure size.
3. Update the supported DLL names in the runtime manager and PowerShell helpers
   if the major versions change. Check all public function signatures against
   the new headers and run the fixture tests with both GPU and software decoding.
4. Keep rejecting newer unsupported ABIs; downloading a newer release must not
   bypass the structure-layout checks.

MirrPane is distributed under GPLv3; see the repository's LICENSE. The FFmpeg
shared runtime it loads is built from upstream FFmpeg under the GNU LGPL
version 2.1 or later (`scripts/ffmpeg-runtime/build.sh`); the corresponding
source, build scripts and asset hashes are referenced in each release's
SOURCE.txt.

# Native DLLs

The OBS plugin (`obs-plugin/MirrPaneOBS.dll`) and the virtual camera
(`virtual-camera/MirrPaneVirtualCamera.dll`) are built from this repository's
sources by `.github/workflows/native.yml` whenever `obs-plugin/` or
`virtual-camera/` changes. The workflow self-tests both components, packs them
deterministically into `MirrPane-native-<fingerprint12>-win64.zip` (containing
`BUILDINFO.txt` and `SHA256SUMS`) and publishes it as an immutable release
asset (`make_latest=false`). The archive's SHA-256 is then pinned in
`native-dlls.lock` at the repository root.

`scripts/native-dlls.ps1` fetches the pinned archive into the gitignored cache
`third_party/native-dlls/runtime-<sha16>/` and verifies the archive SHA-256,
the per-file `SHA256SUMS`, and the protocol identity exported by both DLLs
(`MirrPaneShmProtocol` / `MirrPaneShmMagic`, read from the PE export table by
`backend/cmd/native-dll-check`, without loading the DLLs). `package.ps1` and
the CI workflows use it by default; `package.ps1 -RebuildNative` (or
`obs-plugin/build.ps1` + `virtual-camera/build.ps1` directly) builds from
source with MSVC instead. The fingerprint covers the native sources and build
scripts only, so Go-only or docs-only commits reuse the pinned package. Test
sources (`obs-plugin/test/`, `virtual-camera/test/`) still trigger the workflow
so the self-tests run, but do not change the fingerprint: the existing release
for that fingerprint is reused and the lock stays as it is.

The shared-memory protocol `Local\MirrPaneOBS` is version 1 throughout. Its
slot format 3 (`FormatNV12`) and the virtual-camera request word in
`Reserved1[3]` were added without a version bump: an older DLL ignores the
NV12 slot and receives RGBA, an older receiver ignores the request word and
publishes RGBA, and the two sides fall back to the RGBA path in both cases.
The request word carries the low 16 bits of the requesting process's pid
(bits 48..63); the receiver only acts on it while `Reserved1[1]` names the
same pid, so a stale request from a crashed camera never steers another
camera's output.

The receiver also creates a dedicated section for the DirectShow virtual
camera, `Local\MirrPaneVCam`, with the same control page, magic, version and
slot protocol, but three slots sized for the tightly packed NV12 picture of
the full 4096x2304 capacity (`0xD80000` bytes each) instead of RGBA, and no
audio. The camera attaches, heartbeats and writes its request there, and the
receiver publishes its requested NV12 picture there (or, without a valid
request, the source-size NV12 picture when the even decoded dimensions fit the
slot, otherwise CPU RGBA at the source size), so the OBS section stays
independent and the OBS plugin keeps its GPU zero-copy path while a camera is
attached. The receiver creates the dedicated section only after it owns the
OBS section, so a second receiver refused the OBS section (another one is
live, possibly an older build) does not claim the camera section either.
This is additive and works in both directions: a filter opens the dedicated
section when a live receiver owns it and otherwise falls back to the OBS
section, moving over without a restart when a live receiver appears there (or
back when the dedicated receiver exits); the receiver still honours the
legacy camera words in the OBS section: an older receiver publishes CPU RGBA
there, while a newer one honours a request word there while the OBS plugin is
not attached and keeps CPU RGBA for both when it is. Neither side requires a
version bump.

The fingerprint hashes text sources with CRLF normalized to LF, so the same
commit gets the same fingerprint whether it was checked out with
`core.autocrlf=true` or `false`.
