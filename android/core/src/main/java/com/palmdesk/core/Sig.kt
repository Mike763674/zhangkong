package com.palmdesk.core

import android.content.Context
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import org.json.JSONArray
import org.json.JSONObject
import org.webrtc.EglBase
import org.webrtc.DefaultVideoDecoderFactory
import org.webrtc.DefaultVideoEncoderFactory
import org.webrtc.PeerConnectionFactory

/**
 * The one signaling connection of the app: a WebSocket to the palmdesk
 * server, TLS pinned to the server's key, authenticated by signing the
 * server's challenge. Screens attach to it; it stays up while any screen is
 * attached (and a minute after, so moving between screens reuses it) and
 * reconnects by itself. Everything runs on the main thread.
 */
object SigHub {
    interface Listener {
        fun onReady() {}
        fun onMessage(m: JSONObject) {}
        fun onDown(reason: String) {}
    }

    private val main = Handler(Looper.getMainLooper())
    private val listeners = LinkedHashSet<Listener>()
    private var identity: Identity? = null
    private var ws: WebSocket? = null
    private var gen = 0
    private var retries = 0

    /** Signed in: messages can be sent (the server reads them after the
     *  sign-in, so nothing waits for its welcome). */
    var ready = false
        private set
    private var welcomed = false

    /** ICE servers from the welcome (STUN only for phones; TURN comes with a session). */
    var ice: JSONArray = JSONArray()
        private set

    var lastError = ""
        private set

    private val closer = Runnable { if (listeners.isEmpty()) shutdown() }
    private val retry = Runnable { if (ws == null && listeners.isNotEmpty()) connect() }

    fun attach(ctx: Context, l: Listener) {
        main.removeCallbacks(closer)
        if (identity == null) identity = Identity.load(ctx)
        listeners.add(l)
        when {
            ws == null -> {
                main.removeCallbacks(retry)
                connect()
            }
            ready -> main.post { if (l in listeners && ready) l.onReady() }
        }
    }

    fun detach(l: Listener) {
        listeners.remove(l)
        if (listeners.isEmpty()) {
            main.removeCallbacks(closer)
            main.postDelayed(closer, 60_000)
        }
    }

    /** This phone took a new identity (unpairing, see Unpairing in
     *  MainScreen.kt): the link signed in with the old one is closed, without
     *  a word to the screens (shutdown), and a new one signs in at once if a
     *  screen is attached (kick), or when one next is. */
    fun reidentify(id: Identity) {
        identity = id
        shutdown()
        kick()
    }

    /** Reconnect at once if the connection is down (e.g. back from the background). */
    fun kick() {
        if (ws == null && listeners.isNotEmpty()) {
            main.removeCallbacks(retry)
            retries = 0
            connect()
        }
    }

    /**
     * Starts over with a new connection unless the current one was begun
     * after `since` (SystemClock.elapsedRealtime). For when the system froze
     * the app: it closes a frozen app's connections underneath it, and the
     * app hears of that only when it next reads or writes, so a request
     * written right after waking would go nowhere and be waited for. A
     * connection begun since the app woke is as new as it gets: starting
     * that one over would only throw away the part of its handshake that is
     * done (0.4 s of 0.7 s, when this was measured).
     */
    fun renew(since: Long) {
        if (listeners.isEmpty()) return
        if (ws != null && startedAt > since) return
        ws = null
        ready = false
        welcomed = false
        gen++
        dropTries()
        main.removeCallbacks(retry)
        retries = 0
        connect()
    }

    private var startedAt = 0L

    // A round of connecting is usually one connection. When that one shows
    // no sign of life, a second is begun beside it, and the first of the two
    // to hear from the server is the link; the other is let go.
    //
    // Why: the connection's first packet gets lost now and then on the way
    // to the server, and the system waits a second before it sends it again,
    // then two more: on 2026-12-06 one return in fourteen took 4.0 s here
    // where the others took 0.81-0.96 s. A connection that has not even
    // reached the server after STALL_MS (it takes about 0.3 s) is in that
    // state, and a second one, begun then, is up 3 s before it.
    private class Try(val n: Int, val t0: Long) {
        var socket: WebSocket? = null
        @Volatile var tcpMs = -1L  // reached the server
        @Volatile var openMs = -1L // encrypted, and the server took it for a WebSocket
        var over = false
    }

