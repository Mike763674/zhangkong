package com.palmdesk.core

import android.content.Context
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.os.Build
import android.os.SystemClock
import android.util.Base64
import android.widget.Toast
import org.json.JSONArray
import org.json.JSONObject
import org.webrtc.DataChannel

/*
 * The control channel: what the PC says and asks (its screen, pointer, apps,
 * windows, text fields, clipboard), the PC's sound, pings and the log lines
 * handed to the PC.
 * These are SessionScreen's own functions, kept in a file of their own; what
 * they remember lives in SessionScreen.
 */

/** The most one message to the PC may take, in bytes of UTF-8. WebRTC on
 *  the phone sends at most 256 KiB in one message (its own limit; the PC
 *  takes more), and a bigger one makes it close the channel: touches, keys
 *  and pasting would stop until the PC gave up on the silent phone. */
internal const val CTRL_MAX_BYTES = 250_000

/** How many thumbnails of windows the PC no longer lists are kept. */
private const val UNLISTED_THUMBS = 16

internal fun SessionScreen.attachCtrl(dc: DataChannel) {
    ctrl = dc
    clipNewChannel() // SessionClip.kt
    dc.registerObserver(object : DataChannel.Observer {
        override fun onBufferedAmountChange(previous: Long) {}
        override fun onStateChange() {
            if (dc.state() == DataChannel.State.OPEN) main.post { if (ctrl == dc) onCtrlOpen() }
        }

        override fun onMessage(buffer: DataChannel.Buffer) {
            val bytes = ByteArray(buffer.data.remaining())
            buffer.data.get(bytes)
            val m = try {
                JSONObject(String(bytes, Charsets.UTF_8))
            } catch (_: Exception) {
                return
            }
            main.post { if (ctrl == dc) onCtrl(m) }
        }
    })
    if (dc.state() == DataChannel.State.OPEN) onCtrlOpen()
}

internal fun SessionScreen.onCtrlOpen() {
    if (ctrlOpened) return
    ctrlOpened = true
    // The app may have left the front while the connection was being
    // made (it was said at "connected", when this channel was not open
    // yet: the PC then sent the picture to a phone that was not looking,
    // 20 s of it, until it missed the pings).
    if (background) sendCtrl(JSONObject().put("t", "vis").put("on", false))
    sendIme() // also tells the PC that this app says when its keyboard is up
    if (soundAsked) {
        act.volumeControlStream = android.media.AudioManager.STREAM_MUSIC
        main.postDelayed({ logSound() }, 6000)
    }
    if (prefs.bitrate != 8_000_000) sendCtrl(JSONObject().put("t", "quality").put("w", prefs.bitrate))
    if (iconQueue.isNotEmpty()) main.post(flushIcons)
    flushPending()
}

internal fun SessionScreen.setSound(on: Boolean) {
    prefs.sound = on
    act.volumeControlStream = if (on) android.media.AudioManager.STREAM_MUSIC else android.media.AudioManager.USE_DEFAULT_STREAM_TYPE
    when {
        !connected -> {}
        on && !soundAsked -> {
            // This connection has no sound track: a new one, which takes a second.
            Toast.makeText(act, "正在重新连接以打开声音…", Toast.LENGTH_SHORT).show()
            closeSheet()
            reconnect()
        }
        else -> {
            soundTrack?.setEnabled(on)
            sendCtrl(JSONObject().put("t", "audio").put("on", on))
            if (on) main.postDelayed({ logSound() }, 4000)
        }
    }
}

/** Says in the log whether the PC's sound arrives (a few seconds after
 *  it was turned on, and after connecting with it on). */
internal fun SessionScreen.logSound() {
    val p = pc ?: return
    if (destroyed || !connected || !prefs.sound) return
    p.getStats { report ->
        val a = report.statsMap.values.firstOrNull { it.type == "inbound-rtp" && (it.members["kind"] == "audio" || it.members["mediaType"] == "audio") }
        val line = if (a == null) "sound: the PC sends no sound track (it does not know how, or this connection did not ask)" else
            "sound: ${a.members["packetsReceived"]} packets in, ${a.members["packetsLost"]} lost, loudest so far ${a.members["audioLevel"]}, played ${a.members["totalSamplesDuration"]} s"
        main.post { Diag.log(line) }
    }
}

internal fun SessionScreen.sendIme() {
    if (ctrlOpened && Build.VERSION.SDK_INT >= 30) sendCtrl(JSONObject().put("t", "ime").put("on", imeShown))
}

