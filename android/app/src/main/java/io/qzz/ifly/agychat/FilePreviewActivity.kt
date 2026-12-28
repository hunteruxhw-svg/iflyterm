package io.qzz.ifly.agychat

import android.content.ClipData
import android.content.ClipboardManager
import android.content.ContentValues
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.Environment
import android.provider.MediaStore
import android.view.View
import android.webkit.MimeTypeMap
import android.widget.Toast
import androidx.appcompat.app.AppCompatActivity
import androidx.core.content.ContextCompat
import androidx.core.content.FileProvider
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import io.noties.markwon.AbstractMarkwonPlugin
import io.noties.markwon.Markwon
import io.noties.markwon.MarkwonConfiguration
import io.noties.markwon.ext.strikethrough.StrikethroughPlugin
import com.google.android.material.snackbar.Snackbar
import io.qzz.ifly.agychat.data.DownloadTaskStore
import io.qzz.ifly.agychat.databinding.ActivityFilePreviewBinding
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.ByteArrayOutputStream
import java.io.File
import java.io.FileOutputStream
import java.io.IOException
import java.nio.charset.StandardCharsets
import java.util.Locale

class FilePreviewActivity : AppCompatActivity() {
    companion object {
        const val EXTRA_HOST_ID = "host_id"
        const val EXTRA_REMOTE_PATH = "remote_path"
        const val EXTRA_LOCAL_URI = "local_uri"
        const val EXTRA_FILE_NAME = "file_name"
        const val EXTRA_FORCE_IMAGE = "force_image"
        const val EXTRA_ALLOW_QUOTE = "allow_quote"
        const val EXTRA_QUOTED_PATH = "quoted_path"
        private const val MAX_TEXT_PREVIEW_BYTES = 1024 * 1024 // 1 MB cap for smooth mobile rendering
        private const val MAX_IMAGE_PREVIEW_BYTES = 12 * 1024 * 1024 // 12 MB cap for safe image decoding
        private const val MAX_IMAGE_EDGE_PX = 3072
    }

    private data class ReadResult(val bytes: ByteArray, val truncated: Boolean)

