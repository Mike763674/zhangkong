package com.palmdesk.app

import android.app.Activity
import android.app.Application
import android.content.Context
import android.content.Intent
import android.content.res.Configuration
import android.os.Bundle
import android.util.Base64
import android.util.Log
import android.view.Gravity
import android.view.KeyEvent
import android.widget.TextView
import com.palmdesk.api.Core
import com.palmdesk.api.Screen
import com.palmdesk.api.Shell
import dalvik.system.InMemoryDexClassLoader
import org.json.JSONObject
import java.io.File
import java.io.IOException
import java.nio.ByteBuffer
import java.security.KeyFactory
import java.security.MessageDigest
import java.security.Signature
import java.security.spec.X509EncodedKeySpec

// The shell: the part of the app that is installed once. Everything else
// (the core) is a dex file it loads at start, either the one inside the APK
// or a newer one downloaded from the server and signed by the release key.

class PalmApp : Application() {
    override fun onCreate() {
        super.onCreate()
        Loader.init(this)
        val previous = Thread.getDefaultUncaughtExceptionHandler()
        Thread.setDefaultUncaughtExceptionHandler { t, e ->
            Loader.onCrash()
            previous?.uncaughtException(t, e)
        }
    }
}

/** Picks, checks and loads the core; also the Shell the core talks to. */
object Loader : Shell {
    private const val TAG = "palmdesk-shell"
    private lateinit var app: Context
    private var core: Core? = null
    @Volatile private var version = 0
    @Volatile private var versionSha = "" // the SHA-256 of a downloaded core's dex
    @Volatile private var bundled = 0
    @Volatile private var trial = false

    fun init(ctx: Context) {
        app = ctx.applicationContext
    }

    private val prefs get() = app.getSharedPreferences("shell", Context.MODE_PRIVATE)
    private val dir get() = File(app.filesDir, "core")

    @Synchronized
    fun core(): Core = core ?: load().also { core = it }

    private fun load(): Core {
        val info = JSONObject(app.assets.open("core.json").use { it.readBytes().toString(Charsets.UTF_8) })
        bundled = info.getInt("ver")
        val p = prefs
        val bad = p.getStringSet("bad", emptySet()) ?: emptySet()
        val good = p.getInt("good", 0)
        val downloaded = dir.listFiles()
            ?.mapNotNull { f -> if (f.name.endsWith(".dex")) f.name.removeSuffix(".dex").toIntOrNull() else null }
            ?.filter { it > bundled && it.toString() !in bad }
            ?.sortedDescending() ?: emptyList()
        for (v in downloaded) {
            val (dex, sha) = verified(v) ?: continue
            if (isBad(bad, v, sha)) continue
            var onTrial = false
            if (v != good) {
                // A new core gets two tries; if it crashes both times it is
                // dropped and the previous one runs again.
                val starts = if (p.getInt("trial", 0) == v) p.getInt("trialStarts", 0) + 1 else 1
                if (starts > 2) {
                    markBad(v, sha)
                    continue
                }
                p.edit().putInt("trial", v).putInt("trialStarts", starts).commit()
                onTrial = true
            }
            try {
                val c = instantiate(dex)
                version = v
                versionSha = sha
                trial = onTrial
                Log.i(TAG, "running downloaded core $v (trial=$onTrial)")
                return c
            } catch (t: Throwable) {
                Log.w(TAG, "core $v does not load", t)
                markBad(v, sha)
            }
        }
        version = bundled
        trial = false
        return instantiate(app.assets.open("core.dex").use { it.readBytes() })
    }

    private fun instantiate(dex: ByteArray): Core {
        val loader = InMemoryDexClassLoader(ByteBuffer.wrap(dex), Loader::class.java.classLoader)
        return loader.loadClass("com.palmdesk.core.Entry").getDeclaredConstructor().newInstance() as Core
    }

    /** A downloaded core's dex and its SHA-256, if the release key signed it for this shell. */
    private fun verified(v: Int): Pair<ByteArray, String>? = try {
        val c = check(File(dir, "$v.json").readText(), File(dir, "$v.sig").readText().trim())
        if (c == null || c.getInt("ver") != v) {
            null
        } else {
            val dex = File(dir, "$v.dex").readBytes()
            val sha = sha256(dex)
            if (sha == c.getString("sha256")) dex to sha else null
        }
    } catch (_: Exception) {
        null
    }

    /** The manifest's core entry, if the release key signed it and it runs on this shell. */
    private fun check(manifest: String, sig: String): JSONObject? {
        if (BuildConfig.RELEASE_PUB.isEmpty() || !verify(BuildConfig.RELEASE_PUB, manifest, sig)) return null
        val c = JSONObject(manifest).optJSONObject("core") ?: return null
        if (c.optInt("minShell", Int.MAX_VALUE) > BuildConfig.SHELL_API) return null
        return c
    }

    /**
     * Puts a core aside for good: by version and the SHA-256 of its dex, so
     * that a fixed build re-released under the same number may still be
     * tried. (Shells before this one wrote the version alone, which still
     * counts, for every build of it; and the core reads this list too, so
     * that it does not download what was put aside again: see the core's
     * Updater.)
     */
    private fun markBad(v: Int, sha: String) {
        val p = prefs
        val bad = HashSet(p.getStringSet("bad", emptySet()) ?: emptySet())
        bad.add("$v:$sha")
        p.edit().putStringSet("bad", bad).putInt("trial", 0).putInt("trialStarts", 0).commit()
        File(dir, "$v.dex").delete()
    }

