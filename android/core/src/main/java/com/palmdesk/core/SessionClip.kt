package com.palmdesk.core

import android.app.AlertDialog
import android.content.ClipData
import android.content.ClipDescription
import android.content.ContentResolver
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.os.SystemClock
import android.util.Log
import android.widget.Toast
import com.palmdesk.core.SessionScreen.Companion.REQ_PICK
import com.palmdesk.core.SessionScreen.Companion.TAG
import kotlin.math.max
import org.json.JSONObject

/*
 * The clipboard shared with the PC, and files and text sent to it.
 * These are SessionScreen's own functions, kept in a file of their own; what
 * they remember lives in SessionScreen.
 */

internal fun SessionScreen.fileSend() = fileSender ?: FileSend(act) { s -> main.post { if (!destroyed) statusPill.text = s } }.also { fileSender = it }

/** What the clipboard says of a copy that an app marked private (password
 *  managers do; ClipDescription.EXTRA_IS_SENSITIVE from Android 13, the
 *  same key before). */
private const val IS_SENSITIVE = "android.content.extra.IS_SENSITIVE"

internal const val TOO_BIG = "文字太大，请用「发送 → 文件」"

/** How long after this app's window took the focus it reads the clipboard
 *  (see SessionScreen.onWindowFocusChanged). From Android 10 on an app may
 *  read it only while it has the focus, and the system may not let it yet
 *  the moment the window hears that it has: what it could not read would
 *  look like nothing copied. */
internal const val CLIP_FOCUS_MS = 300L

/** Text copied on the PC at `at` (by this phone's clock, ms), waiting to be
 *  weighed against the phone's own copy (see onPcClip). */
internal class PcCopy(val text: String, val at: Long)

/** When the PC's clipboard took what it tells of, by this phone's clock:
 *  ageMs before now, as the PC says ("age"; a PC from before says none, 0:
 *  then it is when its word arrived). Late by the time the word took on its
 *  way, which only ever makes the PC's copy look newer. */
internal fun pcCopiedAt(now: Long, ageMs: Long) = now - ageMs.coerceAtLeast(0L)

/** Whether the phone's own copy, made at phoneAt (its clipboard's time; 0
 *  for none, or not known), is newer than text copied on the PC at pcAt,
 *  and than all else the PC's clipboard took before (pcClipAt): then that
 *  text is not to go over it on the phone, and it goes to the PC instead.
 *  What the phone's clipboard took from the PC never is (see putPcClip). */
internal fun phoneCopyNewer(phoneAt: Long, pcAt: Long, pcClipAt: Long) = phoneAt > 0L && phoneAt > max(pcAt, pcClipAt)

/** Whether this app may read the clipboard just now: before Android 10
 *  always; from then on only while it has the focus, and a moment after it
 *  took it (CLIP_FOCUS_MS). */
internal fun SessionScreen.mayReadClip() =
    Build.VERSION.SDK_INT < 29 || (act.hasWindowFocus() && SystemClock.uptimeMillis() - focusAt >= CLIP_FOCUS_MS)

/** The text of a copy. Never what a URI points to (coerceToText reads a
 *  text file whole, on this thread), so a copied document gives none; a
 *  URI that names no file or provider (a web address) is its own text, as
 *  coerceToText has it. */
internal fun clipText(clip: ClipData?): String? {
    if (clip == null || clip.itemCount == 0) return null
    val item = clip.getItemAt(0)
    item.text?.let { return it.toString() }
    val uri = item.uri ?: return null
    return if (uri.scheme in listOf(ContentResolver.SCHEME_CONTENT, ContentResolver.SCHEME_FILE, ContentResolver.SCHEME_ANDROID_RESOURCE)) null else uri.toString()
}

/** A message of type t ("clip", "text") that hands the PC text, or null
 *  when it would be too big for the control channel (CTRL_MAX_BYTES).
 *  sensitive: an app marked it private ("private", which older PCs pass
 *  over). ageMs: how long ago the phone copied it ("age", which older PCs
 *  pass over too; see pushPhoneClip); null where that is not known, and
 *  for text shared to this app, which goes on the PC's clipboard as it
 *  comes. */
internal fun textMessage(t: String, text: String, sensitive: Boolean = false, ageMs: Long? = null): String? {
    if (text.length > CTRL_MAX_BYTES) return null // a char takes a byte at least
    val o = JSONObject().put("t", t).put("s", text)
    if (sensitive) o.put("private", true)
    if (ageMs != null) o.put("age", ageMs)
    return o.toString().takeIf { it.toByteArray(Charsets.UTF_8).size <= CTRL_MAX_BYTES }
}

