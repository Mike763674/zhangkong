package com.palmdesk.core

import android.app.AlertDialog
import android.graphics.Color
import android.os.SystemClock
import android.text.Editable
import android.text.TextUtils
import android.text.TextWatcher
import android.util.Base64
import android.view.Gravity
import android.view.View
import android.widget.CheckBox
import android.widget.EditText
import android.widget.FrameLayout
import android.widget.HorizontalScrollView
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.ListView
import android.widget.ScrollView
import android.widget.SeekBar
import android.widget.TextView
import android.widget.Toast
import com.palmdesk.core.SessionScreen.Companion.MATCH
import com.palmdesk.core.SessionScreen.Companion.WRAP
import java.security.MessageDigest
import kotlin.math.max
import kotlin.math.min
import kotlin.math.roundToInt
import org.json.JSONArray
import org.json.JSONObject

/*
 * The sheets that slide up from the dock: the PC's apps and windows, and the
 * display settings.
 * These are SessionScreen's own functions, kept in a file of their own; what
 * they remember lives in SessionScreen.
 */

internal fun SessionScreen.openSheet(name: String, title: String, body: View, tall: Boolean, scroller: View?) {
    if (imeShown) keyInput.hide()
    openSheetName = name
    sheet.removeAllViews()
    sheet.scroller = scroller
    // The grip: drag the sheet down to close it.
    sheet.addView(View(act).apply { background = rounded(0xFF5A5A5A.toInt(), act.dp(2).toFloat()) },
        LinearLayout.LayoutParams(act.dp(40), act.dp(4)).apply {
            gravity = Gravity.CENTER_HORIZONTAL
            bottomMargin = act.dp(8)
        })
    val header = LinearLayout(act).apply {
        orientation = LinearLayout.HORIZONTAL
        gravity = Gravity.CENTER_VERTICAL
        setPadding(act.dp(4), 0, 0, act.dp(8))
    }
    header.addView(act.text(title, 18f, bold = true), LinearLayout.LayoutParams(0, WRAP, 1f))
    header.addView(act.key("关闭") { closeSheet() })
    sheet.addView(header)
    val maxH = (root.height * if (tall) 0.78f else 0.7f).toInt()
    sheet.addView(body, LinearLayout.LayoutParams(MATCH, if (tall) maxH - act.dp(60) else WRAP))
    scrim.visible(true)
    sheet.visible(true)
    sheet.translationY = (root.height / 2).toFloat()
    sheet.animate().translationY(0f).setDuration(200).start()
    markDock()
}

internal fun SessionScreen.closeSheet() {
    if (openSheetName.isEmpty()) return
    openSheetName = ""
    appsAdapter = null
    winsBody = null
    iconViews.clear()
    thumbViews.clear()
    scrim.visible(false)
    scrim.alpha = 1f
    sheet.animate().translationY(sheet.height.toFloat()).setDuration(160).withEndAction { sheet.visible(false) }.start()
    markDock()
}

// Apps.
internal fun SessionScreen.showApps() {
    val body = LinearLayout(act).apply { orientation = LinearLayout.VERTICAL }
    val search = EditText(act).apply {
        hint = "搜索应用"
        textSize = 15f
        setTextColor(Palette.TEXT)
        setHintTextColor(Palette.TEXT3)
        background = rounded(Palette.SURFACE2, act.dp(18).toFloat())
        setPadding(act.dp(14), act.dp(8), act.dp(14), act.dp(8))
        setSingleLine()
        setText(appsQuery)
        addTextChangedListener(object : TextWatcher {
            override fun beforeTextChanged(s: CharSequence?, a: Int, b: Int, c: Int) {}
            override fun onTextChanged(s: CharSequence?, a: Int, b: Int, c: Int) {}
            override fun afterTextChanged(s: Editable?) {
                appsQuery = s?.toString() ?: ""
                appsAdapter?.rebuild()
            }
        })
    }
    body.addView(search, LinearLayout.LayoutParams(MATCH, WRAP).apply { bottomMargin = act.dp(8) })
    val list = ListView(act).apply {
        divider = null
        dividerHeight = 0
        selector = rounded(Color.TRANSPARENT, 0f)
        isVerticalScrollBarEnabled = false
    }
    val adapter = AppsAdapter()
    list.adapter = adapter
    appsAdapter = adapter
    body.addView(list, LinearLayout.LayoutParams(MATCH, 0, 1f))
    openSheet("apps", "应用", body, tall = true, scroller = list)
    adapter.rebuild()
    if (apps == null || SystemClock.elapsedRealtime() - appsAt > 120_000) sendCtrl(JSONObject().put("t", "apps"))
}

