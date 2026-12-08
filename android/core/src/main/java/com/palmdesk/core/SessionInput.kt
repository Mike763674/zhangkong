package com.palmdesk.core

import android.graphics.RectF
import android.os.SystemClock
import android.util.Log
import android.view.Choreographer
import android.view.MotionEvent
import android.view.ViewConfiguration
import android.widget.Toast
import com.palmdesk.core.SessionScreen.Companion.SC_WATCH_AFTER_MS
import com.palmdesk.core.SessionScreen.Companion.TAG
import com.palmdesk.core.SessionScreen.Companion.WHEEL_PER_DP
import java.nio.ByteBuffer
import java.util.Locale
import kotlin.math.hypot
import kotlin.math.max
import kotlin.math.min
import org.json.JSONArray
import org.json.JSONObject
import org.webrtc.DataChannel

/*
 * Fingers on the picture: the pointer (mouse mode), taps and drags, two
 * fingers scrolling or zooming, real touches (touch mode), and what goes out
 * to the PC on the control channel.
 * These are SessionScreen's own functions, kept in a file of their own; what
 * they remember lives in SessionScreen.
 */

/** The picture's rectangle inside the video holder (before zoom). */
internal fun SessionScreen.contentRect(): RectF {
    val vw = videoHolder.width.toFloat()
    val vh = videoHolder.height.toFloat()
    val fw = (if (pcW > 0) pcW else if (frameW > 0) frameW else sentW).toFloat()
    val fh = (if (pcH > 0) pcH else if (frameH > 0) frameH else sentH).toFloat()
    if (vw <= 0 || vh <= 0 || fw <= 0 || fh <= 0) return RectF(0f, 0f, max(vw, 1f), max(vh, 1f))
    val s = min(vw / fw, vh / fh)
    val dw = fw * s
    val dh = fh * s
    return RectF((vw - dw) / 2, (vh - dh) / 2, (vw + dw) / 2, (vh + dh) / 2)
}

internal fun SessionScreen.pcSize(): Pair<Int, Int> {
    val w = if (pcW > 0) pcW else if (frameW > 0) frameW else sentW
    val h = if (pcH > 0) pcH else if (frameH > 0) frameH else sentH
    return max(w, 1) to max(h, 1)
}

internal fun SessionScreen.clampPan() {
    val w = stage.width.toFloat()
    val h = stage.height.toFloat()
    panX = panX.coerceIn(min(0f, w - w * zoom), 0f)
    panY = panY.coerceIn(min(0f, h - h * zoom), 0f)
}

internal fun SessionScreen.resetZoom() {
    zoom = 1f
    panX = 0f
    panY = 0f
    applyTransform()
}

internal fun SessionScreen.ensureCursor() {
    if (curX >= 0) return
    val (w, h) = pcSize()
    curX = w / 2.0
    curY = h / 2.0
}

/** When zoomed in, keeps the pointer in view by moving the picture: in
 *  the part of the stage that shows, above the keyboard and the rail. */
internal fun SessionScreen.followCursor() {
    if (zoom <= 1f) return
    val (w, h) = pcSize()
    val cr = contentRect()
    // Where the pointer is drawn (see placeCursor): the keyboard lifts the
    // picture by imePan.
    val sx = panX + zoom * (cr.left + (curX / w * cr.width()).toFloat())
    val sy = panY - imePan + zoom * (cr.top + (curY / h * cr.height()).toFloat())
    val mx = stage.width * 0.12f
    val my = stage.height * 0.12f
    val bottom = max(my, stage.height - coveredBelow() - my)
    if (sx < mx) panX += mx - sx
    if (sx > stage.width - mx) panX -= sx - (stage.width - mx)
    if (sy < my) panY += my - sy else if (sy > bottom) panY -= sy - bottom
    clampPan()
    applyTransform()
}

internal fun SessionScreen.onTouch(e: MotionEvent) {
    pictureBusy = e.actionMasked != MotionEvent.ACTION_UP && e.actionMasked != MotionEvent.ACTION_CANCEL
    if (mouseMode) onMouseTouch(e) else onDirectTouch(e)
}