/** Copied on the phone: onto the PC's clipboard as well, unless the PC
 *  has that text already. By itself (a copy here, or in another app
 *  before coming back) only when newer than the first connection and the
 *  PC's last copy; when pasting (auto false), when newer than the PC's
 *  last copy. What an app marked private goes only when pasting, and the
 *  PC is told it is private. Returns false when pasting is not to go on:
 *  the newer copy could not go (the channel is closing, or the text is
 *  too big, which pasting says once: the PC would paste something older;
 *  pasted again, what the PC has goes). A copy made on the PC that waits
 *  to be weighed against the phone's is weighed first (settlePcClip).
 *  The copy says how long ago it was made ("age"): a PC from protocol 9 on
 *  keeps a copy the user made there after it, which this phone had not
 *  heard of yet when it went (the two crossed on the way), and tells of
 *  that one (onPcClip), so that both end up with the newer copy. */
internal fun SessionScreen.pushPhoneClip(auto: Boolean): Boolean {
    settlePcClip()
    if (!prefs.clipSync || hostV < 5 || !connected || !ctrlOpened) return true
    // Whether a copy is to go is told by its description: reading the copy
    // itself makes Android 12 and later tell the user that this app pasted
    // it, and most copies do not go (older ones, private ones).
    fun goes(d: ClipDescription?): Boolean {
        val at = d?.timestamp ?: 0L
        if (auto && (at == 0L || at == clipTooBigAt)) return false
        if (at in 1..(if (auto) max(clipBase, pcClipAt) else pcClipAt)) return false
        return !auto || d?.extras?.getBoolean(IS_SENSITIVE) != true
    }
    val desc = try {
        clipboard.primaryClipDescription
    } catch (_: Exception) {
        null
    } ?: return true
    if (!goes(desc)) return true
    val clip = try {
        clipboard.primaryClip
    } catch (_: Exception) {
        null
    } ?: return true
    val d = clip.description
    if (!goes(d)) return true // copied over in between
    val text = clipText(clip)
    if (text.isNullOrEmpty() || text == pcHas) return true
    val at = d?.timestamp ?: 0L
    val sensitive = d?.extras?.getBoolean(IS_SENSITIVE) == true
    val msg = textMessage("clip", text, sensitive, ageMs = if (at > 0L) max(0L, System.currentTimeMillis() - at) else null)
    if (msg == null) {
        if (auto) {
            clipTooBigAt = at // said once: this copy is not read again by itself
            Toast.makeText(act, TOO_BIG, Toast.LENGTH_LONG).show()
            return false
        }
        if (at == pasteTooBigAt) return true
        pasteTooBigAt = at
        // A toast shows two lines at most from Android 12 and cuts the rest:
        // short, and what pasting again does first.
        Toast.makeText(act, "再点「粘贴」贴电脑原有的；手机上的$TOO_BIG", Toast.LENGTH_LONG).show()
        return false
    }
    if (!sendRaw(msg)) return false
    pcHas = text
    pcHasAt = SystemClock.elapsedRealtimeNanos()
    Log.i(TAG, "clipboard: ${text.length} chars to the PC (${if (auto) "copied" else "pasting"}${if (sensitive) ", private" else ""})")
    return true
}

/** The PC answered a ping sent at ts (elapsedRealtimeNanos). The control
 *  channel keeps the order, so what went on it before that ping is there.
 *  Until then, text handed to the channel may have gone into a connection
 *  that was dead without the phone knowing yet (it learns when a probe
 *  goes unanswered): see clipNewChannel. */
internal fun SessionScreen.clipArrived(ts: Long) {
    if (pcHasAt != 0L && ts >= pcHasAt) pcHasAt = 0L
    if (pendingTextAt != 0L && ts >= pendingTextAt) {
        pendingText = null
        pendingTextAt = 0L
        // Arrived, not yet on the clipboard: the PC answers a ping as it
        // reads it, and puts the text on its clipboard after the input that
        // went before it. When it cannot (the clipboard is busy), a PC from
        // protocol 9 on says so ("noclip", see clipNotTaken), now and then
        // in a toast.
        Toast.makeText(act, "已发到电脑，点「粘贴」即可", Toast.LENGTH_SHORT).show()
    }
}

