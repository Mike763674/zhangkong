package com.palmdesk.core

import android.app.Activity
import android.content.ContentResolver
import android.content.Context
import android.content.Intent
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.graphics.ImageDecoder
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.provider.OpenableColumns
import android.system.ErrnoException
import android.system.OsConstants
import android.util.Log
import android.widget.Toast
import com.palmdesk.api.Shell
import org.json.JSONObject
import org.webrtc.DataChannel
import org.webrtc.PeerConnection
import java.io.ByteArrayInputStream
import java.io.ByteArrayOutputStream
import java.io.IOException
import java.io.InputStream
import java.io.OutputStream
import java.nio.ByteBuffer
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit

// Sending to the PC (protocol 5): photos and files the user picks in a
// session or shares from another app go over a "file" data channel; the PC
// keeps them in Downloads\掌控 and puts them on its clipboard (a picture as
// a picture, ready to paste into Claude Code). Files over 1 GB, which the
// PC does not keep, are not sent at all.

/** "Share" from another app: the shared files (or text) go to the PC
 *  through the session, which is started or brought to the front. The
 *  files are copied into the app's own cache first: only this screen was
 *  allowed to read them, and handing that on to another screen can fail.
 *  Only content:// URIs are taken, which the sending app grants: a file://
 *  one would be read with this app's own rights, its private files
 *  included. */
class ShareScreen(act: Activity, shell: Shell) : BaseScreen(act, shell) {
    override fun onCreate(state: Bundle?) {
        val i = act.intent
        if (Prefs(act).hostId == null) {
            Toast.makeText(act, "先在掌控里配对电脑", Toast.LENGTH_LONG).show()
            act.finish()
            return
        }
        val uris = try {
            sharedUris(i)
        } catch (_: Exception) {
            emptyList()
        }
        // The text may be styled (a Spanned, which getStringExtra reads as null).
        val text = if (uris.isEmpty()) {
            try {
                i.getCharSequenceExtra(Intent.EXTRA_TEXT)?.toString()
            } catch (_: Exception) {
                null
            }
        } else {
            null
        }
        if (uris.isEmpty() && text.isNullOrEmpty()) {
            Toast.makeText(act, "没有可发送的内容", Toast.LENGTH_SHORT).show()
            act.finish()
            return
        }
        if (uris.isEmpty()) {
            open(Intent().putExtra(EXTRA_TEXT, text))
            return
        }
        Toast.makeText(act, "正在准备发到电脑…", Toast.LENGTH_SHORT).show()
        Thread {
            val paths = ArrayList<String>()
            val big = ArrayList<String>() // names of files over what the PC keeps
            var full = 0 // files there was no room for here
            var failed = 0
            val dir = java.io.File(act.cacheDir, "share/${System.currentTimeMillis()}").apply { mkdirs() }
            for (u in uris) {
                var f: java.io.File? = null
                try {
                    if (u.scheme != ContentResolver.SCHEME_CONTENT) {
                        Log.w("palmdesk", "shared file refused (not content://): $u")
                        failed++
                        continue
                    }
                    val name = displayName(act, u)
                    // Too big for the PC, or for the room left here: not copied at all.
                    val size = sizeOf(act, u)
                    if (size > FileSend.MAX_FILE) {
                        big.add(name)
                        continue
                    }
                    if (size > act.cacheDir.usableSpace) {
                        full++
                        continue
                    }
                    val copy = java.io.File(dir, "${paths.size}_$name")
                    f = copy
                    val whole = act.contentResolver.openInputStream(u)!!.use { inp ->
                        copy.outputStream().use { copyAtMost(inp, it, FileSend.MAX_FILE) }
                    }
                    if (!whole) {
                        copy.delete()
                        big.add(name)
                        continue
                    }
                    paths.add(copy.path)
                } catch (e: Exception) {
                    Log.w("palmdesk", "shared file not readable: $u", e)
                    f?.delete() // no half copy left behind
                    if (noSpace(e)) full++ else failed++
                }
            }
            if (paths.isEmpty()) dir.delete()
            val notes = ArrayList<String>()
            if (big.size == 1) notes.add("「${big[0]}」太大（最多 1 GB），没法发送")
            if (big.size > 1) notes.add("有 ${big.size} 个文件太大（最多 1 GB），没法发送")
            if (full > 0) notes.add("手机存储空间不够，有 $full 个文件没法发送")
            if (failed > 0) notes.add("有 $failed 个文件读不到，没法发送")
            act.runOnUiThread {
                if (notes.isNotEmpty()) Toast.makeText(act, notes.joinToString("；"), Toast.LENGTH_LONG).show()
                if (paths.isEmpty()) act.finish() else open(Intent().putStringArrayListExtra(EXTRA_PATHS, paths))
            }
        }.start()
    }

