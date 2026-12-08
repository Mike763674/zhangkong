package com.palmdesk.core

import android.app.AlertDialog
import android.graphics.Color
import android.graphics.Rect
import android.os.Build
import android.os.SystemClock
import android.view.Gravity
import android.view.HapticFeedbackConstants
import android.view.MotionEvent
import android.view.View
import android.view.WindowInsets
import android.view.WindowInsetsAnimation
import android.view.WindowInsetsController
import android.widget.FrameLayout
import android.widget.HorizontalScrollView
import android.widget.LinearLayout
import android.widget.TextView
import com.palmdesk.core.SessionScreen.Companion.MATCH
import com.palmdesk.core.SessionScreen.Companion.SIDE_ARROW_H
import com.palmdesk.core.SessionScreen.Companion.SIDE_ARROW_W
import com.palmdesk.core.SessionScreen.Companion.SIDE_LEFT_ALONE_MS
import com.palmdesk.core.SessionScreen.Companion.SIDE_USED_MS
import com.palmdesk.core.SessionScreen.Companion.WRAP
import java.util.Locale
import kotlin.math.abs
import kotlin.math.max
import kotlin.math.min
import org.json.JSONObject
import org.webrtc.SurfaceViewRenderer

/*
 * The session screen's own furniture: the dock, the shortcut rail, the keys
 * at the left edge, the sticky modifiers and the status line.
 * These are SessionScreen's own functions, kept in a file of their own; what
 * they remember lives in SessionScreen.
 */

/** Below Android 11: the keyboard is taken to be up when more than this
 *  share of the window is out of sight (a keyboard takes a third or more,
 *  system bars far less). */
private const val IME_SHARE = 0.15f