internal fun SessionScreen.onMouseTouch(e: MotionEvent) {
    when (e.actionMasked) {
        MotionEvent.ACTION_DOWN -> {
            stopFling()
            if (spActive) endPanScroll()
            if (scGlide) scStop() // touching stops a glide, as on a phone
            gActive = true
            gDownX = e.x
            gDownY = e.y
            gLastX = e.x
            gLastY = e.y
            gLastT = e.eventTime
            gMoved = false
            gMax = 1
            gLifted = false
            gArmed = false
            gDrag = false
            twoMode = 0
            twoA = -1
            twoB = -1
            main.postDelayed(longPress, ViewConfiguration.getLongPressTimeout().toLong())
        }
        MotionEvent.ACTION_POINTER_DOWN -> {
            gMax = max(gMax, e.pointerCount)
            main.removeCallbacks(longPress)
            gArmed = false // a finger held still, then a second one: two fingers, not a drag
            if (!gDrag && twoA < 0 && e.pointerCount >= 2) startTwo(e)
        }
        MotionEvent.ACTION_MOVE -> {
            if (twoA >= 0) {
                moveTwo(e)
            } else if (e.pointerCount == 1 && gMax == 1) {
                val x = e.x
                val y = e.y
                val far = hypot(x - gDownX, y - gDownY)
                if (!gMoved && far > slop) {
                    gMoved = true
                    main.removeCallbacks(longPress)
                }
                if (gArmed && far > slop / 2) {
                    gArmed = false
                    gDrag = true
                    sendButton("l", "d")
                }
                if (gMoved || gDrag) moveBy(x - gLastX, y - gLastY, e.eventTime - gLastT)
                gLastX = x
                gLastY = y
                gLastT = e.eventTime
            }
        }
        MotionEvent.ACTION_POINTER_UP -> {
            val id = e.getPointerId(e.actionIndex)
            val two = twoA >= 0 && (id == twoA || id == twoB)
            if (canceledLift(e)) {
                // Taken back by the system. When every other finger went
                // the same way, the one left goes on alone (oneAgain comes
                // first: it reads where that finger was as one of two).
                if (e.pointerCount == 2 && !gLifted) oneAgain(e)
                if (two) dropTwo(e.eventTime)
            } else {
                gLifted = true
                if (two) endTwo(e)
            }
        }
        MotionEvent.ACTION_UP -> {
            main.removeCallbacks(longPress)
            gActive = false
            if (twoA >= 0) endTwo(e)
            if (spActive) endPanScroll()
            if (scActive) scEnd(e.eventTime)
            when {
                gDrag -> {
                    gDrag = false
                    sendButton("l", "u")
                }
                gArmed -> {
                    // Held still and let go: a click, as before.
                    gArmed = false
                    sendButton("l", "c")
                }
                // A tap, however long the finger stayed (also when it lifts
                // a moment before the long press would have armed a drag).
                gMax == 1 && !gMoved -> sendButton("l", "c")
            }
        }
        MotionEvent.ACTION_CANCEL -> {
            main.removeCallbacks(longPress)
            gActive = false
            gArmed = false
            twoA = -1
            twoB = -1
            if (spActive) endPanScroll()
            if (scActive) scEnd(e.eventTime)
            if (gDrag) {
                gDrag = false
                sendButton("l", "u")
            }
        }
    }
}

/** A second finger is down (anywhere: one hand or two, at once or a
 *  moment later): from here the two scroll or zoom, whichever their
 *  movement shows (see [TwoFinger.classify]). */
internal fun SessionScreen.startTwo(e: MotionEvent) {
    twoA = e.getPointerId(0)
    twoB = e.getPointerId(1)
    twoAX0 = e.getX(0)
    twoAY0 = e.getY(0)
    twoBX0 = e.getX(1)
    twoBY0 = e.getY(1)
    twoStart = e.eventTime
    twoMoved = 0f
    twoMoveT = 0L
    twoRebased = false
    twoDist0 = hypot(twoAX0 - twoBX0, twoAY0 - twoBY0)
    lastDist = twoDist0
    twoMidX0 = (twoAX0 + twoBX0) / 2
    twoMidY0 = (twoAY0 + twoBY0) / 2
    lastMidX = twoMidX0
    lastMidY = twoMidY0
    twoMode = 0
    wheelX = 0.0
    wheelY = 0.0
    samples.clear()
}

