package com.palmdesk.core

import android.app.Activity
import android.content.Context
import android.content.Intent
import android.content.SharedPreferences
import android.content.res.Configuration
import android.os.Build
import android.os.Bundle
import android.util.Base64
import android.view.KeyEvent
import com.palmdesk.api.Core
import com.palmdesk.api.Screen
import com.palmdesk.api.Shell
import okhttp3.OkHttpClient
import java.security.KeyFactory
import java.security.KeyPair
import java.security.KeyPairGenerator
import java.security.MessageDigest
import java.security.SecureRandom
import java.security.Signature
import java.security.cert.CertificateException
import java.security.cert.X509Certificate
import java.security.spec.ECGenParameterSpec
import java.security.spec.PKCS8EncodedKeySpec
import java.security.spec.X509EncodedKeySpec
import java.util.concurrent.TimeUnit
import javax.net.ssl.SSLContext
import javax.net.ssl.X509TrustManager

/** The core's entry point, created by the shell. */
class Entry : Core {
    override fun screen(kind: String, activity: Activity, shell: Shell): Screen = when (kind) {
        "session" -> SessionScreen(activity, shell)
        "share" -> ShareScreen(activity, shell)
        else -> MainScreen(activity, shell)
    }
}

/** A screen with nothing to do for most lifecycle calls. */
abstract class BaseScreen(val act: Activity, val shell: Shell) : Screen {
    override fun onCreate(state: Bundle?) {}
    override fun onStart() {}
    override fun onResume() {}
    override fun onPause() {}
    override fun onStop() {}
    override fun onDestroy() {}
    override fun onBackPressed(): Boolean = false
    override fun onWindowFocusChanged(hasFocus: Boolean) {}
    override fun onConfigurationChanged(config: Configuration) {}
    override fun onNewIntent(intent: Intent) {}
    override fun dispatchKeyEvent(event: KeyEvent): Boolean = false
    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {}
}

object Config {
    /** The server (signaling and updates) and the pin of its certificate.
     *  The source names none: the build takes them from
     *  android/keystore/server.properties (see core/build.gradle.kts). */
    val SERVER: String = BuildConfig.SERVER
    val BASE: String = BuildConfig.SERVER_BASE
    val PIN: String = BuildConfig.SERVER_PIN
    const val PROTO_VERSION = 1

    /** Control-channel features this app speaks: 2 = mouse mode, icons on request, pausing;
     *  3 = two-finger scrolling by touch, keyboard requests tied to clicks;
     *  4 = smooth wheel scrolling paced by the PC, connecting on the local network;
     *  5 = shared clipboard, pasting that suits the target, files to the PC;
     *  6 = its WebRTC receives H.265 (shell 2: LiveKit's build; the old one
     *      lists H.265 too but cannot unpack it);
     *  7 = the session outlives its signaling link: the PC goes by this app's
     *      pings, and "end" is said on the control channel;
     *  8 = tells the PC what its connection did (Diag), and tries, when the
     *      PC asks, whether the PC's own address can be reached from where
     *      this phone is;
     *  9 = signs its connect and its bye through the server (the server can
     *      no longer ask for a session in this phone's name, nor end one
     *      that is connected), and its bye on the local link; takes the
     *      PC's accept, reject, bye and error on the local link only signed,
     *      once the PC is known to sign them (Prefs.lanSigned, see LanLink). */
    const val APP_PROTOCOL = 9

    fun deviceName(): String = "${Build.MANUFACTURER} ${Build.MODEL}".trim()
}

/**
 * What the connection did, in the app's own words: why it reconnected, how
 * long each step took, what the system did to the app in the background.
 * Only the phone knows these, and the phone is rarely on a cable: so the
 * last lines are kept and handed to the PC, which writes them into its log.
 * Connection matters only: never anything typed, copied, shared or shown.
 */
object Diag {
    private const val KEEP = 80
    private val lines = ArrayDeque<Pair<Long, String>>()
    private var seq = 0L
    private var given = 0L
    private val clock = java.text.SimpleDateFormat("HH:mm:ss.SSS", java.util.Locale.US)

    @Synchronized
    fun log(msg: String) {
        android.util.Log.i("palmdesk", msg)
        seq++
        lines.addLast(seq to "${clock.format(java.util.Date())} $msg")
        while (lines.size > KEEP) lines.removeFirst()
    }

    /** The lines the PC has not had yet, oldest first, at most max. */
    @Synchronized
    fun fresh(max: Int): List<Pair<Long, String>> = lines.filter { it.first > given }.take(max)

    /** The PC has the lines up to this one. */
    @Synchronized
    fun gave(upTo: Long) {
        if (upTo > given) given = upTo
    }
}

