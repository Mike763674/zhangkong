package com.palmdesk.core

import android.app.Activity
import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.content.pm.ApplicationInfo
import android.content.pm.PackageInstaller
import android.content.pm.PackageManager
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.util.Log
import com.palmdesk.api.Shell
import okhttp3.Request
import okhttp3.ResponseBody
import org.json.JSONObject
import java.io.ByteArrayOutputStream
import java.io.File
import java.io.InputStream
import java.io.OutputStream
import java.security.MessageDigest
import java.security.SecureRandom

/**
 * Online updates. The server holds a manifest signed by the release key
 * (checked here, and again by the shell before it runs anything). A newer
 * core is our code only, a few hundred KB: it is downloaded and installed
 * silently and runs after a restart. A newer APK (needed only when the shell
 * itself changes) is offered as an "update" button.
 */
object Updater {
    private const val TAG = "palmdesk-update"
    /** The most the server's manifest is taken at (signed envelope and all;
     *  one is about a kilobyte, and the server takes none over 64 KB). */
    private const val MAX_ENVELOPE = 1 shl 20
    /** The most a core is taken at when the manifest gives no size (each one
     *  it names does): far more than any core is, some 400 KB. */
    private const val MAX_CORE = 32 shl 20
    /** The same for an APK: far more than any is, some 20 MB. */
    private const val MAX_APK = 256L shl 20
    /** What the user is told when the server sends more than the APK is. */
    private const val APK_TOO_LONG = "下载失败：文件比应有的大"
    private val main = Handler(Looper.getMainLooper())

    class Release(val manifest: String, val sig: String, val m: JSONObject)

    var latest: Release? = null
        private set

    /** A newer core installed during this run (it runs after a restart). */
    var coreReady = 0
        private set

    private var checking = false
    private var checkedAt = 0L

    /** Checks the server (at most every few minutes) and installs a newer core. */
    fun check(ctx: Context, shell: Shell, force: Boolean = false, done: () -> Unit) {
        if (checking || (!force && SystemClock.elapsedRealtime() - checkedAt < 5 * 60_000 && checkedAt != 0L)) {
            main.post(done)
            return
        }
        checking = true
        val app = ctx.applicationContext
        Thread {
            try {
                val rel = fetch(shell)
                if (rel != null) {
                    latest = rel
                    val core = rel.m.optJSONObject("core")
                    if (core != null) {
                        val v = core.optInt("ver")
                        val runnable = core.optInt("minShell", Int.MAX_VALUE) <= shell.shellApi()
                        if (runnable && v > shell.coreVersion() && v > coreReady) {
                            val sha = core.getString("sha256")
                            if (putAside(shellBad(app), v, sha)) {
                                Log.w(TAG, "core $v failed on this phone before: not installed again")
                            } else {
                                val dex = download(sha, core.optLong("size"))
                                if (dex != null) {
                                    val err = shell.installCore(rel.manifest, rel.sig, dex)
                                    if (err == null) coreReady = v else Log.w(TAG, "core $v: $err")
                                }
                            }
                        }
                    }
                }
                checkedAt = SystemClock.elapsedRealtime()
            } catch (e: Throwable) {
                // Whatever the server sent, it must not end the app (on this
                // thread nothing else would catch it): an app that ended while
                // its new core was on trial would even have the core put aside.
                Log.w(TAG, "check: $e")
            }
            main.post {
                checking = false
                done()
            }
        }.start()
    }

    /**
     * The cores the shell put aside on this phone: one that crashed on trial
     * runs no more, and the one before it runs instead. Older shells do not
     * refuse to install one of these again (they even take it off the
     * list), and installing it would restart the app into the same crash,
     * at every start. Older shells write the version, newer ones
     * "version:sha256" (so that a fixed build under the same number may
     * still be tried).
     */
    private fun shellBad(ctx: Context): Set<String> =
        ctx.getSharedPreferences("shell", Context.MODE_PRIVATE).getStringSet("bad", null) ?: emptySet()

    private fun putAside(bad: Set<String>, v: Int, sha: String) = v.toString() in bad || "$v:$sha" in bad

    /** The newer APK on offer, if any. */
    fun apk(shell: Shell): JSONObject? {
        val a = latest?.m?.optJSONObject("apk") ?: return null
        return if (a.optInt("code") > shell.versionCode()) a else null
    }

    /** The newest core needs a newer APK than this one. */
    fun needsApk(shell: Shell): Boolean {
        val c = latest?.m?.optJSONObject("core") ?: return false
        return c.optInt("ver") > shell.coreVersion() && c.optInt("minShell", 0) > shell.shellApi()
    }

    fun notes(): String = latest?.m?.optString("notes") ?: ""