internal fun SessionScreen.onCtrl(m: JSONObject) {
    when (m.optString("t")) {
        "hello" -> {
            val applied = m.optInt("scale")
            if (hostScale > 0 && applied in 1 until scale() && prefs.scale > applied) {
                Toast.makeText(act, "这个屏幕尺寸下 Windows 最大只允许 $applied%", Toast.LENGTH_SHORT).show()
            }
            hostScale = applied
            hostV = m.optInt("v", 1)
            hostSaid = hostV // (said on this connection: see LanLink.pcSaid)
            hostHz = m.optInt("hz", 60)
            if (hostHz <= 60) screenRateBack() // 60 come: the screen need not stay at its highest rate
            m.optString("lan").takeIf { it.isNotEmpty() }?.let { prefs.setLanAddr(hostId!!, it) }
            pcW = m.optInt("w")
            pcH = m.optInt("h")
            if (prefs.mode == "mouse" && hostV < 2 && !warnedOldHost) {
                warnedOldHost = true
                Toast.makeText(act, "电脑端版本较旧，暂时用触屏模式", Toast.LENGTH_LONG).show()
            }
            placeCursor()
            flushPending()
            // A connection made while the app is in front (made again after
            // a freeze, or after a probe went unanswered): what was copied
            // in another app meanwhile goes to the PC now, as the try on
            // coming back found no connection, or one that took it nowhere
            // (see clipNewChannel). A copy that is not to go is not read,
            // only its description (see pushPhoneClip).
            if (act.hasWindowFocus()) pushPhoneClip(auto = true)
            flushDiag()
        }
        "reach" -> reachTest(m)
        "path" -> {
            path = if (m.optBoolean("relay")) "中转" else "直连"
            updateStatus()
        }
        "pong" -> {
            val ts = m.optLong("ts")
            if (ts == probeId && probeId != 0L) {
                probeId = 0L
                main.removeCallbacks(probeTimeout)
                Diag.log("probe: the PC answered in ${(SystemClock.elapsedRealtimeNanos() - ts) / 1_000_000} ms")
            }
            clipArrived(ts) // SessionClip.kt
            rtt = (SystemClock.elapsedRealtimeNanos() - ts) / 1_000_000
            updateStatus()
        }
        "cur" -> {
            if (m.has("k")) cursor.shape = m.optString("k")
            if (m.has("x") && m.has("y") && !spActive && SystemClock.uptimeMillis() > spUntil) {
                val (w, h) = pcSize()
                curX = m.optDouble("x") * (w - 1)
                curY = m.optDouble("y") * (h - 1)
                placeCursor()
                followCursor()
            }
        }
        "apps" -> {
            val list = m.optJSONArray("list")
            apps = list
            appsAt = SystemClock.elapsedRealtime()
            if (list != null) {
                for (i in 0 until list.length()) {
                    val a = list.getJSONObject(i)
                    val ih = a.optString("ih")
                    if (ih.isNotEmpty()) Icons.hashes[a.optString("path")] = ih
                }
            }
            appsAdapter?.rebuild()
        }
        "icon" -> onIcon(m)
        "wins" -> {
            // Thumbnails of windows no longer listed go, except the last few:
            // a window hidden in the tray or on another desktop comes back as
            // it was, and the PC does not send again a thumbnail it sent in
            // this session. (A minimized window is still listed.)
            val list = m.optJSONArray("list")
            val ids = LinkedHashSet<Long>()
            if (list != null) for (i in 0 until list.length()) list.optJSONObject(i)?.let { ids.add(it.optLong("id")) }
            for (id in ids) thumbs.remove(id)?.let { thumbs[id] = it } // the listed ones last
            val keep = ids.count { it in thumbs } + UNLISTED_THUMBS
            val oldest = thumbs.keys.iterator()
            while (thumbs.size > keep) {
                oldest.next()
                oldest.remove()
            }
            renderWindows(m)
        }
        "thumb" -> {
            val id = m.optLong("win")
            val bytes = Base64.decode(m.optString("jpg"), Base64.DEFAULT)
            // A JPEG has no transparency: half the memory of the default.
            val opts = BitmapFactory.Options().apply { inPreferredConfig = Bitmap.Config.RGB_565 }
            BitmapFactory.decodeByteArray(bytes, 0, bytes.size, opts)?.let { bmp ->
                thumbs[id] = bmp
                thumbViews[id]?.setImageBitmap(bmp)
            }
        }
        "kbd" -> onPcKeyboard(m)
        // "clip": about the shared clipboard, which this phone may not share.
        "toast" -> if (prefs.clipSync || !m.optBoolean("clip")) Toast.makeText(act, m.optString("s"), Toast.LENGTH_SHORT).show()
        // Text this phone sent could not go on the PC's clipboard (it was
        // busy; PCs from protocol 9 on say so each time): SessionClip.kt.
        "noclip" -> clipNotTaken()
        "clip" -> onPcClip(m.optString("s"), m.optLong("age")) // SessionClip.kt (no "age" from a PC from before: 0)
        "pcclip" -> onPcClipOther(m.optBoolean("empty"), m.optLong("age"))
        "files" -> onFilesSaved(m)
    }
}

