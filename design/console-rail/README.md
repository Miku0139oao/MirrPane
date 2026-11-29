# Console Rail — 已出貨的 UI 設計記錄

> 這個資料夾保存 0.7.0 採用的 UI 方向與設計依據，供日後改版比對；原型是純靜態 HTML，可直接用瀏覽器開啟。
>
> - `direction-a.html` — **方向 A：Console Rail（導軌控制台）**，0.7.0 採用的方向，Go 實作在 `backend/cmd/mirrpane/design.go` 與 `app.go`。
> - `direction-b.html`、`direction-c.html` — 同批評估但未採用的方向（Glacier Atelier、Broadcast Telemetry Deck）。
> - 以下為提案當時的完整 README：三方向比較、Token 規格與 mygo 對應筆記。

---
# MirrPane（鏡屏）UI 設計提案 Pass 3

> **建立基準**：延續現行 anti-slop taste pass 的核心原則（冷色深海軍藍基調、單一 `#38BDF8` 青藍強調色、禁止紫羅蘭漸層、禁止全置中英雄排版、嚴格圓角層級、`Segoe UI Variable` + `Cascadia Mono` 等寬數字 `tnum`、低資訊密度），在空間架構、版面張力、工具列型態與表面層次上推進為三套截然不同的高完成度方向。  
> **展示畫布**：每份 HTML 內含四個獨立 `1280 × 800` 固定畫布（等待畫面 / 即時畫面 / 設定一般分頁 / Android ADB 對話框），純靜態 HTML + 內聯 CSS，無任何外部字體、CDN 或 JS 相依。

---

## 三方向總覽比較

| 維度 | 方向 A：[Console Rail](./direction-a.html)（導軌控制台） | 方向 B：[Glacier Atelier](./direction-b.html)（冰川雙欄透視） | 方向 C：[Broadcast Telemetry Deck](./direction-c.html)（精密廣播監視台） |
|---|---|---|---|
| **空間系統** | `248px` 左側常駐機能導軌 + 右側留白主舞台 | 頂部漸淡橫線 + 開放式雙欄編輯網格（左無框大標／右獨立霜感指引卡） | `58px` 頂部校正列 + 雙對齊機架槽（左側三艙接收器／右側格線步驟矩陣） |
| **視覺重心** | 左側穩固頻道切換與端點摘要，右側聚焦單一接收卡與三欄水平步驟條 | `54px` 無外框「鏡屏」展示標題直接浮於冰青極光上，右側較淺霜層形成前後景深 | 零暈霧高解析度機架語彙，`2px` 青藍頂緣標記與 `1px` `Dividers` 表格槽 |
| **即時工具列型態** | 頂部置中**精簡膠囊**（不撐滿視窗全寬，釋放左右視訊邊角） | 頂部左右**雙角分離膠囊**（完整讓出手機中央動態島／狀態列區域） | **底部置中**監視器膠囊（上緣完全淨空，配矩形刻度推子） |
| **設定對話框語法** | 全高左側深色導軌（`Radius(8)` 左側色條指示，非藥丸） | 頂部四欄分段頁籤列（水平釋放表單寬度） | 頂欄＋左側索引＋`Dividers` 隔線表格槽群組 |
| **ADB 對話框表現** | 內凹端點列表 + 底部整合式無線偵錯槽 + 琥珀警告橫條 | 浮動通透裝置卡 + 雙欄無線配對區 | 單一 `Dividers` 裝置矩陣 + 左側 `3px` 琥珀警告線標 |

---

## 方向 A：Console Rail · 導軌控制台

### 設計論述（Rationale）
- **優化目標**：消除等待畫面中「品牌識別、網路狀態與跨模式入口彼此漂浮」的鬆散感，透過 `248px` 左側常駐導軌將頻道切換（AirPlay / Android ADB）、當前 IP 摘要與維護捷徑集中錨定，使主舞台只需承載最純粹的「鏡屏」名稱、複製端點與水平三步驟引導。
- **獨特之處**：(1) 即時畫面放棄貼滿左右兩側的全寬長條，改採**頂部置中精簡膠囊**（約 `790px` 寬），顯著減少對橫向與直向鏡像邊角的遮擋；(2) 等待、設定與導軌全面維持一致的「左側欄 + 右側留白畫布」空間文法，頁籤採用 `8px` 圓角配左側 `3px` 青藍豎條，徹底貫徹「藥丸形狀僅限狀態晶片與即時工具列膠囊」的紀律。
- **潛在風險**：在 `640 × 420` 緊湊視窗下無法容納 `248px` 固定導軌，需在實作階段於 `availW < 920` 自動收合導軌並退回頂部識別列＋單欄卡片；此外，左側導軌中的 `192.168.1.42:7000` 摘要與右側主卡會同時出現位址資訊，實作時應控制導軌文字字級保持安靜以免搶走右側主焦點。

