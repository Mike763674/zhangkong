package com.palmdesk.core

import android.content.Intent
import android.os.Build
import android.os.SystemClock
import android.util.Log
import com.palmdesk.core.SessionScreen.Companion.LAN_FAILED
import com.palmdesk.core.SessionScreen.Companion.LAN_NONE
import com.palmdesk.core.SessionScreen.Companion.LAN_READY
import com.palmdesk.core.SessionScreen.Companion.LAN_TRYING
import com.palmdesk.core.SessionScreen.Companion.STANDSTILL_MS
import com.palmdesk.core.SessionScreen.Companion.TAG
import com.palmdesk.core.SessionScreen.Companion.disposer
import com.palmdesk.core.SessionScreen.Companion.randomHex
import kotlin.math.max
import kotlin.math.min
import org.json.JSONArray
import org.json.JSONException
import org.json.JSONObject
import org.webrtc.IceCandidate
import org.webrtc.MediaConstraints
import org.webrtc.PeerConnection
import org.webrtc.RendererCommon
import org.webrtc.SdpObserver
import org.webrtc.SessionDescription

/*
 * Making and keeping the connection: the direct link on the local network or
 * the server, the WebRTC connection, coming back from the background, and
 * trying again when it breaks.
 * These are SessionScreen's own functions, kept in a file of their own; what
 * they remember lives in SessionScreen.
 */

internal fun SessionScreen.noteBeat() {
    val now = SystemClock.elapsedRealtime()
    if (now - beatAt > STANDSTILL_MS) {
        stoodAt = now
        stoodFor = now - beatAt
    }
    beatAt = now
}

/** Logs a step of connecting, with the time since the screen opened. */
internal fun SessionScreen.mark(what: String) {
    Diag.log("connect +${SystemClock.elapsedRealtime() - tOpen}ms: $what")
}

/** A connection's first picture is in (FrameWatch says it once per
 *  connection): for the first since the screen opened (or came back),
 *  that is how long connecting took. */
internal fun SessionScreen.onFirstFrame() {
    // Every connection asks for its own number of pictures a second (a
    // later one may be on the local network where the first was not):
    // whether the screen goes along is seen to for each.
    if (!destroyed) checkRateLater()
    if (connectMs >= 0 || tAttempt == 0L || destroyed) {
        updateStatus()
        return
    }
    if (SystemClock.elapsedRealtime() - tAttempt > 60_000) {
        // A frame that was waiting when the system froze the app, shown
        // as it thawed: not the first picture of anything.
        return
    }
    connectMs = SystemClock.elapsedRealtime() - tOpen
    mark("first picture (${via}, ${SystemClock.elapsedRealtime() - tAttempt}ms after the request)")
    val shownAt = SystemClock.elapsedRealtime()
    main.postDelayed({ logStart(shownAt) }, 250)
    main.postDelayed({ flushDiag() }, 1500)
    showTimeUntil = SystemClock.uptimeMillis() + 4000
    updateStatus()
    main.postDelayed({ updateStatus() }, 4100)
}

internal fun SessionScreen.tenths(ms: Long) = (ms / 100) / 10.0

/**
 * The system froze the app in the background, or closed its links (the
 * two come together on the phones that do it): what is left of the
 * connection is not worth trying. On the phone this was measured on, a
 * session found alive after 13 s away broke off 9 s later, and after a
 * minute away every one was dead. A new connection is as quick as the PC
 * can make it (it kept the screen and a picture), so the app starts one
 * at once, without asking the old one first. asleepSince: nothing made
 * before then can be trusted. False when there is nothing to start over.
 */
internal fun SessionScreen.startOver(asleepSince: Long): Boolean {
    if (hardFailed || sid.isEmpty() || destroyed) return false
    stoodAt = 0L
    cutAt = 0L
    attempts = 0
    softFail("回来了", quick = true)
    statusPill.text = "正在恢复连接…"
    SigHub.renew(asleepSince)
    return true
}

/** The system closed this connection itself (it does that to a frozen
 *  app, and when the network it was on goes away). */
internal fun SessionScreen.closedBySystem(reason: String) = reason.contains("abort", ignoreCase = true)

