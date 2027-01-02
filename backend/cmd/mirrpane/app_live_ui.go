package main

import (
	"bytes"
	"fmt"
	"image"
	"path/filepath"
	"time"

	"github.com/egoist/mygo/ui"
)

// presentFrame polls the latest decoded frame on the UI thread and updates UI
// presentation FPS. Called from the video surface's Draw callback so frame
// pacing uses Painter.AnimationFrame without rebuilding the view tree.
func (a *mirrpaneApp) presentFrame(now time.Time) bool {
	if a.closed.Load() {
		return false
	}
	if a.fpsStart.IsZero() {
		a.fpsStart = now
	}
	prevW, prevH := a.bitmap.Size()
	adopted := false
	if a.frameSrc != nil && a.adoptFrame() {
		a.fpsFrames++
		a.lastNewFrame = now
		adopted = true
	}
	if elapsed := now.Sub(a.fpsStart); elapsed >= time.Second {
		a.uiFPS = float64(a.fpsFrames) / elapsed.Seconds()
		a.fpsFrames, a.fpsStart = 0, now
	}
	if bw, bh := a.bitmap.Size(); (bw != prevW || bh != prevH) && a.win != nil && !a.win.IsDestroyed() {
		if st := a.snap.State; st == nil || st.Width <= 0 || st.Height <= 0 {
			a.win.Invalidate()
		}
	}
	return adopted
}

// adoptFrame takes the newest picture from the frame source and presents it.
// NV12 pictures are preferred: the sidecar's normal output is NV12 planes,
// which the GPU converts while sampling. RGBA pictures (demo, synthetic and
// test sources, or an older producer) go through presentVideoFrame.
func (a *mirrpaneApp) adoptFrame() bool {
	if nv, ok := a.frameSrc.(NV12FrameSource); ok {
		if f, ok := nv.LatestNV12(); ok && f != nil {
			a.presentVideoNV12(f)
			a.notePictureOrientation(f.Width, f.Height)
			return true
		}
	}
	if img, ok := a.frameSrc.Latest(); ok && img != nil {
		a.presentVideoFrame(img)
		a.notePictureOrientation(img.Rect.Dx(), img.Rect.Dy())
		return true
	}
	return false
}

func (a *mirrpaneApp) rotateRight() {
	a.quarterTurns = (a.quarterTurns + 1) % 4
	a.pendingToast = fmt.Sprintf(tr("畫面旋轉 %d°"), a.quarterTurns*90)
	// A resting picture (a static Android screen or a paused sender) sends no
	// new frame, so adapt the window's proportions here instead of waiting
	// for the next adopted frame.
	if (a.videoPicture != nil || a.videoYUV != nil) && a.bitmap != nil {
		if w, h := a.bitmap.Size(); w > 0 && h > 0 {
			a.notePictureOrientation(w, h)
		}
	}
}

func (a *mirrpaneApp) toggleFlip() {
	next := a.prefs
	next.FlipHorizontal = !next.FlipHorizontal
	a.savePrefs(next)
	if next.FlipHorizontal {
		a.pendingToast = tr("已開啟水平鏡像翻轉")
	} else {
		a.pendingToast = tr("已關閉水平鏡像翻轉")
	}
}

func (a *mirrpaneApp) toggleFill() {
	next := a.prefs
	next.FillViewport = !next.FillViewport
	a.savePrefs(next)
	if next.FillViewport {
		a.pendingToast = tr("縮放模式：填滿視窗")
	} else {
		a.pendingToast = tr("縮放模式：完整比例")
	}
}

func (a *mirrpaneApp) toggleHud() {
	next := a.prefs
	next.ShowHud = !next.ShowHud
	a.savePrefs(next)
}

func (a *mirrpaneApp) toggleMute() {
	next := a.prefs
	next.Muted = !next.Muted
	a.savePrefs(next)
	if next.Muted {
		a.pendingToast = tr("已靜音")
	} else {
		a.pendingToast = tr("已恢復聲音")
	}
}

// barShown reports whether the live top bar is on screen. It is shared by the
// bar and the HUD so the HUD's top offset cannot disagree with the bar.
func (a *mirrpaneApp) barShown(interrupted bool) bool {
	if interrupted {
		// The interrupted card carries every action the bar would offer, and
		// its full-window backdrop would dim the bar into unclickable ghosts.
		return false
	}
	return a.barVisible || a.displayMenuOpen || a.moreMenuOpen
}

// liveBarPeekZone is how far from the top of the window the pointer reveals a
// manually hidden toolbar, in DIPs. It covers the toolbar's own resting place
// (Top(14) plus its height), so arriving at the top edge lands on the bar.
const liveBarPeekZone = 40

// hideLiveBar hides the toolbar at the user's request. Unlike an auto-hidden
// bar it stays hidden while the pointer moves over the picture; it returns on
// the B shortcut, on F10, at the top edge of the window, on a click of an
// AirPlay picture, or when the next session starts.
func (a *mirrpaneApp) hideLiveBar() {
	a.barVisible = false
	a.barLocked = true
	a.displayMenuOpen, a.moreMenuOpen = false, false
}

// showLiveBar reveals the toolbar, cancelling a manual hide, and restarts the
// auto-hide clock. It is called from snapshot delivery and key handlers, not
// from a build, so the clock restarts at zero and the next frame that draws
// the bar starts it on the frame clock (Context.Now).
func (a *mirrpaneApp) showLiveBar() {
	a.barVisible = true
	a.barLocked = false
	a.barLastMove = time.Time{}
}

// toggleLiveBar hides the live toolbar when it is on screen and reveals it
// when it is not (the B shortcut).
func (a *mirrpaneApp) toggleLiveBar() {
	if a.barVisible {
		a.hideLiveBar()
		return
	}
	a.showLiveBar()
}

// audioArtworkTile draws the cover the sender announced, or a quiet music tile
// when it sent none.
func (a *mirrpaneApp) audioArtworkTile(c *ui.Context, size float32) {
	ui.Box(c).Width(size).Height(size).Radius(radiusMenu).
		Background(colWell).Border(1, colHairline).Clip().Shrink(0).Children(func() {
		if a.nowArtwork != nil {
			ui.Image(c, a.nowArtwork).FillWidth().FillHeight()
			return
		}
		ui.Box(c).Fill().Center().Children(func() {
			ui.Icon(c, icons.music).Width(30).Height(30).TextColor(colAccentText)
		})
	})
}

// maxArtworkPixels bounds the cover a sender may announce. The bytes are
// untrusted and only the RTSP body size is capped, so a short file can still
// declare a huge picture and make the decoder allocate gigabytes.
const maxArtworkPixels = 16 << 20

// artworkRetryPause is how long a failed cover waits before it is fetched
// again while its id stays current.
const artworkRetryPause = 10 * time.Second

// artworkMaxAttempts bounds how many times one cover id is fetched before it
// is given up on; a new id starts fresh.
const artworkMaxAttempts = 3