internal fun SessionScreen.moveTwo(e: MotionEvent) {
    val ia = e.findPointerIndex(twoA)
    val ib = e.findPointerIndex(twoB)
    if (ia < 0 || ib < 0 || twoMode < 0) return
    val ax = e.getX(ia)
    val ay = e.getY(ia)
    val bx = e.getX(ib)
    val by = e.getY(ib)
    val d = hypot(ax - bx, ay - by)
    val mx = (ax + bx) / 2
    val my = (ay + by) / 2
    twoMoved = max(twoMoved, max(hypot(ax - twoAX0, ay - twoAY0), hypot(bx - twoBX0, by - twoBY0)))
    if (twoMode == 0) {
        if (!twoRebased && TwoFinger.rebase(hypot(ax - twoAX0, ay - twoAY0), hypot(bx - twoBX0, by - twoBY0), slop)) {
            twoRebased = true
            twoRAX = ax
            twoRAY = ay
            twoRBX = bx
            twoRBY = by
            twoRDist = d
            twoMoveT = 0L
        }
        val dax = ax - if (twoRebased) twoRAX else twoAX0
        val day = ay - if (twoRebased) twoRAY else twoAY0
        val dbx = bx - if (twoRebased) twoRBX else twoBX0
        val dby = by - if (twoRebased) twoRBY else twoBY0
        if (twoMoveT == 0L && max(hypot(dax, day), hypot(dbx, dby)) > slop) twoMoveT = e.eventTime
        val ms = if (twoMoveT == 0L) 0L else e.eventTime - twoMoveT
        twoMode = TwoFinger.classify(dax, day, dbx, dby, d - if (twoRebased) twoRDist else twoDist0, ms, slop)
        if (twoMode != 0) {
            // Catch up with the movement so far: the page (or the
            // zoom) stays with the fingers from where they landed.
            lastDist = twoDist0
            lastMidX = twoMidX0
            lastMidY = twoMidY0
            Log.i(TAG, "two fingers: ${if (twoMode == 1) "scroll" else "zoom"}, decided ${e.eventTime - twoStart} ms after both were down, ${twoMoved.toInt()} px in")
        }
    }
    when (twoMode) {
        1 -> when {
            touchScroll() -> panScroll(mx - lastMidX, my - lastMidY)
            hostV >= 4 -> scMove(mx - lastMidX, my - lastMidY, e.eventTime, mx, my)
            else -> scrollBy(mx - lastMidX, my - lastMidY, e.eventTime, mx, my)
        }
        2 -> pinch(if (lastDist > 0) d / lastDist else 1f, mx, my, mx - lastMidX, my - lastMidY)
    }
    lastDist = d
    lastMidX = mx
    lastMidY = my
}

/** One of the two fingers lifted: a scroll glides on, a zoom settles,
 *  and a quick tap of two fingers that hardly moved is a right click. */
internal fun SessionScreen.endTwo(e: MotionEvent) {
    when (twoMode) {
        0 -> if (e.eventTime - twoStart < 350 && twoMoved <= slop) sendButton("r", "c")
        1 -> when {
            spActive -> endPanScroll()
            scActive -> scEnd(e.eventTime)
            else -> startFling()
        }
        2 -> settleZoom()
    }
    twoMode = -1
    twoA = -1
    twoB = -1
}

/** One of the two fingers was taken back by the system (a palm, the hand
 *  holding the phone): the gesture stops here, with no right click and no
 *  glide. A scroll on the PC ends now, where it is: the finger that stays
 *  may move the pointer from here on (oneAgain). */
internal fun SessionScreen.dropTwo(t: Long) {
    if (twoMode == 2) settleZoom()
    samples.clear() // nothing to glide on
    if (spActive) endPanScroll(calledOff = true)
    if (scActive) scEnd(t)
    twoMode = -1
    twoA = -1
    twoB = -1
}

/** The system took back every finger but one as accidental touches (a
 *  palm brushing the screen while a finger taps, moves the pointer or
 *  drags): the gesture is that finger's alone again, from where it is now,
 *  as if the others had never touched. A tap still clicks when it lifts, a
 *  stroke moves the pointer, a drag goes on, and holding still can still
 *  start one. Called before dropTwo, which forgets the two fingers. */
internal fun SessionScreen.oneAgain(e: MotionEvent) {
    val i = 1 - e.actionIndex // the finger that stays
    val x = e.getX(i)
    val y = e.getY(i)
    // While it was one of two it was not followed: moved further than a
    // tap does since the second finger landed, it is no tap any more.
    val (x0, y0) = when (e.getPointerId(i)) {
        twoA -> twoAX0 to twoAY0
        twoB -> twoBX0 to twoBY0
        else -> gDownX to gDownY // not one of two (a drag; or the two were dropped already): from where the gesture began
    }
    if (hypot(x - x0, y - y0) > slop) gMoved = true
    gMax = 1
    gDownX = x
    gDownY = y
    gLastX = x
    gLastY = y
    gLastT = e.eventTime
    if (!gMoved && !gDrag) main.postDelayed(longPress, ViewConfiguration.getLongPressTimeout().toLong())
}

