package com.palmdesk.core

import android.content.Context
import android.content.res.ColorStateList
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.Paint
import android.graphics.RectF
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.graphics.drawable.RippleDrawable
import android.util.LruCache
import android.util.TypedValue
import android.view.Gravity
import android.view.View
import android.widget.Button
import android.widget.LinearLayout
import android.widget.TextView
import java.io.File

// A dark, minimal palette.
object Palette {
    const val BG = 0xFF000000.toInt()
    const val SURFACE = 0xFF212121.toInt()
    const val SURFACE2 = 0xFF303030.toInt()
    const val TEXT = 0xFFFFFFFF.toInt()
    const val TEXT2 = 0xFFAFAFAF.toInt()
    const val TEXT3 = 0xFF8F8F8F.toInt()
    const val OK = 0xFF4CAF50.toInt()
    const val WARN = 0xFFFFB300.toInt()
    const val BAD = 0xFFE57373.toInt()
}

fun Context.dp(v: Float): Int = TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, v, resources.displayMetrics).toInt()
fun Context.dp(v: Int): Int = dp(v.toFloat())

fun rounded(color: Int, radius: Float, stroke: Int = 0, strokeColor: Int = 0): GradientDrawable =
    GradientDrawable().apply {
        setColor(color)
        cornerRadius = radius
        if (stroke > 0) setStroke(stroke, strokeColor)
    }

fun Context.text(s: String, size: Float = 15f, color: Int = Palette.TEXT, bold: Boolean = false): TextView =
    TextView(this).apply {
        text = s
        textSize = size
        setTextColor(color)
        if (bold) typeface = Typeface.DEFAULT_BOLD
    }

/** A pill button; primary ones are white with dark text. */
fun Context.pill(label: String, primary: Boolean = false, onClick: () -> Unit): Button =
    Button(this).apply {
        text = label
        isAllCaps = false
        textSize = 15f
        setTextColor(if (primary) Color.BLACK else Palette.TEXT)
        val bg = rounded(if (primary) Color.WHITE else Palette.SURFACE2, dp(22).toFloat())
        background = RippleDrawable(ColorStateList.valueOf(0x33FFFFFF), bg, null)
        minHeight = dp(44)
        minimumHeight = dp(44)
        setPadding(dp(18), 0, dp(18), 0)
        stateListAnimator = null
        setOnClickListener { onClick() }
    }

/** A compact key for the shortcut row and option chips. */
fun Context.key(label: String, onClick: () -> Unit): TextView =
    TextView(this).apply {
        text = label
        textSize = 15f
        gravity = Gravity.CENTER
        setTextColor(Palette.TEXT)
        val bg = rounded(Palette.SURFACE2, dp(10).toFloat())
        background = RippleDrawable(ColorStateList.valueOf(0x44FFFFFF), bg, null)
        minWidth = dp(46)
        setPadding(dp(12), 0, dp(12), 0)
        isClickable = true
        setOnClickListener { onClick() }
        layoutParams = LinearLayout.LayoutParams(LinearLayout.LayoutParams.WRAP_CONTENT, dp(40)).apply { marginEnd = dp(6) }
    }

/** Paints option chips: the selected one white with dark text. */
fun Context.paintChips(row: LinearLayout, selected: Int) {
    for (i in 0 until row.childCount) {
        val v = row.getChildAt(i) as? TextView ?: continue
        val on = i == selected
        v.setTextColor(if (on) Color.BLACK else Palette.TEXT)
        v.background = rounded(if (on) Color.WHITE else Palette.SURFACE2, dp(10).toFloat())
    }
}

fun View.visible(v: Boolean) {
    visibility = if (v) View.VISIBLE else View.GONE
}

/**
 * Icons of the PC's apps and windows, kept by content hash in memory and on
 * disk, so each icon crosses the network once.
 */
object Icons {
    private var dir: File? = null
    private val mem = LruCache<String, Bitmap>(500)

    /** Item key (an app path or an exe) → hash of its icon, as the PC reported it. */
    val hashes = HashMap<String, String>()

    /** Items the PC has no icon for. */
    val none = HashSet<String>()

    fun init(ctx: Context) {
        if (dir == null) dir = File(ctx.applicationContext.cacheDir, "icons").apply { mkdirs() }
    }

    fun forKey(key: String): Bitmap? = hashes[key]?.let { get(it) }

    fun get(hash: String): Bitmap? {
        mem.get(hash)?.let { return it }
        val f = File(dir ?: return null, "$hash.png")
        if (!f.exists()) return null
        val b = BitmapFactory.decodeFile(f.path) ?: return null
        return plated(b).also { mem.put(hash, it) }
    }

    fun put(key: String, hash: String, png: ByteArray): Bitmap? {
        hashes[key] = hash
        val b = BitmapFactory.decodeByteArray(png, 0, png.size) ?: return null
        try {
            dir?.let { File(it, "$hash.png").writeBytes(png) }
        } catch (_: Exception) {
        }
        return plated(b).also { mem.put(hash, it) }
    }

    /** Black logos vanish on the dark panel: put dark icons on a light tile. */
    private fun plated(b: Bitmap): Bitmap {
        val w = b.width
        val h = b.height
        if (w <= 0 || h <= 0) return b
        val px = IntArray(w * h)
        b.getPixels(px, 0, w, 0, 0, w, h)
        var n = 0
        var lum = 0.0
        for (c in px) {
            if ((c ushr 24) > 128) {
                n++
                lum += (0.299 * ((c shr 16) and 255) + 0.587 * ((c shr 8) and 255) + 0.114 * (c and 255)) / 255.0
            }
        }
        if (n < w * h / 40 || lum / n > 0.3) return b
        val out = Bitmap.createBitmap(w, h, Bitmap.Config.ARGB_8888)
        val cv = Canvas(out)
        cv.drawRoundRect(RectF(0f, 0f, w.toFloat(), h.toFloat()), w * 0.22f, h * 0.22f, Paint(Paint.ANTI_ALIAS_FLAG).apply { color = 0xFFE8E8E8.toInt() })
        val pad = w * 0.12f
        cv.drawBitmap(b, null, RectF(pad, pad, w - pad, h - pad), Paint(Paint.FILTER_BITMAP_FLAG or Paint.ANTI_ALIAS_FLAG))
        return out
    }

    /** A stand-in icon: the name's first character on a tile. */
    fun placeholder(ctx: Context, name: String, size: Int): Bitmap {
        val out = Bitmap.createBitmap(size, size, Bitmap.Config.ARGB_8888)
        val cv = Canvas(out)
        val hue = ((name.hashCode() and 0x7fffffff) % 360).toFloat()
        cv.drawRoundRect(RectF(0f, 0f, size.toFloat(), size.toFloat()), size * 0.22f, size * 0.22f,
            Paint(Paint.ANTI_ALIAS_FLAG).apply { color = Color.HSVToColor(floatArrayOf(hue, 0.45f, 0.55f)) })
        val p = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            color = Color.WHITE
            textSize = size * 0.48f
            textAlign = Paint.Align.CENTER
            typeface = Typeface.DEFAULT_BOLD
        }
        val ch = name.trim().take(1).ifEmpty { "?" }
        cv.drawText(ch, size / 2f, size / 2f - (p.descent() + p.ascent()) / 2, p)
        return out
    }
}