/** A new connection's control channel, before anything goes on it. Text
 *  that went on an earlier one and was never answered for may not have
 *  arrived: the PC is not taken to have it, so the copy goes again (at
 *  "hello" when the app is in front, on coming back, or when pasting), and
 *  shared text goes again (flushPending). */
internal fun SessionScreen.clipNewChannel() {
    if (pcHasAt != 0L) {
        pcHas = null
        pcHasAt = 0L
    }
    pendingTextAt = 0L
}

/** Text this phone sent could not go on the PC's clipboard (it was busy):
 *  a PC from protocol 9 on says so each time ("noclip"; now and then in a
 *  toast as well). The PC is not taken to have the phone's copy, which
 *  goes again when pasting, or on coming back. (The PC itself tries the
 *  text again when the phone pastes, for a minute after it last failed to;
 *  text shared to this app is not on the phone's clipboard, and goes only
 *  so.) */
internal fun SessionScreen.clipNotTaken() {
    pcHas = null
    pcHasAt = 0L
}

/**
 * Copied on the PC ageMs ago ("clip", with its text; a PC from before says
 * no age, 0): onto the phone's clipboard, when this phone shares its
 * clipboard just now, unless the phone's own copy is newer. That one then
 * stays, and goes to the PC instead (pushPhoneClip), as it would have, had
 * it come first. It happens when the PC tells only now of a copy made while
 * this app was away (it reads its clipboard only while the app is in front,
 * see "vis"), and the user copied something in another app after that. The
 * other way round, a copy of the phone's that went before this word came,
 * older than this one (the two crossed on the way), a PC from protocol 9 on
 * keeps off its clipboard (see pushPhoneClip): both end up with this one.
 *
 * The phone's copy's time can be read only while this app has the focus
 * (from Android 10 on), which comes a moment after the app is back: a copy
 * made on the PC while the app was away waits for it (pcClipWaits, see
 * settlePcClip), whatever becomes of the connection meanwhile. One made
 * while the app is in front goes on at once, focus or not (this app may
 * share the screen with another one): a copy on the phone newer than it
 * would have been made in the moment it took to come.
 */
internal fun SessionScreen.onPcClip(text: String, ageMs: Long) {
    if (text.isEmpty()) return
    val at = pcCopiedAt(System.currentTimeMillis(), ageMs)
    // The PC has it now, and it is newer than the phone's copies from before
    // it, whether or not the phone's clipboard takes it, and whether or not
    // this phone shares its clipboard just now: so that it knows when it does
    // again (as onPcClipOther).
    pcHas = text
    pcHasAt = 0L
    pcClipAt = max(pcClipAt, at)
    pcClipWaits = null // (this one is newer)
    when {
        !prefs.clipSync -> Log.i(TAG, "clipboard: ${text.length} chars copied on the PC, not shared just now")
        !mayReadClip() && at < frontClock -> {
            pcClipWaits = PcCopy(text, at)
            Log.i(TAG, "clipboard: ${text.length} chars copied on the PC while this app was away: they wait until it may read the phone's clipboard")
        }
        !putPcClip(text, at) -> pushPhoneClip(auto = true)
    }
}

/** Puts text copied on the PC at `at` on the phone's clipboard, unless the
 *  phone's own copy is newer (phoneCopyNewer): false then, and that copy
 *  stays. (Where this app may not read the clipboard, it finds no copy
 *  there, and the PC's goes on.) */
private fun SessionScreen.putPcClip(text: String, at: Long): Boolean {
    val phoneAt = try {
        clipboard.primaryClipDescription?.timestamp ?: 0L
    } catch (_: Exception) {
        0L
    }
    if (phoneCopyNewer(phoneAt, at, pcClipAt)) {
        Log.i(TAG, "clipboard: ${text.length} chars from the PC, copied there before the phone's copy: that one stays, to go to the PC")
        return false
    }
    val took = try {
        clipboard.setPrimaryClip(ClipData.newPlainText("电脑", text))
        true
    } catch (_: Exception) {
        false
    }
    // Only after the copy here, never by when the PC made it: that copy is
    // then no newer than the PC's, so it never goes back to the PC (by itself
    // or when pasting), not even once the PC's clipboard was emptied and
    // pcHas forgotten (onPcClipOther), nor is it ever newer than a copy the
    // PC tells of later (phoneCopyNewer).
    pcClipAt = System.currentTimeMillis()
    if (!took) return true
    Log.i(TAG, "clipboard: ${text.length} chars from the PC")
    // Android 13 and later show their own note.
    if (Build.VERSION.SDK_INT < 33) Toast.makeText(act, "已复制电脑上的文字，手机上也能粘贴", Toast.LENGTH_SHORT).show()
    return true
}

