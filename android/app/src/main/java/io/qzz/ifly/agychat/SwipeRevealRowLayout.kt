package io.qzz.ifly.agychat

import android.animation.ValueAnimator
import android.content.Context
import android.util.AttributeSet
import android.view.MotionEvent
import android.view.VelocityTracker
import android.view.View
import android.view.ViewConfiguration
import android.view.animation.DecelerateInterpolator
import android.widget.FrameLayout
import kotlin.math.abs

/**
 * Lightweight right-swipe-to-reveal row container for history conversations.
 * Child 0: left-aligned action button (revealed as foreground slides right).
 * Child 1: foreground conversation card.
 *
 * Handles multi-touch active pointer tracking, SwipeRefreshLayout drag arbitration,
 * single-pass exact-height measurement for the action button, mid-animation tap settling,
 * and RecyclerView cache re-attachment synchronization.
 */
class SwipeRevealRowLayout @JvmOverloads constructor(
    context: Context,
    attrs: AttributeSet? = null,
    defStyleAttr: Int = 0
) : FrameLayout(context, attrs, defStyleAttr) {

    var swipeEnabled: Boolean = false
        set(value) {
            field = value
            if (!value) {
                forceReset(revealed = false, notifyOpen = false)
            }
        }

    var onSwipeStart: (() -> Unit)? = null
    var onOpenStateChanged: ((Boolean) -> Unit)? = null
    var onDraggingStateChanged: ((Boolean) -> Unit)? = null

    var isRevealed: Boolean = false
        private set

    var isDragging: Boolean = false
        private set

    private val touchSlop = ViewConfiguration.get(context).scaledTouchSlop
    private val dp = resources.displayMetrics.density
    private val revealWidthPx: Float = 92f * dp
    private val maxOverscrollPx: Float = 26f * dp
    private val flingThresholdPxPerSec: Float = 450f * dp

    private var currentOffset: Float = 0f
    private var activePointerId: Int = MotionEvent.INVALID_POINTER_ID
    private var downX: Float = 0f
    private var downY: Float = 0f
    private var startOffset: Float = 0f
    private var gestureDecided: Boolean = false
    private var gestureAborted: Boolean = false
    private var tappedForegroundWhileOpen: Boolean = false

    private var velocityTracker: VelocityTracker? = null
    private var snapAnimator: ValueAnimator? = null

    private fun actionView(): View? = if (childCount >= 2) getChildAt(0) else null
    private fun foregroundView(): View? = if (childCount >= 2) getChildAt(1) else null

    override fun onMeasure(widthMeasureSpec: Int, heightMeasureSpec: Int) {
        if (childCount < 2) {
            super.onMeasure(widthMeasureSpec, heightMeasureSpec)
            return
        }
        val act = getChildAt(0)
        val fg = getChildAt(1)

        // Single-pass measure: foreground card defines the row height; action pill matches it exactly.
        measureChildWithMargins(fg, widthMeasureSpec, 0, heightMeasureSpec, 0)
        val fgLp = fg.layoutParams as MarginLayoutParams
        val measuredW = fg.measuredWidth + fgLp.leftMargin + fgLp.rightMargin + paddingLeft + paddingRight
        val measuredH = fg.measuredHeight + fgLp.topMargin + fgLp.bottomMargin + paddingTop + paddingBottom

        val actLp = act.layoutParams as MarginLayoutParams
        val actWSpec = if (actLp.width >= 0) {
            MeasureSpec.makeMeasureSpec(actLp.width, MeasureSpec.EXACTLY)
        } else {
            MeasureSpec.makeMeasureSpec((82f * dp).toInt(), MeasureSpec.EXACTLY)
        }
        val actH = (fg.measuredHeight - actLp.topMargin - actLp.bottomMargin).coerceAtLeast(0)
        val actHSpec = MeasureSpec.makeMeasureSpec(actH, MeasureSpec.EXACTLY)
        act.measure(actWSpec, actHSpec)

        setMeasuredDimension(
            resolveSize(measuredW, widthMeasureSpec),
            resolveSize(measuredH, heightMeasureSpec)
        )
    }

    private fun setDraggingInternal(dragging: Boolean) {
        if (isDragging == dragging) return
        isDragging = dragging
        onDraggingStateChanged?.invoke(dragging)
    }

    fun setRevealedImmediate(revealed: Boolean) {
        if (isDragging) return
        snapAnimator?.cancel()
        snapAnimator = null
        isRevealed = revealed && swipeEnabled
        applyOffset(if (isRevealed) revealWidthPx else 0f)
    }

    private fun forceReset(revealed: Boolean, notifyOpen: Boolean) {
        snapAnimator?.cancel()
        snapAnimator = null
        val wasOpen = isRevealed
        setDraggingInternal(false)
        activePointerId = MotionEvent.INVALID_POINTER_ID
        gestureDecided = false
        gestureAborted = false
        tappedForegroundWhileOpen = false
        parent?.requestDisallowInterceptTouchEvent(false)
        recycleVelocityTracker()
        isRevealed = revealed && swipeEnabled
        applyOffset(if (isRevealed) revealWidthPx else 0f)
        if (notifyOpen && wasOpen != isRevealed) {
            onOpenStateChanged?.invoke(isRevealed)
        }
    }

    fun close(animate: Boolean = true) {
        if (!isRevealed && currentOffset <= 0.5f && !isDragging) return
        if (animate) {
            if (isDragging) {
                setDraggingInternal(false)
                parent?.requestDisallowInterceptTouchEvent(false)
                recycleVelocityTracker()
            }
            animateTo(open = false, notify = true)
        } else {
            forceReset(revealed = false, notifyOpen = true)
        }
    }

    private fun applyOffset(offsetPx: Float) {
        val clamped = offsetPx.coerceAtLeast(0f)
        currentOffset = clamped
        val fg = foregroundView()
        val act = actionView()
        fg?.translationX = clamped
        if (act != null) {
            if (!swipeEnabled || clamped <= 0.5f) {
                act.visibility = View.INVISIBLE
                act.alpha = 0f
            } else {
                val p = (clamped / revealWidthPx).coerceIn(0f, 1f)
                act.visibility = View.VISIBLE
                act.alpha = (0.35f + 0.65f * p).coerceIn(0f, 1f)
                val s = 0.86f + 0.14f * p
                act.scaleX = s
                act.scaleY = s
            }
        }
    }

    private fun animateTo(open: Boolean, notify: Boolean) {
        snapAnimator?.cancel()
        val targetOpen = open && swipeEnabled
        val target = if (targetOpen) revealWidthPx else 0f
        val changed = (isRevealed != targetOpen)
        isRevealed = targetOpen
        if (abs(currentOffset - target) <= 0.5f) {
            applyOffset(target)
            if (notify && changed) onOpenStateChanged?.invoke(isRevealed)
            return
        }
        snapAnimator = ValueAnimator.ofFloat(currentOffset, target).apply {
            duration = 180L
            interpolator = DecelerateInterpolator()
            addUpdateListener { anim ->
                applyOffset(anim.animatedValue as Float)
            }
            start()
        }
        if (notify && changed) {
            onOpenStateChanged?.invoke(isRevealed)
        }
    }

    override fun onInterceptTouchEvent(ev: MotionEvent): Boolean {
        if (!swipeEnabled || childCount < 2) return false
        when (ev.actionMasked) {
            MotionEvent.ACTION_DOWN -> {
                snapAnimator?.cancel()
                snapAnimator = null
                activePointerId = ev.getPointerId(0)
                downX = ev.x
                downY = ev.y
                startOffset = currentOffset
                setDraggingInternal(false)
                gestureDecided = false
                gestureAborted = false
                tappedForegroundWhileOpen = false
                recycleVelocityTracker()
                velocityTracker = VelocityTracker.obtain().also { it.addMovement(ev) }
                // Intercept touches on a shifted or mid-animation foreground card so tapping closes cleanly
                if ((isRevealed || currentOffset > 0.5f) && ev.x >= currentOffset) {
                    tappedForegroundWhileOpen = true
                    return true
                }
                return false
            }

            MotionEvent.ACTION_MOVE -> {
                velocityTracker?.addMovement(ev)
                if (isDragging) return true
                if (gestureDecided || gestureAborted) return false
                val idx = ev.findPointerIndex(activePointerId)
                if (idx < 0) return false
                val x = ev.getX(idx)
                val y = ev.getY(idx)
                val dx = x - downX
                val dy = y - downY
                if (abs(dx) > touchSlop || abs(dy) > touchSlop) {
                    val horizontal = abs(dx) > abs(dy) * 1.25f
                    val validDirection = if (isRevealed || currentOffset > 0.5f) dx != 0f else dx > touchSlop
                    gestureDecided = true
                    if (horizontal && validDirection) {
                        snapAnimator?.cancel()
                        snapAnimator = null
                        downX = x
                        startOffset = currentOffset
                        setDraggingInternal(true)
                        parent?.requestDisallowInterceptTouchEvent(true)
                        onSwipeStart?.invoke()
                        return true
                    }
                }
                return false
            }

            MotionEvent.ACTION_POINTER_UP -> {
                onSecondaryPointerUp(ev)
                return false
            }

            MotionEvent.ACTION_UP, MotionEvent.ACTION_CANCEL -> {
                setDraggingInternal(false)
                tappedForegroundWhileOpen = false
                activePointerId = MotionEvent.INVALID_POINTER_ID
                parent?.requestDisallowInterceptTouchEvent(false)
                recycleVelocityTracker()
                if (snapAnimator?.isRunning != true && currentOffset > 0.5f && currentOffset < revealWidthPx - 0.5f) {
                    animateTo(open = currentOffset >= revealWidthPx * 0.42f, notify = true)
                }
                return false
            }
        }
        return false
    }

    override fun onTouchEvent(ev: MotionEvent): Boolean {
        if (!swipeEnabled || childCount < 2) {
            if (isDragging || tappedForegroundWhileOpen) {
                forceReset(revealed = false, notifyOpen = false)
            }
            return super.onTouchEvent(ev)
        }
        if (velocityTracker == null) {
            velocityTracker = VelocityTracker.obtain()
        }
        velocityTracker?.addMovement(ev)

        when (ev.actionMasked) {
            MotionEvent.ACTION_DOWN -> return tappedForegroundWhileOpen

            MotionEvent.ACTION_POINTER_UP -> {
                onSecondaryPointerUp(ev)
                return true
            }

            MotionEvent.ACTION_MOVE -> {
                if (gestureAborted) return false
                val idx = ev.findPointerIndex(activePointerId)
                if (idx < 0) return true
                val x = ev.getX(idx)
                val y = ev.getY(idx)
                val dx = x - downX
                val dy = y - downY
                if (!isDragging) {
                    if (abs(dx) > touchSlop && abs(dx) > abs(dy) * 1.1f) {
                        snapAnimator?.cancel()
                        snapAnimator = null
                        downX = x
                        startOffset = currentOffset
                        tappedForegroundWhileOpen = false
                        setDraggingInternal(true)
                        parent?.requestDisallowInterceptTouchEvent(true)
                        onSwipeStart?.invoke()
                    } else if (abs(dy) > touchSlop && abs(dy) > abs(dx)) {
                        // User chose to scroll vertically on an open card: abort swipe & close smoothly
                        gestureAborted = true
                        tappedForegroundWhileOpen = false
                        parent?.requestDisallowInterceptTouchEvent(false)
                        animateTo(open = false, notify = true)
                        return false
                    }
                }
                if (isDragging) {
                    val raw = startOffset + (x - downX)
                    val clamped = when {
                        raw <= 0f -> 0f
                        raw <= revealWidthPx -> raw
                        else -> revealWidthPx + ((raw - revealWidthPx) * 0.25f).coerceAtMost(maxOverscrollPx)
                    }
                    applyOffset(clamped)
                    return true
                }
                return tappedForegroundWhileOpen
            }

            MotionEvent.ACTION_UP, MotionEvent.ACTION_CANCEL -> {
                parent?.requestDisallowInterceptTouchEvent(false)
                val wasDragging = isDragging
                val wasAborted = gestureAborted
                val wasTapClose = tappedForegroundWhileOpen && !wasDragging && !wasAborted && ev.actionMasked == MotionEvent.ACTION_UP
                val pointerId = activePointerId
                setDraggingInternal(false)
                tappedForegroundWhileOpen = false
                gestureAborted = false
                gestureDecided = false
                activePointerId = MotionEvent.INVALID_POINTER_ID

                val vx = velocityTracker?.let { vt ->
                    vt.computeCurrentVelocity(1000)
                    if (pointerId != MotionEvent.INVALID_POINTER_ID) vt.getXVelocity(pointerId) else vt.xVelocity
                } ?: 0f
                recycleVelocityTracker()

                if (wasAborted) {
                    return true
                }
                if (wasTapClose) {
                    animateTo(open = false, notify = true)
                    return true
                }
                if (wasDragging) {
                    val shouldOpen = when {
                        ev.actionMasked == MotionEvent.ACTION_CANCEL -> currentOffset >= revealWidthPx * 0.5f
                        vx > flingThresholdPxPerSec -> true
                        vx < -flingThresholdPxPerSec -> false
                        else -> currentOffset >= revealWidthPx * 0.42f
                    }
                    animateTo(open = shouldOpen, notify = true)
                    return true
                }
                if (snapAnimator?.isRunning != true && currentOffset > 0.5f && currentOffset < revealWidthPx - 0.5f) {
                    animateTo(open = currentOffset >= revealWidthPx * 0.42f, notify = true)
                }
                return true
            }
        }
        return super.onTouchEvent(ev)
    }

    private fun onSecondaryPointerUp(ev: MotionEvent) {
        val pointerIndex = ev.actionIndex
        val pointerId = ev.getPointerId(pointerIndex)
        if (pointerId == activePointerId) {
            val newIndex = if (pointerIndex == 0) 1 else 0
            if (newIndex < ev.pointerCount) {
                activePointerId = ev.getPointerId(newIndex)
                downX = ev.getX(newIndex)
                downY = ev.getY(newIndex)
                startOffset = currentOffset
                velocityTracker?.clear()
            } else {
                activePointerId = MotionEvent.INVALID_POINTER_ID
            }
        }
    }

    private fun recycleVelocityTracker() {
        velocityTracker?.recycle()
        velocityTracker = null
    }

    override fun onDetachedFromWindow() {
        snapAnimator?.cancel()
        snapAnimator = null
        recycleVelocityTracker()
        setDraggingInternal(false)
        activePointerId = MotionEvent.INVALID_POINTER_ID
        gestureDecided = false
        gestureAborted = false
        tappedForegroundWhileOpen = false
        // Snap offset to target so RecyclerView mCachedViews re-attach never shows a half-open card
        applyOffset(if (isRevealed && swipeEnabled) revealWidthPx else 0f)
        super.onDetachedFromWindow()
    }
}
