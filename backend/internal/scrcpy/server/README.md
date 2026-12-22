# scrcpy server (pinned)

`scrcpy-server-v5.0.1.jar` is the Android server built from the unmodified
[Genymobile/scrcpy v5.0.1](https://github.com/Genymobile/scrcpy/tree/v5.0.1)
source with upstream's Gradle-free build script (`server/build_without_gradle.sh`:
`javac` + `d8`), redistributed under the Apache License 2.0 (see `LICENSE.txt`).

- Source: scrcpy v5.0.1 source tarball (`server/src/main/java`, 91 Java files,
  no Kotlin sources)
- Build: `server/build_without_gradle.sh` against Android platform 36
  (`platform-36_r02`) and build-tools 36.0.0 with JDK 25
- SHA-256: `ea67422ad2bbe99ad32ef60f440718d1db846159b8643777e49dcbb5bd4d3c68`
  (99,754 bytes; single `classes.dex` entry, 222,464 bytes, 161 classes)
- The Go code embeds this file (`//go:embed`) and pushes it to
  `/data/local/tmp/scrcpy-server.jar` on the device, exactly as scrcpy's own
  client does.

## Why this is not the release asset

The official `scrcpy-server-v5.0.1` release asset is 733,930 bytes
(SHA-256 `764eb6f79811d5211fe9df341120882ba9994c7a61b897d7bf3fb662e53bc536`).
Since v4.0 (AGP 9.1.0) the Gradle build's built-in Kotlin automatically adds
the unreferenced `kotlin-stdlib` to the server module — 1,051 `kotlin.*`
classes, about 88% of the bytecode — even though scrcpy's server is pure Java.
Building the same v5.0.1 sources without Gradle yields a 99,754-byte jar with
the same protocol, version string and features (all 113 non-synthetic upstream
`com.genymobile.scrcpy.*` classes; only the unused `R` class, an unused AIDL
stub and AGP's synthetic classes differ), and it cuts the jar pushed to the
device on every connect by 7.4x. Upstream CI runs the same script on every
release (`test-build-scrcpy-server-without-gradle`).

## Updating

Unpack the new source tarball and run `server/build_without_gradle.sh` with
`ANDROID_HOME` containing `platforms/android-36` and `build-tools/36.0.0`
(see the script header for the `ANDROID_PLATFORM` / `ANDROID_BUILD_TOOLS`
overrides), then replace this jar and bump `ServerVersion` in the scrcpy
package. On Windows the same steps work with `aidl.exe` given absolute paths,
`;` as the `javac` classpath separator, and `d8` run as
`java -cp lib/d8.jar com.android.tools.r8.D8` over every `.class` under the
build directory (the `-build-tools/d8` shell wrapper is not used); `d8`
already writes the single-entry zip that the script renames to
`scrcpy-server`.

The wire protocol is version-coupled: never mix a jar and a client version.
