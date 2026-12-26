package io.qzz.ifly.agychat

import android.content.Context
import android.content.Intent
import android.content.res.ColorStateList
import android.graphics.Typeface
import android.view.Gravity
import android.view.View
import android.view.ViewGroup
import android.widget.Button
import android.widget.LinearLayout
import android.widget.ProgressBar
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast
import androidx.core.content.ContextCompat
import androidx.lifecycle.DefaultLifecycleObserver
import androidx.lifecycle.LifecycleOwner
import com.google.android.material.bottomsheet.BottomSheetBehavior
import com.google.android.material.bottomsheet.BottomSheetDialog
import io.qzz.ifly.agychat.data.AgyBgTask
import io.qzz.ifly.agychat.data.AgyContextStats
import io.qzz.ifly.agychat.data.MonitorPayload
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.util.Locale

object MonitorSheetHelper {

    fun formatTokens(n: Int): String {
        return when {
            n >= 1_000_000 -> String.format(Locale.US, "%.2fM", n / 1_000_000.0)
            n >= 1_000 -> String.format(Locale.US, "%.1fK", n / 1_000.0)
            else -> "$n"
        }
    }

    fun formatCompactSubtitleTelemetry(ctx: AgyContextStats?, runningTasks: Int): String {
        val parts = mutableListOf<String>()
        if (ctx != null && ctx.contextUsed > 0 && ctx.contextLimit > 0) {
            val pct = String.format(Locale.US, "%.0f%%", ctx.contextPercent.coerceIn(0.0, 100.0))
            parts.add("Ctx $pct (${formatTokens(ctx.contextUsed)}/${formatTokens(ctx.contextLimit)})")
        }
        if (runningTasks > 0) {
            parts.add("${runningTasks}个后台任务")
        }
        return parts.joinToString(" · ")
    }

