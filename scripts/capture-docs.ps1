# 更新 docs/images 的五張畫面截圖：以 -demo 模式啟動真實視窗，用 PrintWindow
# （PW_RENDERFULLCONTENT）擷取、裁掉標題列、縮到 1280 寬。
#
# 先建置 demo 執行檔（appVersion 會印在畫面上）：
#   cd backend
#   go build -ldflags "-X main.appVersion=$((Get-Content ..\VERSION -Raw).Trim())" `
#       -o ..\dist\MirrPane-demo\MirrPane.exe ./cmd/mirrpane
#
# 再從 repo 根目錄執行：
#   .\scripts\capture-docs.ps1
#
# Demo 模式不啟動 sidecar、不佔單一實例鎖，可與執行中的接收器並存；每次都用
# 全新的資料夾，避免殘留的 ui_prefs.json 讓 HUD 等狀態入鏡。
param(
    [string]$OutDir = '',
    [string]$Exe    = '',
    [string]$DataDir = ''
)

$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
if (-not $OutDir) { $OutDir = Join-Path $root 'docs\images' }
if (-not $Exe) { $Exe = Join-Path $root 'dist\MirrPane-demo\MirrPane.exe' }
if (-not $DataDir) { $DataDir = Join-Path $root 'dist\MirrPane-demo\data' }
if (-not (Test-Path -LiteralPath $Exe -PathType Leaf)) { throw "demo exe not found: $Exe (see the build command in this script's header)" }

Add-Type -AssemblyName System.Drawing
Add-Type @"
using System;
using System.Runtime.InteropServices;
public static class WinCap {
    [StructLayout(LayoutKind.Sequential)] public struct RECT { public int Left, Top, Right, Bottom; }
    [StructLayout(LayoutKind.Sequential)] public struct POINT { public int X, Y; }
    [DllImport("user32.dll")] public static extern bool GetWindowRect(IntPtr h, out RECT r);
    [DllImport("user32.dll")] public static extern bool GetClientRect(IntPtr h, out RECT r);
    [DllImport("user32.dll")] public static extern bool ClientToScreen(IntPtr h, ref POINT p);
    [DllImport("user32.dll")] public static extern bool PrintWindow(IntPtr h, IntPtr hdc, uint flags);
    [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr h);
    [DllImport("user32.dll")] public static extern bool ShowWindow(IntPtr h, int cmd);
    [DllImport("user32.dll")] public static extern bool SetProcessDPIAware();
    [DllImport("user32.dll")] public static extern bool SetCursorPos(int x, int y);
    [DllImport("user32.dll")] public static extern bool GetCursorPos(out POINT p);
}
"@
[WinCap]::SetProcessDPIAware() | Out-Null

if (Test-Path $DataDir) { Remove-Item -Recurse -Force $DataDir }
New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
New-Item -ItemType Directory -Force -Path $DataDir | Out-Null

# Park the pointer in a corner so no hover tooltip lands in a screenshot, and
# put it back when the run is over.
$savedCursor = New-Object WinCap+POINT
[WinCap]::GetCursorPos([ref]$savedCursor) | Out-Null
[WinCap]::SetCursorPos(2, 1198) | Out-Null

function Save-WindowPng([IntPtr]$hwnd, [string]$path) {
    $r = New-Object WinCap+RECT
    [WinCap]::GetWindowRect($hwnd, [ref]$r) | Out-Null
    $w = $r.Right - $r.Left; $h = $r.Bottom - $r.Top
    $bmp = New-Object System.Drawing.Bitmap($w, $h)
    $g = [System.Drawing.Graphics]::FromImage($bmp)
    $hdc = $g.GetHdc()
    [WinCap]::PrintWindow($hwnd, $hdc, 2) | Out-Null
    $g.ReleaseHdc($hdc); $g.Dispose()
    $bmp.Save($path, [System.Drawing.Imaging.ImageFormat]::Png)
    $bmp.Dispose()
    Write-Output "captured $path ($w x $h)"
}

