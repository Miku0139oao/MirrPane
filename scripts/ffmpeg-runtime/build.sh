# Builds the pinned minimal FFmpeg shared runtime that MirrPane loads:
# H.264 decode (D3D11VA hardware and software fallback), the H.264 parser, AAC
# decode, the Media Foundation H.264 encoder (h264_mf, used to record an
# AirPlay stream that cannot start from a keyframe), the native AAC encoder
# (recording MP4 audio), swscale and swresample.
# No other codecs, filters, programs or network components are compiled in,
# which keeps the four DLLs at ~6 MB instead of the ~129 MB of a full build.
#
# Run under MSYS2 MINGW64 (CI uses msys2/setup-msys2 with
# mingw-w64-x86_64-gcc, mingw-w64-x86_64-nasm, git, make and sed).
#
# Environment:
#   FFMPEG_COMMIT  Full commit in FFmpeg/FFmpeg to build.
#   OUT_DIR        Staging directory (MSYS path); receives bin/ with the four
#                  DLLs and LICENSE.txt (lgpl 2.1 text; the app's extractor
#                  renames it to COPYING).
#
# The Go decoder tests in backend/internal/decode verify the DLL ABI after
# this script runs; keep the DLL major versions in sync with
# backend/internal/ffmpeg/runtime.go (the workflow refuses mismatches).
set -euo pipefail

: "${FFMPEG_COMMIT:?FFMPEG_COMMIT is required}"
: "${OUT_DIR:?OUT_DIR is required}"
export PATH="/mingw64/bin:/usr/bin:$PATH"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
cd "$work"

# Fetch the exact commit object; git verifies the content against the SHA, so
# no separate source archive hash is needed.
git init -q src
cd src
git remote add origin https://github.com/FFmpeg/FFmpeg
git fetch -q --depth 1 origin "$FFMPEG_COMMIT"
git checkout -q FETCH_HEAD
if [ "$(git rev-parse HEAD)" != "$FFMPEG_COMMIT" ]; then
  echo "fetched $(git rev-parse HEAD), expected $FFMPEG_COMMIT" >&2
  exit 1
fi

./configure \
  --arch=x86_64 --target-os=mingw32 \
  --disable-everything --disable-programs --disable-doc --disable-network --disable-autodetect \
  --disable-avdevice --disable-avfilter --disable-avformat \
  --enable-d3d11va --enable-decoder=h264 --enable-decoder=aac --enable-parser=h264 \
  --enable-hwaccel=h264_d3d11va --enable-hwaccel=h264_d3d11va2 \
  --enable-mediafoundation --enable-encoder=h264_mf --enable-encoder=aac \
  --enable-shared --disable-static --enable-w32threads \
  --extra-ldflags=-static-libgcc

# The build must stay LGPL so the runtime can ship beside the GPLv3 app
# without pulling GPL-only components into the shared libraries.
if ! grep -q '^#define FFMPEG_LICENSE "LGPL version 2.1 or later"$' config.h; then
  echo "unexpected FFmpeg license configuration" >&2
  grep '^#define FFMPEG_LICENSE' config.h >&2 || true
  exit 1
fi

# The app only accepts the h264_d3d11va2 configuration (AV_PIX_FMT_D3D11,
# HW_DEVICE_CTX); the legacy h264_d3d11va alone forces software decoding.
if ! grep -q '^#define CONFIG_H264_D3D11VA2_HWACCEL 1$' config_components.h; then
  echo "h264_d3d11va2 hwaccel is not enabled" >&2
  exit 1
fi

# Recording an AirPlay stream mid-GOP re-encodes through h264_mf.
if ! grep -q '^#define CONFIG_H264_MF_ENCODER 1$' config_components.h; then
  echo "h264_mf encoder is not enabled" >&2
  exit 1
fi

# MP4 recordings encode their PCM soundtrack to AAC with the native encoder.
if ! grep -q '^#define CONFIG_AAC_ENCODER 1$' config_components.h; then
  echo "native AAC encoder is not enabled" >&2
  exit 1
fi

# MinGW's POSIX thread model leaves clock_gettime64/nanosleep64 imports in
# avutil (libwinpthread-1.dll). Link winpthread statically so the runtime
# needs no DLL beside the four pinned ones.
sed -i 's#^EXTRALIBS-avutil=.*#& -Wl,-Bstatic -lwinpthread -Wl,-Bdynamic#' ffbuild/config.mak

make -j"$(nproc)"

dlls=(
  libavcodec/avcodec-63.dll
  libavutil/avutil-61.dll
  libswscale/swscale-10.dll
  libswresample/swresample-7.dll
)
strip --strip-unneeded "${dlls[@]}"
for dll in "${dlls[@]}"; do
  test -s "$dll" || { echo "missing $dll" >&2; exit 1; }
done

# The installed runtime may not depend on any DLL we do not ship. Only system
# libraries, the UCRT/MSVCRT runtime and its own sibling avutil are allowed.
for dll in "${dlls[@]}"; do
  while IFS= read -r import; do
    lower="$(printf '%s' "$import" | tr 'A-Z' 'a-z')"
    case "$lower" in
      kernel32.dll|user32.dll|ole32.dll|oleaut32.dll|advapi32.dll|bcrypt.dll|msvcrt.dll|d3d11.dll|dxgi.dll|mfplat.dll|mf.dll|mfreadwrite.dll|shlwapi.dll|propsys.dll|cfgmgr32.dll|api-ms-win-crt-*.dll|avutil-61.dll) ;;
      *) echo "$dll imports unexpected $import" >&2; exit 1 ;;
    esac
  done < <(objdump -p "$dll" | sed -n 's/^[[:space:]]*DLL Name: //p')
done

mkdir -p "$OUT_DIR/bin"
cp libavcodec/avcodec-63.dll "$OUT_DIR/bin/avcodec-63.dll"
cp libavutil/avutil-61.dll "$OUT_DIR/bin/avutil-61.dll"
cp libswscale/swscale-10.dll "$OUT_DIR/bin/swscale-10.dll"
cp libswresample/swresample-7.dll "$OUT_DIR/bin/swresample-7.dll"
cp COPYING.LGPLv2.1 "$OUT_DIR/LICENSE.txt"