/** A signaling link went down. True when that is the system's doing and
 *  it is dealt with here: noted while the app is in the background (the
 *  app starts over when it is back, see onStart), acted on when the app
 *  has just come back and hears of it only now. */
internal fun SessionScreen.linkCut(reason: String): Boolean {
    if (!closedBySystem(reason)) return false
    val now = SystemClock.elapsedRealtime()
    if (background) {
        cutAt = now
        return true
    }
    if (leftAt != 0L && now - frontAt < 1500 && connected) {
        Diag.log("a link was closed by the system while the app was away")
        return startOver(leftAt)
    }
    return false
}

/** A notification that keeps the app (and the connection) alive in the background. */
internal fun SessionScreen.keepAlive(on: Boolean) {
    val i = android.content.Intent().setClassName(act, "com.palmdesk.app.KeepAlive")
    try {
        if (on) {
            i.putExtra("text", "已连接「${prefs.hostName ?: "电脑"}」，点这里回到电脑画面")
            act.startForegroundService(i)
            if (Build.VERSION.SDK_INT >= 33 && !prefs.askedNotifications &&
                act.checkSelfPermission("android.permission.POST_NOTIFICATIONS") != android.content.pm.PackageManager.PERMISSION_GRANTED
            ) {
                prefs.askedNotifications = true
                act.requestPermissions(arrayOf("android.permission.POST_NOTIFICATIONS"), 7)
            }
        } else {
            act.stopService(i)
        }
    } catch (_: Exception) {
        // An older app version has no such service: nothing to keep.
    }
}

/** Tries the direct link to the PC, when this phone is on its network. */
internal fun SessionScreen.startLan() {
    if (lanState == LAN_TRYING || lanState == LAN_READY) return
    if (lanState == LAN_FAILED && SystemClock.elapsedRealtime() - lanFailedAt < 3000) return
    val link = LanLink.take() ?: LanLink.open(act, prefs)
    if (link == null) {
        lanState = LAN_NONE
        return
    }
    lan = link
    lanState = LAN_TRYING
    main.removeCallbacks(lanGiveUp)
    main.postDelayed(lanGiveUp, 1200)
    link.pcSaid = { hostSaid } // (what the PC has said of itself by the time its word is weighed)
    link.attach(this)
}

// Is the PC still there? Asked when something suggests it may not be
// (back from the background, a signaling link dropped): a ping has to
// come back within a moment, or the connection is rebuilt at once
// instead of waiting until it times out by itself.

internal fun SessionScreen.probe(why: String) {
    if (!connected || destroyed || probeId != 0L) return
    probeId = SystemClock.elapsedRealtimeNanos()
    Diag.log("probe: $why")
    sendCtrl(JSONObject().put("t", "ping").put("ts", probeId))
    main.removeCallbacks(probeTimeout)
    main.postDelayed(probeTimeout, if (rtt >= 0) max(450L, 2 * rtt + 300) else 700L)
}

/** Sends a signed signal of this session the way it is connected. */
internal fun SessionScreen.sendSignal(kind: String, payload: String) {
    if (via == "lan") {
        val sig = identity.sign("palmdesk-signal:$sid:$kind:$payload")
        lan?.send(JSONObject().put("t", "signal").put("sid", sid).put("d", JSONObject().put("kind", kind).put("payload", payload).put("sig", sig)))
    } else {
        SigHub.signal(sid, kind, payload)
    }
}

/** Says the session is over, signed (protocol 9): neither the server nor
 *  anyone on the local network can end it in this phone's name (a PC from
 *  before takes no notice of the signature). */
internal fun SessionScreen.sendBye(err: String? = null) {
    if (sid.isEmpty()) return
    if (via == "lan") {
        val d = JSONObject().put("sig", identity.sign("palmdesk-bye:$sid:${err.orEmpty()}"))
        lan?.send(JSONObject().put("t", "bye").put("sid", sid).put("d", d).apply { if (err != null) put("err", err) })
    } else {
        SigHub.bye(sid, err)
    }
}