# Crop-ClientPng trims the window frame, keeps the client area, and scales it
# to 1280 px wide for the documentation.
function Crop-ClientPng([IntPtr]$hwnd, [string]$src, [string]$dst) {
    $wr = New-Object WinCap+RECT
    [WinCap]::GetWindowRect($hwnd, [ref]$wr) | Out-Null
    $cr = New-Object WinCap+RECT
    [WinCap]::GetClientRect($hwnd, [ref]$cr) | Out-Null
    $origin = New-Object WinCap+POINT
    [WinCap]::ClientToScreen($hwnd, [ref]$origin) | Out-Null
    $offX = $origin.X - $wr.Left; $offY = $origin.Y - $wr.Top
    $cw = $cr.Right - $cr.Left; $ch = $cr.Bottom - $cr.Top
    $img = [System.Drawing.Image]::FromFile($src)
    $w = 1280; $h = [int][Math]::Round(1280.0 * $ch / $cw)
    $bmp = New-Object System.Drawing.Bitmap($w, $h)
    $g = [System.Drawing.Graphics]::FromImage($bmp)
    $g.InterpolationMode = [System.Drawing.Drawing2D.InterpolationMode]::HighQualityBicubic
    $g.PixelOffsetMode = [System.Drawing.Drawing2D.PixelOffsetMode]::HighQuality
    $srcRect = New-Object System.Drawing.Rectangle $offX, $offY, $cw, $ch
    $dstRect = New-Object System.Drawing.Rectangle 0, 0, $w, $h
    $g.DrawImage($img, $dstRect, $srcRect, [System.Drawing.GraphicsUnit]::Pixel)
    $g.Dispose(); $img.Dispose()
    $bmp.Save($dst, [System.Drawing.Imaging.ImageFormat]::Png)
    $bmp.Dispose()
    Write-Output "wrote $dst ($w x $h)"
}

$scenes = @(
    @{ Name = 'waiting';         Args = @('-demo', '-demo-waiting') },
    @{ Name = 'live';            Args = @('-demo') },
    @{ Name = 'settings';        Args = @('-demo', '-demo-waiting', '-demo-settings') },
    @{ Name = 'android-devices'; Args = @('-demo', '-demo-devices') },
    @{ Name = 'android-live';    Args = @('-demo', '-demo-android') }
)

try {
    foreach ($scene in $scenes) {
        $argList = @($scene.Args) + @('-install-dir', "`"$DataDir`"")
        $proc = Start-Process -FilePath $Exe -ArgumentList $argList -PassThru
        $hwnd = [IntPtr]::Zero
        for ($i = 0; $i -lt 40 -and $hwnd -eq [IntPtr]::Zero; $i++) {
            Start-Sleep -Milliseconds 250
            $proc.Refresh()
            if ($proc.HasExited) { throw "$($scene.Name): demo exited early" }
            $hwnd = $proc.MainWindowHandle
        }
        if ($hwnd -eq [IntPtr]::Zero) { throw "$($scene.Name): window not found" }
        [WinCap]::ShowWindow($hwnd, 9) | Out-Null
        [WinCap]::SetForegroundWindow($hwnd) | Out-Null
        # Let the first frames settle and the hover state clear, but stay well
        # inside the toolbar's auto-hide window.
        Start-Sleep -Milliseconds 900
        $raw = Join-Path $OutDir ("$($scene.Name)-raw.png")
        Save-WindowPng $hwnd $raw
        Crop-ClientPng $hwnd $raw (Join-Path $OutDir ("$($scene.Name).png"))
        Remove-Item -LiteralPath $raw
        Stop-Process -Id $proc.Id -Force
        Wait-Process -Id $proc.Id -ErrorAction SilentlyContinue
        Start-Sleep -Milliseconds 400
    }
}
finally {
    [WinCap]::SetCursorPos($savedCursor.X, $savedCursor.Y) | Out-Null
}
Write-Output "done"