    fun show(
        context: Context,
        scope: CoroutineScope,
        conversationId: String = "",
        wtPid: Long = 0L,
        initialContext: AgyContextStats? = null
    ) {
        val dp = context.resources.displayMetrics.density
        val app = AgyChatApp.instance
        val openedHostId = app.getActiveHostId()
        val openedEpoch = app.currentHostEpoch()
        val (dialog, root) = ThemeHelper.createStyledSheet(context)

        // Header row
        val header = LinearLayout(context).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
        }
        val tvTitle = TextView(context).apply {
            text = if (conversationId.isNotBlank()) "会话 Context · Task · 构建监控" else "本机与远端构建监控"
            textSize = 16.5f
            setTypeface(typeface, Typeface.BOLD)
            setTextColor(ContextCompat.getColor(context, R.color.text_primary))
        }
        val btnRefresh = Button(
            context,
            null,
            com.google.android.material.R.attr.materialButtonOutlinedStyle
        ).apply {
            text = "刷新"
            textSize = 12f
            minWidth = 0
            minimumWidth = 0
            setPadding((12 * dp).toInt(), (4 * dp).toInt(), (12 * dp).toInt(), (4 * dp).toInt())
        }
        header.addView(tvTitle, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f))
        header.addView(btnRefresh, LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, (34 * dp).toInt()))
        root.addView(header)

        val tvStatus = TextView(context).apply {
            text = "正在拉取实时状态..."
            textSize = 12f
            setTextColor(ContextCompat.getColor(context, R.color.text_muted))
            setPadding(0, (4 * dp).toInt(), 0, (10 * dp).toInt())
        }
        root.addView(tvStatus)

        val scroll = ScrollView(context).apply {
            isFillViewport = true
        }
        val bodyContainer = LinearLayout(context).apply {
            orientation = LinearLayout.VERTICAL
        }
        scroll.addView(bodyContainer)
        val maxH = (context.resources.displayMetrics.heightPixels * 0.72f).toInt()
        root.addView(scroll, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, maxH))

        var lastRbuildLoaded = false

        fun loadData(includeRbuild: Boolean) {
            tvStatus.text = if (includeRbuild) "正在查询会话与外部构建状态..." else "正在刷新实时状态..."
            btnRefresh.isEnabled = false
            val reqTag = HostTag(openedHostId, openedEpoch)
            scope.launch {
                try {
                    val payload = withContext(Dispatchers.IO) {
                        AgyChatApp.instance.api.fetchMonitor(
                            conversationId = conversationId,
                            wtPid = wtPid,
                            includeRbuild = includeRbuild,
                            hostTag = reqTag
                        )
                    }
                    if (!dialog.isShowing || app.currentHostEpoch() != openedEpoch) return@launch
                    if (includeRbuild) lastRbuildLoaded = true
                    tvStatus.text = "已更新 · ${payload.serverTime.substringAfter('T').substringBefore('Z')} UTC"
                    renderMonitorBody(
                        context = context,
                        container = bodyContainer,
                        payload = payload,
                        showSessionSections = conversationId.isNotBlank() || payload.conversationId.isNotBlank(),
                        rbuildQueried = lastRbuildLoaded,
                        onQueryRbuild = { loadData(includeRbuild = true) },
                        onOpenLog = { task ->
                            if (task.logPath.isBlank()) {
                                Toast.makeText(context, "该任务暂无日志文件", Toast.LENGTH_SHORT).show()
                            } else {
                                context.startActivity(
                                    Intent(context, FilePreviewActivity::class.java).apply {
                                        putExtra(FilePreviewActivity.EXTRA_HOST_ID, openedHostId)
                                        putExtra(FilePreviewActivity.EXTRA_REMOTE_PATH, task.logPath)
                                        putExtra(FilePreviewActivity.EXTRA_FILE_NAME, "${task.taskId}.log")
                                    }
                                )
                            }
                        }
                    )
                } catch (t: Throwable) {
                    if (!dialog.isShowing) return@launch
                    tvStatus.text = "获取失败: ${t.message}"
                } finally {
                    btnRefresh.isEnabled = true
                }
            }
        }

        // Render cached context immediately if available so the sheet opens instantaneously.
        if (initialContext != null && initialContext.contextUsed > 0) {
            renderContextCard(context, bodyContainer, initialContext)
        }

        btnRefresh.setOnClickListener { loadData(includeRbuild = lastRbuildLoaded) }

        dialog.setContentView(root)
        dialog.behavior.state = BottomSheetBehavior.STATE_EXPANDED
        dialog.behavior.skipCollapsed = true
        val switchListener = object : HostSwitchListener {
            override fun onHostSwitched(newHostId: String, newEpoch: Long) {
                if (dialog.isShowing) runCatching { dialog.dismiss() }
            }
        }
        app.addHostSwitchListener(switchListener)
        val owner = context as? LifecycleOwner
        if (owner != null) {
            val observer = object : DefaultLifecycleObserver {
                override fun onDestroy(owner: LifecycleOwner) {
                    if (dialog.isShowing) {
                        runCatching { dialog.dismiss() }
                    }
                }
            }
            owner.lifecycle.addObserver(observer)
            dialog.setOnDismissListener {
                app.removeHostSwitchListener(switchListener)
                owner.lifecycle.removeObserver(observer)
            }
        } else {
            dialog.setOnDismissListener { app.removeHostSwitchListener(switchListener) }
        }
        dialog.show()

        loadData(includeRbuild = false)
    }

    private fun renderMonitorBody(
        context: Context,
        container: LinearLayout,
        payload: MonitorPayload,
        showSessionSections: Boolean,
        rbuildQueried: Boolean,
        onQueryRbuild: () -> Unit,
        onOpenLog: (AgyBgTask) -> Unit
    ) {
        container.removeAllViews()
        if (showSessionSections) {
            renderContextCard(context, container, payload.context)
            renderTasksCard(context, container, payload.tasks, onOpenLog)
        }
        renderBuildsCard(context, container, payload, rbuildQueried, onQueryRbuild)
    }

    private fun makeSectionCard(context: Context): LinearLayout {
        val dp = context.resources.displayMetrics.density
        return LinearLayout(context).apply {
            orientation = LinearLayout.VERTICAL
            setBackgroundResource(R.drawable.bg_bubble_assistant)
            setPadding((14 * dp).toInt(), (12 * dp).toInt(), (14 * dp).toInt(), (12 * dp).toInt())
        }
    }

    private fun makeSectionTitle(context: Context, title: String): TextView {
        val dp = context.resources.displayMetrics.density
        return TextView(context).apply {
            text = title
            textSize = 13.5f
            setTypeface(typeface, Typeface.BOLD)
            setTextColor(ContextCompat.getColor(context, R.color.accent_blue))
            setPadding(0, 0, 0, (8 * dp).toInt())
        }
    }

    private fun renderContextCard(context: Context, parent: LinearLayout, ctx: AgyContextStats) {
        val dp = context.resources.displayMetrics.density
        val card = makeSectionCard(context)
        card.addView(makeSectionTitle(context, "上下文 Context 用量"))

        if (ctx.contextUsed <= 0 && ctx.totalSteps <= 0) {
            card.addView(TextView(context).apply {
                text = "暂无 Token 统计数据（发送首条消息后展示）"
                textSize = 12.5f
                setTextColor(ContextCompat.getColor(context, R.color.text_muted))
            })
        } else {
            val topRow = LinearLayout(context).apply {
                orientation = LinearLayout.HORIZONTAL
                gravity = Gravity.CENTER_VERTICAL
            }
            val pctVal = ctx.contextPercent.coerceIn(0.0, 100.0)
            val barColor = when {
                pctVal >= 85.0 -> ContextCompat.getColor(context, R.color.status_red)
                pctVal >= 65.0 -> ContextCompat.getColor(context, R.color.status_amber)
                else -> ContextCompat.getColor(context, R.color.accent_blue)
            }
            val tvUsage = TextView(context).apply {
                text = "${formatTokens(ctx.contextUsed)} / ${formatTokens(ctx.contextLimit)} (${String.format(Locale.US, "%.1f%%", pctVal)})"
                textSize = 14.5f
                setTypeface(typeface, Typeface.BOLD)
                setTextColor(ContextCompat.getColor(context, R.color.text_primary))
            }
            val tvModel = TextView(context).apply {
                text = ctx.model.ifBlank { "未知模型" }
                textSize = 11.5f
                setTextColor(ContextCompat.getColor(context, R.color.text_secondary))
                setBackgroundResource(R.drawable.bg_badge_version)
                setPadding((7 * dp).toInt(), (2 * dp).toInt(), (7 * dp).toInt(), (2 * dp).toInt())
            }
            topRow.addView(tvUsage, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f))
            topRow.addView(tvModel)
            card.addView(topRow)

            val pb = ProgressBar(context, null, android.R.attr.progressBarStyleHorizontal).apply {
                max = 1000
                progress = (pctVal * 10).toInt().coerceIn(0, 1000)
                progressTintList = ColorStateList.valueOf(barColor)
                progressBackgroundTintList = ColorStateList.valueOf(ContextCompat.getColor(context, R.color.bg_badge))
            }
            card.addView(
                pb,
                LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, (8 * dp).toInt()).apply {
                    topMargin = (8 * dp).toInt()
                    bottomMargin = (8 * dp).toInt()
                }
            )

            val detail1 = "输入 ${formatTokens(ctx.inputTokens)} · 缓存命中 ${formatTokens(ctx.cacheReadTokens)} (${String.format(Locale.US, "%.0f%%", ctx.cacheHitPercent)}) · 输出 ${formatTokens(ctx.outputTokens)}"
            val detail2 = "用户轮次 ${ctx.userTurns} · 上下文压缩 ${ctx.compactCount} 次 · 总步骤 ${ctx.totalSteps}"
            card.addView(TextView(context).apply {
                text = "$detail1\n$detail2"
                textSize = 12f
                setLineSpacing(0f, 1.25f)
                setTextColor(ContextCompat.getColor(context, R.color.text_secondary))
            })
        }

        parent.addView(
            card,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                bottomMargin = (10 * dp).toInt()
            }
        )
    }

    private fun renderTasksCard(
        context: Context,
        parent: LinearLayout,
        tasks: List<AgyBgTask>,
        onOpenLog: (AgyBgTask) -> Unit
    ) {
        val dp = context.resources.displayMetrics.density
        val card = makeSectionCard(context)
        val runningCnt = tasks.count { it.status == "running" }
        val headerText = if (runningCnt > 0) {
            "后台 Task（${runningCnt} 运行中 / 共 ${tasks.size}）"
        } else {
            "后台 Task（最近 ${tasks.size} 条）"
        }
        card.addView(makeSectionTitle(context, headerText))

        if (tasks.isEmpty()) {
            card.addView(TextView(context).apply {
                text = "当前会话暂无后台任务记录"
                textSize = 12.5f
                setTextColor(ContextCompat.getColor(context, R.color.text_muted))
            })
        } else {
            for (t in tasks) {
                val item = LinearLayout(context).apply {
                    orientation = LinearLayout.VERTICAL
                    setBackgroundResource(R.drawable.bg_option_normal)
                    setPadding((10 * dp).toInt(), (8 * dp).toInt(), (10 * dp).toInt(), (8 * dp).toInt())
                    isClickable = true
                    isFocusable = true
                    setOnClickListener { onOpenLog(t) }
                }

                val row1 = LinearLayout(context).apply {
                    orientation = LinearLayout.HORIZONTAL
                    gravity = Gravity.CENTER_VERTICAL
                }
                val (badgeText, badgeColor) = when (t.status) {
                    "running" -> "⏳ 运行中" to ContextCompat.getColor(context, R.color.status_amber)
                    "failed" -> "✗ 失败(${t.exitCode ?: -1})" to ContextCompat.getColor(context, R.color.status_red)
                    else -> "✓ 完成" to ContextCompat.getColor(context, R.color.status_green)
                }
                val tvBadge = TextView(context).apply {
                    text = badgeText
                    textSize = 11.5f
                    setTypeface(typeface, Typeface.BOLD)
                    setTextColor(badgeColor)
                    setPadding(0, 0, (8 * dp).toInt(), 0)
                }
                val tvDesc = TextView(context).apply {
                    text = t.description.ifBlank { t.taskId }
                    textSize = 13f
                    maxLines = 2
                    ellipsize = android.text.TextUtils.TruncateAt.END
                    setTextColor(ContextCompat.getColor(context, R.color.text_primary))
                }
                row1.addView(tvBadge)
                row1.addView(tvDesc, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f))
                item.addView(row1)

                val metaParts = mutableListOf<String>()
                metaParts.add(t.taskId)
                if (t.duration.isNotBlank()) metaParts.add("耗时 ${t.duration}")
                if (t.logBytes > 0L) metaParts.add("日志 ${formatBytes(t.logBytes)}")
                metaParts.add("点击查看日志 ›")

                item.addView(TextView(context).apply {
                    text = metaParts.joinToString(" · ")
                    textSize = 11.5f
                    setTextColor(ContextCompat.getColor(context, R.color.text_muted))
                    setPadding(0, (4 * dp).toInt(), 0, 0)
                })

                card.addView(
                    item,
                    LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                        bottomMargin = (6 * dp).toInt()
                    }
                )
            }
        }

        parent.addView(
            card,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                bottomMargin = (10 * dp).toInt()
            }
        )
    }

    private fun renderBuildsCard(
        context: Context,
        parent: LinearLayout,
        payload: MonitorPayload,
        rbuildQueried: Boolean,
        onQueryRbuild: () -> Unit
    ) {
        val dp = context.resources.displayMetrics.density
        val card = makeSectionCard(context)

        val titleRow = LinearLayout(context).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
        }
        val tvTitle = makeSectionTitle(context, "构建任务监控（本机 + 远端）").apply {
            setPadding(0, 0, 0, 0)
        }
        val btnRbuild = Button(
            context,
            null,
            com.google.android.material.R.attr.materialButtonOutlinedStyle
        ).apply {
            text = if (rbuildQueried) "刷新外部构建" else "查外部构建"
            textSize = 11.5f
            minWidth = 0
            minimumWidth = 0
            setPadding((10 * dp).toInt(), (2 * dp).toInt(), (10 * dp).toInt(), (2 * dp).toInt())
            setOnClickListener { onQueryRbuild() }
        }
        titleRow.addView(tvTitle, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f))
        titleRow.addView(btnRbuild, LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, (32 * dp).toInt()))
        card.addView(
            titleRow,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                bottomMargin = (8 * dp).toInt()
            }
        )

        if (payload.localBuilds.isEmpty()) {
            card.addView(TextView(context).apply {
                text = "本机电脑：当前无活跃构建进程（Gradle / MSBuild / Go / Flutter）"
                textSize = 12.5f
                setTextColor(ContextCompat.getColor(context, R.color.text_secondary))
            })
        } else {
            val grouped = payload.localBuilds.groupBy { "${it.kind} (${it.name})" }
            for ((label, list) in grouped) {
                val pids = list.take(4).joinToString(", ") { "PID ${it.pid}" } +
                    if (list.size > 4) " 等 ${list.size} 个" else ""
                card.addView(TextView(context).apply {
                    text = "● $label — $pids"
                    textSize = 12.5f
                    setTextColor(ContextCompat.getColor(context, R.color.status_amber))
                    setPadding(0, (2 * dp).toInt(), 0, (2 * dp).toInt())
                })
            }
        }

        if (payload.rbuildStatus.isNotBlank()) {
            card.addView(TextView(context).apply {
                text = "外部构建状态："
                textSize = 12f
                setTypeface(typeface, Typeface.BOLD)
                setTextColor(ContextCompat.getColor(context, R.color.text_secondary))
                setPadding(0, (10 * dp).toInt(), 0, (4 * dp).toInt())
            })
            card.addView(TextView(context).apply {
                text = payload.rbuildStatus
                textSize = 11.5f
                typeface = Typeface.MONOSPACE
                setTextIsSelectable(true)
                setBackgroundResource(R.drawable.bg_option_normal)
                setPadding((10 * dp).toInt(), (8 * dp).toInt(), (10 * dp).toInt(), (8 * dp).toInt())
                setTextColor(ContextCompat.getColor(context, R.color.text_primary))
            })
        } else if (rbuildQueried) {
            card.addView(TextView(context).apply {
                text = "未配置外部构建脚本（可通过 IFLYTERM_BUILD_STATUS_SCRIPT 启用）"
                textSize = 12f
                setTextColor(ContextCompat.getColor(context, R.color.text_muted))
                setPadding(0, (8 * dp).toInt(), 0, 0)
            })
        }

        parent.addView(
            card,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                bottomMargin = (8 * dp).toInt()
            }
        )
    }

    private fun formatBytes(bytes: Long): String {
        return when {
            bytes >= 1024L * 1024L -> String.format(Locale.US, "%.1f MB", bytes / (1024.0 * 1024.0))
            bytes >= 1024L -> String.format(Locale.US, "%.1f KB", bytes / 1024.0)
            else -> "$bytes B"
        }
    }
}
