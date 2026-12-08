package com.palmdesk.core

import android.content.Context
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.Paint
import android.graphics.Path
import android.graphics.RectF
import android.view.View
import kotlin.math.ceil

/**
 * The mouse pointer, drawn on the phone so it moves the instant the finger
 * does (the PC's own pointer is not in the video). Its shape follows the PC:
 * arrow, text beam, hand, resize arrows, busy…
 *
 * The view is only as big as a pointer and moves by its translation: a move
 * redraws where the pointer was and where it is, not the whole picture, and
 * what it draws is recorded again only when the shape changes.
 */
class CursorView(ctx: Context) : View(ctx) {
    var shape = "arrow"
        set(v) {
            if (field != v) {
                field = v
                invalidate()
            }
        }

    private val d = ctx.resources.displayMetrics.density
    private val size = ceil(SIZE * d).toInt()
    private val origin = ORIGIN * d // the hot spot, from the view's corner

    // Everything is drawn on a canvas scaled to dp, so widths are in dp.
    private val fill = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        color = Color.WHITE
        style = Paint.Style.FILL
    }
    private val edge = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        color = Color.BLACK
        style = Paint.Style.STROKE
        strokeWidth = 1.3f
        strokeJoin = Paint.Join.ROUND
        strokeCap = Paint.Cap.ROUND
    }
    private val halo = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        color = Color.WHITE
        style = Paint.Style.STROKE
        strokeWidth = 4f
        strokeCap = Paint.Cap.ROUND
        strokeJoin = Paint.Join.ROUND
    }
    private val line = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        color = Color.BLACK
        style = Paint.Style.STROKE
        strokeWidth = 1.6f
        strokeCap = Paint.Cap.ROUND
        strokeJoin = Paint.Join.ROUND
    }
    private val spin = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.STROKE
        strokeCap = Paint.Cap.ROUND
        color = 0xFF2F80ED.toInt()
    }
    private val mark = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        textSize = 10f
        color = Color.BLACK
        isFakeBoldText = true
    }

    // The shapes, made once.
    private val arrowPath = Path().apply {
        moveTo(0f, 0f)
        lineTo(0f, 17f)
        lineTo(4.2f, 13.2f)
        lineTo(7f, 19.3f)
        lineTo(9.6f, 18.2f)
        lineTo(6.9f, 12.3f)
        lineTo(12.2f, 12.3f)
        close()
    }
    private val beamPath = Path().apply {
        moveTo(-3.5f, -9f); lineTo(-1f, -9f); lineTo(0f, -8f); lineTo(1f, -9f); lineTo(3.5f, -9f)
        moveTo(0f, -8f); lineTo(0f, 8f)
        moveTo(-3.5f, 9f); lineTo(-1f, 9f); lineTo(0f, 8f); lineTo(1f, 9f); lineTo(3.5f, 9f)
    }
    // index finger up from the hot spot, then the closed hand
    private val finger = RectF(-1.8f, 0f, 1.8f, 10f)
    private val palm = RectF(-4.8f, 7f, 7.5f, 18f)
    private val handPath = Path().apply {
        addRoundRect(finger, 1.8f, 1.8f, Path.Direction.CW)
        addRoundRect(palm, 3.2f, 3.2f, Path.Direction.CW)
        fillType = Path.FillType.WINDING
    }
    private val twoWayPath = Path().apply {
        moveTo(-9f, 0f); lineTo(9f, 0f)
        moveTo(-6f, -3f); lineTo(-9f, 0f); lineTo(-6f, 3f)
        moveTo(6f, -3f); lineTo(9f, 0f); lineTo(6f, 3f)
    }
    private val crossPath = Path().apply {
        moveTo(-9f, 0f); lineTo(9f, 0f)
        moveTo(0f, -9f); lineTo(0f, 9f)
    }
    private val ring = RectF()

    init {
        isClickable = false
        isFocusable = false
        visibility = INVISIBLE // until the pointer has a place
    }

    override fun onMeasure(widthMeasureSpec: Int, heightMeasureSpec: Int) = setMeasuredDimension(size, size)

    /** Puts the pointer's hot spot at (x, y) in the parent (the view must
     *  sit at the parent's top left corner); negative hides it. */
    fun moveTo(x: Float, y: Float) {
        if (x < 0 || y < 0) {
            visibility = INVISIBLE
            return
        }
        translationX = x - origin
        translationY = y - origin
        visibility = VISIBLE
    }

    override fun onDraw(c: Canvas) {
        c.save()
        c.translate(origin, origin)
        c.scale(d, d) // draw in dp
        when (shape) {
            "ibeam" -> lines(c, beamPath)
            "hand" -> hand(c)
            "wait" -> busy(c, 0f, 0f, true)
            "busy" -> {
                stroke(c, arrowPath)
                busy(c, 14f, 16f, false)
            }
            "we" -> twoWay(c, 0f)
            "ns" -> twoWay(c, 90f)
            "nwse" -> twoWay(c, 45f)
            "nesw" -> twoWay(c, 135f)
            "move" -> {
                twoWay(c, 0f)
                twoWay(c, 90f)
            }
            "no" -> no(c)
            "cross" -> lines(c, crossPath)
            "help" -> {
                stroke(c, arrowPath)
                help(c)
            }
            else -> stroke(c, arrowPath)
        }
        c.restore()
    }

    private fun stroke(c: Canvas, p: Path) {
        c.drawPath(p, fill)
        c.drawPath(p, edge)
    }

    private fun lines(c: Canvas, p: Path) {
        c.drawPath(p, halo)
        c.drawPath(p, line)
    }

    private fun hand(c: Canvas) {
        c.drawPath(handPath, fill)
        val w = edge.strokeWidth
        edge.strokeWidth = 1.2f
        c.drawRoundRect(palm, 3.2f, 3.2f, edge)
        c.drawRoundRect(finger, 1.8f, 1.8f, edge)
        // finger joints
        c.drawLine(1.5f, 10.5f, 1.5f, 13f, edge)
        c.drawLine(4.5f, 10.5f, 4.5f, 13f, edge)
        edge.strokeWidth = w
    }

    private fun busy(c: Canvas, x: Float, y: Float, big: Boolean) {
        val r = if (big) 8f else 5f
        ring.set(x - r, y - r, x + r, y + r)
        val hw = halo.strokeWidth
        halo.strokeWidth = if (big) 5f else 4f
        c.drawOval(ring, halo)
        halo.strokeWidth = hw
        spin.strokeWidth = if (big) 2.6f else 2f
        c.drawArc(ring, -90f, 270f, false, spin)
    }

    private fun twoWay(c: Canvas, angle: Float) {
        c.save()
        c.rotate(angle)
        lines(c, twoWayPath)
        c.restore()
    }

    private fun no(c: Canvas) {
        val hw = halo.strokeWidth
        val lw = line.strokeWidth
        halo.strokeWidth = 5f
        line.strokeWidth = 2f
        line.color = 0xFFE53935.toInt()
        c.drawCircle(0f, 0f, 7f, halo)
        c.drawCircle(0f, 0f, 7f, line)
        c.drawLine(-5f, 5f, 5f, -5f, line)
        line.color = Color.BLACK
        halo.strokeWidth = hw
        line.strokeWidth = lw
    }

    private fun help(c: Canvas) {
        c.drawCircle(16f, 15f, 6.5f, fill)
        c.drawCircle(16f, 15f, 6.5f, edge)
        c.drawText("?", 13.3f, 18.6f, mark)
    }

    companion object {
        // The view's side and where in it the hot spot is (dp). Every shape,
        // with its outline, stays within about 12 dp left of and above the
        // hot spot and 24 dp right of and below it ("busy" and "help" have a
        // badge at the arrow's lower right).
        private const val SIZE = 40f
        private const val ORIGIN = 14f
    }
}