### Token 規格表

| 類別 | Token / Role | 數值 | 用途 |
|---|---|---|---|
| **色彩** | `colGround` | `#060A12` | 左側機能導軌、設定側欄底色 |
| | `colStage` | `#090F1D` | 主畫布底色（疊加左上 `#0E7490` 20% 與右下 `#0284C7` 11% 冷青光暈） |
| | `colSurface` | `rgba(15, 24, 43, 0.88)`（實色 `#0F182B`） | 接收器主卡、設定與 ADB 對話框本體 |
| | `colSurfaceHi` | `#172540` | 控制項 Hover / 選中狀態 |
| | `colWell` | `#050810` | 端點位址槽、輸入框、USB 裝置列、無線偵錯底槽 |
| | `colBorder` / `colHairline` | `rgba(148,163,184,0.18)` / `0.11` | 卡片外框 / 水平與垂直結構分割線 |
| | `colRim` | `rgba(186, 230, 253, 0.16)` | `InsetShadow` 頂緣冷白高光 |
| | `colInk` / `colSecondary` / `colMuted` / `colFaint` | `#F8FAFC` / `#CBD5E1` / `#8B9BB4` / `#64748B` | 主文字 / 步驟描述 / 副標 / 眉標與版本字 |
| | `colAccent` / `colAccentHov` / `colAccentInk` | `#38BDF8` / `#60A5FA` / `#041625` | 單一青藍強調、主要 CTA 漸層、深藍反白字 |
| | `colOK` / `colWarn` / `colDanger` | `#34D399` / `#FBBF24` / `#FB7185` | 連線狀態燈、ADB 找不到警示、危險動作 |
| **字體** | Display / UI | `"Segoe UI Variable Display"` / `"Segoe UI Variable Text"` | 接收名稱 `40px` (700)、品牌 `19px` (700)、對話框標題 `16.5px` (700)、正文 `13px` (500)、說明 `12.5px` (400)、眉標 `10.5px` (+1.4–1.5px 字距) |
| | Mono | `"Cascadia Mono"` (`FontFeatures("tnum")`) | 位址 `16.5px` (600)、規格 `12.5px`、工具列幀率 `11px` |
| **圓角** | Scale | `6` / `8` / `10` / `12` / `18` / `20` / `999` | 步驟序號 (`6`)、圖示鈕與導軌頁籤 (`8`)、按鈕與輸入框 (`10`)、端點槽與步驟框 (`12`)、主卡 (`18`)、Modal (`20`)、僅狀態晶片與即時膠囊 (`999`) |
| **間距** | Grid | 導軌 `248px`、主區內距 `24/48/40/56px`、卡內距 `26/28px`、元件間距 `10–22px` | 嚴格保持寬裕留白 |

### `mygo` 實作對應筆記
- **左側導軌與主舞台**：`ui.Row(c).Fill()` 內含固定寬度 `ui.Column(c).Width(248).Background(colGround).BorderWidth(0, 1, 0, 0).BorderColor(colHairline)` 與右側 `ui.Column(c).Grow(1)`；選中導軌項的左側青藍條可用固定 `ui.Box(c).Width(3).Height(18).Radius(2).Background(colAccent)` 置於 `Row` 最前端達成。
- **三欄水平步驟條**：使用 `ui.Row(c).FillWidth().Dividers(1, colHairline).Border(1, colHairline).Radius(12)`，三個子欄各自 `.Grow(1).Padding(14, 16)`，不需手刻中間線。
- **頂部置中膠囊工具列**：在 `buildLiveTopBar` 中將外層改為 `ui.Column(c).Absolute().Top(14).Left(0).Right(0).AlignItems(ui.Center)`，內部工具列取消 `.FillWidth()`，改設 `.Radius(999).Padding(6, 12)`，讓它自動收合為置中精簡膠囊。

---

## 方向 B：Glacier Atelier · 冰川雙欄透視