    private fun open(extras: Intent) {
        val s = Intent(extras).setClassName(act, "com.palmdesk.app.SessionActivity")
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_REORDER_TO_FRONT)
            .putExtra(EXTRA_SEND, true)
        try {
            act.startActivity(s)
        } catch (e: Exception) {
            Log.w("palmdesk", "cannot open the session", e)
        }
        act.finish()
    }

    companion object {
        const val EXTRA_SEND = "palmdesk.send"
        const val EXTRA_PATHS = "palmdesk.paths"
        const val EXTRA_TEXT = "palmdesk.text"

        @Suppress("DEPRECATION")
        fun sharedUris(i: Intent): List<Uri> = when (i.action) {
            Intent.ACTION_SEND -> listOfNotNull(i.getParcelableExtra(Intent.EXTRA_STREAM) as? Uri)
            // Only what really is a URI: the list comes from another app.
            Intent.ACTION_SEND_MULTIPLE -> i.getParcelableArrayListExtra<Uri>(Intent.EXTRA_STREAM)?.filterIsInstance<Uri>() ?: emptyList()
            else -> emptyList()
        }

        /** The name a content URI shows (its file name), or a plain one. */
        fun displayName(ctx: Context, u: Uri): String {
            if (u.scheme == "file") return java.io.File(u.path ?: "").name.substringAfter('_').ifEmpty { "文件" }
            var name: String? = null
            try {
                ctx.contentResolver.query(u, arrayOf(OpenableColumns.DISPLAY_NAME), null, null, null)?.use { c ->
                    if (c.moveToFirst()) name = c.getString(0)?.takeIf { it.isNotBlank() }
                }
            } catch (_: Exception) {
            }
            val n = name ?: u.lastPathSegment?.substringAfterLast('/')?.takeIf { it.isNotBlank() } ?: "文件"
            // The photo picker names pictures by number ("36.png"): a date says more.
            if (Regex("^\\d+(\\.[A-Za-z0-9]+)?$").matches(n)) {
                val ext = n.substringAfter('.', "").let { if (it.isEmpty()) "" else ".$it" }
                return "手机图片-" + java.text.SimpleDateFormat("yyyyMMdd-HHmmss", java.util.Locale.ROOT).format(java.util.Date()) + ext
            }
            return n
        }

        /** A URI's size as its provider tells it (a file's own), or -1. */
        fun sizeOf(ctx: Context, u: Uri): Long {
            if (u.scheme == "file") return java.io.File(u.path ?: "").length()
            try {
                ctx.contentResolver.query(u, arrayOf(OpenableColumns.SIZE), null, null, null)?.use { c ->
                    val k = c.getColumnIndex(OpenableColumns.SIZE)
                    if (k >= 0 && c.moveToFirst() && !c.isNull(k)) return c.getLong(k)
                }
            } catch (_: Exception) {
            }
            return -1
        }

        /** Copies [inp] to [out] unless it holds more than [limit] bytes:
         *  false then, with what was copied so far left to the caller. */
        fun copyAtMost(inp: InputStream, out: OutputStream, limit: Long): Boolean {
            val buf = ByteArray(64 * 1024)
            var total = 0L
            while (true) {
                val n = inp.read(buf)
                if (n < 0) return true
                total += n
                if (total > limit) return false
                out.write(buf, 0, n)
            }
        }

        /** Whether writing failed for want of room on the phone. */
        private fun noSpace(e: Throwable): Boolean = generateSequence(e) { it.cause }.take(4).any {
            (it as? ErrnoException)?.errno == OsConstants.ENOSPC || it.message?.contains("ENOSPC") == true
        }

        /** Removes copies of shared files from earlier days. */
        fun clearOld(ctx: Context) {
            val root = java.io.File(ctx.cacheDir, "share")
            val old = System.currentTimeMillis() - 24 * 3600_000L
            root.listFiles()?.forEach { d -> if ((d.name.toLongOrNull() ?: 0L) < old) d.deleteRecursively() }
        }
    }
}

