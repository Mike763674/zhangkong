package com.palmdesk.core

import android.app.Activity
import android.app.AlertDialog
import android.content.Context
import android.content.Intent
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.text.InputFilter
import android.text.InputType
import android.view.Gravity
import android.widget.Button
import android.widget.CheckBox
import android.widget.EditText
import android.widget.HorizontalScrollView
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast
import com.palmdesk.api.Shell
import org.json.JSONArray
import org.json.JSONObject

/** Pairing with the PC, and the PC's card (status, connect, settings, updates). */
class MainScreen(act: Activity, shell: Shell) : BaseScreen(act, shell), SigHub.Listener {
    private val prefs = Prefs(act)
    // (The current one: unpairing gives this phone a new identity.)
    private val identity get() = Identity.load(act)
    private val main = Handler(Looper.getMainLooper())
    private lateinit var content: LinearLayout
    private lateinit var banner: LinearLayout
    private var statusView: TextView? = null
    private var pairStatus: TextView? = null
    private var pairButton: Button? = null
    private var unpairButton: Button? = null
    // Pairing (see Spake2): the code typed, this phone's part of the exchange
    // for it, and the PC that proved it knows the code (id, key, name), which
    // is kept once that PC says it keeps this phone. One pairing at a time:
    // pairAttempt tells the work of an earlier one, still under way on
    // another thread, from the current one's.
    private var pendingCode: String? = null
    private var pairing: Spake2? = null
    private var pairProved: Array<String>? = null
    private var pairAttempt = 0
    // The claim went out on the server link that is up now. The PC's answer
    // comes back on that link only, so a new link needs the claim again; the
    // same link must not get it twice (every claim costs one of the code's
    // five tries, and the PC keeps only its answer to the last).
    private var claimSent = false
    private val pairLate = Runnable { if (pendingCode != null) pairFailed("电脑没有回应，请再试一次") }
    private var resumed = false
    // An unpairing (see Unpairing) that ends while this screen is in front.
    private val unpairOver: () -> Unit = { if (resumed) render() }

    private val healthy = Runnable { shell.markHealthy() }

    companion object {
        /** Reopening the app this soon after a session the user did not end
         *  goes straight back to the PC. */
        private const val RESUME_WITHIN_MS = 30 * 60_000L
    }
    private val poll = object : Runnable {
        override fun run() {
            queryStatus()
            main.postDelayed(this, 5000)
        }
    }