### 設計論述（Rationale）
- **優化目標**：改善單張大卡在深色背景中顯得封閉厚重的問題，解放「鏡屏」大標題的外框限制，同時解決單一橫跨頂端工具列在鏡像 iPhone 時容易遮蔽動態島（Dynamic Island）與狀態列時間的實際使用痛點。
- **獨特之處**：(1) **兩層景深光學玻璃**：左側「鏡屏」以 `54px` 開放排版直接坐落於無紫偏的冰青極光畫布上，僅將 IP 與複製鈕收進單一精緻槽；右側則是一張明顯更透亮（`rgba(21,35,62,0.56)`）的獨立霜感引導紙張，靠垂直連結線串起三步驟；(2) **雙角分離膠囊工具列**：即時畫面頂端拆為左上來源膠囊與右上控制膠囊，中央自動留出約 `320px` 淨空；(3) **設定對話框改採頂部分段頁籤**，解放小視窗內的水平表單寬度。
- **潛在風險**：右欄霜感紙張與開放式大標在 `1280 × 800` 下比例極佳，但視窗縮窄至 `< 920px` 時必須摺疊為單欄並縮小標題至 `34px`；雙角膠囊在極窄視窗（`< 760px`）若不啟用「更多」折疊選單可能彼此靠近碰撞，實作時必須保留現行 `compact` 分支（收斂次要按鈕進 `moreBtn`）。

### Token 規格表

| 類別 | Token / Role | 數值 | 用途 |
|---|---|---|---|
| **色彩** | `colGround` | `#050912` | 極夜淵海底色（疊加左上 `#0E7490` 34% 與右下 `#0284C7` 18% 冰青方向光） |
| | `colSurface` | `rgba(14, 23, 42, 0.74)` | 端點玻璃塢、設定與 ADB 玻璃面板 |
| | `colSurfaceFrost` | `rgba(21, 35, 62, 0.56)` | 右側獨立霜感步驟紙張（視覺層次高於左側底面） |
| | `colWell` | `rgba(6, 11, 22, 0.80)` | 頂部分段頁籤軌道、輸入框與裝置卡片槽 |
| | `colBorder` / `colHairline` | `rgba(186,230,253,0.16)` / `rgba(148,163,184,0.12)` | 冰晶感外框 / 內部分隔線 |
| | `colRim` | `rgba(224, 242, 254, 0.24)` | 頂緣銳利冷光 `InsetShadow` |
| | `colInk` / `colSecondary` / `colMuted` / `colFaint` | `#F8FAFC` / `#CBD5E1` / `#94A3B8` / `#7A8DA8` | 階層文字色 |
| | `colAccent` / `colAccentBright` / `colAccentInk` | `#38BDF8` / `#7DD3FC` / `#031524` | 強調青藍、冰青高光與漸層 CTA |
| | `colOK` / `colWarn` / `colDanger` | `#34D399` / `#FBBF24` / `#FB7185` | 語意狀態燈 |
| **字體** | Display / UI | `"Segoe UI Variable Display"` / `"Segoe UI Variable Text"` | 主標 `54px` (600, `-1px`)、品牌 `20px` (700)、Modal 標 `18px` (600)、設定標題 `13.5px` (500)、步驟 `13.5px` (400)、眉標 `10–11px` (+1.5–1.7px) |
| | Mono | `"Cascadia Mono"` (`FontFeatures("tnum")`) | 位址 `18px` (600)、規格 `13px`、膠囊參數 `11px` |
| **圓角** | Scale | `6` / `8` / `10` / `12` / `18` / `20` / `999` | 標籤 (`6`)、步驟磚與頁籤 (`8`)、按鈕輸入 (`10`)、裝置卡與軌道 (`12`)、端點塢與指引紙 (`18`)、Modal (`20`)、狀態晶片與雙分離膠囊 (`999`) |
| **間距** | Grid | 頂欄內距 `24/42/18px`、雙欄 `1.3fr : 0.9fr`（`gap: 54px`）、紙張內距 `28/30px` | 強調呼吸感與字級對比 |

### `mygo` 實作對應筆記
- **漸淡頁首分隔線**：`mygo` 的 `Dividers` 僅接受單一實色；頂欄下方漸淡光線應以 `ui.Box(c).FillWidth().Height(1).LinearGradient(ui.LinearGradient{From: ui.RGBA(186,230,253,0.22), To: ui.Transparent, Angle: 90})` 繪製。
- **雙角分離膠囊**：在 `buildLiveTopBar` 中使用 `ui.Row(c).FillWidth().AlignItems(ui.Center)` 包住兩個各自設定 `Material(glass.Glass{Style: glass.Regular, Tint: ui.RGBA(7,12,24,0.84)}).Radius(999)` 的子 `ui.Row`，中間放入 `ui.Spacer(c)`，即可原汁原味清出頂端中央空間（記得在兩個子膠囊上各自累加判斷 `Hovered() || FocusWithin()` 以維持自動隱藏計時暫停）。
- **垂直步驟連結線**：兩數字方磚間的細垂直線在 `mygo` 可透過將文字與序號拆開，或於數字槽下方置入 `ui.Box(c).Width(1).Height(18).Background(ui.RGBA(125,211,252,0.22))` 精準對齊，不需絕對定位偽元素。