fun b64(b: ByteArray): String = Base64.encodeToString(b, Base64.NO_WRAP)
fun unb64(s: String): ByteArray = Base64.decode(s, Base64.NO_WRAP)
fun sha256hex(b: ByteArray): String = MessageDigest.getInstance("SHA-256").digest(b).joinToString("") { "%02x".format(it) }

/** Checks a base64 DER ECDSA signature over SHA-256(msg). */
fun verifySig(pubB64: String, msg: String, sigB64: String): Boolean = try {
    val pub = KeyFactory.getInstance("EC").generatePublic(X509EncodedKeySpec(unb64(pubB64)))
    val s = Signature.getInstance("SHA256withECDSA")
    s.initVerify(pub)
    s.update(msg.toByteArray(Charsets.UTF_8))
    s.verify(unb64(sigB64))
} catch (_: Exception) {
    false
}

/** This phone's P-256 identity, kept in app-private storage until the phone
 *  unpairs (see renew). */
class Identity private constructor(private val kp: KeyPair) {
    val pubB64: String = b64(kp.public.encoded)
    val id: String = idOf(pubB64)

    fun sign(msg: String): String {
        val s = Signature.getInstance("SHA256withECDSA")
        s.initSign(kp.private)
        s.update(msg.toByteArray(Charsets.UTF_8))
        return b64(s.sign())
    }

    companion object {
        @Volatile private var cached: Identity? = null

        private fun store(ctx: Context) = ctx.applicationContext.getSharedPreferences("identity", Context.MODE_PRIVATE)

        fun load(ctx: Context): Identity {
            cached?.let { return it }
            synchronized(this) {
                cached?.let { return it }
                val p = store(ctx)
                val priv = p.getString("priv", null)
                val pub = p.getString("pub", null)
                if (priv != null && pub != null) {
                    try {
                        val kf = KeyFactory.getInstance("EC")
                        return Identity(KeyPair(kf.generatePublic(X509EncodedKeySpec(unb64(pub))), kf.generatePrivate(PKCS8EncodedKeySpec(unb64(priv))))).also { cached = it }
                    } catch (_: Exception) {
                    }
                }
                return create(p)
            }
        }

        /**
         * Throws this phone's identity away and makes a new one; for
         * unpairing. Whatever the old one signed (the unpairing above all,
         * which the server sees) then means nothing to a PC this phone
         * pairs with later, and a PC that never heard of the unpairing
         * trusts a key that no longer exists anywhere. The user's settings
         * are not part of it.
         */
        fun renew(ctx: Context): Identity = synchronized(this) {
            val p = store(ctx)
            p.edit().clear().commit() // gone even if the new one cannot be written
            create(p)
        }

        private fun create(p: SharedPreferences): Identity {
            val g = KeyPairGenerator.getInstance("EC")
            g.initialize(ECGenParameterSpec("secp256r1"))
            val kp = g.generateKeyPair()
            p.edit().putString("priv", b64(kp.private.encoded)).putString("pub", b64(kp.public.encoded)).commit()
            return Identity(kp).also { cached = it }
        }

        fun idOf(pubB64: String): String {
            val h = MessageDigest.getInstance("SHA-256").digest(unb64(pubB64))
            return h.take(16).joinToString("") { "%02x".format(it) }
        }

        fun verify(pubB64: String, msg: String, sigB64: String): Boolean = verifySig(pubB64, msg, sigB64)
    }
}

/** The paired PC and the user's preferences. */
class Prefs(ctx: Context) {
    private val p = ctx.applicationContext.getSharedPreferences("palmdesk", Context.MODE_PRIVATE)

    var hostId: String?
        get() = p.getString("hostId", null)
        set(v) = p.edit().putString("hostId", v).apply()
    var hostPub: String?
        get() = p.getString("hostPub", null)
        set(v) = p.edit().putString("hostPub", v).apply()
    var hostName: String?
        get() = p.getString("hostName", null)
        set(v) = p.edit().putString("hostName", v).apply()

    /** Windows display scaling in percent; 0 picks one from the screen density. */
    var scale: Int
        get() = p.getInt("scale", 0)
        set(v) = p.edit().putInt("scale", v).apply()
    var autoKeyboard: Boolean
        get() = p.getBoolean("autoKeyboard", true)
        set(v) = p.edit().putBoolean("autoKeyboard", v).apply()

    /** The PC's sound plays on the phone. */
    var sound: Boolean
        get() = p.getBoolean("sound", false)
        set(v) = p.edit().putBoolean("sound", v).apply()

    /** Text copied on the PC lands on the phone's clipboard and back. */
    var clipSync: Boolean
        get() = p.getBoolean("clipSync", true)
        set(v) = p.edit().putBoolean("clipSync", v).apply()

