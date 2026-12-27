package io.qzz.ifly.agychat

import android.content.Intent
import android.net.Uri
import android.os.Bundle
import android.view.LayoutInflater
import android.view.View
import android.view.ViewGroup
import android.widget.Toast
import androidx.appcompat.app.AppCompatActivity
import androidx.core.content.ContextCompat
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.recyclerview.widget.LinearLayoutManager
import androidx.recyclerview.widget.RecyclerView
import io.qzz.ifly.agychat.data.AppUpdateManager
import io.qzz.ifly.agychat.data.DownloadTask
import io.qzz.ifly.agychat.data.DownloadTaskStore
import io.qzz.ifly.agychat.data.HostStore
import io.qzz.ifly.agychat.databinding.ActivityDownloadsBinding
import io.qzz.ifly.agychat.databinding.ItemDownloadTaskBinding
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.File

class DownloadManagerActivity : AppCompatActivity() {
    companion object {
        const val EXTRA_HIGHLIGHT_TASK_ID = "highlight_task_id"
    }

    private lateinit var binding: ActivityDownloadsBinding
    private lateinit var adapter: DownloadTaskAdapter
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main)

    private val storeListener: () -> Unit = {
        if (!isFinishing && !isDestroyed) {
            refreshList()
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        WindowCompat.setDecorFitsSystemWindows(window, false)
        ThemeHelper.applySystemBars(this)
        binding = ActivityDownloadsBinding.inflate(layoutInflater)
        setContentView(binding.root)

        val baseTop = binding.appBarDownloads.paddingTop
        val baseListBottom = binding.rvDownloads.paddingBottom
        ViewCompat.setOnApplyWindowInsetsListener(binding.rootDownloads) { _, insets ->
            val bars = insets.getInsets(
                WindowInsetsCompat.Type.systemBars() or WindowInsetsCompat.Type.displayCutout()
            )
            binding.appBarDownloads.setPadding(
                binding.appBarDownloads.paddingLeft,
                baseTop + bars.top,
                binding.appBarDownloads.paddingRight,
                binding.appBarDownloads.paddingBottom
            )
            binding.rvDownloads.setPadding(
                binding.rvDownloads.paddingLeft,
                binding.rvDownloads.paddingTop,
                binding.rvDownloads.paddingRight,
                baseListBottom + bars.bottom
            )
            WindowInsetsCompat.CONSUMED
        }
        ViewCompat.requestApplyInsets(binding.rootDownloads)

        DownloadTaskStore.init(this)

        adapter = DownloadTaskAdapter(
            onPause = { task -> DownloadTaskStore.pause(this, task.id) },
            onResume = { task -> handleResumeClick(task) },
            onPrimaryCompleted = { task -> openCompletedPrimary(task) },
            onOpenExternal = { task -> openExternal(task) },
            onOpenReleasePage = { task -> openReleasePage(task) },
            onDelete = { task -> confirmDelete(task) }
        )
        binding.rvDownloads.layoutManager = LinearLayoutManager(this)
        binding.rvDownloads.adapter = adapter
        binding.rvDownloads.itemAnimator = null

        binding.btnDownloadsBack.setOnClickListener { finish() }
        binding.btnClearCompleted.setOnClickListener {
            confirmClearCompleted()
        }
        binding.btnDownloadsMore.setOnClickListener {
            GlobalMoreSheetHelper.show(
                context = this,
                scope = scope,
                pageSubtitle = "下载管理 · 本地文件与设置",
                pageGroups = listOf(
                    GlobalMoreSheetHelper.MenuGroup(
                        title = "下载管理",
                        items = listOf(
                            GlobalMoreSheetHelper.MenuItem.Action(
                                title = "清理已完成记录",
                                subtitle = "仅清除列表记录，不删除本地文件"
                            ) { confirmClearCompleted() }
                        )
                    )
                ),
                includeDownloadsShortcut = false
            )
        }

        refreshList()
    }

    private fun confirmClearCompleted() {
        ThemeHelper.showConfirmSheet(
            context = this,
            title = "清理已完成记录？",
            message = "仅清除列表中的已完成记录，不会删除手机上已保存的文件。",
            positiveText = "清理记录",
            onPositive = { DownloadTaskStore.clearCompleted(this) }
        )
    }

    override fun onStart() {
        super.onStart()
        DownloadTaskStore.addListener(storeListener)
        refreshList()
    }

    override fun onStop() {
        DownloadTaskStore.removeListener(storeListener)
        super.onStop()
    }

    override fun onDestroy() {
        scope.cancel()
        super.onDestroy()
    }

    private fun refreshList() {
        val list = DownloadTaskStore.listTasks()
        adapter.submit(list)
        val active = list.count { it.status == DownloadTask.STATUS_DOWNLOADING }
        val done = list.count { it.status == DownloadTask.STATUS_COMPLETED }
        binding.tvDownloadsSummary.text = when {
            active > 0 -> "正在下载 $active 个文件 · 已完成 $done 个"
            list.isNotEmpty() -> "共 ${list.size} 项（已完成 $done 个）· Download/iFlyTerm/"
            else -> "保存目录：Download/iFlyTerm/"
        }
        binding.tvDownloadsEmpty.visibility = if (list.isEmpty()) View.VISIBLE else View.GONE
        binding.btnClearCompleted.visibility = if (done > 0) View.VISIBLE else View.GONE
    }

    private fun openCompletedPrimary(task: DownloadTask) {
        val uri = DownloadTaskStore.resolveOpenUri(this, task)
        if (uri == null) {
            Toast.makeText(this, "本地文件不存在，可能已被移动或删除", Toast.LENGTH_LONG).show()
            return
        }
        val canPreview = CodeHighlighter.isPreviewableText(task.fileName) || CodeHighlighter.isImage(task.fileName)
        if (canPreview) {
            startActivity(Intent(this, FilePreviewActivity::class.java).apply {
                putExtra(FilePreviewActivity.EXTRA_LOCAL_URI, uri.toString())
                putExtra(FilePreviewActivity.EXTRA_FILE_NAME, task.fileName)
            })
            return
        }
        openExternal(task)
    }

    private fun openExternal(task: DownloadTask) {
        if (task.sourceType == DownloadTask.SOURCE_APP_UPDATE) {
            verifyAndInstallAppUpdate(task)
            return
        }
        launchOpenUri(task)
    }

    private fun verifyAndInstallAppUpdate(task: DownloadTask) {
        val localFile = if (task.localPath.isNotBlank()) File(task.localPath) else null
        if (localFile == null || !localFile.isFile) {
            Toast.makeText(this, "更新安装包已失效，请重新下载", Toast.LENGTH_LONG).show()
            return
        }
        val expectedSha = task.updateExpectedSha256.trim()
        if (expectedSha.length != 64) {
            Toast.makeText(this, "缺少权威 SHA-256 校验值，已拒绝不安全安装", Toast.LENGTH_LONG).show()
            return
        }
        Toast.makeText(this, "正在复核安装包 SHA-256...", Toast.LENGTH_SHORT).show()
        scope.launch {
            val matched = withContext(Dispatchers.IO) {
                runCatching { AppUpdateManager.sha256File(localFile) }.getOrDefault("")
                    .equals(expectedSha, ignoreCase = true)
            }
            if (isFinishing || isDestroyed) return@launch
            if (!matched) {
                Toast.makeText(this@DownloadManagerActivity, "SHA-256 校验失败，安装包可能已被篡改，已阻止安装", Toast.LENGTH_LONG).show()
                return@launch
            }
            AppUpdateManager.launchApkInstaller(this@DownloadManagerActivity, localFile)
        }
    }

    private fun launchOpenUri(task: DownloadTask) {
        val uri = DownloadTaskStore.resolveOpenUri(this, task)
        if (uri == null) {
            Toast.makeText(this, "本地文件不存在", Toast.LENGTH_SHORT).show()
            return
        }
        val isApk = task.fileName.endsWith(".apk", ignoreCase = true)
        if (isApk && android.os.Build.VERSION.SDK_INT >= android.os.Build.VERSION_CODES.O &&
            !packageManager.canRequestPackageInstalls()
        ) {
            Toast.makeText(this, "请先授予「安装未知应用」权限后再次点击安装", Toast.LENGTH_LONG).show()
            runCatching {
                startActivity(
                    Intent(
                        android.provider.Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                        android.net.Uri.parse("package:$packageName")
                    )
                )
            }
            return
        }
        val resolvedMime = when {
            isApk -> "application/vnd.android.package-archive"
            CodeHighlighter.isPreviewableText(task.fileName) -> "text/plain"
            task.mimeType.isNotBlank() && task.mimeType != "application/octet-stream" -> task.mimeType
            else -> "*/*"
        }
        val intent = Intent(Intent.ACTION_VIEW).apply {
            setDataAndType(uri, resolvedMime)
            addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_ACTIVITY_NEW_TASK)
        }
        try {
            startActivity(intent)
        } catch (_: Throwable) {
            runCatching {
                val fallback = Intent(Intent.ACTION_VIEW).apply {
                    setDataAndType(uri, "*/*")
                    addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_ACTIVITY_NEW_TASK)
                }
                startActivity(Intent.createChooser(fallback, "选择打开方式"))
            }.onFailure {
                Toast.makeText(this, "无法打开此文件: ${it.message}", Toast.LENGTH_LONG).show()
            }
        }
    }

    private fun openReleasePage(task: DownloadTask) {
        val url = task.updateReleasePageUrl.ifBlank {
            "https://github.com/${AppUpdateManager.REPO_SLUG}/releases"
        }
        runCatching {
            startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(url)))
        }.onFailure {
            Toast.makeText(this, "无法打开浏览器: ${it.message}", Toast.LENGTH_SHORT).show()
        }
    }

    private fun handleResumeClick(task: DownloadTask) {
        if (task.sourceType == DownloadTask.SOURCE_APP_UPDATE) {
            DownloadTaskStore.resume(this, task.id)
            return
        }
        val app = AgyChatApp.instance
        if (task.hostId.isNotBlank() && task.hostId != app.getActiveHostId()) {
            val targetHost = HostStore.getHost(task.hostId)
            if (targetHost == null) {
                Toast.makeText(
                    this,
                    "该下载所属的主机「${task.hostName.ifBlank { task.hostId.take(8) }}」已被移除，无法继续下载",
                    Toast.LENGTH_LONG
                ).show()
                return
            }
            ThemeHelper.showConfirmSheet(
                context = this,
                title = "切换到对应主机继续下载？",
                message = "该文件属于主机「${targetHost.name}」，当前连接的是「${app.getActiveHostName()}」。切换过去后再点击继续即可断点续传。",
                positiveText = "切换过去",
                onPositive = {
                    app.switchActiveHost(targetHost.id)
                    Toast.makeText(this, "已切换到「${targetHost.name}」，待隧道就绪后点继续", Toast.LENGTH_LONG).show()
                }
            )
            return
        }
        DownloadTaskStore.resume(this, task.id)
    }

    private fun confirmDelete(task: DownloadTask) {
        ThemeHelper.showConfirmSheet(
            context = this,
            title = "删除下载项",
            message = "确定删除「${task.fileName}」及其已下载的本地文件吗？",
            positiveText = "删除文件",
            neutralText = "仅删记录",
            isDangerous = true,
            onPositive = {
                DownloadTaskStore.delete(this, task.id, deleteFile = true)
                Toast.makeText(this, "已删除 ${task.fileName}", Toast.LENGTH_SHORT).show()
            },
            onNeutral = {
                DownloadTaskStore.delete(this, task.id, deleteFile = false)
            }
        )
    }
}