/** A finger lifted only because the system decided it touched by accident
 *  (MotionEvent.FLAG_CANCELED, on ACTION_POINTER_UP; Android 13 on, never
 *  set before): what it did is called off, not finished. */
internal fun canceledLift(e: MotionEvent) = (e.flags and MotionEvent.FLAG_CANCELED) != 0

/** Moves the pointer like a touchpad: slow strokes are precise, fast ones go far. */
internal fun SessionScreen.moveBy(dx: Float, dy: Float, dtMs: Long) {
    val (w, h) = pcSize()
    val cr = contentRect()
    if (cr.width() <= 1) return
    ensureCursor()
    val v = hypot(dx, dy) / density / max(dtMs, 1L) // dp per ms
    val accel = ((v - 0.05f) / 1.0f).coerceIn(0f, 1f)
    val gain = prefs.mouseSpeed * (0.5f + 1.5f * accel)
    val toPc = w / (cr.width() * zoom)
    curX = (curX + dx * gain * toPc).coerceIn(0.0, w - 1.0)
    curY = (curY + dy * gain * toPc).coerceIn(0.0, h - 1.0)
    placeCursor()
    followCursor()
    sendRaw("{\"t\":\"mv\",\"x\":${fmt(curX / max(w - 1, 1))},\"y\":${fmt(curY / max(h - 1, 1))}}")
}

internal fun SessionScreen.sendButton(b: String, a: String) {
    val (w, h) = pcSize()
    ensureCursor()
    val o = JSONObject().put("t", "mb").put("b", b).put("a", a)
        .put("x", curX / max(w - 1, 1)).put("y", curY / max(h - 1, 1))
    if (a != "u") {
        val m = takeMods()
        if (m.isNotEmpty()) o.put("m", JSONArray(m))
    }
    sendCtrl(o)
}

// Two-finger scrolling by touch: one touch contact on the PC, put down
// where the pointer is and moved 1:1 with the fingers. Apps scroll as on
// a touchscreen, following the fingers and gliding on after release.

internal fun SessionScreen.touchScroll() = prefs.scrollMode == "touch" && hostV >= 3

internal fun SessionScreen.sendSp(a: String) {
    val (w, h) = pcSize()
    sendRaw("{\"t\":\"sp\",\"a\":\"$a\",\"x\":${fmt(spX / max(w - 1, 1))},\"y\":${fmt(spY / max(h - 1, 1))}}")
}

internal fun SessionScreen.panScroll(dx: Float, dy: Float) {
    val (w, h) = pcSize()
    val cr = contentRect()
    if (cr.width() <= 1) return
    val toPc = w / (cr.width() * zoom)
    if (!spActive) {
        ensureCursor()
        spX = curX
        spY = curY
        spMoved = 0.0
        spActive = true
        sendSp("d")
    }
    var nx = spX + dx * toPc
    var ny = spY + dy * toPc
    if (nx < 1 || ny < 1 || nx > w - 2 || ny > h - 2) {
        // Out of room at the edge of the screen: grip again at the pointer.
        sendSp("u")
        spX = curX
        spY = curY
        sendSp("d")
        nx = spX + dx * toPc
        ny = spY + dy * toPc
    }
    spMoved += hypot(nx - spX, ny - spY)
    spX = nx.coerceIn(0.0, w - 1.0)
    spY = ny.coerceIn(0.0, h - 1.0)
    sendSp("m")
    spUntil = SystemClock.uptimeMillis() + 700
}

internal fun SessionScreen.endPanScroll(calledOff: Boolean = false) {
    if (!spActive) return
    spActive = false
    // A scroll too short to tell from a tap is called off, so it can
    // never click what is under the pointer; so is one cut short by the
    // system taking a finger back (dropTwo): its touch is canceled on the
    // PC too.
    sendSp(if (calledOff || spMoved < 40) "c" else "u")
    spUntil = SystemClock.uptimeMillis() + 700
}

internal fun SessionScreen.scWatchBegin() {
    scWatchEnd() // a scroll whose line was still waiting
    scGen++
    scShownN = 0
    scBegan = SystemClock.elapsedRealtime()
    scLift = 0L
    scTravel = 0f
    scSpeed = 0f
    scWatching = true
}

internal fun SessionScreen.scWatchLift(speed: Float) {
    if (!scWatching) return
    scLift = SystemClock.elapsedRealtime()
    scSpeed = speed
    val gen = scGen
    main.postDelayed({ if (gen == scGen) scWatchEnd() }, SC_WATCH_AFTER_MS)
}