/** Sends files to the PC, one batch at a time, on a background thread.
 *  A file that fails half way gets no {"end":true} (the PC would keep the
 *  part as if whole): the PC drops the part when the next file begins or
 *  the channel closes. A batch ends with {"done":n} whenever the PC heard
 *  of a file of it, even one that failed: the PC reports a batch and
 *  forgets it only then, so one batch never runs into the next.
 *  A file counts as sent (and a shared file's copy is deleted) only once
 *  the PC must have it: when all of the batch has left the phone with the
 *  channel still open, or more than can be on the way has left after it.
 *  If the connection goes before that, the file goes again: better the PC
 *  keeps it twice (the second as "name (2)") than not at all. */
class FileSend(private val ctx: Context, private val progress: (String) -> Unit) {
    private val exec = Executors.newSingleThreadExecutor()
    private var dc: DataChannel? = null
    private var dcFor: PeerConnection? = null
    private val cuts = HashMap<Uri, Int>() // files connections going cut off, and how badly (see strike)

    // The batch going, on the sending thread only:
    private var queued = 0L // bytes handed to the channel (with what was in it before)
    private var start = 0L // where the batch began in them
    private var gone = 0L // how many of them had left the phone when last seen
    private var told = false // the PC heard of a file of it
    private val heard = ArrayList<Heard>() // those files, in order, until they count as sent

    /** A file the PC heard of, and where (in [queued]) its header and its
     *  {"end"} end (-1 while it has none). */
    private class Heard(val uri: Uri, val name: String, val head: Long) {
        var end = -1L
    }

    @Volatile var busy = false
        private set

    /** Queues a batch. [done] runs on the sending thread with whether all of
     *  it went, what to tell the user if not, and the files to go again once
     *  the connection is back: the one the connection cut off and the rest,
     *  and those before it the PC may not have got whole. */
    fun send(pc: PeerConnection, uris: List<Uri>, done: (Boolean, String, List<Uri>) -> Unit) {
        busy = true
        exec.execute {
            val skipped = ArrayList<String>() // "name：why" for each file left out
            var left: List<Uri> = emptyList()
            var finished = false
            told = false
            heard.clear()
            queued = 0L
            start = 0L
            gone = 0L
            try {
                val ch = try {
                    channel(pc)
                } catch (e: InterruptedException) {
                    throw e
                } catch (e: Exception) {
                    Log.w(TAG, "no file channel", e)
                    null
                }
                if (ch == null) {
                    left = handBack(uris, 0, skipped) // nothing went
                } else {
                    queued = try {
                        ch.bufferedAmount()
                    } catch (_: Exception) {
                        0L
                    }
                    start = queued
                    var at = -1 // the file going when the connection went, if it did
                    for ((k, u) in uris.withIndex()) {
                        progress(if (uris.size > 1) "正在发送 ${k + 1}/${uris.size}…" else "正在发送…")
                        var name = "文件"
                        val why = try {
                            name = ShareScreen.displayName(ctx, u)
                            sendOne(ch, u, name)
                        } catch (e: InterruptedException) {
                            throw e
                        } catch (e: Exception) {
                            // A file's own trouble leaves out that file; the
                            // channel going leaves it and the rest for later.
                            if (e is Cut || !isOpen(ch)) {
                                at = k
                                break
                            }
                            Log.w(TAG, "file not sent", e)
                            "发送失败"
                        }
                        if (why != null) {
                            heard.removeAll { it.end < 0 } // the PC drops the part it got
                            cuts.remove(u)
                            skipped.add("$name：$why")
                            // A shared file's copy is not needed when it never can go.
                            if (why == TOO_BIG) dropCopy(u)
                        }
                        settle(IN_FLIGHT)
                    }
                    // All of it went into the channel: the PC hears the batch
                    // is over, and its files count as sent once all of it has
                    // left the phone.
                    if (at < 0 && (!told || text(ch, JSONObject().put("done", uris.size)) && drained(ch))) {
                        settle(0)
                        finished = true
                    } else {
                        abandon(ch)
                        left = handBack(uris, at, skipped)
                    }
                }
            } catch (_: InterruptedException) {
                Thread.currentThread().interrupt() // closed: the session is going away
            } catch (e: Exception) {
                Log.w(TAG, "send failed", e)
            }
            busy = false
            done(finished && skipped.isEmpty() && left.isEmpty(), whyNot(skipped, left.size, uris.size, finished), left)
        }
    }

