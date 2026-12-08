package com.palmdesk.core

import android.os.Build
import android.os.SystemClock
import kotlin.math.max
import kotlin.math.min
import kotlin.math.roundToInt
import org.json.JSONObject

/*
 * The size of the PC's screen for this phone (it follows the stage, and a
 * fold or a turn), and how many pictures a second to ask for.
 * These are SessionScreen's own functions, kept in a file of their own; what
 * they remember lives in SessionScreen.
 */

/** Changes only when the phone itself rotates or folds, not for the keyboard. */
internal fun SessionScreen.currentScreenKey(): String {
    val c = act.resources.configuration
    return "${c.screenWidthDp}x${c.screenHeightDp}-${c.orientation}"
}

internal fun SessionScreen.stageSize(): Pair<Int, Int> {
    var w = stage.width
    var h = stage.height
    w -= w % 2
    h -= h % 2
    return w to h
}

/** The stage size in the other orientation, so a rotation needs no driver reload. */
internal fun SessionScreen.rotatedStage(): Pair<Int, Int> {
    var w = stage.height + dock.height
    var h = stage.width - dock.height
    w -= w % 2
    h -= h % 2
    return w to h
}

internal fun SessionScreen.scale(): Int {
    if (prefs.scale > 0) return prefs.scale
    val s = (act.resources.displayMetrics.density * 60f / 25f).roundToInt() * 25
    return s.coerceIn(100, 300)
}

internal fun SessionScreen.onStageChanged() {
    resetZoom()
    if (sid.isEmpty()) {
        maybeConnect()
        return
    }
    val key = currentScreenKey()
    val now = SystemClock.uptimeMillis()
    if (connected && key != screenKey) {
        screenKey = key
        displayWatchUntil = now + 1500
    }
    if (connected && now < displayWatchUntil) {
        // A fold or a turn passes through sizes the phone does not stay
        // at, and each one would cost the PC a display change: the PC
        // hears the size once it has held still for a moment.
        main.removeCallbacks(displaySettled)
        main.postDelayed(displaySettled, 350)
    }
    layoutOverlays()
}

internal fun SessionScreen.sendDisplay(force: Boolean) {
    val (w, h) = stageSize()
    if (w < 320 || h < 320) return
    if (!force && w == sentW && h == sentH) return
    sentW = w
    sentH = h
    sendCtrl(JSONObject().put("t", "display").put("w", w).put("h", h).put("scale", scale()).put("fps", askFps(w, h, via == "lan")))
}

// How many pictures a second: the PC's display for this phone runs at 60
// or 120 Hz and sends up to that many (protocol 8 hosts that know "fps";
// older ones send 60 whatever is asked). 120 is asked for when this
// phone's screen refreshes that fast and its video decoder is said to
// keep up at this size; the screen is then asked to stay at its highest
// rate while the session shows.

/** The highest refresh rate among the screen's modes of its current
 *  size, and that mode's id. */
internal fun SessionScreen.screenTop(): Pair<Float, Int> = try {
    val d = if (Build.VERSION.SDK_INT >= 30) act.display else @Suppress("DEPRECATION") act.windowManager.defaultDisplay
    if (d == null) 60f to 0 else {
        val cur = d.mode
        var best = cur
        for (m in d.supportedModes) {
            if (m.physicalWidth == cur.physicalWidth && m.physicalHeight == cur.physicalHeight && m.refreshRate > best.refreshRate) best = m
        }
        best.refreshRate to best.modeId
    }
} catch (_: Exception) {
    60f to 0
}

/** Whether a hardware H.265 decoder says it takes w×h at fps (either
 *  way up: decoders state their limits for landscape). */
internal fun SessionScreen.decoderTakes(w: Int, h: Int, fps: Int): String? = try {
    var found: String? = null
    for (info in android.media.MediaCodecList(android.media.MediaCodecList.REGULAR_CODECS).codecInfos) {
        if (info.isEncoder || info.supportedTypes.none { it.equals("video/hevc", true) }) continue
        val soft = if (Build.VERSION.SDK_INT >= 29) info.isSoftwareOnly else info.name.startsWith("OMX.google.") || info.name.startsWith("c2.android.")
        if (soft) continue
        val vc = info.getCapabilitiesForType("video/hevc").videoCapabilities ?: continue
        val ok = try {
            vc.areSizeAndRateSupported(w, h, fps.toDouble())
        } catch (_: Exception) {
            false
        } || try {
            vc.areSizeAndRateSupported(h, w, fps.toDouble())
        } catch (_: Exception) {
            false
        }
        if (ok) {
            found = info.name
            break
        }
    }
    found
} catch (_: Exception) {
    null
}

internal fun SessionScreen.fpsKey(w: Int, h: Int, fps: Int) = fps.toLong().shl(40) or w.toLong().shl(20) or h.toLong()

internal fun SessionScreen.decoderFor(w: Int, h: Int, fps: Int): String? {
    val key = fpsKey(w, h, fps)
    fpsDecoders[key]?.let { return it.ifEmpty { null } }
    // A decoder that takes a larger picture of the same shape takes this one.
    for ((k, v) in fpsDecoders) {
        if (v.isNotEmpty() && k.shr(40).toInt() == fps && (k.shr(20) and 0xFFFFF) >= w && (k and 0xFFFFF) >= h) return v
    }
    val name = decoderTakes(w, h, fps)
    fpsDecoders[key] = name ?: ""
    return name
}