// decodeArtwork decodes a sender-supplied cover defensively: the declared
// size is checked from the header before any pixel buffer exists, and a
// decoder panic is treated as a failed cover rather than crashing the app.
func decodeArtwork(data []byte) (src ui.ImageSource) {
	defer func() {
		if recover() != nil {
			src = nil
		}
	}()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > 1<<16 || cfg.Height > 1<<16 ||
		int64(cfg.Width)*int64(cfg.Height) > maxArtworkPixels {
		return nil
	}
	b, err := ui.DecodeBitmapScaled(data, 512)
	if err != nil {
		return nil
	}
	return b
}

// syncNowArtwork follows the announced ArtworkID: a new id downloads the
// picture on a worker and installs it on the UI thread; a session without a
// track releases the picture. A failed id is remembered while it stays
// current — so a receiver that holds no artwork or fails the artwork call
// does not turn every poll into another download attempt — but it is retried
// after a pause and again whenever the id changes, so a transient error never
// blacklists the cover for good.
func (a *mirrpaneApp) syncNowArtwork(snap Snapshot) {
	id := ""
	if snap.State != nil && snap.State.NowPlaying != nil {
		id = snap.State.NowPlaying.ArtworkID
	}
	if id != a.nowArtworkLast {
		a.nowArtworkLast = id
		a.nowArtworkAttempts = 0
		a.nowArtworkRetry = time.Time{}
	}
	if id == "" {
		a.nowArtwork, a.nowArtworkID, a.nowArtworkLoad = nil, "", ""
		return
	}
	if a.demo || a.closed.Load() || id == a.nowArtworkID || id == a.nowArtworkLoad {
		return
	}
	if a.nowArtworkAttempts >= artworkMaxAttempts || time.Now().Before(a.nowArtworkRetry) {
		return
	}
	delay := a.artworkRetryDelay
	if delay <= 0 {
		delay = artworkRetryPause
	}
	// A cover still on screen belongs to a different track: drop it rather
	// than showing it beside the new title while this one loads.
	a.nowArtwork, a.nowArtworkID = nil, ""
	a.nowArtworkLoad = id
	a.nowArtworkSeq++
	seq := a.nowArtworkSeq
	go func() {
		data, err := a.sidecar.FetchArtwork()
		if a.closed.Load() {
			return
		}
		var src ui.ImageSource
		if err == nil && len(data) > 0 {
			src = decodeArtwork(data)
		}
		a.dispatchUI(func() {
			if a.closed.Load() || a.nowArtworkLoad != id || a.nowArtworkSeq != seq || a.nowArtworkLast != id {
				return // a newer load already superseded this one
			}
			a.nowArtworkLoad = ""
			if src == nil {
				a.nowArtworkAttempts++
				a.nowArtworkRetry = time.Now().Add(delay)
				if a.nowArtworkAttempts < artworkMaxAttempts {
					// No snapshot diff re-runs syncNowArtwork while the id stays
					// current, so the retry schedules itself. The timer fires on
					// its own goroutine and hops to the UI thread.
					time.AfterFunc(delay, func() {
						if a.closed.Load() {
							return
						}
						a.dispatchUI(func() {
							if !a.closed.Load() && a.nowArtworkLast == id && a.nowArtworkLoad == "" &&
								a.nowArtworkID != id && a.nowArtworkSeq == seq {
								a.syncNowArtwork(a.snap)
							}
						})
					})
				}
				if win := a.uiWindow(); win != nil && !win.IsDestroyed() {
					win.Invalidate() // show the placeholder beside the new title
				}
				return
			}
			a.nowArtwork, a.nowArtworkID = src, id
			if win := a.uiWindow(); win != nil && !win.IsDestroyed() {
				win.Invalidate()
			}
		})
	}()
}

// androidStillFPS is the frame rate below which the live bar calls an Android
// picture still: scrcpy sends frames only when the phone's screen changes, so
// a resting screen reports one or two frames a second where AirPlay would
// report its stream rate. Above it the number is real motion on the phone.
const androidStillFPS = 5

// Fixed chrome widths of the Android live capsule, used to choose its layout
// from the real content (buildLiveTopBar) and checked by
// TestAndroidBarFoldsNavFromContent.
const (
	// barMetaGap keeps the meta line off the rule that follows it, matching
	// the space the icon buttons leave on the rule's other side.
	barMetaGap = float32(6)
	// barRestWideAndroid is everything in the wide capsule besides the sender,
	// the "·" separator and the meta line: row padding 25, status lamp 14,
	// five rules 35, fourteen 30-DIP icon buttons 420 (five navigation
	// controls, recording, mute, snapshot, pin, full screen, logs, settings,
	// hide and disconnect), volume slider 70, display caret 46, twenty-four
	// 1-DIP gaps 24, border 2, and barMetaGap after the meta line.
	barRestWideAndroid = 636 + barMetaGap
	// barRestNarrowAndroid is the same with the five navigation buttons and
	// their rule folded into More, the wider 7-DIP icon padding and the
	// 72-DIP slider: padding 25, lamp 14, four rules 28, nine 32-DIP buttons
	// 288, slider 76, display caret 48, eighteen gaps 18, border 2, barMetaGap.
	barRestNarrowAndroid = 499 + barMetaGap
)

