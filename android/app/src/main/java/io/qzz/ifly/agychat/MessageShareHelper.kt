package io.qzz.ifly.agychat

import android.app.Activity
import android.content.ClipData
import android.content.ContentValues
import android.content.Context
import android.content.Intent
import android.content.res.Configuration
import android.graphics.Bitmap
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.DashPathEffect
import android.graphics.Paint
import android.graphics.Path
import android.graphics.RectF
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.media.MediaScannerConnection
import android.net.Uri
import android.os.Build
import android.os.Environment
import android.provider.MediaStore
import android.text.TextUtils
import android.util.TypedValue
import android.view.Gravity
import android.view.View
import android.view.ViewGroup
import android.widget.FrameLayout
import android.widget.HorizontalScrollView
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.ProgressBar
import android.widget.TextView
import android.widget.Toast
import androidx.core.content.ContextCompat
import androidx.core.content.FileProvider
import androidx.lifecycle.DefaultLifecycleObserver
import androidx.lifecycle.LifecycleOwner
import com.google.android.material.button.MaterialButton
import com.google.zxing.BarcodeFormat
import com.google.zxing.EncodeHintType
import com.google.zxing.qrcode.QRCodeWriter
import com.google.zxing.qrcode.decoder.ErrorCorrectionLevel
import io.noties.markwon.AbstractMarkwonPlugin
import io.noties.markwon.Markwon
import io.noties.markwon.core.MarkwonTheme
import io.noties.markwon.ext.strikethrough.StrikethroughPlugin
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import kotlinx.coroutines.yield
import java.io.File
import java.io.FileOutputStream
import java.io.IOException
import java.text.SimpleDateFormat
import java.util.Date
import java.util.EnumMap
import java.util.Locale
import java.util.concurrent.atomic.AtomicInteger
import kotlin.math.ceil
import kotlin.math.min
import kotlin.math.roundToInt

/**
 * Generates high-resolution shareable cards (1080px wide PNG) and clean text exports
 * for AI replies in ChatActivity, with an optional iFlyTerm brand footer and scannable
 * official website QR code (https://term.ifly.qzz.io/).
 */
object MessageShareHelper {
    const val OFFICIAL_WEBSITE_URL = "https://term.ifly.qzz.io/"
    private const val OFFICIAL_WEBSITE_DISPLAY = "term.ifly.qzz.io"

    private const val PREF_KEY_CARD_THEME = "share_card_theme"
    private const val PREF_KEY_INCLUDE_QUESTION = "share_card_include_question"
    private const val PREF_KEY_SHOW_TITLE = "share_card_show_title"
    private const val PREF_KEY_SHOW_FOOTER = "share_card_show_footer"

    private const val CARD_WIDTH_PX = 1080
    private const val BASE_WIDTH_DP = 540f
    private const val UNIT_PX = CARD_WIDTH_PX / BASE_WIDTH_DP // 2.0 exact px per logical unit
    private const val MAX_SINGLE_HEIGHT_PX = 8000
    private const val PAGE_SLICE_HEIGHT_PX = 6400
    private const val MAX_PAGES = 6
    private const val MAX_PREVIEW_HEIGHT_PX = 3600
    private const val MAX_QUESTION_CHARS = 500
    private const val MAX_CODE_CHARS = 8000

    private val shareFileSeq = AtomicInteger(0)

    enum class CardTheme(val prefValue: String) {
        LIGHT("light"),
        DARK("dark")
    }

    data class SharePayload(
        val answerMarkdown: String,
        val questionText: String = "",
        val sessionTitle: String = "",
        val provider: String = "",
        val timestampLabel: String = ""
    )

    private data class ShareOptions(
        var theme: CardTheme,
        var includeQuestion: Boolean,
        var showTitle: Boolean,
        var showFooter: Boolean
    )

    private data class CardPalette(
        val isDark: Boolean,
        val canvasBgTop: Int,
        val canvasBgBottom: Int,
        val cardBg: Int,
        val cardBorder: Int,
        val headerBg: Int,
        val headerDivider: Int,
        val titleText: Int,
        val bodyText: Int,
        val secondaryText: Int,
        val mutedText: Int,
        val accent: Int,
        val accentText: Int,
        val questionBg: Int,
        val questionBorder: Int,
        val codeBg: Int,
        val codeBorder: Int,
        val codeHeaderBg: Int,
        val codeText: Int,
        val inlineCodeBg: Int,
        val tableBorder: Int,
        val tableHeaderBg: Int,
        val tableStripeBg: Int,
        val footerBg: Int,
        val footerDivider: Int,
        val qrPadBg: Int,
        val qrPadBorder: Int
    )

    private val LIGHT_PALETTE = CardPalette(
        isDark = false,
        canvasBgTop = Color.parseColor("#EEF2F7"),
        canvasBgBottom = Color.parseColor("#E7EEF5"),
        cardBg = Color.parseColor("#FFFFFF"),
        cardBorder = Color.parseColor("#E2E8F0"),
        headerBg = Color.parseColor("#FFFFFF"),
        headerDivider = Color.parseColor("#F1F5F9"),
        titleText = Color.parseColor("#0F172A"),
        bodyText = Color.parseColor("#1E293B"),
        secondaryText = Color.parseColor("#475569"),
        mutedText = Color.parseColor("#64748B"),
        accent = Color.parseColor("#10B981"),
        accentText = Color.parseColor("#059669"),
        questionBg = Color.parseColor("#F8FAFC"),
        questionBorder = Color.parseColor("#E2E8F0"),
        codeBg = Color.parseColor("#F8FAFC"),
        codeBorder = Color.parseColor("#E2E8F0"),
        codeHeaderBg = Color.parseColor("#F1F5F9"),
        codeText = Color.parseColor("#1E293B"),
        inlineCodeBg = Color.parseColor("#F1F5F9"),
        tableBorder = Color.parseColor("#E2E8F0"),
        tableHeaderBg = Color.parseColor("#F8FAFC"),
        tableStripeBg = Color.parseColor("#FAFBFD"),
        footerBg = Color.parseColor("#FAFBFD"),
        footerDivider = Color.parseColor("#CBD5E1"),
        qrPadBg = Color.parseColor("#FFFFFF"),
        qrPadBorder = Color.parseColor("#E2E8F0")
    )

    private val DARK_PALETTE = CardPalette(
        isDark = true,
        canvasBgTop = Color.parseColor("#080D1A"),
        canvasBgBottom = Color.parseColor("#0F172A"),
        cardBg = Color.parseColor("#131B2E"),
        cardBorder = Color.parseColor("#24324D"),
        headerBg = Color.parseColor("#0E1525"),
        headerDivider = Color.parseColor("#1E293B"),
        titleText = Color.parseColor("#F8FAFC"),
        bodyText = Color.parseColor("#E2E8F0"),
        secondaryText = Color.parseColor("#CBD5E1"),
        mutedText = Color.parseColor("#94A3B8"),
        accent = Color.parseColor("#10B981"),
        accentText = Color.parseColor("#34D399"),
        questionBg = Color.parseColor("#0F192E"),
        questionBorder = Color.parseColor("#1E293B"),
        codeBg = Color.parseColor("#0A101D"),
        codeBorder = Color.parseColor("#1E293B"),
        codeHeaderBg = Color.parseColor("#111A2E"),
        codeText = Color.parseColor("#E2E8F0"),
        inlineCodeBg = Color.parseColor("#1E293B"),
        tableBorder = Color.parseColor("#24324D"),
        tableHeaderBg = Color.parseColor("#0E1525"),
        tableStripeBg = Color.parseColor("#10182B"),
        footerBg = Color.parseColor("#0B1220"),
        footerDivider = Color.parseColor("#1E293B"),
        qrPadBg = Color.parseColor("#FFFFFF"),
        qrPadBorder = Color.parseColor("#FFFFFF")
    )

