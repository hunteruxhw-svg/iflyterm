package io.qzz.ifly.agychat

import android.animation.ValueAnimator
import android.content.Context
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.Matrix
import android.graphics.Paint
import android.graphics.RectF
import android.graphics.SweepGradient
import android.os.Build
import android.os.SystemClock
import android.provider.Settings
import android.util.AttributeSet
import android.view.View
import android.view.animation.LinearInterpolator
import androidx.appcompat.widget.AppCompatTextView
import androidx.core.content.ContextCompat
import androidx.core.graphics.ColorUtils
import kotlin.math.PI
import kotlin.math.sin

private const val ORBIT_PERIOD_MS = 2000L
private const val PULSE_PERIOD_MS = 1800L

internal fun areSystemAnimatorsEnabled(context: Context): Boolean {
    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
        return ValueAnimator.areAnimatorsEnabled()
    }
    return runCatching {
        Settings.Global.getFloat(context.contentResolver, Settings.Global.ANIMATOR_DURATION_SCALE, 1f) > 0f
    }.getOrDefault(true)
}

/**
 * Native Border-Orbit running badge (Scheme D):
 * - When [runningOrbit] is false: renders the exact static rounded badge (6dp corner, bg_badge).
 * - When [runningOrbit] is true: renders a pill container with a smooth SweepGradient light
 *   orbiting along the 1.5dp border and a subtle breathing dot to the left of static crisp text.
 * - Synchronized across sibling rows via [SystemClock.uptimeMillis] (no phase jump on DiffUtil rebind).
 * - Automatically pauses on detach / off-screen / background via [onVisibilityAggregated] (zero leak/drain).
 */