    override fun onCreate(state: Bundle?) {
        // Android puts a second copy of this screen on top of the open app
        // when the launcher's icon is tapped and the app was last started
        // some other way (by its own restart after an update, by an
        // installer). On top of a session that copy would open another
        // session and end the one that is still connected: it steps aside,
        // and the app comes back as it was left.
        if (!act.isTaskRoot && act.intent?.action == Intent.ACTION_MAIN &&
            act.intent?.hasCategory(Intent.CATEGORY_LAUNCHER) == true
        ) {
            act.finish()
            return
        }
        // Everything a session needs starts now, in parallel: the server
        // connection, WebRTC, and (when the app was closed in the middle of a
        // session) the direct link to the PC and the session screen itself.
        SigHub.attach(act, this)
        Rtc.warm(act)
        if (state == null && prefs.hostId != null && !prefs.sessionEnded && !Unpairing.busy &&
            System.currentTimeMillis() - prefs.sessionAt < RESUME_WITHIN_MS
        ) {
            LanLink.prepare(act, prefs)
            openSession(instant = true)
        }
        act.window.statusBarColor = Palette.BG
        act.window.navigationBarColor = Palette.BG
        Icons.init(act)
        val scroll = ScrollView(act).apply {
            setBackgroundColor(Palette.BG)
            isFillViewport = true
        }
        val column = LinearLayout(act).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(act.dp(24), act.dp(48), act.dp(24), act.dp(24))
        }
        banner = LinearLayout(act).apply {
            orientation = LinearLayout.VERTICAL
            visible(false)
        }
        content = LinearLayout(act).apply { orientation = LinearLayout.VERTICAL }
        column.addView(banner)
        column.addView(content)
        scroll.addView(column)
        act.setContentView(scroll)
    }

    private fun openSession(instant: Boolean = false) {
        val i = Intent().setClassName(act, "com.palmdesk.app.SessionActivity")
        if (instant) {
            act.startActivity(i, android.app.ActivityOptions.makeCustomAnimation(act, 0, 0).toBundle())
        } else {
            act.startActivity(i)
        }
    }

    override fun onResume() {
        resumed = true
        Unpairing.watcher = unpairOver
        render()
        SigHub.attach(act, this)
        main.postDelayed(healthy, 3000)
        Rtc.warm(act) // ready before 连接 is tapped
        Updater.check(act, shell) { if (resumed) afterCheck() }
    }

    override fun onPause() {
        resumed = false
        if (Unpairing.watcher === unpairOver) Unpairing.watcher = null
        main.removeCallbacks(healthy)
        main.removeCallbacks(poll)
        pairEnd() // (nothing reaches this screen while it is away: a pairing under way is begun again)
        SigHub.detach(this)
    }

    private fun render() {
        content.removeAllViews()
        main.removeCallbacks(poll) // (the PC's card polls its status: see renderHost)
        statusView = null
        pairStatus = null
        pairButton = null
        unpairButton = null
        content.addView(act.text("掌控", 30f, bold = true))
        content.addView(act.text("用手机操作电脑", 14f, Palette.TEXT3).apply { setPadding(0, act.dp(4), 0, act.dp(28)) })
        if (prefs.hostId == null) renderPair() else renderHost()
        content.addView(act.text("版本 ${shell.versionName()} · 内核 ${shell.coreVersion()} · 本机 ${identity.id.take(8)}", 12f, Palette.TEXT3).apply {
            setPadding(0, act.dp(32), 0, 0)
        })
    }

    // ------------------------------------------------------------ pairing

    private fun renderPair() {
        content.addView(act.text("配对电脑", 18f, bold = true))
        content.addView(act.text("在电脑上打开配对码（9 位数字），输入后点「配对」。", 14f, Palette.TEXT2).apply { setPadding(0, act.dp(8), 0, act.dp(16)) })
        Unpairing.note(act)?.let { content.addView(act.text(it, 13f, Palette.WARN).apply { setPadding(0, 0, 0, act.dp(16)) }) }
        val code = EditText(act).apply {
            hint = "配对码"
            inputType = InputType.TYPE_CLASS_NUMBER
            textSize = 24f
            letterSpacing = 0.2f
            setTextColor(Palette.TEXT)
            setHintTextColor(Palette.TEXT3)
            background = rounded(Palette.SURFACE, act.dp(12).toFloat())
            setPadding(act.dp(16), act.dp(12), act.dp(16), act.dp(12))
            filters = arrayOf(InputFilter.LengthFilter(9))
        }
        content.addView(code, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT))
        val status = act.text("", 14f, Palette.TEXT2).apply { setPadding(0, act.dp(12), 0, act.dp(12)) }
        pairStatus = status
        val button = act.pill("配对", primary = true) { pair(code.text.toString().trim()) }
        pairButton = button
        content.addView(button,
            LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, act.dp(48)).apply { topMargin = act.dp(16) })
        content.addView(status)
    }

    private fun pair(code: String) {
        val status = pairStatus ?: return
        // One at a time: a second claim would cost another of the code's
        // tries, and the PC's answer to the first could then only fail.
        if (pendingCode != null) return
        status.setTextColor(Palette.TEXT2)
        if (code.length != 9 || !code.all { it in '0'..'9' }) {
            status.text = "请输入 9 位配对码"
            return
        }
        status.text = if (SigHub.ready) "正在配对…" else "正在连接服务器…"
        pendingCode = code
        pairing = null
        pairProved = null
        claimSent = false
        val attempt = ++pairAttempt
        pairButton?.isEnabled = false
        pairButton?.alpha = 0.5f
        main.removeCallbacks(pairLate)
        main.postDelayed(pairLate, 30_000)
        // This phone's part of the exchange takes a moment to work out.
        Thread {
            val sp = try { Spake2(code) } catch (e: Exception) { null }
            main.post {
                if (attempt != pairAttempt) return@post
                if (sp == null) {
                    pairFailed("这台手机上算不出配对")
                    return@post
                }
                pairing = sp
                if (SigHub.ready) sendClaim() else SigHub.kick()
            }
        }.start()
    }

    /** The server gets the three digits that find the PC; that the other six
     *  are known is proved to the PC itself, and by the PC to this phone. */
    private fun sendClaim() {
        val code = pendingCode ?: return
        val sp = pairing ?: return
        if (pairProved != null || claimSent) return
        val d = JSONObject().put("code", code.take(3)).put("name", Config.deviceName()).put("x", b64(sp.message()))
        if (SigHub.send("pair-claim", null, d)) {
            claimSent = true
            pairStatus?.text = "等待电脑确认…"
        }
    }

    /** The PC's part of the exchange and its confirmation: checked off the
     *  main thread, then this phone confirms in turn. */
    private fun checkPc(sp: Spake2, hid: String, hpub: String, name: String, y: String, mac: String) {
        pairing = null // (a second answer is not looked at)
        val attempt = pairAttempt
        Thread {
            val keys = try {
                sp.finish(unb64(y), "${identity.id}|$hid|${identity.pubB64}|$hpub".toByteArray(Charsets.UTF_8))
            } catch (e: Exception) {
                null
            }
            val ok = keys != null && try { Spake2.check(unb64(mac), keys.pcConfirm) } catch (e: Exception) { false }
            main.post {
                if (attempt != pairAttempt) return@post
                if (keys == null || !ok) {
                    pairFailed("配对码不对，请核对后重新输入（输错 5 次要在电脑上重新开一个）")
                    return@post
                }
                pairProved = arrayOf(hid, hpub, name)
                SigHub.send("pair-confirm", null, JSONObject().put("hostId", hid).put("mac", b64(keys.phoneConfirm)))
            }
        }.start()
    }

    private fun pairEnd() {
        pendingCode = null
        pairing = null
        pairProved = null
        claimSent = false
        pairAttempt++ // (what an earlier attempt still works out is dropped)
        pairButton?.isEnabled = true
        pairButton?.alpha = 1f
        main.removeCallbacks(pairLate)
    }

    private fun pairFailed(text: String) {
        pairEnd()
        pairStatus?.setTextColor(Palette.BAD)
        pairStatus?.text = text
    }

    private fun errText(e: String) = when (e) {
        "invalid-code" -> "配对码不对或已过期"
        "too-many-attempts" -> "尝试次数太多：请在电脑上重新开一个配对码，稍后再试"
        "pair-rejected" -> "电脑拒绝了这次配对"
        // (The server could not pass the claim or the confirmation on: the
        // PC's queue there was full.)
        "host-busy" -> "电脑太忙，没收到这次配对，请稍后再试"
        else -> e
    }

    // ------------------------------------------------------------ host card

    private fun renderHost() {
        content.addView(act.text(prefs.hostName ?: "我的电脑", 22f, bold = true))
        val st = act.text(if (SigHub.ready) "正在查询电脑状态…" else "正在连接服务器…", 14f, Palette.TEXT3).apply { setPadding(0, act.dp(6), 0, act.dp(24)) }
        statusView = st
        content.addView(st)
        content.addView(act.pill("连接", primary = true) { if (!Unpairing.busy) openSession() },
            LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, act.dp(52)))

        content.addView(act.text("操作方式", 15f, Palette.TEXT2).apply { setPadding(0, act.dp(32), 0, act.dp(8)) })
        content.addView(act.text("鼠标：屏幕当触控板，手指滑一点光标走很远，轻点＝左键，双指轻点＝右键，双指滑动＝滚轮，长按后拖动＝拖拽，双指捏合＝放大画面。触屏：点哪里就是哪里。", 12f, Palette.TEXT3).apply { setPadding(0, 0, 0, act.dp(10)) })
        val modes = listOf("mouse" to "鼠标", "touch" to "触屏")
        val modeRow = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL }
        modes.forEach { (value, label) ->
            modeRow.addView(act.key(label) {
                prefs.mode = value
                act.paintChips(modeRow, modes.indexOfFirst { it.first == prefs.mode })
            })
        }
        act.paintChips(modeRow, modes.indexOfFirst { it.first == prefs.mode })
        content.addView(modeRow)

        content.addView(act.text("电脑画面缩放", 15f, Palette.TEXT2).apply { setPadding(0, act.dp(24), 0, act.dp(8)) })
        content.addView(act.text("数字越大，电脑上的字和按钮越大；「自动」按手机屏幕选。连接后也可以在「画面」里调。", 12f, Palette.TEXT3).apply { setPadding(0, 0, 0, act.dp(10)) })
        val scales = listOf(0 to "自动", 100 to "100%", 125 to "125%", 150 to "150%", 175 to "175%", 200 to "200%", 250 to "250%", 300 to "300%")
        val row = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL }
        scales.forEach { (value, label) ->
            row.addView(act.key(label) {
                prefs.scale = value
                act.paintChips(row, scales.indexOfFirst { it.first == prefs.scale })
            })
        }
        act.paintChips(row, scales.indexOfFirst { it.first == prefs.scale })
        content.addView(HorizontalScrollView(act).apply { isHorizontalScrollBarEnabled = false; addView(row) })

        content.addView(CheckBox(act).apply {
            text = "电脑上点进输入框时自动弹出手机键盘"
            setTextColor(Palette.TEXT2)
            isChecked = prefs.autoKeyboard
            setOnCheckedChangeListener { _, v -> prefs.autoKeyboard = v }
        }, LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply { topMargin = act.dp(20) })

        val unpairKey = act.pill("解除配对") {
            if (Unpairing.busy) return@pill
            // (Whether the PC hears of it is known only afterwards: see Unpairing.)
            AlertDialog.Builder(act)
                .setMessage("解除和「${prefs.hostName ?: "我的电脑"}」的配对？电脑在线时也会删除这台手机；没能通知到电脑的话，会告诉你怎么在电脑上删。之后需要重新输入配对码。")
                .setPositiveButton("解除") { _, _ -> unpair() }
                .setNegativeButton("取消", null)
                .show()
        }
        unpairButton = unpairKey
        unpairBusy()
        content.addView(unpairKey, LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT, act.dp(44)).apply {
            gravity = Gravity.START
            topMargin = act.dp(28)
        })
        main.post(poll)
    }

    private fun unpair() {
        val hid = prefs.hostId ?: return
        Unpairing.start(act, hid, prefs.hostName ?: "我的电脑", identity)
        unpairBusy()
    }

    private fun unpairBusy() {
        val b = unpairButton ?: return
        val busy = Unpairing.busy
        b.isEnabled = !busy
        b.alpha = if (busy) 0.5f else 1f
        b.text = if (busy) "正在解除…" else "解除配对"
    }

    private fun queryStatus() {
        val hid = prefs.hostId ?: return
        if (SigHub.ready) SigHub.send("status", null, JSONObject().put("hostIds", JSONArray().put(hid)))
    }

    private fun showStatus(online: Boolean) {
        statusView?.text = if (online) "● 在线" else "○ 离线（电脑端程序没有运行）"
        statusView?.setTextColor(if (online) Palette.OK else Palette.TEXT3)
    }

    // ------------------------------------------------------------ signaling

    override fun onReady() {
        if (pendingCode != null) sendClaim()
        queryStatus()
    }

    override fun onMessage(m: JSONObject) {
        when (m.optString("t")) {
            "status" -> {
                val hid = prefs.hostId ?: return
                showStatus(m.optJSONObject("d")?.optJSONObject("online")?.optBoolean(hid) ?: false)
            }
            "paired" -> {
                if (pendingCode == null) return
                val d = m.optJSONObject("d") ?: return
                val hid = d.optString("hostId")
                val hpub = d.optString("hostPub")
                val y = d.optString("y")
                val mac = d.optString("mac")
                val proved = pairProved
                if (proved != null) {
                    // The PC's last word: it keeps this phone, and this phone
                    // keeps the PC that proved it knows the code. That word
                    // carries no exchange: an answer that does is to a claim,
                    // and says nothing of whether the PC keeps this phone.
                    if (hid != proved[0] || y.isNotEmpty() || mac.isNotEmpty()) return
                    pairEnd()
                    Unpairing.note(act, null)
                    prefs.hostId = proved[0]
                    prefs.hostPub = proved[1]
                    prefs.hostName = proved[2]
                    render()
                    return
                }
                val sp = pairing ?: return
                when {
                    y.isEmpty() || mac.isEmpty() -> pairFailed("电脑上的掌控版本太旧，请先更新电脑端")
                    // A key that is not base64 at all fails the same way, at once.
                    runCatching { Identity.idOf(hpub) }.getOrNull() != hid -> pairFailed("电脑身份校验失败")
                    else -> checkPc(sp, hid, hpub, d.optString("hostName").ifEmpty { "我的电脑" }, y, mac)
                }
            }
            // (An unpairing's answers go to Unpairing, which listens for itself.)
            "error" -> if (pendingCode != null) pairFailed(errText(m.optString("err")))
        }
    }

    override fun onDown(reason: String) {
        // What went out on the lost link is answered on it or not at all:
        // it goes out again on the next one.
        claimSent = false
        if (pendingCode != null) {
            pairStatus?.setTextColor(Palette.BAD)
            pairStatus?.text = "连接服务器失败：$reason（正在重试）"
        }
        statusView?.text = "连不上服务器：$reason（正在重试）"
        statusView?.setTextColor(Palette.BAD)
    }

    // ------------------------------------------------------------ updates

    private fun afterCheck() {
        banner.removeAllViews()
        banner.visible(false)
        if (Updater.coreReady > shell.coreVersion()) {
            // Our own code updated itself in the background: restart into it
            // (not in the middle of pairing or unpairing: next time then).
            Toast.makeText(act, "已更新到新版本", Toast.LENGTH_SHORT).show()
            main.postDelayed({ if (resumed && pendingCode == null && !Unpairing.busy) shell.restart(act) }, 600)
            return
        }
        val apk = Updater.apk(shell) ?: return
        val mb = apk.optLong("size") / 1_000_000.0
        val required = Updater.needsApk(shell)
        banner.visible(true)
        banner.background = rounded(Palette.SURFACE, act.dp(14).toFloat())
        banner.setPadding(act.dp(16), act.dp(14), act.dp(16), act.dp(14))
        (banner.layoutParams as? LinearLayout.LayoutParams)?.bottomMargin = act.dp(24)
        banner.requestLayout()
        banner.addView(act.text(if (required) "需要更新 App 才能用上新功能" else "有新版本 ${apk.optString("name")}", 16f, bold = true))
        val notes = Updater.notes()
        if (notes.isNotEmpty()) banner.addView(act.text(notes, 13f, Palette.TEXT2).apply { setPadding(0, act.dp(6), 0, 0) })
        val progress = act.text("", 13f, Palette.TEXT3)
        var busy = false
        banner.addView(act.pill("更新（%.1f MB）".format(mb), primary = true) {
            if (busy) return@pill
            busy = true
            progress.text = "正在下载…"
            Updater.installApk(act, apk, { pct -> progress.text = "正在下载… $pct%" }) { err ->
                busy = false
                progress.text = err ?: "请在弹出的窗口里确认安装"
            }
        }, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, act.dp(46)).apply { topMargin = act.dp(12) })
        banner.addView(progress.apply { setPadding(0, act.dp(8), 0, 0) })
    }
}