/** Asks the decoders about the whole screen at 120 and 90 a second, off
 *  the main thread, so that connecting does not wait for it. */
internal fun SessionScreen.warmFps() {
    Thread {
        try {
            val d = if (Build.VERSION.SDK_INT >= 30) act.display else @Suppress("DEPRECATION") act.windowManager.defaultDisplay
            val m = d?.mode ?: return@Thread
            val w = min(m.physicalWidth, m.physicalHeight)
            val h = max(m.physicalWidth, m.physicalHeight)
            for (fps in intArrayOf(120, 90)) fpsDecoders[fpsKey(w, h, fps)] = decoderTakes(w, h, fps) ?: ""
        } catch (_: Exception) {
        }
    }.start()
}

/** What to ask the PC for at w×h (60, 90 or 120), and the screen with
 *  it. local: the connection is (or is being made) over the local
 *  network. More than 60 is asked for only there: over the internet the
 *  PC keeps every picture to its share of the bitrate, and at 120 a
 *  second that share is half as much for a picture of a terminal flying
 *  past, which changes 60 times a second either way. Left to itself
 *  ("自动") this asks for what the screen refreshes at when a hardware
 *  decoder says it keeps up at this size, and for the next lower step
 *  when not; "最高" (prefs.fps 120) asks for the screen's rate whatever
 *  the decoders say of themselves. */
internal fun SessionScreen.askFps(w: Int, h: Int, local: Boolean): Int {
    val (top, modeId) = screenTop()
    val screen = if (top >= 119f) 120 else if (top >= 89f) 90 else 60
    val a = min(w, h)
    val b = max(w, h)
    var decoder: String? = null
    val wish = when {
        prefs.fps == 60 || !local || screen == 60 -> 60
        prefs.fps >= 120 -> screen
        fpsDenied -> 60
        else -> {
            var got = 60
            for (fps in intArrayOf(120, 90)) {
                if (fps > screen) continue
                decoder = decoderFor(a, b, fps)
                if (decoder != null) {
                    got = fps
                    break
                }
            }
            got
        }
    }
    val why = "pictures a second: asking the PC for $wish at ${w}x$h (the screen does up to ${top.roundToInt()} Hz, ${
        when {
            prefs.fps == 60 -> "set to 60"
            !local -> "not on the local network"
            screen == 60 -> "so 60"
            prefs.fps >= 120 -> "set to the screen's most"
            fpsDenied -> "the screen stayed at 60 when asked"
            else -> "decoder for $wish: ${decoder ?: "none says it takes more"}"
        }
    })"
    if (why != fpsWhy) {
        fpsWhy = why
        Diag.log(why)
    }
    fpsAsked = wish
    // More than 60 (on connecting, or later, for another size or setting):
    // whether the screen goes along is seen to in a moment.
    if (wish > 60) checkRateLater()
    // The screen at its highest rate while more than 60 come, at its own
    // choice otherwise.
    try {
        val lp = act.window.attributes
        val want = if (wish > 60) modeId else 0
        if (lp.preferredDisplayModeId != want) {
            lp.preferredDisplayModeId = want
            act.window.attributes = lp
        }
    } catch (_: Exception) {
    }
    return wish
}

/** The screen's refresh rate is the system's to choose again. */
internal fun SessionScreen.screenRateBack() {
    try {
        val lp = act.window.attributes
        if (lp.preferredDisplayModeId != 0) {
            lp.preferredDisplayModeId = 0
            act.window.attributes = lp
        }
    } catch (_: Exception) {
    }
}

/** How long the screen is given to change its rate before it is looked at. */
private const val RATE_CHECK_MS = 2500L

/** checkScreenRate in a moment: once, however often this is asked (for
 *  each connection's first picture, and whenever more than 60 are asked
 *  for). */
internal fun SessionScreen.checkRateLater() {
    main.removeCallbacks(rateCheck)
    main.postDelayed(rateCheck, RATE_CHECK_MS)
}

/** A moment after more than 60 a second were asked for: does the screen
 *  go along? A phone set to 60 Hz, or saving power, does not, and would
 *  drop every other picture. */
internal fun SessionScreen.checkScreenRate() {
    if (destroyed || !connected || fpsAsked <= 60 || prefs.fps != 0) return
    if (background || SystemClock.elapsedRealtime() - frontAt < RATE_CHECK_MS) {
        // Out of sight, the screen runs at what the app in front wants
        // (and coming back takes it a moment): looked at once this app
        // has been in front for a while.
        checkRateLater()
        return
    }
    val now = try {
        (if (Build.VERSION.SDK_INT >= 30) act.display else @Suppress("DEPRECATION") act.windowManager.defaultDisplay)?.refreshRate ?: 60f
    } catch (_: Exception) {
        60f
    }
    if (now < fpsAsked - 12f) {
        fpsDenied = true
        Diag.log("pictures a second: the screen stays at ${now.roundToInt()} Hz though asked for more: 60 from the PC will do")
        sendDisplay(force = true)
    }
}