    private val qrCacheLock = Any()
    @Volatile
    private var cachedOfficialQr: Bitmap? = null

    fun showShareSheet(
        activity: Activity,
        scope: CoroutineScope,
        payload: SharePayload
    ) {
        if (activity.isFinishing || activity.isDestroyed) return
        val cleanAnswer = payload.answerMarkdown.trim()
        if (cleanAnswer.isEmpty()) {
            Toast.makeText(activity, "当前消息暂无可分享正文", Toast.LENGTH_SHORT).show()
            return
        }
        val normalized = payload.copy(
            answerMarkdown = cleanAnswer,
            questionText = payload.questionText.trim(),
            sessionTitle = payload.sessionTitle.trim(),
            provider = payload.provider.trim(),
            timestampLabel = payload.timestampLabel.trim()
        )

        val prefs = AgyChatApp.instance.prefs
        val defaultTheme = when (prefs.getString(PREF_KEY_CARD_THEME, "")) {
            CardTheme.DARK.prefValue -> CardTheme.DARK
            CardTheme.LIGHT.prefValue -> CardTheme.LIGHT
            else -> {
                val nightFlags = activity.resources.configuration.uiMode and Configuration.UI_MODE_NIGHT_MASK
                if (nightFlags == Configuration.UI_MODE_NIGHT_YES) CardTheme.DARK else CardTheme.LIGHT
            }
        }
        val hasQuestion = normalized.questionText.isNotEmpty()
        val hasTitle = normalized.sessionTitle.isNotEmpty()
        val options = ShareOptions(
            theme = defaultTheme,
            includeQuestion = hasQuestion && prefs.getBoolean(PREF_KEY_INCLUDE_QUESTION, false),
            showTitle = hasTitle && prefs.getBoolean(PREF_KEY_SHOW_TITLE, true),
            showFooter = prefs.getBoolean(PREF_KEY_SHOW_FOOTER, true)
        )

        val dp = activity.resources.displayMetrics.density
        val (sheet, root) = ThemeHelper.createStyledSheet(activity)
        root.addView(
            ThemeHelper.createSheetHeader(
                activity,
                "分享消息卡片",
                "生成高清长图（带官网二维码）或纯文本"
            )
        )

        // Preview frame sized snugly up to maxPreviewH
        val previewFrame = FrameLayout(activity).apply {
            background = GradientDrawable().apply {
                setColor(ContextCompat.getColor(activity, R.color.bg_card_tool))
                cornerRadius = 14f * dp
                setStroke((1 * dp).toInt().coerceAtLeast(1), ContextCompat.getColor(activity, R.color.border_subtle))
            }
            clipToOutline = true
        }
        val maxPreviewH = (activity.resources.displayMetrics.heightPixels * 0.44f).toInt()
            .coerceIn((220 * dp).toInt(), (420 * dp).toInt())

        val ivPreview = ImageView(activity).apply {
            adjustViewBounds = true
            scaleType = ImageView.ScaleType.FIT_CENTER
        }
        val previewScroll = MaxHeightScrollView(activity, maxPreviewH).apply {
            isVerticalScrollBarEnabled = true
            addView(
                ivPreview,
                FrameLayout.LayoutParams(
                    ViewGroup.LayoutParams.MATCH_PARENT,
                    ViewGroup.LayoutParams.WRAP_CONTENT
                )
            )
        }
        val tvPreviewMeta = TextView(activity).apply {
            textSize = 11f
            setTextColor(Color.WHITE)
            background = GradientDrawable().apply {
                setColor(Color.argb(175, 15, 23, 42))
                cornerRadius = 10f * dp
            }
            setPadding((9 * dp).toInt(), (4 * dp).toInt(), (9 * dp).toInt(), (4 * dp).toInt())
            visibility = View.GONE
        }
        val pbWorking = ProgressBar(activity).apply {
            isIndeterminate = true
            visibility = View.GONE
        }
        previewFrame.addView(
            previewScroll,
            FrameLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT)
        )
        previewFrame.addView(
            tvPreviewMeta,
            FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT,
                ViewGroup.LayoutParams.WRAP_CONTENT,
                Gravity.TOP or Gravity.END
            ).apply {
                topMargin = (8 * dp).toInt()
                marginEnd = (8 * dp).toInt()
            }
        )
        previewFrame.addView(
            pbWorking,
            FrameLayout.LayoutParams((32 * dp).toInt(), (32 * dp).toInt(), Gravity.CENTER)
        )
        root.addView(
            previewFrame,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                bottomMargin = (10 * dp).toInt()
            }
        )

        // Option chips row
        val chipScroll = HorizontalScrollView(activity).apply {
            isHorizontalScrollBarEnabled = false
        }
        val chipRow = LinearLayout(activity).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setPadding(0, (2 * dp).toInt(), 0, (10 * dp).toInt())
        }
        chipScroll.addView(chipRow)
        root.addView(chipScroll)

        fun styleChip(tv: TextView, selected: Boolean) {
            tv.setBackgroundResource(if (selected) R.drawable.bg_option_selected else R.drawable.bg_option_normal)
            tv.setTextColor(
                ContextCompat.getColor(
                    activity,
                    if (selected) R.color.accent_blue else R.color.text_secondary
                )
            )
        }

        fun makeChip(label: String): TextView = TextView(activity).apply {
            text = label
            textSize = 12f
            maxLines = 1
            setPadding((11 * dp).toInt(), (6 * dp).toInt(), (11 * dp).toInt(), (6 * dp).toInt())
            isClickable = true
            isFocusable = true
        }

        fun addChipView(tv: TextView) {
            chipRow.addView(
                tv,
                LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.WRAP_CONTENT,
                    ViewGroup.LayoutParams.WRAP_CONTENT
                ).apply { marginEnd = (7 * dp).toInt() }
            )
        }

        val chipLight = makeChip("浅色卡片")
        val chipDark = makeChip("深色极客")
        val chipQuestion = if (hasQuestion) makeChip("附带提问") else null
        val chipTitle = if (hasTitle) makeChip("显示标题") else null
        val chipFooter = makeChip("官网二维码")

        addChipView(chipLight)
        addChipView(chipDark)
        chipQuestion?.let { addChipView(it) }
        chipTitle?.let { addChipView(it) }
        addChipView(chipFooter)

        var isExporting = false
        var sheetDismissed = false
        var exportJob: Job? = null

        fun refreshChipsAndPreview() {
            if (sheetDismissed || activity.isFinishing || activity.isDestroyed) return
            styleChip(chipLight, options.theme == CardTheme.LIGHT)
            styleChip(chipDark, options.theme == CardTheme.DARK)
            chipQuestion?.let { styleChip(it, options.includeQuestion) }
            chipTitle?.let { styleChip(it, options.showTitle) }
            styleChip(chipFooter, options.showFooter)

            val rendered = runCatching {
                renderPreviewBitmap(activity, normalized, options)
            }.onFailure { err ->
                Toast.makeText(activity, "生成预览失败：${err.message ?: "渲染异常"}", Toast.LENGTH_SHORT).show()
            }.getOrNull()
            if (rendered != null) {
                // Disconnect previous reference cleanly and let GC/NativeAllocationRegistry reclaim it
                // instead of synchronous recycle(), avoiding hardware RenderThread draw races.
                ivPreview.setImageBitmap(rendered.bitmap)
                previewScroll.scrollTo(0, 0)
                if (rendered.pageCount > 1) {
                    tvPreviewMeta.text = "较长内容 · 导出自动分页 ${rendered.pageCount} 张"
                    tvPreviewMeta.visibility = View.VISIBLE
                } else if (rendered.truncatedForPreview) {
                    tvPreviewMeta.text = "预览已截取前段 · 导出为完整长图"
                    tvPreviewMeta.visibility = View.VISIBLE
                } else {
                    tvPreviewMeta.visibility = View.GONE
                }
            }
        }

        chipLight.setOnClickListener {
            if (options.theme != CardTheme.LIGHT && !isExporting) {
                options.theme = CardTheme.LIGHT
                prefs.edit().putString(PREF_KEY_CARD_THEME, CardTheme.LIGHT.prefValue).apply()
                refreshChipsAndPreview()
            }
        }
        chipDark.setOnClickListener {
            if (options.theme != CardTheme.DARK && !isExporting) {
                options.theme = CardTheme.DARK
                prefs.edit().putString(PREF_KEY_CARD_THEME, CardTheme.DARK.prefValue).apply()
                refreshChipsAndPreview()
            }
        }
        chipQuestion?.setOnClickListener {
            if (!isExporting) {
                options.includeQuestion = !options.includeQuestion
                prefs.edit().putBoolean(PREF_KEY_INCLUDE_QUESTION, options.includeQuestion).apply()
                refreshChipsAndPreview()
            }
        }
        chipTitle?.setOnClickListener {
            if (!isExporting) {
                options.showTitle = !options.showTitle
                prefs.edit().putBoolean(PREF_KEY_SHOW_TITLE, options.showTitle).apply()
                refreshChipsAndPreview()
            }
        }
        chipFooter.setOnClickListener {
            if (!isExporting) {
                options.showFooter = !options.showFooter
                prefs.edit().putBoolean(PREF_KEY_SHOW_FOOTER, options.showFooter).apply()
                refreshChipsAndPreview()
            }
        }

        // Bottom actions row
        val actionRow = LinearLayout(activity).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setPadding(0, (2 * dp).toInt(), 0, 0)
        }
        lateinit var btnShareImg: MaterialButton
        lateinit var btnSaveAlbum: MaterialButton
        lateinit var btnShareText: MaterialButton

        fun setButtonsEnabled(enabled: Boolean) {
            btnShareImg.isEnabled = enabled
            btnSaveAlbum.isEnabled = enabled
            btnShareText.isEnabled = enabled
            pbWorking.visibility = if (enabled) View.GONE else View.VISIBLE
        }

        btnShareImg = MaterialButton(activity).apply {
            text = "分享图片"
            textSize = 13f
            setOnClickListener {
                if (isExporting) return@setOnClickListener
                isExporting = true
                setButtonsEnabled(false)
                exportJob = scope.launch {
                    try {
                        // Allow the loading indicator to render before measuring/drawing off-screen views.
                        yield()
                        if (sheetDismissed || activity.isFinishing || activity.isDestroyed) return@launch
                        val uris = renderAndWriteShareCacheStreaming(activity, normalized, options)
                        if (sheetDismissed || activity.isFinishing || activity.isDestroyed) return@launch
                        launchImageShareIntent(activity, uris)
                        sheet.dismiss()
                    } catch (ce: CancellationException) {
                        throw ce
                    } catch (t: Throwable) {
                        if (!sheetDismissed && !activity.isFinishing && !activity.isDestroyed) {
                            Toast.makeText(activity, "分享图片失败：${t.message}", Toast.LENGTH_LONG).show()
                        }
                    } finally {
                        isExporting = false
                        exportJob = null
                        if (!sheetDismissed && !activity.isFinishing && !activity.isDestroyed) {
                            setButtonsEnabled(true)
                        }
                    }
                }
            }
        }

        btnSaveAlbum = MaterialButton(
            activity, null, com.google.android.material.R.attr.materialButtonOutlinedStyle
        ).apply {
            text = "存相册"
            textSize = 12.5f
            setOnClickListener {
                if (isExporting) return@setOnClickListener
                isExporting = true
                setButtonsEnabled(false)
                exportJob = scope.launch {
                    try {
                        yield()
                        if (sheetDismissed || activity.isFinishing || activity.isDestroyed) return@launch
                        val savedDesc = renderAndSaveToGalleryStreaming(activity, normalized, options)
                        if (!sheetDismissed && !activity.isFinishing && !activity.isDestroyed) {
                            Toast.makeText(activity, savedDesc, Toast.LENGTH_LONG).show()
                            sheet.dismiss()
                        }
                    } catch (ce: CancellationException) {
                        throw ce
                    } catch (t: Throwable) {
                        if (!sheetDismissed && !activity.isFinishing && !activity.isDestroyed) {
                            Toast.makeText(activity, "保存相册失败：${t.message}", Toast.LENGTH_LONG).show()
                        }
                    } finally {
                        isExporting = false
                        exportJob = null
                        if (!sheetDismissed && !activity.isFinishing && !activity.isDestroyed) {
                            setButtonsEnabled(true)
                        }
                    }
                }
            }
        }

        btnShareText = MaterialButton(
            activity, null, com.google.android.material.R.attr.materialButtonOutlinedStyle
        ).apply {
            text = "分享文本"
            textSize = 12.5f
            setOnClickListener {
                if (isExporting) return@setOnClickListener
                val textBody = buildSharePlainText(normalized, options)
                val intent = Intent(Intent.ACTION_SEND).apply {
                    type = "text/plain"
                    putExtra(Intent.EXTRA_TEXT, textBody)
                    if (options.showTitle && normalized.sessionTitle.isNotBlank()) {
                        putExtra(Intent.EXTRA_SUBJECT, normalized.sessionTitle)
                    }
                }
                try {
                    activity.startActivity(Intent.createChooser(intent, "分享对话内容"))
                    sheet.dismiss()
                } catch (t: Throwable) {
                    Toast.makeText(activity, "无法打开系统分享：${t.message}", Toast.LENGTH_LONG).show()
                }
            }
        }

        actionRow.addView(
            btnShareImg,
            LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1.35f).apply {
                marginEnd = (7 * dp).toInt()
            }
        )
        actionRow.addView(
            btnSaveAlbum,
            LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f).apply {
                marginEnd = (7 * dp).toInt()
            }
        )
        actionRow.addView(
            btnShareText,
            LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f)
        )
        root.addView(actionRow)

        val lifecycleOwner = activity as? LifecycleOwner
        val destroyObserver = object : DefaultLifecycleObserver {
            override fun onDestroy(owner: LifecycleOwner) {
                sheetDismissed = true
                exportJob?.cancel()
                if (sheet.isShowing) {
                    runCatching { sheet.dismiss() }
                }
            }
        }
        lifecycleOwner?.lifecycle?.addObserver(destroyObserver)

        sheet.setOnDismissListener {
            sheetDismissed = true
            exportJob?.cancel()
            exportJob = null
            lifecycleOwner?.lifecycle?.removeObserver(destroyObserver)
            ivPreview.setImageDrawable(null)
        }
        sheet.setContentView(root)
        sheet.show()
        refreshChipsAndPreview()
    }

    private fun buildSharePlainText(payload: SharePayload, options: ShareOptions): String = buildString {
        if (options.showTitle && payload.sessionTitle.isNotBlank()) {
            append(payload.sessionTitle).append("\n\n")
        }
        if (options.includeQuestion && payload.questionText.isNotBlank()) {
            append("【提问】\n").append(payload.questionText).append("\n\n【结论】\n")
        }
        append(payload.answerMarkdown)
        if (options.showFooter) {
            append("\n\n— 来自 iFlyTerm（手机直连电脑 AI 终端）· $OFFICIAL_WEBSITE_URL")
        }
    }

    // =========================================================================
    // Off-screen Card Rendering (1080px fixed-width publication layout)
    // =========================================================================

    private data class PreviewRenderResult(
        val bitmap: Bitmap,
        val pageCount: Int,
        val truncatedForPreview: Boolean
    )

    private data class MeasuredCard(
        val view: View,
        val palette: CardPalette,
        val totalHeight: Int,
        val pageCount: Int,
        val effectiveTotalHeight: Int,
        val truncated: Boolean
    )

    private fun u(logicalDp: Float): Int = (logicalDp * UNIT_PX).roundToInt()

    private fun buildMeasuredCard(
        context: Context,
        payload: SharePayload,
        options: ShareOptions
    ): MeasuredCard {
        val palette = if (options.theme == CardTheme.DARK) DARK_PALETTE else LIGHT_PALETTE
        val root = buildCardView(context, payload, options, palette)
        val widthSpec = View.MeasureSpec.makeMeasureSpec(CARD_WIDTH_PX, View.MeasureSpec.EXACTLY)
        val heightSpec = View.MeasureSpec.makeMeasureSpec(0, View.MeasureSpec.UNSPECIFIED)
        root.measure(widthSpec, heightSpec)
        val totalH = root.measuredHeight.coerceAtLeast(u(220f))
        root.layout(0, 0, CARD_WIDTH_PX, totalH)

        if (totalH <= MAX_SINGLE_HEIGHT_PX) {
            return MeasuredCard(
                view = root,
                palette = palette,
                totalHeight = totalH,
                pageCount = 1,
                effectiveTotalHeight = totalH,
                truncated = false
            )
        }
        val maxRenderH = MAX_PAGES * PAGE_SLICE_HEIGHT_PX
        val effectiveH = min(totalH, maxRenderH)
        val pageCount = ceil(effectiveH.toDouble() / PAGE_SLICE_HEIGHT_PX.toDouble())
            .toInt()
            .coerceIn(2, MAX_PAGES)
        return MeasuredCard(
            view = root,
            palette = palette,
            totalHeight = totalH,
            pageCount = pageCount,
            effectiveTotalHeight = effectiveH,
            truncated = totalH > maxRenderH
        )
    }

    private fun renderPreviewBitmap(
        context: Context,
        payload: SharePayload,
        options: ShareOptions
    ): PreviewRenderResult {
        val measured = buildMeasuredCard(context, payload, options)
        val previewH = min(measured.totalHeight, MAX_PREVIEW_HEIGHT_PX)
        val scale = 0.65f // ~702px wide preview: crisp on phone yet lightweight in memory
        val outW = (CARD_WIDTH_PX * scale).roundToInt().coerceAtLeast(1)
        val outH = (previewH * scale).roundToInt().coerceAtLeast(1)
        val bmp = Bitmap.createBitmap(outW, outH, Bitmap.Config.ARGB_8888)
        try {
            val canvas = Canvas(bmp)
            canvas.scale(scale, scale)
            measured.view.draw(canvas)
        } catch (t: Throwable) {
            if (!bmp.isRecycled) bmp.recycle()
            throw t
        }
        return PreviewRenderResult(
            bitmap = bmp,
            pageCount = measured.pageCount,
            truncatedForPreview = measured.totalHeight > MAX_PREVIEW_HEIGHT_PX
        )
    }

    /**
     * Renders a single page slice on the Main thread so callers can compress & write one page
     * at a time and immediately recycle it, capping peak memory to a single page (~28 MB).
     */
    private fun drawPageBitmap(measured: MeasuredCard, pageIdx: Int): Bitmap {
        if (measured.pageCount <= 1) {
            val bmp = Bitmap.createBitmap(CARD_WIDTH_PX, measured.totalHeight, Bitmap.Config.ARGB_8888)
            try {
                val canvas = Canvas(bmp)
                measured.view.draw(canvas)
                return bmp
            } catch (t: Throwable) {
                if (!bmp.isRecycled) bmp.recycle()
                throw t
            }
        }

        val sliceTop = pageIdx * PAGE_SLICE_HEIGHT_PX
        val sliceH = min(PAGE_SLICE_HEIGHT_PX, measured.effectiveTotalHeight - sliceTop).coerceAtLeast(1)
        val topPad = if (pageIdx > 0) u(18f) else 0
        val bottomPad = u(16f)
        val footerBarH = u(28f)
        val outH = topPad + sliceH + bottomPad + footerBarH
        val bmp = Bitmap.createBitmap(CARD_WIDTH_PX, outH, Bitmap.Config.ARGB_8888)
        try {
            val canvas = Canvas(bmp)
            canvas.drawColor(measured.palette.canvasBgBottom)
            canvas.save()
            canvas.clipRect(0, topPad, CARD_WIDTH_PX, topPad + sliceH)
            canvas.translate(0f, (topPad - sliceTop).toFloat())
            measured.view.draw(canvas)
            canvas.restore()

            val badgePaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
                color = measured.palette.mutedText
                textSize = 11f * UNIT_PX
                textAlign = Paint.Align.CENTER
            }
            val label = if (measured.truncated && pageIdx == measured.pageCount - 1) {
                "第 ${pageIdx + 1} / ${measured.pageCount} 页 · 内容过长已截断，完整内容请用「分享文本」"
            } else {
                "iFlyTerm · 第 ${pageIdx + 1} / ${measured.pageCount} 页"
            }
            canvas.drawText(
                label,
                CARD_WIDTH_PX / 2f,
                topPad + sliceH + bottomPad + (footerBarH * 0.45f),
                badgePaint
            )
            return bmp
        } catch (t: Throwable) {
            if (!bmp.isRecycled) bmp.recycle()
            throw t
        }
    }

    private fun buildCardMarkwon(context: Context, palette: CardPalette): Markwon {
        return Markwon.builder(context)
            .usePlugin(StrikethroughPlugin.create())
            .usePlugin(object : AbstractMarkwonPlugin() {
                override fun configureTheme(builder: MarkwonTheme.Builder) {
                    builder
                        .linkColor(palette.accentText)
                        .codeBackgroundColor(palette.inlineCodeBg)
                        .codeBlockBackgroundColor(palette.codeBg)
                        .codeTextColor(palette.codeText)
                        .codeBlockTextColor(palette.codeText)
                        .codeBlockMargin(u(10f))
                        .blockMargin(u(16f))
                        .bulletWidth(u(5f))
                        .blockQuoteColor(palette.accent)
                        .blockQuoteWidth(u(3f))
                        .thematicBreakColor(palette.tableBorder)
                        .headingBreakColor(palette.headerDivider)
                        .bulletListItemStrokeWidth(u(1.5f))
                        .listItemColor(palette.accent)
                }
            })
            .build()
    }

    private fun buildCardView(
        context: Context,
        payload: SharePayload,
        options: ShareOptions,
        palette: CardPalette
    ): View {
        val outer = LinearLayout(context).apply {
            orientation = LinearLayout.VERTICAL
            background = GradientDrawable(
                GradientDrawable.Orientation.TL_BR,
                intArrayOf(palette.canvasBgTop, palette.canvasBgBottom)
            )
            setPadding(u(20f), u(24f), u(20f), u(24f))
        }

        val cardRadius = 20f * UNIT_PX
        val card = RoundedClipLinearLayout(context, cardRadius, palette.cardBg, palette.cardBorder, u(1f).coerceAtLeast(1)).apply {
            orientation = LinearLayout.VERTICAL
        }

        // 1. Header bar
        val hasHeaderContent = (options.showTitle && payload.sessionTitle.isNotBlank()) ||
            payload.provider.isNotBlank() ||
            payload.timestampLabel.isNotBlank() ||
            palette.isDark
        if (hasHeaderContent) {
            val header = LinearLayout(context).apply {
                orientation = LinearLayout.HORIZONTAL
                gravity = Gravity.CENTER_VERTICAL
                setBackgroundColor(palette.headerBg)
                setPadding(u(22f), u(16f), u(22f), u(14f))
            }

            if (palette.isDark) {
                val dotsBox = LinearLayout(context).apply {
                    orientation = LinearLayout.HORIZONTAL
                    gravity = Gravity.CENTER_VERTICAL
                }
                val dotColors = intArrayOf(
                    Color.argb(200, 239, 68, 68),
                    Color.argb(200, 245, 158, 11),
                    Color.argb(220, 16, 185, 129)
                )
                dotColors.forEachIndexed { idx, col ->
                    val dot = View(context).apply {
                        background = GradientDrawable().apply {
                            shape = GradientDrawable.OVAL
                            setColor(col)
                        }
                    }
                    dotsBox.addView(
                        dot,
                        LinearLayout.LayoutParams(u(8f), u(8f)).apply {
                            if (idx < dotColors.lastIndex) marginEnd = u(5f)
                        }
                    )
                }
                header.addView(
                    dotsBox,
                    LinearLayout.LayoutParams(
                        ViewGroup.LayoutParams.WRAP_CONTENT,
                        ViewGroup.LayoutParams.WRAP_CONTENT
                    ).apply { marginEnd = u(10f) }
                )
            }

            val provMeta = resolveProviderBadge(payload.provider, palette.isDark)
            if (provMeta != null) {
                val pill = TextView(context).apply {
                    text = provMeta.label
                    setTextSize(TypedValue.COMPLEX_UNIT_PX, 11f * UNIT_PX)
                    setTypeface(Typeface.DEFAULT_BOLD)
                    setTextColor(provMeta.textColor)
                    background = GradientDrawable().apply {
                        setColor(provMeta.bgColor)
                        cornerRadius = 6f * UNIT_PX
                        if (provMeta.borderColor != 0) {
                            setStroke(u(1f).coerceAtLeast(1), provMeta.borderColor)
                        }
                    }
                    setPadding(u(8f), u(3f), u(8f), u(3f))
                    includeFontPadding = false
                }
                header.addView(
                    pill,
                    LinearLayout.LayoutParams(
                        ViewGroup.LayoutParams.WRAP_CONTENT,
                        ViewGroup.LayoutParams.WRAP_CONTENT
                    ).apply { marginEnd = u(8f) }
                )
            }

            val tvTitle = TextView(context).apply {
                text = if (options.showTitle && payload.sessionTitle.isNotBlank()) {
                    payload.sessionTitle
                } else {
                    "AI 对话结论"
                }
                setTextSize(TypedValue.COMPLEX_UNIT_PX, 14.5f * UNIT_PX)
                setTypeface(Typeface.DEFAULT_BOLD)
                setTextColor(palette.titleText)
                maxLines = 1
                ellipsize = TextUtils.TruncateAt.END
            }
            header.addView(
                tvTitle,
                LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f).apply {
                    marginEnd = u(8f)
                }
            )

            if (payload.timestampLabel.isNotBlank()) {
                val tvTime = TextView(context).apply {
                    text = payload.timestampLabel
                    setTextSize(TypedValue.COMPLEX_UNIT_PX, 11f * UNIT_PX)
                    setTextColor(palette.mutedText)
                    maxLines = 1
                }
                header.addView(tvTime)
            }

            card.addView(
                header,
                LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT)
            )
            card.addView(
                View(context).apply { setBackgroundColor(palette.headerDivider) },
                LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, u(1f).coerceAtLeast(1))
            )
        }

        // 2. Body container
        val body = LinearLayout(context).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(u(22f), u(18f), u(22f), u(20f))
        }

        // Optional User Question block
        if (options.includeQuestion && payload.questionText.isNotBlank()) {
            val qTextClean = if (payload.questionText.length > MAX_QUESTION_CHARS) {
                payload.questionText.take(MAX_QUESTION_CHARS).trimEnd() + "…"
            } else {
                payload.questionText
            }
            val qOuter = RoundedClipLinearLayout(context, 10f * UNIT_PX, palette.questionBg, palette.questionBorder, u(1f).coerceAtLeast(1)).apply {
                orientation = LinearLayout.HORIZONTAL
            }
            val accentBar = View(context).apply {
                setBackgroundColor(palette.accent)
            }
            val qContent = LinearLayout(context).apply {
                orientation = LinearLayout.VERTICAL
                setPadding(u(12f), u(10f), u(14f), u(10f))
            }
            val tvQLabel = TextView(context).apply {
                text = "我的提问"
                setTextSize(TypedValue.COMPLEX_UNIT_PX, 11f * UNIT_PX)
                setTypeface(Typeface.DEFAULT_BOLD)
                setTextColor(palette.accentText)
            }
            val tvQBody = TextView(context).apply {
                text = qTextClean
                setTextSize(TypedValue.COMPLEX_UNIT_PX, 13.5f * UNIT_PX)
                setTextColor(palette.secondaryText)
                setLineSpacing(0f, 1.45f)
            }
            qContent.addView(tvQLabel)
            qContent.addView(
                tvQBody,
                LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                    topMargin = u(4f)
                }
            )
            qOuter.addView(accentBar, LinearLayout.LayoutParams(u(3.5f), ViewGroup.LayoutParams.MATCH_PARENT))
            qOuter.addView(qContent, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f))
            body.addView(
                qOuter,
                LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                    bottomMargin = u(16f)
                }
            )
        }

        // Answer Markdown segments
        val cardMarkwon = buildCardMarkwon(context, palette)
        val segments = MarkdownRichSegmenter.splitSegments(payload.answerMarkdown)
        segments.forEachIndexed { idx, seg ->
            val topGap = if (idx == 0) 0 else u(10f)
            when (seg) {
                is MarkdownRichSegmenter.Segment.Prose -> {
                    val tv = TextView(context).apply {
                        setTextColor(palette.bodyText)
                        setTextSize(TypedValue.COMPLEX_UNIT_PX, 14f * UNIT_PX)
                        setLineSpacing(0f, 1.48f)
                    }
                    cardMarkwon.setMarkdown(tv, seg.markdown)
                    body.addView(
                        tv,
                        LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                            topMargin = topGap
                        }
                    )
                }
                is MarkdownRichSegmenter.Segment.Code -> {
                    val codeView = buildCodeSegmentView(context, seg, palette)
                    body.addView(
                        codeView,
                        LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                            topMargin = topGap
                        }
                    )
                }
                is MarkdownRichSegmenter.Segment.Table -> {
                    val tableView = buildTableSegmentView(context, seg, cardMarkwon, palette)
                    body.addView(
                        tableView,
                        LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                            topMargin = topGap
                        }
                    )
                }
            }
        }

        card.addView(
            body,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT)
        )

        // 3. Brand signature footer with QR code
        if (options.showFooter) {
            card.addView(
                DashedDividerView(context, palette.footerDivider, dashed = !palette.isDark),
                LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, u(1.5f).coerceAtLeast(1))
            )
            card.addView(
                buildFooterView(context, palette),
                LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT)
            )
        }

        outer.addView(
            card,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT)
        )
        return outer
    }

    private fun buildCodeSegmentView(
        context: Context,
        seg: MarkdownRichSegmenter.Segment.Code,
        palette: CardPalette
    ): View {
        val box = RoundedClipLinearLayout(context, 10f * UNIT_PX, palette.codeBg, palette.codeBorder, u(1f).coerceAtLeast(1)).apply {
            orientation = LinearLayout.VERTICAL
        }
        val lang = seg.lang.trim()
        if (lang.isNotEmpty()) {
            val header = TextView(context).apply {
                text = lang.uppercase(Locale.US)
                setTextSize(TypedValue.COMPLEX_UNIT_PX, 10f * UNIT_PX)
                setTypeface(Typeface.MONOSPACE, Typeface.BOLD)
                setTextColor(palette.mutedText)
                setBackgroundColor(palette.codeHeaderBg)
                setPadding(u(12f), u(5f), u(12f), u(5f))
            }
            box.addView(header, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
            box.addView(
                View(context).apply { setBackgroundColor(palette.codeBorder) },
                LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, u(1f).coerceAtLeast(1))
            )
        }
        val safeCode = if (seg.code.length > MAX_CODE_CHARS) {
            seg.code.take(MAX_CODE_CHARS) + "\n…（代码较长已省略）"
        } else {
            seg.code
        }
        val tvCode = TextView(context).apply {
            text = safeCode
            typeface = Typeface.MONOSPACE
            setTextSize(TypedValue.COMPLEX_UNIT_PX, 11.5f * UNIT_PX)
            setTextColor(palette.codeText)
            setLineSpacing(0f, 1.42f)
            setPadding(u(12f), u(10f), u(12f), u(10f))
        }
        box.addView(tvCode, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
        return box
    }

    private fun buildTableSegmentView(
        context: Context,
        table: MarkdownRichSegmenter.Segment.Table,
        markwon: Markwon,
        palette: CardPalette
    ): View {
        val colCount = table.headers.size
        val box = RoundedClipLinearLayout(context, 10f * UNIT_PX, palette.cardBg, palette.tableBorder, u(1f).coerceAtLeast(1)).apply {
            orientation = LinearLayout.VERTICAL
        }
        if (colCount <= 0) return box

        // For 5+ columns, render as stacked key-value cards so text never crushes into 1-char columns.
        if (colCount >= 5) {
            if (table.rows.isEmpty()) {
                val hdrSummary = table.headers.joinToString(" · ") {
                    MarkdownRichSegmenter.stripMarkdownForMeasure(it).ifBlank { "—" }
                }
                val tvEmpty = TextView(context).apply {
                    text = hdrSummary
                    setTextSize(TypedValue.COMPLEX_UNIT_PX, 12f * UNIT_PX)
                    setTypeface(Typeface.DEFAULT_BOLD)
                    setTextColor(palette.secondaryText)
                    setBackgroundColor(palette.tableHeaderBg)
                    setPadding(u(12f), u(9f), u(12f), u(9f))
                }
                box.addView(tvEmpty, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
                return box
            }
            table.rows.forEachIndexed { rIdx, row ->
                if (rIdx > 0) {
                    box.addView(
                        View(context).apply { setBackgroundColor(palette.tableBorder) },
                        LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, u(1f).coerceAtLeast(1))
                    )
                }
                val itemBox = LinearLayout(context).apply {
                    orientation = LinearLayout.VERTICAL
                    setBackgroundColor(if (rIdx % 2 == 1) palette.tableStripeBg else palette.cardBg)
                    setPadding(u(12f), u(8f), u(12f), u(8f))
                }
                for (c in 0 until colCount) {
                    val colTitle = MarkdownRichSegmenter.stripMarkdownForMeasure(table.headers[c]).ifBlank { "列 ${c + 1}" }
                    val cellVal = row.getOrNull(c).orEmpty().trim()
                    val line = LinearLayout(context).apply {
                        orientation = LinearLayout.HORIZONTAL
                        setPadding(0, u(2f), 0, u(2f))
                    }
                    val tvK = TextView(context).apply {
                        text = colTitle
                        setTextSize(TypedValue.COMPLEX_UNIT_PX, 11.5f * UNIT_PX)
                        setTypeface(Typeface.DEFAULT_BOLD)
                        setTextColor(palette.mutedText)
                    }
                    val tvV = TextView(context).apply {
                        setTextSize(TypedValue.COMPLEX_UNIT_PX, 12f * UNIT_PX)
                        setTextColor(if (cellVal.isEmpty()) palette.mutedText else palette.bodyText)
                        setLineSpacing(0f, 1.35f)
                    }
                    if (cellVal.isNotEmpty()) {
                        markwon.setMarkdown(tvV, cellVal)
                    } else {
                        tvV.text = "—"
                    }
                    line.addView(tvK, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 0.36f).apply { marginEnd = u(8f) })
                    line.addView(tvV, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 0.64f))
                    itemBox.addView(line)
                }
                box.addView(itemBox, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
            }
            return box
        }

        // 1..4 columns: clean proportional grid fitting 100% width with word wrap.
        val weights = FloatArray(colCount) { c ->
            var maxU = MarkdownRichSegmenter.displayUnits(MarkdownRichSegmenter.stripMarkdownForMeasure(table.headers[c]))
            for (r in table.rows) {
                val uLen = MarkdownRichSegmenter.displayUnits(MarkdownRichSegmenter.stripMarkdownForMeasure(r.getOrNull(c).orEmpty()))
                if (uLen > maxU) maxU = uLen
            }
            maxU.coerceIn(6f, 26f)
        }

        fun makeRow(cells: List<String>, isHeader: Boolean, striped: Boolean): LinearLayout {
            val rowView = LinearLayout(context).apply {
                orientation = LinearLayout.HORIZONTAL
                setBackgroundColor(
                    when {
                        isHeader -> palette.tableHeaderBg
                        striped -> palette.tableStripeBg
                        else -> palette.cardBg
                    }
                )
            }
            for (c in 0 until colCount) {
                val cellTv = TextView(context).apply {
                    setTextSize(TypedValue.COMPLEX_UNIT_PX, (if (isHeader) 12f else 12.5f) * UNIT_PX)
                    if (isHeader) setTypeface(Typeface.DEFAULT_BOLD)
                    setTextColor(if (isHeader) palette.secondaryText else palette.bodyText)
                    setLineSpacing(0f, 1.35f)
                    setPadding(u(10f), u(8f), u(10f), u(8f))
                    gravity = when (table.alignments.getOrNull(c)) {
                        MarkdownRichSegmenter.ColAlign.CENTER -> Gravity.CENTER_HORIZONTAL
                        MarkdownRichSegmenter.ColAlign.RIGHT -> Gravity.END
                        else -> Gravity.START
                    }
                }
                val raw = cells.getOrNull(c).orEmpty().trim()
                if (raw.isNotEmpty()) {
                    markwon.setMarkdown(cellTv, raw)
                } else {
                    cellTv.text = if (isHeader) "" else "—"
                }
                rowView.addView(cellTv, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, weights[c]))
            }
            return rowView
        }

        box.addView(makeRow(table.headers, isHeader = true, striped = false))
        table.rows.forEachIndexed { rIdx, row ->
            box.addView(
                View(context).apply { setBackgroundColor(palette.tableBorder) },
                LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, u(1f).coerceAtLeast(1))
            )
            box.addView(makeRow(row, isHeader = false, striped = rIdx % 2 == 1))
        }
        return box
    }

    private fun buildFooterView(context: Context, palette: CardPalette): View {
        val footer = LinearLayout(context).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setBackgroundColor(palette.footerBg)
            setPadding(u(22f), u(15f), u(22f), u(15f))
        }

        // Left: App Icon + Name + Tagline + Website
        val brandRow = LinearLayout(context).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
        }

        val iconBox = RoundedClipLinearLayout(context, 11f * UNIT_PX, palette.accent, 0, 0).apply {
            orientation = LinearLayout.VERTICAL
        }
        val ivIcon = ImageView(context).apply {
            scaleType = ImageView.ScaleType.FIT_CENTER
            setImageDrawable(ContextCompat.getDrawable(context, R.drawable.ic_launcher_legacy))
        }
        iconBox.addView(ivIcon, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT))
        brandRow.addView(
            iconBox,
            LinearLayout.LayoutParams(u(44f), u(44f)).apply { marginEnd = u(12f) }
        )

        val textCol = LinearLayout(context).apply {
            orientation = LinearLayout.VERTICAL
        }
        val tvName = TextView(context).apply {
            text = "iFlyTerm"
            setTextSize(TypedValue.COMPLEX_UNIT_PX, 15f * UNIT_PX)
            setTypeface(Typeface.DEFAULT_BOLD)
            setTextColor(palette.titleText)
        }
        val tvSub = TextView(context).apply {
            text = if (palette.isDark) "随时随地掌控你的 AI 编码终端 · 扫码即用" else "手机直连电脑 AI 终端 · 扫码免费用"
            setTextSize(TypedValue.COMPLEX_UNIT_PX, 11.5f * UNIT_PX)
            setTextColor(palette.mutedText)
            maxLines = 1
            ellipsize = TextUtils.TruncateAt.END
        }
        val tvUrl = TextView(context).apply {
            text = OFFICIAL_WEBSITE_DISPLAY
            setTextSize(TypedValue.COMPLEX_UNIT_PX, 11.5f * UNIT_PX)
            setTypeface(Typeface.DEFAULT_BOLD)
            setTextColor(palette.accentText)
        }
        textCol.addView(tvName)
        textCol.addView(
            tvSub,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                topMargin = u(2f)
            }
        )
        textCol.addView(
            tvUrl,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                topMargin = u(2f)
            }
        )
        brandRow.addView(textCol, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f))
        footer.addView(
            brandRow,
            LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f).apply { marginEnd = u(12f) }
        )

        // Right: crisp scannable QR code on white rounded pad with generous quiet zone
        val qrBitmap = getOrCreateOfficialQrBitmap()
        if (qrBitmap != null) {
            val qrPad = FrameLayout(context).apply {
                background = GradientDrawable().apply {
                    setColor(palette.qrPadBg)
                    cornerRadius = 10f * UNIT_PX
                    setStroke(u(1f).coerceAtLeast(1), palette.qrPadBorder)
                }
                setPadding(u(7f), u(7f), u(7f), u(7f))
            }
            val ivQr = ImageView(context).apply {
                scaleType = ImageView.ScaleType.FIT_CENTER
                setImageBitmap(qrBitmap)
            }
            qrPad.addView(ivQr, FrameLayout.LayoutParams(u(60f), u(60f)))
            footer.addView(qrPad, LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT))
        }

        return footer
    }

    private data class ProviderBadgeMeta(
        val label: String,
        val bgColor: Int,
        val textColor: Int,
        val borderColor: Int = 0
    )

    private fun resolveProviderBadge(provider: String, isDark: Boolean): ProviderBadgeMeta? {
        return when (provider.lowercase(Locale.US)) {
            "claude" -> if (isDark) {
                ProviderBadgeMeta("Claude", Color.argb(40, 245, 158, 11), Color.parseColor("#FBBF24"), Color.argb(72, 251, 191, 36))
            } else {
                ProviderBadgeMeta("Claude", Color.parseColor("#FEF3C7"), Color.parseColor("#B45309"))
            }
            "codex" -> if (isDark) {
                ProviderBadgeMeta("Codex", Color.argb(40, 34, 197, 94), Color.parseColor("#4ADE80"), Color.argb(72, 74, 222, 128))
            } else {
                ProviderBadgeMeta("Codex", Color.parseColor("#DCFCE7"), Color.parseColor("#15803D"))
            }
            "pi" -> if (isDark) {
                ProviderBadgeMeta("pi", Color.argb(44, 168, 85, 247), Color.parseColor("#C084FC"), Color.argb(72, 192, 132, 252))
            } else {
                ProviderBadgeMeta("pi", Color.parseColor("#F3E8FF"), Color.parseColor("#7E22CE"))
            }
            "agy" -> if (isDark) {
                ProviderBadgeMeta("Agy", Color.argb(42, 14, 165, 233), Color.parseColor("#38BDF8"), Color.argb(72, 56, 189, 248))
            } else {
                ProviderBadgeMeta("Agy", Color.parseColor("#E0F2FE"), Color.parseColor("#0369A1"))
            }
            else -> null
        }
    }

    /**
     * Software-Canvas-safe rounded container that clips children with Canvas.clipPath
     * and draws its crisp 1px border on top so headers/footers never bleed over rounded corners.
     */
    private class RoundedClipLinearLayout(
        context: Context,
        private val cornerRadiusPx: Float,
        fillColor: Int,
        borderColor: Int,
        borderWidthPx: Int
    ) : LinearLayout(context) {
        private val clipPath = Path()
        private val rectF = RectF()
        private val fillPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            style = Paint.Style.FILL
            color = fillColor
        }
        private val borderPaint = if (borderColor != 0 && borderWidthPx > 0) {
            Paint(Paint.ANTI_ALIAS_FLAG).apply {
                style = Paint.Style.STROKE
                color = borderColor
                strokeWidth = borderWidthPx.toFloat()
            }
        } else null

        init {
            setWillNotDraw(false)
        }

        override fun dispatchDraw(canvas: Canvas) {
            val w = width.toFloat()
            val h = height.toFloat()
            if (w <= 0f || h <= 0f) {
                super.dispatchDraw(canvas)
                return
            }
            rectF.set(0f, 0f, w, h)
            clipPath.reset()
            clipPath.addRoundRect(rectF, cornerRadiusPx, cornerRadiusPx, Path.Direction.CW)
            val save = canvas.save()
            canvas.clipPath(clipPath)
            canvas.drawRect(rectF, fillPaint)
            super.dispatchDraw(canvas)
            canvas.restoreToCount(save)
            borderPaint?.let { bp ->
                if (w > bp.strokeWidth && h > bp.strokeWidth) {
                    val inset = bp.strokeWidth / 2f
                    val innerRadius = (cornerRadiusPx - inset).coerceAtLeast(0f)
                    rectF.set(inset, inset, w - inset, h - inset)
                    canvas.drawRoundRect(rectF, innerRadius, innerRadius, bp)
                }
            }
        }
    }

    private class DashedDividerView(
        context: Context,
        color: Int,
        private val dashed: Boolean
    ) : View(context) {
        private val paint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            this.color = color
            style = Paint.Style.STROKE
            strokeWidth = 1.2f * UNIT_PX
            if (dashed) {
                pathEffect = DashPathEffect(floatArrayOf(5f * UNIT_PX, 4f * UNIT_PX), 0f)
            }
        }
        private val path = Path()

        override fun onDraw(canvas: Canvas) {
            super.onDraw(canvas)
            val cy = height / 2f
            path.reset()
            path.moveTo(0f, cy)
            path.lineTo(width.toFloat(), cy)
            canvas.drawPath(path, paint)
        }
    }

    private fun getOrCreateOfficialQrBitmap(): Bitmap? {
        cachedOfficialQr?.takeIf { !it.isRecycled }?.let { return it }
        synchronized(qrCacheLock) {
            cachedOfficialQr?.takeIf { !it.isRecycled }?.let { return it }
            return runCatching {
                val size = 256
                val hints = EnumMap<EncodeHintType, Any>(EncodeHintType::class.java).apply {
                    put(EncodeHintType.CHARACTER_SET, "UTF-8")
                    put(EncodeHintType.ERROR_CORRECTION, ErrorCorrectionLevel.M)
                    put(EncodeHintType.MARGIN, 1)
                }
                val matrix = QRCodeWriter().encode(OFFICIAL_WEBSITE_URL, BarcodeFormat.QR_CODE, size, size, hints)
                val pixels = IntArray(size * size)
                val dark = Color.parseColor("#0F172A")
                val light = Color.WHITE
                for (y in 0 until size) {
                    val rowOffset = y * size
                    for (x in 0 until size) {
                        pixels[rowOffset + x] = if (matrix.get(x, y)) dark else light
                    }
                }
                Bitmap.createBitmap(size, size, Bitmap.Config.ARGB_8888).apply {
                    setPixels(pixels, 0, size, 0, 0, size, size)
                }
            }.getOrNull()?.also { cachedOfficialQr = it }
        }
    }

    // =========================================================================
    // Streaming Page Export to Share Cache (FileProvider) & Gallery (MediaStore)
    // =========================================================================

    private fun nextUniqueStamp(): String {
        val ts = SimpleDateFormat("yyyyMMdd_HHmmss_SSS", Locale.US).format(Date())
        val seq = shareFileSeq.incrementAndGet() and 0xFFFF
        return "${ts}_${seq}"
    }

    private suspend fun renderAndWriteShareCacheStreaming(
        context: Context,
        payload: SharePayload,
        options: ShareOptions
    ): List<Uri> {
        val measured = buildMeasuredCard(context, payload, options)
        val stamp = nextUniqueStamp()
        val authority = "${context.packageName}.fileprovider"
        val sharedDir = withContext(Dispatchers.IO) {
            File(context.cacheDir, "shared").apply {
                mkdirs()
                val cutoff = System.currentTimeMillis() - 2L * 3600L * 1000L
                listFiles()?.forEach { f ->
                    if (f.isFile && f.name.startsWith("iflyterm_share_") && f.lastModified() < cutoff) {
                        runCatching { f.delete() }
                    }
                }
            }
        }
        val writtenFiles = ArrayList<File>(measured.pageCount)
        val uris = ArrayList<Uri>(measured.pageCount)
        try {
            for (idx in 0 until measured.pageCount) {
                val bmp = drawPageBitmap(measured, idx)
                try {
                    val suffix = if (measured.pageCount > 1) "_p${idx + 1}" else ""
                    val file = File(sharedDir, "iflyterm_share_${stamp}${suffix}.png")
                    withContext(Dispatchers.IO) {
                        FileOutputStream(file).use { out ->
                            if (!bmp.compress(Bitmap.CompressFormat.PNG, 100, out)) {
                                throw IOException("PNG 编码失败")
                            }
                        }
                    }
                    writtenFiles.add(file)
                    uris.add(FileProvider.getUriForFile(context, authority, file))
                } finally {
                    if (!bmp.isRecycled) bmp.recycle()
                }
            }
            return uris
        } catch (t: Throwable) {
            writtenFiles.forEach { f -> runCatching { f.delete() } }
            throw t
        }
    }

    private fun launchImageShareIntent(activity: Activity, uris: List<Uri>) {
        if (uris.isEmpty()) return
        val shareIntent = if (uris.size == 1) {
            Intent(Intent.ACTION_SEND).apply {
                type = "image/png"
                putExtra(Intent.EXTRA_STREAM, uris[0])
                clipData = ClipData.newUri(activity.contentResolver, "iFlyTerm Share", uris[0])
                addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
            }
        } else {
            val arrayList = ArrayList(uris)
            val clip = ClipData.newUri(activity.contentResolver, "iFlyTerm Share", arrayList[0]).apply {
                for (i in 1 until arrayList.size) {
                    addItem(ClipData.Item(arrayList[i]))
                }
            }
            Intent(Intent.ACTION_SEND_MULTIPLE).apply {
                type = "image/png"
                putParcelableArrayListExtra(Intent.EXTRA_STREAM, arrayList)
                clipData = clip
                addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
            }
        }
        val chooser = Intent.createChooser(shareIntent, "分享消息卡片").apply {
            addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
        }
        activity.startActivity(chooser)
    }

    private suspend fun renderAndSaveToGalleryStreaming(
        context: Context,
        payload: SharePayload,
        options: ShareOptions
    ): String {
        val measured = buildMeasuredCard(context, payload, options)
        val stamp = nextUniqueStamp()

        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            val resolver = context.contentResolver
            val insertedUris = ArrayList<Uri>(measured.pageCount)
            try {
                for (idx in 0 until measured.pageCount) {
                    val bmp = drawPageBitmap(measured, idx)
                    try {
                        val suffix = if (measured.pageCount > 1) "_p${idx + 1}" else ""
                        val displayName = "iFlyTerm_${stamp}${suffix}.png"
                        val uri = withContext(Dispatchers.IO) {
                            val values = ContentValues().apply {
                                put(MediaStore.Images.Media.DISPLAY_NAME, displayName)
                                put(MediaStore.Images.Media.MIME_TYPE, "image/png")
                                put(MediaStore.Images.Media.RELATIVE_PATH, "${Environment.DIRECTORY_PICTURES}/iFlyTerm")
                                put(MediaStore.Images.Media.IS_PENDING, 1)
                            }
                            val targetUri = resolver.insert(MediaStore.Images.Media.EXTERNAL_CONTENT_URI, values)
                                ?: throw IOException("无法创建相册文件")
                            try {
                                resolver.openOutputStream(targetUri)?.use { out ->
                                    if (!bmp.compress(Bitmap.CompressFormat.PNG, 100, out)) {
                                        throw IOException("PNG 编码失败")
                                    }
                                } ?: throw IOException("无法写入相册文件")
                                val done = ContentValues().apply {
                                    put(MediaStore.Images.Media.IS_PENDING, 0)
                                }
                                resolver.update(targetUri, done, null, null)
                                targetUri
                            } catch (e: Throwable) {
                                runCatching { resolver.delete(targetUri, null, null) }
                                throw e
                            }
                        }
                        insertedUris.add(uri)
                    } finally {
                        if (!bmp.isRecycled) bmp.recycle()
                    }
                }
                return if (measured.pageCount > 1) {
                    "已保存 ${measured.pageCount} 张图片到相册 Pictures/iFlyTerm"
                } else {
                    "已保存到相册 Pictures/iFlyTerm"
                }
            } catch (t: Throwable) {
                insertedUris.forEach { u -> runCatching { resolver.delete(u, null, null) } }
                throw t
            }
        }

        val dir = withContext(Dispatchers.IO) {
            File(
                context.getExternalFilesDir(Environment.DIRECTORY_PICTURES) ?: context.filesDir,
                "iFlyTerm"
            ).apply { mkdirs() }
        }
        val writtenFiles = ArrayList<File>(measured.pageCount)
        try {
            for (idx in 0 until measured.pageCount) {
                val bmp = drawPageBitmap(measured, idx)
                try {
                    val suffix = if (measured.pageCount > 1) "_p${idx + 1}" else ""
                    val file = File(dir, "iFlyTerm_${stamp}${suffix}.png")
                    withContext(Dispatchers.IO) {
                        FileOutputStream(file).use { out ->
                            if (!bmp.compress(Bitmap.CompressFormat.PNG, 100, out)) {
                                throw IOException("PNG 编码失败")
                            }
                        }
                    }
                    writtenFiles.add(file)
                } finally {
                    if (!bmp.isRecycled) bmp.recycle()
                }
            }
            val paths = writtenFiles.map { it.absolutePath }.toTypedArray()
            MediaScannerConnection.scanFile(context, paths, arrayOf("image/png"), null)
            return if (measured.pageCount > 1) {
                "已保存 ${measured.pageCount} 张图片到应用目录 ${dir.absolutePath}"
            } else {
                "已保存图片到应用目录 ${writtenFiles[0].absolutePath}"
            }
        } catch (t: Throwable) {
            writtenFiles.forEach { f -> runCatching { f.delete() } }
            throw t
        }
    }
}