---

## 方向 C：Broadcast Telemetry Deck · 精密廣播監視台

### 設計論述（Rationale）
- **優化目標**：回應偏向專業硬體／副螢幕監視情境的使用者偏好——去除大面積瀰漫模糊光暈，改以精準的結構格線、分艙式機架容器與極高的數據可讀性，建立「隨時待機的廣播訊號接收器」專業感。
- **獨特之處**：(1) **三艙分層機架**：頂部納入 `58px` 校正待機列；左下主機架垂直切成「識別與規格艙 / 內凹端點槽 / 動作工具塢」，右下則是用 `Dividers` 精確切割的三格連線矩陣；(2) **底部置中監視膠囊**：把即時工具列移至視窗底部中央（`bottom: 16px`），不僅完全避開上方畫面內容，更符合桌機播放器與導播監視器的操作直覺；(3) **表格化設定與 ADB 列表**：以帶 `1px` 內部分隔線的單一外框取代零散小卡，掃讀效率最高。
- **潛在風險**：`1px` 結構框線與高對比分割線若應用過多容易顯得冷硬，需透過保留右側與底部留白、以及維持 `18px` / `20px` 外圓角與 `8/10px` 內控制項圓角來維持軟體溫潤度；此外底部工具列在鏡像直式手機全螢幕瀏覽底部導覽列時可能產生重疊，建議提供自動隱藏（既有 `BarHideSeconds` 已原生支援）並於滑鼠移開時收起。

### Token 規格表

| 類別 | Token / Role | 數值 | 用途 |
|---|---|---|---|
| **色彩** | `colGround` | `#070B14` | 監視台機殼底色 |
| | `colBay` | `#0A101D` | 頂列、步驟矩陣與設定群組槽底色 |
| | `colSurface` | `#0F1729` | 霧面海軍藍主機架與 Modal 本體 |
| | `colSurfaceHi` | `#16223B` | 次要按鈕、選中索引與 Hover |
| | `colWell` | `#060A12` | 深層端點槽、數據讀取盒與無線輸入外槽 |
| | `colBorder` / `colHairline` | `rgba(148,163,184,0.24)` / `0.14` | 機架結構外框 / `Dividers` 隔線 |
| | `colRim` | `rgba(186, 230, 253, 0.14)` | 細微頂緣倒角高光 |
| | `colInk` / `colSecondary` / `colMuted` / `colFaint` | `#F8FAFC` / `#CBD5E1` / `#94A3B8` / `#6C7E99` | 階梯文字對比 |
| | `colAccent` / `colAccentSoft` / `colAccentInk` | `#38BDF8` / `rgba(56,189,248,0.12)` / `#041625` | 遙測青藍、步驟標籤底、實心按鈕字 |
| | `colOK` / `colWarn` / `colDanger` | `#34D399` / `#FBBF24` / `#FB7185` | Tally 訊號燈、左線警示條、斷線色 |
| **字體** | Display / UI | `"Segoe UI Variable Display"` / `"Segoe UI Variable Text"` | 主機名 `36px` (700)、頂列 `17px` (700)、Modal 標 `16.5px` (700)、列標籤 `13px` (500)、補充 `11px` |
| | Mono | `"Cascadia Mono"` (`FontFeatures("tnum")`) | 位址 `18px` (600)、規格堆疊 `13px`、步驟與狀態碼 `10.5–11px` |
| **圓角** | Scale | `6` / `8` / `10` / `12` / `18` / `20` / `999` | 序號標與參數小盒 (`6`)、圖示鈕與索引 (`8`)、按鈕輸入 (`10`)、表格群組 (`12`)、機架卡 (`18`)、Modal (`20`)、狀態晶片與底部膠囊 (`999`) |
| **間距** | Grid | 頂列 `58px`、雙機架 `604px + 368px`（`gap: 32px`）、工作區上距 `68px` 左距 `56px` | 精準左對齊、低密度不擁擠 |