    private fun isBad(bad: Set<String>, v: Int, sha: String) = v.toString() in bad || "$v:$sha" in bad

    /** A crash while a new core is on trial: do not run that core again. */
    fun onCrash() {
        if (trial) {
            trial = false
            markBad(version, versionSha)
        }
    }

    override fun shellApi() = BuildConfig.SHELL_API
    override fun versionCode() = BuildConfig.VERSION_CODE
    override fun versionName(): String = BuildConfig.VERSION_NAME
    override fun coreVersion() = version
    override fun bundledCoreVersion() = bundled
    override fun releaseKey(): String = BuildConfig.RELEASE_PUB

    override fun installCore(manifest: String, sig: String, dex: ByteArray): String? {
        val c = try {
            check(manifest, sig)
        } catch (_: Exception) {
            null
        } ?: return "签名不对或需要新版 App"
        val v = c.optInt("ver")
        val sha = sha256(dex)
        if (sha != c.optString("sha256")) return "文件校验失败"
        // What crashed here stays aside: installed again, it would only be
        // restarted into, to crash again (older cores install whatever is
        // newer than themselves).
        if (isBad(prefs.getStringSet("bad", emptySet()) ?: emptySet(), v, sha)) return "这个版本在这台手机上出过问题，不再安装"
        return try {
            dir.mkdirs()
            fun put(name: String, data: ByteArray) {
                val tmp = File(dir, "$name.tmp")
                tmp.writeBytes(data)
                val f = File(dir, name)
                f.delete()
                if (!tmp.renameTo(f)) throw IOException("rename $name")
            }
            put("$v.json", manifest.toByteArray())
            put("$v.sig", sig.toByteArray())
            put("$v.dex", dex)
            File(dir, "$v.dex").setReadOnly()
            // Keep the new version, the running one and the last one that
            // proved to work (what runs if the new one fails while the
            // running one is still on trial), nothing older.
            val good = prefs.getInt("good", 0)
            dir.listFiles()?.forEach { f ->
                val n = f.name.substringBefore('.').toIntOrNull()
                if (n != null && n != v && n != version && n != good) f.delete()
            }
            null
        } catch (e: Exception) {
            e.message ?: "写入失败"
        }
    }

    override fun markHealthy() {
        if (!trial) return
        trial = false
        prefs.edit().putInt("good", version).putInt("trial", 0).putInt("trialStarts", 0).apply()
    }

    override fun restart(activity: Activity) {
        activity.startActivity(Intent(activity, MainActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TASK))
        activity.finishAffinity()
        Runtime.getRuntime().exit(0)
    }

    private fun sha256(b: ByteArray) = MessageDigest.getInstance("SHA-256").digest(b).joinToString("") { "%02x".format(it) }

    private fun verify(pubB64: String, msg: String, sigB64: String): Boolean = try {
        val pub = KeyFactory.getInstance("EC").generatePublic(X509EncodedKeySpec(Base64.decode(pubB64, Base64.NO_WRAP)))
        val s = Signature.getInstance("SHA256withECDSA")
        s.initVerify(pub)
        s.update(msg.toByteArray(Charsets.UTF_8))
        s.verify(Base64.decode(sigB64, Base64.NO_WRAP))
    } catch (_: Exception) {
        false
    }
}

/** An activity whose content and behaviour come from the core. */
abstract class ShellActivity(private val kind: String) : Activity() {
    private var screen: Screen? = null

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val s = try {
            Loader.core().screen(kind, this, Loader)
        } catch (t: Throwable) {
            Log.e("palmdesk-shell", "core failed", t)
            Loader.onCrash()
            null
        }
        screen = s
        if (s == null) {
            setContentView(TextView(this).apply {
                text = "掌控启动失败，请重新打开；如果一直这样，请重新安装。"
                gravity = Gravity.CENTER
                textSize = 16f
            })
            return
        }
        s.onCreate(savedInstanceState)
    }

    override fun onStart() {
        super.onStart()
        screen?.onStart()
    }

    override fun onResume() {
        super.onResume()
        screen?.onResume()
    }

    override fun onPause() {
        screen?.onPause()
        super.onPause()
    }

    override fun onStop() {
        screen?.onStop()
        super.onStop()
    }

    override fun onDestroy() {
        screen?.onDestroy()
        super.onDestroy()
    }

    @Deprecated("Deprecated in Java")
    override fun onBackPressed() {
        if (screen?.onBackPressed() != true) {
            @Suppress("DEPRECATION")
            super.onBackPressed()
        }
    }

    override fun onWindowFocusChanged(hasFocus: Boolean) {
        super.onWindowFocusChanged(hasFocus)
        screen?.onWindowFocusChanged(hasFocus)
    }

    override fun onConfigurationChanged(newConfig: Configuration) {
        super.onConfigurationChanged(newConfig)
        screen?.onConfigurationChanged(newConfig)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        screen?.onNewIntent(intent)
    }

    override fun dispatchKeyEvent(event: KeyEvent): Boolean =
        screen?.dispatchKeyEvent(event) == true || super.dispatchKeyEvent(event)

    @Deprecated("Deprecated in Java")
    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        @Suppress("DEPRECATION")
        super.onActivityResult(requestCode, resultCode, data)
        screen?.onActivityResult(requestCode, resultCode, data)
    }
}

class MainActivity : ShellActivity("main")

class SessionActivity : ShellActivity("session")

/** The "share" target: what another app shares goes to the PC. */
class ShareActivity : ShellActivity("share")