internal fun SessionScreen.newCell(): LinearLayout = LinearLayout(act).apply {
    orientation = LinearLayout.VERTICAL
    gravity = Gravity.CENTER_HORIZONTAL
    setPadding(act.dp(2), act.dp(8), act.dp(2), act.dp(8))
    background = rounded(Color.TRANSPARENT, act.dp(12).toFloat())
    addView(ImageView(act).apply { scaleType = ImageView.ScaleType.FIT_CENTER }, LinearLayout.LayoutParams(act.dp(46), act.dp(46)))
    addView(act.text("", 11f, Palette.TEXT).apply {
        gravity = Gravity.CENTER
        maxLines = 2
        ellipsize = TextUtils.TruncateAt.END
        setPadding(0, act.dp(4), 0, 0)
    }, LinearLayout.LayoutParams(MATCH, WRAP))
}

internal fun SessionScreen.bindCell(cell: LinearLayout, a: JSONObject?) {
    if (a == null) {
        cell.visibility = View.INVISIBLE
        cell.setOnClickListener(null)
        return
    }
    cell.visibility = View.VISIBLE
    val key = a.optString("path")
    val name = a.optString("name")
    setIcon(cell.getChildAt(0) as ImageView, key, name)
    (cell.getChildAt(1) as TextView).text = name
    cell.setOnClickListener {
        sendCtrl(JSONObject().put("t", "launch").put("s", key))
        Toast.makeText(act, "正在打开 $name", Toast.LENGTH_SHORT).show()
        closeSheet()
    }
}

/** Shows an item's icon, or a stand-in while it is fetched. */
internal fun SessionScreen.setIcon(iv: ImageView, key: String, name: String) {
    iv.tag = key
    val bmp = Icons.forKey(key)
    if (bmp != null) {
        iv.setImageBitmap(bmp)
        return
    }
    iv.setImageBitmap(Icons.placeholder(act, name, act.dp(46)))
    iconViews.getOrPut(key) { mutableListOf() }.add(iv)
    wantIcon(key)
}

internal fun SessionScreen.wantIcon(key: String) {
    if (key.isEmpty() || key in Icons.none || hostV < 2 || !iconAsked.add(key)) return
    iconQueue.add(key)
    main.removeCallbacks(flushIcons)
    main.postDelayed(flushIcons, 80)
}

internal fun SessionScreen.onIcon(m: JSONObject) {
    val key = m.optString("key")
    if (m.optBoolean("none")) {
        Icons.none.add(key)
        return
    }
    val png = Base64.decode(m.optString("png"), Base64.DEFAULT)
    val hash = m.optString("h").ifEmpty { shortHash(png) }
    val bmp = Icons.put(key, hash, png) ?: return
    iconViews.remove(key)?.forEach { if (it.tag == key) it.setImageBitmap(bmp) }
    main.removeCallbacks(refreshApps)
    main.postDelayed(refreshApps, 150)
}

internal fun SessionScreen.shortHash(b: ByteArray) = MessageDigest.getInstance("SHA-1").digest(b).take(6).joinToString("") { "%02x".format(it) }

// Windows.
internal fun SessionScreen.showWindows() {
    val scroll = ScrollView(act)
    val body = LinearLayout(act).apply { orientation = LinearLayout.VERTICAL }
    body.addView(act.text("正在读取窗口…", 14f, Palette.TEXT3))
    scroll.addView(body)
    winsBody = body
    val frame = LinearLayout(act).apply { orientation = LinearLayout.VERTICAL }
    frame.addView(scroll, LinearLayout.LayoutParams(MATCH, 0, 1f))
    // Win+D at the bottom, under the thumb: every window out of the way
    // (again: all back), like the corner of the Windows taskbar.
    frame.addView(act.pill("显示桌面") {
        sendKey("d", listOf("win"))
        closeSheet()
    }, LinearLayout.LayoutParams(MATCH, WRAP).apply { setMargins(act.dp(4), act.dp(10), act.dp(4), 0) })
    openSheet("wins", "窗口", frame, tall = true, scroller = scroll)
    sendCtrl(JSONObject().put("t", "wins"))
}