internal fun SessionScreen.scWatchEnd() {
    if (!scWatching) return
    scWatching = false
    val n = min(scShownN, scShown.size)
    val lift = if (scLift > 0) scLift else SystemClock.elapsedRealtime()
    val sb = StringBuilder("scroll seen: fingers ${lift - scBegan} ms, ${scTravel.toInt()} px, let go at ${scSpeed.toInt()} px/s; $n pictures")
    if (n > 0) {
        var during = 0
        for (i in 0 until n) if (scShown[i] <= lift) during++
        sb.append(" ($during before the fingers lifted), the first after ${scShown[0] - scBegan} ms")
    }
    if (n > 1) {
        val waits = LongArray(n - 1) { scShown[it + 1] - scShown[it] }
        val sorted = waits.sortedArray()
        sb.append("; waits between them: half under ${sorted[sorted.size / 2]} ms, longest ${sorted.last()} ms, ${waits.count { it > 100 }} over 100 ms")
        if (waits.size <= 24) sb.append("; each: ${waits.joinToString(" ")}")
    }
    Diag.log(sb.toString())
}

internal fun SessionScreen.pcPerPx(): Float {
    val cr = contentRect()
    return if (cr.width() > 1) pcSize().first / (cr.width() * zoom) else 1f
}

// Two-finger scrolling as a smooth wheel that the PC paces and lets
// glide (protocol 4): this side only says how far the fingers moved, and
// how fast they were going when they lifted.

internal fun SessionScreen.scMove(dx: Float, dy: Float, t: Long, mx: Float, my: Float) {
    if (!scActive) {
        scActive = true
        scGlide = false
        samples.clear()
        sendRaw("{\"t\":\"sc\",\"a\":\"b\"}")
        scWatchBegin()
    }
    val k = pcPerPx()
    sendRaw("{\"t\":\"sc\",\"a\":\"m\",\"dx\":${fmt2(dx * k)},\"dy\":${fmt2(dy * k)}}")
    scTravel += hypot(dx, dy) * k
    addSample(t, mx, my)
}

internal fun SessionScreen.scEnd(t: Long) {
    if (!scActive) return
    scActive = false
    val (vx, vy) = releaseSpeed(t)
    val k = pcPerPx()
    sendRaw("{\"t\":\"sc\",\"a\":\"e\",\"dx\":${fmt2(vx * k)},\"dy\":${fmt2(vy * k)}}")
    scGlide = hypot(vx, vy) * k >= 150f
    scWatchLift(hypot(vx, vy) * k)
}

internal fun SessionScreen.scStop() {
    scGlide = false
    sendRaw("{\"t\":\"sc\",\"a\":\"x\"}")
}

/** Recent finger positions, timed from the gesture's start (a float
 *  cannot hold the uptime in milliseconds precisely). */
internal fun SessionScreen.addSample(t: Long, mx: Float, my: Float) {
    val rel = (t - twoStart).toFloat()
    samples.addLast(floatArrayOf(rel, mx, my))
    while (samples.size > 2 && rel - samples.first()[0] > 80) samples.removeFirst()
}

/** How fast the fingers were moving (px/s) when they lifted at t; zero
 *  when they had stopped before lifting. */
internal fun SessionScreen.releaseSpeed(t: Long): Pair<Float, Float> {
    if (samples.size < 2 || (t - twoStart) - samples.last()[0] > 50) return 0f to 0f
    val a = samples.first()
    val b = samples.last()
    val dt = (b[0] - a[0]) / 1000f
    if (dt < 0.008f) return 0f to 0f
    return (b[1] - a[1]) / dt to (b[2] - a[2]) / dt
}

internal fun SessionScreen.fmt2(v: Float) = "%.2f".format(Locale.US, v)

/** Two-finger scroll by mouse wheel steps sent from here (PCs before
 *  protocol 4). */
internal fun SessionScreen.scrollBy(dx: Float, dy: Float, t: Long, mx: Float, my: Float) {
    wheel(dx / density, dy / density)
    addSample(t, mx, my)
}

/** Sends a scroll of (dx, dy) dp of finger movement as wheel steps. */
internal fun SessionScreen.wheel(dxDp: Float, dyDp: Float) {
    wheelY += dyDp * WHEEL_PER_DP
    wheelX += -dxDp * WHEEL_PER_DP
    val iy = wheelY.toInt()
    val ix = wheelX.toInt()
    if (iy != 0 || ix != 0) {
        wheelY -= iy
        wheelX -= ix
        sendRaw("{\"t\":\"wh\",\"dy\":$iy,\"dx\":$ix}")
    }
}