    private fun fetch(shell: Shell): Release? {
        val req = Request.Builder().url(Config.BASE + "/update/manifest").build()
        Net.download.newCall(req).execute().use { r ->
            if (!r.isSuccessful) return null
            // Nothing vouches for this yet: it is taken only as long as a
            // manifest could ever be, and JSON nested deep enough to run the
            // parser out of stack (an Error, no Exception) is a bad answer
            // like any other (jsonOf).
            val bytes = bytesOf(r.body ?: return null, MAX_ENVELOPE)
            if (bytes == null) {
                Log.w(TAG, "the server's manifest is longer than any manifest is")
                return null
            }
            val env = jsonOf(String(bytes, Charsets.UTF_8))
            if (env == null) {
                Log.w(TAG, "the server's manifest is no JSON object")
                return null
            }
            val manifest = env.getString("manifest")
            val sig = env.getString("sig")
            if (shell.releaseKey().isEmpty() || !verifySig(shell.releaseKey(), manifest, sig)) {
                Log.w(TAG, "manifest is not signed by the release key")
                return null
            }
            return Release(manifest, sig, jsonOf(manifest) ?: return null)
        }
    }

    /** A body's bytes, or null when there are more than max. */
    private fun bytesOf(body: ResponseBody, max: Int): ByteArray? {
        val out = ByteArrayOutputStream()
        return body.byteStream().use { if (copyAtMost(it, out, max.toLong())) out.toByteArray() else null }
    }

    /** The core the signed manifest names: taken only as long as the manifest
     *  says it is (the server could send without end), and only when it
     *  hashes to what the manifest says. */
    private fun download(sha: String, size: Long): ByteArray? {
        val req = Request.Builder().url(Config.BASE + "/update/file/" + sha).build()
        Net.download.newCall(req).execute().use { r ->
            if (!r.isSuccessful) return null
            val b = bytesOf(r.body ?: return null, if (size in 1 until Int.MAX_VALUE) size.toInt() else MAX_CORE)
            if (b == null) {
                Log.w(TAG, "the server's core is longer than the manifest says")
                return null
            }
            return if (sha256hex(b) == sha) b else null
        }
    }

    /**
     * Downloads the offered APK (checking its hash from the signed manifest)
     * and hands it to Android's installer, which asks the user to confirm.
     * progress gets 0..100; done gets null when the installer took over.
     * Taken only as long as the manifest says it is, or MAX_APK when it does
     * not say: the server could send without end, into the phone's storage.
     * What came of a download that failed is not kept. Each download has a
     * file of its own (a main screen made anew meanwhile may start another).
     */
    fun installApk(act: Activity, apk: JSONObject, progress: (Int) -> Unit, done: (String?) -> Unit) {
        val sha = apk.optString("sha256")
        val size = apk.optLong("size")
        val max = if (size > 0) size else MAX_APK
        Thread {
            dropOldApks(act.cacheDir)
            var file: File? = null
            val err = try {
                val f = File.createTempFile("update", ".apk", act.cacheDir)
                file = f
                val req = Request.Builder().url(Config.BASE + "/update/file/" + sha).build()
                Net.download.newCall(req).execute().use { r ->
                    if (!r.isSuccessful) throw Exception("下载失败 (${r.code})")
                    val md = MessageDigest.getInstance("SHA-256")
                    val body = r.body ?: throw Exception("下载失败")
                    if (body.contentLength() > max) throw Exception(APK_TOO_LONG) // (-1: not said)
                    val total = if (size > 0) size else body.contentLength()
                    var last = -1
                    val whole = f.outputStream().use { out ->
                        body.byteStream().use { inp ->
                            copyAtMost(inp, out, max) { buf, n, got ->
                                md.update(buf, 0, n)
                                if (total > 0) {
                                    val pct = (got * 100 / total).toInt()
                                    if (pct != last) {
                                        last = pct
                                        main.post { progress(pct) }
                                    }
                                }
                            }
                        }
                    }
                    if (!whole) throw Exception(APK_TOO_LONG)
                    if (md.digest().joinToString("") { "%02x".format(it) } != sha) throw Exception("文件校验失败")
                }
                main.post { commit(act, f, done) }
                null
            } catch (e: Exception) {
                e.message ?: "更新失败"
            } catch (e: Throwable) {
                // (Nothing else on this thread would catch it, and the app would end.)
                Log.w(TAG, "apk: $e")
                "更新失败"
            }
            if (err != null) {
                file?.delete() // (no use, and maybe big)
                main.post { done(err) }
            }
        }.start()
    }

    /** Deletes what downloads before left in dir: the file cores before this
     *  one kept, and any of a download the app's end cut short (untouched for
     *  an hour: none under way, as one writes to its file all along and hands
     *  it to the installer the moment it is whole). */
    private fun dropOldApks(dir: File) {
        val old = System.currentTimeMillis() - 3_600_000L
        dir.listFiles()?.forEach {
            val n = it.name
            if (n == "update.apk" || (n.startsWith("update") && n.endsWith(".apk") && it.lastModified() < old)) it.delete()
        }
    }