internal fun SessionScreen.renderWindows(m: JSONObject) {
    val body = winsBody ?: return
    val list = m.optJSONArray("list") ?: JSONArray()
    val fg = m.optLong("fg")
    body.removeAllViews()
    thumbViews.clear()
    if (list.length() == 0) {
        body.addView(act.text("电脑上没有打开的窗口", 14f, Palette.TEXT3))
        return
    }
    body.addView(act.text("点一下切到手机上；右上角 × 关闭，— 最小化", 12f, Palette.TEXT3).apply { setPadding(act.dp(4), 0, 0, act.dp(6)) })
    val cols = if (root.width > root.height) 3 else 2
    var row: LinearLayout? = null
    for (i in 0 until list.length()) {
        if (i % cols == 0) {
            row = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL }
            body.addView(row)
        }
        val w = list.getJSONObject(i)
        val ih = w.optString("ih")
        if (ih.isNotEmpty()) Icons.hashes[w.optString("icon")] = ih
        row?.addView(windowCard(w, fg), LinearLayout.LayoutParams(0, WRAP, 1f).apply { setMargins(act.dp(4), act.dp(4), act.dp(4), act.dp(4)) })
    }
    val rest = (cols - list.length() % cols) % cols
    repeat(rest) { row?.addView(View(act), LinearLayout.LayoutParams(0, 1, 1f)) }
}

internal fun SessionScreen.windowCard(w: JSONObject, fg: Long): View {
    val id = w.getLong("id")
    val title = w.optString("title")
    val frame = FrameLayout(act)
    val card = LinearLayout(act).apply {
        orientation = LinearLayout.VERTICAL
        background = rounded(Palette.SURFACE2, act.dp(12).toFloat(), if (id == fg) act.dp(2) else 0, Color.WHITE)
        setPadding(act.dp(6), act.dp(6), act.dp(6), act.dp(6))
        setOnClickListener {
            sendCtrl(JSONObject().put("t", "focus").put("win", id))
            closeSheet()
        }
        setOnLongClickListener {
            AlertDialog.Builder(act).setTitle(title.take(40))
                .setItems(arrayOf("切换到这个窗口", "最小化", "关闭窗口")) { _, which ->
                    when (which) {
                        0 -> {
                            sendCtrl(JSONObject().put("t", "focus").put("win", id))
                            closeSheet()
                        }
                        1 -> sendCtrl(JSONObject().put("t", "winact").put("a", "min").put("win", id))
                        2 -> sendCtrl(JSONObject().put("t", "winact").put("a", "close").put("win", id))
                    }
                }.show()
            true
        }
    }
    val thumb = ImageView(act).apply {
        scaleType = ImageView.ScaleType.FIT_CENTER
        setBackgroundColor(0xFF111111.toInt())
    }
    thumbs[id]?.let { thumb.setImageBitmap(it) }
    thumbViews[id] = thumb
    card.addView(thumb, LinearLayout.LayoutParams(MATCH, act.dp(150)))
    val label = LinearLayout(act).apply {
        orientation = LinearLayout.HORIZONTAL
        gravity = Gravity.CENTER_VERTICAL
        setPadding(0, act.dp(6), 0, 0)
    }
    val iv = ImageView(act)
    setIcon(iv, w.optString("icon"), w.optString("exe").ifEmpty { title })
    label.addView(iv, LinearLayout.LayoutParams(act.dp(18), act.dp(18)))
    label.addView(act.text(title, 12f, Palette.TEXT).apply {
        maxLines = 1
        ellipsize = TextUtils.TruncateAt.END
        setPadding(act.dp(6), 0, 0, 0)
    }, LinearLayout.LayoutParams(0, WRAP, 1f))
    card.addView(label)
    frame.addView(card, FrameLayout.LayoutParams(MATCH, WRAP))

    // Close and minimize, always visible on the card's corner.
    val buttons = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL }
    fun cornerButton(glyph: String, bg: Int, onClick: () -> Unit) = TextView(act).apply {
        text = glyph
        textSize = 15f
        gravity = Gravity.CENTER
        setTextColor(Color.WHITE)
        background = rounded(bg, act.dp(14).toFloat())
        setOnClickListener { onClick() }
    }
    buttons.addView(cornerButton("—", 0xCC424242.toInt()) {
        sendCtrl(JSONObject().put("t", "winact").put("a", "min").put("win", id))
    }, LinearLayout.LayoutParams(act.dp(30), act.dp(30)).apply { marginEnd = act.dp(6) })
    buttons.addView(cornerButton("×", 0xE0D32F2F.toInt()) {
        sendCtrl(JSONObject().put("t", "winact").put("a", "close").put("win", id))
        Toast.makeText(act, "已让「${title.take(16)}」关闭", Toast.LENGTH_SHORT).show()
    }, LinearLayout.LayoutParams(act.dp(30), act.dp(30)))
    frame.addView(buttons, FrameLayout.LayoutParams(WRAP, WRAP, Gravity.TOP or Gravity.END).apply { setMargins(0, act.dp(10), act.dp(10), 0) })
    return frame
}

