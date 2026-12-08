package com.palmdesk.core

import kotlin.math.abs
import kotlin.math.hypot
import kotlin.math.max
import kotlin.math.min

/**
 * What two fingers on the picture are doing, decided from how far each has
 * moved since both were down and how much the distance between them
 * changed. As in Chromium's remote desktop client: fingers moving the same
 * way scroll, fingers moving apart or together zoom. Where the fingers are
 * does not matter: one hand or two, close together or at opposite edges.
 *
 * When only one finger moves, the other is usually a beat behind (two
 * hands never start together), so it is a zoom only when the distance
 * between the fingers changes; moving across the line between them is a
 * scroll.
 */
object TwoFinger {
    const val UNDECIDED = 0
    const val SCROLL = 1
    const val PINCH = 2

    /** [ax], [ay] and [bx], [by]: each finger's movement since both were
     *  down (or since the second started to move, see [rebase]); [ms]: how
     *  long they have been moving; [spreadChange]: how much the distance
     *  between them changed; [slop]: the movement that counts as moving. */
    fun classify(ax: Float, ay: Float, bx: Float, by: Float, spreadChange: Float, ms: Long, slop: Float): Int {
        val la = hypot(ax, ay)
        val lb = hypot(bx, by)
        val big = max(la, lb)
        val small = min(la, lb)
        val s = abs(spreadChange)
        if (big <= slop) return UNDECIDED
        if (small > slop && small > 0.3f * big) {
            // Both move: the same way is a scroll, opposite ways a zoom.
            val cos = (ax * bx + ay * by) / (la * lb)
            return when {
                cos > 0.2f -> SCROLL
                cos < -0.2f -> PINCH
                s > 0.5f * big -> PINCH
                else -> SCROLL
            }
        }
        // One moves, the other (nearly) stays. A zoom with one finger held
        // still waits a little, for the other finger to join a scroll.
        if (s < 0.4f * big && big > 1.5f * slop) return SCROLL
        val held = small < slop / 2
        if (s > 0.7f * big && ((held && big > 4f * slop && ms >= 150) || big > 8f * slop)) return PINCH
        return UNDECIDED
    }

    /** While undecided: the finger that stayed has just started to move
     *  (a beat behind the other, as two hands are). From here on, how the
     *  two move together tells a scroll from a zoom, not the head start. */
    fun rebase(la: Float, lb: Float, slop: Float): Boolean {
        val small = min(la, lb)
        return small >= slop / 2 && small <= 0.3f * max(la, lb)
    }
}