    /** Video bitrate in bits per second. */
    var bitrate: Int
        get() = p.getInt("bitrate", 8_000_000)
        set(v) = p.edit().putInt("bitrate", v).apply()

    /** Pictures a second asked of the PC on the local network: 0 what the
     *  screen refreshes at if the video decoder says it keeps up (90 or 120),
     *  60 never more than 60, 120 the screen's rate whatever the decoder
     *  says. */
    var fps: Int
        get() = p.getInt("fps", 0)
        set(v) = p.edit().putInt("fps", v).apply()

    /** "mouse" (touchpad with a pointer) or "touch" (tap where you touch). */
    var mode: String
        get() = p.getString("mode", "mouse") ?: "mouse"
        set(v) = p.edit().putString("mode", v).apply()

    /** Pointer speed for mouse mode, 0.8 to 4. */
    var mouseSpeed: Float
        get() = p.getFloat("mouseSpeed", 2.0f)
        set(v) = p.edit().putFloat("mouseSpeed", v).apply()

    /** Where the copy/paste keys sit on the left edge: 0 top .. 1 bottom. */
    var sideKeysY: Float
        get() = p.getFloat("sideKeysY", 0.35f)
        set(v) = p.edit().putFloat("sideKeysY", v).apply()

    /** Two-finger scrolling: "wheel" (a smooth wheel that glides on, works in
     *  every app) or "touch" (a touch drag, for apps made for touch). */
    var scrollMode: String
        get() = p.getString("scroll2", "wheel") ?: "wheel"
        set(v) = p.edit().putString("scroll2", v).apply()

    /** Where the paired PC takes direct connections on the local network. */
    fun lanAddrFor(host: String): String? {
        val v = p.getString("lanAddr", null) ?: return null
        return if (v.substringBefore('|') == host) v.substringAfter('|').ifEmpty { null } else null
    }

    fun setLanAddr(host: String, addr: String) {
        val v = "$host|$addr"
        if (p.getString("lanAddr", null) != v) p.edit().putString("lanAddr", v).apply()
    }

    /** Whether the paired PC is known to sign what it says about a session
     *  on the local link (protocol 9 on): its word there then counts only
     *  signed (see LanLink). Learned from its lan-hello, a signed word, or
     *  the hello of a session; unlearned only from a session's hello (which
     *  nobody but the PC can make), so that nobody on the network can talk
     *  the phone out of it. */
    fun lanSigned(host: String): Boolean = p.getString("lanSigned", null) == host

    fun setLanSigned(host: String, on: Boolean) {
        if (lanSigned(host) == on) return
        if (on) p.edit().putString("lanSigned", host).apply() else p.edit().remove("lanSigned").apply()
    }

    /** When a session was last live, and whether the user ended it on purpose:
     *  a session the system cut off comes back when the app is opened again. */
    var sessionAt: Long
        get() = p.getLong("sessionAt", 0)
        set(v) = p.edit().putLong("sessionAt", v).apply()
    var sessionEnded: Boolean
        get() = p.getBoolean("sessionEnded", true)
        set(v) = p.edit().putBoolean("sessionEnded", v).apply()

    var askedNotifications: Boolean
        get() = p.getBoolean("askedNotifications", false)
        set(v) = p.edit().putBoolean("askedNotifications", v).apply()

    fun forget() = p.edit().remove("hostId").remove("hostPub").remove("hostName").remove("lanAddr").remove("lanSigned").apply()
}

/** One HTTP client for the WebSocket and the update downloads, pinned to the server's key. */
object Net {
    private val trustManager = object : X509TrustManager {
        override fun checkClientTrusted(chain: Array<X509Certificate>, authType: String) {}
        override fun checkServerTrusted(chain: Array<X509Certificate>, authType: String) {
            if (chain.isEmpty()) throw CertificateException("no certificate")
            val pin = b64(MessageDigest.getInstance("SHA-256").digest(chain[0].publicKey.encoded))
            if (pin != Config.PIN) throw CertificateException("server pin mismatch")
        }

        override fun getAcceptedIssuers(): Array<X509Certificate> = arrayOf()
    }

    val client: OkHttpClient by lazy {
        val ctx = SSLContext.getInstance("TLS")
        ctx.init(null, arrayOf(trustManager), SecureRandom())
        OkHttpClient.Builder()
            .sslSocketFactory(ctx.socketFactory, trustManager)
            .hostnameVerifier { _, _ -> true } // identity is checked by the pin above
            .connectTimeout(15, TimeUnit.SECONDS)
            .readTimeout(0, TimeUnit.SECONDS)
            .pingInterval(20, TimeUnit.SECONDS)
            .build()
    }

    /** For downloads: same pin, a read timeout so a stalled download fails. */
    val download: OkHttpClient by lazy { client.newBuilder().readTimeout(30, TimeUnit.SECONDS).build() }
}