    /** Sockets that note when they have reached the server (OkHttp tells a
     *  WebSocket's event listener nothing: it replaces it with none). */
    private class Timed(val t: Try) : javax.net.SocketFactory() {
        override fun createSocket(): java.net.Socket = object : java.net.Socket() {
            override fun connect(endpoint: java.net.SocketAddress?, timeout: Int) {
                super.connect(endpoint, timeout)
                t.tcpMs = SystemClock.elapsedRealtime() - t.t0
            }
        }

        private fun no(): java.net.Socket = throw UnsupportedOperationException("unconnected sockets only")
        override fun createSocket(host: String?, port: Int) = no()
        override fun createSocket(host: String?, port: Int, localHost: java.net.InetAddress?, localPort: Int) = no()
        override fun createSocket(host: java.net.InetAddress?, port: Int) = no()
        override fun createSocket(address: java.net.InetAddress?, port: Int, localAddress: java.net.InetAddress?, localPort: Int) = no()
    }

    private val tries = ArrayList<Try>()
    private var won = false
    private val second = Runnable { secondTry() }
    private const val STALL_MS = 500L
    private const val LATE_MS = 1800L // not up by then (it takes under a second): another try, whatever the reason

    private fun dropTries() {
        main.removeCallbacks(second)
        tries.forEach {
            it.over = true
            it.socket?.cancel()
        }
        tries.clear()
    }

    private fun connect() {
        val round = ++gen
        ready = false
        welcomed = false
        won = false
        dropTries()
        startedAt = SystemClock.elapsedRealtime()
        Diag.log("server link: connecting")
        begin(round)
        main.postDelayed(second, STALL_MS)
    }

    private fun begin(round: Int) {
        val t = Try(tries.size + 1, SystemClock.elapsedRealtime())
        tries.add(t)
        val client = Net.client.newBuilder().socketFactory(Timed(t)).build()
        val s = client.newWebSocket(Request.Builder().url(Config.SERVER).build(), object : WebSocketListener() {
            override fun onOpen(webSocket: WebSocket, response: Response) {
                t.openMs = SystemClock.elapsedRealtime() - t.t0
            }

            override fun onMessage(webSocket: WebSocket, text: String) {
                val m = jsonOf(text)
                if (m == null) {
                    Diag.log("server link: dropped a message that cannot be read")
                    return
                }
                main.post {
                    if (round != gen || t.over) return@post
                    if (!won) {
                        won = true
                        main.removeCallbacks(second)
                        ws = t.socket
                        tries.filter { it !== t }.forEach {
                            it.over = true
                            it.socket?.cancel()
                        }
                        Diag.log("server link: up in ${SystemClock.elapsedRealtime() - startedAt} ms (reached the server in ${t.tcpMs} ms, open at ${t.openMs} ms" + (if (t.n > 1) "; this is the second connection, begun ${t.t0 - startedAt} ms in" else "") + ")")
                    }
                    try {
                        handle(m)
                    } catch (e: Exception) {
                        dropped(m, e)
                    }
                }
            }

            override fun onFailure(webSocket: WebSocket, e: Throwable, response: Response?) {
                main.post { lost(round, t, e.message ?: "network error") }
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                main.post { lost(round, t, reason.ifEmpty { "closed" }) }
            }
        })
        t.socket = s
        if (!won && tries.size == 1) ws = s
    }

    /** A try ended. The link is down when it was the one in use, or the last one trying. */
    private fun lost(round: Int, t: Try, reason: String) {
        if (round != gen || t.over) return
        t.over = true
        if (won || tries.all { it.over }) down(reason)
    }

