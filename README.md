<div align="center">

<img src="assets/logo.png" width="88" height="88" alt="鏡屏 MirrPane">

# 鏡屏 MirrPane

**把 Windows 電腦變成 iPhone / iPad 的無線外接螢幕，也能鏡像並用滑鼠鍵盤操作 Android 手機。**

![Platform: Windows x64](https://img.shields.io/badge/Platform-Windows%20x64-0078D4?style=flat-square)
[![Release v0.10.13](https://img.shields.io/badge/Release-v0.10.13-2DA44E?style=flat-square)][release]
[![License: GPL-3.0](https://img.shields.io/badge/License-GPL--3.0-blue?style=flat-square)](https://github.com/Miku0139oao/MirrPane/blob/main/LICENSE)
[![Listed on Awesome MyGo](https://awesomemygo.dev/badge.svg)](https://awesomemygo.dev/apps/mirrpane)

**繁體中文** | [English](README.en.md)

**[下載安裝檔 v0.10.13（建議）][setup]** · [便攜完整版][win64] · [便攜精簡版][lite] · [完整使用教學](docs/guide.md) · [路線圖與已知問題](docs/roadmap.md) · [效能基準與比較](docs/benchmarks.md) · [版本說明][release]

<sub>免管理員權限 · 便攜版預設不寫登錄檔 · 硬體加速低延遲 · 開源免費</sub>

</div>

<p align="center">
  <img src="docs/images/waiting.png" width="90%" alt="鏡屏 MirrPane 待機畫面：左側可切換 AirPlay 與 Android 裝置並顯示區網位址，中央提供三步連線指引">
</p>

---

## 鏡屏能做什麼

不想在手機上裝 App、不想看廣告，也不想忍受延遲？打開鏡屏，Windows 電腦立刻準備好接收畫面與聲音。

| 功能 | 對你的好處 |
| :--- | :--- |
| **iPhone / iPad 無線鏡像** | 同一個 Wi-Fi 下打開控制中心「螢幕鏡像輸出」就能連；AAC-ELD 音訊經 Windows 原生 `winmm waveOut` 低延遲播放，可在「設定 → 音訊」選擇輸出裝置，支援音量、靜音與三檔抗抖動（低延遲／平衡／穩定）。 |
| **Android 鏡像與操控** | 支援 USB 偵錯與 Android 11+ 無線偵錯，直接用滑鼠點按、拖曳、滾輪與鍵盤操作；Android 11+ 音訊同步播放。**熄屏操控**（`Ctrl+O`）可關閉手機面板繼續鏡像與操作，連線期間預設保持手機清醒。內嵌 scrcpy server 5.0.1；系統沒有 `adb` 時，可在「Android 裝置」對話框一鍵下載（下載 Google Platform Tools 並依 Google 儲存庫資訊清單驗證校驗碼）。鏡像期間可雙向同步文字剪貼簿，也可把檔案拖到視窗直接傳到手機的 `Download` 資料夾。 |
| **螢幕錄影（MP4 / MKV）** | 工具列或 `Ctrl+R` 一鍵錄影；錄影中按鈕展開為停止計時膠囊，畫面下方顯示 `REC mm:ss`、即時大小與檔名（工具列隱藏時仍可見）。預設存成 **MP4**（H.264 + AAC-LC 256 kbps），也可改存 **MKV**（無損 PCM，需用 VLC／MPV 播放），並可選品質（高／標準／精簡）、自訂檔名範本（如 `{date:yyyy-MM-dd}-{source}`）與儲存資料夾。 |
| **OBS 原生畫質輸出** | 隨附原生 OBS 外掛 `obs-plugin\MirrPaneOBS.dll`：在「設定 → 錄影與 OBS」一鍵安裝後，於 OBS 新增「鏡屏 MirrPane（低延遲）」來源，畫面與聲音直接從共享記憶體讀取（D3D11VA 且與 OBS 同一張顯卡時 GPU 零複製，鏡屏視窗同時顯示也不影響），不經編碼、網路或 FFmpeg 分析，延遲最低。另外鏡像期間在 `127.0.0.1` 提供 HTTP-FLV 串流（預設 `http://127.0.0.1:47821/live.flv`），OBS 用「媒體來源」即可拿到原始 H.264 + AAC-LC（192 kbps），不必靠視窗擷取二次縮放壓縮；另有無框的「純畫面視窗」供 OBS 視窗擷取（也可搭配 OBS 虛擬攝影機）。只限本機連線。沒有人觀看（OBS、SRT 播放器都未連線）時，即時輸出本身不編碼、不送資料；不過預設開啟的「即時重播」緩衝會在 AirPlay 鏡像期間持續以硬體 H.264 編碼器重新編碼（Android 直通不受影響；沒有硬體編碼器或關閉即時重播時完全不編碼，見[使用教學 5.5](docs/guide.md#55-obs-輸出原生畫質)）。另可在「設定 → 錄影與 OBS」開啟 SRT 輸出（實驗性，MPEG-TS 經 UDP 47822；可設 SRT 密碼加密、連線數上限與綁定介面）。 |
| **虛擬攝影機（抖音直播伴侶等其他軟體）** | 內建 DirectShow 虛擬攝影機 `virtual-camera\MirrPaneVirtualCamera.dll`：在「設定 → 錄影與 OBS → 虛擬攝影機」一鍵安裝（預設寫入全系統的 `HKLM\Software\Classes`，需要系統管理員權限，抖音直播伴侶等以系統管理員身分執行的程式才看得到；首次安裝取消授權時改為只寫目前使用者的 `HKCU\Software\Classes`），抖音直播伴侶等 **64 位元** DirectShow 應用程式的攝影機來源可直接選擇「鏡屏 MirrPane」，不必經過 OBS；畫面同樣直接來自解碼後的共享記憶體，不重新編碼、不靠視窗擷取。只提供畫面（聲音請在應用程式選系統音）；虛擬攝影機使用獨立的 `Local\MirrPaneVCam` 共享記憶體區段（NV12 預先縮放），同時使用 OBS 外掛時外掛仍走 GPU 零複製、互不影響（只有仍讀取 OBS 區段的舊版濾鏡才改走 CPU 複製）。詳見[使用教學：虛擬攝影機](docs/guide.md#56-虛擬攝影機其他直播軟體)。 |
| **流暢、乾淨的原生介面** | D3D11VA 硬體加速解碼（可退回軟解）、原生 MyGo 介面與零 CGO 單一 `MirrPane.exe`。介面提供繁體中文（預設）與 English，可在「設定 → 一般 → 語言」即時切換，不需重新啟動。工具列可一鍵隱藏（`B`；滑鼠移到畫面上緣 40 DIP 或按 `F10` 叫回），六個分頁設定視窗（一般、圖形與解碼、畫面、音訊、錄影與 OBS、系統）、記住視窗位置與尺寸、旋轉時自動調整視窗比例（可關閉）、截圖（`Ctrl+S`）自動複製到剪貼簿與完整快捷鍵一應俱全。 |
| **好安裝、好攜帶、安心用** | 提供免管理員安裝檔與便攜版（設定存在程式資料夾，預設不寫登錄檔；只有開啟「開機時自動啟動」時寫入目前使用者的 HKCU Run 項目，以及按「安裝虛擬攝影機」時的攝影機登錄：全系統的 `HKLM\Software\Classes`（需要系統管理員權限；首次安裝取消時改寫目前使用者的 `HKCU\Software\Classes`）），可選擇關閉視窗時縮到系統匣並隨 Windows 啟動；解除安裝時預設保留設定、日誌與截圖（可選擇一併刪除，錄影一律保留）。自動管理固定版 FFmpeg runtime（精簡版首次啟動自動下載並以 SHA-256 驗證）。支援自動檢查更新、單一實例、選用首次連線人工核准與配對信任名單。 |

> 關於錄影與 OBS 的編碼細節：Android 鏡像與在 AirPlay 首張畫面前開始的錄影會**直接直通原始 H.264**，不重新編碼；由於 iPhone 只在開始或旋轉時送出關鍵影格，從 AirPlay 串流中途開始的錄影會以 Windows Media Foundation 重新編碼（品質可選高／標準／精簡）。OBS 即時輸出方面，Android 維持原始直通；AirPlay 在播放器先連上時也是原始直通（開頭關鍵影格重送 48 次，讓 OBS 分析完立刻起播，不必等編碼器），較晚連上或重新連線的播放器才由已在背景預先開啟的高品質編碼器補送關鍵影格。MP4 錄影停止後會在背景完成轉換，若轉換失敗會保留 `.mkv` 原檔並提示原因。

---

## 介面一覽

<table>
  <tr>
    <td width="50%" align="center">
      <img src="docs/images/android-devices.png" alt="Android 裝置對話框：列出 USB 裝置狀態與無線偵錯配對欄位">
      <br><sub><b>Android 裝置</b> — USB 狀態一覽與無線偵錯配對</sub>
    </td>
    <td width="50%" align="center">
      <img src="docs/images/settings.png" alt="設定視窗：一般、圖形與解碼、畫面、音訊、錄影與 OBS、系統六個分頁（截圖取自 v0.10.3，當時尚無系統分頁）">
      <br><sub><b>設定視窗</b> — 一般、圖形與解碼、畫面、音訊、錄影與 OBS、系統六個分頁（截圖為 v0.10.3）</sub>
    </td>
  </tr>
</table>

<p align="center">
  <img src="docs/images/android-live.png" width="76%" alt="鏡像中的懸浮工具列與 Android 導覽鍵（畫面為內建 Demo 測試圖樣）">
  <br><sub><b>鏡像懸浮工具列</b> — 含 Android 返回、主畫面、最近應用與旋轉鈕（畫面為內建 Demo 測試圖樣）</sub>
</p>

<sub>※ 截圖取自 v0.10.3 的真實介面；鏡像畫面為內建 Demo 測試圖樣。v0.10.6 起設定視窗新增「系統」分頁。</sub>

---

## 快速開始

只要三步就能開始鏡像：

1. **下載並啟動** — 執行 [Windows 安裝檔][setup]（推薦，免管理員），或解壓[便攜完整版][win64]／[便攜精簡版][lite]後開啟 `MirrPane.exe`。
2. **確認在同一個網路** — 首次啟動請在 Windows 防火牆允許**私人網路**；確認手機與電腦連到同一個 Wi-Fi／區網。
3. **選擇「鏡屏」開始鏡像** — 在 iPhone / iPad 開啟「控制中心 → 螢幕鏡像輸出」，點選「**鏡屏**」。已配對的裝置預設會自動加入信任名單，不必再到電腦按核准。

- **接 Android 手機**：開啟手機 USB 或無線偵錯，在待機頁按「**Android 裝置**」選擇手機即可；系統沒有 `adb` 時，對話框會提供一鍵下載（也可自行以 `winget install --id Google.PlatformTools -e` 安裝）。
- **接到 OBS 直播或錄影**：最推薦的是原生 OBS 外掛——在「設定 → 錄影與 OBS → OBS 輸出」按「安裝 OBS 外掛」（先關閉 OBS），重新啟動 OBS 後新增來源「鏡屏 MirrPane（低延遲）」，畫面與聲音直接從共享記憶體讀取，延遲最低。也可以改用「媒體來源」：鏡像開始後，在 OBS 新增「媒體來源」、取消勾選「本機檔案」，貼上「設定 → 錄影與 OBS → OBS 輸出」顯示的網址（預設 `http://127.0.0.1:47821/live.flv`，可一鍵複製；網路緩衝設為 0、FFmpeg 選項填入 `fpsprobesize=0`）。要用 OBS 的虛擬攝影機時，用同一個媒體來源接上後再按 OBS 的「啟動虛擬攝影機」；需要視窗擷取時可開啟無框「純畫面視窗」。詳細步驟與延遲說明見[使用教學：OBS 輸出](docs/guide.md#55-obs-輸出原生畫質)。
- **接到抖音直播伴侶或其他直播軟體**：在「設定 → 錄影與 OBS → 虛擬攝影機」按「安裝虛擬攝影機」（會要求系統管理員權限，寫入全系統登錄；首次安裝取消時改為只安裝到目前使用者），再到應用程式的攝影機來源選擇「鏡屏 MirrPane」即可，不需要 OBS（限 64 位元 DirectShow 應用程式，只有畫面、沒有聲音；安裝後請重新啟動該應用程式）。詳見[使用教學：虛擬攝影機](docs/guide.md#56-虛擬攝影機其他直播軟體)。

---

## 下載版本怎麼選

| 版本 | 檔案 | 適合情境 |
| :--- | :--- | :--- |
| **Windows 安裝檔（建議）** | [`MirrPane-0.10.13-setup.exe`][setup] | 大多數使用者。免管理員權限，安裝到 `%LOCALAPPDATA%\Programs\MirrPane`，附開始功能表捷徑與解除安裝項目；解除安裝預設保留設定（可選擇刪除）。 |
| **便攜完整版** | [`MirrPane-0.10.13-win64.zip`][win64] | 免安裝、預設不寫登錄檔。已內附 FFmpeg runtime，解壓即可離線啟動。 |
| **便攜精簡版** | [`MirrPane-0.10.13-win64-lite.zip`][lite] | 檔案最小（約 8 MB）。首次啟動會自動連網下載並以 SHA-256 驗證固定版 FFmpeg runtime，之後可離線使用。 |

<sub>驗證下載：將 `Get-FileHash` 算出的 SHA-256 與下載檔旁的 `.sha256` 校驗檔比對（例如完整版校驗檔 [`MirrPane-0.10.13-win64.zip.sha256`][checksum]）。想查看本次變更或原始碼，請前往 [v0.10.13 版本說明][release] 或 [v0.10.13 標籤原始碼][source-tag]。</sub>

---

## 常用快捷鍵

| 按鍵 | 功能 | 按鍵 | 功能 |
| :--- | :--- | :--- | :--- |
| `F11` | 全螢幕切換 | `Ctrl+R` | 開始／停止錄影 |
| `Ctrl+T` | 視窗置頂 | `Ctrl+S` | 截圖（同時複製到剪貼簿） |
| `B` | 隱藏／顯示工具列（上緣 40 DIP 或 `F10` 叫回） | `Ctrl+O` | Android 熄屏／亮屏切換 |
| `M` | 靜音切換 | `Ctrl+,` / `Ctrl+K` | 開啟設定 |
| `I` | 效能 HUD | `Ctrl+L` | 開啟日誌 |
| `R` / `H` / `Z` | 旋轉 90°／水平翻轉／填滿視窗 | `F1` / `?` | 完整快捷鍵一覽 |

完整操作與介面說明都在[使用教學](docs/guide.md)。

---

## 常見問題

遇到問題時，可以先看[使用教學](docs/guide.md)的對應章節：

- **手機在「螢幕鏡像輸出」找不到鏡屏？** 確認同一網段、防火牆允許私人網路與 UDP 5353，並暫時關閉 VPN 的 TUN 模式 → [排錯步驟](docs/guide.md#8-常見問題與排錯) · [防火牆與 VPN](docs/guide.md#防火牆與-vpn)
- **沒有聲音或畫面偶爾中斷？** 檢查輸出裝置、工具列靜音、Windows 音量混音器與藍牙耳機連線，或改用「穩定」抗抖動緩衝 → [音訊與連線排錯](docs/guide.md#沒有聲音)
- **Android 找不到 `adb`、顯示待授權或離線？** 可在對話框一鍵下載 `adb`，或確認已安裝 Platform Tools、使用可傳資料的 USB 線，或重新產生無線配對碼 → [Android 排錯](docs/guide.md#android-對話框顯示找不到-adb)
- **想了解檔案存放位置、自動更新或解除安裝？** → [檔案位置](docs/guide.md#7-檔案位置) · [更新與解除安裝](docs/guide.md#9-更新與解除安裝)
- **想了解未來方向、已知限制，或和其他工具比較？** → [路線圖與已知問題](docs/roadmap.md) · [效能基準與比較](docs/benchmarks.md)
- **需要更多細節或回報 Bug？** → [GitHub Issues](https://github.com/Miku0139oao/MirrPane/issues)（附上 `Ctrl+L` 的近期日誌會更好排查）

---

## 技術細節與開發者資訊

一般使用不需要閱讀以下內容；展開即可查看系統架構、CLI 參數、本機建置方式與安全設計。

<details>
<summary><b>系統架構與核心設計</b></summary>

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/mirrpane-architecture-dark.svg">
  <img src="assets/mirrpane-architecture-light.svg" alt="鏡屏 MirrPane 系統架構圖：iPhone 經 RTSP 控制與 TCP 鏡像串流進入 MirrPane.exe 的接收器行程（--airplayd），解碼後經共享記憶體交給同一個執行檔的 MyGo UI 行程，音訊則由 UDP RTP 接收後以 waveOut 播放；UI 與接收器另以 stdio JSON-RPC（子行程的標準輸入／輸出管線）溝通" width="100%">
</picture>

- **單一執行檔、兩個行程**：桌面介面（MyGo）與 AirPlay 接收器皆在同一個 `MirrPane.exe`（`CGO_ENABLED=0`）。UI 啟動時以 `--airplayd` 自我重新執行（self re-exec）啟動接收器子行程，接收器會隨 UI 結束而退出。
- **共享記憶體影格管線**：後端透過 `purego` 動態綁定 FFmpeg DLL，解碼後的影格以 NV12 平面寫入 `Local\MirrPaneFrames-<pid>`（OBS 外掛走 GPU 零複製時則發布 DXGI 共享紋理並另以下載的 NV12 供應 UI；RGBA 僅在退回 CPU 路徑時使用；3-slot mailbox + 事件喚醒，手動執行 `--airplayd` 時預設 `Local\MirrPaneFrames`）。最小化或閒置超過一秒時暫停下載、轉換與發佈（保留參考幀解碼與 1 Hz 探測幀）。
- **低延遲音訊與量測**：AAC-ELD 音訊經 Windows `winmm waveOut` 播放，環形緩衝會在高水位時平滑追上目標延遲；接收器的 `state` 狀態（經 stdio JSON-RPC 取得）提供 fps、解碼／GPU 下載／色彩轉換／發佈的均值與 p95、採用進度與音訊緩衝指標。
- **錄影與 OBS 串流**：純 Go Matroska（MKV）／MP4 封裝器，標頭立即寫出、叢集即時落盤；OBS 輸出以本機 HTTP-FLV 提供，可支援多個用戶端，慢用戶端會自動斷開重連關鍵影格，與螢幕錄影互不干擾。
- **Android 支援**：內嵌固定版 [scrcpy](https://github.com/Genymobile/scrcpy) server 5.0.1（Apache-2.0），透過系統 `adb` 通訊。

</details>

<details>
<summary><b>專案目錄結構</b></summary>

<br>

```text
MirrPane/
├── .github/workflows/          # CI 與 Release 自動化工作流程
├── backend/                    # Go 後端 (module: github.com/Miku0139oao/MirrPane/backend)
│   ├── cmd/
│   │   ├── ffmpeg-setup/       # FFmpeg 共享 DLL 下載、驗證與安裝工具
│   │   ├── mirrpane/           # 原生 MyGo 桌面 UI 與 self re-exec
│   │   ├── mirrpane-setup/     # MyGo 原生安裝精靈（內嵌 payload）
│   │   ├── mirrpane-unsetup/   # MyGo 原生解除安裝程式（unins000.exe）
│   │   └── native-dll-check/   # 預編譯原生 DLL 的共享記憶體協定版本檢查
│   ├── internal/
│   │   ├── adb/                # Android Platform Tools (adb) 程序與裝置探索
│   │   ├── airplayd/           # 接收器行程主程式（--airplayd、錄影與 HTTP-FLV liveout）
│   │   ├── airplayrpc/         # UI 與接收器之間的 stdio JSON-RPC 控制通道
│   │   ├── audio/              # 音訊串流接收、解密與 AAC-ELD 解碼調度
│   │   ├── audioout/           # Windows winmm waveOut 音訊輸出與抗抖動緩衝
│   │   ├── config/             # config.json 讀寫管理
│   │   ├── decode/             # purego FFmpeg DLL 綁定、視訊與音訊解碼封裝
│   │   ├── dmap/               # AirPlay DAAP/DMAP 中繼資料解析
│   │   ├── fairplay/           # FairPlay 金鑰交換與解密實作
│   │   ├── ffmpeg/             # FFmpeg 執行環境偵測、下載、驗證與快取管理
│   │   ├── framefeed/          # UI 讀取共享記憶體影格的 reader
│   │   ├── frames/             # 影格傳遞與共享記憶體格式
│   │   ├── mdns/               # AirPlay mDNS / Bonjour 廣播與裝置發現
│   │   ├── mirror/             # AirPlay 螢幕鏡像串流接收與 Annex-B 處理
│   │   ├── mpegts/             # MPEG-TS 封裝（SRT 輸出）
│   │   ├── obsfeed/            # OBS 外掛與虛擬攝影機的共享記憶體饋送
│   │   ├── pairing/            # AirPlay pair-setup / pair-verify 配對協定
│   │   ├── platformtools/      # Android Platform Tools 下載與驗證
│   │   ├── protocol/           # AirPlay 裝置資訊、功能宣告與區網介面選擇
│   │   ├── receiver/           # 接收器核心調度
│   │   ├── recname/            # 錄影檔名範本展開
│   │   ├── record/             # 純 Go Matroska (MKV)／MP4 封裝與 H.264 解析
│   │   ├── rtsp/               # AirPlay RTSP 控制端點與封包解析
│   │   ├── scrcpy/             # Android scrcpy v5.0.1 用戶端與內嵌 server jar
│   │   ├── setup/              # 安裝／解除安裝引擎（解壓、程序關閉、捷徑、登錄）
│   │   ├── trust/              # 配對裝置信任名單儲存
│   │   ├── updatecheck/        # GitHub Releases 版本查詢與挑選
│   │   └── yuv/                # CPU 端 YCbCr→RGBA 色彩轉換
│   ├── go.mod
│   └── go.sum
├── assets/                     # 專案標誌、Windows 圖示與系統架構圖
├── docs/                       # 使用教學、路線圖、效能基準（繁中／英文）與截圖
├── installer/                  # 安裝檔建置腳本（MyGo 安裝程式與解除安裝程式見 backend/cmd/mirrpane-setup、mirrpane-unsetup）
├── native-dlls.lock            # 預編譯 OBS 外掛與虛擬攝影機 DLL 的版本與 SHA-256 鎖定
├── obs-plugin/                 # 原生 OBS 外掛（C，libobs 共享記憶體來源）
├── virtual-camera/             # DirectShow 虛擬攝影機（C++，共享記憶體來源濾波器）
├── scripts/                    # FFmpeg 下載、ABI 產生、圖示、授權、安裝檔建置／測試、效能基準與截圖腳本
├── third_party/                # 第三方相依與 FFmpeg ABI 維護說明
├── LICENSE                     # GPL-3.0 授權文件
├── VERSION                     # 發行版本來源（package.ps1 預設讀取）
└── package.ps1                 # 整包建置、打包與 SHA256 產生腳本
```

</details>

<details>
<summary><b>本機開發與建置</b></summary>

<br>

需求：**Go `1.27.3+`**（`go.mod` 會透過 `GOTOOLCHAIN=auto` 自動選用）、Windows x64 PowerShell；UI 與接收器皆以 `CGO_ENABLED=0` 建置，無需 Visual Studio C++ 或 MinGW。打包發行檔預設使用 `native-dlls.lock` 鎖定的預編譯 OBS 外掛與虛擬攝影機 DLL（由 `scripts\native-dlls.ps1` 下載並驗證 SHA-256、逐檔雜湊與共享記憶體協定版本），不需要 C++ 工具鏈；只有修改 `obs-plugin\` 或 `virtual-camera\` 原始碼時，才需以 `.\package.ps1 -RebuildNative` 本機重建，這一步使用 MSVC x64 工具鏈（Visual Studio 2022 Build Tools 的 C++ 工作負載）。

1. **下載固定版 FFmpeg 共享函式庫**（自動驗證 SHA-256）：

   ```powershell
   .\scripts\fetch-ffmpeg.ps1 -Pinned
   ```

2. **建置與測試後端與 UI**：

   ```powershell
   $env:CGO_ENABLED = '0'
   $env:MIRRPANE_FFMPEG_DIR = @(.\scripts\fetch-ffmpeg.ps1 -Pinned -PassThru)[-1]
   cd backend
   go build ./...
   go vet ./...
   go test ./...
   cd ..
   ```

   開發時啟動 UI（指向任一已打包且含同版本 `MirrPane.exe` 的資料夾）：

   ```powershell
   cd backend
   $version = (Get-Content ..\VERSION -Raw).Trim()
   go run ./cmd/mirrpane -install-dir "..\dist\鏡屏-$version"
   ```

3. **取得或本機重建 OBS 外掛與虛擬攝影機**（僅修改原生原始碼時需要）：

   ```powershell
   .\scripts\native-dlls.ps1    # 下載 native-dlls.lock 鎖定的預編譯 DLL 並驗證（package.ps1 預設會自動呼叫）
   .\obs-plugin\build.ps1      # 以 MSVC 重建 obs-plugin\build\MirrPaneOBS.dll 並執行 C 自我測試
   .\virtual-camera\build.ps1  # 以 MSVC 重建 virtual-camera\build\MirrPaneVirtualCamera.dll 並執行 C++ 自我測試
   ```

   兩個 `build.ps1` 需要 Visual Studio 2022 Build Tools（C++ 工作負載），同時保留作為本機手動重建入口。原生原始碼（`obs-plugin\`、`virtual-camera\`）變更時，Native DLLs workflow（`.github\workflows\native.yml`）會以 MSVC 建置、自我測試並發佈不可變的 `MirrPane-native-<fingerprint>-win64.zip`，再把校驗碼寫回 `native-dlls.lock`。程式載入、安裝或偵測隨附 DLL 時會讀取其匯出的共享記憶體協定版本（`MirrPaneShmProtocol`／`MirrPaneShmMagic`），與本程式不符會明確顯示「版本不相容」而不是默默失效。`package.ps1` 會把兩個 DLL 分別放進發行檔的 `obs-plugin\` 與 `virtual-camera\`，在「設定 → 錄影與 OBS」一鍵安裝到 OBS，或安裝虛擬攝影機（預設透過 UAC 寫入全系統的 `HKLM\Software\Classes`，首次安裝取消授權時改寫目前使用者的 `HKCU\Software\Classes`）。

4. **打包發行檔**：

   ```powershell
   .\package.ps1          # 完整便攜包：dist\鏡屏-<version>\ 與 dist\MirrPane-<version>-win64.zip
   .\package.ps1 -Lite    # 精簡便攜包：dist\MirrPane-<version>-win64-lite.zip
   ```

   `-Version 0.0.0-test1` 可產生獨立測試版。`-RebuildNative` 會忽略預編譯包，改以本機 MSVC 從原始碼重建兩個 DLL 再打包（協定版本不符時直接失敗）。`installer\build-installer.ps1 -Version <version>` 會以純 Go + MyGo 建置 `MirrPane-<version>-setup.exe`（內嵌封裝內容與 MyGo 解除安裝程式，不需要額外的安裝工具）。`scripts\test-installer.ps1` 會以同一份原始碼產生隔離的測試用安裝檔，在暫存資料夾驗證靜默安裝、更新、鎖定 DLL 與解除安裝（不碰真實安裝）。

   便攜 zip 的項目依路徑排序且使用固定時間戳，因此相同版本、相同鎖定相依建置出的壓縮檔與 SHA-256 一致（安裝檔內嵌的 Go 建置產物仍可能不同）。打包會在獨立 `dist\.staging` 資料夾內進行，不覆寫執行中的資料夾；重新打包既有資料夾時會保留 `config\`、`logs\`、`screenshots\` 與未知使用者檔案，並備份舊安裝至 `dist\.staging\previous-*`。`-SkipBuild` 僅為相容舊命令保留，仍會執行快取建置。

5. **重拍文件截圖（選用）**：

   ```powershell
   cd backend
   $version = (Get-Content ..\VERSION -Raw).Trim()
   go build -ldflags "-X main.appVersion=$version" -o ..\dist\MirrPane-demo\MirrPane.exe ./cmd/mirrpane
   cd ..
   .\scripts\capture-docs.ps1
   ```

   Demo 模式不啟動接收器，可與執行中的鏡屏並存。

6. **CI 驗證**：Windows CI 以 `CGO_ENABLED=0` 建置並測試 UI 與後端，預設使用 `native-dlls.lock` 鎖定的預編譯原生 DLL（取不到時才退回以 MSVC 從原始碼建置）後打包，因此只改 Go 或文件不會觸發 MSVC；原生原始碼變更時由 Native DLLs workflow 建置、自我測試並發佈新的預編譯包。CI 接著以純 Go + MyGo 建置安裝檔與解除安裝程式並執行 `scripts\test-installer.ps1` 煙霧測試（隔離的靜默安裝／更新／解除安裝）。Linux CI 執行協定與加密單元測試（含 FairPlay 1024 組參考測試資料比對）並交叉編譯 Windows 執行檔。想重跑 Go 效能基準，可執行 `.\scripts\run-benchmarks.ps1`（預設 `-benchmem -count=5`，輸出 Markdown／JSON 至 `dist\benchmarks\`，見[效能基準](docs/benchmarks.md#自行重跑基準測試)）。

7. **發佈**：推送 `v<version>` 標籤（需與 `VERSION` 相同）會觸發 Release workflow，建置並發佈正式版。測試版改推送 `v<version>-beta.<n>` 標籤（例如 `v0.10.12-beta.1`，`VERSION` 保持下一個正式版號 `0.10.12`）：會發佈為 GitHub Pre-release，不會成為 Latest，預設的更新提示也不會看到（在「設定 → 一般」開啟「接收測試版」後才會納入更新檢查）；同一個 `VERSION` 可連續發 `-beta.1`、`-beta.2`…，不佔用正式版版號。

</details>

<details>
<summary><b>CLI 參數（<code>--airplayd</code> 與 UI）</b></summary>

<br>

**接收器模式（`MirrPane.exe --airplayd`）** — 可手動啟動用於測試或離線錄製除錯（例如 `MirrPane.exe --airplayd -v -record C:\temp\capture`）：

| 參數 | 預設值 | 說明 |
| :--- | :--- | :--- |
| `-name` | `"鏡屏"` | 設定檔首次建立時使用的 AirPlay 接收器名稱；之後以儲存的名稱為準 |
| `-data` | 執行檔旁的 `config` | 設定檔（`config.json`）與配對金鑰資料夾 |
| `-port` | `0`（優先 `7000`） | AirPlay 控制埠；`0` 時優先使用 `7000`，否則自動挑選 |
| `-live-port` | `47821` | OBS 本機 HTTP-FLV 輸出埠（`0` 時自動挑選；預設埠被占用時亦會自動改用空閒埠） |
| `-width` | `0` | 虛擬顯示器寬度（`0` 時讀取 `config.json`） |
| `-height` | `0` | 虛擬顯示器高度（`0` 時讀取 `config.json`） |
| `-fps` | `0` | 虛擬顯示器最高幀率（`0` 時讀取 `config.json`） |
| `-record` | 空字串 | 將原始 H.264 鏡像串流存至指定資料夾供離線重播除錯 |
| `-shm` | `Local\MirrPaneFrames` | 共享記憶體區段名稱；UI 啟動時改傳 `Local\MirrPaneFrames-<pid>` |
| `-log` | 空字串 | 指定日誌檔並啟用詳細記錄；未指定時仍寫入 `logs/airplayd.log` |
| `-parent-pid` | `0` | 父行程 PID（由 UI 傳入，UI 結束時自動退出） |
| `-v` | `false` | 啟用詳細日誌輸出 |
| `-self-check` | `false` | 唯讀系統檢查（FFmpeg／硬體編碼器／音訊裝置／adb／虛擬攝影機／OBS 外掛／連接埠／網路）；不啟動接收器、不下載也不改設定 |
| `-json` | `false` | 搭配 `-self-check`，以 JSON 輸出檢查結果 |
| `-self-check-log` | `false` | 搭配 `-self-check`，同時寫入 `logs\self-check.txt` |

**UI 模式（`MirrPane.exe`）**：

| 參數 | 預設值 | 說明 |
| :--- | :--- | :--- |
| `-install-dir` | 執行檔資料夾 | 覆寫安裝根目錄（`config\` 與 `logs\`）；`go run ./cmd/mirrpane` 開發時必填 |
| `-shm` | `Local\MirrPaneFrames-<pid>` | 與接收器子行程共用的共享記憶體區段名稱 |
| `-demo` | `false` | 顯示合成測試畫面，不啟動接收器（不佔單一實例鎖） |
| `-demo-android` | `false` | 搭配 `-demo`，模擬為 Android（scrcpy）工作階段 |
| `-demo-waiting` | `false` | 搭配 `-demo`，從待機畫面開始 |
| `-demo-devices` | `false` | 搭配 `-demo`，開啟 Android 裝置對話框並列出範例裝置 |
| `-demo-settings` | `false` | 啟動時直接開啟設定視窗 |
| `--version` | — | 印出版本後結束 |
| `--show` / `--hide` | — | 控制執行中的視窗（不搶焦點） |
| `--status` | — | 以 JSON 輸出執行中鏡屏的狀態（phase、來源、錄影、OBS 等） |
| `--toggle-record` / `--start-record` / `--stop-record` | — | 控制執行中鏡屏的錄影 |
| `--screenshot` / `--disconnect` / `--mute` / `--unmute` | — | 控制執行中鏡屏的截圖、中斷連線、靜音 |

控制指令會讀取 `config\control.json`（僅目前使用者可讀的權杖）連到執行中的鏡屏，一次只能指定一個；未執行時回傳錯誤。範例：`MirrPane.exe --status`、`MirrPane.exe --toggle-record`。

</details>

<details>
<summary><b>FFmpeg 搜尋順序與網路排錯</b></summary>

<br>

**FFmpeg 搜尋順序**：接收器只從明確的信任位置載入固定版 shared DLL，**絕不**搜尋 `PATH` 或目前工作目錄（避免 DLL 劫持）：

1. 環境變數 `MIRRPANE_FFMPEG_DIR`（權威來源；路徑錯誤直接報錯，不會退回其他安裝）
2. 執行檔所在目錄、其下的 `ffmpeg/` 資料夾，以及該 `ffmpeg/` 內的已驗證快取
3. （開發用）以 `MIRRPANE_FFMPEG_DIR` 明確指向 repo 的 `third_party/ffmpeg/`

僅有靜態連結的 `ffmpeg.exe` 無法提供所需 DLL；支援的 DLL 版本與 ABI 維護方式請見 [第三方函式庫說明](third_party/README.md)。

**TUN / VPN 與裝置發現**：鏡屏優先選擇具備 IPv4 Gateway 的 Ethernet / Wi-Fi 區網介面（含 Hyper-V 外部交換器），主動避開 TUN 介面、`198.18.0.0/15` 保留網段與 CGNAT 網段。若仍找不到裝置，請確認同一區網、防火牆放行 `MirrPane.exe` 與 UDP `5353`，或暫時停用 VPN TUN 模式排查。

</details>

<details>
<summary><b>安全性與隱私</b></summary>

<br>

- **配對與信任名單**：接收器核對傳送端配對公鑰，新裝置預設首次使用即信任並存於 `config\trusted_senders.json`（[實作](backend/internal/trust/store.go)）。可在設定開啟「首次連線需人工核准」（或 `config.json` 設 `"requireApproval": true`），亦可隨時清除信任裝置。
- **金鑰保護**：Windows 以 DPAPI 保護接收器配對金鑰種子，並以檔案權限限制設定與信任名單存取。
- **本機服務防護**：UI 與接收器的控制通道走父子行程間的 stdin/stdout 管線（換行分隔 JSON-RPC），只有持有管線的 UI 能控制接收器；OBS 的 HTTP-FLV 串流僅監聽 `127.0.0.1` 並拒絕非本機請求。UI 本身另有一個供命令列控制（`--status` 等）使用的迴圈介面 HTTP 監聽（`127.0.0.1` 隨機埠，每次啟動的隨機權杖存於僅目前使用者可讀的 `config\control.json`，只接受帶正確權杖的本機 `POST /control`），區網無法連線。
- **Android 與更新**：Android 只透過本機 `adb` 與所選裝置通訊，並驗證序號與無線位址格式；自動檢查更新只讀取 GitHub 公開版本資訊，不上傳任何本機資料，可隨時關閉。
- **便攜與快取**：便攜版設定、偏好與金鑰皆留在程式資料夾；例外是 MyGo 於首次啟動建立在 `%LOCALAPPDATA%\MyGo\ShaderCache` 的著色器快取、按「安裝 OBS 外掛」時寫入 `%ProgramData%\obs-studio\plugins\MirrPaneOBS\` 的外掛 DLL、按「安裝虛擬攝影機」時複製到 `%ProgramData%\MirrPane\virtual-camera\` 的濾鏡 DLL 與寫入的 DirectShow 登錄（全系統 `HKLM\Software\Classes`，需要系統管理員權限；首次安裝取消時改寫目前使用者的 `HKCU\Software\Classes`）；若開啟「開機時自動啟動」，會寫入目前使用者（HKCU）的 Run 項目。

</details>

---

## 授權與致謝

鏡屏以 [GPL-3.0 授權](https://github.com/Miku0139oao/MirrPane/blob/main/LICENSE) 發布，儲存庫位於 [Miku0139oao/MirrPane](https://github.com/Miku0139oao/MirrPane)。隨附第三方授權請見發行版內的 `THIRD_PARTY_LICENSES.txt` 與 [third_party/README.md](third_party/README.md)。

- **主要依賴**：[`mygo`](https://github.com/egoist/mygo)、[`purego`](https://github.com/ebitengine/purego)、[`zeroconf`](https://github.com/grandcat/zeroconf)、`howett.net/plist`、`golang.org/x/sys`、`github.com/google/uuid`、內嵌 [scrcpy](https://github.com/Genymobile/scrcpy) v5.0.1 server jar（Apache-2.0）
- **致謝**：[UxPlay](https://github.com/FDH2/UxPlay)、[FFmpeg](https://ffmpeg.org/)、[BtbN/FFmpeg-Builds](https://github.com/BtbN/FFmpeg-Builds)、[scrcpy](https://github.com/Genymobile/scrcpy)、[MyGo](https://github.com/egoist/mygo)

[release]: https://github.com/Miku0139oao/MirrPane/releases/tag/v0.10.13
[win64]: https://github.com/Miku0139oao/MirrPane/releases/download/v0.10.13/MirrPane-0.10.13-win64.zip
[checksum]: https://github.com/Miku0139oao/MirrPane/releases/download/v0.10.13/MirrPane-0.10.13-win64.zip.sha256
[setup]: https://github.com/Miku0139oao/MirrPane/releases/download/v0.10.13/MirrPane-0.10.13-setup.exe
[lite]: https://github.com/Miku0139oao/MirrPane/releases/download/v0.10.13/MirrPane-0.10.13-win64-lite.zip
[source-tag]: https://github.com/Miku0139oao/MirrPane/tree/v0.10.13
