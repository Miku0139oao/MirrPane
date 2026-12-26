# 鏡屏 MirrPane 效能基準與比較

[English](benchmarks.en.md)

> 本頁整理鏡屏公開過的量測數字與功能比較。量測數字取自 v0.10.5 的變更說明（PR #54 與 commit 訊息）及 0.10.x 的變更訊息；**沒有**對其他軟體做效能量測。

## 量測環境與說明

- **機器**：維護者本機，Windows 11 x64、NVIDIA 顯示卡。
- **4K 橫屏接收路徑**：合成串流，3840×1768、約 34 fps，連續 100 幀。
- **OBS 分析與第一張畫面**：以 OBS 31.0.3 內附的 FFmpeg libavformat（`avformat-61`）直接讀取鏡屏輸出的 FLV，模擬 OBS 媒體來源的連線。
- **注意**：這些是單一機器上的實測，不是正式基準測試；實際結果會隨 CPU、GPU、驅動、編碼器、解析度、內容與 OBS 版本而不同。未列出的項目代表沒有公開量測，不代表沒有差異。

## 即時輸出與 4K 橫屏延遲（v0.10.5）

v0.10.5 的目標是讓「接收 → 畫面」與「接收 → OBS 即時輸出」不再互相拖累。改動包括：OBS 的 H.264 編碼改由獨立 goroutine 執行（只保留最新一張待編碼畫面，來不及編碼的舊畫面直接跳過）、大型 1:1 NV12/YUV420P→RGBA 轉換改為多 goroutine 分橫帶、編碼器預先開啟並保留 15 秒、依實際時間每 500 ms 強制關鍵影格、FLV 一律附 AAC 音軌。

| 項目 | 改前 | 改後 | 說明 |
| :--- | :--- | :--- | :--- |
| 接收路徑每幀平均（4K 3840×1768、約 34 fps、合成串流） | 約 35.7 ms | 約 11.5 ms | 改前包含同步編碼 15.8 ms 與 RGBA 轉換 11.6 ms；34 fps 的影格週期約 29 ms，改前整條管線會落後 |
| └ 解碼 | — | 0.6 ms | 改後各段平均 |
| └ GPU 下載 | — | 7.5 ms | 同上 |
| └ 送出畫面 | — | 0.7 ms | 同上 |
| └ RGBA 轉換 | 11.6 ms | 2.7 ms | 多 goroutine 分橫帶，輸出與單一 swscale 逐位元組相同 |
| 100 幀接收後的積壓（漂移） | +485 ms | −55 ms | 改後 100 幀無積壓 |
| 即時輸出關鍵影格間隔 | 30 幀 GOP（34 fps 下約 0.9 秒；0.10.4 前為 2 秒） | 每 500 ms（依實際時間）＋新連線立即 IDR | 前一個關鍵影格還在編碼時不重複要求；錄影仍維持 2 秒 GOP |
| 編碼器預先開啟 | 串流開始或 OBS 連上才開啟（約 0.5 秒啟動） | AirPlay 過了第一個關鍵影格後在背景開啟；最後一個用戶端離開後保留 15 秒 | 約省下 0.5 秒的編碼器啟動等待 |

### OBS 第一張畫面等待（v0.10.5）

以 OBS 31.0.3 內附的 FFmpeg libavformat 直接讀取 FLV：

| 情境 | 改前 | 改後（`fpsprobesize=0`） | 說明 |
| :--- | :--- | :--- | :--- |
| 暖機重編碼串流：連線到第一張關鍵影格 | 約 1.04 秒（連線 open 50 ms、分析 711 ms） | 約 0.56 秒（分析 129 ms） | 約 1.0 秒 → 約 0.5 秒 |
| 無音訊／閒置後才開始的串流：完成分析 | 預設約 0.66 秒（約 40 幀） | 約 0.05 秒 | FLV 一律附 AAC 音軌（無聲時依畫面時鐘補靜音），FFmpeg 才能快速完成分析 |

