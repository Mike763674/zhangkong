package com.palmdesk.core

import android.app.Activity
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.content.res.Configuration
import android.net.Uri
import android.graphics.Bitmap
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.view.Choreographer
import android.view.HapticFeedbackConstants
import android.view.KeyCharacterMap
import android.view.KeyEvent
import android.view.MotionEvent
import android.view.View
import android.view.ViewConfiguration
import android.view.ViewGroup
import android.view.WindowManager
import android.widget.BaseAdapter
import android.widget.FrameLayout
import android.widget.HorizontalScrollView
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.TextView
import android.widget.Toast
import com.palmdesk.api.Shell
import org.json.JSONArray
import org.json.JSONObject
import org.webrtc.CandidatePairChangeEvent
import org.webrtc.DataChannel
import org.webrtc.IceCandidate
import org.webrtc.MediaStream
import org.webrtc.PeerConnection
import org.webrtc.RtpTransceiver
import org.webrtc.SurfaceViewRenderer
import org.webrtc.VideoTrack
import java.security.SecureRandom
import java.util.Locale
import kotlin.math.abs
import kotlin.math.exp
import kotlin.math.hypot
import kotlin.math.max

/**
 * The remote session. The PC renders a screen exactly the size of the stage
 * (the area above the dock) and it is shown 1:1, with the phone's own UI on
 * top: the pointer, a dock (apps, windows, keyboard, shortcuts, display, end)
 * and sheets.
 *
 * Mouse mode treats the screen as a touchpad: one finger moves the pointer
 * (faster swipes go further), a tap clicks, two fingers tap for the right
 * button, scroll with momentum, or pinch to zoom the picture on the phone; a
 * long press grabs for dragging. Touch mode sends real touches instead.
 *
 * This file has what the session remembers, the screen's life (opened, to the
 * background and back, closed) and what reaches it from outside. Its other
 * functions are in files of their own, by what they are about: SessionUi (the
 * dock, the shortcut rail, the keys at the edge, the status line),
 * SessionSheets (apps, windows, display settings), SessionInput (the pointer,
 * touches, scrolling, what goes out to the PC), SessionDisplay (the screen's
 * size, pictures a second), SessionClip (clipboard and files), SessionConnect
 * (signaling, the WebRTC connection, trying again) and SessionCtrl (what the
 * PC says on the control channel).
 */
class SessionScreen(act: Activity, shell: Shell) : BaseScreen(act, shell), SigHub.Listener, LanLink.Listener, KeyInput.Sink {
    internal val prefs = Prefs(act)
    internal val identity = Identity.load(act)
    internal val hostId = prefs.hostId
    internal val hostPub = prefs.hostPub
    internal val main = Handler(Looper.getMainLooper())
    internal val density = act.resources.displayMetrics.density
    internal val slop = ViewConfiguration.get(act).scaledTouchSlop.toFloat()

    // Views.
    internal lateinit var root: FrameLayout
    internal lateinit var stage: FrameLayout
    internal lateinit var videoHolder: FrameLayout
    internal lateinit var renderer: SurfaceViewRenderer
    internal lateinit var cursor: CursorView
    internal lateinit var touchLayer: View
    internal lateinit var statusPill: TextView
    internal lateinit var composePill: TextView
    internal lateinit var overlay: LinearLayout
    internal lateinit var overlayText: TextView
    internal lateinit var dock: LinearLayout
    internal val dockButtons = HashMap<String, TextView>()
    internal lateinit var rail: HorizontalScrollView
    internal val modButtons = HashMap<String, TextView>()
    internal lateinit var keyInput: KeyInput
    internal lateinit var scrim: View
    internal lateinit var sheet: SheetLayout

    // WebRTC and signaling.
    internal var pc: PeerConnection? = null
    internal var ctrl: DataChannel? = null
    internal var sid = ""
    internal var remoteSet = false
    internal val pending = ArrayList<IceCandidate>()
    internal var connected = false
    internal var destroyed = false
    internal var attempts = 0
    internal var hardFailed = false
    internal var userEnded = false
    internal var background = false
    internal var rendererReady = false
    // The PC answers a request within half a second; on the local link the
    // connection comes within seconds of its accept (acceptTimedOut in
    // SessionConnect.kt).
    internal val acceptTimeout = Runnable { acceptTimedOut() }

    // The system may freeze the app once it is in the background: every
    // thread stands still, and (on the phones that do this) the app's
    // connections are closed underneath it. Nothing tells the app, but a beat
    // once a second shows it afterwards: a gap is how long it stood still.
    internal var beatAt = SystemClock.elapsedRealtime()
    internal var stoodAt = 0L  // when the last standstill ended
    internal var stoodFor = 0L // and how long it was
    internal var leftAt = 0L   // when the app went to the background
    internal var cutAt = 0L    // when a signaling link was found closed by the system
    internal var frontAt = 0L  // when the app came back to the front
    internal var frontClock = 0L // the same by the wall clock, which copies are timed by (see onPcClip)
    internal var focusAt = 0L  // when the window last took the focus (uptimeMillis; see mayReadClip)
    internal val beat = object : Runnable {
        override fun run() {
            noteBeat()
            main.postDelayed(this, 1000)
        }
    }