/** What the PC said of itself on the connection that ends (hostSaid: in the
 *  hello on that connection's control channel, which comes a moment after
 *  the connection is up, once the PC has its screen ready) settles whether
 *  it signs its word on the local link (LanLink.noteProto), as each
 *  connection ends (closePeer): for the next request, and for the screens
 *  after this one. Until that hello the PC has said nothing on the
 *  connection, and what it said on an earlier one (hostV) counts for
 *  nothing here: it may have been put back to an older version since, or
 *  brought up to date. The link weighs it again when the PC's word comes
 *  (LanLink.pcSaid), and meanwhile an accept that does not count stands in
 *  the way of nothing, the PC's offer counting as one (onSignal). */
private fun SessionScreen.noteHostProto() {
    val id = hostId ?: return
    LanLink.noteProto(prefs, id, hostSaid, lan?.helloV ?: 0)
}

/** The request came to nothing in time: no accept within 8 s (on the local
 *  link nor the PC's offer, which counts as one), or on the local link no
 *  connection within 15 s of the accept (nothing else would say so there: a
 *  PC from before protocol 9 signs nothing, and anyone on the network could
 *  have sent an accept). On the local link the next try goes through the
 *  server, when this phone is connected to it. Without the server the local
 *  link is all there is: it is tried again, as after any other failure
 *  (closePeer), or nothing would be tried until the server is back. */
internal fun SessionScreen.acceptTimedOut() {
    if (sid.isEmpty() || connected) return
    val lan = via == "lan"
    if (!lan && pc != null) return // through the server, the PC gives up by itself, and says so
    if (lan && SigHub.ready) {
        lanState = LAN_FAILED
        lanFailedAt = SystemClock.elapsedRealtime()
    }
    softFail(if (pc == null) "电脑没有响应" else "建立连接超时")
    // No answer: the request may have gone into a connection that was dead
    // without the app knowing, so the next one goes out on a new one.
    if (!lan) SigHub.renew(SystemClock.elapsedRealtime())
}

internal fun SessionScreen.maybeConnect() {
    if (destroyed || hardFailed || sid.isNotEmpty()) return
    val link = lan
    val useLan = lanState == LAN_READY && link != null && !link.closed
    if (!useLan && (lanState == LAN_TRYING || !SigHub.ready)) return // wait for one of them
    if (stage.height == 0 || dock.height == 0) {
        main.postDelayed({ maybeConnect() }, 16)
        return
    }
    val (w, h) = stageSize()
    sentW = w
    sentH = h
    screenKey = currentScreenKey()
    sid = "p" + randomHex(12)
    val (rw, rh) = rotatedStage()
    val opts = JSONObject().put("w", w).put("h", h).put("scale", scale()).put("v", Config.APP_PROTOCOL)
        .put("modes", JSONArray().put(JSONArray().put(rw).put(rh))).put("fps", askFps(w, h, useLan && link != null))
    // The PC's sound: asked for with the connection (a PC that knows of
    // it adds a sound track; turning it on later connects again).
    soundAsked = prefs.sound
    if (soundAsked) opts.put("audio", true)
    tAttempt = SystemClock.elapsedRealtime()
    if (useLan && link != null) {
        via = "lan"
        val o = opts.toString()
        val d = JSONObject().put("phone", identity.id).put("pub", identity.pubB64).put("name", Config.deviceName())
            .put("opts", o).put("sig", identity.sign("palmdesk-lan-connect:$hostId:${link.nonce}:$sid:$o"))
        link.send(JSONObject().put("t", "connect").put("sid", sid).put("d", d))
    } else {
        via = "server"
        SigHub.connect(hostId.orEmpty(), sid, opts) // signed (protocol 9)
    }
    mark("asked the PC (via $via)")
    statusPill.text = if (attempts > 0) "正在重连…" else "等待电脑响应…"
    main.removeCallbacks(acceptTimeout)
    main.postDelayed(acceptTimeout, 8_000)
}

/** What the server or the local link says about this session. Neither is
 *  to be trusted with the app's life: the server may have gone wrong, and
 *  anyone on the local network can write into its link (signals are
 *  signed by the PC, nothing else is). A message that makes no sense is
 *  dropped, with a line in the log, never let end the app. */