internal fun SessionScreen.buildUi() {
    root = FrameLayout(act).apply { setBackgroundColor(Palette.BG) }
    val column = LinearLayout(act).apply { orientation = LinearLayout.VERTICAL }
    root.addView(column, FrameLayout.LayoutParams(MATCH, MATCH))

    stage = FrameLayout(act).apply { clipChildren = true }
    column.addView(stage, LinearLayout.LayoutParams(MATCH, 0, 1f))
    videoHolder = FrameLayout(act).apply {
        pivotX = 0f
        pivotY = 0f
    }
    stage.addView(videoHolder, FrameLayout.LayoutParams(MATCH, MATCH))
    renderer = SurfaceViewRenderer(act)
    videoHolder.addView(renderer, FrameLayout.LayoutParams(MATCH, MATCH))
    warmFps()
    cursor = CursorView(act) // pointer-sized, moved by its translation from the top left corner
    stage.addView(cursor, FrameLayout.LayoutParams(WRAP, WRAP, Gravity.TOP or Gravity.LEFT))
    touchLayer = View(act).apply { setOnTouchListener { _, e -> onTouch(e); true } }
    stage.addView(touchLayer, FrameLayout.LayoutParams(MATCH, MATCH))

    statusPill = act.text("连接中…", 11f, Palette.TEXT2).apply {
        background = rounded(0xAA000000.toInt(), act.dp(10).toFloat())
        setPadding(act.dp(8), act.dp(3), act.dp(8), act.dp(3))
        setOnClickListener { showDisplaySheet() }
    }
    stage.addView(statusPill, FrameLayout.LayoutParams(WRAP, WRAP, Gravity.TOP or Gravity.END).apply { setMargins(act.dp(8), act.dp(8), act.dp(8), act.dp(8)) })
    buildSideKeys()

    overlayText = act.text("", 16f, Palette.TEXT).apply { gravity = Gravity.CENTER; setPadding(act.dp(24), 0, act.dp(24), act.dp(20)) }
    overlay = LinearLayout(act).apply {
        orientation = LinearLayout.VERTICAL
        gravity = Gravity.CENTER
        setBackgroundColor(0xE6000000.toInt())
        isClickable = true
        addView(overlayText)
        addView(act.pill("重新连接", primary = true) { reconnect() }, LinearLayout.LayoutParams(act.dp(200), act.dp(48)))
        addView(act.pill("返回") { act.finish() }, LinearLayout.LayoutParams(act.dp(200), act.dp(48)).apply { topMargin = act.dp(12) })
        visible(false)
    }
    stage.addView(overlay, FrameLayout.LayoutParams(MATCH, MATCH))

    dock = LinearLayout(act).apply {
        orientation = LinearLayout.HORIZONTAL
        setBackgroundColor(Palette.SURFACE)
        setPadding(act.dp(4), act.dp(4), act.dp(4), act.dp(4))
    }
    listOf(
        Triple("apps", "⊞", "应用"),
        Triple("wins", "❐", "窗口"),
        Triple("kbd", "⌨", "键盘"),
        Triple("keys", "⌘", "快捷键"),
        Triple("display", "◐", "画面"),
        Triple("end", "✕", "结束"),
    ).forEach { (id, glyph, label) ->
        val b = dockButton(glyph, label) { onDock(id) }
        dockButtons[id] = b
        dock.addView(b, LinearLayout.LayoutParams(0, act.dp(52), 1f))
    }
    column.addView(dock, LinearLayout.LayoutParams(MATCH, WRAP))

    buildRail()
    root.addView(rail, FrameLayout.LayoutParams(MATCH, WRAP, Gravity.BOTTOM))

    composePill = act.text("", 15f, Palette.TEXT).apply {
        background = rounded(0xEE303030.toInt(), act.dp(14).toFloat())
        setPadding(act.dp(14), act.dp(6), act.dp(14), act.dp(6))
        visible(false)
    }
    root.addView(composePill, FrameLayout.LayoutParams(WRAP, WRAP, Gravity.BOTTOM or Gravity.CENTER_HORIZONTAL))

    keyInput = KeyInput(act, this)
    root.addView(keyInput, FrameLayout.LayoutParams(1, 1, Gravity.TOP or Gravity.START))

    scrim = View(act).apply {
        setBackgroundColor(0x99000000.toInt())
        visible(false)
        setOnClickListener { closeSheet() }
    }
    root.addView(scrim, FrameLayout.LayoutParams(MATCH, MATCH))
    sheet = SheetLayout(act).apply {
        orientation = LinearLayout.VERTICAL
        background = rounded(Palette.SURFACE, act.dp(18).toFloat())
        setPadding(act.dp(14), act.dp(6), act.dp(14), act.dp(14))
        isClickable = true
        visible(false)
    }
    root.addView(sheet, FrameLayout.LayoutParams(MATCH, WRAP, Gravity.BOTTOM))
    act.setContentView(root)

    if (Build.VERSION.SDK_INT >= 30) {
        root.setOnApplyWindowInsetsListener { _, insets ->
            imeH = insets.getInsets(WindowInsets.Type.ime()).bottom
            onIme(insets.isVisible(WindowInsets.Type.ime()))
            layoutOverlays()
            insets
        }
        root.setWindowInsetsAnimationCallback(object : WindowInsetsAnimation.Callback(DISPATCH_MODE_CONTINUE_ON_SUBTREE) {
            override fun onProgress(insets: WindowInsets, running: MutableList<WindowInsetsAnimation>): WindowInsets {
                imeH = insets.getInsets(WindowInsets.Type.ime()).bottom
                layoutOverlays()
                return insets
            }
        })
    } else {
        // Before Android 11 nothing says whether the keyboard is up. It
        // covers the bottom of the window, which is not resized for it (see
        // onCreate), so the part of the window still visible tells. imeH
        // stays 0: the picture is not lifted.
        val seen = Rect()
        root.viewTreeObserver.addOnGlobalLayoutListener {
            root.getWindowVisibleDisplayFrame(seen)
            val full = root.rootView.height
            val shown = full > 0 && full - seen.height() > full * IME_SHARE
            if (shown != imeShown) {
                onIme(shown)
                markDock()
            }
        }
    }
    stage.addOnLayoutChangeListener { _, l, t, r, b, ol, ot, or2, ob ->
        if (r - l != or2 - ol || b - t != ob - ot) main.post { onStageChanged() }
    }
    dock.addOnLayoutChangeListener { _, _, _, _, _, _, _, _, _ -> main.post { layoutOverlays() } }
}

/** The phone's keyboard came up or went away. */
internal fun SessionScreen.onIme(shown: Boolean) {
    if (imeShown && !shown) {
        autoShown = false
        keyInput.release()
    }
    if (imeShown != shown) {
        imeShown = shown
        // The PC looks at its focused field regularly only while
        // this keyboard is up (it slides the picture by it).
        sendIme()
    }
}

/** How much of the stage's bottom the keyboard and the shortcut rail cover
 *  (reckoned as in layoutOverlays: the stage ends above the dock). */