    /** The files of a batch to send again after the connection went (while
     *  the file at [at] was going, 0 too when no channel opened; -1: once
     *  all of it was in the channel), in order: those the PC may not have
     *  got whole, the one going then, and the rest. The others count as
     *  sent. */
    private fun handBack(uris: List<Uri>, at: Int, skipped: MutableList<String>): List<Uri> {
        settle(IN_FLIGHT)
        val back = ArrayList<Pair<Uri, Heard?>>()
        for (h in heard) if (h.end >= 0) back.add(h.uri to h)
        if (at in uris.indices) {
            back.add(uris[at] to heard.lastOrNull()?.takeIf { it.end < 0 })
            for (u in uris.subList(at + 1, uris.size)) back.add(u to null)
        }
        heard.clear()
        val moved = gone > start // some of the batch left the phone
        val left = ArrayList<Uri>()
        for ((u, h) in back) {
            val hurt = when {
                !moved -> 1 // a try that got nowhere
                h == null || h.head > gone -> 0 // the PC never had its start
                gone - h.head <= IN_FLIGHT + CHUNK -> 2 // the PC was just taking it
                else -> 1
            }
            if (strike(u, h?.name, hurt, skipped)) left.add(u)
        }
        return left
    }

    /** Counts the connection going against [u] ([hurt]: 2 when the PC was
     *  just taking it, which is how a PC failing on a file looks; 1 when it
     *  had more of it, or when nothing of the batch got anywhere): whether
     *  it goes again. At 4 it does not, so it neither brings the connection
     *  down for ever nor goes again and again on one that cannot take it
     *  (every try counts against the first file, or lets one through); its
     *  copy, if shared, goes. */
    private fun strike(u: Uri, name: String?, hurt: Int, skipped: MutableList<String>): Boolean {
        if (hurt == 0) return true
        val n = (cuts[u] ?: 0) + hurt
        if (n < GIVE_UP) {
            cuts[u] = n
            return true
        }
        cuts.remove(u)
        dropCopy(u)
        skipped.add("${name ?: ShareScreen.displayName(ctx, u)}：发送时连接屡次中断")
        return false
    }

    /** Files the PC must have by now count as sent: those that ended, and
     *  [margin] more after them, before what has left the phone. */
    private fun settle(margin: Long) {
        while (heard.isNotEmpty()) {
            val h = heard[0]
            if (h.end < 0 || h.end > gone - margin) return
            heard.removeAt(0)
            cuts.remove(h.uri)
            dropCopy(h.uri) // a shared file's copy is not needed any more
        }
    }

