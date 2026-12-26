package io.qzz.ifly.agychat.data

import android.Manifest
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.content.ContextCompat
import io.qzz.ifly.agychat.ChatActivity
import io.qzz.ifly.agychat.R
import java.util.concurrent.ConcurrentHashMap

/**
 * Local Android notification engine for session state transitions:
 * - completed (running -> idle)
 * - needs_review (waiting for user approval / question)
 * - error (execution error)
 *
 * Works both from real-time /ws/diag/agent pushes (even in background or while viewing another chat)
 * and as a fallback from MainActivity tab polling, with automatic deduplication & foreground suppression.
 */
object SessionNotifier {
    private const val CHANNEL_ID = "iflyterm_session_events"
    private const val DEDUP_WINDOW_MS = 25_000L

    @Volatile
    private var activeConvId: String = ""

    @Volatile
    private var activeWtPid: Long = 0L

    private val lastPolledState = ConcurrentHashMap<Long, String>()
    private val recentNotified = ConcurrentHashMap<String, Long>()
    @Volatile
    private var pollSeeded: Boolean = false

    fun setActiveChat(conversationId: String, wtPid: Long) {
        activeConvId = conversationId
        activeWtPid = wtPid
    }

    fun clearActiveChat() {
        activeConvId = ""
        activeWtPid = 0L
    }

    fun ensureChannel(context: Context) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            val nm = context.getSystemService(Context.NOTIFICATION_SERVICE) as? NotificationManager ?: return
            if (nm.getNotificationChannel(CHANNEL_ID) != null) return
            val ch = NotificationChannel(
                CHANNEL_ID,
                "会话状态提醒",
                NotificationManager.IMPORTANCE_HIGH
            ).apply {
                description = "终端 AI 任务完成、等待确认审核或执行出错时推送通知"
                enableVibration(true)
            }
            nm.createNotificationChannel(ch)
        }
    }

    fun onTabsPolled(context: Context, tabs: List<AgyTabSummary>) {
        val livePids = HashSet<Long>(tabs.size)
        for (t in tabs) {
            if (!t.hasAgy) continue
            livePids.add(t.wtPid)
            val cur = t.runState.ifBlank { "idle" }
            val prev = lastPolledState.put(t.wtPid, cur)
            if (!pollSeeded || prev == null || prev == cur) continue
            val ev = when {
                cur == "needs_review" -> "needs_review"
                cur == "error" -> "error"
                prev == "running" && cur == "idle" -> "completed"
                else -> ""
            }
            if (ev.isNotEmpty()) {
                notifyEvent(
                    context = context,
                    event = ev,
                    wtPid = t.wtPid,
                    conversationId = t.conversationId,
                    title = t.title,
                    preview = t.preview,
                    cwd = t.cwd
                )
            }
        }
        lastPolledState.keys.removeAll { it !in livePids }
        pollSeeded = true
    }

    fun notifyEvent(
        context: Context,
        event: String,
        wtPid: Long,
        conversationId: String,
        title: String,
        preview: String,
        cwd: String
    ) {
        val appCtx = context.applicationContext
        // Suppress notification if user is already actively reading this exact session.
        val viewingSame = (conversationId.isNotBlank() && conversationId == activeConvId) ||
            (wtPid > 0L && wtPid == activeWtPid)
        if (viewingSame) return

        val dedupKey = "$wtPid:$conversationId:$event"
        val now = System.currentTimeMillis()
        if (recentNotified.size > 64) {
            recentNotified.entries.removeIf { now - it.value > DEDUP_WINDOW_MS }
        }
        val prevAt = recentNotified[dedupKey]
        if (prevAt != null && now - prevAt < DEDUP_WINDOW_MS) return
        recentNotified[dedupKey] = now

        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            val granted = ContextCompat.checkSelfPermission(
                appCtx,
                Manifest.permission.POST_NOTIFICATIONS
            ) == PackageManager.PERMISSION_GRANTED
            if (!granted) return
        }

        ensureChannel(appCtx)

        val cleanTitle = title.trim().ifBlank { "终端会话 #$wtPid" }
        val (notifTitle, fallbackBody) = when (event) {
            "needs_review" -> "✋ 需要审核 · $cleanTitle" to "会话正在等待你的确认或选择，点击前往处理"
            "error" -> "⚠ 执行出错 · $cleanTitle" to "会话执行遇到错误，点击查看详情"
            "completed" -> "✅ 任务完成 · $cleanTitle" to "AI 已完成本轮处理，点击查看结果"
            else -> return
        }
        val body = preview.trim().ifBlank { fallbackBody }

        val openIntent = Intent(appCtx, ChatActivity::class.java).apply {
            flags = Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP
            putExtra(ChatActivity.EXTRA_CONV_ID, conversationId)
            putExtra(ChatActivity.EXTRA_WT_PID, wtPid)
            putExtra(ChatActivity.EXTRA_TITLE, cleanTitle)
            putExtra(ChatActivity.EXTRA_CWD, cwd)
        }
        val baseId = if (wtPid > 0L) (wtPid and 0x7FFF).toInt() else (conversationId.hashCode() and 0x7FFF)
        val reqCode = (baseId * 31) + event.hashCode()
        val pi = PendingIntent.getActivity(
            appCtx,
            reqCode,
            openIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )

        val notif = NotificationCompat.Builder(appCtx, CHANNEL_ID)
            .setSmallIcon(R.drawable.ic_terminal)
            .setContentTitle(notifTitle)
            .setContentText(body)
            .setStyle(NotificationCompat.BigTextStyle().bigText(body))
            .setPriority(NotificationCompat.PRIORITY_HIGH)
            .setAutoCancel(true)
            .setContentIntent(pi)
            .build()

        runCatching {
            val notifId = if (wtPid > 0L) {
                ((wtPid and 0xFFFFFF).toInt()).coerceAtLeast(1001)
            } else {
                2000 + (conversationId.hashCode() and 0x7FFF)
            }
            NotificationManagerCompat.from(appCtx).notify(notifId, notif)
        }
    }
}