class DownloadTaskAdapter(
    private val onPause: (DownloadTask) -> Unit,
    private val onResume: (DownloadTask) -> Unit,
    private val onPrimaryCompleted: (DownloadTask) -> Unit,
    private val onOpenExternal: (DownloadTask) -> Unit,
    private val onOpenReleasePage: (DownloadTask) -> Unit,
    private val onDelete: (DownloadTask) -> Unit
) : RecyclerView.Adapter<DownloadTaskAdapter.VH>() {

    private var items: List<DownloadTask> = emptyList()

    fun submit(newItems: List<DownloadTask>) {
        items = newItems
        notifyDataSetChanged()
    }

    override fun onCreateViewHolder(parent: ViewGroup, viewType: Int): VH {
        val b = ItemDownloadTaskBinding.inflate(LayoutInflater.from(parent.context), parent, false)
        return VH(b)
    }

    override fun getItemCount(): Int = items.size

    override fun onBindViewHolder(holder: VH, position: Int) {
        holder.bind(items[position], onPause, onResume, onPrimaryCompleted, onOpenExternal, onOpenReleasePage, onDelete)
    }

    class VH(private val b: ItemDownloadTaskBinding) : RecyclerView.ViewHolder(b.root) {
        fun bind(
            task: DownloadTask,
            onPause: (DownloadTask) -> Unit,
            onResume: (DownloadTask) -> Unit,
            onPrimaryCompleted: (DownloadTask) -> Unit,
            onOpenExternal: (DownloadTask) -> Unit,
            onOpenReleasePage: (DownloadTask) -> Unit,
            onDelete: (DownloadTask) -> Unit
        ) {
            val ctx = b.root.context
            val dp = ctx.resources.displayMetrics.density
            val isUpdate = task.sourceType == DownloadTask.SOURCE_APP_UPDATE
            val badgeStyle = UiFormatHelper.fileBadgeStyle(task.fileName)
            b.tvDlExtBadge.text = badgeStyle.label
            val badgeBg = (b.tvDlExtBadge.background as? android.graphics.drawable.GradientDrawable)
                ?: android.graphics.drawable.GradientDrawable().also {
                    it.shape = android.graphics.drawable.GradientDrawable.RECTANGLE
                    it.cornerRadius = 9f * dp
                    b.tvDlExtBadge.background = it
                }
            badgeBg.setColor(badgeStyle.bgColor)
            b.tvDlFileName.text = when {
                isUpdate -> "[应用更新] ${task.fileName}"
                task.hostName.isNotBlank() -> "[${task.hostName}] ${task.fileName}"
                else -> task.fileName
            }
            val displayTs = if (task.status == DownloadTask.STATUS_COMPLETED && task.completedAt > 0L) {
                task.completedAt
            } else {
                task.createdAt
            }
            b.tvDlTime.text = UiFormatHelper.formatDownloadTime(displayTs)

            val pct = if (task.totalBytes > 0) {
                ((task.downloadedBytes * 100L) / task.totalBytes).toInt().coerceIn(0, 100)
            } else -1

            when (task.status) {
                DownloadTask.STATUS_DOWNLOADING -> {
                    b.tvDlBadge.text = if (pct >= 0) "$pct%" else "下载中"
                    b.tvDlBadge.setTextColor(ContextCompat.getColor(ctx, R.color.accent_blue))
                    b.pbDlProgress.visibility = View.VISIBLE
                    b.pbDlProgress.isIndeterminate = pct < 0
                    if (pct >= 0) b.pbDlProgress.progress = pct
                    b.tvDlMeta.text = buildString {
                        if (task.activeTierLabel.isNotBlank()) {
                            append("${task.activeTierLabel} · ")
                        }
                        append(DownloadTaskStore.formatBytes(task.downloadedBytes))
                        if (task.totalBytes > 0) {
                            append(" / ${DownloadTaskStore.formatBytes(task.totalBytes)}")
                        }
                        if (task.speedBps > 0) {
                            append(" · ${DownloadTaskStore.formatBytes(task.speedBps)}/s")
                        }
                    }
                    b.btnDlPrimary.text = "暂停"
                    b.btnDlPrimary.setOnClickListener { onPause(task) }
                    b.btnDlSecondary.visibility = View.GONE
                }

                DownloadTask.STATUS_PAUSED -> {
                    b.tvDlBadge.text = if (pct >= 0) "已暂停 $pct%" else "已暂停"
                    b.tvDlBadge.setTextColor(ContextCompat.getColor(ctx, R.color.status_amber))
                    b.pbDlProgress.visibility = View.VISIBLE
                    b.pbDlProgress.isIndeterminate = false
                    b.pbDlProgress.progress = pct.coerceAtLeast(0)
                    b.tvDlMeta.text = buildString {
                        append(DownloadTaskStore.formatBytes(task.downloadedBytes))
                        if (task.totalBytes > 0) {
                            append(" / ${DownloadTaskStore.formatBytes(task.totalBytes)}")
                        }
                        append(" · 支持断点续传")
                    }
                    b.btnDlPrimary.text = "继续"
                    b.btnDlPrimary.setOnClickListener { onResume(task) }
                    b.btnDlSecondary.visibility = View.GONE
                }

                DownloadTask.STATUS_COMPLETED -> {
                    b.tvDlBadge.text = "已完成"
                    b.tvDlBadge.setTextColor(ContextCompat.getColor(ctx, R.color.status_green))
                    b.pbDlProgress.visibility = View.GONE
                    b.tvDlMeta.text = if (isUpdate) {
                        "${DownloadTaskStore.formatBytes(task.totalBytes)} · 已通过 SHA-256 安全校验"
                    } else {
                        "${DownloadTaskStore.formatBytes(task.totalBytes)} · 已保存到 Download/iFlyTerm/"
                    }
                    val isApk = task.fileName.endsWith(".apk", ignoreCase = true)
                    val canPreview = CodeHighlighter.isPreviewableText(task.fileName) || CodeHighlighter.isImage(task.fileName)
                    b.btnDlPrimary.text = when {
                        isApk -> "安装"
                        canPreview -> "预览"
                        else -> "打开"
                    }
                    b.btnDlPrimary.setOnClickListener { onPrimaryCompleted(task) }
                    if (canPreview) {
                        b.btnDlSecondary.visibility = View.VISIBLE
                        b.btnDlSecondary.text = "其他应用"
                        b.btnDlSecondary.setOnClickListener { onOpenExternal(task) }
                    } else {
                        b.btnDlSecondary.visibility = View.GONE
                    }
                }

                else -> {
                    val hasPart = task.downloadedBytes > 0L
                    b.tvDlBadge.text = if (hasPart && pct >= 0) "失败 $pct%" else "失败"
                    b.tvDlBadge.setTextColor(ContextCompat.getColor(ctx, R.color.status_red))
                    if (hasPart) {
                        b.pbDlProgress.visibility = View.VISIBLE
                        b.pbDlProgress.isIndeterminate = pct < 0
                        if (pct >= 0) b.pbDlProgress.progress = pct
                    } else {
                        b.pbDlProgress.visibility = View.GONE
                    }
                    b.tvDlMeta.text = buildString {
                        if (hasPart) {
                            append("已保留 ")
                            append(DownloadTaskStore.formatBytes(task.downloadedBytes))
                            if (task.totalBytes > 0) {
                                append(" / ")
                                append(DownloadTaskStore.formatBytes(task.totalBytes))
                            }
                            append(" · ")
                        }
                        append(task.errorMsg.ifBlank { if (hasPart) "下载中断，点击继续断点续传" else "下载中断，点击重试" })
                    }
                    b.btnDlPrimary.text = if (hasPart) "继续续传" else "重试"
                    b.btnDlPrimary.setOnClickListener { onResume(task) }
                    if (isUpdate) {
                        b.btnDlSecondary.visibility = View.VISIBLE
                        b.btnDlSecondary.text = "Release 页"
                        b.btnDlSecondary.setOnClickListener { onOpenReleasePage(task) }
                    } else {
                        b.btnDlSecondary.visibility = View.GONE
                    }
                }
            }

            b.btnDlDelete.setOnClickListener { onDelete(task) }
        }
    }
}
