# MirrPane User Guide

MirrPane turns a Windows PC into an **AirPlay screen-mirroring receiver for iPhone and iPad**, and can also mirror an **Android phone** over ADB into the same window, with your mouse, wheel and keyboard operating the phone.

- Project home: [README](../README.en.md)
- Download: [Windows installer (recommended)](https://github.com/Miku0139oao/MirrPane/releases/latest) · [Portable, full](https://github.com/Miku0139oao/MirrPane/releases/latest) · [Portable, lite](https://github.com/Miku0139oao/MirrPane/releases/latest)

---

## 1. Requirements

| Item | Requirement |
| :--- | :--- |
| System | Windows 10 / 11 x64 |
| Network | PC and phone on the same local network (same Wi-Fi or router) |
| iPhone / iPad | Any model that supports AirPlay Screen Mirroring |
| Android | Android 11 or later (audio needs 11+; video works from 5.0) |
| Android connection | `adb` (Android Platform Tools) on the PC, see section 4; if it is missing, the Android devices dialog downloads it in one click |
| Privileges | No administrator rights required |

---

## 2. Install and first launch

### 2.1 Installer (recommended)

1. Download `MirrPane-<version>-setup.exe` from [Releases](https://github.com/Miku0139oao/MirrPane/releases/latest).
2. Run it. The installer is **per-user**, needs no administrator rights, and installs to
   `%LOCALAPPDATA%\Programs\MirrPane`. Both the wizard and the uninstaller are native pure-Go MyGo windows (the same UI framework as the app), available in Traditional Chinese and English (chosen from the Windows display language; when the display language is neither Chinese nor English the wizard's first page offers a 繁體中文 / English switch, and `/LANG=english` or `/LANG=chinesetraditional` selects it explicitly).
3. It adds a Start Menu shortcut and, optionally, a desktop shortcut.
4. To remove it, open **Settings → Apps → Installed apps**, find MirrPane and uninstall. The uninstaller first closes MirrPane running from the install folder and asks whether to keep settings, logs and screenshots (**kept by default**; recordings are always kept). See section 9, Uninstalling.

#### Silent install and uninstall (advanced)

Both the installer and the uninstaller accept Inno-compatible command-line switches for batch or automated use:

```powershell
# Silent install (no progress window or prompts); /DIR sets the install folder and is optional
.\MirrPane-<version>-setup.exe /VERYSILENT /SUPPRESSMSGBOXES /NORESTART /DIR="D:\Apps\MirrPane"
# Add /TASKS="desktopicon" for a desktop shortcut; /LOG="install.log" writes a detailed log

# Silent uninstall: keeps settings, logs, screenshots and recordings
& "$env:LOCALAPPDATA\Programs\MirrPane\unins000.exe" /VERYSILENT /SUPPRESSMSGBOXES /NORESTART

# Also delete settings, logs and screenshots (recordings are always kept)
& "$env:LOCALAPPDATA\Programs\MirrPane\unins000.exe" /VERYSILENT /SUPPRESSMSGBOXES /NORESTART /DELETEUSERDATA
```

- With `/VERYSILENT`, `/SILENT` or `/SUPPRESSMSGBOXES`, the uninstaller does not ask whether to keep settings and always **keeps** settings, logs and screenshots; add `/DELETEUSERDATA` to delete them (with `/DELETEUSERDATA` even an interactive uninstall deletes them without asking).
- Other switches: `/TASKS="desktopicon"` (`*` selects every task, `!desktopicon` excludes one), `/LANG=english` or `/LANG=chinesetraditional` (installer and uninstaller; on the uninstaller it overrides the language recorded at install time), `/RELAUNCH` (start the installed app again after a silent install; used by the in-app updater), `/LOG=<path>` (a relative path resolves against the current folder).
- Exit codes: 0 on success, 1 on failure, 2 when Cancel is pressed in the wizard, for both Setup and the uninstaller. `/SILENT` runs in a compact progress window without prompts; `/VERYSILENT` shows no window at all, and a failed install reports itself with a native message box (suppress it with `/SUPPRESSMSGBOXES`), while a failed uninstall reports exit code 1.
- The installer and uninstaller only close MirrPane running from the install folder; portable or demo copies in other folders are left alone.

### 2.2 Portable builds (no installation)

- **Full** `MirrPane-<version>-win64.zip`: bundles the FFmpeg runtime; extract and run offline.
- **Lite** `MirrPane-<version>-win64-lite.zip`: no FFmpeg (about 8 MB). The **first launch needs a network connection**; it downloads and SHA-256-verifies the pinned runtime.

Extract to a writable folder (for example `D:\Tools\MirrPane`) and run `MirrPane.exe`. Settings, logs, screenshots and recordings (by default) stay in that folder and no registry keys are written by default; the only exceptions are the current user's Run entry when Launch at sign-in is enabled, and the camera registration written when you press 安裝虛擬攝影機 (by default the machine-wide `HKLM\Software\Classes`, which needs administrator rights; if you decline on a first install, the current user's `HKCU\Software\Classes`; press 移除 to delete it). Recordings can be saved to another folder chosen in Settings.

> To verify a download, compare its SHA-256 from `Get-FileHash` with the `.sha256` file beside it.

### 2.3 What the first launch shows

1. **Windows SmartScreen**: release builds are not code-signed yet, so Windows may show “Windows protected your PC”. Choose **More info → Run anyway**.
2. **Windows Firewall**: the first launch asks whether `MirrPane.exe` may access the network. Allow **private networks** (AirPlay and wireless Android debugging need it). If you dismissed it, re-allow the app under **Windows Security → Firewall & network protection → Allow an app through firewall**. Port numbers, network profiles and VPN troubleshooting are in section 8, Firewall and VPN.
3. The window shows “starting receiver”, then the **waiting screen**.

> Only one MirrPane runs per logon session. Launching it again brings the existing window to the front instead of starting a second receiver.

---

## 3. Using an iPhone or iPad (AirPlay)

![Waiting screen](images/waiting.png)

1. Make sure the iPhone/iPad and the PC are on the **same Wi-Fi**.
2. On the iPhone/iPad open **Control Center**:
   - Face ID models: swipe down from the top-right corner.
   - Touch ID models: swipe up from the bottom.
3. Tap **Screen Mirroring** (the two overlapping rectangles).
4. Choose the receiver in the list (the default name is **鏡屏**).
5. The waiting screen turns into the phone's screen and mirroring starts.

### Does the first connection need approval?

- **Not by default**: a paired device is added to the trust list on first use.
- To approve every new device yourself, open **Settings → General → Require manual approval for the first connection**. A “pending device” card then appears on the waiting screen; check the name and fingerprint, press **Allow connection**, then select the receiver again on the phone.
- To forget all trusted devices: **Settings → General → Maintenance → Clear trusted devices**. The next connection is added again (automatically, or after approval).

### Audio

AirPlay audio plays through the device chosen under **Settings → Audio → Output device**; the default, **System default**, follows the current default Windows playback device. If you hear nothing:

1. Make sure the toolbar is not muted and the volume is not 0 (`M` toggles mute).
2. Make sure **Settings → Audio → Output device** points at the right playback device (or System default), and that MirrPane is not muted in the Windows volume mixer.
3. Make sure Bluetooth headphones (for example AirPods) are connected to **this PC** and are being worn; unworn headphones play “somewhere” you cannot hear.
4. If it is still silent, see the troubleshooting steps in section 8.

---

## 4. Using an Android phone (ADB / scrcpy)

MirrPane embeds the [scrcpy](https://github.com/Genymobile/scrcpy) 5.0.1 client; you do not need to install scrcpy, but the PC needs Android's `adb` (if it is missing, MirrPane can download it in one click — see 4.1).

### 4.1 Prepare `adb` (once)

Any of these:

- **One-click download inside MirrPane (recommended)**: when the PC has no `adb`, press **Android 裝置** on the waiting screen; under the error message the dialog shows a **一鍵下載並安裝 adb** button. MirrPane downloads Google's Android Platform Tools (the platform-tools zip, about 8 MB), verifies it against the checksum published in Google's repository manifest, and extracts it into the program folder's `platform-tools` (next to `MirrPane.exe`, already part of MirrPane's search order). It needs no administrator rights and does not modify `PATH`. If you are offline or the download fails, the manual options below still work.
- **winget**:

  ```powershell
  winget install --id Google.PlatformTools -e
  ```

- Or download [Android Platform Tools](https://developer.android.com/tools/releases/platform-tools), extract it and add the folder to `PATH`.
- MirrPane searches: the `MIRRPANE_ADB` environment variable → `PATH` → the WinGet install → `%LOCALAPPDATA%\Android\Sdk\platform-tools` → an Android SDK under your user folder → `platform-tools` beside the app → `C:\platform-tools`.
- You can also point `MIRRPANE_ADB` directly at `adb.exe`.

### 4.2 Enable USB debugging on the phone

1. **Settings → About phone → Build number**: tap it seven times to unlock **Developer options**.
2. **Settings → System → Developer options → USB debugging**: turn it on.
3. Connect the phone over USB; when the phone asks “Allow USB debugging?”, tap **Allow** (ticking “Always allow” is convenient).

### 4.3 USB connection (quickest)

![Android devices](images/android-devices.png)

1. On the waiting screen press **Android 裝置** (Android devices).
2. The dialog lists the phones adb can see (model and serial). States:
   - **已授權** (authorized): ready to connect.
   - **待授權** (unauthorized): accept the USB-debugging prompt on the phone.
   - **離線** (offline): replug the cable, or run `adb kill-server` and refresh.
3. Press **連線** (Connect) on the phone's row. The screen switches to the phone, and the toolbar gains Android navigation buttons.

### 4.4 Wireless connection (Android 11+)

1. Phone and PC on the same Wi-Fi.
2. On the phone open **Developer options → Wireless debugging → Pair device with pairing code**.
3. In MirrPane's Android dialog the wireless section lists the pairing and connect services adb discovered over mDNS. Enter the IP:port shown in the pairing window and the 6-digit code (the address field is already filled in when possible), then press **配對** (Pair).
4. After pairing, MirrPane finds the phone's connect service by itself and connects wirelessly ("paired, wirelessly connected at IP:port"). If the network blocks mDNS, enter the IP:port shown on the wireless-debugging main screen and press **無線連線** (Connect wirelessly) instead.
5. Once connected the phone appears in the device list; press **連線** (Connect) on its row.

> Pairing and connecting use different ports: the pairing port stops listening when its dialog closes, and every toggle of wireless debugging (or reboot) changes the ports. "Connection refused" usually means a stale port or the pairing window's port — click a discovered service in the dialog to fill in the right address, or re-check the current IP:port on the phone's wireless-debugging screen.

### 4.5 Operating Android with mouse and keyboard

![Android mirroring](images/android-live.png)

| Input | Android action |
| :--- | :--- |
| Left click | Tap |
| Left-button drag | Swipe (scroll lists, pull down the shade) |
| Wheel | Scroll |
| `Esc` | Back |
| Arrow keys / `Enter` / `Backspace` / `Tab` / `Delete` | The matching Android keys |
| Toolbar “←” | Back |
| Toolbar “Home” | Home |
| Toolbar “▣” | Recents |
| Toolbar “↻” | Rotate the phone |
| Toolbar “screen-slash” | Screen-off control: blank the phone panel while mirroring and input keep working (`Ctrl+O`) |

- **Screen-off control**: the toolbar's screen-slash icon (or `Ctrl+O`) blanks the phone panel through display power (SurfaceControl) rather than a POWER press, so the device stays awake and unlocked while the mirror stream, mouse, wheel and keyboard input all keep working. Press it again (or `Ctrl+O`) to light the screen. During a session the receiver signals user activity periodically by default so the phone does not sleep on its screen timeout; turn that off in **Settings → General → Android mirroring → Keep the phone awake while connected** (applies to the next connection). The panel is restored automatically on disconnect or exit; if the connection drops abruptly (unplugged cable or lost network) before the restore lands, press the phone's power button once.

- In Android mode a **double click does not toggle fullscreen** (it would send two taps to the phone); use `F11` or the fullscreen button. On narrower windows the navigation keys, screen-off control and recording fold into the **More (⋯)** menu at the far right of the toolbar.
- Android sessions can be recorded too (the toolbar's record button or `Ctrl+R`); see [Screen recording](#53-screen-recording).
- Android audio (Android 11+) plays as 48 kHz stereo through the device chosen under Settings → Audio → Output device (System default follows the Windows default); volume, mute and the anti-jitter buffer are shared with AirPlay.
- **Text input**: press `F2` (or **More → 輸入文字…** on the toolbar) to open a text box and send text to the phone's focused field; short ASCII text is injected as key events, while Chinese or longer text is pasted through the phone clipboard. While Android is mirroring, `Ctrl+Shift+V` pastes the PC clipboard text into the phone's focused field. With the toolbar unfocused, arrows, Enter, Tab, Backspace and Delete are forwarded to the phone, including auto-repeat.
- **Clipboard sync**: during Android mirroring, text is synced both ways between the PC and phone clipboards: copy on the phone and paste on the PC, or copy on the PC and long-press a text field on the phone to paste. Turn it off under Settings → General → Android mirroring → Sync clipboard (PC ↔ phone) (applies to the next connection). Text already on the PC clipboard when the session connects is not pushed to the phone.
- **Drop files onto the phone**: while Android is mirroring, drag files from Explorer onto the MirrPane window and drop them: ordinary files go to the phone's `Download` folder and the media scanner is notified, while `.apk` files are installed directly with `adb install -r`. Toasts report success, renames or failures, and a hint appears while dragging over the picture. Files with the same name in one drop are renamed to `name (2).ext` instead of overwriting each other. Up to 32 files at a time; folders are not supported. AirPlay and demo mode do not take drops.
- **Mirror quality**: the Android device dialog offers resolution (native / 1080p / 720p), max FPS (auto / 60 / 30) and bit rate (default / 8 / 4 / 2 Mbps), applied on the next connection; lower settings reduce wireless latency and bandwidth. The last wireless address is remembered and prefilled, and **自動重新連線上次的 Android 裝置** reconnects the last device automatically when it reappears over USB or wireless debugging (not after a manual disconnect; the device must have connected successfully once).
- To end an Android session: the power button at the far right of the toolbar, or **Android 裝置 → Disconnect**.
- AirPlay and Android are mutually exclusive: if an iPhone starts mirroring while Android is connected, Android yields; while AirPlay is live, Android connections are refused.

---

## 5. Interface tour

### 5.1 Waiting screen

![Waiting screen](images/waiting.png)

| Area | Meaning |
| :--- | :--- |
| Left rail | Input source (the AirPlay status row and the **Android devices** button), endpoint summary (IP:port, **Copy address**, canvas resolution · frame rate), Re-broadcast (after mDNS changes or when the phone cannot find the PC), and Open screenshots folder; on narrower windows the rail folds away — the address moves into the card and the maintenance buttons sit under it |
| Receiver name | The name iPhone/iPad show under Screen Mirroring; editable in Settings |
| Connect guide | One line inside the card: open Control Center on the iPhone or iPad, tap Screen Mirroring and pick the receiver name; on narrow windows it becomes a step hint with the address and **Copy address** inside the card |
| Top-right icons | Always on top, fullscreen, logs, shortcut reference, settings |

### 5.2 Live toolbar and HUD

![Live toolbar and HUD](images/live.png)

The toolbar hides after 2 seconds without pointer movement; move the pointer to reveal it. You can also hide it with one click using the hide-toolbar button (a slashed-eye icon) at the right of the toolbar or the `B` key; a manually hidden toolbar ignores ordinary pointer movement and comes back at the top edge of the window, on a click on the picture (AirPlay), with `B` / `F10`, or when the next session starts. On narrower windows the camera, video-only window, pin, logs and recording fold into the **More (⋯)** menu at the far right; on narrow Android windows the navigation keys and recording fold into More too. From left to right:

| Control | Meaning |
| :--- | :--- |
| Sender · resolution · fps | Current source and stream state; Android adds “· Android”, and screen-off control adds “· screen-off” |
| Android navigation keys | While Android is connected the left side of the toolbar offers Back, Home, Recents, Rotate and screen-off control; on narrower windows they fold into More |
| Speaker + slider | Mute and volume (`M` toggles mute) |
| Camera | Snapshot (`Ctrl+S`) saved as PNG into `screenshots\` and copied to the clipboard at the same time (paste it straight into other apps) |
| Record (● / ■) | Start/stop recording (`Ctrl+R`) into `recordings\` by default (configurable in Settings); while recording the button expands into a stop pill with the elapsed clock, and a `REC mm:ss` pill with the live file size and file name appears at the bottom of the picture |
| Display icon | “Display” menu: rotate, flip, fill, performance HUD |
| Pin | Always on top (`Ctrl+T`) |
| Fullscreen | Enter/leave fullscreen (`F11`; double-click also works, except in Android mode) |
| Document icon | Logs (`Ctrl+L`) |
| Gear | Settings (`Ctrl+,` or `Ctrl+K`) |
| Hide toolbar | Hide the toolbar at once (`B`); it returns at the top edge, with `B` / `F10`, on a click on the picture (AirPlay), or when the next session starts |
| Power | Disconnect, or end the Android session |

**Display menu** (the display icon in the toolbar):

- **Rotate 90°** (`R`); when the picture's orientation flips from portrait to landscape or back (the phone rotates, or you press `R`), the window adjusts its aspect ratio to fit the picture (on by default; turn it off under Settings → System)
- **Flip horizontally** (`H`)
- **Fill the window** (`Z`): crop the edges to fill; off keeps the full aspect ratio
- **Performance HUD** (`I`)

**Performance HUD** shows:

- Current fps and resolution
- Decode latency (average / p95 against the 16.7 ms budget at 60 fps)
- Audio buffer (milliseconds / underruns)
- Lagged frames (producer-to-UI frame distance) and dropped frames (skipped because they could not be shown)

The HUD corner is configurable; when the HUD is off it takes no space.

### 5.3 Screen recording

While mirroring, press the toolbar's record icon (or `Ctrl+R`) to start and press it again to stop; on narrow windows it lives in the **More (⋯)** menu. Both AirPlay and Android sessions are supported.

- **File and format**: recordings are saved as `MirrPane-<date>-<time>.mp4` (for example `MirrPane-20261222-153000.mp4`) by default; the name can be customized with a template under Settings → Recording & OBS → 檔名 (see “File name template” below). Recordings go under `recordings\` in the program folder by default; choose another folder with **變更…** under Settings → Recording & OBS (applies to the next recording). Capture writes a Matroska working file (`.mkv` of the same name): the H.264 bitstream is written as received; for MP4 recordings audio is encoded to AAC-LC (48 kHz stereo, 256 kbps) on the recording worker and written to the working file as it arrives (falling back to PCM if the encoder is unavailable), while MKV recordings keep lossless 48 kHz stereo 16-bit PCM; audio is the decoded signal taken before playback, so it is captured regardless of mute and volume. When recording stops, a background conversion produces the MP4: the H.264 and AAC samples are copied unchanged (only the PCM fallback path encodes audio with the AAC encoder built into the FFmpeg runtime); the result is written to a temporary `.mp4.partial`, renamed into place, and the `.mkv` is removed. If the conversion fails the `.mkv` is kept and the toast explains why. If the `.mkv` is still open in another program (a player, Explorer's preview pane) when the conversion finishes, it is retried every 0.5 seconds for up to 2 minutes and removed as soon as the other program lets go, so two files are not left behind. Choose **MKV** (`.mkv`, lossless PCM audio) under Settings → Recording & OBS → 格式 to keep the original container and lossless sound; Windows' built-in players cannot play PCM in MKV, so use VLC or MPV.
- **File name template**: Settings → Recording & OBS → 檔名 sets the name of new recordings (without the extension, which the format adds), defaulting to `MirrPane-{date}-{time}`; the field shows a live preview of the next recording's name. Placeholders: `{date}` (local date, e.g. `20261222`), `{time}` (local time, e.g. `153000`), `{datetime}` (`20261222-153000`), `{source}` (`airplay` or `android`) and `{format}` (`mp4` or `mkv`). Date and time take an optional pattern: `{date:yyyy-MM-dd}`, `{time:HH.mm.ss}`, `{datetime:yyyyMMdd-HHmmss}`, with pattern letters `yyyy` (four-digit year), `yy` (two-digit year), `MM` (month), `dd` (day), `HH` (24-hour), `mm` (minute) and `ss` (second); every other character is copied as written. `{{` and `}}` produce literal braces, and an unknown `{…}` stays in the name unchanged. Characters Windows forbids (`< > : " / \ | ? *`) become `_`, trailing dots and spaces are dropped, reserved names such as `CON`, `NUL` or `COM1` get a leading `_`, and subfolders are not supported. An existing file is never overwritten: `-2`, `-3`… is appended instead.
- **Quality**: Android video and an AirPlay recording started before the stream's first picture pass the received H.264 stream through without re-encoding, keeping the source resolution and quality. iPhones only send a keyframe when mirroring starts or the device rotates, with no periodic keyframes, so an AirPlay recording started mid-stream re-encodes the decoded picture with the Windows Media Foundation H.264 encoder at the stream's resolution; **Settings → Recording & OBS → 品質** picks 高 (default), 標準 or 精簡 for that re-encode. The AirPlay stream resolution follows the canvas announced under Settings → Resolution (for example 1920×1080 makes an iPhone send 498×1080, 2560×1440 gives 664×1440 and 3840×2160 about 996×2160), so raising it also sharpens the mirror and the recordings.
- **Playback**: MP4 plays in Windows Media Player, VLC, MPV or ffplay; MKV plays in VLC, MPV or ffplay (Windows' built-in players and Explorer's preview pane cannot play PCM in MKV and stay silent — a player limitation, the file itself has sound).
- **Starting and the timer**: after pressing, the toolbar's record button expands into a stop pill showing the elapsed time and a `REC mm:ss` pill appears at the bottom of the picture with the live file size and, on normal windows, the file name (it stays visible when the toolbar auto-hides, and moves to the bottom-left when the performance HUD occupies the bottom-right corner). When recording an Android session, MirrPane asks scrcpy to emit a fresh configuration and keyframe right away, so a resting phone starts promptly; an AirPlay recording started mid-stream encodes the current picture directly without waiting for another keyframe from the device. If nothing recordable arrives before you stop (for example an Android screen that never changes), no empty file is left behind and a toast says there was no content to record.
- **Converting to MP4**: the conversion runs in the receiver after recording stops; meanwhile the toolbar button and the bottom pill show 轉換中 / 轉換為 MP4…, and a new recording cannot be started until it finishes. MP4 capture already encodes audio to AAC as it arrives, so conversion is usually just a fast remux (the PCM fallback path re-encodes), far shorter than real time, and the saved-recording toast appears once it completes.
- **Audio**: Android 10 and older cannot capture system audio, so those recordings are video only; an AirPlay audio-only session is recorded with just an audio track (AAC in MP4).
- **Ending automatically**: when the stream ends (disconnect, Android device lost, AirPlay stopped) or the picture format changes mid-recording (for example an Android rotation or a resolution/encoder change), the recording is finished automatically and a toast gives the reason. The changed picture cannot continue in the same H.264 track, so the recording ends with “the picture format changed”, keeps what was recorded, and you can start a new recording if needed.
- **Finishing and safety**: a normal stop or automatic ending shows “已儲存錄影：<file>（<time> · <size>）” with an **Open folder** action that opens the folder holding the recording; an MP4 appears once the background conversion completes, and if the app is closed or the receiver restarted before that, it waits briefly and otherwise keeps the `.mkv` and says so. Recording runs in the receiver process, so minimising the window does not interrupt it, and closing the window normally — or restarting the receiver from Settings — asks the receiver to finish the file first. The Matroska capture's header is written as soon as recording starts and clusters reach the file as they close (about every 2 seconds, 2 MB, or each keyframe, and a timer flushes them even when the picture is still), so the part already written remains playable even if the app is killed or crashes (and is kept as `.mkv` if the MP4 conversion fails). On the next launch MirrPane recovers recordings that did not end cleanly from the recording journal (converting to MP4 or keeping the MKV, tolerating a truncated tail) and removes `.mp4.partial` files left by interrupted conversions.
- **Save location**: under Settings → Recording & OBS, **變更…** opens the system folder picker to choose where recordings go (the folder is created if needed) and **恢復預設** returns to `recordings\` in the program folder; the choice is remembered at once and applies to the next recording. The **開啟** button beside them opens the currently configured folder.
- **Instant replay buffer**: while mirroring, MirrPane can keep the last 15 / 30 / 60 seconds of picture and sound in the background (Settings → Recording & OBS → advanced recording options; on by default at 30 s, with a memory cap). Press `Ctrl+Shift+R`, use **More → 儲存即時重播** on the toolbar, the tray menu, or the button in Settings to save at once using the current recording format, quality, file-name template and folder; a toast with **開啟資料夾** appears when it finishes. Android passthrough asks the phone for keyframes automatically; AirPlay keeps a hardware H.264 encoder running for the replay buffer (more power; without a hardware encoder it can save only while the opening keyframe is still retained; disable buffering in the advanced options when not needed).

### 5.4 Settings

![Settings](images/settings.png)

Six sections in the sidebar (General, Graphics & decoding, Picture, Audio, Recording & OBS, and System; the tabs move above the content on narrow windows). Settings that apply instantly take effect immediately; settings that need a restart collect in the footer as “changes need a restart”, and **Apply and restart** restarts the receiver (the current mirroring drops briefly).

**General**

- Receiver name (needs restart).
- Require manual approval for the first connection (see section 3).
- Connection info: LAN address, current decoder, AirPlay version.
- Updates: automatic new-version checks (can be turned off), release summary with **下載並安裝** for the installed build (downloads `setup.exe`, verifies SHA-256, starts a silent install and relaunches the new build), get or skip a new version, check now, and **接收測試版** to include GitHub pre-releases (see section 9).
- Maintenance: open screenshots folder, program folder, clear trusted devices, reset pairing identity (every phone pairs again on its next connection).
- Android mirroring: Keep the phone awake while connected (on by default; prevents the screen timeout from sleeping the phone while mirroring; the change applies to the next Android connection); Sync clipboard (PC ↔ phone, on by default; syncs text between the PC and phone clipboards while mirroring; the change applies to the next Android connection).
- Language: interface language (Traditional Chinese by default, or English); switch under **Language → Interface language** and it applies immediately without restarting, saved in `config\ui_prefs.json`.

**Graphics & decoding** (need restart)

| Option | Meaning |
| :--- | :--- |
| Resolution | Virtual display canvas: 1280×720 / 1920×1080 / 2560×1440 / 3840×2160 |
| Advertised frame-rate cap | 60 fps or 30 fps |
| H.264 decoding | Automatic (D3D11VA hardware) or software |
| Input colour range | Auto / full / limited |
| YUV → RGBA conversion | Fast / bilinear / bicubic |
| mDNS broadcast interface | Interface index or IPv4; empty picks automatically (choose one when multiple adapters/VPNs pick the wrong network) |

> iPhones scale their picture into the advertised canvas (for example 2560×1440); when the canvas is larger than the phone's aspect ratio you get black bars. Raising the resolution does not make the picture sharper.

**Picture** (instant)

- Fill the window (Z), flip horizontally (H)
- Scaling: sharp (pixelated) or smooth (interpolated)
- Performance HUD (`I`), HUD corner, toolbar auto-hide (never / 2 s / 4 s)
- Brightness (−0.3 to +0.3), contrast (0.7 to 1.4), saturation (0.5 to 1.5)
- Reset picture preferences

**Audio**

- Output device (instant): under **Output device → Playback device**, pick the playback device for AirPlay and Android audio; **System default (device name)** follows the current default Windows playback device, or choose any listed playback device. A change applies and is saved immediately (the playback device is reopened and queued audio is dropped, so you may hear a very brief gap); the refresh button beside it lists the devices again. If the chosen device is temporarily absent (for example headphones unplugged), the system default is used until the device returns, then playback switches back automatically, and the saved choice stays in the list.
- Volume and mute (M)
- Anti-jitter buffer (needs restart): low latency / balanced / stable. Low latency reacts fastest, keeping about 50 ms queued on the device; it deepens itself automatically (up to 70 ms) if playback underruns or the device responds slowly, and relaxes back to 50 ms once playback stays clean. Stable absorbs Wi-Fi bursts with a larger buffer.

**Recording & OBS** (instant)

- Recording: format (MP4 by default, H.264 + AAC; MKV for lossless PCM audio, needs VLC or MPV), quality (高 / 標準 / 精簡; affects re-encoded recordings only), file name (template, see 5.3) and save location (defaults to `recordings\` in the program folder; **變更…** picks another folder, **恢復預設** restores the default, **開啟** opens the current folder; all apply to the next recording). **進階錄影選項** expands options for **連線即自動錄影** (with an optional maximum length of 15 / 30 / 60 / 120 minutes or unlimited, stopping and saving automatically), **只錄聲音（不錄畫面）** (audio-only even for video sessions), **一律使用錄影品質重新編碼** (re-encode even AirPlay-at-start and Android passthrough recordings so the quality setting applies; more CPU/GPU) and **即時重播緩衝** (15 / 30 / 60 s buffer, save or disable here).
- OBS output: the local native-quality FLV stream URL, **複製網址**, plugin status and connection status (see 5.5); the plugin can be installed, updated or removed here, and an outdated plugin is flagged after an app update; an expandable **OBS 設定說明** guide sits below.
- Virtual camera: status (not installed / installed / installed for the current user only / update available; **使用中** while MirrPane is supplying pictures), **安裝虛擬攝影機** / **更新虛擬攝影機** / **重新安裝虛擬攝影機** / **安裝到全系統** and **移除** (see 5.6).
- SRT output (experimental): an on/off switch, the URL (`srt://<LAN IP>:47822`, **複製網址** copies it) and connection status; **SRT 進階選項** sets an SRT passphrase (10–80 bytes, protected with DPAPI), maximum clients (unlimited / 4 / 8 / 16) and a bind IP (see 5.5).

**System** (instant)

- Minimize to tray on close: closing the main window does not quit the app; the receiver and any recording keep running in the background, and the tray icon shows the current source and recording state, with menu actions to start/stop recording, disconnect, reopen the window, open the video-only window or quit. Combined with Launch at sign-in, a startup launch goes straight to the tray.
- System notifications: when the window is in the background, native Windows notifications show approval requests, recording results, Android connection errors and new versions; clicking returns to the relevant screen.
- Global shortcuts (off by default): `Ctrl+Alt+R` record, `Ctrl+Alt+S` snapshot, `Ctrl+Alt+M` mute, `Ctrl+Alt+O` Android screen-off and `Ctrl+Alt+Shift+R` save instant replay work from other windows too.
- Launch at sign-in: starts MirrPane when you sign in to Windows; enabling it writes a startup entry named `MirrPane` under the current user's `HKCU\Software\Microsoft\Windows\CurrentVersion\Run` (the executable path plus `-autostart`) and disabling it removes it. A portable folder that moves gets its entry refreshed on the next launch; in the portable build the only other registry write is the camera registration when you press 安裝虛擬攝影機 (machine-wide `HKLM\Software\Classes` or, if you decline the prompt, the current user's `HKCU\Software\Classes`; see 5.6).
- Adjust window aspect on rotation (on by default): when the picture's orientation flips from portrait to landscape or back (the phone rotates, or you press `R`), the window's width and height are swapped and scaled down to fit the screen work area; maximized, fullscreen or minimized windows are left alone.
- OBS video-only window: **開啟純畫面視窗** / **關閉純畫面視窗** opens or closes the frameless video-only window (see 5.5).
- Projector mode: **開啟投影模式** opens a borderless fullscreen picture window on the first secondary display (or the primary display when only one exists), for a projector or TV; `Esc` closes it.
- Trusted devices: expand to list each trusted phone's name, short fingerprint and last connection time, and remove a single device without clearing the others.
- Diagnostics: **匯出診斷包** writes logs, environment and hardware state into a ZIP without pairing keys or SRT passphrases; **系統檢查** runs a read-only check of the FFmpeg runtime, hardware encoders, audio devices, adb, virtual camera / OBS plugin registration, ports and network interfaces, with a copyable report. The same check is available as `MirrPane.exe --airplayd -self-check` (add `-json` for JSON). The failure screen has the diagnostics bundle button and backup-and-rebuild for damaged config files.
- Window memory: the main window remembers its last position, size and fullscreen state (`config\window-state.json`) and restores them on the next launch.

### 5.5 OBS output (native quality)

Capturing MirrPane with OBS's Window Capture or Display Capture gives OBS a scaled, re-encoded picture (possibly with the toolbar in it), which looks worse than the original stream. MirrPane ships a native **OBS plugin** that reads the decoded pictures and sound straight from shared memory (lowest latency), and while mirroring also serves a **local HTTP-FLV live stream** that OBS reads through a Media Source and receives the same original H.264 bitstream and AAC audio as the mirror itself.

- **OBS plugin (lowest latency, recommended)**: MirrPane ships a native OBS plugin, `obs-plugin\MirrPaneOBS.dll`. In **Settings → Recording & OBS → OBS output** press **安裝 OBS 外掛** (close OBS first), restart OBS, then add the source **鏡屏 MirrPane（低延遲）** via Sources → + (leave **輸出音訊** ticked in its properties; it is on by default). The plugin reads MirrPane's decoded pictures and 48 kHz stereo PCM audio straight from shared memory — no encoding, FLV stream or FFmpeg probing — so the wait for the first picture and the latency are the lowest available. With D3D11VA decoding and OBS on the same display adapter as the decoder, pictures reach OBS as DXGI shared textures with zero copies, whether or not the MirrPane window shows the picture too (the same decoded picture is then also downloaded as NV12 straight to the window); only on another adapter or with software decoding does it fall back to a CPU copy path automatically. The virtual camera reads its own dedicated `Local\MirrPaneVCam` shared-memory section (see 5.6), so the plugin keeps its GPU zero-copy path while the camera is connected too; only an older virtual camera filter that still reads the OBS section makes both share the CPU copy path. The plugin makes MirrPane produce pictures for OBS only while OBS is showing the source (the virtual camera has its own section), so a hidden source costs nothing; the status in Settings reads **OBS 外掛已連線**. Portable OBS installs do not load the per-user plugins folder: copy the DLL into `<OBS folder>\obs-plugins\64bit\` there. The Media Source (FLV) and video-only window options below still work.
- **URL**: Settings → Recording & OBS → OBS output shows the current URL (default `http://127.0.0.1:47821/live.flv`; **複製網址** copies it) and the connection status (waiting for OBS / OBS connected). Pass `--live-port` to the receiver to change the listening port; if the default port is taken, a free one is picked automatically, and Settings always shows the actual address.
- **OBS setup**: start mirroring first (AirPlay or Android; OBS can also be open before mirroring starts), then in OBS choose Sources → + → Media Source, untick **Local file**, paste the URL into **Input**, set **Network Buffering** to 0, and put `fpsprobesize=0` in **FFmpeg Options**; leave the other options at their defaults. OBS decodes it as a normal live stream and does not re-encode the picture again.
- **Video-only window (for OBS Window Capture)**: to use Window Capture instead of a Media Source, or to treat the picture as an ordinary window source, open the **video-only window** while mirroring: press **開啟純畫面視窗** under Settings → System, use **純畫面視窗（OBS）** in the toolbar's **More (⋯)** menu on narrow windows, or pick **純畫面視窗** from the tray menu when minimize-to-tray is on. It is a separate frameless window that shows only the mirrored picture, with the fixed title “鏡屏 MirrPane 純畫面”; it can be resized freely, dragged anywhere to move, and closes with `Esc`. Pick it in OBS under Window Capture and neither the toolbar, the HUD nor the UI gets captured. It shows the same picture as the main window (rotation, flip and scaling preferences apply too), but the picture still goes through window scaling; use the Media Source for original quality.
- **OBS Virtual Camera**: OBS's own **Start Virtual Camera** still works: feed the MirrPane live output into an OBS Media Source (with the settings above: Network Buffering 0, `fpsprobesize=0`), then press **Start Virtual Camera**. If you only need other apps (video calls, browsers, streaming software) to use the MirrPane picture as a camera, OBS is not required: MirrPane includes a DirectShow virtual camera, see 5.6.
- **Latency**: the stream itself adds almost nothing (measured: about 3 ms from receiving a picture to writing the FLV tag); what you see comes from the player. Two things add a fixed delay when OBS reads an `http://` stream through FFmpeg: (1) with **Network Buffering** above 0, the frames FFmpeg reads while analysing the stream are queued and replayed once playback starts, so the analysis time becomes a permanent delay (about 0.7 s at 60 fps, about 1.2 s for 4K landscape at ~34 fps); at 0 (disabled) those frames are discarded and OBS starts at the first keyframe after analysis, with no accumulated delay. (2) FFmpeg reads about 40 frames by default to determine H.264's frame rate; `fpsprobesize=0` in **FFmpeg Options** skips that, so analysis takes only a few frames (about 0.05–0.13 s). For AirPlay, when OBS is already connected before mirroring starts, MirrPane repeats the opening keyframe 48 times (1 ms apart, about 47 ms in all): the frames OBS discards while analysing are among those copies and the picture right after analysis is still a keyframe, so the first picture appears in about 0.05 s without waiting for the encoder (about half a second) to open. When OBS connects after mirroring has started, the encoder — already pre-opened in the background — sends a fresh keyframe so the next picture starts playback. With both options set, OBS shows its first picture about 0.05–0.2 s after connecting (almost only FFmpeg's analysis time plus at most one picture of waiting) and after that only MirrPane's own processing time remains. Once playback has started the keyframe interval adds no latency (each picture is shown as soon as it arrives); it only bounds how long playback waits for a startable picture after analysis or a decoder stall: for the first 48 pictures after a player receives its first keyframe MirrPane makes **every picture a keyframe** on re-encoded AirPlay streams (48 covers FFmpeg's default 40-frame probe; then one every 0.25 s, or every 0.5 s on the software encoder; at least 0.5 s and at most 3 s), and on Android passthrough streams it keeps asking the phone to restart its encoder and send a fresh keyframe (as fast as it answers for the first 48 pictures, then every 0.3 s up to 2 s; the phone sends one only every 10 s on its own). Even though OBS discards the first keyframe it reads while probing, the very next picture after analysis starts playback. Without `fpsprobesize=0` OBS still reads about 40 frames (0.7 s at 60 fps, 1.2 s at 34 fps) before starting; keyframes keep arriving during that time and the picture right after analysis is a keyframe, so there is no extra period to wait. VLC 3.0 measured about 1.2 s of latency from its own format analysis and buffering; lowering its network cache helps little.
- **Quality**: Android video is the **original H.264 passed through** without re-encoding, keeping the source resolution and quality. AirPlay is re-encoded with the Windows Media Foundation H.264 encoder at the high quality target (the same as recording quality 高), at the stream's resolution, whenever a consumer (OBS, an SRT player, …) is watching: a consumer already connected before mirroring starts receives the original passthrough stream (the opening keyframe repeated 48 times) while the encoder is only pre-opened in the background for a player that joins later (or reconnects); a consumer that connects after the stream started gets the encoder from the start (the iPhone sends no further keyframe after the first, which is why the encoder can supply one on demand). The hardware encoder sends a keyframe every 0.25 s (the software encoder every 0.5 s), and the first 48 pictures after a consumer's first keyframe are all keyframes, keeping the wait for the first picture as short as possible and recovery after a decoder stall fast. The AirPlay stream resolution follows Settings → Resolution (see the quality note in 5.3).
- **Audio**: 48 kHz stereo PCM is encoded to AAC-LC at 192 kbps with the AAC encoder built into the FFmpeg runtime and muxed into the FLV alongside the video; AirPlay audio-only sessions work too. The stream always carries an audio track: while the source has no sound yet (AirPlay audio has not started, or a silent source) the track is filled with silence on the picture clock, so OBS never stalls in analysis waiting for an audio stream.
- **Only runs when needed**: with no OBS (or player) connected, the live output itself does no encoding or sending; the default-on Instant replay buffer (30 s, see “Instant replay buffer” above) does keep encoding AirPlay pictures with the hardware H.264 encoder while mirroring (Android passthrough is unaffected; without a hardware encoder only the opening keyframe is kept), so for zero encoding turn instant replay off under Settings → Recording & OBS → advanced recording options. Once an AirPlay stream is past its opening picture, MirrPane opens the encoder ahead of time (without encoding), so a player that connects starts on the first keyframe at once instead of waiting about half a second for the encoder to open. If OBS is already connected when AirPlay starts, the picture is sent as original passthrough (the opening keyframe repeated 48 times) while the encoder opens in the background, and a player that joins later is served by it; Android is asked to send fresh keyframes immediately, so a resting phone appears at once. When OBS stops or switches scenes the encoder is kept for 15 seconds before closing, so a quick reconnect does not reopen it; the stream returns to idle.
- **Multiple clients**: several connections can watch at once (for example OBS and VLC or ffplay); a slow client does not hold up the others, and one that falls too far behind is dropped and restarts from a keyframe.
- **Loopback only**: it listens on `127.0.0.1` and rejects non-local requests, so other devices on the LAN cannot connect and no password is needed. OBS must run on the same computer as MirrPane.
- **SRT output (experimental)**: besides the local HTTP-FLV stream, Settings → Recording & OBS → SRT output starts an SRT listener (default UDP 47822, on all network interfaces). MirrPane remuxes the live output (the same H.264 + AAC stream as the OBS output, filled with silence when the source is silent; AirPlay audio-only works too) into MPEG-TS and serves it at `srt://<LAN IP>:47822` for players such as VLC (3.0 or later accepts `srt://` input) or ffmpeg / mpv built with libsrt. OBS itself has no native SRT input source, so use the local HTTP-FLV above with OBS. By default the output is **not encrypted**: anyone who can reach the port can watch. Use **SRT 進階選項** to set a 10–80 byte passphrase (stored protected with DPAPI, never shown in logs or state; callers must use the same passphrase), limit simultaneous clients and bind a specific interface IP; turn it off when not needed. Options and the on state are saved and restored on the next launch. Settings shows the URL and the number of connected clients; if the default port 47822 is taken, a free port is picked automatically and Settings always shows the actual address. A player that connects goes through the same keyframe handling as a new OBS connection (opening keyframe copies, burst, Android keyframe requests) and shares the same live output; SRT itself adds 120 ms of TSBPD latency, the rest of the start-up wait is the same as with OBS.
- **Recording at the same time**: OBS output and screen recording do not interfere; you can stream to OBS and record at once.

### 5.6 Virtual camera (other streaming apps)

When a streaming or video app (for example 抖音直播伴侶) only accepts a camera source and not FLV / SRT, use the DirectShow virtual camera built into MirrPane: no OBS and no other driver needed. Pictures come straight from MirrPane's decoded shared memory, at the same latency as the OBS plugin, with no extra encoding or window capture.

- **Install**: Settings → Recording & OBS → Virtual camera → **安裝虛擬攝影機**. MirrPane first asks for administrator rights (UAC), copies the filter DLL to the machine-readable `%ProgramData%\MirrPane\virtual-camera\MirrPaneVirtualCamera.dll`, and writes the registration machine-wide under `HKLM\Software\Classes`, so apps running as administrator (for example 抖音直播伴侶) can see it, just like OBS Virtual Camera; accepting also removes any earlier per-user `HKCU\Software\Classes` registration. If you decline the prompt on a first install, it falls back to the current user's `HKCU\Software\Classes` (enough for apps running as you, such as Discord or browsers), the status reads **已安裝（僅目前使用者）**, and **安裝到全系統** tries again later (an HKCU registration left by 0.10.12 shows the same status; press **安裝到全系統** to move it machine-wide). No reboot is needed; **移除** undoes it at any time and also deletes the ProgramData copy (updating, reinstalling or removing a machine-wide registration also needs administrator rights, and declining leaves it unchanged). After updating MirrPane or moving a portable folder, if the ProgramData copy is outdated or the registration points at an old location the status reads **有新版可更新**; press **更新虛擬攝影機** to copy again and rewrite the registration. When installed, **重新安裝虛擬攝影機** rewrites every registration value.
- **Use**: pick **鏡屏 MirrPane** in the app's camera / video source list. It offers 1920×1080, 1280×720 and 640×480 at 30 or 60 fps (formats NV12, YUY2, RGB24). The camera is available as soon as it is installed — you do not need to connect AirPlay first. While mirroring it updates live; before mirroring starts or while the receiver is offline it shows a black picture. After installing or updating, MirrPane asks running windows to re-enumerate capture devices, but some apps (for example 抖音直播伴侶) still need a restart before the new camera appears. The picture is scaled to fit the camera frame with its aspect ratio kept and any extra area filled black (no stretching).
- **Picture only, no sound**: the virtual camera is a video source; select the system / desktop audio in the streaming app for sound. When you want picture and sound together in OBS, use the native OBS plugin (see 5.5).
- **Together with the OBS plugin**: the virtual camera reads its own dedicated `Local\MirrPaneVCam` shared-memory section (the receiver pre-scales to the camera's requested size, pads with black and publishes NV12; the filter converts it to the negotiated YUY2/RGB24), while the OBS plugin keeps its `Local\MirrPaneOBS` section and GPU zero-copy path; both run side by side. Only an older filter that still reads the OBS section makes both share the CPU copy path.
- **Limits**: only **64-bit** DirectShow applications can open the camera. 32-bit DirectShow apps may still list “鏡屏 MirrPane” but cannot open it (the component is a 64-bit DLL); Media Foundation apps do not see the camera at all.

---

## 6. Keyboard shortcuts

| Key | Action |
| :--- | :--- |
| `F1` / `?` | Shortcut reference |
| `F10` | Reveal and focus live toolbar |
| `F2` | Open the text-to-Android input box while Android is mirroring |
| `F11` | Fullscreen |
| `Esc` | Close settings/logs/video-only window, leave fullscreen; in Android mode: Back |
| `Ctrl+T` | Always on top |
| `Ctrl+,` or `Ctrl+K` | Settings |
| `Ctrl+L` | Logs |
| `Ctrl+S` | Snapshot (while mirroring; also copied to the clipboard) |
| `Ctrl+R` | Start/stop recording (while mirroring) |
| `Ctrl+D` | Disconnect (while mirroring) |
| `Ctrl+O` | Screen-off / screen-on toggle (while Android mirroring) |
| `Ctrl+Shift+R` | Save the last few seconds as instant replay (while mirroring) |
| `Ctrl+Shift+V` | Paste the PC clipboard text into the focused Android field |
| `Ctrl+Alt+R` / `Ctrl+Alt+S` / `Ctrl+Alt+M` / `Ctrl+Alt+O` / `Ctrl+Alt+Shift+R` | Optional global shortcuts (enabled in the System tab): record / snapshot / mute / Android screen-off / save instant replay from other windows |
| `B` | Hide/show the toolbar (while mirroring; the top edge or `F10` also brings it back) |
| `R` | Rotate 90° |
| `H` | Flip horizontally |
| `Z` | Fill the window |
| `M` | Mute |
| `I` | Performance HUD |
| `Tab` | Move keyboard focus across controls (forwarded to Android when toolbar is unfocused) |
| Double-click | Toggle fullscreen (not in Android mode) |

Single-letter shortcuts do not fire while a text field has focus.

---

## 7. File locations

| Content | Installer | Portable |
| :--- | :--- | :--- |
| Program | `%LOCALAPPDATA%\Programs\MirrPane` | The extracted folder |
| Settings | `config\config.json` in the program folder | `config\config.json` |
| UI preferences | `config\ui_prefs.json` | same |
| Window placement, size and fullscreen state | `config\window-state.json` | same |
| Trusted devices | `config\trusted_senders.json` | same |
| Logs | `logs\airplayd.log` | same |
| Screenshots | `screenshots\` | same |
| Recordings | `recordings\` (configurable in Settings) | same |
| FFmpeg | `ffmpeg\` in the program folder (lite downloads on first launch) | same |
| MyGo shader cache | `%LOCALAPPDATA%\MyGo\ShaderCache` | same |
| OBS plugin (written when you press 安裝 OBS 外掛) | `%ProgramData%\obs-studio\plugins\MirrPaneOBS\bin\64bit\MirrPaneOBS.dll` | same |
| Virtual camera (written when you press 安裝虛擬攝影機) | `%ProgramData%\MirrPane\virtual-camera\MirrPaneVirtualCamera.dll`, and `HKLM\Software\Classes\CLSID\{7C4E2B1A-5D3F-4A96-9E2C-1B8F6D3A4E57}` and `HKLM\Software\Classes\CLSID\{860BB310-5D01-11d0-BD3B-00A0C911CE86}\Instance\{7C4E2B1A-5D3F-4A96-9E2C-1B8F6D3A4E57}` (needs administrator rights; if you decline on a first install, the same paths under `HKCU\Software\Classes`) | same |

---

## 8. Troubleshooting

### The phone cannot find MirrPane under Screen Mirroring

- Make sure both devices are on the same Wi-Fi/subnet (mobile data on the phone, or an AP-isolated router, hides the receiver).
- Check Windows Firewall allows `MirrPane.exe` (private networks) and mDNS on UDP 5353.
- A VPN in TUN mode or a virtual adapter can route mDNS to the wrong interface; disable it temporarily.
- Press **Re-broadcast** on the waiting screen, or restart MirrPane.
- See Firewall and VPN below for ports, network profiles and VPN details.

### Firewall and VPN

#### Ports MirrPane uses

| Purpose | Protocol & port | Direction | Firewall requirement |
| :--- | :--- | :--- | :--- |
| AirPlay control (RTSP) | TCP 7000 (default; a free port is picked automatically when taken) | iPhone/iPad → PC | Allow inbound to `MirrPane.exe` (private networks) |
| Mirroring video stream | TCP random port (assigned by the OS at each start) | iPhone/iPad → PC | Same (the same `MirrPane.exe`) |
| AirPlay audio (RTP) | UDP random port (assigned by the OS at each start) | iPhone/iPad → PC | Same |
| mDNS / Bonjour advertisement | UDP 5353 (multicast) | Both ways on the LAN | Allow `MirrPane.exe` and UDP 5353 (private networks); `adb mdns services` for Android wireless debugging discovers phones the same way |
| OBS live output | TCP 47821 (default; a free port is picked automatically when taken), bound to `127.0.0.1` only | Local OBS → local | No inbound rule needed (loopback only) |
| SRT output (experimental, when enabled) | UDP 47822 (default; a free port is picked automatically when taken; can bind one interface IP, all interfaces by default) | Player → PC | Allow UDP 47822 inbound (private networks) when enabled; unencrypted by default, set an SRT passphrase |
| UI ↔ receiver control | No network (child stdin/stdout pipes, JSON-RPC) | MirrPane UI → receiver | No port opened; no firewall rule needed |
| Command-line control (`--status` etc.) | TCP random port, bound to `127.0.0.1` only (loopback HTTP in the UI process) | Local command line → local UI | No inbound rule needed (loopback only; needs the random token in `config\control.json`) |
| Android (USB / wireless) | Local `adb` (its server listens on `127.0.0.1` only, default port 5037) creates a `127.0.0.1` TCP forward with `adb forward` | Local → phone | No inbound rule needed; USB needs no network, and wireless debugging connects outbound from the PC to the phone's pairing/connect ports |

AirPlay's video and audio ports are assigned by the OS at each start, so the simplest reliable approach is to **allow `MirrPane.exe` on private networks** rather than opening a single port. The OBS output and the command-line control listener bind `127.0.0.1` only, so they never appear on the LAN; the UI/receiver control channel runs over stdio pipes and the receiver opens no control port.

#### Windows Defender Firewall

- If the “Windows Security Alert” appears on first launch, tick **Private networks** and click **Allow access**; there is no need to tick Public networks.
- If you dismissed it or want to fix it later: open **Windows Security → Firewall & network protection → Allow an app through firewall**, find MirrPane (or `MirrPane.exe`) and tick Private. You can also add it with **Add another app**. A portable build that moved to a new folder needs the new `MirrPane.exe` path allowed again.
- For a manual rule, allow inbound TCP and UDP for `MirrPane.exe` on private networks, and make sure no other firewall product blocks UDP 5353.

#### Network profile: Public vs Private

- Windows classifies Wi-Fi / Ethernet networks as **Private** or **Public**; Public applies stricter firewall rules by default, so the connection may fail even after you allowed the app.
- On a home router, set the current network to Private: Settings → Network & internet → Wi-Fi / Ethernet → properties of the current connection → Network profile type → Private.

#### VPN

- With a VPN on (especially TUN mode or a full-tunnel route), mDNS multicast and phone-to-PC connections can be routed into the VPN tunnel and stop working. MirrPane prefers Ethernet/Wi-Fi LAN interfaces with an IPv4 gateway and skips TUN adapters and reserved ranges, but OS-level routing can still get in the way.
- When using a VPN, exclude the LAN subnet (for example `192.168.x.0/24`) from it (split tunnelling), or disable the VPN temporarily to test. Some VPNs block LAN multicast; allow LAN access in the VPN client.
- The OBS output uses `127.0.0.1` only and the control channel is local pipes, so neither is affected by a VPN.

#### Wi-Fi AP isolation and guest networks

- With router **AP isolation / client isolation** enabled, devices on the same Wi-Fi cannot talk to each other, so AirPlay and wireless Android debugging fail.
- Guest networks usually enable isolation and restrict multicast by default; put the phone and PC on the same main network (or turn isolation off).
- Mobile data on the phone, Ethernet on the PC and a router that does not forward multicast also hide the receiver.

#### Connectivity tests

1. Run `ipconfig` on the PC to confirm its IPv4 address (the waiting screen's left rail also shows IP:port).
2. Connect the phone to the same Wi-Fi and check its IP address (iPhone: Settings → Wi-Fi → current network → Details); both should be in the same subnet (for example both `192.168.1.x` with the same subnet mask).
3. Run `ping <phone IP>` on the PC. Phones may not answer ping because of power saving or settings; you can instead test the PC's IP from a ping-capable app on the phone.
4. On the PC, confirm MirrPane is listening: `netstat -ano | findstr :7000` should show TCP 7000 (or the port shown on the waiting screen); `netstat -ano | findstr :47821` should show `127.0.0.1:47821`.
5. If the two devices cannot ping each other on the same Wi-Fi, the cause is usually router isolation or the VPN; if ping works but the phone's list still hides MirrPane, it is usually firewall UDP 5353 / multicast or the VPN.

### The picture keeps dropping

- The interrupted card shows the reason; press **Restart receiver** and select the receiver again on the phone.
- Large mirroring traffic benefits from 5 GHz; check Wi-Fi signal quality.

### No sound

1. Toolbar volume is above 0 and not muted (`M`).
2. **Settings → Audio → Output device** points at the right playback device (or System default), and MirrPane is not muted in the Windows volume mixer.
3. Bluetooth headphones are connected to **this PC** and being worn (unworn AirPods play where you cannot hear them).
4. In **Settings → Audio**, set the anti-jitter buffer to **stable**, or raise the volume.
5. Android: make sure the phone is Android 11+ and its media volume is not 0.
6. Otherwise open the logs (`Ctrl+L`) and report the recent lines on [Issues](https://github.com/Miku0139oao/MirrPane/issues). The log records whether audio packets arrived, whether they were dropped, and from which address.

### “Port 7000 is already in use”

AirPlay prefers port 7000. When it is taken MirrPane picks another port, but the phone may still see the old broadcast. Close other AirPlay receivers, press **Re-broadcast**, or restart MirrPane.

### The Android dialog cannot find adb

- Press **一鍵下載並安裝 adb** in the Android devices dialog: MirrPane downloads Platform Tools, verifies the checksum from Google's repository manifest and extracts them into the program folder's `platform-tools` (next to `MirrPane.exe`).
- Or install Platform Tools manually: `winget install --id Google.PlatformTools -e`, then restart MirrPane.
- Or set `MIRRPANE_ADB` to the full path of `adb.exe`.
- adb's local forwarding (`127.0.0.1` only) needs no inbound firewall rule; if adb itself misbehaves, run `adb start-server` in a terminal to see its error.

### Android shows “unauthorized” or “offline”

- Unauthorized: unlock the phone and accept the USB-debugging prompt.
- Offline: try a **data-capable** USB cable (some only charge), another USB port, or `adb kill-server` and refresh the list.
- Wireless debugging: both devices on the same subnet, and the pairing code not expired (regenerate it on the phone if needed).

### The streaming app does not list the “鏡屏 MirrPane” camera

- Check Settings → Recording & OBS → Virtual camera shows **已安裝**; if it shows not installed or **有新版可更新**, press **安裝虛擬攝影機** / **更新虛擬攝影機**. If it shows **已安裝（僅目前使用者）**, only the current user's HKCU registration exists (you declined the UAC prompt earlier, or it was left by an earlier 0.10.12 install): apps running as administrator (such as 抖音直播伴侶) do not see a per-user HKCU camera — press **安裝到全系統** and allow administrator rights.
- **Restart** the streaming app after installing or updating so it lists the cameras again.
- Only **64-bit** apps can open it; 32-bit apps may still list the camera but cannot open it.
- If the camera shows a black picture, start mirroring in MirrPane (AirPlay or Android) first; the camera updates once pictures arrive. Connecting AirPlay first is not needed for the camera to appear in the list.
- Sound is not part of the virtual camera; choose system / desktop audio in the streaming app.

### Wrong aspect ratio or black bars

This is the AirPlay canvas: the phone fits its picture into the advertised resolution. Pick a resolution closer to the phone's aspect ratio to reduce bars, or enable **Fill the window** to crop the edges.

### A second MirrPane will not open

One receiver per logon session; launching again brings the existing window to the front.

### The lite build takes a long time on first launch

It downloads the FFmpeg runtime (about 2 MB) and verifies its SHA-256; a network connection is required once. Interrupted downloads resume on the next launch.

---

## 9. Updating and uninstalling

### Automatic update checks

MirrPane checks for new releases shortly after launch and every 12 hours after that (turn it off under Settings → General → Updates). When a newer version exists, that section shows "a newer version vX.Y.Z is available":

- **Download and install** (installed build): MirrPane downloads the matching `setup.exe`, verifies it against the GitHub SHA-256 digest and starts a silent install, closing the running app itself; no browser download is needed.
- **Get it**: opens the release page. With the installer, download the new `MirrPane-<version>-setup.exe` and install it over the current version (the installer closes MirrPane running from the install folder automatically, and apps using the virtual camera do not need to be closed) — settings and trusted devices are kept. Portable users close MirrPane and any app using the virtual camera, then extract the new zip over the old folder.
- **接收測試版**: enable under Settings → General → Updates to include GitHub pre-releases in update checks; when off (the default) only stable releases are checked.
- **Skip this version**: hides the announcement for that version only; later releases still show.
- **Check now**: one manual query.
- Background checks that find a new version while the window is in the background also show a native Windows notification (with System notifications enabled).

The check reads only GitHub's public release metadata and uploads nothing local; without a network it fails silently and retries next round. Every download ships a `.sha256` sidecar. On Windows, compute the SHA-256 in PowerShell and compare it with the first column of the `.sha256` file:

```powershell
(Get-FileHash .\MirrPane-<version>-win64.zip -Algorithm SHA256).Hash.ToLower()
Get-Content .\MirrPane-<version>-win64.zip.sha256
```

In Git Bash or another POSIX shell you can also run `sha256sum -c MirrPane-<version>-win64.zip.sha256` from the folder containing the download.

### Updating manually

- **Update**: run the newer installer over the old one (settings in `config\` are kept). The installer closes MirrPane running from the install folder automatically (including when it is set to minimize to the notification area on close; portable or demo copies in other folders are not touched). Apps that are using the virtual camera (Discord, browsers, OBS and so on) do not need to be closed: the installer moves the loaded `virtual-camera\MirrPaneVirtualCamera.dll` aside and puts the new one in place, and those apps use the new DLL after they restart. For the portable build, extract to a new folder or overwrite the program files (keep `config\`, `logs\`, `screenshots\`, `recordings\`). Close MirrPane and any app using the virtual camera (a streaming program, for example) before overwriting, or `virtual-camera\MirrPaneVirtualCamera.dll` stays locked.

### Uninstalling

- **Uninstall (installer)**: Settings → Apps → Installed apps → MirrPane → Uninstall. The uninstaller first closes MirrPane running from the install folder (only `MirrPane.exe` in that folder; portable or demo copies elsewhere are not touched). If the folder holds settings, logs or screenshots, it asks whether to keep them: **kept by default** (so a later reinstall keeps them); choosing to delete removes `config\`, `logs\` and `screenshots\`. **Recordings are always kept** (`recordings\` or a custom recording folder), and unknown files are left in place. Silent uninstalls (`/VERYSILENT`, `/SILENT` or `/SUPPRESSMSGBOXES`) do not ask and keep them by default; add `/DELETEUSERDATA` to delete settings without prompting (see 2.1).
- If an app (Discord, a browser, streaming software and so on) still has the virtual camera DLL loaded during uninstall, the uninstall does not fail: the loaded `virtual-camera\MirrPaneVirtualCamera.dll` is renamed to `MirrPaneVirtualCamera.dll.old-uninstall-<version>` in the same folder, and can be deleted once the apps using it have closed or restarted.
- **Portable**: delete the folder; back up `config\` first if you want to keep settings.
- **OBS plugin**: press **移除** under Settings → Recording & OBS → OBS output; otherwise the DLL lives in `%ProgramData%\obs-studio\plugins\MirrPaneOBS\`, and neither uninstalling nor deleting the app folder removes it automatically — delete the whole `MirrPaneOBS` folder when you no longer need it.
- **Virtual camera**: press **移除** under Settings → Recording & OBS → Virtual camera first (removing a machine-wide registration needs administrator rights). The installer's uninstall removes the current user's `HKCU` entries; if a machine-wide `HKLM` registration exists, the uninstaller tries to remove it too by running `MirrPane.exe --mirrpane-vircam-remove` through a UAC prompt (if you decline or the executable is already gone, the registration remains; reinstall and press 移除, or remove it manually). For the portable build press **移除** before deleting the folder — once the folder is gone, the app cannot remove the `HKLM` registration.

---

## 10. Privacy and security

- The receiver verifies the phone's pairing public key. Paired devices are trusted on first use and recorded in `config\trusted_senders.json`; enable manual approval, list trusted devices with names and last connection times, or remove one device in Settings.
- Windows protects the pairing key seed and any SRT passphrase with DPAPI; file permissions restrict the configuration and trust list. SRT output can additionally be encrypted with its own passphrase.
- The control channel between the UI and the receiver runs over the child's stdin/stdout pipes (newline-delimited JSON-RPC) and the receiver opens no control port; only the parent MirrPane UI process holding the pipes can control the receiver. The UI process itself also runs a loopback-only command-line control listener (a random port on `127.0.0.1` for `--status`, `--toggle-record` and the rest; it needs the per-launch random token in `config\control.json`, a file only the current user can read, and accepts local requests only).
- Android clipboard sync respects Windows clipboard exclusion formats (content marked sensitive by password managers is not synced to the phone) and bounds text size in both directions; it can be turned off in Settings or the Android dialog.
- An Android session talks only to the selected device through the local `adb`; input events go nowhere else, and device serials and wireless addresses (including IPv6) are validated.
- Enabling Launch at sign-in writes a single startup entry named `MirrPane` under the current user's `HKCU\Software\Microsoft\Windows\CurrentVersion\Run` and removes it when disabled; pressing 安裝虛擬攝影機 writes only the virtual camera entries (machine-wide under `HKLM\Software\Classes`, which needs administrator rights; the current user's `HKCU\Software\Classes` if you decline a first install), and 移除 deletes them; no other setting writes the registry.

---

## 11. Licence and acknowledgements

MirrPane is licensed under **GPL-3.0**. The embedded scrcpy server (Apache-2.0) and other third-party notices are in `THIRD_PARTY_LICENSES.txt` in each release. Thanks to [UxPlay](https://github.com/FDH2/UxPlay), [FFmpeg](https://ffmpeg.org/), [BtbN/FFmpeg-Builds](https://github.com/BtbN/FFmpeg-Builds), [scrcpy](https://github.com/Genymobile/scrcpy) and [MyGo](https://github.com/egoist/mygo).