    private fun secondTry() {
        if (won || ws == null || tries.size != 1) return
        val t = tries[0]
        val waited = SystemClock.elapsedRealtime() - t.t0
        when {
            t.tcpMs < 0 -> {
                Diag.log("server link: the server not reached in $waited ms, a second connection beside the first")
                begin(gen)
            }
            waited < LATE_MS -> main.postDelayed(second, LATE_MS - waited)
            else -> {
                Diag.log("server link: not up after $waited ms, a second connection beside the first")
                begin(gen)
            }
        }
    }

    private fun handle(m: JSONObject) {
        when (m.optString("t")) {
            "challenge" -> {
                val id = identity ?: return
                val nonce = m.optJSONObject("d")?.optString("nonce").orEmpty()
                if (nonce.isEmpty()) {
                    // No signing in without one: this link is no use.
                    down("bad challenge")
                    return
                }
                val hello = JSONObject().put("role", "phone").put("pub", id.pubB64).put("name", Config.deviceName()).put("ver", Config.PROTO_VERSION)
                send("hello", null, hello)
                send("auth", null, JSONObject().put("sig", id.sign("palmdesk-auth:phone:$nonce")))
                // Ready right away: a session request goes out in the same
                // flight as the sign-in, a round trip sooner.
                ready = true
                listeners.toList().forEach { it.onReady() }
            }
            "welcome" -> {
                ice = m.optJSONObject("d")?.optJSONArray("ice") ?: JSONArray()
                welcomed = true
                retries = 0
                lastError = ""
            }
            "error" -> if (!welcomed) down(m.optString("err")) else dispatch(m)
            else -> dispatch(m)
        }
    }

    /** Each screen on its own: one that cannot make sense of a message does
     *  not keep it from the others. */
    private fun dispatch(m: JSONObject) = listeners.toList().forEach {
        try {
            it.onMessage(m)
        } catch (e: Exception) {
            dropped(m, e)
        }
    }

    /** A message that makes no sense (from a server gone wrong) is dropped
     *  with a line in the log: it must not end the app, whose main thread
     *  has nothing to catch it. */
    private fun dropped(m: JSONObject, e: Exception) =
        Diag.log("server link: dropped a \"${m.optString("t").take(24)}\" that makes no sense (${e.javaClass.simpleName})")

    private fun down(reason: String) {
        ws = null
        ready = false
        welcomed = false
        gen++
        dropTries()
        lastError = reason
        Diag.log("server link: down ($reason)")
        listeners.toList().forEach { it.onDown(reason) }
        if (listeners.isNotEmpty()) {
            // The first new try at once (it used to wait a second, also when
            // the app had just come back and found the link closed by the
            // system: a second before the reconnection even began); then
            // 1, 2, 4, 8, 15 seconds apart.
            val delay = if (retries == 0) 0L else minOf(15_000L, 500L shl minOf(retries, 5))
            retries++
            main.removeCallbacks(retry)
            main.postDelayed(retry, delay)
        }
    }

    private fun shutdown() {
        gen++
        main.removeCallbacks(retry)
        val link = ws
        tries.removeAll { it.socket === link } // this one says goodbye; the rest are dropped
        dropTries()
        link?.close(1000, "bye")
        ws = null
        ready = false
        welcomed = false
    }

    fun send(t: String, sid: String? = null, d: JSONObject? = null, err: String? = null): Boolean {
        val m = JSONObject().put("t", t)
        if (sid != null) m.put("sid", sid)
        if (d != null) m.put("d", d)
        if (err != null) m.put("err", err)
        // Nothing goes out ahead of the sign-in: a connection that is still
        // being made would queue it and send it first, and the server would
        // take that for a failed sign-in.
        if (!ready && t != "hello" && t != "auth") return false
        return ws?.send(m.toString()) ?: false
    }

    /** Sends an end-to-end signed signal inside a session. */
    fun signal(sid: String, kind: String, payload: String): Boolean {
        val id = identity ?: return false
        return send("signal", sid, JSONObject().put("kind", kind).put("payload", payload).put("sig", id.sign("palmdesk-signal:$sid:$kind:$payload")))
    }