class RunningOrbitBadgeView @JvmOverloads constructor(
    context: Context,
    attrs: AttributeSet? = null,
    defStyleAttr: Int = android.R.attr.textViewStyle
) : AppCompatTextView(context, attrs, defStyleAttr) {

    private val dp = resources.displayMetrics.density
    private val normalCornerPx = 6f * dp
    private val strokePx = 1.5f * dp
    private val dotRadiusPx = 3f * dp
    private val dotGapPx = 5f * dp

    private val normalPadStart = (7f * dp).toInt()
    private val normalPadTop = (2f * dp).toInt()
    private val normalPadEnd = (7f * dp).toInt()
    private val normalPadBottom = (2f * dp).toInt()

    private val orbitPadStart = (8f * dp + dotRadiusPx * 2f + dotGapPx).toInt()
    private val orbitPadTop = (2.5f * dp).toInt()
    private val orbitPadEnd = (9f * dp).toInt()
    private val orbitPadBottom = (2.5f * dp).toInt()

    private val normalBgColor = ContextCompat.getColor(context, R.color.bg_badge)
    private val pillFillColor = ContextCompat.getColor(context, R.color.bg_card)

    private val fillPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.FILL
    }
    private val trackPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.STROKE
        strokeWidth = strokePx
    }
    private val orbitPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.STROKE
        strokeWidth = strokePx
        strokeCap = Paint.Cap.ROUND
    }
    private val dotPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.FILL
    }

    private val drawRect = RectF()
    private val shaderMatrix = Matrix()
    private var sweepShader: SweepGradient? = null
    private var shaderWidth = 0
    private var shaderHeight = 0
    private var shaderColor = 0

    private var runningOrbit = false
    private var accentColor = ContextCompat.getColor(context, R.color.accent_blue)
    private var aggregatedVisible = false
    private var animatorsEnabled = true
    private var animator: ValueAnimator? = null

    init {
        // Drawing our own background avoids overdraw and lets normal/orbit modes switch seamlessly.
        background = null
        setPadding(normalPadStart, normalPadTop, normalPadEnd, normalPadBottom)
    }

    fun setRunningOrbit(enabled: Boolean, color: Int = accentColor) {
        val stateChanged = (runningOrbit != enabled) || (enabled && accentColor != color)
        runningOrbit = enabled
        if (enabled) {
            accentColor = color
            if (paddingLeft != orbitPadStart || paddingTop != orbitPadTop ||
                paddingRight != orbitPadEnd || paddingBottom != orbitPadBottom
            ) {
                setPadding(orbitPadStart, orbitPadTop, orbitPadEnd, orbitPadBottom)
            }
            if (shaderColor != accentColor) {
                sweepShader = null
            }
            updateAnimatorState()
        } else {
            stopAnimation()
            if (paddingLeft != normalPadStart || paddingTop != normalPadTop ||
                paddingRight != normalPadEnd || paddingBottom != normalPadBottom
            ) {
                setPadding(normalPadStart, normalPadTop, normalPadEnd, normalPadBottom)
            }
        }
        if (stateChanged) {
            invalidate()
        }
    }

    fun stopAnimation() {
        animator?.let {
            it.removeAllUpdateListeners()
            it.cancel()
        }
        animator = null
    }

    private fun updateAnimatorState() {
        animatorsEnabled = areSystemAnimatorsEnabled(context)
        val shouldRun = runningOrbit && isAttachedToWindow && aggregatedVisible && animatorsEnabled
        if (!shouldRun) {
            stopAnimation()
            return
        }
        if (animator?.isRunning == true) return
        stopAnimation()
        animator = ValueAnimator.ofFloat(0f, 1f).apply {
            duration = ORBIT_PERIOD_MS
            repeatCount = ValueAnimator.INFINITE
            repeatMode = ValueAnimator.RESTART
            interpolator = LinearInterpolator()
            addUpdateListener { postInvalidateOnAnimation() }
            start()
        }
    }

    override fun onAttachedToWindow() {
        super.onAttachedToWindow()
        aggregatedVisible = isShown && windowVisibility == View.VISIBLE
        updateAnimatorState()
    }

    override fun onDetachedFromWindow() {
        aggregatedVisible = false
        stopAnimation()
        super.onDetachedFromWindow()
    }

    override fun onVisibilityAggregated(isVisible: Boolean) {
        super.onVisibilityAggregated(isVisible)
        aggregatedVisible = isVisible
        updateAnimatorState()
    }

    override fun onSizeChanged(w: Int, h: Int, oldw: Int, oldh: Int) {
        super.onSizeChanged(w, h, oldw, oldh)
        if (w != oldw || h != oldh) {
            sweepShader = null
        }
    }

    private fun ensureSweepShader(w: Int, h: Int): SweepGradient {
        val existing = sweepShader
        if (existing != null && shaderWidth == w && shaderHeight == h && shaderColor == accentColor) {
            return existing
        }
        val isLightCard = ColorUtils.calculateLuminance(pillFillColor) > 0.5
        val brightHead = ColorUtils.blendARGB(accentColor, Color.WHITE, if (isLightCard) 0.18f else 0.45f)
        val tailMid = ColorUtils.setAlphaComponent(accentColor, 0x7A)
        val colors = intArrayOf(
            Color.TRANSPARENT,
            Color.TRANSPARENT,
            tailMid,
            accentColor,
            brightHead,
            Color.TRANSPARENT
        )
        val positions = floatArrayOf(0f, 0.62f, 0.78f, 0.89f, 0.96f, 1f)
        return SweepGradient(w * 0.5f, h * 0.5f, colors, positions).also {
            sweepShader = it
            shaderWidth = w
            shaderHeight = h
            shaderColor = accentColor
        }
    }

    override fun onDraw(canvas: Canvas) {
        val w = width
        val h = height
        if (w > 0 && h > 0) {
            if (!runningOrbit) {
                drawRect.set(0f, 0f, w.toFloat(), h.toFloat())
                fillPaint.color = normalBgColor
                canvas.drawRoundRect(drawRect, normalCornerPx, normalCornerPx, fillPaint)
            } else {
                val inset = strokePx * 0.5f
                drawRect.set(inset, inset, w - inset, h - inset)
                val radius = drawRect.height() * 0.5f

                // 1. Clean inner pill fill so border orbit pops in both light & dark themes.
                fillPaint.color = pillFillColor
                canvas.drawRoundRect(drawRect, radius, radius, fillPaint)

                // 2. Subtle base track ring.
                trackPaint.color = ColorUtils.setAlphaComponent(accentColor, 0x48)
                canvas.drawRoundRect(drawRect, radius, radius, trackPaint)

                // 3. Rotating SweepGradient comet border (or calm static highlight if animations off).
                val animOn = animatorsEnabled
                val now = SystemClock.uptimeMillis()
                val angle = if (animOn) {
                    (now % ORBIT_PERIOD_MS).toFloat() / ORBIT_PERIOD_MS.toFloat() * 360f
                } else {
                    320f
                }
                val shader = ensureSweepShader(w, h)
                shaderMatrix.setRotate(angle, w * 0.5f, h * 0.5f)
                shader.setLocalMatrix(shaderMatrix)
                orbitPaint.shader = shader
                canvas.drawRoundRect(drawRect, radius, radius, orbitPaint)

                // 4. Breathing mini status dot to the left of the crisp static label.
                val breathAlpha = if (animOn) {
                    val phase = (now % ORBIT_PERIOD_MS).toDouble() / ORBIT_PERIOD_MS.toDouble() * 2.0 * PI
                    val wave = 0.5 + 0.5 * sin(phase)
                    (115 + (140 * wave)).toInt().coerceIn(0, 255)
                } else {
                    255
                }
                dotPaint.color = ColorUtils.setAlphaComponent(accentColor, breathAlpha)
                val dotCx = 8f * dp + dotRadiusPx
                val dotCy = h * 0.5f
                canvas.drawCircle(dotCx, dotCy, dotRadiusPx, dotPaint)
            }
        }
        super.onDraw(canvas)
    }
}