    // The direct link to the PC on the local network, tried first; the
    // server is the way when it is not there (away from home).
    internal var lan: LanLink? = null
    internal var lanState = LAN_NONE
    internal var lanFailedAt = 0L
    internal var via = "" // how this session's signaling goes: "lan" or "server"
    internal val lanGiveUp = Runnable {
        if (lanState == LAN_TRYING) {
            lan?.close()
            lan = null
            lanState = LAN_FAILED
            lanFailedAt = SystemClock.elapsedRealtime()
            maybeConnect()
        }
    }

    // How long connecting took, for the status line.
    internal var tOpen = 0L
    internal var tAttempt = 0L
    internal var connectMs = -1L
    internal var showTimeUntil = 0L

    // Screen and host state.
    internal var sentW = 0
    internal var sentH = 0
    internal var screenKey = ""
    @Volatile internal var frameW = 0
    @Volatile internal var frameH = 0
    internal var pcW = 0
    internal var pcH = 0
    internal var hostV = 0 // the PC's protocol, as it last said it (kept between connections)
    // The protocol the PC said it speaks on the connection under way: in its
    // hello on that connection's control channel, which nobody but the PC can
    // write into. 0 until then, and again once the connection is let go of
    // (closePeer): unlike hostV, never what it said on an earlier connection.
    internal var hostSaid = 0
    internal var hostScale = 0
    internal var path = ""
    internal var rtt = -1L
    internal var warnedOldHost = false

    // Keyboard and overlays.
    internal var imeH = 0
    internal var imeShown = false
    internal var autoShown = false
    internal var field: FloatArray? = null // focused text field on the PC: x, y, w, h (0..1)
    internal val mods = LinkedHashSet<String>()
    internal var deadAccent = 0 // a hardware keyboard's dead key (^ on a German one), waiting for its letter
    internal var openSheetName = ""
    internal var imePan = 0f

    // Pointer (mouse mode) and zoom.
    internal var curX = -1.0
    internal var curY = -1.0
    internal var zoom = 1f
    internal var panX = 0f
    internal var panY = 0f

    // Apps and windows panels.
    internal var apps: JSONArray? = null
    internal var appsAt = 0L
    internal var appsAdapter: AppsAdapter? = null
    internal var appsQuery = ""
    internal val iconAsked = HashSet<String>()
    internal val iconQueue = LinkedHashSet<String>()
    internal val iconViews = HashMap<String, MutableList<ImageView>>()
    internal val thumbs = LinkedHashMap<Long, Bitmap>() // the windows listed longest ago first (see "wins" in SessionCtrl.kt)
    internal val thumbViews = HashMap<Long, ImageView>()
    internal var winsBody: LinearLayout? = null

    internal val mouseMode get() = prefs.mode == "mouse" && hostV >= 2

    override fun onCreate(state: Bundle?) {
        tOpen = SystemClock.elapsedRealtime()
        if (hostId == null || hostPub == null) {
            act.finish()
            return
        }
        // First the things that take time, all at once: WebRTC, the direct
        // link to the PC, the server connection.
        Rtc.warm(act)
        startLan()
        SigHub.attach(act, this)
        beatAt = SystemClock.elapsedRealtime()
        main.postDelayed(beat, 1000)
        Icons.init(act)
        act.window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        if (Build.VERSION.SDK_INT >= 28) {
            act.window.attributes = act.window.attributes.apply {
                layoutInDisplayCutoutMode = WindowManager.LayoutParams.LAYOUT_IN_DISPLAY_CUTOUT_MODE_SHORT_EDGES
            }
        }
        // The keyboard never comes back by itself (after a dialog, on return
        // from the background): only a click on a PC text field or the
        // keyboard button brings it up.
        @Suppress("DEPRECATION")
        act.window.setSoftInputMode(
            (if (Build.VERSION.SDK_INT < 30) WindowManager.LayoutParams.SOFT_INPUT_ADJUST_PAN else WindowManager.LayoutParams.SOFT_INPUT_ADJUST_RESIZE)
                or WindowManager.LayoutParams.SOFT_INPUT_STATE_ALWAYS_HIDDEN
        )
        buildUi()
        hideSystemBars()
        screenKey = currentScreenKey()
        initRenderer()
        takeShared(act.intent)
        clipboard.addPrimaryClipChangedListener(clipListener)
        Thread { ShareScreen.clearOld(act) }.start()
        if (Build.VERSION.SDK_INT >= 24) {
            val sinceStart = tOpen - android.os.Process.getStartElapsedRealtime()
            if (sinceStart < 10_000) mark("app started ${sinceStart}ms before the session screen")
        }
    }

    // ============================== the screen's furniture (SessionUi.kt)

    // The keys at the left edge (how they behave: buildSideKeys in SessionUi.kt).
    internal lateinit var sideKeys: LinearLayout
    internal lateinit var sideArrow: TextView
    internal val sideButtons = ArrayList<View>()
    internal var sideOpen = false
    internal val sideFold = Runnable { setSideOpen(false) }
    internal var pictureBusy = false // a finger is on the picture
    internal var skDownY = 0f
    internal var skStartY = 0f
    internal var skDragging = false
    internal var skSpoiled = false