internal fun SessionScreen.handleSignaling(m: JSONObject) {
    val t = m.optString("t")
    val msid = m.optString("sid")
    if (msid != sid || sid.isEmpty()) return
    try {
        signaling(t, m)
    } catch (e: Exception) {
        Diag.log("signaling: dropped a \"$t\" that makes no sense (${e.javaClass.simpleName})")
    }
}

private fun SessionScreen.signaling(t: String, m: JSONObject) {
    when (t) {
        // The server gives the session's TURN servers with the accept; a PC
        // gives none on the local link (and what an accept there brought
        // could be anyone's).
        "accept" -> accepted(if (via == "lan") null else m.optJSONObject("d")?.optJSONArray("ice"), "PC accepted")
        "reject" -> hardFail(
            when (val e = m.optString("err")) {
                "not-paired" -> "这台电脑已经不认这台手机了，请回到首页重新配对"
                // The PC goes by a signed request only within two minutes of its own clock.
                "clock-skew" -> "手机和电脑的时间相差两分钟以上，电脑不接受这次连接：请校准电脑（或手机）的时间后再连"
                else -> "电脑拒绝了连接：$e"
            },
        )
        // The server's answer to the connect (see fail in cmd/server/hub.go),
        // in words for the status line (which adds "，正在重连…") and, once
        // retrying stops, the overlay. Each passes (a queue drains, sessions
        // end), so each is retried. A sid or options the server does not
        // take (bad-message, too-large) this app does not send.
        "error" -> when (val e = m.optString("err")) {
            "host-offline" -> softFail("电脑不在线，等电脑上的掌控程序运行", waitHost = true)
            // The PC is there, but its queue on the server was too full to
            // take the request.
            "host-busy" -> softFail("电脑太忙，没收到这次连接请求")
            // The server's limits on sessions: in all, and from one address
            // or one connection.
            "server-busy" -> softFail("服务器繁忙")
            "too-many-sessions", "too-many-connects" -> softFail("服务器上的连接太多")
            else -> softFail("错误：$e")
        }
        "signal" -> onSignal(m.optJSONObject("d") ?: throw JSONException("no d"))
        "bye" -> when (val e = m.optString("err")) {
            "replaced" -> hardFail("已在别处连接这台电脑")
            "ended on PC" -> hardFail("电脑端结束了连接")
            "unpaired", "unpaired on PC" -> hardFail("配对已解除")
            // The server lost the PC's link to it, which is not the PC
            // gone: a PC from protocol 7 on keeps a connected session
            // without that link, so it is asked, as when this phone's own
            // link drops (probe does nothing before "connected").
            "peer-gone" -> if (connected && hostV >= 7) probe("the PC's server link dropped") else softFail("连接已断开（$e）")
            else -> softFail("连接已断开（$e）")
        }
    }
}

/** The PC took the request: its connection is made. One per request: no PC
 *  accepts twice, and a second connection would leave the first behind,
 *  never taken apart. */
private fun SessionScreen.accepted(sessionIce: JSONArray?, how: String) {
    if (pc != null) return
    mark(how)
    statusPill.text = "建立连接…"
    createPeer(sessionIce)
    // Not before there is a connection: without one, the request is given
    // up when it times out.
    if (pc != null) {
        main.removeCallbacks(acceptTimeout)
        // On the local link nothing else says when the connection does not
        // come (acceptTimedOut).
        if (via == "lan") main.postDelayed(acceptTimeout, 15_000)
    }
}

