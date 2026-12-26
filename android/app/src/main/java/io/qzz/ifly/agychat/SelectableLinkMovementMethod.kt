package io.qzz.ifly.agychat

import android.text.Spannable
import android.text.SpannableString
import android.text.method.ArrowKeyMovementMethod
import android.text.style.ClickableSpan
import android.text.style.URLSpan
import android.view.MotionEvent
import android.view.ViewConfiguration
import android.widget.TextView
import kotlin.math.abs

/**
 * Allows BOTH single-tap clickable Markdown / URL links AND long-press text selection/copying
 * on the same TextView (avoiding Android's default textIsSelectable swallowing link taps).
 */
class SelectableLinkMovementMethod : ArrowKeyMovementMethod() {
    private var downX = 0f
    private var downY = 0f
    private var downTime = 0L

    override fun onTouchEvent(widget: TextView, buffer: Spannable, event: MotionEvent): Boolean {
        when (event.actionMasked) {
            MotionEvent.ACTION_DOWN -> {
                downX = event.x
                downY = event.y
                downTime = event.eventTime
            }
            MotionEvent.ACTION_UP -> {
                val slop = ViewConfiguration.get(widget.context).scaledTouchSlop
                val elapsed = event.eventTime - downTime
                val isTap = elapsed < 450L &&
                    abs(event.x - downX) <= slop &&
                    abs(event.y - downY) <= slop
                if (isTap) {
                    val x = (event.x - widget.totalPaddingLeft + widget.scrollX).toInt()
                    val y = (event.y - widget.totalPaddingTop + widget.scrollY).toInt()
                    val layout = widget.layout
                    if (layout != null && y >= 0 && y <= layout.height) {
                        val line = layout.getLineForVertical(y)
                        if (x >= 0 && x <= layout.getLineRight(line) + 16f) {
                            val off = layout.getOffsetForHorizontal(line, x.toFloat())
                            val links = buffer.getSpans(off, off, ClickableSpan::class.java)
                            if (links.isNotEmpty()) {
                                links[0].onClick(widget)
                                return true
                            }
                        }
                    }
                }
            }
        }
        return super.onTouchEvent(widget, buffer, event)
    }

    companion object {
        private val bareUrlRe = Regex("""https?://[^\s<>()\[\]"'`,;。，）]+""")

        /**
         * Also turns plain bare http(s):// URLs inside Markdown text into clickable spans
         * without touching URLs already wrapped by Markwon.
         */
        fun applyTo(tv: TextView, onUrlTap: ((String) -> Unit)? = null) {
            val text = tv.text
            if (text is Spannable) {
                linkifyBareUrls(text, onUrlTap)
            } else if (text != null && bareUrlRe.containsMatchIn(text)) {
                val sp = SpannableString(text)
                linkifyBareUrls(sp, onUrlTap)
                tv.text = sp
            }
            // Work around Android RecyclerView bug where recycled TextViews lose selection action mode.
            tv.setTextIsSelectable(false)
            tv.setTextIsSelectable(true)
            tv.linksClickable = true
            tv.movementMethod = SelectableLinkMovementMethod()
        }

        fun ensureSelectable(tv: TextView) {
            tv.setTextIsSelectable(false)
            tv.setTextIsSelectable(true)
        }

        private fun linkifyBareUrls(sp: Spannable, onUrlTap: ((String) -> Unit)?) {
            for (m in bareUrlRe.findAll(sp)) {
                val start = m.range.first
                val end = m.range.last + 1
                val existing = sp.getSpans(start, end, ClickableSpan::class.java)
                if (existing.isNotEmpty()) continue
                val url = m.value.trimEnd('.', ',', ';', ')', ']', '。', '，')
                val adjEnd = start + url.length
                val span: ClickableSpan = if (onUrlTap != null) {
                    object : ClickableSpan() {
                        override fun onClick(widget: android.view.View) {
                            onUrlTap(url)
                        }
                    }
                } else {
                    URLSpan(url)
                }
                sp.setSpan(span, start, adjEnd, Spannable.SPAN_EXCLUSIVE_EXCLUSIVE)
            }
        }
    }
}
