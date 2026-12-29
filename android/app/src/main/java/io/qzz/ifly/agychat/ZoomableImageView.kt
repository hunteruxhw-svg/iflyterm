package io.qzz.ifly.agychat

import android.animation.ValueAnimator
import android.content.Context
import android.graphics.Matrix
import android.graphics.RectF
import android.graphics.drawable.Drawable
import android.util.AttributeSet
import android.view.GestureDetector
import android.view.MotionEvent
import android.view.ScaleGestureDetector
import android.view.animation.DecelerateInterpolator
import android.widget.OverScroller
import androidx.appcompat.widget.AppCompatImageView
import kotlin.math.abs
import kotlin.math.max
import kotlin.math.min
import kotlin.math.roundToInt

/**
 * Lightweight gesture-driven image viewer supporting:
 * - Pinch-to-zoom with simultaneous two-finger pan and elastic bounce-back below 1x
 * - Double-tap smooth zoom in (anchored at tap point, tall-screenshot aware) and reset
 * - Single-finger pan and inertial fling while zoomed in, strictly clamped to image bounds
 */
class ZoomableImageView @JvmOverloads constructor(
    context: Context,
    attrs: AttributeSet? = null,
    defStyleAttr: Int = 0
) : AppCompatImageView(context, attrs, defStyleAttr) {

    companion object {
        private const val MIN_SCALE = 1.0f
        private const val MIN_ELASTIC_SCALE = 0.85f
        private const val DEFAULT_MAX_SCALE = 6.0f
        private const val HARD_MAX_SCALE = 12.0f
        private const val DOUBLE_TAP_RESET_THRESHOLD = 1.5f
        private const val DOUBLE_TAP_DEFAULT_SCALE = 2.5f
        private const val DOUBLE_TAP_MAX_SCALE = 4.5f
        private const val ZOOM_ANIM_DURATION_MS = 220L
    }

    var onScaleChanged: ((Float) -> Unit)? = null

    private val baseMatrix = Matrix()
    private val suppMatrix = Matrix()
    private val drawMatrix = Matrix()
    private val matrixValues = FloatArray(9)
    private val displayRect = RectF()

    private var baseScale = 1f
    private var maxScale = DEFAULT_MAX_SCALE
    private var doubleTapScale = DOUBLE_TAP_DEFAULT_SCALE
    private var lastReportedScale = -1f
    private var lastFocusX = 0f
    private var lastFocusY = 0f
    private var lastTouchX = 0f
    private var lastTouchY = 0f
    private var activePointerId = MotionEvent.INVALID_POINTER_ID
    private var allowEdgeHandoffLeft = false
    private var allowEdgeHandoffRight = false
    private var activeScaleGesture = false
    private var suppressScrollUntilUp = false

    private var zoomAnimator: ValueAnimator? = null
    private val scroller = OverScroller(context)
    private var lastFlingX = 0
    private var lastFlingY = 0
    private var flingRunning = false

    private val flingRunnable = object : Runnable {
        override fun run() {
            if (!flingRunning) return
            if (scroller.computeScrollOffset()) {
                val curX = scroller.currX
                val curY = scroller.currY
                val dx = (lastFlingX - curX).toFloat()
                val dy = (lastFlingY - curY).toFloat()
                lastFlingX = curX
                lastFlingY = curY
                if (dx != 0f || dy != 0f) {
                    suppMatrix.postTranslate(dx, dy)
                    clampSuppMatrix(centerOnly = false)
                    applyMatrix()
                }
                postOnAnimation(this)
            } else {
                flingRunning = false
            }
        }
    }

    private val scaleDetector = ScaleGestureDetector(
        context,
        object : ScaleGestureDetector.SimpleOnScaleGestureListener() {
            override fun onScaleBegin(detector: ScaleGestureDetector): Boolean {
                cancelAnimations()
                activeScaleGesture = true
                suppressScrollUntilUp = true
                lastFocusX = detector.focusX
                lastFocusY = detector.focusY
                return true
            }

            override fun onScale(detector: ScaleGestureDetector): Boolean {
                val rawFactor = detector.scaleFactor
                if (!rawFactor.isFinite() || rawFactor <= 0f) return false
                val cur = currentScale()
                val target = (cur * rawFactor).coerceIn(MIN_ELASTIC_SCALE, maxScale)
                val factor = target / cur
                val fx = detector.focusX - paddingLeft
                val fy = detector.focusY - paddingTop

                val panDx = detector.focusX - lastFocusX
                val panDy = detector.focusY - lastFocusY
                if (panDx.isFinite() && panDy.isFinite()) {
                    suppMatrix.postTranslate(panDx, panDy)
                }
                suppMatrix.postScale(factor, factor, fx, fy)
                lastFocusX = detector.focusX
                lastFocusY = detector.focusY

                clampSuppMatrix(centerOnly = target < MIN_SCALE)
                applyMatrix()
                return true
            }

            override fun onScaleEnd(detector: ScaleGestureDetector) {
                activeScaleGesture = false
            }
        }
    )

    private val gestureDetector = GestureDetector(
        context,
        object : GestureDetector.SimpleOnGestureListener() {
            override fun onDown(e: MotionEvent): Boolean {
                stopFling()
                return true
            }

            override fun onDoubleTap(e: MotionEvent): Boolean {
                if (drawable == null || contentWidth() <= 0f || contentHeight() <= 0f) return false
                cancelAnimations()
                suppressScrollUntilUp = true
                val cur = currentScale()
                val fx = e.x - paddingLeft
                val fy = e.y - paddingTop
                if (cur >= DOUBLE_TAP_RESET_THRESHOLD) {
                    animateToReset()
                } else {
                    animateScaleTo(doubleTapScale, fx, fy)
                }
                return true
            }

            override fun onScroll(
                e1: MotionEvent?,
                e2: MotionEvent,
                distanceX: Float,
                distanceY: Float
            ): Boolean {
                if (activeScaleGesture || suppressScrollUntilUp || scaleDetector.isInProgress || e2.pointerCount > 1) {
                    return false
                }
                if (currentScale() <= MIN_SCALE + 0.01f) return false
                suppMatrix.postTranslate(-distanceX, -distanceY)
                clampSuppMatrix(centerOnly = false)
                applyMatrix()
                if (computeDisplayRect()) {
                    val vw = contentWidth()
                    if (displayRect.width() > vw + 0.5f) {
                        if (displayRect.left < -1f) allowEdgeHandoffLeft = false
                        if (displayRect.right > vw + 1f) allowEdgeHandoffRight = false
                    }
                }
                return true
            }

            override fun onFling(
                e1: MotionEvent?,
                e2: MotionEvent,
                velocityX: Float,
                velocityY: Float
            ): Boolean {
                if (activeScaleGesture || suppressScrollUntilUp || scaleDetector.isInProgress) return false
                if (currentScale() <= MIN_SCALE + 0.01f) return false
                startFling(velocityX, velocityY)
                return true
            }
        }
    )

    init {
        super.setScaleType(ScaleType.MATRIX)
        scaleDetector.isQuickScaleEnabled = false
        isClickable = true
        isFocusable = true
    }

    override fun setScaleType(scaleType: ScaleType?) {
        // Keep internal MATRIX control so zoom & pan gestures always behave consistently.
        super.setScaleType(ScaleType.MATRIX)
    }

    override fun setImageDrawable(drawable: Drawable?) {
        super.setImageDrawable(drawable)
        configureBaseMatrix()
    }

    override fun performClick(): Boolean {
        return super.performClick()
    }

    override fun onSizeChanged(w: Int, h: Int, oldw: Int, oldh: Int) {
        super.onSizeChanged(w, h, oldw, oldh)
        configureBaseMatrix()
    }

    override fun onDetachedFromWindow() {
        cancelAnimations()
        super.onDetachedFromWindow()
    }

    fun resetZoom() {
        cancelAnimations()
        suppMatrix.reset()
        applyMatrix()
    }

    fun currentScale(): Float {
        suppMatrix.getValues(matrixValues)
        val s = matrixValues[Matrix.MSCALE_X]
        return if (s.isFinite() && s > 0f) s else 1f
    }

    override fun canScrollHorizontally(direction: Int): Boolean {
        if (drawable == null || currentScale() <= MIN_SCALE + 0.01f) return false
        if (!computeDisplayRect()) return false
        val vw = contentWidth()
        if (displayRect.width() <= vw + 0.5f) return false
        return if (direction < 0) {
            displayRect.left < -1f
        } else {
            displayRect.right > vw + 1f
        }
    }

    override fun onTouchEvent(event: MotionEvent): Boolean {
        if (drawable == null) return super.onTouchEvent(event)

        val action = event.actionMasked
        var dx = 0f
        var dy = 0f

        when (action) {
            MotionEvent.ACTION_DOWN -> {
                // Cancel any in-flight zoom/fling animation before GestureDetector dispatches onDoubleTap.
                cancelAnimations()
                suppressScrollUntilUp = false
                activePointerId = event.getPointerId(0)
                lastTouchX = event.x
                lastTouchY = event.y
                if (currentScale() > MIN_SCALE + 0.01f && computeDisplayRect()) {
                    val vw = contentWidth()
                    allowEdgeHandoffLeft = displayRect.width() <= vw + 0.5f || displayRect.left >= -1f
                    allowEdgeHandoffRight = displayRect.width() <= vw + 0.5f || displayRect.right <= vw + 1f
                } else {
                    allowEdgeHandoffLeft = true
                    allowEdgeHandoffRight = true
                }
            }
            MotionEvent.ACTION_POINTER_DOWN -> {
                allowEdgeHandoffLeft = false
                allowEdgeHandoffRight = false
            }
            MotionEvent.ACTION_MOVE -> {
                val pIdx = event.findPointerIndex(activePointerId)
                if (pIdx >= 0) {
                    val x = event.getX(pIdx)
                    val y = event.getY(pIdx)
                    dx = x - lastTouchX
                    dy = y - lastTouchY
                    lastTouchX = x
                    lastTouchY = y
                }
            }
            MotionEvent.ACTION_POINTER_UP -> {
                val liftedIdx = event.actionIndex
                if (event.getPointerId(liftedIdx) == activePointerId) {
                    val newIdx = if (liftedIdx == 0) 1 else 0
                    if (newIdx < event.pointerCount) {
                        activePointerId = event.getPointerId(newIdx)
                        lastTouchX = event.getX(newIdx)
                        lastTouchY = event.getY(newIdx)
                    } else {
                        activePointerId = MotionEvent.INVALID_POINTER_ID
                    }
                }
            }
        }

        // Check edge-handoff BEFORE gestureDetector.onScroll runs, and only allow handoff
        // when the gesture started already at the edge (prevents abrupt mid-pan page jumps).
        val preZoomed = currentScale() > MIN_SCALE + 0.01f
        val shouldHandoffToPager = preZoomed &&
            !activeScaleGesture &&
            !scaleDetector.isInProgress &&
            !suppressScrollUntilUp &&
            event.pointerCount == 1 &&
            action == MotionEvent.ACTION_MOVE &&
            abs(dx) > abs(dy) * 1.15f &&
            ((dx > 0f && allowEdgeHandoffLeft) || (dx < 0f && allowEdgeHandoffRight))

        scaleDetector.onTouchEvent(event)
        if (!shouldHandoffToPager) {
            gestureDetector.onTouchEvent(event)
        }

        if (action == MotionEvent.ACTION_UP || action == MotionEvent.ACTION_CANCEL) {
            activeScaleGesture = false
            suppressScrollUntilUp = false
            activePointerId = MotionEvent.INVALID_POINTER_ID
            allowEdgeHandoffLeft = false
            allowEdgeHandoffRight = false
            val cur = currentScale()
            if (cur < MIN_SCALE) {
                animateToReset()
            } else {
                clampSuppMatrix(centerOnly = false)
                applyMatrix()
            }
            parent?.requestDisallowInterceptTouchEvent(false)
            return true
        }

        val zoomed = currentScale() > MIN_SCALE + 0.01f
        val disallowParent = when {
            activeScaleGesture || scaleDetector.isInProgress || event.pointerCount > 1 || suppressScrollUntilUp -> true
            !zoomed -> false
            shouldHandoffToPager -> false
            else -> true
        }
        parent?.requestDisallowInterceptTouchEvent(disallowParent)
        return true
    }

    private fun contentWidth(): Float = (width - paddingLeft - paddingRight).coerceAtLeast(0).toFloat()
    private fun contentHeight(): Float = (height - paddingTop - paddingBottom).coerceAtLeast(0).toFloat()

    private fun configureBaseMatrix() {
        cancelAnimations()
        val d = drawable
        val vw = contentWidth()
        val vh = contentHeight()
        if (d == null || vw <= 0f || vh <= 0f) return
        val dw = d.intrinsicWidth.toFloat()
        val dh = d.intrinsicHeight.toFloat()
        if (dw <= 0f || dh <= 0f) return

        baseMatrix.reset()
        baseScale = min(vw / dw, vh / dh)
        val dx = (vw - dw * baseScale) * 0.5f
        val dy = (vh - dh * baseScale) * 0.5f
        baseMatrix.postScale(baseScale, baseScale)
        baseMatrix.postTranslate(dx, dy)

        // Allow tall screenshots to comfortably fill width on double-tap and zoom deeply into text.
        val fillWidthScale = (vw / (dw * baseScale)).coerceAtLeast(1f)
        maxScale = max(DEFAULT_MAX_SCALE, fillWidthScale * 2.5f).coerceAtMost(HARD_MAX_SCALE)
        doubleTapScale = max(DOUBLE_TAP_DEFAULT_SCALE, fillWidthScale)
            .coerceAtMost(min(DOUBLE_TAP_MAX_SCALE, maxScale))

        suppMatrix.reset()
        lastReportedScale = -1f
        applyMatrix()
    }

    private fun computeDisplayRect(): Boolean {
        val d = drawable ?: return false
        val dw = d.intrinsicWidth.toFloat()
        val dh = d.intrinsicHeight.toFloat()
        if (dw <= 0f || dh <= 0f) return false
        drawMatrix.set(baseMatrix)
        drawMatrix.postConcat(suppMatrix)
        displayRect.set(0f, 0f, dw, dh)
        drawMatrix.mapRect(displayRect)
        return true
    }

    private fun clampSuppMatrix(centerOnly: Boolean) {
        if (!computeDisplayRect()) return
        val vw = contentWidth()
        val vh = contentHeight()
        if (vw <= 0f || vh <= 0f) return

        val deltaX = when {
            centerOnly || displayRect.width() <= vw -> (vw - displayRect.width()) * 0.5f - displayRect.left
            displayRect.left > 0f -> -displayRect.left
            displayRect.right < vw -> vw - displayRect.right
            else -> 0f
        }
        val deltaY = when {
            centerOnly || displayRect.height() <= vh -> (vh - displayRect.height()) * 0.5f - displayRect.top
            displayRect.top > 0f -> -displayRect.top
            displayRect.bottom < vh -> vh - displayRect.bottom
            else -> 0f
        }
        if (deltaX != 0f || deltaY != 0f) {
            suppMatrix.postTranslate(deltaX, deltaY)
        }
    }

    private fun applyMatrix() {
        drawMatrix.set(baseMatrix)
        drawMatrix.postConcat(suppMatrix)
        imageMatrix = drawMatrix
        val s = currentScale()
        val atBaseline = abs(s - MIN_SCALE) < 0.005f
        val wasAtBaseline = abs(lastReportedScale - MIN_SCALE) < 0.005f
        if (abs(s - lastReportedScale) >= 0.02f || (atBaseline && !wasAtBaseline)) {
            lastReportedScale = s
            onScaleChanged?.invoke(s)
        }
    }

    private fun animateScaleTo(targetScale: Float, focusX: Float, focusY: Float) {
        val startScale = currentScale()
        val clampedTarget = targetScale.coerceIn(MIN_SCALE, maxScale)
        if (abs(clampedTarget - startScale) < 0.01f) return

        zoomAnimator?.cancel()
        var prevScale = startScale
        zoomAnimator = ValueAnimator.ofFloat(startScale, clampedTarget).apply {
            duration = ZOOM_ANIM_DURATION_MS
            interpolator = DecelerateInterpolator()
            addUpdateListener { anim ->
                val nextScale = anim.animatedValue as Float
                val factor = nextScale / prevScale
                prevScale = nextScale
                suppMatrix.postScale(factor, factor, focusX, focusY)
                clampSuppMatrix(centerOnly = false)
                applyMatrix()
            }
            start()
        }
    }

    private fun animateToReset() {
        suppMatrix.getValues(matrixValues)
        val startScale = matrixValues[Matrix.MSCALE_X]
        val startTx = matrixValues[Matrix.MTRANS_X]
        val startTy = matrixValues[Matrix.MTRANS_Y]
        if (abs(startScale - MIN_SCALE) < 0.01f && abs(startTx) < 0.5f && abs(startTy) < 0.5f) {
            suppMatrix.reset()
            applyMatrix()
            return
        }

        zoomAnimator?.cancel()
        zoomAnimator = ValueAnimator.ofFloat(0f, 1f).apply {
            duration = ZOOM_ANIM_DURATION_MS
            interpolator = DecelerateInterpolator()
            addUpdateListener { anim ->
                val t = anim.animatedFraction
                val s = startScale + (MIN_SCALE - startScale) * t
                val tx = startTx * (1f - t)
                val ty = startTy * (1f - t)
                suppMatrix.reset()
                suppMatrix.postScale(s, s)
                suppMatrix.postTranslate(tx, ty)
                applyMatrix()
            }
            start()
        }
    }

    private fun startFling(velocityX: Float, velocityY: Float) {
        if (!computeDisplayRect()) return
        val vw = contentWidth()
        val vh = contentHeight()
        if (vw <= 0f || vh <= 0f) return

        val maxX = max(0f, displayRect.width() - vw).roundToInt()
        val maxY = max(0f, displayRect.height() - vh).roundToInt()
        if (maxX == 0 && maxY == 0) return
        val startX = (-displayRect.left).roundToInt().coerceIn(0, maxX)
        val startY = (-displayRect.top).roundToInt().coerceIn(0, maxY)
        val vx = if (maxX > 0) (-velocityX).roundToInt() else 0
        val vy = if (maxY > 0) (-velocityY).roundToInt() else 0

        stopFling()
        lastFlingX = startX
        lastFlingY = startY
        scroller.fling(
            startX,
            startY,
            vx,
            vy,
            0,
            maxX,
            0,
            maxY
        )
        flingRunning = true
        postOnAnimation(flingRunnable)
    }

    private fun stopFling() {
        if (flingRunning) {
            flingRunning = false
            removeCallbacks(flingRunnable)
        }
        if (!scroller.isFinished) {
            scroller.forceFinished(true)
        }
    }

    private fun cancelAnimations() {
        zoomAnimator?.cancel()
        zoomAnimator = null
        stopFling()
    }
}