internal fun SessionScreen.onSignal(d: JSONObject) {
    val kind = d.optString("kind")
    val payload = d.optString("payload")
    if (!Identity.verify(hostPub!!, "palmdesk-signal:$sid:$kind:$payload", d.optString("sig"))) {
        Log.w(TAG, "dropped $kind with a bad signature")
        return
    }
    // On the local link the PC's offer, signed over this request's id, says
    // all its accept says: it counts as the accept when none came that
    // counts. A PC put back to a version from before protocol 9 signs no
    // accept, and this phone may still expect it to (LanLink.vouched) until
    // the PC says on the new connection what it is. What else the PC signed
    // for this request meanwhile is kept for the connection.
    val early = pc == null && via == "lan"
    if (early && kind == "offer") accepted(null, "PC accepted (by its offer: no accept that counts came)")
    val p = pc
    when (kind) {
        "offer" -> p?.setRemoteDescription(SdpObs(onSet = {
            main.post { mark("offer in") }
            main.post {
                remoteSet = true
                pending.forEach { pc?.addIceCandidate(it) }
                pending.clear()
                answer()
            }
        }), SessionDescription(SessionDescription.Type.OFFER, payload))
        "candidate" -> {
            if (p == null && !early) return
            val o = JSONObject(payload)
            val line = o.optString("candidate")
            if (line.isEmpty()) return
            val c = IceCandidate(o.optString("sdpMid", "0"), o.optInt("sdpMLineIndex", 0), line)
            // (A PC has a handful; more before its offer are the same ones again.)
            if (p != null && remoteSet) p.addIceCandidate(c) else if (pending.size < 64) pending.add(c)
        }
    }
}

internal fun SessionScreen.answer() {
    val p = pc ?: return
    val s = sid
    p.createAnswer(SdpObs(onCreate = { desc ->
        p.setLocalDescription(SdpObs(onSet = { main.post { if (sid == s) sendSignal("answer", desc.description) } }), desc)
    }), MediaConstraints())
}

internal fun SessionScreen.initRenderer() {
    renderer.init(Rtc.egl().eglBaseContext, object : RendererCommon.RendererEvents {
        override fun onFirstFrameRendered() {}

        override fun onFrameResolutionChanged(videoWidth: Int, videoHeight: Int, rotation: Int) {
            frameW = videoWidth
            frameH = videoHeight
            main.post { placeCursor() }
        }
    })
    renderer.setScalingType(RendererCommon.ScalingType.SCALE_ASPECT_FIT)
    renderer.setEnableHardwareScaler(true)
    rendererReady = true
}

internal fun SessionScreen.createPeer(sessionIce: JSONArray?) {
    val arr = if (sessionIce != null && sessionIce.length() > 0) sessionIce else SigHub.ice
    val cfg = PeerConnection.RTCConfiguration(iceServers(arr)).apply {
        sdpSemantics = PeerConnection.SdpSemantics.UNIFIED_PLAN
        bundlePolicy = PeerConnection.BundlePolicy.MAXBUNDLE
        rtcpMuxPolicy = PeerConnection.RtcpMuxPolicy.REQUIRE
        tcpCandidatePolicy = PeerConnection.TcpCandidatePolicy.DISABLED
        continualGatheringPolicy = PeerConnection.ContinualGatheringPolicy.GATHER_CONTINUALLY
        keyType = PeerConnection.KeyType.ECDSA
    }
    val events = PeerEvents(sid)
    val p = Rtc.factory(act).createPeerConnection(cfg, events)
    if (p == null) {
        // WebRTC refused the configuration (an ICE server it cannot
        // parse): nothing would ever come of this request.
        softFail("建立连接失败")
        return
    }
    pc = p
    frameWatch = events.watch
}

/** The ICE servers of a welcome or an accept, as many as can be read: an
 *  entry that cannot be read is left out ("urls" may also be one string,
 *  as in browsers). */
private fun iceServers(arr: JSONArray): List<PeerConnection.IceServer> {
    val servers = ArrayList<PeerConnection.IceServer>()
    for (i in 0 until arr.length()) {
        try {
            val o = arr.optJSONObject(i) ?: throw JSONException("not an object")
            val urls = when (val u = o.opt("urls")) {
                is String -> listOf(u)
                is JSONArray -> (0 until u.length()).mapNotNull { u.opt(it) as? String }
                else -> emptyList()
            }.filter { it.isNotEmpty() }
            val b = PeerConnection.IceServer.builder(urls) // (no urls: IllegalArgumentException)
            if (o.has("username")) b.setUsername(o.optString("username")).setPassword(o.optString("credential"))
            servers.add(b.createIceServer())
        } catch (e: Exception) {
            Diag.log("connect: an ICE server left out, it makes no sense (${e.javaClass.simpleName})")
        }
    }
    return servers
}