func (a *mirrpaneApp) buildLiveScreen(c *ui.Context, interrupted bool) {
	st := a.snap.State
	if st == nil {
		s := defaultReceiverState()
		st = &s
	}
	media := audioOnly(st)
	if interrupted {
		// The interrupted card carries its own actions and no toolbar; drop a
		// focus request that a live frame queued but never consumed.
		a.focusLiveBar = false
	}
	canvasBg := ui.RGB(0, 0, 0)
	if media && !interrupted {
		canvasBg = colGround
	}
	box := ui.Box(c).Fill().Background(canvasBg)
	// The content size as this frame built it: event handlers run after the
	// frame, when the build context reports 0×0, and the window's page area
	// includes the inspector pane development builds show beside the app.
	a.viewW, a.viewH = c.Size()
	// Pointer activity reveals the toolbar, and a double click toggles fullscreen.
	// The handler sits on the video surface, not this box: mygo offers a press
	// to the innermost handler before any child control, so a handler here
	// would take the presses meant for the toolbar drawn over the picture.
	android := a.androidLive()
	// Files dropped on the live Android picture go to the phone's Download
	// folder. Only the unobstructed Android screen takes drops; AirPlay
	// screens and open panels leave them alone.
	dropReady := android && !interrupted && !a.showSettings && !a.showLogs && !a.showAndroid && !a.showAndroidText && !a.displayMenuOpen && !a.moreMenuOpen
	dropOver := false
	if dropReady {
		if paths := box.DroppedFiles(); len(paths) > 0 {
			a.handleAndroidDroppedFiles(paths)
		}
		dropOver = box.FileDragOver()
	}
	handleInput := func(ev ui.InputEvent) bool {
		switch ev.Kind {
		case ui.InputPointerMove, ui.InputPointerDown:
			a.barLastMove = c.Now()
			if !a.barVisible {
				reveal := !a.barLocked
				if a.barLocked {
					// A manually hidden bar ignores ordinary pointer movement:
					// it returns at the top edge (hovering there, not mid-drag
					// on Android) or on a click of an AirPlay picture.
					if ev.Kind == ui.InputPointerMove && ev.Y <= liveBarPeekZone && !(android && a.androidPointer) {
						reveal = true
					}
					if ev.Kind == ui.InputPointerDown && !android {
						reveal = true
					}
				}
				if reveal {
					a.barVisible = true
					a.barLocked = false
					a.barHovered = false
					if a.win != nil && !a.win.IsDestroyed() {
						a.win.Invalidate()
					}
				}
			}
			// A double click on an Android picture would send two taps to the
			// phone, so fullscreen keeps to F11 there.
			if !android && ev.Kind == ui.InputPointerDown && ev.Clicks >= 2 && !a.barHovered {
				a.toggleFullScreen()
			}
		}
		// Lift the phone's finger with the mouse's button even when this frame
		// went to a panel opened mid-press, or the Android session gave way to
		// AirPlay: mygo delivers the release only to the handler that took the
		// down, so the up must not be dropped by the guard below. Releases of
		// other buttons leave the press, and the phone's finger, held.
		if ev.Kind == ui.InputPointerUp && a.androidPointer && (ev.Button == 0 || ev.Canceled) {
			a.androidPointerEvent(ev, c)
			return true
		}
		if !android || a.showSettings || a.showLogs || a.showAndroid || a.showAndroidText || a.displayMenuOpen || a.moreMenuOpen {
			return false
		}
		switch ev.Kind {
		case ui.InputPointerDown:
			if ev.Button == 0 {
				a.androidPointerEvent(ev, c)
				// Take the press: mygo delivers the release only to the
				// handler that took the down, and the phone's finger must
				// lift when the mouse does.
				return true
			}
		case ui.InputPointerMove:
			if a.androidPointer {
				a.androidPointerEvent(ev, c)
				// mygo delivers moves to the press taker regardless of the
				// return value; returning true would rebuild the whole view
				// for every move during an Android drag.
				return false
			}
		case ui.InputScroll:
			a.androidScrollEvent(ev, c)
			// Like a drag move, a scroll is forwarded without asking mygo
			// to rebuild the whole view: the live picture paints itself and
			// no ancestor here is a scroll container, so nothing else needs
			// the event.
			return false
		}
		return false
	}
	box.Children(func() {
		// A persistent status region keeps the session accessible when the
		// toolbar auto-hides; the visible overlay disappears, but the screen
		// reader still hears sender, resolution and frame rate changes.
		ui.Box(c.Key("live-status")).Role(ui.RoleStatus).Label(liveStatusSummary(st, interrupted)).
			Absolute().Top(0).Left(0).Width(1).Height(1).Opacity(0).IgnoreInput(true)
		if media && !interrupted {
			ui.Box(c).Fill().HandleInput(handleInput)
		} else {
			a.buildVideoSurface(c, !interrupted).HandleInput(handleInput)
		}

		// Overlay top bar. ZIndex keeps the bar above the GPU-composited video
		// picture, which this mygo version paints over later siblings otherwise.
		showBar := a.barShown(interrupted)
		if !showBar {
			a.barHovered, a.barFocused = false, false
			a.barKeyboardHold = false
		}
		if showBar {
			ui.Column(c).Absolute().Top(14).Left(14).Right(14).AlignItems(ui.Center).
				ZIndex(60).PassThrough().Children(func() {
				a.buildLiveTopBar(c, st, interrupted)
			})
		}

		// Hide the toolbar once the pointer has rested outside it for
		// BarHideSeconds. The decision follows the bar's build, so the hover
		// and focus it reports this frame — not last frame's — keep the bar up
		// when the pointer arrives at the deadline. The bar leaves on the next
		// frame, requested with After so no frame loop runs while it rests.
		if !interrupted && showBar && a.barVisible && a.prefs.BarHideSeconds > 0 &&
			!a.barHovered && !a.barFocused && !a.displayMenuOpen && !a.moreMenuOpen {
			hideDur := time.Duration(a.prefs.BarHideSeconds) * time.Second
			last := a.barLastMove
			if last.IsZero() {
				last = c.Now()
				a.barLastMove = last
			}
			if rem := hideDur - c.Now().Sub(last); rem > 0 {
				c.After(rem + time.Millisecond)
			} else {
				a.barVisible = false
				c.After(time.Millisecond)
			}
		}

		// Audio-only sessions have no picture. When the sender announced the
		// playing track, show it like a record sleeve; otherwise say plainly
		// that only sound is arriving.
		if !interrupted && media {
			var np *NowPlayingState
			if st != nil {
				np = st.NowPlaying
			}
			ui.Column(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().PassThrough().
				Children(func() {
					// IgnoreInput, not PassThrough: the card is a read-out, so the
					// pointer goes through it to the video surface's double-click
					// and Android touch handling. Children inherit it; the text
					// stays in the accessibility tree.
					ui.Column(c).Width(430).Padding(24).Gap(14).Radius(radiusCard).
						IgnoreInput(true).
						Background(colOverlayBg).Border(1, colModalBorder).
						Shadow(0, 18, 44, 0, colShadow).
						Children(func() {
							ui.Row(c).FillWidth().Gap(18).AlignItems(ui.Center).Children(func() {
								a.audioArtworkTile(c, 118)
								ui.Column(c).Grow(1).MinWidth(0).Gap(5).Children(func() {
									ui.Row(c).Children(func() { pill(c, tr("僅音訊"), colAccentText) })
									title := tr("AirPlay 音訊串流")
									if np != nil && np.Title != "" {
										title = np.Title
									}
									ui.Text(c, title).Font(fontDisplay).FontSize(19).Bold().
										TextColor(colInk).MaxLines(2)
									if np != nil && np.Artist != "" {
										ui.Text(c, np.Artist).FontSize(14).TextColor(colSecondary).SingleLine()
									}
									if np != nil && np.Album != "" {
										ui.Text(c, np.Album).FontSize(12.5).TextColor(colMuted).SingleLine()
									}
									ui.Textf(c, tr("來源裝置：%s"), nonEmpty(st.Sender, "AirPlay")).
										FontSize(12.5).TextColor(colFaint).SingleLine()
								})
							})
							if np == nil || np.Title == "" {
								ui.Text(c, tr("發送端正在播放音訊，沒有視訊畫面。")).
									FontSize(12.5).TextColor(colMuted)
							}
						})
				})
		}

		// Drop hint: while files dragged from Explorer hover over the Android
		// picture, say where they will go.
		if dropOver {
			ui.Column(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().IgnoreInput(true).ZIndex(65).
				Children(func() {
					ui.Column(c).Width(360).Padding(22, 24).Gap(10).Radius(radiusCard).
						Background(colOverlayBg).Border(1, colModalBorder).
						Shadow(0, 18, 44, 0, colShadow).AlignItems(ui.Center).Children(func() {
						ui.Icon(c, icons.folder).Width(26).Height(26).TextColor(colAccentText)
						ui.Text(c, tr("放開即可傳送到手機")).Font(fontDisplay).FontSize(17).Bold().TextColor(colInk)
						ui.Text(c, tr("檔案會存到手機的 Download 資料夾；.apk 會直接安裝")).FontSize(12.5).TextColor(colMuted)
					})
				})
		}

		// Transfer badge: a drop on the Android picture copies the files to
		// the phone over adb, which can take a while for large files; show
		// progress until the receiver answers.
		if !interrupted && a.androidPushBusy {
			a.buildAndroidPushBadge(c, st)
		}

		// Telemetry HUD overlay.
		if a.prefs.ShowHud {
			a.buildHudOverlay(c, st, showBar)
		}
		if !interrupted && !media && (a.prefs.ShowHud || (showBar && st.FPS <= 0)) {
			c.After(time.Second)
		}

		// Recording badge: stays visible after the toolbar hides, so a running
		// recording is never silent on screen, and lingers while the finished
		// capture is converted to MP4.
		if !interrupted {
			if rec := a.recordingState(); rec != nil && (rec.Active || rec.Converting) {
				a.buildRecordBadge(c, rec)
			}
		}

		// Interrupted overlay card over the frozen last frame.
		if interrupted {
			ui.Column(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().
				Background(colScrim).ZIndex(70).Children(func() {
				ui.Column(c).Width(430).Padding(26).Gap(14).Radius(radiusCard).
					Background(colOverlayBg).Border(1, colWarn.Alpha(0.45)).
					Shadow(0, 18, 48, 0, colShadow).
					AlignItems(ui.Center).Children(func() {
					statusPill(c, tr("串流中斷"), colWarn)
					ui.Text(c, tr("畫面暫時中斷")).Font(fontDisplay).FontSize(20).Bold().TextColor(colInk)
					ui.Text(c, reasonText(st.Reason, tr("等待傳送端恢復串流或重新連線…"))).
						FontSize(12.5).TextColor(colMuted).TextAlign(ui.Center).MaxWidth(430 - 52)
					ui.Row(c).Gap(10).Children(func() {
						if a.fullscreen {
							softButton(c, "int-fs-exit", icons.fullscreen, tr("離開全螢幕"), false, func() {
								a.setFullScreen(false)
							})
						}
						softButton(c, "int-restart", icons.refresh, tr("重啟接收器"), false, func() {
							a.restartReceiver(nil, "")
						})
						primaryButton(c, "int-disconnect", icons.power, tr("返回等待畫面"), a.disconnect)
					})
				})
			})
		}
	})
}

func (a *mirrpaneApp) buildLiveTopBar(c *ui.Context, st *ReceiverState, interrupted bool) {
	displayFPS := st.FPS
	if displayFPS <= 0 {
		displayFPS = a.uiFPS
	}
	resText := fmt.Sprintf("%dx%d", st.Width, st.Height)
	if st.Width <= 0 || st.Height <= 0 {
		bw, bh := a.bitmap.Size()
		resText = fmt.Sprintf("%dx%d", bw, bh)
	}
	viewW, _ := c.Size()
	media := audioOnly(st)
	android := a.androidLive()

	// The meta line: resolution and rate, plus the Android tags.
	rate := fmt.Sprintf("%.0f fps", displayFPS)
	if android && displayFPS < androidStillFPS {
		// scrcpy sends frames only when the screen changes, so a resting phone
		// would report one or two fps where AirPlay reports its stream rate;
		// name the stillness instead.
		rate = tr("靜止")
	}
	meta := fmt.Sprintf("%s · %s", resText, rate)
	textColor := colMuted
	if media {
		meta = tr("僅音訊 · AAC-ELD")
		textColor = colAccentText
	}
	if android {
		meta += " · Android"
		textColor = colAccentText
		if st.Android != nil && !st.Android.Audio {
			meta += tr(" · 無音訊")
		}
		if a.androidDisplayOffTarget() {
			meta += tr(" · 熄屏")
		}
	}
	metaMax := float32(250)
	if android {
		metaMax = 340
	}

	compact := viewW < 720
	rec := a.recordingState()
	recActive := rec != nil && rec.Active
	recConverting := rec != nil && !recActive && rec.Converting
	recIcon := icons.record
	recLabel := tr("開始錄影 (Ctrl+R)")
	recTip := recLabel
	recMenuLabel := tr("開始錄影")
	recClock := ""
	recExtra := float32(0)
	if recActive {
		recIcon = icons.recordStop
		recLabel = tr("停止錄影 (Ctrl+R)")
		recTip = recLabel
		if rec.Bytes > 0 {
			recTip += " · " + formatRecordBytes(rec.Bytes)
		}
		if rec.Path != "" {
			recTip += " · " + filepath.Base(rec.Path)
		}
		recMenuLabel = tr("停止錄影")
		recClock = formatRecordClock(rec.ElapsedMs)
	} else if recConverting {
		// The previous recording is still being converted to MP4; the button
		// stays visible and a press explains why it cannot start yet.
		recLabel = tr("正在轉換為 MP4…")
		recTip = recLabel
		recMenuLabel = recLabel
	}
	// When recording or converting, the toolbar button expands from a bare
	// icon into a compact pill showing the elapsed clock or "轉換中". Measure
	// its extra width so Android layout folding and the capsule cap account
	// for it without altering the idle barRestWideAndroid constant.
	if !compact && (recActive || recConverting) {
		pillText := recClock
		pillFont := fontMono
		borderExtra := float32(0)
		if recConverting {
			pillText = tr("轉換中")
			pillFont = fontText
			borderExtra = 2
		}
		textW, _ := c.MeasureText(0, ui.Span{Text: pillText, Font: pillFont, Size: 12.5, Weight: 600})
		pad := float32(7)
		if android {
			pad = 6
		}
		pillW := (pad+2)*2 + 16 + 5 + textW + borderExtra
		baseW := 18 + pad*2
		if pillW > baseW {
			recExtra = pillW - baseW + 2
		}
	}

	// The capsule is capped at viewW-28 (14 DIP margins each side). Below 720
	// DIP the compact layout drops the meta line and the window controls. On
	// Android the wide and narrow capsules are sized from their real content:
	// the wide layout takes the five navigation buttons, and the narrow one
	// folds them into More. Wide is used only when the device name (capped)
	// and the full meta line fit; otherwise narrow; otherwise compact. That
	// keeps "· 熄屏" and "· 無音訊" from ever being squeezed out and never
	// truncates the device name.
	avail := max(float32(280), viewW-28)
	// Six navigation controls (Back, Home, Recents, Rotate, screen-off and
	// recording) plus the meta text need more than the capsule's cap at small
	// widths, so the layout is chosen from the measured content: wide only
	// while the capped device name and the full meta line fit beside every
	// control, otherwise narrow (navigation and recording fold into More),
	// otherwise compact. That also keeps "· 熄屏" (and "· 無音訊" on Android 10
	// and older) from being the ellipsized tail of the meta line.
	narrowAndroid := false
	if android && !compact {
		senderNat, _ := c.MeasureText(0, ui.Span{Text: nonEmpty(st.Sender, "AirPlay"), Font: fontText, Size: 13.5, Weight: 600})
		metaNat, _ := c.MeasureText(0, ui.Span{Text: meta, Font: fontMono, Size: 12.5})
		sepNat, _ := c.MeasureText(0, ui.Span{Text: "·", Font: fontText, Size: 12.5})
		sepW := sepNat + 6 // the separator's MarginStart
		needs := func(rest, senderCap, metaCap float32) float32 {
			// +6 is the meta line's MarginStart.
			return rest + min(senderNat, senderCap) + sepW + 6 + min(metaNat, metaCap)
		}
		switch {
		case needs(barRestWideAndroid+recExtra, 160, metaMax) <= avail:
			// Wide: every control has its own button.
		case needs(barRestNarrowAndroid, 120, metaMax) <= avail:
			narrowAndroid = true
		default:
			compact = true
		}
	}
	showMore := compact || narrowAndroid
	if !showMore {
		// The More button is not built in wide layouts; an open popover whose
		// anchor is gone would panic on the next frame. Crossing the width
		// threshold closes it.
		a.moreMenuOpen = false
	}

	// A paper strip resting on the video: an opaque face with a warm shadow,
	// small corners, no blur. The Android capsule may take the whole cap: its
	// layout was chosen to fit inside it.
	maxBarW := min(float32(840)+recExtra, avail)
	if android {
		maxBarW = avail
	}
	shell := ui.Box(c).MaxWidth(maxBarW).Radius(radiusCard).
		Shadow(0, 10, 30, 0, colShadow)

	iconPad := float32(7)
	sliderW := float32(72)
	if android && !showMore {
		iconPad = 6
		sliderW = 66
	}
	var barHasKeyboardFocus bool
	noteBarFocus := func(el ui.Element) ui.Element {
		if el.FocusVisible() {
			barHasKeyboardFocus = true
		}
		return el
	}
	barBtn := func(key any, ic *ui.SVG, tip string, active, danger bool) ui.Element {
		return noteBarFocus(iconButtonSized(c, key, ic, tip, active, danger, iconPad))
	}

	var dispBtn, moreBtn ui.Element
	shell.Children(func() {
		bar := ui.Row(c).Padding(6, 10, 6, 15).Gap(1).AlignItems(ui.Center).Radius(radiusCard).
			Background(colGlass).Border(1, colModalBorder)
		// Hovered and FocusWithin are read as the bar builds: mygo rebuilds when
		// the pointer comes over it, leaves, or the keyboard focus changes, and
		// while a control holds either the hide timer stays paused. FocusWithin
		// is also true after a pointer click focuses a button, so only a
		// keyboard-visible focus (or F10's explicit hold) counts as barFocused.
		focused := bar.FocusWithin()
		if a.displayMenuOpen || a.moreMenuOpen {
			// A menu takes focus out of the bar; remember it as keyboard
			// context so returning focus to its trigger keeps the bar up.
			a.barKeyboardHold = true
		}
		if !focused && !a.displayMenuOpen && !a.moreMenuOpen {
			a.barKeyboardHold = false
		}
		if bar.Shortcut(0, ui.KeyEscape) {
			a.handleEscapeShortcut(c)
		}
		bar.Children(func() {
			// Sender and stream quality.
			lamp := colOK
			if interrupted {
				lamp = colWarn
			}
			ui.Box(c).MarginEnd(7).Children(func() { statusDot(c, lamp, 7) })
			senderMax := float32(180)
			if android && !showMore {
				senderMax = 160
			} else if android || compact {
				senderMax = 120
			}
			ui.Text(c, nonEmpty(st.Sender, "AirPlay")).FontSize(13.5).FontWeight(600).
				TextColor(colInk).SingleLine().MaxWidth(senderMax).Shrink(1).MinWidth(0)
			if !compact {
				ui.Text(c, "·").FontSize(12.5).TextColor(colFaint).MarginStart(6)
				// Shrink(0): the status line keeps its natural width and the
				// sender yields first (ellipsized) when the capsule is tight.
				ui.Text(c, meta).Font(fontMono).FontSize(12.5).TextColor(textColor).
					FontFeatures("tnum").SingleLine().MaxWidth(metaMax).Shrink(0).MarginStart(6).MarginEnd(barMetaGap)
			}
			vrule(c)

			// Android navigation runs before the sound controls when capsule
			// width allows; narrower windows move it into the More popover.
			if android && !showMore {
				if barBtn("live-back", icons.backArrow, tr("返回鍵 (Esc)"), false, false).KeyShortcuts(0, ui.KeyEscape).Clicked() {
					a.forwardInput(AndroidInput{Kind: "back"})
				}
				if barBtn("live-home", icons.homeIcon, tr("主畫面"), false, false).Clicked() {
					a.forwardInput(AndroidInput{Kind: "home"})
				}
				if barBtn("live-recents", icons.recents, tr("最近應用"), false, false).Clicked() {
					a.forwardInput(AndroidInput{Kind: "appswitch"})
				}
				if barBtn("live-android-rot", icons.rotate, tr("旋轉裝置"), false, false).Clicked() {
					a.forwardInput(AndroidInput{Kind: "rotate"})
				}
				displayOff := a.androidDisplayOffTarget()
				screenTip := tr("熄屏操控 (Ctrl+O)")
				if displayOff {
					screenTip = tr("點亮手機螢幕 (Ctrl+O)")
				}
				if barBtn("live-android-screen", icons.screenOff, screenTip, displayOff, false).KeyShortcuts(ui.Ctrl, ui.KeyO).Clicked() {
					a.toggleAndroidDisplay()
				}
				vrule(c)
			}

			// Sound: mute toggle and a slim volume slider.
			muteIcon := icons.volume
			muteTip := tr("靜音 (M)")
			if a.prefs.Muted {
				muteIcon, muteTip = icons.mute, tr("恢復聲音 (M)")
			}
			muteBtn := barBtn("live-mute", muteIcon, muteTip, a.prefs.Muted, false).KeyShortcuts(0, ui.KeyM)
			if a.focusLiveBar {
				a.focusLiveBar = false
				// Programmatic Focus does not mark the focus keyboard-visible;
				// hold the bar open until focus leaves it or the bar hides.
				a.barKeyboardHold = true
				muteBtn.Focus()
			}
			if muteBtn.Clicked() {
				a.toggleMute()
			}
			vol := a.prefs.Volume
			if a.prefs.Muted {
				vol = 0
			}
			if sliderControl(c, "live-vol", &vol, 0, 1, tr("音量")).Width(sliderW).MarginX(2).Changed() {
				next := a.prefs
				next.Volume = vol
				next.Muted = vol <= 0.001
				a.savePrefs(next)
			}
			vrule(c)

			// Picture: snapshot plus the display-adjustment menu. An audio-only
			// session has no picture, so snapshot is disabled while the menu
			// stays clickable so the HUD remains toggleable alongside audio
			// buffer metrics.
			if !compact {
				snap := barBtn("live-snap", icons.camera, tr("截圖 (Ctrl+S)"), false, false).KeyShortcuts(ui.Ctrl, ui.KeyS)
				if media {
					// DimDisabled(false): colFaint is the authored disabled ink;
					// mygo's default half-opacity fade would halve it to ~2.3:1.
					snap.Disabled(true).DimDisabled(false).TextColor(colFaint)
				}
				if snap.Clicked() {
					a.takeSnapshot()
				}
				if !showMore {
					switch {
					case recActive:
						if noteBarFocus(barRecordButton(c, "live-rec", recIcon, recClock, recLabel, recTip, true, iconPad)).Clicked() {
							a.toggleRecording()
						}
					case recConverting:
						if noteBarFocus(barRecordButton(c, "live-rec", recIcon, tr("轉換中"), recLabel, recTip, false, iconPad)).Clicked() {
							a.toggleRecording()
						}
					default:
						if barBtn("live-rec", recIcon, recTip, false, false).Clicked() {
							a.toggleRecording()
						}
					}
				}
			}
			videoTransformed := !media && (a.quarterTurns%4 != 0 || a.prefs.FlipHorizontal || a.prefs.FillViewport)
			dispBtn = noteBarFocus(iconCaretButton(c, "live-display", icons.display, tr("畫面調整"), a.displayMenuOpen || videoTransformed || a.prefs.ShowHud, iconPad))
			dispBtn.Role(ui.RoleMenuButton).Expanded(a.displayMenuOpen).HasPopup(ui.PopupMenu)
			if dispBtn.Clicked() || !a.displayMenuOpen && dispBtn.Shortcut(0, ui.KeyDown) {
				a.displayMenuOpen = !a.displayMenuOpen
				a.moreMenuOpen = false
			}
			vrule(c)

			// Window: pin and full screen.
			if !compact {
				if barBtn("live-pin", icons.pin, pinLabel(a.alwaysOnTop), a.alwaysOnTop, false).KeyShortcuts(ui.Ctrl, ui.KeyT).Clicked() {
					a.toggleAlwaysOnTop()
					if a.alwaysOnTop {
						a.pendingToast = tr("視窗已置頂")
					} else {
						a.pendingToast = tr("已取消視窗置頂")
					}
				}
			}
			if barBtn("live-fs", icons.fullscreen, fullscreenLabel(a.fullscreen), a.fullscreen, false).KeyShortcuts(0, ui.KeyF11).Clicked() {
				a.toggleFullScreen()
			}
			vrule(c)

			if !compact {
				if barBtn("live-logs", icons.logs, tr("日誌 (Ctrl+L)"), false, false).KeyShortcuts(ui.Ctrl, ui.KeyL).Clicked() {
					a.openLogs()
				}
			}
			if barBtn("live-settings", icons.settings, tr("設定 (Ctrl+K)"), false, false).KeyShortcuts(ui.Ctrl, ui.KeyK).Clicked() {
				a.openSettings()
			}
			if barBtn("live-hide", icons.hide, tr("隱藏工具列 (B)"), false, false).KeyShortcuts(0, ui.KeyB).Clicked() {
				a.hideLiveBar()
				c.After(time.Millisecond)
			}
			if showMore {
				moreBtn = barBtn("live-more", icons.more, tr("更多"), a.moreMenuOpen, false)
				moreBtn.Role(ui.RoleMenuButton).Expanded(a.moreMenuOpen).HasPopup(ui.PopupMenu)
				if moreBtn.Clicked() || !a.moreMenuOpen && moreBtn.Shortcut(0, ui.KeyDown) {
					a.moreMenuOpen = !a.moreMenuOpen
					a.displayMenuOpen = false
				}
			}
			if barBtn("live-disc", icons.power, tr("中斷連線 (Ctrl+D)"), false, true).KeyShortcuts(ui.Ctrl, ui.KeyD).Clicked() {
				a.disconnect()
			}
		})
		a.barHovered = bar.Hovered()
		a.barFocused = bar.FocusWithin() && (barHasKeyboardFocus || a.barKeyboardHold || a.lastInputWasKey)
		if a.barHovered || a.barFocused {
			a.barLastMove = c.Now()
		}
	})

	// The display menu: rotation, flip, fill, and HUD toggle. Opening it moves
	// the keyboard focus to its first enabled item; Tab closes it and gives the
	// focus back to the trigger, as a menu of the system does.
	ui.PopoverBase(c, dispBtn, &a.displayMenuOpen, func(panel ui.Element) {
		menuPanel(panel)
		panel.Width(232).ZIndex(240)
		if panel.Shortcut(0, ui.KeyTab) || panel.Shortcut(ui.Shift, ui.KeyTab) {
			a.displayMenuOpen = false
			a.barKeyboardHold = true
		}
		var first ui.Element
		pick := func(row ui.Element, disabled bool) {
			if !first.Valid() && !disabled {
				first = row
			}
		}
		panel.Children(func() {
			pick(menuItem(c, "menu-rot", icons.rotate, tr("旋轉 90°"), "R", false, a.quarterTurns%4 != 0, false, media, func() {
				a.displayMenuOpen = false
				a.rotateRight()
			}), media)
			pick(menuItem(c, "menu-flip", icons.flip, tr("水平翻轉"), "H", true, a.prefs.FlipHorizontal, false, media, func() {
				a.displayMenuOpen = false
				a.toggleFlip()
			}), media)
			pick(menuItem(c, "menu-fill", icons.fill, tr("填滿視窗"), "Z", true, a.prefs.FillViewport, false, media, func() {
				a.displayMenuOpen = false
				a.toggleFill()
			}), media)
			ui.Box(c).FillWidth().Height(1).Background(colHairline).MarginY(4)
			pick(menuItem(c, "menu-hud", icons.hud, tr("效能 HUD"), "I", true, a.prefs.ShowHud, false, false, func() {
				a.displayMenuOpen = false
				a.toggleHud()
			}), false)
		})
		if a.displayMenuOpen && first.Valid() {
			first.AutoFocus()
		}
	})

	// Compact / narrow-Android overflow menu keeps every control reachable.
	ui.PopoverBase(c, moreBtn, &a.moreMenuOpen, func(panel ui.Element) {
		menuPanel(panel)
		panel.Width(216).ZIndex(240)
		if panel.Shortcut(0, ui.KeyTab) || panel.Shortcut(ui.Shift, ui.KeyTab) {
			a.moreMenuOpen = false
			a.barKeyboardHold = true
		}
		var first ui.Element
		pick := func(row ui.Element, disabled bool) {
			if !first.Valid() && !disabled {
				first = row
			}
		}
		panel.Children(func() {
			if android {
				pick(menuItem(c, "more-back", icons.backArrow, tr("返回鍵"), "Esc", false, false, false, false, func() {
					a.moreMenuOpen = false
					a.forwardInput(AndroidInput{Kind: "back"})
				}), false)
				pick(menuItem(c, "more-home", icons.homeIcon, tr("主畫面"), "", false, false, false, false, func() {
					a.moreMenuOpen = false
					a.forwardInput(AndroidInput{Kind: "home"})
				}), false)
				pick(menuItem(c, "more-recents", icons.recents, tr("最近應用"), "", false, false, false, false, func() {
					a.moreMenuOpen = false
					a.forwardInput(AndroidInput{Kind: "appswitch"})
				}), false)
				pick(menuItem(c, "more-rot", icons.rotate, tr("旋轉裝置"), "", false, false, false, false, func() {
					a.moreMenuOpen = false
					a.forwardInput(AndroidInput{Kind: "rotate"})
				}), false)
				displayOff := a.androidDisplayOffTarget()
				screenLabel := tr("熄屏操控")
				if displayOff {
					screenLabel = tr("點亮手機螢幕")
				}
				pick(menuItem(c, "more-screen", icons.screenOff, screenLabel, "Ctrl+O", false, displayOff, false, false, func() {
					a.moreMenuOpen = false
					a.toggleAndroidDisplay()
				}), false)
				pick(menuItem(c, "more-text", icons.keyboard, tr("輸入文字…"), "F2", false, false, false, false, func() {
					a.moreMenuOpen = false
					a.showAndroidText = true
					a.androidTextDraft = ""
				}), false)
				pick(menuItem(c, "more-rec", recIcon, recMenuLabel, "Ctrl+R", false, recActive, false, false, func() {
					a.moreMenuOpen = false
					a.toggleRecording()
				}), false)
				if compact {
					ui.Box(c).FillWidth().Height(1).Background(colHairline).MarginY(4)
				}
			}
			if compact {
				pick(menuItem(c, "more-snap", icons.camera, tr("截圖"), "Ctrl+S", false, false, false, media, func() {
					a.moreMenuOpen = false
					a.takeSnapshot()
				}), media)
				if !android {
					pick(menuItem(c, "more-rec", recIcon, recMenuLabel, "Ctrl+R", false, recActive, false, false, func() {
						a.moreMenuOpen = false
						a.toggleRecording()
					}), false)
				}
				pick(menuItem(c, "more-clean", icons.display, tr("純畫面視窗（OBS）"), "", false, a.cleanWindowOpen(), false, false, func() {
					a.moreMenuOpen = false
					a.toggleCleanWindow()
				}), false)
				pick(menuItem(c, "more-pin", icons.pin, pinLabel(a.alwaysOnTop), "Ctrl+T", false, a.alwaysOnTop, false, false, func() {
					a.moreMenuOpen = false
					a.toggleAlwaysOnTop()
				}), false)
				pick(menuItem(c, "more-logs", icons.logs, tr("日誌"), "Ctrl+L", false, false, false, false, func() {
					moreBtn.Focus()
					a.moreMenuOpen = false
					a.openLogs()
				}), false)
				pick(menuItem(c, "more-help", icons.help, tr("快捷鍵一覽"), "F1", false, false, false, false, func() {
					moreBtn.Focus()
					a.moreMenuOpen = false
					a.openShortcuts()
				}), false)
			}
			pick(menuItem(c, "more-replay", icons.record, tr("儲存即時重播"), "Ctrl+Shift+R", false, false, false, a.replayBusy, func() {
				a.moreMenuOpen = false
				a.saveReplay()
			}), a.replayBusy)
		})
		if a.moreMenuOpen && first.Valid() {
			first.AutoFocus()
		}
	})
}

// hudMetric is one telemetry line of the HUD: its label and reading over a
// meter that spans the card's full width.
func hudMetric(c *ui.Context, label, text string, value, hi float64, levels *ui.MeterLevels) {
	ui.Column(c).FillWidth().Gap(3).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			ui.Text(c, label).FontSize(12.5).TextColor(colMuted)
			ui.Spacer(c)
			ui.Text(c, text).Font(fontMono).FontSize(12.5).TextColor(colInk).FontFeatures("tnum")
		})
		ui.Meter(c, value, 0, hi, levels).FillWidth().Height(4.5).Background(colWell).Label(label)
	})
}