/** Weighs the copy made on the PC that waits (pcClipWaits) against the
 *  phone's own, once this app may read the clipboard: first thing when it
 *  pushes (pushPhoneClip), as it does a moment after taking the focus. It
 *  goes on the phone's clipboard only while it is still what the PC has,
 *  and this phone still shares its clipboard: since it came the PC's
 *  clipboard may have taken something newer (another copy there, which
 *  waits in its place; a picture, files, text from here), and that wins. */
private fun SessionScreen.settlePcClip() {
    val w = pcClipWaits ?: return
    if (!mayReadClip()) return
    pcClipWaits = null
    if (prefs.clipSync && pcHas == w.text) putPcClip(w.text, w.at)
}

/** Copied on the PC ageMs ago, and not sent here ("pcclip", no content): a
 *  picture, files, a copy marked private there, or text too big for the
 *  channel (the PC says so itself). The PC no longer has the text the
 *  phone knew of, and has something newer than the phone's copies from
 *  before then: they do not go over it, by themselves or when pasting, but
 *  a copy made after it does, also of the same text. (The PC tells of a
 *  copy made while this app was away once it is back: a copy made in
 *  another app in between is newer.) emptied: the PC's clipboard was only
 *  cleared (password managers do so a few seconds after a copy), nothing
 *  newer came. Whether or not this phone shares its clipboard just now: so
 *  that it knows when it does again. A copy of text made there before,
 *  that waits to be weighed against the phone's (see onPcClip), no longer
 *  goes on the phone's clipboard: what the PC has now is newer (or, emptied,
 *  nothing). */
internal fun SessionScreen.onPcClipOther(emptied: Boolean, ageMs: Long) {
    pcHas = null
    pcHasAt = 0L
    pcClipWaits = null
    if (!emptied) pcClipAt = max(pcClipAt, pcCopiedAt(System.currentTimeMillis(), ageMs))
    Log.i(TAG, "clipboard: the PC ${if (emptied) "emptied its clipboard" else "copied something it does not send, $ageMs ms ago"}")
}

/** Pastes on the PC: the phone's newer copy first, then the key that
 *  suits the window there (a picture into a terminal: Alt+V). Not when
 *  the newer copy could not go (see pushPhoneClip): the PC would paste
 *  an older one. Nor does a PC from protocol 9 on paste when text from
 *  the phone could still not go on its clipboard (busy): it says so
 *  ("noclip", see clipNotTaken). */
internal fun SessionScreen.pastePc() {
    if (hostV >= 5) {
        if (pushPhoneClip(auto = false)) sendCtrl(JSONObject().put("t", "paste"))
    } else {
        sendKey("v", listOf("ctrl"))
    }
}

/** The keyboard's own Paste: what is copied on the phone, typed on the PC
 *  (sendText says when it is too big). */
internal fun SessionScreen.typePhoneClip() {
    val clip = try {
        clipboard.primaryClip
    } catch (_: Exception) {
        null
    }
    val text = clipText(clip)
    if (!text.isNullOrEmpty()) sendText(text)
}

internal fun SessionScreen.chooseToSend() {
    if (hostV in 1..4) {
        Toast.makeText(act, "电脑端版本较旧，更新后才能发送文件", Toast.LENGTH_LONG).show()
        return
    }
    AlertDialog.Builder(act).setTitle("发到电脑")
        .setItems(arrayOf("照片", "文件")) { _, which ->
            val i = if (which == 0) Intent(Intent.ACTION_GET_CONTENT).setType("image/*") else Intent(Intent.ACTION_OPEN_DOCUMENT).setType("*/*")
            i.addCategory(Intent.CATEGORY_OPENABLE).putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true)
            try {
                @Suppress("DEPRECATION")
                act.startActivityForResult(i, REQ_PICK)
            } catch (_: Exception) {
                Toast.makeText(act, "手机上没有能选文件的应用", Toast.LENGTH_SHORT).show()
            }
        }.show()
}

/** Files (copied into the cache) or text shared from another app (see
 *  ShareScreen). */