internal fun SessionScreen.onPeerState(s: PeerConnection.PeerConnectionState) {
    Diag.log("peer: ${s.name.lowercase()}")
    when (s) {
        PeerConnection.PeerConnectionState.CONNECTED -> {
            connected = true
            attempts = 0
            main.removeCallbacks(acceptTimeout) // (on the local link it waits for this, see "accept")
            mark("connected")
            pc?.let { watchStart(it) }
            overlay.visible(false)
            updateStatus()
            schedulePing()
            placeCursor()
            shell.markHealthy()
            prefs.sessionAt = System.currentTimeMillis()
            prefs.sessionEnded = false
            keepAlive(true)
            if (background) sendCtrl(JSONObject().put("t", "vis").put("on", false))
            // Only the first time: a copy made in another app while this
            // one was away still goes when the connection is made again.
            if (clipBase == 0L) clipBase = System.currentTimeMillis()
            flushPending()
        }
        PeerConnection.PeerConnectionState.DISCONNECTED -> statusPill.text = "网络波动，正在恢复…"
        PeerConnection.PeerConnectionState.FAILED -> softFail("连接中断")
        else -> {}
    }
}

// How a connection's first picture came about, for the PC's log: when
// the first packet, the first whole frame and the first decoded frame
// were there after "connected" (WebRTC's counters, read every 80 ms
// until the picture shows). It tells a big key frame on a thin line from
// a decoder that is slow to start.

internal fun SessionScreen.watchStart(p: PeerConnection) {
    startAt = SystemClock.elapsedRealtime()
    startPacket = -1
    startFrame = -1
    startDecoded = -1
    startBytes = 0
    startStats = null
    val began = startAt
    val tick = object : Runnable {
        override fun run() {
            if (pc !== p || destroyed || startAt != began) return
            if (SystemClock.elapsedRealtime() - began > 4000 || (connectMs >= 0 && startDecoded >= 0)) return
            try {
                p.getStats { report ->
                    val v = report.statsMap.values.firstOrNull {
                        it.type == "inbound-rtp" && (it.members["kind"] == "video" || it.members["mediaType"] == "video")
                    }?.members ?: return@getStats
                    val at = SystemClock.elapsedRealtime() - began
                    main.post {
                        if (pc !== p || startAt != began) return@post
                        fun n(k: String) = (v[k] as? Number)?.toLong() ?: 0L
                        if (startPacket < 0 && n("packetsReceived") > 0) startPacket = at
                        if (startFrame < 0 && n("framesReceived") > 0) {
                            startFrame = at
                            startBytes = n("bytesReceived")
                        }
                        if (startDecoded < 0 && n("framesDecoded") > 0) startDecoded = at
                        startStats = v
                    }
                }
            } catch (_: Throwable) {
            }
            main.postDelayed(this, 80)
        }
    }
    main.post(tick)
}

internal fun SessionScreen.logStart(shownAt: Long) {
    if (startAt == 0L || shownAt < startAt) return
    val v = startStats
    fun n(k: String) = (v?.get(k) as? Number)?.toLong() ?: 0L
    val dec = (v?.get("decoderImplementation") as? String).orEmpty()
    Diag.log(
        "first picture, after connecting: packets by +$startPacket ms, a whole frame by +$startFrame ms (${startBytes / 1024} KB in), " +
            "decoded by +$startDecoded ms, shown at +${shownAt - startAt} ms; ${n("nackCount")} nacks, ${n("pliCount")} key frame requests" +
            (if (dec.isNotEmpty()) ", $dec" else ""),
    )
}

/** A candidate's kind for the log ("host udp v6"): never its address. */
internal fun SessionScreen.candidateKind(c: IceCandidate?): String {
    val f = c?.sdp?.split(' ') ?: return "?"
    val typ = f.indexOf("typ").let { if (it >= 0 && it + 1 < f.size) f[it + 1] else "?" }
    val proto = f.getOrNull(2)?.lowercase() ?: "?"
    val v = if (f.getOrNull(4)?.contains(':') == true) "v6" else "v4"
    return "$typ $proto $v"
}