/** The PC's focus entered or left a text field. The keyboard comes up
 *  only when the PC says the user clicked on a text field ("ask"); every
 *  other update just keeps the field in view above the keyboard. */
internal fun SessionScreen.onPcKeyboard(m: JSONObject) {
    if (m.optBoolean("show")) {
        main.removeCallbacks(autoHide)
        field = floatArrayOf(m.optDouble("x").toFloat(), m.optDouble("y").toFloat(), m.optDouble("w").toFloat(), m.optDouble("h").toFloat())
        if (keyInput.password != m.optBoolean("password") && imeShown) keyInput.password = m.optBoolean("password")
        val ask = if (m.has("ask")) m.optBoolean("ask") else m.optBoolean("tap")
        if (ask && prefs.autoKeyboard && !imeShown && openSheetName.isEmpty() && !background) {
            keyInput.password = m.optBoolean("password")
            autoShown = true
            keyInput.show()
        }
        layoutOverlays(animate = true)
    } else {
        field = null
        main.removeCallbacks(autoHide)
        main.postDelayed(autoHide, 1200)
        layoutOverlays(animate = true)
    }
}

/** Hands the PC the lines of Diag it has not had (a PC of protocol 8
 *  writes them into its log). */
internal fun SessionScreen.flushDiag() {
    if (!connected || !ctrlOpened || hostV < 8 || destroyed) return
    val lines = Diag.fresh(40)
    if (lines.isEmpty()) return
    val arr = JSONArray()
    lines.forEach { arr.put(it.second) }
    if (sendRaw(JSONObject().put("t", "log").put("l", arr).toString())) Diag.gave(lines.last().first)
}

internal fun SessionScreen.schedulePing() {
    main.removeCallbacks(pinger)
    main.postDelayed(pinger, 300)
}

// The PC asks: can my own address be reached from where you are? It names
// an address of its own and two ports it has opened for a few seconds,
// and a word to say there. It asks when this phone is out on the mobile
// network: if the phone gets through, the PC's router lets anyone
// through, and the PC's owner should know. The phone only tries and
// reports; it sends nothing but the word.

internal fun SessionScreen.reachTest(m: JSONObject) {
    val a = m.optString("a")
    val tcp = m.optInt("tcp")
    val udp = m.optInt("udp")
    val k = m.optString("k")
    if (reaching || k.length != 32 || tcp !in 1024..65535 || udp !in 1024..65535 || !Regex("[0-9a-fA-F:]{3,45}").matches(a) || !a.contains(':')) return
    val word = try {
        ByteArray(16) { k.substring(2 * it, 2 * it + 2).toInt(16).toByte() }
    } catch (_: Exception) {
        return
    }
    reaching = true
    val cellular = try {
        val cm = act.getSystemService(Context.CONNECTIVITY_SERVICE) as android.net.ConnectivityManager
        cm.getNetworkCapabilities(cm.activeNetwork)?.hasTransport(android.net.NetworkCapabilities.TRANSPORT_CELLULAR) == true
    } catch (_: Exception) {
        false
    }
    Thread {
        fun why(e: Exception) = (e.message ?: e.javaClass.simpleName).take(80)
        fun isOk(b: ByteArray, n: Int) = n == 2 && b[0] == 'o'.code.toByte() && b[1] == 'k'.code.toByte()
        var t = "no answer"
        var u = "no answer"
        try {
            val addr = java.net.InetAddress.getByName(a) // a literal address: nothing is looked up
            try {
                java.net.Socket().use { s ->
                    s.connect(java.net.InetSocketAddress(addr, tcp), 4000)
                    s.soTimeout = 3000
                    s.getOutputStream().apply {
                        write(word)
                        flush()
                    }
                    val b = ByteArray(2)
                    t = if (isOk(b, s.getInputStream().read(b))) "ok" else "connected, no word back"
                }
            } catch (_: java.net.SocketTimeoutException) {
                t = "timeout"
            } catch (e: Exception) {
                t = why(e)
            }
            try {
                java.net.DatagramSocket().use { d ->
                    d.soTimeout = 900
                    for (i in 0 until 3) {
                        d.send(java.net.DatagramPacket(word, word.size, addr, udp))
                        try {
                            val r = java.net.DatagramPacket(ByteArray(8), 8)
                            d.receive(r)
                            if (isOk(r.data, r.length)) {
                                u = "ok"
                                break
                            }
                        } catch (_: java.net.SocketTimeoutException) {
                        }
                    }
                }
            } catch (e: Exception) {
                u = why(e)
            }
        } catch (e: Exception) {
            t = why(e)
            u = t
        }
        main.post {
            reaching = false
            Diag.log("reach test for the PC: tcp $t, udp $u")
            if (!destroyed) sendCtrl(JSONObject().put("t", "reach").put("tcp", t).put("udp", u).put("net", if (cellular) "cellular" else "other"))
        }
    }.start()
}
