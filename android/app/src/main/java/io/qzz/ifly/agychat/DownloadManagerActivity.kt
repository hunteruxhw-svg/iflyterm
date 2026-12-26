package io.qzz.ifly.agychat

import android.content.Intent
import android.os.Bundle
import android.view.LayoutInflater
import android.view.View
import android.view.ViewGroup
import android.widget.Toast
import androidx.appcompat.app.AlertDialog
import androidx.appcompat.app.AppCompatActivity
import androidx.core.content.ContextCompat
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import androidx.recyclerview.widget.LinearLayoutManager
import androidx.recyclerview.widget.RecyclerView
import io.qzz.ifly.agychat.data.DownloadTask
import io.qzz.ifly.agychat.data.DownloadTaskStore
import io.qzz.ifly.agychat.data.HostStore
import io.qzz.ifly.agychat.databinding.ActivityDownloadsBinding
import io.qzz.ifly.agychat.databinding.ItemDownloadTaskBinding

class DownloadManagerActivity : AppCompatActivity() {
    companion object {
        const val EXTRA_HIGHLIGHT_TASK_ID = "highlight_task_id"
    }

    private lateinit var binding: ActivityDownloadsBinding
    private lateinit var adapter: DownloadTaskAdapter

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
            onDelete = { task -> confirmDelete(task) }
        )
        binding.rvDownloads.layoutManager = LinearLayoutManager(this)
        binding.rvDownloads.adapter = adapter
        binding.rvDownloads.itemAnimator = null

        binding.btnDownloadsBack.setOnClickListener { finish() }
        binding.btnClearCompleted.setOnClickListener {
            AlertDialog.Builder(this)
                .setTitle("清理已完成记录？")
                .setMessage("仅清除列表中的已完成记录，不会删除手机上已保存的文件。")
                .setPositiveButton("清理记录") { _, _ ->
                    DownloadTaskStore.clearCompleted(this)
                }
                .setNegativeButton("取消", null)
                .show()
        }

        refreshList()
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

    private fun handleResumeClick(task: DownloadTask) {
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
            AlertDialog.Builder(this)
                .setTitle("切换到对应主机继续下载？")
                .setMessage("该文件属于主机「${targetHost.name}」，当前连接的是「${app.getActiveHostName()}」。切换过去后再点击继续即可断点续传。")
                .setPositiveButton("切换过去") { _, _ ->
                    app.switchActiveHost(targetHost.id)
                    Toast.makeText(this, "已切换到「${targetHost.name}」，待隧道就绪后点继续", Toast.LENGTH_LONG).show()
                }
                .setNegativeButton("取消", null)
                .show()
            return
        }
        DownloadTaskStore.resume(this, task.id)
    }

    private fun confirmDelete(task: DownloadTask) {
        AlertDialog.Builder(this)
            .setTitle("删除下载项")
            .setMessage("确定删除「${task.fileName}」及其已下载的本地文件吗？")
            .setPositiveButton("删除文件") { _, _ ->
                DownloadTaskStore.delete(this, task.id, deleteFile = true)
                Toast.makeText(this, "已删除 ${task.fileName}", Toast.LENGTH_SHORT).show()
            }
            .setNeutralButton("仅删记录") { _, _ ->
                DownloadTaskStore.delete(this, task.id, deleteFile = false)
            }
            .setNegativeButton("取消", null)
            .show()
    }
}

class DownloadTaskAdapter(
    private val onPause: (DownloadTask) -> Unit,
    private val onResume: (DownloadTask) -> Unit,
    private val onPrimaryCompleted: (DownloadTask) -> Unit,
    private val onOpenExternal: (DownloadTask) -> Unit,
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
        holder.bind(items[position], onPause, onResume, onPrimaryCompleted, onOpenExternal, onDelete)
    }

    class VH(private val b: ItemDownloadTaskBinding) : RecyclerView.ViewHolder(b.root) {
        fun bind(
            task: DownloadTask,
            onPause: (DownloadTask) -> Unit,
            onResume: (DownloadTask) -> Unit,
            onPrimaryCompleted: (DownloadTask) -> Unit,
            onOpenExternal: (DownloadTask) -> Unit,
            onDelete: (DownloadTask) -> Unit
        ) {
            val ctx = b.root.context
            b.tvDlFileName.text = if (task.hostName.isNotBlank()) "[${task.hostName}] ${task.fileName}" else task.fileName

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
                    b.tvDlMeta.text = "${DownloadTaskStore.formatBytes(task.downloadedBytes)} / ${DownloadTaskStore.formatBytes(task.totalBytes)} · 支持断点续传"
                    b.btnDlPrimary.text = "继续"
                    b.btnDlPrimary.setOnClickListener { onResume(task) }
                    b.btnDlSecondary.visibility = View.GONE
                }

                DownloadTask.STATUS_COMPLETED -> {
                    b.tvDlBadge.text = "已完成"
                    b.tvDlBadge.setTextColor(ContextCompat.getColor(ctx, R.color.status_green))
                    b.pbDlProgress.visibility = View.GONE
                    b.tvDlMeta.text = "${DownloadTaskStore.formatBytes(task.totalBytes)} · 已保存到 Download/iFlyTerm/"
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
                    b.tvDlBadge.text = "失败"
                    b.tvDlBadge.setTextColor(ContextCompat.getColor(ctx, R.color.status_red))
                    b.pbDlProgress.visibility = View.GONE
                    b.tvDlMeta.text = task.errorMsg.ifBlank { "下载中断，点击重试继续" }
                    b.btnDlPrimary.text = "重试"
                    b.btnDlPrimary.setOnClickListener { onResume(task) }
                    b.btnDlSecondary.visibility = View.GONE
                }
            }

            b.btnDlDelete.setOnClickListener { onDelete(task) }
        }
    }
}