// barRecordButton draws the expanded live-rec toolbar pill while a recording
// runs (seal-red stop button + mono elapsed clock) or converts to MP4
// (accent-tinted status pill + "轉換中"). Its height matches iconButtonSized
// at the same iconPad so starting or stopping a recording never shifts the
// capsule vertically, while Tooltip and Label preserve the control's full
// accessible name.
func barRecordButton(c *ui.Context, key any, ic *ui.SVG, text, label, tip string, active bool, iconPad float32) ui.Element {
	h := 18 + iconPad*2
	b := pressable(ui.ButtonBase(c.Key(key)).Height(h).PaddingX(iconPad+2).Gap(5).Radius(radiusIcon).Shrink(0), 0.92)
	hov := progress(b, "hover", b.Hovered(), fadeMotion)
	fg := colAccentInk
	textFont := fontMono
	if active {
		// Darken slightly on hover/press so colAccentInk stays >= 4.5:1 over
		// colAccentFill in both light and dark palettes.
		bg := colAccentFill.Mix(ui.Hex("#000000"), 0.12*hov)
		if b.Pressed() {
			bg = colAccentFill.Mix(ui.Hex("#000000"), 0.20)
		}
		b.Background(bg).TextColor(fg)
	} else {
		fg = colWarn
		textFont = fontText
		b.Background(colWarn.Alpha(0.10+0.06*hov)).
			Border(1, colWarn.Alpha(0.35)).TextColor(fg)
		if b.Pressed() {
			b.Background(colWarn.Alpha(0.18))
		}
	}
	b.Tooltip(tip)
	b.Label(label)
	b.Children(func() {
		ui.Icon(c, ic).Width(16).Height(16)
		ui.Text(c, text).Font(textFont).FontSize(12.5).FontWeight(600).
			TextColor(fg).FontFeatures("tnum").SingleLine()
	})
	return b
}