- OBS 的「網路緩衝」設為 0 時，分析期間讀到的畫面會直接丟棄，OBS 從分析後的下一個關鍵影格開始，不會把分析時間變成永久延遲。
- `fpsprobesize=0` 讓 FFmpeg 跳過讀約 40 幀判定 H.264 影格率的步驟，分析只需幾個畫面。
- 以上兩項設定已寫在鏡屏的 OBS 輸出頁面與[使用教學 5.5](guide.md#55-obs-輸出原生畫質)。

## 效能優化（v0.10.10）

以下數字取自 2026-12-22 至 2026-12-23 一連串效能 commit 的訊息與 Go 基準測試，隨 v0.10.10 發布；沿用上方量測環境的項目會另外註明。

| 項目 | 數字 | 說明 |
| :--- | :--- | :--- |
| UI 顯示 4K 畫面（NV12 路徑） | sidecar 省去 swscale NV12→RGBA 約 2.7 ms／幀；每幀上傳量約 27.2 → 10.2 MB（4 bytes → 1.5 bytes／像素） | UI 改收 NV12 平面，由 GPU 取樣時轉色；視窗小於畫面一半時，也不再每幀重建縮小 mip 層（原本約 8–15 ms／幀）。色彩調整非預設值時才在 CPU 轉回 RGBA |
| D3D11 共享紋理（OBS 外掛 GPU 零複製，2K） | 3.47–8.96 ms／幀 → 0.19 ms／幀 | 每槽快取兩個共享紋理、以 fence 等待完成，不再每幀新建並釋放 27 MB 紋理、輪詢 GetData（`BenchmarkD3D11SharedTexture2K`）。v0.10.11 為修正畫面偏白改用 TYPELESS 共享紋理與中繼紋理 CopyResource，改後約 0.6–0.8 ms／幀（見下節） |
| 解碼器重設（ResetStream） | 約 235 ms → 約 0 ms | 硬體解碼健康時直接重設既有解碼器與 parser；軟體回退時仍整組重開以恢復硬體 |
| 螢幕錄影重編碼（4K，AirPlay 中途開始錄影） | 接收執行緒省去約 16 ms／幀 | 改由背景 worker 編碼，最多保留 2 張待編碼畫面，滿了丟最舊的 |
| FLV 視訊標籤組裝（300 KB 關鍵幀） | 127.6 µs、3 次配置 → 31.8 µs、1 次配置 | 直接從 Annex-B NAL 一次配置組出標籤 |
| 色彩調整（1440p） | 約 2.8 ms／幀 → 約 2.0 ms／幀 | 每個 worker 改連續列區塊，不透明像素走快速路徑 |
| MPEG-TS 封裝（SRT 輸出） | P 幀 60 KB 5.7 µs／op、IDR 1 MB 104 µs／op、AAC 0.47 µs／op，皆 0 allocs／op | 重用 PES／輸出緩衝、快取 PAT／PMT 與 avcC 解析（`BenchmarkMuxerVideo`、`BenchmarkMuxerAudio`） |
| FLV 讀取（SRT 輸出中繼） | 每標籤 0 allocs／op | `FLVReader.NextInto` 重用讀取緩衝（`BenchmarkFLVReaderNextInto`） |
| 鏡像視訊封包 | 穩定串流下每幀 0 allocs／op | 重用封包緩衝與 Frame |
| 純 Go NV12→RGBA（僅色彩調整備援） | 4K 單執行緒約 55 ms，24 執行緒約 5.7 ms | 與 mygo shader 相同係數、範圍與色度位置；正常顯示路徑不走這裡 |
| OBS 外掛與 UI 視窗同時顯示（4K） | 接收執行緒約省 1.3–2.6 ms／幀 | 不再要求 UI 未啟用才走 OBS GPU 零複製：GPU 轉換後同一張畫面直接下載 NV12 給 UI，省去 swscale NV12→RGBA 與外掛的 RGBA 上傳 |
| D3D11VA 畫面直接下載至共享槽（4K） | 約省 0.7 ms／幀 | 以 staging 貼圖與 CopySubresourceRegion 直接複製到 UI 的 NV12 槽，取代 FFmpeg 的轉存 |
| AVPacket 封包緩衝池（≥ 1016 KiB 大封包） | 配置 407–475 µs → 43–112 µs | 重用 4 個 av_malloc 緩衝槽，避開 FFmpeg 超過 1 MiB 時的重新配置 |
| 閒置的錄影 tap | 每幀只掃 NAL 標頭（約 10 µs；大幀省 0.33–0.95 ms） | 未錄影時不再整段切分並複製樣本 |
| UI 狀態輪詢延遲（Android 連線） | 平均約省 145 ms（最多 345 ms） | 連線中改 50 ms 輪詢，閒置時以共享記憶體畫面發布事件立即喚醒 |
| Android 拖曳 | 每一步不再重建整個介面 | pointer move 不再回傳 handled |
| MKV 錄影寫入（4K P 幀 60 KB） | 44–50 µs／190 KB → 16–20 µs／<1 KB | `AddVideoOwned` 接手樣本、cluster 就地組裝；2 MB cluster 的檔案寫入（0.55–1.1 ms）移至背景 goroutine |
| AirPlay 串流中途開始錄影 | 少漏約 0.75 秒畫面與聲音 | 串流過開頭關鍵影格後在背景預開硬體 H.264 編碼器（約 20 MB），開始錄影直接接手 |
| 音訊啟動緩衝 | 穩定狀態緩衝音訊 38.6 ms → 29.6 ms | 閒置後啟動仍等兩顆裝置緩衝（20 ms）的資料，時間緩衝 20 ms → 10 ms |
| Android 連線等待 scrcpy 伺服器 | 平均約省 35 ms（最壞 70–90 ms） | 退避上限 100 ms → 25 ms，嘗試次數提高到 400 次維持約 10 秒預算 |
| OBS 外掛狀態檢查（設定頁開啟時） | 每秒重讀兩份 112 KB DLL → 只 stat 中繼資料 | 大小或修改時間變動才重新讀取比對 |
| 接收器啟動到控制通道就緒（ready 事件）／mDNS 廣播 | 約 0.31–0.47 秒 → 約 0.04–0.06 秒 | D3D11VA 解碼器在背景開啟，第一個 access unit 等待就緒後解碼 |
| GPU 零複製共享貼圖（串流結束後） | 回收 84–190 MiB VRAM（1440p–4K） | 結束後 2 秒寬限期釋放兩個畫面環的所有貼圖 |
| Android 視窗開啟／重新整理 | 約省 44 ms | `adb devices -l` 與 `adb mdns services` 改為並行 |
| 色彩調整（NV12，4K） | 約 12 ms／幀 → 8.2 ms／幀 | 色彩矩陣融合進 NV12→RGB 轉換（位元精確）、快取轉換表、重用列工作執行緒（`BenchmarkNV12ToRGBAAdjusted4K`） |
| FLV 開場關鍵影格 burst | 配置約 30 MB → 約 15 MB | 影片標籤單次配置；補靜音改每 4 個副本 tick 一次 |
| Android 突發指標移動（64 筆） | 約 15–25 ms → 一次 android.input 請求 | 送出前把連續的移動事件合併為最新位置，按鍵與放開維持順序 |

## 效能優化（v0.10.12）

以下數字取自 2026-12-23 效能／體驗系列的 Go 基準測試與程式變更，隨 v0.10.12 發布；沿用上方量測環境。

| 項目 | 數字 | 說明 |
| :--- | :--- | :--- |
| D3D11 共享紋理（v0.10.11 修正偏白後，2K） | 約 0.6–0.8 ms／幀（其中轉換約 0.56–0.77 ms） | TYPELESS 共享紋理先經中繼紋理再由 CopyResource 輸出；上方 v0.10.10 的 0.19 ms 是 UNORM 直接輸出（會偏白）（`BenchmarkD3D11SharedTexture2K`） |
| NV12→RGBA 分橫帶轉換（4K，OBS CPU 備援與 UI 第二顯示路徑） | 約 2.5 ms／幀（改前後相同） | 改在常駐列工作執行緒池上執行，每幀不再新建 goroutine、不再配置每帶結果切片（`BenchmarkNV12ToRGBABands4K`） |
| OBS 外掛開啟共享紋理 | 每幀一次 `gs_texture_open_shared` → 只在新的控制代碼開啟 | 依（控制代碼、寬、高）快取最多 8 個已開啟紋理；接收端釋放或替換紋理時遞增 epoch 讓外掛清快取 |
| GPU 完成等待逾時後的零複製 | 停用 1 秒並逐次加倍（上限 60 秒）→ 200 ms 後重試 | 逾時視為 GPU 忙碌，不再拉長硬體錯誤的退避；裝置建立後第一次等待 50 ms → 250 ms，減少第一張畫面退回 CPU RGBA |
| 播放中切換預設音訊裝置 | 最多 2 秒 → 約 250 ms | 有音訊時每 250 ms 探測一次預設端點，閒置仍為 2 秒 |
| 音量／靜音調整 | 即時套用到已排入佇列的音訊 | 佇列改存原始 PCM，音量與靜音在取出時套用；靜音同時清空佇列 |
| scrcpy 讀取取消監看 | 每個封包註冊一次 `context.AfterFunc` → 每個工作階段一次 | 同一個 context 的視訊與音訊讀取共用一個取消監看 |
| 鏡像畫面遞送 | 每幀不再重設 socket 讀取期限；常見路徑只取一次鎖 | 連線建立時清除一次期限，畫面計數與狀態在同一個鎖內更新 |
| FFmpeg 執行檔驗證 | 啟動時每個 DLL 只雜湊一次（原本兩次） | 先查執行檔旁的執行檔與 `ffmpeg` 子目錄，完整就不再讀取快取目錄 |
| Android 多檔傳送 | 多個檔案一次 `adb push` | 批次失敗才逐一重試以保留逐檔錯誤；UI 顯示已傳送數與目前檔案 |
| 串流中途錄影（品質設定） | 預開編碼器直接採用設定的錄影品質 | 錄影品質變更即時傳給接收器（`record.quality` 方法），中途開始錄影直接接手預開的編碼器 |
| 結束接收器 | 優雅關閉取代直接終止子行程 | `quit` 方法先回應再走關閉流程：送出 mDNS 告別、收尾錄影 |

## 編碼器與影格管線（v0.10.3 變更說明）

| 項目 | 數字 | 說明 |
| :--- | :--- | :--- |
| 軟體 Media Foundation H.264 編碼器（無硬體編碼器時） | 直向手機尺寸下預留約 580 MB；緩衝 16 個畫面（約 270 ms）的 lookahead | 因此沒有硬體編碼器時，第一張畫面會較晚出現（見[已知問題](roadmap.md#已知問題)） |
| 硬體 H.264 編碼器 | 約 20 MB，無緩衝 | 有硬體編碼器時優先使用 |
| D3D11VA 下載影格重用 | 避免每張畫面重新配置約 3 MB | 減少週期性畫面卡頓 |

## 功能比較（非效能量測）

下表只列各工具公開、相對穩定的事實，方便選擇；**沒有**對其他軟體做任何效能量測，也不宣稱誰比較快。各專案的功能與授權可能隨版本變動，請以官方說明為準。

| 工具 | 平台 | 接收內容 | 授權／開源 | 滑鼠鍵盤操控 | 內建錄影 | OBS 輸出 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **鏡屏 MirrPane** | Windows 10／11 x64 | AirPlay 螢幕鏡像（iPhone／iPad）＋ Android（ADB／scrcpy） | GPL-3.0，開源 | Android 可完整操控（滑鼠、滾輪、鍵盤）；AirPlay 僅鏡像顯示 | MP4（H.264 + AAC）／MKV（無損 PCM） | 原生 OBS 外掛（共享記憶體、GPU 零複製，延遲最低）；本機 HTTP-FLV（OBS 媒體來源）與 SRT 輸出；內建 DirectShow 虛擬攝影機；另有無框純畫面視窗供視窗擷取 |
| **UxPlay** | Linux、macOS、Windows（需自行建置）、BSD | AirPlay 螢幕鏡像與音訊 | GPL-3.0，開源 | 無（僅接收顯示） | 無內建 | 無原生輸出（可用 OBS 視窗擷取） |
| **scrcpy** | Windows、macOS、Linux | Android（USB 或無線 ADB） | Apache-2.0，開源 | 可（滑鼠、鍵盤、複製貼上等） | 可（命令列 `--record`，MP4／MKV） | 無內建（OBS 視窗擷取；Linux 可搭配 v4l2loopback 等虛擬攝影機） |
| **QtScrcpy** | Windows、macOS、Linux | Android（以 scrcpy 為核心的圖形介面） | Apache-2.0，開源 | 可（含自訂鍵盤映射、多裝置） | 可（內建錄影） | 無內建 |
| **AirServer** | Windows、macOS | AirPlay（Universal 版另含 Miracast／Google Cast） | 閉源商業軟體 | 無（AirPlay 本身不轉送輸入） | 依版本而定（請參考官方說明） | 無原生串流輸出（OBS 視窗擷取） |

附註：

- MirrPane 的欄位由本專案程式碼與文件確認；其餘工具以各專案官方說明為準。
- AirPlay 本身不提供滑鼠鍵盤回控，因此所有 AirPlay 接收端都只能顯示 iPhone／iPad 畫面。
- OBS 的「視窗擷取」拿到的是經過視窗縮放的畫面；需要原始畫質時，鏡屏建議使用原生 OBS 外掛或媒體來源（見[使用教學 5.5](guide.md#55-obs-輸出原生畫質)）。
- 本頁沒有其他工具的效能量測數字，也不做延遲或畫質的排名。

## 自行重跑基準測試

`scripts\run-benchmarks.ps1` 會記錄機器與工具鏈資訊、重跑倉庫內現有的 Go 基準測試（`go test -run '^$' -bench . -benchmem -count=5`，以 `-json` 擷取），並輸出三份檔案：

```powershell
.\scripts\run-benchmarks.ps1                                   # 預設：-benchmem -count=5，全部基準測試
.\scripts\run-benchmarks.ps1 -Count 3 -Bench 'BenchmarkMuxer'  # 只跑符合名稱的基準測試
.\scripts\run-benchmarks.ps1 -Packages './internal/record,./internal/yuv' -OutputDir .\benchmarks
```

- 預設輸出到 `dist\benchmarks\benchmark-<時間>.md`（中位數表格與環境資訊）、`.json`（結構化結果與每次樣本）與 `.raw.jsonl`（完整的 `go test -json` 輸出）。
- 可調參數：`-Count`（預設 5）、`-Bench`（預設 `.`）、`-Packages`、`-Benchtime`、`-Timeout`、`-OutputDir`、`-FfmpegDir`。
- 解碼相關基準測試需要 FFmpeg 執行期；未指定 `-FfmpegDir`／`MIRRPANE_FFMPEG_DIR` 時，腳本會呼叫 `scripts\fetch-ffmpeg.ps1 -Pinned` 取得並驗證固定版執行期。
- 數據是單一機器的量測，適合比較同一台電腦上不同 commit 的變化；換機器或電源模式後不宜直接與上表數字比較。需要硬體編碼器或缺少執行期的項目會被跳過或失敗，詳見 `.raw.jsonl`。
- 各基準測試的意義（例如 `BenchmarkMuxerVideo`、`BenchmarkNV12ToRGBABands4K`、`BenchmarkD3D11SharedTexture2K`）見上方各節說明。

## 自行觀察效能

- 在鏡像中按 `I` 開啟效能 HUD，可看目前 fps、解碼延遲（平均／p95）、音訊緩衝與掉幀。
- 接收器的 `state` 狀態提供 fps、解碼／GPU 下載／色彩轉換／發佈的均值與 p95，以及採用進度與音訊緩衝指標；OBS 連線狀態則顯示在「設定 → 錄影與 OBS → OBS 輸出」。

---

- [路線圖與已知問題](roadmap.md)
- [使用教學](guide.md) · [專案首頁](../README.md)
