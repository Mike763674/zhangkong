package com.palmdesk.core

import android.content.Context
import android.text.InputType
import android.view.KeyEvent
import android.view.View
import android.view.inputmethod.BaseInputConnection
import android.view.inputmethod.EditorInfo
import android.view.inputmethod.InputConnection
import android.view.inputmethod.InputMethodManager
import java.util.Locale

/**
 * An invisible editor that takes the phone's keyboard and sends every key
 * straight to the PC: committed text as typing, Backspace, Enter and arrows
 * as keys. Text being composed (pinyin, a word Gboard is still guessing) is
 * not sent until the keyboard commits it; it shows in a small preview.
 *
 * The editor stays empty, so keyboards never try to re-edit words that were
 * already sent to the PC.
 */
class KeyInput(ctx: Context, private val sink: Sink) : View(ctx) {
    interface Sink {
        fun text(s: String)
        fun key(k: String, mods: List<String> = emptyList())
        fun composing(s: String)
        fun pasteFromPhone()
    }

    private val imm = ctx.getSystemService(Context.INPUT_METHOD_SERVICE) as InputMethodManager
    private var conn: Conn? = null

    /** Use a password keyboard (no learning, Latin layout). */
    var password = false
        set(v) {
            if (field != v) {
                field = v
                restart()
            }
        }

    /** Every key is handed over as soon as it is typed: nothing composed
     *  (Gboard's words, pinyin), nothing suggested, a Latin layout. For a
     *  sticky modifier: Ctrl and then "c" must reach the PC as Ctrl+C. */
    var plain = false
        set(v) {
            if (field != v) {
                field = v
                if (!password) restart() // a password keyboard composes nothing anyway
            }
        }

    /** The keyboard starts over with what the editor now is. What it was
     *  composing goes out first, as typed (the restart would finish it
     *  anyway, but maybe not before the caller goes on). Without the focus
     *  there is no keyboard on this editor, nor anything composed. */
    private fun restart() {
        if (isFocused) conn?.finishComposingText()
        imm.restartInput(this)
    }

    init {
        // Focusable only while the keyboard is wanted: a focused editor makes
        // Android bring the keyboard back on its own (after a dialog, when
        // the app returns from the background…).
        isFocusable = false
        isFocusableInTouchMode = false
    }

    override fun onCheckIsTextEditor() = true

    override fun onCreateInputConnection(out: EditorInfo): InputConnection {
        out.inputType = when {
            password -> InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_VARIATION_PASSWORD
            // What terminal apps ask for to get keys one by one.
            plain -> InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_VARIATION_VISIBLE_PASSWORD or InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
            else -> InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_FLAG_MULTI_LINE
        }
        out.imeOptions = EditorInfo.IME_FLAG_NO_EXTRACT_UI or EditorInfo.IME_FLAG_NO_FULLSCREEN or EditorInfo.IME_ACTION_NONE
        out.initialSelStart = 0
        out.initialSelEnd = 0
        return Conn().also { conn = it }
    }

    fun show() {
        isFocusable = true
        isFocusableInTouchMode = true
        requestFocus()
        post { imm.showSoftInput(this, 0) }
    }

    fun hide() {
        imm.hideSoftInputFromWindow(windowToken, 0)
        release()
    }

    /** Gives up focus once the keyboard is gone, so nothing can bring it back by itself. */
    fun release() {
        clearFocus()
        isFocusable = false
        isFocusableInTouchMode = false
    }

    private inner class Conn : BaseInputConnection(this@KeyInput, true) {
        private var composing = ""

        /** Empties the editor and tells the keyboard so. */
        private fun reset() {
            editable?.clear()
            imm.updateSelection(this@KeyInput, 0, 0, -1, -1)
        }

        override fun commitText(text: CharSequence?, newCursorPosition: Int): Boolean {
            val s = text?.toString() ?: ""
            composing = ""
            reset()
            sink.composing("")
            if (s.isNotEmpty()) sink.text(s)
            return true
        }

        override fun setComposingText(text: CharSequence?, newCursorPosition: Int): Boolean {
            super.setComposingText(text, newCursorPosition)
            composing = text?.toString() ?: ""
            sink.composing(composing)
            return true
        }

        // Never turn already-sent text back into a composition.
        override fun setComposingRegion(start: Int, end: Int) = true

        override fun finishComposingText(): Boolean {
            val c = composing
            composing = ""
            reset()
            sink.composing("")
            if (c.isNotEmpty()) sink.text(c)
            return true
        }

        override fun deleteSurroundingText(beforeLength: Int, afterLength: Int): Boolean {
            if (composing.isEmpty()) {
                repeat(beforeLength.coerceIn(0, 64)) { sink.key("backspace") }
                repeat(afterLength.coerceIn(0, 64)) { sink.key("delete") }
            }
            return super.deleteSurroundingText(beforeLength, afterLength)
        }

        override fun deleteSurroundingTextInCodePoints(beforeLength: Int, afterLength: Int) =
            deleteSurroundingText(beforeLength, afterLength)

        override fun sendKeyEvent(event: KeyEvent): Boolean {
            if (event.action != KeyEvent.ACTION_DOWN) return true
            val k = keyName(event.keyCode)
            if (k != null) {
                sink.key(k, modsOf(event))
            } else {
                // Not a dead key (an accent waiting for its letter: a
                // negative number here), which a keyboard app has no reason
                // to send this way.
                val ch = event.unicodeChar
                if (printable(ch)) sink.text(String(Character.toChars(ch)))
            }
            return true
        }

        override fun performEditorAction(actionCode: Int): Boolean {
            sink.key("enter")
            return true
        }

        override fun performContextMenuAction(id: Int): Boolean {
            when (id) {
                android.R.id.selectAll -> sink.key("a", listOf("ctrl"))
                android.R.id.cut -> sink.key("x", listOf("ctrl"))
                android.R.id.copy -> sink.key("c", listOf("ctrl"))
                android.R.id.paste, android.R.id.pasteAsPlainText -> sink.pasteFromPhone()
            }
            return true
        }
    }