internal fun SessionScreen.coveredBelow(): Int {
    val dockH = dock.height
    val y = max(imeH, dockH) + if (rail.visibility == View.VISIBLE) rail.height else 0
    return max(0, y - dockH)
}

internal fun SessionScreen.dockButton(glyph: String, label: String, onClick: () -> Unit): TextView =
    TextView(act).apply {
        text = "$glyph\n$label"
        textSize = 12f
        gravity = Gravity.CENTER
        setTextColor(Palette.TEXT)
        setLineSpacing(0f, 0.95f)
        background = rounded(Color.TRANSPARENT, act.dp(12).toFloat())
        setOnClickListener { onClick() }
    }

internal fun SessionScreen.markDock() {
    dockButtons.forEach { (id, b) ->
        val on = when (id) {
            "kbd" -> imeShown
            "keys" -> rail.visibility == View.VISIBLE
            else -> openSheetName == id
        }
        b.background = rounded(if (on) Palette.SURFACE2 else Color.TRANSPARENT, act.dp(12).toFloat())
    }
}

internal fun SessionScreen.onDock(id: String) {
    when (id) {
        "apps" -> if (openSheetName == "apps") closeSheet() else showApps()
        "wins" -> if (openSheetName == "wins") closeSheet() else showWindows()
        "kbd" -> if (imeShown) keyInput.hide() else {
            closeSheet()
            autoShown = false
            keyInput.show()
        }
        "keys" -> {
            rail.visible(rail.visibility != View.VISIBLE)
            layoutOverlays()
        }
        "display" -> if (openSheetName == "display") closeSheet() else showDisplaySheet()
        "end" -> confirmEnd()
    }
    markDock()
}

internal fun SessionScreen.confirmEnd() {
    AlertDialog.Builder(act)
        .setMessage("结束控制？电脑会恢复原来的屏幕。")
        .setPositiveButton("结束") { _, _ -> endControl() }
        .setNegativeButton("取消", null)
        .show()
}

internal fun SessionScreen.endControl() {
    userEnded = true
    // Said on the control channel too (a PC of protocol 7 no longer
    // depends on the signaling link, which may be gone), and given a
    // moment to leave before the connection is torn down.
    if (connected && hostV >= 7) {
        Diag.log("ended by the user")
        flushDiag()
        sendCtrl(JSONObject().put("t", "end"))
        main.postDelayed({ act.finish() }, 120)
    } else {
        act.finish()
    }
}

internal fun SessionScreen.buildRail() {
    rail = HorizontalScrollView(act).apply {
        isHorizontalScrollBarEnabled = false
        setBackgroundColor(0xF0181818.toInt())
        setPadding(act.dp(6), act.dp(6), act.dp(6), act.dp(6))
        visible(false)
    }
    val row = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL }
    for (m in listOf("ctrl" to "Ctrl", "alt" to "Alt", "shift" to "Shift", "win" to "Win")) {
        val b = act.key(m.second) { toggleMod(m.first) }
        modButtons[m.first] = b
        row.addView(b)
    }
    val keys = listOf(
        "Esc" to "esc", "Tab" to "tab", "⏎" to "enter", "⌫" to "backspace", "Del" to "delete",
        "↑" to "up", "↓" to "down", "←" to "left", "→" to "right",
        "Home" to "home", "End" to "end", "PgUp" to "pageup", "PgDn" to "pagedown",
    )
    for ((label, k) in keys) row.addView(act.key(label) { pressKey(k) })
    val combos = listOf(
        "复制" to ("c" to listOf("ctrl")), "粘贴" to ("v" to listOf("ctrl")), "撤销" to ("z" to listOf("ctrl")),
        "全选" to ("a" to listOf("ctrl")), "保存" to ("s" to listOf("ctrl")), "查找" to ("f" to listOf("ctrl")),
        "⇧Tab" to ("tab" to listOf("shift")), "切换窗口" to ("tab" to listOf("alt")),
    )
    for ((label, c) in combos) row.addView(act.key(label) { if (label == "粘贴") pastePc() else sendKey(c.first, c.second) })
    row.addView(act.key("/") { sendText("/") })
    rail.addView(row)
}

// Copy, paste and send on the left edge of the picture, where the fingers
// do not go while working. They are folded away: a small arrow is all
// that shows, a tap on it brings them out, and they fold again by
// themselves (a moment after one was used, or when left alone). Drag the
// arrow or a key up or down to move them (the spot is kept). A finger
// that lands on them while another one is on the picture belongs to that
// gesture (two-hand scrolling), not to them.