internal fun SessionScreen.showDisplaySheet() {
    val scroll = ScrollView(act)
    val body = LinearLayout(act).apply { orientation = LinearLayout.VERTICAL }
    scroll.addView(body)
    body.addView(act.text(infoLine(), 13f, Palette.TEXT3).apply { setPadding(act.dp(4), 0, 0, act.dp(4)) })
    val videoLine = act.text("", 12f, Palette.TEXT3).apply { setPadding(act.dp(4), 0, 0, act.dp(12)) }
    body.addView(videoLine)
    showVideoStats(videoLine)

    body.addView(act.text("操作方式", 15f, Palette.TEXT2).apply { setPadding(act.dp(4), 0, 0, act.dp(8)) })
    val modes = listOf("mouse" to "鼠标（触控板）", "touch" to "触屏")
    val modeRow = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL }
    val speedBox = LinearLayout(act).apply { orientation = LinearLayout.VERTICAL }
    fun paintModes() {
        act.paintChips(modeRow, modes.indexOfFirst { it.first == prefs.mode })
        speedBox.visible(prefs.mode == "mouse")
    }
    modes.forEach { (value, label) ->
        modeRow.addView(act.key(label) {
            prefs.mode = value
            if (value == "mouse" && hostV < 2) Toast.makeText(act, "电脑端版本较旧，更新电脑端后才能用鼠标模式", Toast.LENGTH_LONG).show()
            resetZoom()
            placeCursor()
            paintModes()
        })
    }
    body.addView(modeRow)

    speedBox.addView(act.text("鼠标速度", 15f, Palette.TEXT2).apply { setPadding(act.dp(4), act.dp(14), 0, act.dp(4)) })
    val speedValue = act.text("%.1f".format(prefs.mouseSpeed), 15f, Palette.TEXT, bold = true)
    val speed = SeekBar(act).apply {
        max = 16 // 0.8 .. 4.0 in steps of 0.2
        progress = ((prefs.mouseSpeed - 0.8f) / 0.2f).roundToInt().coerceIn(0, 16)
        setOnSeekBarChangeListener(object : SeekBar.OnSeekBarChangeListener {
            override fun onProgressChanged(s: SeekBar?, p: Int, fromUser: Boolean) {
                val v = 0.8f + p * 0.2f
                speedValue.text = "%.1f".format(v)
                prefs.mouseSpeed = v
            }

            override fun onStartTrackingTouch(s: SeekBar?) {}
            override fun onStopTrackingTouch(s: SeekBar?) {}
        })
    }
    val speedRow = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL; gravity = Gravity.CENTER_VERTICAL }
    speedRow.addView(act.text("慢", 12f, Palette.TEXT2))
    speedRow.addView(speed, LinearLayout.LayoutParams(0, WRAP, 1f))
    speedRow.addView(act.text("快", 12f, Palette.TEXT2))
    speedRow.addView(speedValue, LinearLayout.LayoutParams(act.dp(48), WRAP).apply { marginStart = act.dp(8) })
    speedBox.addView(speedRow)
    speedBox.addView(act.text("滑得越快光标走得越远。双指捏合可以放大画面，再捏回去复原。", 12f, Palette.TEXT3).apply { setPadding(act.dp(4), act.dp(2), 0, 0) })
    speedBox.addView(act.text("双指滚动", 15f, Palette.TEXT2).apply { setPadding(act.dp(4), act.dp(14), 0, act.dp(6)) })
    val scrolls = listOf("wheel" to "滚轮（推荐）", "touch" to "触摸拖动")
    val scrollRow = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL }
    scrolls.forEach { (value, label) ->
        scrollRow.addView(act.key(label) {
            prefs.scrollMode = value
            act.paintChips(scrollRow, scrolls.indexOfFirst { it.first == prefs.scrollMode })
        })
    }
    act.paintChips(scrollRow, scrolls.indexOfFirst { it.first == prefs.scrollMode })
    speedBox.addView(scrollRow)
    speedBox.addView(act.text("滚轮：所有软件都能滚，内容跟着手指走，松手还会顺势滑一段，再碰一下就停。触摸拖动：像在触屏上拖，适合网页，有的软件不认。", 12f, Palette.TEXT3).apply { setPadding(act.dp(4), act.dp(4), 0, 0) })
    body.addView(speedBox)
    paintModes()

    body.addView(act.text("文字大小", 15f, Palette.TEXT2).apply { setPadding(act.dp(4), act.dp(16), 0, act.dp(4)) })
    val cur = if (hostScale > 0) hostScale else scale()
    val value = act.text("$cur%", 15f, Palette.TEXT, bold = true)
    val seek = SeekBar(act).apply {
        max = scaleSteps.size - 1
        progress = scaleSteps.indexOfFirst { it >= cur }.let { if (it < 0) scaleSteps.size - 1 else it }
        setOnSeekBarChangeListener(object : SeekBar.OnSeekBarChangeListener {
            override fun onProgressChanged(s: SeekBar?, p: Int, fromUser: Boolean) {
                value.text = "${scaleSteps[p]}%"
            }

            override fun onStartTrackingTouch(s: SeekBar?) {}
            override fun onStopTrackingTouch(s: SeekBar?) {
                val v = scaleSteps[progress]
                prefs.scale = v
                sendCtrl(JSONObject().put("t", "scale").put("scale", v))
            }
        })
    }
    val seekRow = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL; gravity = Gravity.CENTER_VERTICAL }
    seekRow.addView(act.text("A", 12f, Palette.TEXT2))
    seekRow.addView(seek, LinearLayout.LayoutParams(0, WRAP, 1f))
    seekRow.addView(act.text("A", 20f, Palette.TEXT2))
    seekRow.addView(value, LinearLayout.LayoutParams(act.dp(64), WRAP).apply { marginStart = act.dp(8) })
    body.addView(seekRow)

    body.addView(act.text("清晰度", 15f, Palette.TEXT2).apply { setPadding(act.dp(4), act.dp(16), 0, act.dp(8)) })
    val qrow = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL }
    qualities.forEach { (label, br) ->
        qrow.addView(act.key(label) {
            prefs.bitrate = br
            sendCtrl(JSONObject().put("t", "quality").put("w", br))
            act.paintChips(qrow, qualities.indexOfFirst { it.second == prefs.bitrate })
        })
    }
    act.paintChips(qrow, qualities.indexOfFirst { it.second == prefs.bitrate })
    body.addView(HorizontalScrollView(act).apply { isHorizontalScrollBarEnabled = false; addView(qrow) })

    body.addView(act.text("帧率", 15f, Palette.TEXT2).apply { setPadding(act.dp(4), act.dp(16), 0, act.dp(8)) })
    val top = screenTop().first.let { if (it >= 119f) 120 else if (it >= 89f) 90 else 60 }
    val rates = listOf(0 to "自动", 60 to "60 帧", 120 to "最高（$top 帧）")
    val rateRow = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL }
    rates.forEach { (value, label) ->
        rateRow.addView(act.key(label) {
            prefs.fps = value
            fpsDenied = false
            act.paintChips(rateRow, rates.indexOfFirst { it.first == prefs.fps })
            sendDisplay(force = true)
        })
    }
    act.paintChips(rateRow, rates.indexOfFirst { it.first == prefs.fps })
    body.addView(rateRow)
    body.addView(act.text("自动：和电脑在同一个 Wi‑Fi 下，按这块屏幕的刷新率（90 或 120 帧）来，硬解说跟不上就降一档；不在同一个 Wi‑Fi 时 60 帧。最高：同一个 Wi‑Fi 下总按屏幕的刷新率。现在电脑端按 ${if (hostHz > 0) hostHz else 60} 帧发（画面不动时不发）。发热或费电明显时选 60。", 12f, Palette.TEXT3).apply { setPadding(act.dp(4), act.dp(6), 0, 0) })

    body.addView(CheckBox(act).apply {
        text = "电脑上点进输入框时自动弹出手机键盘"
        setTextColor(Palette.TEXT2)
        isChecked = prefs.autoKeyboard
        setOnCheckedChangeListener { _, v -> prefs.autoKeyboard = v }
    }, LinearLayout.LayoutParams(WRAP, WRAP).apply { topMargin = act.dp(14) })
    body.addView(CheckBox(act).apply {
        text = "把电脑的声音传到手机（用手机的媒体音量）"
        setTextColor(Palette.TEXT2)
        isChecked = prefs.sound
        setOnCheckedChangeListener { _, v -> setSound(v) }
    }, LinearLayout.LayoutParams(WRAP, WRAP))
    body.addView(CheckBox(act).apply {
        text = "手机和电脑共用剪贴板（复制的文字两边都能粘贴）"
        setTextColor(Palette.TEXT2)
        isChecked = prefs.clipSync
        setOnCheckedChangeListener { _, v -> prefs.clipSync = v }
    }, LinearLayout.LayoutParams(WRAP, WRAP))

    val actions = LinearLayout(act).apply { orientation = LinearLayout.HORIZONTAL; setPadding(0, act.dp(16), 0, 0) }
    actions.addView(act.pill("刷新画面") { sendDisplay(force = true); closeSheet() }, LinearLayout.LayoutParams(0, act.dp(44), 1f).apply { marginEnd = act.dp(8) })
    actions.addView(act.pill("结束控制") { closeSheet(); confirmEnd() }, LinearLayout.LayoutParams(0, act.dp(44), 1f))
    body.addView(actions)
    openSheet("display", "画面", scroll, tall = false, scroller = scroll)
}