/**
 * Unpairing. The PC is asked to forget this phone too (signed, so only this
 * phone can ask), by way of the server, which says that it passed that on, or
 * that it could not: the PC is offline, or online but too busy to take it (a
 * server from before says it passed it on all the same then). This phone
 * forgets the PC whatever the answer, or when none comes in time, and takes a
 * new identity: a PC that did not hear of it still trusts the old key, but
 * that key is gone; and the request, which the server has seen, is signed by
 * the old key, so it means nothing to a PC that this phone pairs with later
 * (the same one included).
 *
 * It belongs to the app, not to a screen: the main screen may be closed (the
 * back key) or made anew (the dark theme or the language switched) while it
 * waits, and the wait, the answer and what the user is told must not go with
 * it. All on the main thread.
 */
private object Unpairing : SigHub.Listener {
    /** How long the server gets to pass it on (one round trip, after
     *  connecting if the link is down). */
    private const val WAIT_MS = 8_000L

    private val main = Handler(Looper.getMainLooper())
    private var app: Context? = null
    private var request: JSONObject? = null
    private var host = ""
    private var oldId = ""
    // It went out on the link that is up now: the answer comes on that link
    // or not at all, so a new link needs it again.
    private var sent = false
    private val late = Runnable { end("没能通知到「$host」（没有收到服务器的确认），电脑上可能还留着这台手机的记录") }