/**
 * Compact status dot with an optional soft radar pulse ring when a session is running.
 * Keeps the inner solid dot at 8dp while giving outer breathing room without clipping.
 */
class StatusDotView @JvmOverloads constructor(
    context: Context,
    attrs: AttributeSet? = null,
    defStyleAttr: Int = 0
) : View(context, attrs, defStyleAttr) {

    private val dp = resources.displayMetrics.density
    private val coreRadiusPx = 4f * dp
    private val ringStrokePx = 1.4f * dp

    private val corePaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.FILL
    }
    private val ringPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.STROKE
        strokeWidth = ringStrokePx
    }

    private var dotColor = ContextCompat.getColor(context, R.color.status_green)
    private var pulsing = false
    private var aggregatedVisible = false
    private var animatorsEnabled = true
    private var animator: ValueAnimator? = null

    fun setStatusDot(color: Int, pulsing: Boolean) {
        val changed = (dotColor != color) || (this.pulsing != pulsing)
        dotColor = color
        this.pulsing = pulsing
        if (pulsing) {
            updateAnimatorState()
        } else {
            stopAnimation()
        }
        if (changed) {
            invalidate()
        }
    }

    fun stopAnimation() {
        animator?.let {
            it.removeAllUpdateListeners()
            it.cancel()
        }
        animator = null
    }

    private fun updateAnimatorState() {
        animatorsEnabled = areSystemAnimatorsEnabled(context)
        val shouldRun = pulsing && isAttachedToWindow && aggregatedVisible && animatorsEnabled
        if (!shouldRun) {
            stopAnimation()
            return
        }
        if (animator?.isRunning == true) return
        stopAnimation()
        animator = ValueAnimator.ofFloat(0f, 1f).apply {
            duration = PULSE_PERIOD_MS
            repeatCount = ValueAnimator.INFINITE
            repeatMode = ValueAnimator.RESTART
            interpolator = LinearInterpolator()
            addUpdateListener { postInvalidateOnAnimation() }
            start()
        }
    }

    override fun onAttachedToWindow() {
        super.onAttachedToWindow()
        aggregatedVisible = isShown && windowVisibility == View.VISIBLE
        updateAnimatorState()
    }

    override fun onDetachedFromWindow() {
        aggregatedVisible = false
        stopAnimation()
        super.onDetachedFromWindow()
    }

    override fun onVisibilityAggregated(isVisible: Boolean) {
        super.onVisibilityAggregated(isVisible)
        aggregatedVisible = isVisible
        updateAnimatorState()
    }

    override fun onDraw(canvas: Canvas) {
        val w = width.toFloat()
        val h = height.toFloat()
        if (w <= 0f || h <= 0f) return
        val cx = w * 0.5f
        val cy = h * 0.5f
        val maxR = (minOf(w, h) * 0.5f) - ringStrokePx * 0.5f
        val innerR = minOf(coreRadiusPx, maxR)

        if (pulsing && maxR > innerR) {
            if (animatorsEnabled) {
                val t = (SystemClock.uptimeMillis() % PULSE_PERIOD_MS).toFloat() / PULSE_PERIOD_MS.toFloat()
                // Ease-out expand during first 78% of cycle, brief calm rest before next ripple.
                if (t < 0.78f) {
                    val p = t / 0.78f
                    val eased = 1f - (1f - p) * (1f - p)
                    val r = innerR + (maxR - innerR) * eased
                    val alpha = ((1f - eased) * 185f).toInt().coerceIn(0, 255)
                    ringPaint.color = ColorUtils.setAlphaComponent(dotColor, alpha)
                    canvas.drawCircle(cx, cy, r, ringPaint)
                }
            } else {
                ringPaint.color = ColorUtils.setAlphaComponent(dotColor, 95)
                canvas.drawCircle(cx, cy, (innerR + maxR) * 0.55f, ringPaint)
            }
        }

        corePaint.color = dotColor
        canvas.drawCircle(cx, cy, innerR, corePaint)
    }
}