/** What the picture is doing right now, for the display sheet: frames a
 *  second, how long a frame waits on the phone before it is shown, how
 *  long decoding takes. WebRTC keeps totals, so two readings a second
 *  apart. */
internal fun SessionScreen.showVideoStats(into: TextView) {
    val p = pc ?: return
    fun reading(done: (Map<String, Any?>?) -> Unit) {
        try {
            p.getStats { report ->
                val v = report.statsMap.values.firstOrNull {
                    it.type == "inbound-rtp" && (it.members["kind"] == "video" || it.members["mediaType"] == "video")
                }
                main.post { done(v?.members) }
            }
        } catch (_: Throwable) {
            done(null)
        }
    }
    fun num(m: Map<String, Any?>, k: String) = (m[k] as? Number)?.toDouble() ?: 0.0
    reading { a ->
        if (a == null) return@reading
        main.postDelayed({
            if (destroyed || pc !== p || into.parent == null) return@postDelayed
            reading { b ->
                if (b == null || destroyed) return@reading
                val frames = num(b, "framesDecoded") - num(a, "framesDecoded")
                val shown = num(b, "jitterBufferEmittedCount") - num(a, "jitterBufferEmittedCount")
                val parts = ArrayList<String>()
                parts.add(if (frames > 0) "画面 ${frames.roundToInt()} 帧/秒" else "画面静止（没有变化就不传）")
                if (shown > 0) parts.add("手机缓冲 ${((num(b, "jitterBufferDelay") - num(a, "jitterBufferDelay")) / shown * 1000).roundToInt()} ms")
                if (frames > 0) parts.add("解码 ${((num(b, "totalDecodeTime") - num(a, "totalDecodeTime")) / frames * 1000).roundToInt()} ms")
                val w = num(b, "frameWidth").toInt()
                val h = num(b, "frameHeight").toInt()
                if (w > 0 && h > 0) parts.add("${w}×$h")
                (b["decoderImplementation"] as? String)?.takeIf { it.isNotEmpty() && it != "unknown" }?.let { parts.add(it) }
                val text = parts.joinToString(" · ")
                Diag.log("video: $text")
                into.text = text
            }
        }, 1000)
    }
}