// buildRecordBadge draws the persistent recording indicator over the picture:
// while recording, a seal-red REC clock stamp joined to the live file size (and
// file name on normal windows) on an opaque paper strip; while converting to
// MP4, a calmer amber-dotted "轉換為 MP4…" card with size and target file name.
// IgnoreInput keeps the whole subtree — not just the outer box — out of
// hit-testing and focus, so the card never blocks the video, an AirPlay
// double-click or Android touches beneath it, while assistive technology still
// reads every value. It takes the other bottom corner when the HUD occupies
// bottom-right.
func (a *mirrpaneApp) buildRecordBadge(c *ui.Context, rec *RecordingState) {
	viewW, _ := c.Size()
	shell := ui.Box(c).Absolute().Bottom(14).IgnoreInput(true).ZIndex(45)
	if a.prefs.ShowHud && a.prefs.HudCorner == "bottomRight" {
		shell.Left(14)
	} else {
		shell.Right(14)
	}
	base := ""
	if rec.Path != "" {
		base = filepath.Base(rec.Path)
	}
	showName := base != "" && viewW >= 720
	shell.Radius(radiusMenu).Shadow(0, 8, 22, 0, colShadow)

	shell.Children(func() {
		if rec.Converting {
			ui.Column(c).Radius(radiusMenu).Background(colOverlayBg).
				Border(1, colWarn.Alpha(0.45)).AlignItems(ui.Stretch).Clip().Children(func() {
				ui.Row(c).AlignItems(ui.Center).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(7).Padding(6, 10).Children(func() {
						statusDot(c, colWarn, 7)
						ui.Text(c, tr("轉換為 MP4…")).
							FontSize(12.5).FontWeight(600).TextColor(colInk).SingleLine()
					})
					if rec.Bytes > 0 {
						ui.Box(c).Width(1).Height(14).Background(colHairline)
						ui.Box(c).Padding(6, 10).Children(func() {
							ui.Text(c, formatRecordBytes(rec.Bytes)).
								Font(fontMono).FontSize(12.5).TextColor(colMuted).
								FontFeatures("tnum").SingleLine()
						})
					}
				})
				if showName {
					ui.Box(c).FillWidth().Height(1).Background(colHairline)
					ui.Box(c).Padding(4, 10).Background(colPanel).Children(func() {
						ui.Text(c, base).Font(fontMono).FontSize(12.5).
							TextColor(colMuted).SingleLine().TruncateMiddle().MaxWidth(240)
					})
				}
			})
			return
		}

		ui.Column(c).Radius(radiusMenu).Background(colOverlayBg).
			Border(1, colModalBorder).AlignItems(ui.Stretch).Clip().Children(func() {
			ui.Row(c).AlignItems(ui.Center).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(7).Padding(6, 10).
					Background(colAccentFill).Children(func() {
					statusDot(c, colAccentInk, 7)
					ui.Text(c, "REC "+formatRecordClock(rec.ElapsedMs)).
						Font(fontMono).FontSize(12.5).FontWeight(600).
						TextColor(colAccentInk).FontFeatures("tnum").SingleLine()
				})
				ui.Box(c).Padding(6, 11).Children(func() {
					ui.Text(c, formatRecordBytes(rec.Bytes)).
						Font(fontMono).FontSize(12.5).FontWeight(500).
						TextColor(colInk).FontFeatures("tnum").SingleLine()
				})
			})
			if showName {
				ui.Box(c).FillWidth().Height(1).Background(colHairline)
				ui.Box(c).Padding(4, 10).Background(colPanel).Children(func() {
					ui.Text(c, base).Font(fontMono).FontSize(12.5).
						TextColor(colMuted).SingleLine().TruncateMiddle().MaxWidth(240)
				})
			}
		})
	})
}