    /** The "file" channel on this connection, opened on first use. */
    private fun channel(pc: PeerConnection): DataChannel? {
        val have = dc
        if (have != null && dcFor === pc && have.state() == DataChannel.State.OPEN) return have
        release() // an older connection's, or one that closed
        val ch = synchronized(retired) {
            if (pc in retired) null else pc.createDataChannel("file", DataChannel.Init().apply { ordered = true })
        } ?: return null
        val open = CountDownLatch(1)
        ch.registerObserver(object : DataChannel.Observer {
            override fun onBufferedAmountChange(previous: Long) {}
            override fun onStateChange() {
                if (ch.state() == DataChannel.State.OPEN) open.countDown()
            }
            override fun onMessage(buffer: DataChannel.Buffer) {}
        })
        var opened = false
        try {
            opened = ch.state() == DataChannel.State.OPEN || open.await(8, TimeUnit.SECONDS)
        } finally {
            if (!opened) drop(ch)
        }
        if (!opened) return null
        dc = ch
        dcFor = pc
        return ch
    }

    /** Hands [b] to the channel, counting it in [queued]; false if it was
     *  not taken. send() copies the bytes before it returns. */
    private fun put(ch: DataChannel, b: ByteBuffer, binary: Boolean): Boolean {
        val n = b.remaining()
        if (!ch.send(DataChannel.Buffer(b, binary))) return false
        queued += n
        return true
    }

    private fun text(ch: DataChannel, o: JSONObject): Boolean =
        put(ch, ByteBuffer.wrap(o.toString().toByteArray(Charsets.UTF_8)), false)

    private fun isOpen(ch: DataChannel): Boolean = try {
        ch.state() == DataChannel.State.OPEN
    } catch (_: Exception) {
        false
    }

    /** What waits in [ch]'s buffer, noting in [gone] how much of the batch
     *  has left the phone; null once the channel is not open (what it says
     *  then is not to be trusted). */
    private fun buffered(ch: DataChannel): Long? {
        val b = try {
            ch.bufferedAmount()
        } catch (_: Exception) {
            return null
        }
        if (!isOpen(ch)) return null
        gone = maxOf(gone, queued - b)
        return b
    }

    /** Waits until all that was queued on [ch] has left the phone: whether
     *  it did (not when the channel went, or stood still for 30 s). */
    private fun drained(ch: DataChannel): Boolean {
        var least = Long.MAX_VALUE
        var idle = 0
        while (true) {
            val b = buffered(ch) ?: return false
            if (b == 0L) return true
            if (b < least) {
                least = b
                idle = 0
            } else if (++idle > STILL) {
                return false
            }
            Thread.sleep(5)
        }
    }

    /** Lets go of the channel a batch could not finish on. One that is still
     *  open (it stood still) is closed: the PC then drops the file it was
     *  taking. It is freed here too, as nothing frees it later (release
     *  frees only [dc]); the next batch opens a new one. */
    private fun abandon(ch: DataChannel) {
        if (dc === ch) {
            dc = null
            dcFor = null
        }
        try {
            ch.close()
        } catch (_: Exception) {
        }
        drop(ch)
    }

    /** The channel went down, or stopped moving, in the middle of a batch. */
    private class Cut : Exception()