internal fun SessionScreen.buildSideKeys() {
    sideKeys = LinearLayout(act).apply {
        orientation = LinearLayout.VERTICAL
        gravity = Gravity.CENTER_HORIZONTAL
        background = rounded(0x99000000.toInt(), act.dp(12).toFloat())
        setPadding(act.dp(3), act.dp(3), act.dp(3), act.dp(3))
    }
    sideArrow = act.text("›", 20f, Palette.TEXT).apply {
        gravity = Gravity.CENTER
        includeFontPadding = false
    }
    sideArrow.setOnTouchListener { v, e -> onSideKey(v, e, SIDE_LEFT_ALONE_MS) { setSideOpen(!sideOpen) } }
    sideKeys.addView(sideArrow, LinearLayout.LayoutParams(act.dp(SIDE_ARROW_W), act.dp(SIDE_ARROW_H)))
    val keys = listOf<Pair<String, () -> Unit>>(
        "复制" to { sendKey("c", listOf("ctrl")) },
        "粘贴" to { pastePc() },
        "发送" to { chooseToSend() },
    )
    for ((label, action) in keys) {
        val b = act.text(label, 13f, Palette.TEXT).apply { gravity = Gravity.CENTER }
        b.setOnTouchListener { v, e -> onSideKey(v, e, SIDE_USED_MS, action) }
        b.visible(false)
        sideButtons.add(b)
        sideKeys.addView(b, LinearLayout.LayoutParams(act.dp(44), act.dp(42)))
    }
    stage.addView(sideKeys, FrameLayout.LayoutParams(WRAP, WRAP, Gravity.TOP or Gravity.START).apply { leftMargin = act.dp(2) })
    stage.addOnLayoutChangeListener { _, _, top, _, bottom, _, oldTop, _, oldBottom ->
        if (bottom - top != oldBottom - oldTop) main.post { placeSideKeys() }
    }
    sideKeys.addOnLayoutChangeListener { _, _, top, _, bottom, _, oldTop, _, oldBottom ->
        if (bottom - top != oldBottom - oldTop) placeSideKeys()
    }
}

internal fun SessionScreen.setSideOpen(open: Boolean) {
    main.removeCallbacks(sideFold)
    sideOpen = open
    sideButtons.forEach { it.visible(open) }
    sideArrow.text = if (open) "‹" else "›"
    sideArrow.layoutParams = (sideArrow.layoutParams as LinearLayout.LayoutParams).apply {
        width = act.dp(if (open) 44 else SIDE_ARROW_W)
        height = act.dp(if (open) 28 else SIDE_ARROW_H)
    }
    if (open) main.postDelayed(sideFold, SIDE_LEFT_ALONE_MS)
}

/** How far down the arrow may sit (the keys folded). */
internal fun SessionScreen.maxArrowY() = max(0f, (stage.height - act.dp(SIDE_ARROW_H + 6)).toFloat())

internal fun SessionScreen.maxSideY() = max(0f, (stage.height - sideKeys.height).toFloat())

/** The arrow goes where it was left; with the keys out near the bottom
 *  edge the whole column moves up as far as it must to show. */
internal fun SessionScreen.placeSideKeys() {
    val arrowY = (prefs.sideKeysY * maxArrowY()).coerceIn(0f, maxArrowY())
    sideKeys.translationY = min(arrowY, maxSideY())
}

/** A touch on the arrow or on a key: a tap does `tap`, a drag moves them
 *  all. Afterwards the keys fold in `foldAfter` ms unless touched again. */