    private fun commit(act: Activity, file: File, done: (String?) -> Unit) {
        try {
            val installer = act.packageManager.packageInstaller
            val params = PackageInstaller.SessionParams(PackageInstaller.SessionParams.MODE_FULL_INSTALL)
            params.setAppPackageName(act.packageName)
            val id = installer.createSession(params)
            // Before Android 13 a receiver registered here takes broadcasts
            // from any app (there is no RECEIVER_NOT_EXPORTED), and the status
            // has this app open the intent in it, as this app: one of its own
            // screens, for instance, which no other app may open. So the
            // action ends in a secret that only the PendingIntent below holds,
            // only this session's status counts, and what it opens has to be
            // another app's screen, with no access to this app's files.
            val action = act.packageName + ".INSTALL_STATUS." + secret()
            val receiver = object : BroadcastReceiver() {
                private fun drop() {
                    try {
                        act.unregisterReceiver(this)
                    } catch (_: Exception) {
                    }
                }

                override fun onReceive(ctx: Context, intent: Intent) {
                    if (intent.getIntExtra(PackageInstaller.EXTRA_SESSION_ID, -1) != id) return
                    when (intent.getIntExtra(PackageInstaller.EXTRA_STATUS, PackageInstaller.STATUS_FAILURE)) {
                        PackageInstaller.STATUS_PENDING_USER_ACTION -> {
                            // (Still listening: a "cancel" there comes back as a failure.)
                            val confirm = if (Build.VERSION.SDK_INT >= 33) {
                                intent.getParcelableExtra(Intent.EXTRA_INTENT, Intent::class.java)
                            } else {
                                @Suppress("DEPRECATION")
                                intent.getParcelableExtra(Intent.EXTRA_INTENT)
                            }
                            when {
                                confirm == null -> done(null)
                                !installerScreen(act, confirm) -> {
                                    Log.w(TAG, "install: the confirmation would open $confirm; not opened")
                                    done("安装确认界面不对，没有打开")
                                }
                                else -> try {
                                    act.startActivity(confirm.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK))
                                    done(null)
                                } catch (e: Exception) {
                                    done(e.message ?: "打不开安装确认")
                                }
                            }
                        }
                        PackageInstaller.STATUS_SUCCESS -> {
                            drop()
                            done(null)
                        }
                        else -> {
                            drop()
                            done(intent.getStringExtra(PackageInstaller.EXTRA_STATUS_MESSAGE) ?: "安装失败")
                        }
                    }
                }
            }
            if (Build.VERSION.SDK_INT >= 33) {
                act.registerReceiver(receiver, IntentFilter(action), Context.RECEIVER_NOT_EXPORTED)
            } else {
                act.registerReceiver(receiver, IntentFilter(action))
            }
            installer.openSession(id).use { s ->
                s.openWrite("palmdesk.apk", 0, file.length()).use { out ->
                    file.inputStream().use { it.copyTo(out) }
                    s.fsync(out)
                }
                val flags = PendingIntent.FLAG_UPDATE_CURRENT or (if (Build.VERSION.SDK_INT >= 31) PendingIntent.FLAG_MUTABLE else 0)
                val pending = PendingIntent.getBroadcast(act, id, Intent(action).setPackage(act.packageName), flags)
                s.commit(pending.intentSender)
            }
        } catch (e: Exception) {
            done(e.message ?: "安装失败")
        } finally {
            file.delete() // (the installer has a copy of its own; trying again downloads it again)
        }
    }

    private fun secret(): String = ByteArray(16).also { SecureRandom().nextBytes(it) }.joinToString("") { "%02x".format(it) }

    /**
     * Whether the intent of an install status may be opened: never a screen
     * of this app, never with access to this app's files, and when this app
     * can see which app it is (Android 11 and later hide most apps, the
     * installer maybe too) an app that is part of the system.
     */
    @Suppress("DEPRECATION")
    private fun installerScreen(ctx: Context, i: Intent): Boolean {
        if (i.selector != null) return false
        i.removeFlags(
            Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_GRANT_WRITE_URI_PERMISSION or
                Intent.FLAG_GRANT_PERSISTABLE_URI_PERMISSION or Intent.FLAG_GRANT_PREFIX_URI_PERMISSION,
        )
        val pm = ctx.packageManager
        val pkg = i.component?.packageName ?: i.`package` ?: pm.resolveActivity(i, 0)?.activityInfo?.packageName
            ?: return true // (none this app can see; its own screens it always can)
        if (pkg == ctx.packageName) return false
        return try {
            pm.getApplicationInfo(pkg, 0).flags and ApplicationInfo.FLAG_SYSTEM != 0
        } catch (_: PackageManager.NameNotFoundException) {
            true
        }
    }
}

/**
 * Copies what inp gives to out, max bytes at most: false once there is more,
 * with nothing past max written and nothing more read (a server can send
 * without end). each: what came, after every read (the bytes, how many of
 * them, and how many in all so far).
 */
internal fun copyAtMost(inp: InputStream, out: OutputStream, max: Long, each: (ByteArray, Int, Long) -> Unit = { _, _, _ -> }): Boolean {
    val buf = ByteArray(64 * 1024)
    var got = 0L
    while (true) {
        val n = inp.read(buf)
        if (n < 0) return true
        got += n
        if (got > max) return false
        out.write(buf, 0, n)
        each(buf, n, got)
    }
}