    /** Sends one file: null once all of it is in the channel, or why it was
     *  left out. Throws Cut when the channel goes down (or stops moving) on
     *  the way. */
    private fun sendOne(ch: DataChannel, uri: Uri, shown: String): String? {
        // Only what another app let this one read (content://), and the
        // copies of shared files: any other file:// URI (from a picker, or
        // a path handed to the session) would be read with this app's own
        // rights, its private files included.
        if (uri.scheme != ContentResolver.SCHEME_CONTENT && !isShareCopy(uri)) return "读不到"
        val cr = ctx.contentResolver
        var name = shown
        var size = ShareScreen.sizeOf(ctx, uri)
        // The PC would only drop it, once all of it had come.
        if (size > MAX_FILE) return TOO_BIG
        val mime = (if (uri.scheme == "file") {
            android.webkit.MimeTypeMap.getSingleton().getMimeTypeFromExtension(name.substringAfterLast('.', "").lowercase())
        } else {
            cr.getType(uri)
        }) ?: ""
        // Pictures the PC cannot paste (HEIC, WebP…) go as JPEG when this
        // phone can read them; the others (SVG, TIFF…) as they are.
        val jpeg = if (toConvert(mime)) toJpeg(uri) else null
        val input: InputStream
        if (jpeg != null) {
            name = name.substringBeforeLast('.') + ".jpg"
            size = jpeg.size.toLong()
            input = ByteArrayInputStream(jpeg)
        } else {
            val opened = try {
                cr.openInputStream(uri)
            } catch (e: Exception) {
                Log.w(TAG, "file not readable", e)
                null
            }
            input = opened ?: return "读不到"
        }
        input.use { inp ->
            val buf = ByteArray(CHUNK)
            // The first piece is read before the PC hears of the file: one
            // that cannot be read at all is not announced.
            var n = readSome(inp, buf) ?: return "读不到"
            if (!text(ch, JSONObject().put("name", name).put("size", size))) throw Cut()
            told = true
            val h = Heard(uri, shown, queued)
            heard.add(h)
            var total = 0L
            while (n >= 0) {
                if (n > 0) {
                    // Past what the PC keeps (the size was not known): it
                    // ends here, without "end".
                    total += n
                    if (total > MAX_FILE) return TOO_BIG
                    // Don't run ahead of the network: wait while a lot is queued.
                    var idle = 0
                    while (true) {
                        val b = buffered(ch) ?: throw Cut()
                        if (b <= MAX_QUEUED) break
                        if (++idle > STILL) throw Cut()
                        Thread.sleep(5)
                    }
                    // buf can be reused: send() has copied it.
                    if (!put(ch, ByteBuffer.wrap(buf, 0, n), true)) throw Cut()
                }
                // Reading that breaks off (a cloud file's download): no "end" either.
                n = readSome(inp, buf) ?: return "读取中断"
            }
            if (!text(ch, JSONObject().put("end", true))) throw Cut()
            h.end = queued
        }
        return null
    }

    /** The next piece of a file: how much was read (-1 at its end), or null
     *  if reading failed. */
    private fun readSome(inp: InputStream, buf: ByteArray): Int? = try {
        inp.read(buf)
    } catch (e: IOException) {
        Log.w(TAG, "file read failed", e)
        null
    }

    /** Whether a picture goes as a JPEG made here: one the PC cannot paste
     *  as a picture (it takes JPEG, PNG and GIF) and this phone can read. */
    private fun toConvert(mime: String): Boolean {
        val m = mime.lowercase().let { if (it == "image/x-ms-bmp") "image/bmp" else it }
        if (!m.startsWith("image/") || m in AS_IS) return false
        if (Build.VERSION.SDK_INT >= 29) return ImageDecoder.isMimeTypeSupported(m)
        return m in OLD_READABLE || Build.VERSION.SDK_INT >= 28 && m in HEIF
    }

    /** Whether [u] is a shared file's copy in the cache (see ShareScreen). */
    private fun isShareCopy(u: Uri): Boolean {
        if (u.scheme != ContentResolver.SCHEME_FILE) return false
        return try {
            val root = java.io.File(ctx.cacheDir, "share").canonicalPath + java.io.File.separator
            java.io.File(u.path ?: return false).canonicalPath.startsWith(root)
        } catch (_: Exception) {
            false
        }
    }

    /** Deletes a shared file's copy in the cache, and never anything else. */
    private fun dropCopy(u: Uri) {
        if (!isShareCopy(u)) return
        try {
            java.io.File(u.path ?: return).canonicalFile.delete()
        } catch (_: Exception) {
        }
    }