// Momentum after a two-finger flick, like a laptop touchpad.

internal fun SessionScreen.startFling() {
    if (samples.size < 2) return
    val a = samples.first()
    val b = samples.last()
    val dt = b[0] - a[0]
    if (dt <= 0) return
    val vx = (b[1] - a[1]) / density / dt
    val vy = (b[2] - a[2]) / density / dt
    if (hypot(vx, vy) < 0.3f) return
    flingVX = vx
    flingVY = vy
    flingLast = SystemClock.uptimeMillis()
    flinging = true
    Choreographer.getInstance().postFrameCallback(flingFrame)
}

internal fun SessionScreen.stopFling() {
    flinging = false
    Choreographer.getInstance().removeFrameCallback(flingFrame)
}

/** Pinch: zooms the picture on the phone around the fingers. */
internal fun SessionScreen.pinch(factor: Float, mx: Float, my: Float, dmx: Float, dmy: Float) {
    val nz = (zoom * factor).coerceIn(1f, 4f)
    val lx = (mx - panX) / zoom
    val ly = (my - panY + imePan) / zoom
    panX = mx - lx * nz + dmx
    panY = my + imePan - ly * nz + dmy
    zoom = nz
    clampPan()
    applyTransform()
}

internal fun SessionScreen.settleZoom() {
    if (zoom < 1.06f) resetZoom()
}

/** Touch mode: real touches where the finger is. */
internal fun SessionScreen.onDirectTouch(e: MotionEvent) {
    when (e.actionMasked) {
        MotionEvent.ACTION_DOWN, MotionEvent.ACTION_POINTER_DOWN -> {
            val i = e.actionIndex
            pt("d", e.getPointerId(i), e.getX(i), e.getY(i))
        }
        MotionEvent.ACTION_MOVE -> for (i in 0 until e.pointerCount) pt("m", e.getPointerId(i), e.getX(i), e.getY(i))
        MotionEvent.ACTION_UP, MotionEvent.ACTION_POINTER_UP -> {
            val i = e.actionIndex
            pt(if (canceledLift(e)) "c" else "u", e.getPointerId(i), e.getX(i), e.getY(i))
        }
        MotionEvent.ACTION_CANCEL -> for (i in 0 until e.pointerCount) pt("c", e.getPointerId(i), e.getX(i), e.getY(i))
    }
}

internal fun SessionScreen.pt(a: String, id: Int, x: Float, y: Float) {
    val cr = contentRect()
    val lx = (x - panX) / zoom
    val ly = (y - panY + imePan) / zoom
    val nx = ((lx - cr.left) / cr.width()).coerceIn(0f, 1f)
    val ny = ((ly - cr.top) / cr.height()).coerceIn(0f, 1f)
    sendRaw("{\"t\":\"pt\",\"a\":\"$a\",\"id\":$id,\"x\":${fmt(nx.toDouble())},\"y\":${fmt(ny.toDouble())}}")
}

internal fun SessionScreen.fmt(v: Double) = "%.5f".format(Locale.US, v)

internal fun SessionScreen.sendKey(k: String, m: List<String>) {
    val o = JSONObject().put("t", "key").put("k", k)
    if (m.isNotEmpty()) o.put("m", JSONArray(m))
    sendCtrl(o)
}

/** Typed on the PC. Too big a piece for the control channel (an input
 *  method may put in a long copy at once) does not go: the user is told. */
internal fun SessionScreen.sendText(s: String): Boolean {
    val msg = textMessage("text", s) // SessionClip.kt
    if (msg == null) {
        Toast.makeText(act, TOO_BIG, Toast.LENGTH_LONG).show()
        return false
    }
    return sendRaw(msg)
}

internal fun SessionScreen.sendCtrl(o: JSONObject) = sendRaw(o.toString())

internal fun SessionScreen.sendRaw(s: String): Boolean {
    val dc = ctrl ?: return false
    if (dc.state() != DataChannel.State.OPEN) return false
    val b = s.toByteArray(Charsets.UTF_8)
    if (b.size > CTRL_MAX_BYTES) {
        Diag.log("ctrl: a message of ${b.size} bytes not sent, too big for the channel")
        return false
    }
    return dc.send(DataChannel.Buffer(ByteBuffer.wrap(b), false))
}