    // ============================ clipboard and files (SessionClip.kt)

    internal val clipboard by lazy { act.getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager }
    internal var pcHas: String? = null // the text on the PC's clipboard now, as far as the phone knows: its last copy, or what went there from here
    internal var pcHasAt = 0L // when pcHas went from here (elapsedRealtimeNanos) while the PC has not answered a ping sent after it; 0 once it has (see clipArrived)
    internal var pcClipAt = 0L // when the PC's clipboard last took something newer than the phone's copies: its own copy ("clip" or "pcclip", when the PC says it made it; also while this phone does not share its clipboard; once the phone's clipboard took it, then), text or files shared to it
    internal var pcClipWaits: PcCopy? = null // the PC's last copy of text, made while this app was away, waiting until the app may read the phone's clipboard to be weighed against the copy there (see onPcClip)
    internal var clipBase = 0L // when this screen first connected: older copies are sent only when pasting
    internal var clipTooBigAt = 0L // the copy (by its time) already said to be too big to go by itself
    internal var pasteTooBigAt = -1L // the copy (by its time) too big to go when pasting, said once: pasting again pastes what the PC has
    internal val clipListener = ClipboardManager.OnPrimaryClipChangedListener { main.post { pushPhoneClip(auto = true) } }
    internal var fileSender: FileSend? = null
    internal var pendingUris: List<Uri> = emptyList()
    internal var pendingText: String? = null
    internal var pendingTextAt = 0L // when pendingText went on this connection (elapsedRealtimeNanos): it waits until the PC answers a ping sent after it

    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        if (requestCode != REQ_PICK || resultCode != Activity.RESULT_OK || data == null) return
        val uris = ArrayList<Uri>()
        data.clipData?.let { c -> for (k in 0 until c.itemCount) c.getItemAt(k).uri?.let { uris.add(it) } }
        if (uris.isEmpty()) data.data?.let { uris.add(it) }
        if (uris.isNotEmpty()) {
            pendingUris = pendingUris + uris
            flushPending()
        }
    }

    override fun onNewIntent(intent: Intent) {
        act.intent = intent
        takeShared(intent)
        flushPending()
    }

    internal var panAnim: android.animation.ValueAnimator? = null

    /** Positions the rail and the typing preview above the dock or the keyboard,
     *  and slides the picture up so the place being typed into stays visible
     *  (smoothly, when the text field moved). */
    internal fun layoutOverlays(animate: Boolean = false) {
        if (!::dock.isInitialized) return
        val dockH = dock.height
        var y = max(imeH, dockH)
        if (rail.visibility == View.VISIBLE) {
            rail.translationY = -y.toFloat()
            y += rail.height
        }
        if (composePill.visibility == View.VISIBLE) composePill.translationY = -(y + act.dp(8)).toFloat()
        val covered = max(0, y - dockH)
        var pan = covered.toFloat()
        val f = field
        if (f != null && covered > 0) {
            val cr = contentRect()
            val fieldBottom = panY + zoom * (cr.top + (f[1] + f[3]) * cr.height())
            val visibleBottom = stage.height - covered
            pan = (fieldBottom - visibleBottom + act.dp(16)).coerceIn(0f, covered.toFloat())
        }
        panAnim?.cancel()
        if (animate && abs(pan - imePan) > 2f) {
            panAnim = android.animation.ValueAnimator.ofFloat(imePan, pan).apply {
                duration = 180
                addUpdateListener {
                    imePan = it.animatedValue as Float
                    applyTransform()
                }
                start()
            }
        } else {
            imePan = pan
            applyTransform()
        }
        markDock()
    }

    // ======================================== sheets (SessionSheets.kt)

    /**
     * The bottom sheet. Dragging it down (or flicking it down) closes it,
     * from anywhere on it; inside a list that is scrolled down, the list
     * scrolls back up first.
     */
    internal inner class SheetLayout(ctx: Context) : LinearLayout(ctx) {
        var scroller: View? = null
        private var downX = 0f
        private var downY = 0f
        private var dragging = false
        private var inScroller = false
        private var tracker: android.view.VelocityTracker? = null

        private fun hits(v: View?, x: Float, y: Float): Boolean {
            if (v == null || !v.isShown) return false
            val loc = IntArray(2)
            v.getLocationOnScreen(loc)
            return x >= loc[0] && x < loc[0] + v.width && y >= loc[1] && y < loc[1] + v.height
        }

        private fun track(e: MotionEvent) {
            val t = tracker ?: android.view.VelocityTracker.obtain().also { tracker = it }
            val ev = MotionEvent.obtain(e)
            ev.setLocation(e.rawX, e.rawY)
            t.addMovement(ev)
            ev.recycle()
        }

        override fun onInterceptTouchEvent(e: MotionEvent): Boolean {
            when (e.actionMasked) {
                MotionEvent.ACTION_DOWN -> {
                    downX = e.rawX
                    downY = e.rawY
                    dragging = false
                    inScroller = hits(scroller, e.rawX, e.rawY)
                    tracker?.clear()
                    track(e)
                }
                MotionEvent.ACTION_MOVE -> {
                    track(e)
                    val dy = e.rawY - downY
                    val dx = e.rawX - downX
                    val listCanScroll = inScroller && scroller?.canScrollVertically(-1) == true
                    if (dy > slop && dy > abs(dx) * 1.5f && !listCanScroll) {
                        dragging = true
                        downY += slop
                        return true
                    }
                }
            }
            return false
        }

        override fun onTouchEvent(e: MotionEvent): Boolean {
            track(e)
            when (e.actionMasked) {
                MotionEvent.ACTION_DOWN -> {
                    downX = e.rawX
                    downY = e.rawY
                    dragging = false
                }
                MotionEvent.ACTION_MOVE -> {
                    val dy = e.rawY - downY
                    if (!dragging && dy > slop) {
                        dragging = true
                        downY += slop
                    }
                    if (dragging) {
                        translationY = max(0f, e.rawY - downY)
                        scrim.alpha = (1f - translationY / max(height, 1)).coerceIn(0.2f, 1f)
                    }
                }
                MotionEvent.ACTION_UP, MotionEvent.ACTION_CANCEL -> {
                    val t = tracker
                    t?.computeCurrentVelocity(1000)
                    val v = t?.yVelocity ?: 0f
                    t?.recycle()
                    tracker = null
                    if (dragging) {
                        if (translationY > height * 0.22f || v > 1100 * density) {
                            closeSheet()
                        } else {
                            scrim.alpha = 1f
                            animate().translationY(0f).setDuration(160).start()
                        }
                    }
                    dragging = false
                }
            }
            return true
        }
    }

    internal inner class AppsAdapter : BaseAdapter() {
        private var rows: List<Any> = emptyList()
        private var cols = 4

        fun rebuild() {
            val list = apps
            val width = (sheet.width.takeIf { it > 0 } ?: root.width) - act.dp(28)
            cols = max(4, width / act.dp(80))
            val out = ArrayList<Any>()
            if (list == null) {
                out.add("正在读取电脑上的应用…")
            } else {
                val q = appsQuery.trim().lowercase(Locale.ROOT)
                for ((group, title) in listOf("desktop" to "桌面", "apps" to "全部应用")) {
                    val items = (0 until list.length()).map { list.getJSONObject(it) }
                        .filter { it.optString("group") == group && (q.isEmpty() || it.optString("name").lowercase(Locale.ROOT).contains(q)) }
                    if (items.isEmpty()) continue
                    out.add(title)
                    items.chunked(cols).forEach { out.add(it) }
                }
                if (out.isEmpty()) out.add("没有找到")
            }
            rows = out
            notifyDataSetChanged()
        }

        override fun getCount() = rows.size
        override fun getItem(i: Int): Any = rows[i]
        override fun getItemId(i: Int) = i.toLong()
        override fun getViewTypeCount() = 2
        override fun getItemViewType(i: Int) = if (rows[i] is String) 0 else 1
        override fun isEnabled(i: Int) = false

        override fun getView(i: Int, convert: View?, parent: ViewGroup): View {
            val item = rows[i]
            if (item is String) {
                val tv = convert as? TextView ?: act.text("", 13f, Palette.TEXT3).apply { setPadding(act.dp(4), act.dp(10), 0, act.dp(6)) }
                tv.text = item
                return tv
            }
            @Suppress("UNCHECKED_CAST")
            val items = item as List<JSONObject>
            val row = (convert as? LinearLayout)?.takeIf { it.childCount == cols } ?: LinearLayout(act).apply {
                orientation = LinearLayout.HORIZONTAL
                repeat(cols) { addView(newCell(), LinearLayout.LayoutParams(0, WRAP, 1f)) }
            }
            for (c in 0 until cols) bindCell(row.getChildAt(c) as LinearLayout, items.getOrNull(c))
            return row
        }
    }

    internal val flushIcons = Runnable {
        while (iconQueue.isNotEmpty()) {
            val batch = iconQueue.take(60)
            iconQueue.removeAll(batch.toSet())
            sendCtrl(JSONObject().put("t", "icons").put("keys", JSONArray(batch)))
        }
    }

    internal val refreshApps = Runnable { appsAdapter?.notifyDataSetChanged() }

    // Display settings.
    internal val scaleSteps = intArrayOf(100, 125, 150, 175, 200, 225, 250, 300)
    internal val qualities = listOf("高清" to 12_000_000, "标准" to 8_000_000, "流畅" to 4_000_000, "省流量" to 2_000_000)

    // Sees each connection's first decoded picture (the renderer reports
    // only its very first one). One per connection, made with it (see
    // PeerEvents), and only the current one's counts: an old connection
    // goes on decoding for a moment while it is taken apart on the side,
    // and its last pictures are not the next one's first.
    internal inner class FrameWatch : org.webrtc.VideoSink {
        @Volatile private var got = false

        override fun onFrame(frame: org.webrtc.VideoFrame) {
            if (frameWatch !== this) return
            if (scWatching) {
                val n = scShownN
                if (n < scShown.size) {
                    scShown[n] = SystemClock.elapsedRealtime()
                    scShownN = n + 1
                }
            }
            if (!got) {
                got = true
                main.post { if (frameWatch === this@FrameWatch) onFirstFrame() }
            }
        }
    }
    @Volatile internal var frameWatch: FrameWatch? = null // the current connection's

    override fun onWindowFocusChanged(hasFocus: Boolean) {
        if (!hasFocus) return
        focusAt = SystemClock.uptimeMillis()
        hideSystemBars()
        // Back from another app: what was copied there goes to the PC (a
        // phone lets an app read the clipboard only while it has the focus),
        // unless the PC tells of a newer copy of its own meanwhile, which
        // comes here then (pushPhoneClip weighs one that waits first). The
        // PC's word may still be on its way (it looks at its clipboard as
        // the app is back, "vis"): then the two cross, and a PC from
        // protocol 9 on keeps its own copy when newer, as the push says how
        // old the phone's is; its word puts that one here (onPcClip).
        main.postDelayed({ pushPhoneClip(auto = true) }, CLIP_FOCUS_MS)
    }

    override fun onConfigurationChanged(config: Configuration) {
        main.post { hideSystemBars() }
    }

    internal var backHinted = false

    override fun onBackPressed(): Boolean {
        when {
            openSheetName.isNotEmpty() -> closeSheet()
            imeShown -> keyInput.hide()
            zoom > 1f -> resetZoom()
            connected -> {
                // Back keeps the session, like Home: coming back is instant.
                // Only 结束 ends it.
                if (!backHinted) {
                    backHinted = true
                    Toast.makeText(act, "掌控在后台保持连接，回来马上能用；要断开请点「结束」", Toast.LENGTH_LONG).show()
                }
                act.moveTaskToBack(true)
            }
            else -> {
                prefs.sessionEnded = true
                return false
            }
        }
        return true
    }

    override fun onStart() {
        if (!background) return
        background = false
        noteBeat()
        val now = SystemClock.elapsedRealtime()
        frontAt = now
        frontClock = System.currentTimeMillis()
        val stood = leftAt != 0L && stoodAt >= leftAt
        val cut = leftAt != 0L && cutAt >= leftAt
        Diag.log("back in front after ${tenths(now - leftAt)} s" + (if (stood) ", frozen for ${tenths(stoodFor)} s of it" else "") + (if (cut) ", a link was closed by the system" else ""))
        if (stood || cut) {
            val asleepSince = if (stood) stoodAt - stoodFor else leftAt
            if (startOver(asleepSince)) return
            // Nothing to start over (the old connection had already been
            // given up as the app woke): the link to the server from before
            // the standstill is not to be trusted either.
            stoodAt = 0L
            cutAt = 0L
            SigHub.renew(asleepSince)
        }
        SigHub.kick()
        when {
            connected -> {
                sendCtrl(JSONObject().put("t", "vis").put("on", true))
                // Not frozen, as far as the beat shows. The session may still
                // be gone without this app having heard of it: ask the PC.
                probe("back in front")
            }
            !hardFailed && sid.isEmpty() -> {
                tOpen = SystemClock.elapsedRealtime()
                connectMs = -1
                startLan()
                reconnect()
            }
        }
    }

    override fun onStop() {
        if (act.isFinishing) return
        background = true
        noteBeat()
        leftAt = SystemClock.elapsedRealtime()
        Diag.log("to the background" + if (connected) "" else " (not connected)")
        // The connection stays (a foreground service keeps the app awake);
        // the PC stops the video after a minute out of sight.
        if (connected) {
            prefs.sessionAt = System.currentTimeMillis()
            flushDiag()
            sendCtrl(JSONObject().put("t", "vis").put("on", false))
        }
    }

    // ============================ the picture's place (SessionInput.kt)

    internal fun applyTransform() {
        if (!::videoHolder.isInitialized) return
        videoHolder.scaleX = zoom
        videoHolder.scaleY = zoom
        videoHolder.translationX = panX
        videoHolder.translationY = panY - imePan
        placeCursor()
    }

    /** Draws the pointer where the PC's pointer is. */
    internal fun placeCursor() {
        if (!::cursor.isInitialized) return
        if (!mouseMode || !connected) {
            cursor.moveTo(-1f, -1f)
            return
        }
        ensureCursor()
        val (w, h) = pcSize()
        val cr = contentRect()
        val lx = cr.left + ((curX + 0.5) / w * cr.width()).toFloat()
        val ly = cr.top + ((curY + 0.5) / h * cr.height()).toFloat()
        cursor.moveTo(panX + zoom * lx, panY - imePan + zoom * ly)
    }

    // ============================ fingers on the picture (SessionInput.kt)

    // Gesture state.
    internal var gActive = false
    internal var gDownX = 0f
    internal var gDownY = 0f
    internal var gLastX = 0f
    internal var gLastY = 0f
    internal var gLastT = 0L
    internal var gMoved = false
    internal var gMax = 1
    internal var gLifted = false // a finger lifted while another stayed down (not one the system took back)
    internal var gArmed = false // held still: a drag starts once the finger moves
    internal var gDrag = false // the left button is down for a drag
    // Two fingers, followed by pointer id from when the second one lands.
    internal var twoMode = 0 // 0 undecided, 1 scroll, 2 pinch, -1 over
    internal var twoA = -1
    internal var twoB = -1
    internal var twoStart = 0L
    internal var twoAX0 = 0f
    internal var twoAY0 = 0f
    internal var twoBX0 = 0f
    internal var twoBY0 = 0f
    internal var twoMoved = 0f // the most either finger moved
    internal var twoMoveT = 0L // when they started to move (0: not yet)
    internal var twoRebased = false // judged from where the late finger started
    internal var twoRAX = 0f
    internal var twoRAY = 0f
    internal var twoRBX = 0f
    internal var twoRBY = 0f
    internal var twoRDist = 0f
    internal var twoDist0 = 0f
    internal var twoMidX0 = 0f
    internal var twoMidY0 = 0f
    internal var lastDist = 0f
    internal var lastMidX = 0f
    internal var lastMidY = 0f
    internal var wheelY = 0.0
    internal var wheelX = 0.0
    internal val samples = ArrayDeque<FloatArray>()

    internal val longPress = Runnable {
        if (gActive && !gMoved && gMax == 1 && !gDrag && !gArmed) {
            // The button goes down when the finger moves, so a second
            // finger can still make this a two-finger gesture.
            gArmed = true
            touchLayer.performHapticFeedback(HapticFeedbackConstants.LONG_PRESS)
        }
    }

    // Two-finger scrolling by touch (panScroll in SessionInput.kt).
    internal var spActive = false
    internal var spX = 0.0
    internal var spY = 0.0
    internal var spMoved = 0.0
    internal var spUntil = 0L // PC pointer reports are ignored until then

    // Two-finger scrolling as a wheel the PC paces (scMove in SessionInput.kt).
    internal var scActive = false
    internal var scGlide = false

    // How a two-finger scroll looked on this phone: when each picture came
    // while the fingers scrolled and for a moment after. What scrolls in
    // steps (a terminal) moves once per picture, so the waits between
    // pictures are how smooth it was. The PC's log gets a line per scroll.
    internal val scShown = LongArray(400)
    @Volatile internal var scWatching = false
    @Volatile internal var scShownN = 0
    internal var scBegan = 0L
    internal var scLift = 0L
    internal var scTravel = 0f
    internal var scSpeed = 0f
    internal var scGen = 0

    // Momentum after a two-finger flick (startFling in SessionInput.kt).
    internal var flingVX = 0f
    internal var flingVY = 0f
    internal var flingLast = 0L
    internal var flinging = false
    internal val flingFrame = object : Choreographer.FrameCallback {
        override fun doFrame(frameTimeNanos: Long) {
            if (!flinging) return
            val now = frameTimeNanos / 1_000_000
            val dt = (now - flingLast).coerceIn(1, 50)
            flingLast = now
            wheel(flingVX * dt, flingVY * dt)
            val decay = exp(-dt / 325.0).toFloat()
            flingVX *= decay
            flingVY *= decay
            if (hypot(flingVX, flingVY) > 0.03f) Choreographer.getInstance().postFrameCallback(this) else flinging = false
        }
    }

    // Keyboard (KeyInput.Sink): keys go straight to the PC.
    override fun text(s: String) {
        if (mods.isNotEmpty()) {
            val k = KeyInput.comboKey(s)
            if (k != null) {
                sendKey(k, takeMods())
                return
            }
            // Nothing the PC can press with the sticky modifiers (a Chinese
            // character, a word): typed as it is, and they stay on for the
            // next key instead of being used up for nothing.
        }
        sendText(s)
    }

    override fun key(k: String, mods: List<String>) = sendKey(k, if (mods.isEmpty()) takeMods() else mods)

    override fun composing(s: String) {
        composePill.text = s
        val show = s.isNotEmpty()
        if (show != (composePill.visibility == View.VISIBLE)) {
            composePill.visible(show)
            main.post { layoutOverlays() }
        }
    }

    override fun pasteFromPhone() {
        typePhoneClip() // SessionClip.kt
    }

    override fun dispatchKeyEvent(event: KeyEvent): Boolean {
        // A hardware keyboard on the phone types on the PC too.
        if (!connected || event.keyCode == KeyEvent.KEYCODE_BACK || event.device?.isVirtual != false) return false
        if (event.action != KeyEvent.ACTION_DOWN) return true
        val k = KeyInput.keyName(event.keyCode)
        val mods = KeyInput.modsOf(event)
        val shortcut = event.isCtrlPressed || event.isAltPressed || event.isMetaPressed
        val u = event.unicodeChar
        // A dead key's character comes with COMBINING_ACCENT set: its accent
        // waits for the next character, the letter it goes on.
        val waiting = deadAccent
        when {
            k != null -> {
                // An accent still waiting is typed on its own first, and
                // Backspace just takes it back; a shortcut (Ctrl+Enter,
                // Alt+Tab, Ctrl+Backspace) drops it, as below.
                deadAccent = 0
                if (waiting != 0 && !shortcut) {
                    if (k == "backspace") return true
                    sendText(KeyInput.accentAlone(waiting))
                }
                sendKey(k, mods)
            }
            shortcut && event.getUnicodeChar(0) != 0 -> {
                // A shortcut: an accent still waiting is dropped, and a dead
                // key is no key the PC knows (left out).
                deadAccent = 0
                val c = event.getUnicodeChar(0)
                if (KeyInput.printable(c)) sendKey(String(Character.toChars(c)).lowercase(Locale.ROOT), mods)
            }
            (u and KeyCharacterMap.COMBINING_ACCENT) != 0 -> {
                // The same dead key twice types its accent once; another
                // one types the first accent on its own and waits itself.
                val accent = u and KeyCharacterMap.COMBINING_ACCENT_MASK
                deadAccent = if (accent == waiting) 0 else accent
                if (waiting != 0) sendText(KeyInput.accentAlone(waiting))
            }
            KeyInput.printable(u) -> {
                deadAccent = 0
                sendText(if (waiting == 0) String(Character.toChars(u)) else KeyInput.afterAccent(waiting, u, KeyCharacterMap.getDeadChar(waiting, u)))
            }
            else -> return false
        }
        return true
    }

    // ============ screen size, pictures a second (SessionDisplay.kt)

    internal var displayWatchUntil = 0L
    internal val displaySettled = Runnable { if (connected && !destroyed) sendDisplay(force = false) }

    // Pictures a second (askFps in SessionDisplay.kt).
    internal var fpsAsked = 60
    internal var fpsDenied = false // the screen did not go above 60 Hz when asked: 60 for this session
    internal var fpsWhy = ""
    internal var hostHz = 0
    internal val rateCheck = Runnable { checkScreenRate() } // a moment after it is asked for (checkRateLater)

    // What the decoders say takes tens of milliseconds to ask: asked once
    // for a size and a rate (ahead of the first connection for the whole
    // screen, see warmFps), and kept. "" stands for none.
    internal val fpsDecoders = java.util.concurrent.ConcurrentHashMap<Long, String>()

    // ============================== signaling (SessionConnect.kt)

    override fun onReady() {
        if (!destroyed) maybeConnect()
    }

    override fun onMessage(m: JSONObject) {
        if (!destroyed) handleSignaling(m)
    }

    override fun onDown(reason: String) {
        if (destroyed) return
        if (linkCut(reason) || via == "lan") return
        if (connected) {
            // A live session does not need the server. But an older PC ends
            // the session when the server loses this phone, and a phone that
            // froze the app may have cut everything: ask the PC.
            probe("the server link dropped")
            return
        }
        if (sid.isNotEmpty()) {
            closePeer()
            sid = ""
        }
        if (!hardFailed) statusPill.text = "连接服务器…"
    }

    // ------------------------------------------------- the local network

    override fun onLanReady(link: LanLink) {
        if (link != lan || destroyed) return
        lanState = LAN_READY
        main.removeCallbacks(lanGiveUp)
        mark("local link to the PC ready")
        maybeConnect()
    }

    override fun onLanMessage(link: LanLink, m: JSONObject) {
        if (link == lan && !destroyed && via == "lan") handleSignaling(m)
    }

    override fun onLanDown(link: LanLink, reason: String) {
        if (link != lan) return
        lan = null
        main.removeCallbacks(lanGiveUp)
        val wasTrying = lanState == LAN_TRYING
        if (wasTrying) {
            // It did not come up: not worth another try for a moment.
            lanState = LAN_FAILED
            lanFailedAt = SystemClock.elapsedRealtime()
        } else {
            // It worked and then dropped (the phone froze the app, the Wi-Fi
            // blinked): the next connection tries it first again. (Counting
            // this as a failure sent every other reconnection at home
            // through the server, half a second slower.)
            lanState = LAN_NONE
        }
        if (destroyed) return
        if (wasTrying) {
            mark("no local link ($reason)")
            maybeConnect()
        } else if (linkCut(reason)) {
            return
        } else if (via == "lan" && sid.isNotEmpty()) {
            if (connected && hostV >= 7) {
                // The PC keeps a connected session without the link: ask it.
                probe("the local link dropped")
            } else {
                // An older PC ends a session whose link is gone: start over.
                softFail("连接中断", quick = true)
            }
        }
    }

    // Asking the PC whether it is still there (probe in SessionConnect.kt).
    internal var probeId = 0L
    internal val probeTimeout = Runnable {
        if (probeId != 0L && connected && !destroyed) {
            probeId = 0L
            Diag.log("probe: no answer from the PC, reconnecting")
            softFail("连接中断", quick = true)
        }
    }

    // The PC's question whether its address can be reached from here (reachTest in SessionCtrl.kt).
    internal var reaching = false

    // ====================== WebRTC (SessionConnect.kt, SessionCtrl.kt)

    /** Events of one connection; events of an older one are ignored. */
    internal inner class PeerEvents(private val forSid: String) : PeerConnection.Observer {
        private fun current() = forSid == sid && !destroyed
        val watch = FrameWatch() // this connection's pictures

        override fun onSignalingChange(s: PeerConnection.SignalingState?) {}
        override fun onIceConnectionChange(s: PeerConnection.IceConnectionState?) {
            if (forSid == sid) Diag.log("ice: ${s?.name?.lowercase()}")
        }

        override fun onSelectedCandidatePairChanged(event: CandidatePairChangeEvent?) {
            if (event != null && forSid == sid) {
                Diag.log("path: ${candidateKind(event.local)} to ${candidateKind(event.remote)} (${event.reason})")
            }
        }
        override fun onIceConnectionReceivingChange(b: Boolean) {}
        override fun onIceGatheringChange(s: PeerConnection.IceGatheringState?) {}
        override fun onIceCandidate(c: IceCandidate) {
            val j = JSONObject().put("candidate", c.sdp).put("sdpMid", c.sdpMid).put("sdpMLineIndex", c.sdpMLineIndex)
            main.post { if (current()) sendSignal("candidate", j.toString()) }
        }

        override fun onIceCandidatesRemoved(c: Array<out IceCandidate>?) {}
        override fun onAddStream(s: MediaStream?) {}
        override fun onRemoveStream(s: MediaStream?) {}
        override fun onDataChannel(dc: DataChannel) {
            main.post {
                if (current()) {
                    attachCtrl(dc)
                } else {
                    // An old connection's: nobody else frees it.
                    disposer.execute {
                        try {
                            dc.dispose()
                        } catch (_: Throwable) {
                        }
                    }
                }
            }
        }

        override fun onRenegotiationNeeded() {}
        override fun onTrack(transceiver: RtpTransceiver) {
            val t = transceiver.receiver.track()
            (t as? VideoTrack)?.let {
                it.addSink(renderer)
                it.addSink(watch)
            }
            (t as? org.webrtc.AudioTrack)?.let {
                soundTrack = it
                it.setEnabled(prefs.sound)
            }
        }

        override fun onConnectionChange(newState: PeerConnection.PeerConnectionState) {
            main.post { if (current()) onPeerState(newState) }
        }
    }

    // How a connection's first picture came about (watchStart in SessionConnect.kt).
    internal var startAt = 0L
    internal var startPacket = -1L
    internal var startFrame = -1L
    internal var startDecoded = -1L
    internal var startBytes = 0L
    internal var startStats: Map<String, Any?>? = null

    internal var ctrlOpened = false
    // The PC's sound (a PC from 2026-12-06 on sends it on a sound track when
    // the connection asks for it).
    internal var soundAsked = false
    internal var soundTrack: org.webrtc.AudioTrack? = null

    internal val autoHide = Runnable {
        if (autoShown && field == null) {
            autoShown = false
            keyInput.hide()
        }
    }

    internal var pings = 0
    internal val pinger = object : Runnable {
        override fun run() {
            if (!connected || destroyed) return
            sendCtrl(JSONObject().put("t", "ping").put("ts", SystemClock.elapsedRealtimeNanos()))
            if (++pings % 5 == 0) flushDiag()
            main.postDelayed(this, 2000)
        }
    }

    internal val retry = Runnable {
        if (!destroyed && !hardFailed) {
            startLan()
            maybeConnect()
        }
    }

    override fun onDestroy() {
        destroyed = true
        main.removeCallbacksAndMessages(null)
        try {
            clipboard.removePrimaryClipChangedListener(clipListener)
        } catch (_: Exception) {
        }
        screenRateBack()
        fileSender?.close()
        stopFling()
        keepAlive(false)
        if (userEnded) prefs.sessionEnded = true else if (connected) prefs.sessionAt = System.currentTimeMillis()
        sendBye(if (userEnded) "end" else null)
        closePeer(wait = true)
        lan?.close()
        lan = null
        SigHub.detach(this)
        if (rendererReady) {
            try {
                renderer.release()
            } catch (_: Exception) {
            }
        }
    }

    companion object {
        internal const val REQ_PICK = 7101
        internal const val TAG = "palmdesk"
        internal const val MATCH = ViewGroup.LayoutParams.MATCH_PARENT
        internal const val WRAP = ViewGroup.LayoutParams.WRAP_CONTENT

        /** Wheel units per dp of two-finger movement (120 is one notch). */
        internal const val WHEEL_PER_DP = 3.0

        internal const val LAN_NONE = 0
        internal const val LAN_TRYING = 1
        internal const val LAN_READY = 2
        internal const val LAN_FAILED = 3

        /** No beat for this long: the app was frozen (beats are a second apart). */
        internal const val STANDSTILL_MS = 2500L

        // The keys at the left edge: the arrow's size folded (dp), and how
        // long the keys stay out after one was used, and when left alone.
        internal const val SIDE_ARROW_W = 20
        internal const val SIDE_ARROW_H = 36
        internal const val SIDE_USED_MS = 1500L
        internal const val SIDE_LEFT_ALONE_MS = 8000L

        /** How long after the fingers lift a scroll's pictures are still
         *  counted (what was on its way, and a glide's first part). */
        internal const val SC_WATCH_AFTER_MS = 800L

        /** Takes old connections apart, one after the other, off the main thread. */
        internal val disposer = java.util.concurrent.Executors.newSingleThreadExecutor()

        internal val rnd = SecureRandom()
        fun randomHex(n: Int): String {
            val b = ByteArray(n)
            rnd.nextBytes(b)
            return b.joinToString("") { "%02x".format(it) }
        }
    }
}