func (a *mirrpaneApp) buildHudOverlay(c *ui.Context, st *ReceiverState, showBar bool) {
	bw, bh := a.bitmap.Size()
	w, h := st.Width, st.Height
	if w <= 0 || h <= 0 {
		w, h = bw, bh
	}
	fps := st.FPS
	if fps <= 0 {
		fps = a.uiFPS
	}
	media := audioOnly(st)

	// Position all four corners in the view's logical coordinates. The bar's
	// visibility decides the top offset, so an interrupted stream that hides
	// the bar cannot leave the HUD floating too low, and an open display menu
	// cannot cover a top-right HUD.
	// The card is shorter when an audio-only session hides the video metrics.
	// These are the measured outer heights (border and padding included) at
	// the 12.5 DIP type floor; the bottom corners anchor to the edge with
	// Bottom(14) and do not depend on them, only the top-right menu fit check
	// does. Update them when a HUD row or size changes
	// (TestHudBottomCornersSitOnTheEdge measures the rendered card).
	cardH := float32(170)
	if media {
		cardH = 75
	}
	_, viewH := c.Size()
	topPad := float32(74) // clear the centered capsule
	if !showBar {
		topPad = 14
	}
	bottomCorner := a.prefs.HudCorner != "topLeft" && a.prefs.HudCorner != "topRight"
	top := topPad
	// More can contain up to nine rows on compact Android layouts, which can
	// overlap any corner. Stand down until it closes rather than assuming the
	// shorter display menu's height. Display only has four rows.
	if a.moreMenuOpen {
		return
	}
	if a.displayMenuOpen && a.prefs.HudCorner == "topRight" {
		// The open menu owns the top-right corner: step the HUD below it, or,
		// when the window is too short to hold both, stand the HUD down for
		// the frames the menu is open. cardH is the measured card height, used
		// only for this fit check; bottom corners anchor to the edge instead.
		if shifted := top + 220; shifted+cardH+14 <= viewH {
			top = shifted
		} else {
			return
		}
	}

	// IgnoreInput, not PassThrough: PassThrough lets the pointer through the
	// box itself only, not through its children, so a HUD over the picture was
	// a dead zone for double-click-to-fullscreen and Android touches. The HUD
	// holds no controls, and IgnoreInput keeps its text in the a11y tree.
	shell := ui.Box(c).Absolute().Width(288).IgnoreInput(true).
		Radius(radiusCard).
		Shadow(0, 10, 30, 0, colShadow).ZIndex(50)
	if bottomCorner {
		// Anchored to the bottom edge, so the card sits 14 DIP from it whatever
		// its content height turns out to be.
		shell.Bottom(14)
	} else {
		shell.Top(top)
	}
	if a.prefs.HudCorner == "topRight" || a.prefs.HudCorner == "bottomRight" {
		shell.Right(14)
	} else {
		shell.Left(14)
	}
	shell.Children(func() {
		ui.Column(c).FillWidth().PassThrough().Padding(12, 14).Gap(8).Radius(radiusCard).
			Background(colHudBg).Border(1, colModalBorder).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
				statusDot(c, colOK, 6)
				ui.Text(c, tr("效能 HUD")).FontSize(12.5).Bold().TextColor(colMuted).LetterSpacing(0.6)
				ui.Spacer(c)
				detail := fmt.Sprintf("%d × %d", w, h)
				if media {
					detail = "AAC-ELD 48kHz"
				}
				ui.Text(c, detail).Font(fontMono).FontSize(12.5).TextColor(colFaint).FontFeatures("tnum")
			})
			if !media {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(4).Children(func() {
					ui.Textf(c, "%.1f", fps).Font(fontMono).FontSize(26).Bold().TextColor(colInk).FontFeatures("tnum")
					ui.Text(c, "fps").FontSize(12.5).TextColor(colMuted)
					ui.Spacer(c)
					uiFPS := "UI —"
					if a.uiFPS >= 0.5 {
						uiFPS = fmt.Sprintf("UI %.0f", a.uiFPS)
					}
					ui.Text(c, uiFPS).Font(fontMono).FontSize(12.5).TextColor(colFaint).FontFeatures("tnum")
				})
				hudMetric(c, tr("解碼延遲"),
					fmt.Sprintf("%.1f / p95 %.1f ms", st.DecodeAvgMs, st.DecodeP95Ms),
					st.DecodeP95Ms, 16.7, &ui.MeterLevels{Warning: 12, Critical: 16.7})
			}
			hudMetric(c, tr("音訊緩衝"),
				fmt.Sprintf(tr("%.0f ms · 欠載 %d"), st.AudioOccupancy, st.AudioUnderruns),
				st.AudioOccupancy, 200, &ui.MeterLevels{Warning: 140, Critical: 180})
			if !media {
				ui.Textf(c, tr("落後 %d 幀 · 丟棄 %d 幀"), st.LagFrames, st.Dropped).
					Font(fontMono).FontSize(12.5).TextColor(colFaint).FontFeatures("tnum").SingleLine()
			}
		})
	})
}
