package com.palmdesk.core

import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import org.json.JSONObject
import java.io.BufferedInputStream
import java.io.ByteArrayOutputStream
import java.io.InputStream
import java.io.OutputStream
import java.net.Inet4Address
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.Socket
import java.util.concurrent.Executors

/**
 * A direct connection to the PC on the local network (the PC's LanPort):
 * none of the round trips to the server, so at home a session starts in a
 * fraction of the time. One JSON message per line over TCP. The PC proves
 * it is the paired PC by signing a nonce, and this phone signs its request
 * over that nonce. The nonce is the PC's, and anyone on the network can show
 * this phone an old hello again, or write into the link: from protocol 9 on
 * the PC signs what it says about a session (accept, reject, bye, error)
 * over the session id this phone picked, and once the PC is known to do
 * that (Prefs.lanSigned), such a word without its signature is dropped
 * here. Only the PC itself can say that it does so no more (noteProto); and
 * what an accept says, its signed offer says as well (see onSignal), so a PC
 * put back to an older version is connected to at once all the same.
 * Callbacks run on the main thread.
 */
class LanLink private constructor(
    val addr: String,
    private val hostId: String,
    private val hostPub: String,
    private val network: Network?,
    private val prefs: Prefs,
) {
    interface Listener {
        fun onLanReady(link: LanLink)
        fun onLanMessage(link: LanLink, m: JSONObject)
        fun onLanDown(link: LanLink, reason: String)
    }

    private val main = Handler(Looper.getMainLooper())
    private val writer = Executors.newSingleThreadExecutor()
    @Volatile private var socket: Socket? = null
    @Volatile private var out: OutputStream? = null
    private val started = SystemClock.elapsedRealtime()

    private var listener: Listener? = null
    private val early = ArrayList<JSONObject>()
    private var downReason: String? = null

    @Volatile var closed = false
        private set
    var ready = false
        private set
    var nonce = ""
        private set

    /** The protocol the PC's hello says it speaks (0 before protocol 9).
     *  Not signed: it only ever makes this phone ask more of the PC. */
    var helloV = 0
        private set

    /** The protocol the PC said it speaks on the connection under way, where
     *  nobody else can write (the hello on the connection's control channel,
     *  SessionScreen.hostSaid); 0 while it has not said. Set by the session
     *  screen that takes the link. */
    var pcSaid: () -> Int = { 0 }

    /** Takes the link's events; what happened before is replayed. */
    fun attach(l: Listener) {
        listener = l
        when {
            downReason != null -> main.post { if (listener == l) l.onLanDown(this, downReason ?: "") }
            ready -> main.post {
                if (listener != l) return@post
                l.onLanReady(this)
                early.forEach { l.onLanMessage(this, it) }
                early.clear()
            }
        }
    }

    private fun start() {
        Thread({ run() }, "palmdesk-lan").start()
    }

    private fun run() {
        try {
            val i = addr.lastIndexOf(':')
            val s = Socket()
            socket = s
            network?.bindSocket(s) // straight onto the Wi-Fi, past any VPN
            s.tcpNoDelay = true
            s.connect(InetSocketAddress(InetAddress.getByName(addr.substring(0, i)), addr.substring(i + 1).toInt()), 1500)
            Diag.log("local link: connected in ${SystemClock.elapsedRealtime() - started}ms")
            if (closed) {
                s.close()
                return
            }
            s.soTimeout = 3000
            val input = BufferedInputStream(s.getInputStream(), 16 * 1024)
            out = s.getOutputStream()
            val hello = jsonOf(readLine(input, 64 * 1024) ?: throw Exception("closed")) ?: throw Exception("bad hello")
            val d = hello.getJSONObject("d")
            val n = d.getString("nonce")
            if (hello.optString("t") != "lan-hello" || d.optString("id") != hostId ||
                !Identity.verify(hostPub, "palmdesk-lan-hello:$hostId:$n", d.optString("sig"))
            ) {
                throw Exception("not this phone's PC")
            }
            val v = d.optInt("v", 0)
            s.soTimeout = 0
            Diag.log("local link: PC verified in ${SystemClock.elapsedRealtime() - started}ms")
            main.post {
                if (closed) return@post
                nonce = n
                helloV = v
                if (v >= 9) prefs.setLanSigned(hostId, true)
                ready = true
                listener?.onLanReady(this)
            }
            while (true) {
                val line = readLine(input, 1 shl 20) ?: break
                val m = jsonOf(line) ?: continue
                main.post {
                    if (closed || !vouched(m)) return@post
                    val l = listener
                    if (l != null) l.onLanMessage(this, m) else early.add(m)
                }
            }
            main.post { down("closed") }
        } catch (e: Exception) {
            main.post { down(e.message ?: e.javaClass.simpleName) }
        }
    }

    /**
     * Whether a message on the link may be acted on (main thread): what the
     * PC says about a session must carry its signature over
     * "palmdesk-lan-ctl:<PC>:<session id>:<t>:<err>" once the PC is known to
     * give one. A PC from before protocol 9 gives none, and its word counts
     * as it always did. Signals are checked where they are taken (onSignal).
     */
    private fun vouched(m: JSONObject): Boolean {
        val t = m.optString("t")
        if (t != "accept" && t != "reject" && t != "bye" && t != "error") return true
        val sig = m.optJSONObject("d")?.optString("sig").orEmpty()
        if (sig.isNotEmpty() && Identity.verify(hostPub, "palmdesk-lan-ctl:$hostId:${m.optString("sid")}:$t:${m.optString("err")}", sig)) {
            prefs.setLanSigned(hostId, true)
            return true
        }
        // What the PC has said of itself on the connection by now counts
        // first: put back to a version from before protocol 9, it is taken at
        // its unsigned word again from the moment it says so (in its hello on
        // the connection's control channel, a moment after the connection is
        // up: never before the request for it went out).
        noteProto(prefs, hostId, pcSaid(), helloV)
        if (!prefs.lanSigned(hostId)) return true
        Diag.log("local link: dropped a \"$t\" without the PC's signature")
        return false
    }

    private fun down(reason: String) {
        if (closed) return
        downReason = reason
        Diag.log("local link: down ($reason)")
        close()
        listener?.onLanDown(this, reason)
    }

    /** Sends one message; false when the link is not up. */
    fun send(m: JSONObject): Boolean {
        val o = out ?: return false
        if (closed) return false
        val b = (m.toString() + "\n").toByteArray(Charsets.UTF_8)
        writer.execute {
            try {
                o.write(b)
                o.flush()
            } catch (_: Exception) {
                try {
                    socket?.close()
                } catch (_: Exception) {
                }
            }
        }
        return true
    }

    fun close() {
        if (closed) return
        closed = true
        writer.execute {
            try {
                socket?.close()
            } catch (_: Exception) {
            }
        }
        writer.shutdown()
    }

    private fun readLine(input: InputStream, max: Int): String? {
        val buf = ByteArrayOutputStream(1024)
        while (true) {
            val c = input.read()
            if (c < 0) return if (buf.size() == 0) null else buf.toString("UTF-8")
            if (c == '\n'.code) return buf.toString("UTF-8")
            buf.write(c)
            if (buf.size() > max) throw Exception("message too long")
        }
    }

    companion object {
        private var prepared: LanLink? = null

        /**
         * Settles whether the PC signs its word on the local link (see
         * vouched) by what it said of itself on a session: said is the
         * protocol in the hello on the session's control channel, which
         * nobody but the PC can make (0 while there is none). From 9 on it
         * signs. Below that it was put back to an older version, and its
         * unsigned word counts again: unless the link's hello says 9 or later
         * (helloV), for then the PC was brought up to date after it said so
         * (on an earlier connection). Anyone could have changed that hello,
         * which is why it only ever keeps this phone asking more.
         */
        fun noteProto(prefs: Prefs, hostId: String, said: Int, helloV: Int) {
            when {
                said >= 9 -> prefs.setLanSigned(hostId, true)
                said in 1..8 && helloV < 9 -> prefs.setLanSigned(hostId, false)
            }
        }

        /**
         * Starts a link to the paired PC when this phone is on the same local
         * network as the PC's last known address (on mobile data, or on
         * another Wi-Fi, it isn't tried). Null when not worth trying.
         */
        fun open(ctx: Context, prefs: Prefs): LanLink? {
            val hostId = prefs.hostId ?: return null
            val hostPub = prefs.hostPub ?: return null
            val addr = prefs.lanAddrFor(hostId) ?: return null
            val net = localNetworkFor(ctx, addr.substringBeforeLast(':')) ?: return null
            return LanLink(addr, hostId, hostPub, net, prefs).also { it.start() }
        }

        /** Opens a link ahead of the session screen (the app was reopened
         *  mid-session), for take() to pick up a moment later. */
        fun prepare(ctx: Context, prefs: Prefs) {
            prepared?.close()
            prepared = open(ctx, prefs)
        }

        /** The prepared link, if it is fresh and still up. */
        fun take(): LanLink? {
            val l = prepared ?: return null
            prepared = null
            return if (!l.closed && SystemClock.elapsedRealtime() - l.started < 5000) l else {
                l.close()
                null
            }
        }

        /** The Wi-Fi (or Ethernet) network whose subnet holds this address. */
        private fun localNetworkFor(ctx: Context, ip: String): Network? {
            val host = try {
                InetAddress.getByName(ip) as? Inet4Address
            } catch (_: Exception) {
                null
            } ?: return null
            val cm = ctx.getSystemService(ConnectivityManager::class.java) ?: return null
            val hb = host.address
            // The Android emulator sits behind its own NAT on the PC: it
            // reaches the PC's address from any subnet.
            val emulator = android.os.Build.HARDWARE == "ranchu" || android.os.Build.HARDWARE == "goldfish"
            @Suppress("DEPRECATION")
            for (n in cm.allNetworks) {
                val caps = cm.getNetworkCapabilities(n) ?: continue
                if (!caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) && !caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET)) continue
                val lp = cm.getLinkProperties(n) ?: continue
                if (emulator) return n
                for (la in lp.linkAddresses) {
                    val a = la.address as? Inet4Address ?: continue
                    val bits = la.prefixLength.coerceIn(8, 32)
                    val ab = a.address
                    var same = true
                    for (bit in 0 until bits) {
                        val k = bit / 8
                        val mask = 0x80 ushr (bit % 8)
                        if ((ab[k].toInt() and mask) != (hb[k].toInt() and mask)) {
                            same = false
                            break
                        }
                    }
                    if (same) return n
                }
            }
            return null
        }
    }
}