internal fun SessionScreen.onSideKey(v: View, e: MotionEvent, foldAfter: Long, tap: () -> Unit): Boolean {
    when (e.actionMasked) {
        MotionEvent.ACTION_DOWN -> {
            // Another finger is on the picture: this one joins its gesture.
            if (pictureBusy) return false
            main.removeCallbacks(sideFold)
            skDownY = e.rawY
            skStartY = sideKeys.translationY
            skDragging = false
            skSpoiled = false
            v.background = rounded(0x66FFFFFF, act.dp(10).toFloat())
        }
        MotionEvent.ACTION_MOVE -> {
            if (pictureBusy) skSpoiled = true
            if (!skDragging && !skSpoiled && abs(e.rawY - skDownY) > slop) {
                skDragging = true
                v.background = null
            }
            if (skDragging) sideKeys.translationY = (skStartY + e.rawY - skDownY).coerceIn(0f, maxSideY())
        }
        MotionEvent.ACTION_UP -> {
            v.background = null
            if (pictureBusy) skSpoiled = true
            when {
                skDragging -> prefs.sideKeysY = if (maxArrowY() > 0) (sideKeys.translationY / maxArrowY()).coerceIn(0f, 1f) else 0f
                !skSpoiled -> {
                    v.performHapticFeedback(HapticFeedbackConstants.VIRTUAL_KEY)
                    tap()
                }
            }
            if (sideOpen) {
                main.removeCallbacks(sideFold)
                main.postDelayed(sideFold, if (skDragging || skSpoiled) SIDE_LEFT_ALONE_MS else foldAfter)
            }
        }
        MotionEvent.ACTION_CANCEL -> {
            v.background = null
            if (sideOpen) {
                main.removeCallbacks(sideFold)
                main.postDelayed(sideFold, SIDE_LEFT_ALONE_MS)
            }
        }
    }
    return true
}

/** A sticky modifier on or off. While one is on, the phone's keyboard hands
 *  over each key as it is typed (KeyInput.plain): Ctrl and then "c" is
 *  Ctrl+C, not a word being composed. */
internal fun SessionScreen.toggleMod(m: String) {
    if (m in mods) {
        mods.remove(m)
        if (mods.isEmpty()) keyInput.plain = false
    } else {
        // First the switch, then the modifier: a word the keyboard was
        // composing goes out as it is, without the modifier.
        keyInput.plain = true
        mods.add(m)
    }
    paintMods()
}

internal fun SessionScreen.paintMods() {
    modButtons.forEach { (m, b) ->
        val on = m in mods
        b.setTextColor(if (on) Color.BLACK else Palette.TEXT)
        b.background = rounded(if (on) Color.WHITE else Palette.SURFACE2, act.dp(10).toFloat())
    }
}

/** Takes the sticky modifiers (they apply once). */
internal fun SessionScreen.takeMods(): List<String> {
    if (mods.isEmpty()) return emptyList()
    val m = mods.toList()
    mods.clear()
    paintMods()
    // The keyboard goes back to normal typing once the key that took them
    // is done (this is often called while the keyboard hands it over).
    main.post { if (mods.isEmpty()) keyInput.plain = false }
    return m
}

internal fun SessionScreen.pressKey(k: String) = sendKey(k, takeMods())

internal fun SessionScreen.pathName(): String = when {
    via == "lan" -> "局域网直连"
    path.isNotEmpty() -> path
    else -> "已连接"
}

internal fun SessionScreen.connectTime(): String = "%.2f 秒".format(Locale.ROOT, connectMs / 1000.0)

internal fun SessionScreen.infoLine(): String {
    val p = if (connected) pathName() else "未连接"
    val r = if (rtt >= 0) " · ${rtt}ms" else ""
    val c = if (connected && connectMs >= 0) " · 连接用时 ${connectTime()}" else ""
    val s = if (hostScale > 0) " · 缩放 $hostScale%" else ""
    return "$p$r$c · 电脑屏幕 ${sentW}×${sentH}$s"
}

internal fun SessionScreen.updateStatus() {
    if (!connected) return
    if (SystemClock.uptimeMillis() < showTimeUntil && connectMs >= 0) {
        statusPill.text = "${pathName()} · 用时 ${connectTime()}"
        return
    }
    val p = pathName()
    statusPill.text = if (rtt >= 0) "$p · ${rtt}ms" else p
}

internal fun SessionScreen.showOverlay(msg: String) {
    overlayText.text = msg
    overlay.visible(true)
}

internal fun SessionScreen.hideSystemBars() {
    if (Build.VERSION.SDK_INT >= 30) {
        act.window.setDecorFitsSystemWindows(false)
        act.window.insetsController?.let {
            it.hide(WindowInsets.Type.systemBars())
            it.systemBarsBehavior = WindowInsetsController.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE
        }
    } else {
        @Suppress("DEPRECATION")
        act.window.decorView.systemUiVisibility = (View.SYSTEM_UI_FLAG_IMMERSIVE_STICKY or View.SYSTEM_UI_FLAG_FULLSCREEN
            or View.SYSTEM_UI_FLAG_HIDE_NAVIGATION or View.SYSTEM_UI_FLAG_LAYOUT_STABLE)
    }
}