    private fun toJpeg(uri: Uri): ByteArray? = try {
        val bmp: Bitmap? = if (Build.VERSION.SDK_INT >= 28) {
            ImageDecoder.decodeBitmap(ImageDecoder.createSource(ctx.contentResolver, uri)) { d, info, _ ->
                d.allocator = ImageDecoder.ALLOCATOR_SOFTWARE
                // A 50 or 100 megapixel photo does not fit in the app's
                // memory as pixels: it is halved until it does.
                var n = 1
                while (info.size.width.toLong() * info.size.height / (n * n) > MAX_PIXELS) n *= 2
                if (n > 1) d.setTargetSampleSize(n)
            }
        } else {
            ctx.contentResolver.openInputStream(uri)?.use { BitmapFactory.decodeStream(it) }
        }
        bmp?.let {
            val out = ByteArrayOutputStream()
            it.compress(Bitmap.CompressFormat.JPEG, 92, out)
            it.recycle()
            out.toByteArray()
        }
    } catch (e: Throwable) {
        // Running out of memory is an Error, not an Exception: caught too,
        // so one huge picture goes as it is instead of ending the app.
        Log.w(TAG, "picture not readable", e)
        null
    }

    // WebRTC frees neither a connection's data channels with it nor their
    // observers: the "file" channel is let go of here, on exec, so never
    // under a batch's feet. And a connection is freed on another thread
    // once the session let go of it (reset): no channel is made on one of
    // those (on a freed one, that would be a crash).
    private val retired = java.util.Collections.newSetFromMap(java.util.WeakHashMap<PeerConnection, Boolean>())

    /** The session let go of this connection; call on the main thread,
     *  before it is handed on to be taken apart. Its channel goes once a
     *  batch on it is over. */
    fun reset(pc: PeerConnection) {
        synchronized(retired) { retired.add(pc) }
        try {
            exec.execute { if (dcFor === pc) release() }
        } catch (_: java.util.concurrent.RejectedExecutionException) {
            // Closed: close() saw to it.
        }
    }

    private fun release() {
        dc?.let { drop(it) }
        dc = null
        dcFor = null
    }

    private fun drop(ch: DataChannel) {
        try {
            ch.unregisterObserver()
            ch.dispose()
        } catch (_: Exception) {
        }
    }

    fun close() {
        try {
            exec.execute { release() }
        } catch (_: java.util.concurrent.RejectedExecutionException) {
        }
        // A batch under way ends by itself once its connection is closed
        // (the screen does that next); then the channel is let go of.
        exec.shutdown()
    }

    companion object {
        private const val TAG = "palmdesk"
        private const val CHUNK = 16 * 1024
        private const val MAX_QUEUED = 1L shl 20
        private const val STILL = 6000 // waits of 5 ms (30 s) a channel may stand still for
        // What may still be on the way to the PC though it left the phone:
        // at most the PC's SCTP receive window (pion's default, 1 MiB, which
        // the PC does not change).
        private const val IN_FLIGHT = 1L shl 20
        private const val GIVE_UP = 4 // see strike
        private const val MAX_PIXELS = 24_000_000L // of a picture turned into JPEG here

        /** The biggest file the PC keeps (maxFileSize in internal/host/clip.go,
         *  the same on every PC that takes files). */
        const val MAX_FILE = 1L shl 30
        private const val TOO_BIG = "文件太大（最多 1 GB）" // the PC's own words

        private val AS_IS = setOf("image/jpeg", "image/png", "image/gif") // the PC pastes these
        // What the phone reads before Android 10, which cannot be asked (HEIF
        // only from Android 9, with ImageDecoder).
        private val OLD_READABLE = setOf("image/webp", "image/bmp")
        private val HEIF = setOf("image/heic", "image/heif")

        /** What the user hears about a batch that did not all go (empty when
         *  it did): the files left out and why (the first few), and what
         *  goes again once the connection is back. */
        fun whyNot(skipped: List<String>, left: Int, total: Int, finished: Boolean): String {
            val parts = ArrayList<String>()
            parts.addAll(skipped.take(3))
            if (skipped.size > 3) parts.add("还有 ${skipped.size - 3} 个")
            when {
                left in 1 until total -> parts.add("连接中断，其中 $left 个恢复后重发")
                left > 0 -> parts.add("连接中断，恢复后重发")
                !finished && parts.isEmpty() -> parts.add("发送中断")
            }
            return parts.joinToString("；")
        }
    }
}