    /**
     * Asks the PC for session sid (protocol 9). The options go as they
     * are, which a PC from before goes by, and once more inside "auth" as
     * the string signed, with this phone's clock: a PC from protocol 9 on
     * goes by that alone, takes it only within two minutes of its own
     * clock and only once, and from a phone that has once connected on a
     * signed request never takes one unsigned. So the server can neither
     * ask in this phone's name nor change what it asks for. (Signed with
     * the key the server knows this phone by, which is the one the PC
     * checks.)
     */
    fun connect(hostId: String, sid: String, opts: JSONObject): Boolean {
        val id = identity ?: return false
        val o = opts.toString()
        val ts = System.currentTimeMillis()
        val auth = JSONObject().put("o", o).put("ts", ts).put("sig", id.sign("palmdesk-connect:$hostId:$sid:$ts:$o"))
        return send("connect", sid, JSONObject().put("hostId", hostId).put("opts", JSONObject(o).put("auth", auth)))
    }

    /** Ends session sid through the server, signed (protocol 9): from a
     *  phone that signs, a PC takes an unsigned bye for no more than the
     *  loss of this phone's link to the server (which is what the server
     *  says itself, as "peer-gone"). */
    fun bye(sid: String, err: String?): Boolean {
        val id = identity ?: return false
        return send("bye", sid, JSONObject().put("sig", id.sign("palmdesk-bye:$sid:${err.orEmpty()}")), err)
    }
}

/** The JSON object in a message from the server or the local link, or null
 *  when it holds none. The parser recurses: a message nested some thousands
 *  deep runs it out of stack, and that is a StackOverflowError, no
 *  Exception, which nothing on the threads these are read on would catch
 *  either (the app would end). */
internal fun jsonOf(text: String): JSONObject? = try {
    JSONObject(text)
} catch (_: Exception) {
    null
} catch (_: StackOverflowError) {
    null
}

/** WebRTC set up once per process, on a background thread as soon as the
 *  app starts: starting a session then costs nothing. */
object Rtc {
    private val eglLock = Any()
    private val factoryLock = Any()
    @Volatile private var egl: EglBase? = null
    @Volatile private var factory: PeerConnectionFactory? = null

    fun egl(): EglBase = egl ?: synchronized(eglLock) { egl ?: EglBase.create().also { egl = it } }

    fun factory(ctx: Context): PeerConnectionFactory = factory ?: synchronized(factoryLock) {
        factory ?: run {
            PeerConnectionFactory.initialize(PeerConnectionFactory.InitializationOptions.builder(ctx.applicationContext).createInitializationOptions())
            val e = egl()
            // The PC's sound plays as media (the media volume, the speaker or
            // whatever headphones are on, stereo), not as a call, which is what
            // WebRTC assumes by itself. Nothing is ever recorded.
            val audio = try {
                org.webrtc.audio.JavaAudioDeviceModule.builder(ctx.applicationContext)
                    .setUseStereoOutput(true)
                    .setUseHardwareAcousticEchoCanceler(false)
                    .setUseHardwareNoiseSuppressor(false)
                    .setAudioAttributes(
                        android.media.AudioAttributes.Builder()
                            .setUsage(android.media.AudioAttributes.USAGE_MEDIA)
                            .setContentType(android.media.AudioAttributes.CONTENT_TYPE_MUSIC)
                            .build(),
                    )
                    .createAudioDeviceModule()
            } catch (_: Throwable) {
                null
            }
            PeerConnectionFactory.builder()
                .setVideoDecoderFactory(DefaultVideoDecoderFactory(e.eglBaseContext))
                .setVideoEncoderFactory(DefaultVideoEncoderFactory(e.eglBaseContext, true, true))
                .apply { if (audio != null) setAudioDeviceModule(audio) }
                .createPeerConnectionFactory()
                .also {
                    factory = it
                    audio?.release() // the factory keeps its own hold on it
                }
        }
    }

    /** Gets WebRTC ready in the background. */
    fun warm(ctx: Context) {
        if (factory != null) return
        val app = ctx.applicationContext
        Thread({
            try {
                factory(app)
            } catch (_: Throwable) {
            }
        }, "palmdesk-rtc").start()
    }
}