internal fun SessionScreen.takeShared(i: Intent?) {
    try {
        if (i == null || !i.getBooleanExtra(ShareScreen.EXTRA_SEND, false)) return
        i.getStringArrayListExtra(ShareScreen.EXTRA_PATHS)?.let { paths ->
            // Only the copies ShareScreen made in the cache: any other path
            // named here would be refused when sending anyway (FileSend).
            val root = java.io.File(act.cacheDir, "share").canonicalPath + java.io.File.separator
            pendingUris = pendingUris + paths.mapNotNull { p ->
                runCatching { java.io.File(p).canonicalFile }.getOrNull()
                    ?.takeIf { it.path.startsWith(root) }?.let { Uri.fromFile(it) }
            }
        }
        i.getStringExtra(ShareScreen.EXTRA_TEXT)?.let {
            pendingText = it
            pendingTextAt = 0L
            // Newer than what was copied on the phone before, also when it
            // goes only on a later connection: that does not go over it, by
            // itself or when pasting.
            pcClipAt = System.currentTimeMillis()
        }
        i.removeExtra(ShareScreen.EXTRA_SEND)
    } catch (e: Exception) {
        Log.w(TAG, "shared items not readable", e)
    }
}

/** Sends what waits, once the PC can take it. */
internal fun SessionScreen.flushPending() {
    if (!connected || !ctrlOpened || hostV == 0 || destroyed) return
    if (hostV < 5) {
        if (pendingUris.isNotEmpty() || pendingText != null) Toast.makeText(act, "电脑端版本较旧，更新后才能发送", Toast.LENGTH_LONG).show()
        pendingUris = emptyList()
        pendingText = null
        return
    }
    val text = pendingText
    if (text != null && pendingTextAt == 0L) {
        val msg = textMessage("clip", text)
        if (msg == null) {
            pendingText = null
            Toast.makeText(act, TOO_BIG, Toast.LENGTH_LONG).show()
        } else if (sendRaw(msg)) {
            // It waits until the PC answers a ping sent after it, asked at
            // once (clipArrived says so then): a connection found dead
            // later took it nowhere, and the next one sends it again.
            pcHas = text
            pcHasAt = SystemClock.elapsedRealtimeNanos()
            pendingTextAt = pcHasAt
            sendCtrl(JSONObject().put("t", "ping").put("ts", SystemClock.elapsedRealtimeNanos()))
        } // not sent (the channel is closing): it waits for the next connection
    }
    val peer = pc ?: return
    if (pendingUris.isEmpty() || fileSend().busy) return
    val batch = pendingUris
    pendingUris = emptyList()
    fileSend().send(peer, batch) { ok, why, left ->
        main.post {
            if (destroyed) return@post
            updateStatus()
            if (!ok) Toast.makeText(act, "没发出去：$why", Toast.LENGTH_LONG).show()
            // What the connection cut off goes again: on a new connection
            // at once (or once it is up), on this one (its file channel
            // stood still, or did not open) after a pause. FileSend gives
            // up on a file cut off too often, so this does not go on for ever.
            pendingUris = left + pendingUris
            when {
                pendingUris.isEmpty() -> {}
                left.isEmpty() || pc !== peer -> flushPending()
                else -> main.postDelayed({ if (!destroyed && pc === peer) flushPending() }, 5000)
            }
        }
    }
}

/** The PC saved what was sent. */
internal fun SessionScreen.onFilesSaved(m: JSONObject) {
    val n = m.optInt("n")
    Log.i(TAG, "files: the PC saved $n (picture ${m.optBoolean("pic")}, ${m.optString("err").ifEmpty { "no errors" }})")
    if (n == 0) {
        // No reason given: every file of the batch was stopped on the phone
        // (read cut short, unknown size past the limit, send failed), and
        // "没发出去：…" already said why; a second, empty toast says nothing.
        val err = m.optString("err")
        if (err.isNotEmpty()) Toast.makeText(act, "电脑没存下：$err", Toast.LENGTH_LONG).show()
        return
    }
    if (!m.optBoolean("noclip")) {
        // The files (and a picture) are on the PC's clipboard now, no text
        // the phone knows, and newer than what was copied on the phone
        // before: that does not go over them, by itself or when pasting.
        pcHas = null
        pcHasAt = 0L
        pcClipAt = System.currentTimeMillis()
    }
    val tail = when {
        m.optBoolean("noclip") -> ""
        m.optBoolean("pic") -> "；图片已在电脑剪贴板，点「粘贴」就能放进去"
        else -> "；文件位置已在电脑剪贴板"
    }
    val err = m.optString("err").takeIf { it.isNotEmpty() }?.let { "（有的没成功：$it）" } ?: ""
    Toast.makeText(act, "已发到电脑「下载\\掌控」，$n 个$tail$err", Toast.LENGTH_LONG).show()
}