    companion object {
        /** The PC key for an Android key code, for keys that are not text. */
        fun keyName(code: Int): String? = when (code) {
            KeyEvent.KEYCODE_DEL -> "backspace"
            KeyEvent.KEYCODE_FORWARD_DEL -> "delete"
            KeyEvent.KEYCODE_ENTER, KeyEvent.KEYCODE_NUMPAD_ENTER -> "enter"
            KeyEvent.KEYCODE_TAB -> "tab"
            KeyEvent.KEYCODE_ESCAPE -> "esc"
            KeyEvent.KEYCODE_DPAD_LEFT -> "left"
            KeyEvent.KEYCODE_DPAD_RIGHT -> "right"
            KeyEvent.KEYCODE_DPAD_UP -> "up"
            KeyEvent.KEYCODE_DPAD_DOWN -> "down"
            KeyEvent.KEYCODE_MOVE_HOME -> "home"
            KeyEvent.KEYCODE_MOVE_END -> "end"
            KeyEvent.KEYCODE_PAGE_UP -> "pageup"
            KeyEvent.KEYCODE_PAGE_DOWN -> "pagedown"
            KeyEvent.KEYCODE_INSERT -> "insert"
            in KeyEvent.KEYCODE_F1..KeyEvent.KEYCODE_F12 -> "f" + (code - KeyEvent.KEYCODE_F1 + 1)
            else -> null
        }

        fun modsOf(e: KeyEvent): List<String> {
            val m = ArrayList<String>()
            if (e.isCtrlPressed) m.add("ctrl")
            if (e.isAltPressed) m.add("alt")
            if (e.isShiftPressed) m.add("shift")
            if (e.isMetaPressed) m.add("win")
            return m
        }

        /** Whether a key's character (KeyEvent.getUnicodeChar) can be typed:
         *  not 0 (none), and not a dead key, whose accent comes with
         *  KeyCharacterMap.COMBINING_ACCENT, the sign bit, set (a negative
         *  number, which Character.toChars throws on). */
        fun printable(c: Int) = c > 0 && Character.isValidCodePoint(c)

        /** What a dead key's accent types on its own (before a space, or a
         *  letter it does not go on). Android names three of its accents by
         *  look-alikes of ^ ` ~, which are what people mean by them. */
        fun accentAlone(accent: Int): String = chars(
            when (accent) {
                0x02C6 -> '^'.code
                0x02CB -> '`'.code
                0x02DC -> '~'.code
                else -> accent
            }
        )

        /** What a key typing [c] types after a dead key's [accent], where
         *  [composed] is what KeyCharacterMap.getDeadChar makes of the two:
         *  the accented letter; the accent alone, for a space or the accent
         *  again (getDeadChar gives the accent back); or, when the two do not
         *  go together (0), the accent alone and then c, as Windows does. */
        fun afterAccent(accent: Int, c: Int, composed: Int): String = when (composed) {
            0 -> accentAlone(accent) + chars(c)
            accent -> accentAlone(accent)
            else -> chars(composed)
        }

        private fun chars(c: Int) = String(Character.toChars(c))

        /** The PC key that text the phone's keyboard typed stands for when a
         *  sticky modifier is on (Ctrl and then "c" is Ctrl+C): one letter or
         *  digit (lower case), one of the punctuation keys the PC knows by
         *  name, a space, Enter or Tab; a keyboard that adds a space after a
         *  letter ("c ") still counts. Null for anything else: a Chinese
         *  character, a word, a symbol typed with Shift. */
        fun comboKey(s: String): String? {
            when (s) {
                " " -> return "space"
                "\n" -> return "enter"
                "\t" -> return "tab"
            }
            val t = s.trimEnd(' ')
            if (t.length != 1) return null
            return when (t[0]) {
                in 'a'..'z', in '0'..'9', in PC_PUNCTUATION -> t
                in 'A'..'Z' -> t.lowercase(Locale.ROOT)
                else -> null
            }
        }

        /** The punctuation keys the PC presses by name (vkOf in internal/win/input.go). */
        private const val PC_PUNCTUATION = "/.,-=;'[]\\`"
    }
}