    private lateinit var binding: ActivityFilePreviewBinding
    private lateinit var markwon: Markwon
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main)

    private var boundHostId: String = ""
    private var boundEpoch: Long = 0L
    private var remotePath: String = ""
    private var localUriStr: String = ""
    private var fileName: String = "文件"
    private var forceImage: Boolean = false
    private var allowQuote: Boolean = false
    private var imageBaseMeta: String = ""
    private var rawText: String = ""
    private var loadedBytes: ByteArray? = null
    private var loadedTruncated: Boolean = false
    private var isSharing: Boolean = false
    private var isMarkdownFile: Boolean = false
    private var showMarkdownRendered: Boolean = true
    private var highlightedCache: CharSequence? = null

    private val hostSwitchListener = object : HostSwitchListener {
        override fun onHostSwitched(newHostId: String, newEpoch: Long) {
            if (remotePath.isNotBlank() && !isFinishing && !isDestroyed) {
                finish()
            }
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val app = AgyChatApp.instance
        remotePath = intent.getStringExtra(EXTRA_REMOTE_PATH).orEmpty()
        localUriStr = intent.getStringExtra(EXTRA_LOCAL_URI).orEmpty()
        forceImage = intent.getBooleanExtra(EXTRA_FORCE_IMAGE, false)
        allowQuote = intent.getBooleanExtra(EXTRA_ALLOW_QUOTE, false)
        if (remotePath.isNotBlank()) {
            boundHostId = intent.getStringExtra(EXTRA_HOST_ID).orEmpty().ifBlank { app.getActiveHostId() }
            boundEpoch = app.currentHostEpoch()
            if (boundHostId.isNotBlank() && boundHostId != app.getActiveHostId()) {
                finish()
                return
            }
            app.addHostSwitchListener(hostSwitchListener)
        }

        WindowCompat.setDecorFitsSystemWindows(window, false)
        ThemeHelper.applySystemBars(this)
        binding = ActivityFilePreviewBinding.inflate(layoutInflater)
        setContentView(binding.root)

        val baseTop = binding.appBarPreview.paddingTop
        ViewCompat.setOnApplyWindowInsetsListener(binding.rootPreview) { _, insets ->
            val topBars = insets.getInsets(
                WindowInsetsCompat.Type.statusBars() or WindowInsetsCompat.Type.displayCutout()
            )
            val navBars = insets.getInsets(WindowInsetsCompat.Type.navigationBars())
            binding.appBarPreview.setPadding(
                binding.appBarPreview.paddingLeft,
                baseTop + topBars.top,
                binding.appBarPreview.paddingRight,
                binding.appBarPreview.paddingBottom
            )
            binding.rootPreview.setPadding(
                binding.rootPreview.paddingLeft,
                binding.rootPreview.paddingTop,
                binding.rootPreview.paddingRight,
                navBars.bottom
            )
            WindowInsetsCompat.CONSUMED
        }
        ViewCompat.requestApplyInsets(binding.rootPreview)

        fileName = intent.getStringExtra(EXTRA_FILE_NAME).orEmpty().ifBlank {
            remotePath.substringBefore('#').substringAfterLast('/').substringAfterLast('\\')
                .ifBlank { if (forceImage) "图片预览" else "文件" }
        }
        isMarkdownFile = CodeHighlighter.isMarkdown(fileName)

        binding.tvPreviewTitle.text = fileName
        binding.btnPreviewBack.setOnClickListener { finish() }
        binding.btnPreviewCopy.setOnClickListener { copyFullText() }
        binding.btnPreviewDownload.visibility = if (remotePath.isNotBlank()) View.VISIBLE else View.GONE
        binding.btnPreviewDownload.setOnClickListener { saveRemoteFileToDownloads() }
        binding.btnPreviewShare.setOnClickListener { shareCurrentFile() }
        binding.btnPreviewMore.setOnClickListener { showPreviewMoreMenu() }
        binding.btnToggleMode.setOnClickListener {
            showMarkdownRendered = !showMarkdownRendered
            renderTextContent()
        }

        markwon = Markwon.builder(this)
            .usePlugin(StrikethroughPlugin.create())
            .usePlugin(object : AbstractMarkwonPlugin() {
                override fun configureConfiguration(builder: MarkwonConfiguration.Builder) {
                    builder.linkResolver { view, link ->
                        val trimmed = link.trim()
                        if (trimmed.startsWith("file://", ignoreCase = true) ||
                            Regex("^[A-Za-z]:[/\\\\].+").matches(trimmed) ||
                            (trimmed.startsWith("/") && !trimmed.startsWith("//"))
                        ) {
                            val nextName = trimmed.substringBefore('#').substringAfterLast('/').substringAfterLast('\\')
                            if (CodeHighlighter.isPreviewableText(nextName) || CodeHighlighter.isImage(nextName)) {
                                startActivity(Intent(view.context, FilePreviewActivity::class.java).apply {
                                    putExtra(EXTRA_HOST_ID, boundHostId)
                                    putExtra(EXTRA_REMOTE_PATH, trimmed)
                                    putExtra(EXTRA_FILE_NAME, nextName)
                                })
                                return@linkResolver
                            }
                        }
                        val parsed = runCatching { Uri.parse(trimmed) }.getOrNull()
                        val scheme = parsed?.scheme?.lowercase().orEmpty()
                        if (scheme != "http" && scheme != "https" && scheme != "mailto") {
                            Toast.makeText(view.context, "已拦截不支持的链接协议: $scheme", Toast.LENGTH_SHORT).show()
                            return@linkResolver
                        }
                        runCatching {
                            view.context.startActivity(Intent(Intent.ACTION_VIEW, parsed))
                        }.onFailure {
                            Toast.makeText(view.context, "无法打开链接: ${it.message}", Toast.LENGTH_SHORT).show()
                        }
                    }
                }
            })
            .build()

        loadFileContent()
    }

    override fun onStart() {
        super.onStart()
        if (remotePath.isNotBlank()) {
            val app = AgyChatApp.instance
            if (app.getActiveHostId() != boundHostId || app.currentHostEpoch() != boundEpoch) {
                finish()
            }
        }
    }

    override fun onDestroy() {
        AgyChatApp.instance.removeHostSwitchListener(hostSwitchListener)
        super.onDestroy()
        scope.cancel()
    }

    private fun loadFileContent() {
        binding.viewPreviewLoading.visibility = View.VISIBLE
        scope.launch {
            try {
                val localMime = if (localUriStr.isNotBlank()) {
                    runCatching { contentResolver.getType(Uri.parse(localUriStr)) }.getOrNull().orEmpty()
                } else {
                    ""
                }
                val isImg = forceImage ||
                    CodeHighlighter.isImage(fileName) ||
                    localMime.startsWith("image/", ignoreCase = true)

                if (isImg && localUriStr.isNotBlank()) {
                    val uri = Uri.parse(localUriStr)
                    val (resolvedName, localSize, bmp) = withContext(Dispatchers.IO) {
                        val name = if (fileName.isBlank() || fileName == "文件" || fileName == "图片预览") {
                            ChatImageHelper.queryImageDisplayName(this@FilePreviewActivity, uri)
                        } else {
                            fileName
                        }
                        val sz = ChatImageHelper.queryUriFileSize(this@FilePreviewActivity, uri)
                        val decoded = ChatImageHelper.decodeOrientedBitmapFromUri(
                            this@FilePreviewActivity,
                            uri,
                            MAX_IMAGE_EDGE_PX
                        )
                        Triple(name, sz, decoded)
                    }
                    binding.viewPreviewLoading.visibility = View.GONE
                    if (resolvedName.isNotBlank() && resolvedName != fileName) {
                        fileName = resolvedName
                        binding.tvPreviewTitle.text = fileName
                    }
                    if (bmp != null) {
                        showImageBitmap(bmp, localSize)
                        return@launch
                    }
                    throw IOException("无法解码该本地图片")
                }

                val maxBytes = if (isImg) MAX_IMAGE_PREVIEW_BYTES else MAX_TEXT_PREVIEW_BYTES
                val readRes = withContext(Dispatchers.IO) { readFileBytesCapped(maxBytes) }
                val bytes = readRes.bytes
                loadedBytes = bytes
                loadedTruncated = readRes.truncated
                binding.viewPreviewLoading.visibility = View.GONE

                if (isImg) {
                    if (readRes.truncated) {
                        throw IOException("图片体积超过 12 MB，请点击右上角下载保存后使用系统相册查看")
                    }
                    val bmp = withContext(Dispatchers.Default) {
                        ChatImageHelper.decodeOrientedBitmap(bytes, MAX_IMAGE_EDGE_PX)
                    }
                    if (bmp != null) {
                        showImageBitmap(bmp, bytes.size.toLong())
                        return@launch
                    } else if (forceImage || localMime.startsWith("image/", ignoreCase = true)) {
                        throw IOException("无法解码该图片格式")
                    }
                }

                val truncated = readRes.truncated
                rawText = String(bytes, StandardCharsets.UTF_8)
                val lineCount = rawText.count { it == '\n' } + 1
                val ext = CodeHighlighter.extOf(fileName).uppercase(Locale.ROOT).ifBlank { "TEXT" }
                binding.tvPreviewMeta.text = buildString {
                    append("$ext · $lineCount 行 · ${formatSize(bytes.size.toLong())}")
                    if (truncated) append("（已截断前 1MB）")
                }

                if (isMarkdownFile) {
                    binding.btnToggleMode.visibility = View.VISIBLE
                    showMarkdownRendered = true
                } else {
                    binding.btnToggleMode.visibility = View.GONE
                    showMarkdownRendered = false
                }
                renderTextContent()
            } catch (e: CancellationException) {
                throw e
            } catch (t: Throwable) {
                if (isFinishing || isDestroyed || t is HostSwitchingException) return@launch
                binding.viewPreviewLoading.visibility = View.VISIBLE
                binding.tvLoadingHint.text = "加载失败：${t.message}"
                binding.tvPreviewMeta.text = "加载失败"
            }
        }
    }

    private class PreviewCapReachedException : IOException("preview_cap_reached")

    private fun showImageBitmap(bmp: android.graphics.Bitmap, byteSize: Long) {
        imageBaseMeta = if (byteSize >= 0L) {
            "${bmp.width}×${bmp.height} · ${formatSize(byteSize)}"
        } else {
            "${bmp.width}×${bmp.height}"
        }
        binding.tvPreviewMeta.text = imageBaseMeta
        binding.btnPreviewCopy.visibility = View.GONE
        binding.imagePreviewContainer.visibility = View.VISIBLE
        binding.ivPreviewImage.onScaleChanged = { scale ->
            binding.tvPreviewMeta.text = if (scale >= 1.05f) {
                String.format(Locale.US, "%s · %.1f×", imageBaseMeta, scale)
            } else {
                imageBaseMeta
            }
        }
        binding.ivPreviewImage.setImageBitmap(bmp)
    }

    private fun readFileBytesCapped(maxBytes: Int): ReadResult {
        if (localUriStr.isNotBlank()) {
            val uri = Uri.parse(localUriStr)
            contentResolver.openInputStream(uri)?.use { input ->
                val baos = ByteArrayOutputStream()
                val buf = ByteArray(16 * 1024)
                var total = 0
                var truncated = false
                while (true) {
                    val n = input.read(buf)
                    if (n <= 0) break
                    val remaining = maxBytes - total
                    if (n > remaining) {
                        if (remaining > 0) baos.write(buf, 0, remaining)
                        truncated = true
                        break
                    }
                    baos.write(buf, 0, n)
                    total += n
                }
                return ReadResult(baos.toByteArray(), truncated)
            } ?: throw IOException("无法读取本地文件")
        }
        if (remotePath.isNotBlank()) {
            val baos = ByteArrayOutputStream()
            var activeCall: okhttp3.Call? = null
            var truncated = false
            val cappedOut = object : java.io.OutputStream() {
                private var written = 0
                override fun write(b: Int) {
                    if (written >= maxBytes) {
                        truncated = true
                        activeCall?.cancel()
                        throw PreviewCapReachedException()
                    }
                    baos.write(b)
                    written++
                }
                override fun write(b: ByteArray, off: Int, len: Int) {
                    val remaining = maxBytes - written
                    if (len > remaining) {
                        if (remaining > 0) {
                            baos.write(b, off, remaining)
                            written += remaining
                        }
                        truncated = true
                        activeCall?.cancel()
                        throw PreviewCapReachedException()
                    }
                    baos.write(b, off, len)
                    written += len
                }
            }
            try {
                AgyChatApp.instance.api.downloadFile(
                    remotePath = remotePath,
                    outputFactory = { _, _ -> cappedOut },
                    onProgress = { _, _ -> },
                    onCallCreated = { activeCall = it },
                    hostTag = HostTag(boundHostId, boundEpoch)
                )
            } catch (_: PreviewCapReachedException) {
                // Intentionally stopped early once preview cap reached.
            } catch (t: Throwable) {
                if (!truncated) throw t
            }
            return ReadResult(baos.toByteArray(), truncated)
        }
        throw IOException("未指定文件路径")
    }

    private fun renderTextContent() {
        if (isMarkdownFile && showMarkdownRendered) {
            binding.btnToggleMode.text = "源码"
            binding.scrollCodeVertical.visibility = View.GONE
            binding.scrollMarkdown.visibility = View.VISIBLE
            renderMarkdownBlocks(rawText)
        } else {
            if (isMarkdownFile) {
                binding.btnToggleMode.text = "渲染"
            }
            binding.scrollMarkdown.visibility = View.GONE
            binding.scrollCodeVertical.visibility = View.VISIBLE
            val cached = highlightedCache
            if (cached != null) {
                binding.tvCodeBody.text = cached
            } else {
                binding.tvCodeBody.text = rawText
                val isNight = ThemeHelper.isNightMode(this)
                scope.launch {
                    val highlighted = withContext(Dispatchers.Default) {
                        CodeHighlighter.highlightWithLineNumbers(rawText, fileName, isNight)
                    }
                    highlightedCache = highlighted
                    binding.tvCodeBody.text = highlighted
                }
            }
        }
    }

    private fun renderMarkdownBlocks(markdown: String) {
        val container = binding.llMarkdownBlocks
        container.removeAllViews()
        val dp = resources.displayMetrics.density
        val onCopy: (String) -> Unit = { txt ->
            val cm = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
            cm.setPrimaryClip(ClipData.newPlainText("markdown", txt))
            Toast.makeText(this, "已复制到剪贴板", Toast.LENGTH_SHORT).show()
        }
        val onOpenUrl: (String) -> Unit = { url ->
            runCatching { startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(url))) }
        }
        val segments = MarkdownRichSegmenter.splitSegments(markdown)
        segments.forEachIndexed { idx, seg ->
            val topMarginPx = if (idx > 0) (10 * dp).toInt() else 0
            when (seg) {
                is MarkdownRichSegmenter.Segment.Prose -> {
                    val tv = android.widget.TextView(this).apply {
                        setTextColor(ContextCompat.getColor(this@FilePreviewActivity, R.color.text_primary))
                        highlightColor = ContextCompat.getColor(this@FilePreviewActivity, R.color.text_highlight)
                        textSize = 15f
                        setLineSpacing(0f, 1.35f)
                        setTextIsSelectable(true)
                    }
                    markwon.setMarkdown(tv, seg.markdown)
                    SelectableLinkMovementMethod.applyTo(tv, onOpenUrl)
                    container.addView(
                        tv,
                        android.widget.LinearLayout.LayoutParams(
                            android.view.ViewGroup.LayoutParams.MATCH_PARENT,
                            android.view.ViewGroup.LayoutParams.WRAP_CONTENT
                        ).apply { topMargin = topMarginPx }
                    )
                }
                is MarkdownRichSegmenter.Segment.Code -> {
                    val card = android.widget.LinearLayout(this).apply {
                        orientation = android.widget.LinearLayout.VERTICAL
                        setBackgroundResource(R.drawable.bg_code_card)
                    }
                    val header = android.widget.LinearLayout(this).apply {
                        orientation = android.widget.LinearLayout.HORIZONTAL
                        gravity = android.view.Gravity.CENTER_VERTICAL
                        setBackgroundColor(ContextCompat.getColor(this@FilePreviewActivity, R.color.bg_code_header))
                        setPadding((10 * dp).toInt(), (5 * dp).toInt(), (10 * dp).toInt(), (5 * dp).toInt())
                    }
                    header.addView(
                        android.widget.TextView(this).apply {
                            text = seg.lang.ifBlank { "CODE" }.uppercase(Locale.US)
                            textSize = 10.5f
                            setTextColor(ContextCompat.getColor(this@FilePreviewActivity, R.color.text_muted))
                        },
                        android.widget.LinearLayout.LayoutParams(0, android.view.ViewGroup.LayoutParams.WRAP_CONTENT, 1f)
                    )
                    header.addView(
                        android.widget.TextView(this).apply {
                            text = "复制"
                            textSize = 11.5f
                            setTextColor(ContextCompat.getColor(this@FilePreviewActivity, R.color.accent_blue))
                            setPadding((8 * dp).toInt(), (2 * dp).toInt(), (4 * dp).toInt(), (2 * dp).toInt())
                            setOnClickListener { onCopy(seg.code) }
                        }
                    )
                    card.addView(header)
                    val hScroll = android.widget.HorizontalScrollView(this).apply {
                        isHorizontalScrollBarEnabled = true
                        addView(android.widget.TextView(this@FilePreviewActivity).apply {
                            text = seg.code
                            typeface = android.graphics.Typeface.MONOSPACE
                            textSize = 12.5f
                            setLineSpacing(0f, 1.25f)
                            setTextColor(ContextCompat.getColor(this@FilePreviewActivity, R.color.text_code_block))
                            highlightColor = ContextCompat.getColor(this@FilePreviewActivity, R.color.text_highlight)
                            setTextIsSelectable(true)
                            setPadding((11 * dp).toInt(), (8 * dp).toInt(), (11 * dp).toInt(), (10 * dp).toInt())
                        })
                    }
                    card.addView(hScroll)
                    container.addView(
                        card,
                        android.widget.LinearLayout.LayoutParams(
                            android.view.ViewGroup.LayoutParams.MATCH_PARENT,
                            android.view.ViewGroup.LayoutParams.WRAP_CONTENT
                        ).apply { topMargin = topMarginPx }
                    )
                }
                is MarkdownRichSegmenter.Segment.Table -> {
                    val tableCard = MarkdownTableRenderer.createTableCard(
                        context = this,
                        table = seg,
                        markwon = markwon,
                        onOpenUrl = onOpenUrl,
                        onCopyMarkdown = onCopy
                    )
                    container.addView(
                        tableCard,
                        android.widget.LinearLayout.LayoutParams(
                            android.view.ViewGroup.LayoutParams.MATCH_PARENT,
                            android.view.ViewGroup.LayoutParams.WRAP_CONTENT
                        ).apply { topMargin = topMarginPx }
                    )
                }
            }
        }
    }

    private fun copyFullText() {
        if (rawText.isEmpty()) return
        val cm = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
        cm.setPrimaryClip(ClipData.newPlainText(fileName, rawText))
        Toast.makeText(this, "已复制全文到剪贴板", Toast.LENGTH_SHORT).show()
    }

    private fun shareCurrentFile() {
        if (isSharing) return
        if (loadedBytes == null && localUriStr.isBlank() && remotePath.isBlank()) {
            Toast.makeText(this, "文件尚未加载完成", Toast.LENGTH_SHORT).show()
            return
        }
        isSharing = true
        binding.btnPreviewShare.isEnabled = false
        val needFullDownload = loadedTruncated || loadedBytes == null
        if (needFullDownload && remotePath.isNotBlank()) {
            Toast.makeText(this, "正在准备完整文件用于分享...", Toast.LENGTH_SHORT).show()
        }
        scope.launch {
            try {
                val outFile = withContext(Dispatchers.IO) { prepareShareFile(needFullDownload) }
                val ext = outFile.extension.lowercase(Locale.ROOT)
                val mime = MimeTypeMap.getSingleton().getMimeTypeFromExtension(ext) ?: when {
                    forceImage || CodeHighlighter.isImage(outFile.name) -> "image/*"
                    CodeHighlighter.isPreviewableText(outFile.name) -> "text/plain"
                    else -> "application/octet-stream"
                }
                val contentUri = FileProvider.getUriForFile(
                    this@FilePreviewActivity,
                    "${packageName}.fileprovider",
                    outFile
                )
                val shareIntent = Intent(Intent.ACTION_SEND).apply {
                    type = mime
                    putExtra(Intent.EXTRA_STREAM, contentUri)
                    putExtra(Intent.EXTRA_SUBJECT, outFile.name)
                    clipData = ClipData.newRawUri(outFile.name, contentUri)
                    addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
                }
                startActivity(Intent.createChooser(shareIntent, "分享 ${outFile.name}"))
            } catch (ce: CancellationException) {
                throw ce
            } catch (t: Throwable) {
                Toast.makeText(this@FilePreviewActivity, "分享失败：${t.message}", Toast.LENGTH_LONG).show()
            } finally {
                isSharing = false
                binding.btnPreviewShare.isEnabled = true
            }
        }
    }

    private fun prepareShareFile(needFullDownload: Boolean): File {
        val sharedDir = File(cacheDir, "shared").apply { mkdirs() }
        // Evict stale temporary shared files older than 2 hours.
        val cutoff = System.currentTimeMillis() - 2L * 3600L * 1000L
        sharedDir.listFiles()?.forEach { f ->
            if (f.isFile && f.lastModified() < cutoff) {
                runCatching { f.delete() }
            }
        }
        val safeName = fileName
            .substringAfterLast('/')
            .substringAfterLast('\\')
            .replace(Regex("""[<>:"/\\|?*\x00-\x1F]"""), "_")
            .trim()
            .let { if (it.isBlank() || it == "." || it == "..") "shared_file.txt" else it }
        val outFile = File(sharedDir, safeName)
        if (!outFile.canonicalPath.startsWith(sharedDir.canonicalPath + File.separator)) {
            throw IOException("非法文件名")
        }
        val cached = loadedBytes
        if (!needFullDownload && cached != null) {
            FileOutputStream(outFile).use { it.write(cached) }
            return outFile
        }
        if (localUriStr.isNotBlank()) {
            contentResolver.openInputStream(Uri.parse(localUriStr))?.use { input ->
                FileOutputStream(outFile).use { output -> input.copyTo(output) }
            } ?: throw IOException("无法读取本地文件")
            return outFile
        }
        if (remotePath.isNotBlank()) {
            try {
                AgyChatApp.instance.api.downloadFile(
                    remotePath = remotePath,
                    outputFactory = { _, _ -> FileOutputStream(outFile) },
                    onProgress = { _, _ -> },
                    hostTag = HostTag(boundHostId, boundEpoch)
                )
            } catch (t: Throwable) {
                runCatching { outFile.delete() }
                throw t
            }
            return outFile
        }
        throw IOException("无可用文件源")
    }

    private fun showPreviewMoreMenu() {
        val fileItems = mutableListOf<GlobalMoreSheetHelper.MenuItem>()
        if (remotePath.isNotBlank()) {
            if (allowQuote) {
                fileItems.add(
                    GlobalMoreSheetHelper.MenuItem.Action(
                        title = "引用路径到对话",
                        subtitle = "一键将电脑文件路径插入对话输入框"
                    ) {
                        setResult(
                            RESULT_OK,
                            Intent().apply {
                                putExtra(EXTRA_HOST_ID, boundHostId)
                                putExtra(EXTRA_QUOTED_PATH, remotePath)
                            }
                        )
                        finish()
                    }
                )
            }
            fileItems.add(
                GlobalMoreSheetHelper.MenuItem.Action(
                    title = "复制电脑路径",
                    subtitle = remotePath
                ) {
                    val cm = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
                    cm.setPrimaryClip(ClipData.newPlainText("remote_path", remotePath))
                    Toast.makeText(this, "已复制电脑路径", Toast.LENGTH_SHORT).show()
                }
            )
            fileItems.add(
                GlobalMoreSheetHelper.MenuItem.Action(
                    title = "保存到下载目录",
                    subtitle = "保存至手机 Download/iFlyTerm/"
                ) { saveRemoteFileToDownloads() }
            )
        }
        if (rawText.isNotEmpty()) {
            fileItems.add(
                GlobalMoreSheetHelper.MenuItem.Action(
                    title = "复制全文内容"
                ) { copyFullText() }
            )
        }
        fileItems.add(
            GlobalMoreSheetHelper.MenuItem.Action(
                title = "分享文件"
            ) { shareCurrentFile() }
        )
        fileItems.add(
            GlobalMoreSheetHelper.MenuItem.Action(
                title = "下载管理",
                subtitle = "查看断点下载进度与本地文件"
            ) {
                startActivity(Intent(this, DownloadManagerActivity::class.java))
            }
        )

        GlobalMoreSheetHelper.show(
            context = this,
            scope = scope,
            pageSubtitle = "文件预览 · $fileName",
            pageGroups = listOf(
                GlobalMoreSheetHelper.MenuGroup(title = "当前文件", items = fileItems)
            ),
            includeDownloadsShortcut = false
        )
    }

    private fun saveRemoteFileToDownloads() {
        if (remotePath.isBlank()) return
        val knownBytes = when {
            !loadedTruncated && loadedBytes != null -> loadedBytes!!.size.toLong()
            else -> AgyChatApp.instance.api.getCachedFileSize(boundHostId, remotePath)?.takeIf { it > 0L } ?: -1L
        }
        val task = DownloadTaskStore.enqueue(this, remotePath, fileName, knownBytes)
        val tip = if (task.downloadedBytes > 0L) {
            "继续断点续传：${task.fileName}（已下 ${DownloadTaskStore.formatBytes(task.downloadedBytes)}）"
        } else {
            "已加入后台下载：${task.fileName}"
        }
        Snackbar.make(binding.rootPreview, tip, Snackbar.LENGTH_LONG)
            .setAction("下载管理") {
                startActivity(Intent(this, DownloadManagerActivity::class.java))
            }
            .show()
    }

    private fun formatSize(bytes: Long): String = when {
        bytes >= 1024L * 1024L -> String.format(Locale.US, "%.2f MB", bytes / (1024.0 * 1024.0))
        bytes >= 1024L -> String.format(Locale.US, "%.1f KB", bytes / 1024.0)
        else -> "$bytes B"
    }
}