/** Lets go of the connection. wait: not before WebRTC has taken it apart
 *  (it takes about 0.2 s; otherwise that happens on the side, and a new
 *  connection can begin at once). */
internal fun SessionScreen.closePeer(wait: Boolean = false) {
    noteHostProto() // (while the link is still this connection's)
    hostSaid = 0 // (the next connection's hello says it again)
    main.removeCallbacks(pinger)
    main.removeCallbacks(acceptTimeout)
    main.removeCallbacks(probeTimeout)
    main.removeCallbacks(displaySettled)
    main.removeCallbacks(rateCheck)
    probeId = 0L
    stopFling()
    spActive = false
    scWatching = false
    connected = false
    ctrlOpened = false
    // WebRTC does not free a connection's data channels with it: the
    // PC's control channel goes after it.
    val oldCtrl = ctrl
    oldCtrl?.unregisterObserver()
    ctrl = null
    val old = pc
    pc = null
    soundTrack = null
    frameWatch = null // pictures of this connection still on their way count for nothing
    // Before it is taken apart: no file channel is made on it from now on.
    if (old != null) fileSender?.reset(old)
    if (old != null || oldCtrl != null) {
        val takeApart = Runnable {
            try {
                old?.dispose()
            } catch (_: Throwable) {
            }
            try {
                oldCtrl?.dispose()
            } catch (_: Throwable) {
            }
        }
        if (wait) takeApart.run() else disposer.execute(takeApart)
    }
    remoteSet = false
    pending.clear()
    path = ""
    if (via == "lan") {
        // The PC serves one session per link: the next try opens a new one.
        main.removeCallbacks(lanGiveUp)
        lan?.close()
        lan = null
        if (lanState != LAN_FAILED) lanState = LAN_NONE
    }
    via = ""
    rtt = -1
    iconAsked.clear()
    placeCursor()
}

/** A failure worth retrying on its own (network, PC restarting). quick:
 *  the connection was found dead on coming back, nothing suggests the
 *  network is in trouble, so the first new try goes out at once. */
internal fun SessionScreen.softFail(msg: String, waitHost: Boolean = false, quick: Boolean = false) {
    if (destroyed) return
    sendBye()
    closePeer()
    sid = ""
    attempts++
    val limit = if (waitHost) 20 else 8
    if (attempts > limit) {
        hardFail(msg)
        return
    }
    if (quick && attempts == 1) {
        tOpen = SystemClock.elapsedRealtime()
        connectMs = -1
    }
    val delay = if (waitHost) 3000L else if (quick && attempts == 1) 0L else longArrayOf(300, 1000, 2000, 3000, 5000, 8000, 8000, 8000)[min(attempts - 1, 7)]
    Diag.log("reconnecting ($msg): try $attempts in $delay ms")
    statusPill.text = "$msg，正在重连…"
    main.removeCallbacks(retry)
    main.postDelayed(retry, delay)
}

/** A failure that needs the user. */
internal fun SessionScreen.hardFail(msg: String) {
    if (destroyed) return
    Diag.log("gave up: $msg")
    sendBye()
    closePeer()
    sid = ""
    hardFailed = true
    main.removeCallbacks(retry)
    statusPill.text = msg
    showOverlay(msg)
}

internal fun SessionScreen.reconnect() {
    overlay.visible(false)
    hardFailed = false
    attempts = 0
    main.removeCallbacks(retry)
    sendBye()
    closePeer()
    sid = ""
    startLan()
    if (lanState == LAN_TRYING || SigHub.ready) maybeConnect() else {
        statusPill.text = "连接服务器…"
        SigHub.kick()
    }
}

internal class SdpObs(
    val onCreate: (SessionDescription) -> Unit = {},
    val onSet: () -> Unit = {},
) : SdpObserver {
    override fun onCreateSuccess(d: SessionDescription) = onCreate(d)
    override fun onSetSuccess() = onSet()
    override fun onCreateFailure(e: String?) {
        Log.w(TAG, "sdp create failed: $e")
    }

    override fun onSetFailure(e: String?) {
        Log.w(TAG, "sdp set failed: $e")
    }
}