### `mygo` 實作對應筆記
- **機架單邊頂線與 `Dividers` 表格槽**：`receiver-bay` 的 `2px` 青藍頂條與 `caution-strip` 的 `3px` 左側琥珀警示線，在 `mygo` 需注意：**`BorderWidth(t, r, b, l)` 與 `BorderColor(c)` 全框僅共用同一顏色**（見 `ui/element.go:1728–1735`），無法在同一元素上同時畫「三邊細灰框 + 頂邊粗青藍框」。實作做法為：外層用 `Border(1, colBorder).Clip()`，內部最頂端放一個 `ui.Box(c).FillWidth().Height(2).Background(colAccent)`（左線條則放 `Width(3)` 豎條或直接於外層包一層 `BorderWidth(2, 0, 0, 0)`）。三艙分層與設定表格槽則直接使用 `.Dividers(1, colHairline)` 搭配 `.Gap(1)` 即可零額外節點完成。
- **底部置中監視膠囊**：在 `buildLiveScreen` 中將工具列掛在 `ui.Column(c).Absolute().Bottom(16).Left(0).Right(0).AlignItems(ui.Center).ZIndex(60)`；同時別忘了同步更新 `buildHudOverlay` 的底部邊距避讓（當 HUD 位於 `bottomLeft` / `bottomRight` 或窄視窗時，預留 `74px` 底部空間而非頂部空間）。
- **矩形音量推子（Notched Fader Cap）**：現行 `ui.Slider` 固定繪製圓形滑塊，若要實現方向 C 的 `10×15px` 矩形推子頭，需改用 `ui.SliderBase(c, &vol, 0, 1)` 並自訂內部軌道與滑塊元素。

---

## `mygo` 實作限制與必填調適清單（對照本機 `v0.10.1` 原始碼實測）

經過直接檢視本專案使用的 `github.com/egoist/mygo`（`ui/material.go`、`ui/paint.go`、`ui/element.go`、`plugins/glass/glass.go`）與現有 `design.go` / `app.go`，實作任一方向時應特別注意以下五項平台能力邊界：

1. **【重要修正】`Material(...)` 會覆蓋 `Background(...)`**：  
   `ui/material.go:37` 設定 `e.material, e.fill = m, fillMaterial`，而 `ui/paint.go:696` 在 `fillMaterial` 分支中不會再繪製 `e.bg`。這也是目前截圖 `11-hud.png` 中工具列與 HUD 變成完全無暗色底透光（導致橘底吃字）的根本原因。  
   → **調適做法**：凡是需要在視訊／複雜背景上呈現霧面深色半透明玻璃（三方向的即時工具列膠囊、方向 B 的霜感卡片、HUD），應改用 `Material(glass.Glass{Style: glass.Regular, Tint: colGlass})`（由著色器同時完成模糊與深色著色），或於外層 `Material(glass.Blur{Radius: 20})` 內嵌一層 `ui.Box(c).Fill().Background(colGlass)`。
2. **單邊不同色外框限制**：  
   `Element.BorderWidth(v ...float32)` 支援四邊不同寬度，但 `Element.BorderColor(c)` 僅支援單色，且圓角在四邊不等寬外框下的弧度不如同寬圓角自然。  
   → **調適做法**：單邊強調色條（方向 A 的作用中豎條、方向 C 的頂條／左線警示條）建議於容器 `.Clip()` 內用 `2–3px` `ui.Box` 繪製，或維持統一 `1px` `Border` 以保留完美的 `continuousCorners` 連續圓角。
3. **`Dividers` 僅支援實色、不支援漸層淡出**：  
   方向 B 頁首下方的漸淡分隔線（`linear-gradient` 向右淡出至透明）無法直接用 `Dividers` 達成，需改為 `ui.Box(c).FillWidth().Height(1).LinearGradient(...)`。
4. **原生控制項（`Switch` / `Slider` / `TextInput`）的外觀客製邊界**：  
   `ui.Switch` 內建撥鈕固定繪製純白圓點、`ui.Slider` 軌道與圓形鈕尺寸固定；若要還原三方向中帶細框的軌道或方向 C 的矩形推子頭，需切換至 `ui.SwitchBase` 與 `ui.SliderBase` 自繪子節點。
5. **Windows 10 字體回退與模糊效能**：  
   `Segoe UI Variable Display / Text` 僅內建於 Windows 11；所有 `.Font(...)` 呼叫務必傳入 `"Segoe UI Variable Display, Microsoft JhengHei UI"` 與 `"Segoe UI Variable Text, Microsoft JhengHei UI"`（等寬傳 `"Cascadia Mono, Consolas"`）。另外 `glass.Glass` / `Blur` 在 60fps 視訊上執行即時背景取樣高斯模糊，建議僅用於即時懸浮膠囊與 HUD，靜態等待畫面維持 `Background` + `RadialGradient` + `InsetShadow` 以兼顧零額外 GPU 負擔。
