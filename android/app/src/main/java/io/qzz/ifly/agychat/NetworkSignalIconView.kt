package io.qzz.ifly.agychat

import android.animation.ValueAnimator
import android.content.Context
import android.graphics.Canvas
import android.graphics.Paint
import android.graphics.RectF
import android.graphics.Typeface
import android.util.AttributeSet
import android.view.View
import android.view.animation.LinearInterpolator
import androidx.core.content.ContextCompat

enum class NetworkSignalState {
    ONLINE_STRONG,
    ONLINE_MEDIUM,
    ONLINE_WEAK,
    RECONNECTING,
    OFFLINE,
    ERROR
}

/**
 * Minimal Apple/iOS-inspired 4-bar cellular signal icon with optional tiny channel badge:
 * - RELAY (default): no badge (cleanest)
 * - TSNET: "TS" badge
 * - DIRECT: "LAN" badge
 *
 * Visually encodes signal strength (4/2/1 active bars), reconnecting wave animation,
 * offline slash, and red error exclamation.
 */
class NetworkSignalIconView @JvmOverloads constructor(
    context: Context,
    attrs: AttributeSet? = null,
    defStyleAttr: Int = 0
) : View(context, attrs, defStyleAttr) {

    companion object {
        private val HEIGHT_FRACTIONS = floatArrayOf(0.32f, 0.54f, 0.76f, 1.0f)
    }

    private var signalState: NetworkSignalState = NetworkSignalState.RECONNECTING
    private var channelBadge: String = ""
    private var wavePhase: Float = 0f

    private var pulseAnimator: ValueAnimator? = null

    private val barPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.FILL
    }
    private val slashPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.STROKE
        strokeCap = Paint.Cap.ROUND
    }
    private val badgeTextPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        typeface = Typeface.create(Typeface.SANS_SERIF, Typeface.BOLD)
        textAlign = Paint.Align.LEFT
    }
    private val errCirclePaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.FILL
    }
    private val errTextPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        color = android.graphics.Color.WHITE
        typeface = Typeface.create(Typeface.SANS_SERIF, Typeface.BOLD)
        textAlign = Paint.Align.CENTER
    }
    private val barRect = RectF()

    fun setNetworkState(state: NetworkSignalState, badge: String, accessibilityLabel: String) {
        val normBadge = badge.trim()
        val stateChanged = (signalState != state)
        val badgeChanged = (channelBadge != normBadge)
        signalState = state
        channelBadge = normBadge
        contentDescription = accessibilityLabel
        if (stateChanged) {
            updateAnimator()
        }
        if (stateChanged || badgeChanged) {
            invalidate()
        }
    }

    private fun updateAnimator() {
        val shouldAnimate = signalState == NetworkSignalState.RECONNECTING &&
            isAttachedToWindow &&
            isShown &&
            windowVisibility == VISIBLE
        if (shouldAnimate) {
            if (pulseAnimator == null) {
                pulseAnimator = ValueAnimator.ofFloat(0f, 4f).apply {
                    duration = 1200L
                    repeatCount = ValueAnimator.INFINITE
                    repeatMode = ValueAnimator.RESTART
                    interpolator = LinearInterpolator()
                    addUpdateListener { anim ->
                        wavePhase = anim.animatedValue as Float
                        invalidate()
                    }
                    start()
                }
            }
        } else {
            pulseAnimator?.removeAllUpdateListeners()
            pulseAnimator?.cancel()
            pulseAnimator = null
            wavePhase = 0f
        }
    }

    override fun onAttachedToWindow() {
        super.onAttachedToWindow()
        updateAnimator()
    }

    override fun onDetachedFromWindow() {
        pulseAnimator?.removeAllUpdateListeners()
        pulseAnimator?.cancel()
        pulseAnimator = null
        wavePhase = 0f
        super.onDetachedFromWindow()
    }

    override fun onVisibilityChanged(changedView: View, visibility: Int) {
        super.onVisibilityChanged(changedView, visibility)
        updateAnimator()
    }

    override fun onWindowVisibilityChanged(visibility: Int) {
        super.onWindowVisibilityChanged(visibility)
        updateAnimator()
    }

    override fun onDraw(canvas: Canvas) {
        super.onDraw(canvas)
        val dp = resources.displayMetrics.density
        val availW = (width - paddingLeft - paddingRight).toFloat().coerceAtLeast(1f)
        val availH = (height - paddingTop - paddingBottom).toFloat().coerceAtLeast(1f)

        val contentLeft = paddingLeft.toFloat()
        val contentTop = paddingTop.toFloat()
        val contentBottom = contentTop + availH
        val contentRight = contentLeft + availW

        val greenColor = ContextCompat.getColor(context, R.color.status_green)
        val amberColor = ContextCompat.getColor(context, R.color.status_amber)
        val redColor = ContextCompat.getColor(context, R.color.status_red)
        val mutedColor = ContextCompat.getColor(context, R.color.text_muted)
        val inactiveColor = withAlpha(mutedColor, 68)

        val barCount = 4
        val gap = (2.2f * dp).coerceAtLeast(1.5f)
        val barAreaW = (availW * 0.88f).coerceAtLeast(12f * dp)
        val barStartX = contentLeft + (availW - barAreaW) / 2f
        val barWidth = ((barAreaW - gap * (barCount - 1)) / barCount).coerceAtLeast(2.2f * dp)
        val corner = barWidth * 0.45f
        val maxBarH = (availH * 0.72f).coerceAtLeast(8f * dp)
        val baseY = contentBottom - (1.5f * dp)

        val activeBars: Int
        val activeColor: Int
        when (signalState) {
            NetworkSignalState.ONLINE_STRONG -> {
                activeBars = 4
                activeColor = greenColor
            }
            NetworkSignalState.ONLINE_MEDIUM -> {
                activeBars = 2
                activeColor = amberColor
            }
            NetworkSignalState.ONLINE_WEAK -> {
                activeBars = 1
                activeColor = amberColor
            }
            NetworkSignalState.RECONNECTING -> {
                activeBars = 0
                activeColor = amberColor
            }
            NetworkSignalState.OFFLINE -> {
                activeBars = 0
                activeColor = mutedColor
            }
            NetworkSignalState.ERROR -> {
                activeBars = 4
                activeColor = withAlpha(redColor, 195)
            }
        }

        for (i in 0 until barCount) {
            val h = maxBarH * HEIGHT_FRACTIONS[i]
            val left = barStartX + i * (barWidth + gap)
            barRect.set(left, baseY - h, left + barWidth, baseY)
            barPaint.color = when {
                signalState == NetworkSignalState.RECONNECTING -> {
                    val dist = kotlin.math.abs(((wavePhase - i + 4f) % 4f).let { if (it > 2f) 4f - it else it })
                    val intensity = (1f - dist / 1.8f).coerceIn(0f, 1f)
                    val alpha = (68 + (intensity * 187f)).toInt().coerceIn(68, 255)
                    withAlpha(amberColor, alpha)
                }
                i < activeBars -> activeColor
                else -> inactiveColor
            }
            canvas.drawRoundRect(barRect, corner, corner, barPaint)
        }

        // Tiny channel badge ("TS" / "LAN") positioned cleanly in the upper-left empty space above short bars
        if (channelBadge.isNotEmpty()) {
            badgeTextPaint.textSize = (7.2f * dp)
            badgeTextPaint.color = when (signalState) {
                NetworkSignalState.ONLINE_STRONG -> greenColor
                NetworkSignalState.ONLINE_MEDIUM, NetworkSignalState.ONLINE_WEAK, NetworkSignalState.RECONNECTING -> amberColor
                NetworkSignalState.ERROR -> redColor
                NetworkSignalState.OFFLINE -> mutedColor
            }
            val fm = badgeTextPaint.fontMetrics
            val textY = contentTop - fm.ascent + (0.5f * dp)
            canvas.drawText(channelBadge, barStartX - (0.5f * dp), textY, badgeTextPaint)
        }

        // Offline diagonal slash
        if (signalState == NetworkSignalState.OFFLINE) {
            slashPaint.color = mutedColor
            slashPaint.strokeWidth = (1.6f * dp)
            val x1 = barStartX + (1f * dp)
            val y1 = baseY - maxBarH * 0.92f
            val x2 = barStartX + barAreaW - (1f * dp)
            val y2 = baseY - (0.5f * dp)
            canvas.drawLine(x1, y1, x2, y2, slashPaint)
        }

        // Error red exclamation badge on bottom-right / top-right
        if (signalState == NetworkSignalState.ERROR) {
            val r = (4.8f * dp)
            val cx = (contentRight - r - 0.5f * dp).coerceAtLeast(contentLeft + r)
            val cy = (contentTop + r + 0.5f * dp).coerceAtMost(contentBottom - r)
            errCirclePaint.color = redColor
            canvas.drawCircle(cx, cy, r, errCirclePaint)
            errTextPaint.textSize = (7.2f * dp)
            val fm = errTextPaint.fontMetrics
            val baseline = cy - (fm.ascent + fm.descent) / 2f
            canvas.drawText("!", cx, baseline, errTextPaint)
        }
    }

    private fun withAlpha(color: Int, alpha: Int): Int {
        return (color and 0x00FFFFFF) or ((alpha.coerceIn(0, 255)) shl 24)
    }
}