    /** The main screen in front, told when an unpairing is over. */
    var watcher: (() -> Unit)? = null

    val busy: Boolean get() = request != null

    fun start(ctx: Context, hostId: String, hostName: String, id: Identity) {
        if (request != null) return
        val a = ctx.applicationContext
        app = a
        request = JSONObject().put("hostId", hostId).put("sig", id.sign("palmdesk-unpair:$hostId:${id.id}"))
        host = hostName
        oldId = id.id
        sent = false
        main.postDelayed(late, WAIT_MS)
        // It listens for itself, whatever screen is up: this connects if the
        // link is down, and onReady follows once it is up.
        SigHub.attach(a, this)
    }

    override fun onReady() {
        val d = request ?: return
        if (!sent) sent = SigHub.send("unpair", null, d)
    }

    override fun onMessage(m: JSONObject) {
        if (request == null) return
        when (m.optString("t")) {
            // The server passed it on to the PC.
            "unpair" -> end(null)
            // (A session's errors carry its sid; the unpairing's does not.
            // The server's other errors without one are about pairing, which
            // no screen does while this phone is paired.)
            "error" -> if (m.optString("sid").isEmpty()) {
                when (m.optString("err")) {
                    "host-offline" -> end("「$host」现在不在线，电脑上还留着这台手机的记录")
                    // The PC is online, but its queue on the server was too
                    // full to take the request: the server dropped it.
                    "host-busy" -> end("没能通知到「$host」（服务器说电脑太忙，没能转给它），电脑上还留着这台手机的记录")
                }
            }
        }
    }

    override fun onDown(reason: String) {
        sent = false
    }

    private fun end(missed: String?) {
        main.removeCallbacks(late)
        if (request == null) return
        val a = app ?: return
        request = null
        sent = false
        SigHub.detach(this)
        Prefs(a).forget()
        note(a, missed?.let { "$it。这台手机已换了新身份，那条记录不能再用来连接；要删掉它，在电脑上运行 palmdesk-host forget ${oldId.take(8)}" })
        SigHub.reidentify(Identity.renew(a))
        watcher?.invoke()
    }

    /** What the pairing screen says of the last unpairing, until this phone
     *  pairs again (kept: the app may well have been closed by then). */
    fun note(ctx: Context): String? = store(ctx).getString("note", null)

    fun note(ctx: Context, text: String?) {
        store(ctx).edit().putString("note", text).apply() // (null removes it)
    }

    private fun store(ctx: Context) = ctx.applicationContext.getSharedPreferences("unpair", Context.MODE_PRIVATE)
}
