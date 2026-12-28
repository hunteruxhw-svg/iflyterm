package io.qzz.ifly.agychat

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.graphics.Color
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.widget.TextView
import android.widget.Toast
import io.qzz.ifly.agychat.data.SessionTeamInfo
import java.text.SimpleDateFormat
import java.util.Calendar
import java.util.Date
import java.util.Locale
import java.util.TimeZone

/**
 * Shared WeChat/Feishu/Apple-style time formatters and file type badge styling
 * used across ChatActivity and DownloadManagerActivity.
 */
object UiFormatHelper {

    private val ISO_TIMESTAMP_RE = Regex(
        """^(\d{4})-(\d{2})-(\d{2})[T ](\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:?\d{2})?$""",
        RegexOption.IGNORE_CASE
    )

    /**
     * Parses RFC3339 / ISO-8601 timestamps with optional fractional seconds and timezone offsets
     * (Z, +HH:mm, -HH:mm, +HHmm, -HHmm). Defaults to UTC when no timezone suffix is present.
     */
    fun parseIsoUtcMillis(isoStr: String): Long? {
        val raw = isoStr.trim()
        if (raw.length < 19) return null
        val m = ISO_TIMESTAMP_RE.matchEntire(raw) ?: return null
        val year = m.groupValues[1].toIntOrNull() ?: return null
        val month = m.groupValues[2].toIntOrNull() ?: return null
        val day = m.groupValues[3].toIntOrNull() ?: return null
        val hour = m.groupValues[4].toIntOrNull() ?: return null
        val minute = m.groupValues[5].toIntOrNull() ?: return null
        val second = m.groupValues[6].toIntOrNull() ?: return null
        if (month !in 1..12 || day !in 1..31 || hour !in 0..23 || minute !in 0..59 || second !in 0..59) {
            return null
        }
        val frac = m.groupValues[7]
        val millis = if (frac.isNotEmpty()) {
            frac.take(3).padEnd(3, '0').toIntOrNull() ?: 0
        } else {
            0
        }
        val tzRaw = m.groupValues[8]
        val offsetMs = when {
            tzRaw.isEmpty() || tzRaw.equals("Z", ignoreCase = true) -> 0L
            else -> {
                val sign = if (tzRaw[0] == '-') -1L else 1L
                val digits = tzRaw.substring(1).replace(":", "")
                if (digits.length != 4) return null
                val tzH = digits.substring(0, 2).toIntOrNull() ?: return null
                val tzM = digits.substring(2, 4).toIntOrNull() ?: return null
                if (tzH > 23 || tzM > 59) return null
                sign * ((tzH * 60L) + tzM) * 60_000L
            }
        }
        return try {
            val cal = Calendar.getInstance(TimeZone.getTimeZone("UTC"), Locale.US).apply {
                isLenient = false
                clear()
                set(Calendar.YEAR, year)
                set(Calendar.MONTH, month - 1)
                set(Calendar.DAY_OF_MONTH, day)
                set(Calendar.HOUR_OF_DAY, hour)
                set(Calendar.MINUTE, minute)
                set(Calendar.SECOND, second)
                set(Calendar.MILLISECOND, millis)
            }
            cal.timeInMillis - offsetMs
        } catch (_: Throwable) {
            null
        }
    }

    /**
     * Calendar-based day bucket comparison immune to DST transitions, leap years, and year boundaries:
     * 0 = today, 1 = yesterday, 2 = same year, 3 = other year.
     */
    private fun dayBucket(tsMs: Long, nowMs: Long): Int {
        val target = Calendar.getInstance().apply { timeInMillis = tsMs }
        val today = Calendar.getInstance().apply { timeInMillis = nowMs }
        val tYear = target.get(Calendar.YEAR)
        val tDay = target.get(Calendar.DAY_OF_YEAR)
        val nYear = today.get(Calendar.YEAR)
        val nDay = today.get(Calendar.DAY_OF_YEAR)
        if (tYear == nYear && tDay == nDay) return 0

        val yesterday = (today.clone() as Calendar).apply { add(Calendar.DAY_OF_YEAR, -1) }
        if (tYear == yesterday.get(Calendar.YEAR) && tDay == yesterday.get(Calendar.DAY_OF_YEAR)) {
            return 1
        }
        return if (tYear == nYear) 2 else 3
    }

    /** Compact per-bubble timestamp: HH:mm today, 昨天 HH:mm, MM-dd HH:mm, or yyyy-MM-dd HH:mm. */
    fun formatBubbleTime(tsMs: Long, nowMs: Long = System.currentTimeMillis()): String {
        if (tsMs <= 0L) return ""
        val d = Date(tsMs)
        return when (dayBucket(tsMs, nowMs)) {
            0 -> SimpleDateFormat("HH:mm", Locale.getDefault()).format(d)
            1 -> "昨天 " + SimpleDateFormat("HH:mm", Locale.getDefault()).format(d)
            2 -> SimpleDateFormat("MM-dd HH:mm", Locale.getDefault()).format(d)
            else -> SimpleDateFormat("yyyy-MM-dd HH:mm", Locale.getDefault()).format(d)
        }
    }

    /** WeChat/Feishu centered time divider label: 今天 HH:mm, 昨天 HH:mm, M月d日 HH:mm, yyyy年M月d日 HH:mm. */
    fun formatDividerTime(tsMs: Long, nowMs: Long = System.currentTimeMillis()): String {
        if (tsMs <= 0L) return ""
        val d = Date(tsMs)
        return when (dayBucket(tsMs, nowMs)) {
            0 -> "今天 " + SimpleDateFormat("HH:mm", Locale.getDefault()).format(d)
            1 -> "昨天 " + SimpleDateFormat("HH:mm", Locale.getDefault()).format(d)
            2 -> SimpleDateFormat("M月d日 HH:mm", Locale.getDefault()).format(d)
            else -> SimpleDateFormat("yyyy年M月d日 HH:mm", Locale.getDefault()).format(d)
        }
    }

    /** Download card timestamp: 今天 HH:mm, 昨天 HH:mm, MM-dd HH:mm, yyyy-MM-dd HH:mm. */
    fun formatDownloadTime(tsMs: Long, nowMs: Long = System.currentTimeMillis()): String {
        if (tsMs <= 0L) return ""
        val d = Date(tsMs)
        return when (dayBucket(tsMs, nowMs)) {
            0 -> "今天 " + SimpleDateFormat("HH:mm", Locale.getDefault()).format(d)
            1 -> "昨天 " + SimpleDateFormat("HH:mm", Locale.getDefault()).format(d)
            2 -> SimpleDateFormat("MM-dd HH:mm", Locale.getDefault()).format(d)
            else -> SimpleDateFormat("yyyy-MM-dd HH:mm", Locale.getDefault()).format(d)
        }
    }

    data class FileBadgeStyle(val label: String, val bgColor: Int)

    fun fileBadgeStyle(fileName: String): FileBadgeStyle {
        val ext = fileName.substringAfterLast('.', "").lowercase(Locale.US)
        return when (ext) {
            "apk", "aab" -> FileBadgeStyle("APK", Color.parseColor("#2563EB"))
            "pdf" -> FileBadgeStyle("PDF", Color.parseColor("#DC2626"))
            "zip", "tar", "gz", "tgz", "7z", "rar" -> FileBadgeStyle("ZIP", Color.parseColor("#7C3AED"))
            "png", "jpg", "jpeg", "webp", "gif", "bmp", "svg" -> FileBadgeStyle("IMG", Color.parseColor("#16A34A"))
            "mp4", "mov", "mkv", "webm" -> FileBadgeStyle("VID", Color.parseColor("#EA580C"))
            "mp3", "wav", "ogg", "m4a", "flac" -> FileBadgeStyle("AUD", Color.parseColor("#0D9488"))
            "doc", "docx" -> FileBadgeStyle("DOC", Color.parseColor("#2563EB"))
            "xls", "xlsx", "csv" -> FileBadgeStyle("XLS", Color.parseColor("#15803D"))
            "ppt", "pptx" -> FileBadgeStyle("PPT", Color.parseColor("#D97706"))
            "exe", "msi", "deb", "dmg", "pkg" -> FileBadgeStyle("APP", Color.parseColor("#4F46E5"))
            "md", "txt", "log" -> FileBadgeStyle(ext.uppercase(Locale.US), Color.parseColor("#475569"))
            else -> FileBadgeStyle(
                if (ext.length in 1..4) ext.uppercase(Locale.US) else "FILE",
                Color.parseColor("#475569")
            )
        }
    }

    /**
     * Derives a stable, immutable 4-char human-friendly short ID (e.g. "#c6ac")
     * from a conversation UUID ("agy:c6acaa3f-..." -> "#c6ac").
     */
    fun shortSessionCode(conversationId: String): String {
        val raw = conversationId.substringAfter(':').trim()
        if (raw.isEmpty()) return ""
        val clean = raw.filter { it.isLetterOrDigit() }.lowercase(Locale.US)
        if (clean.isEmpty()) return ""
        return "#${clean.take(4)}"
    }

    /** Copies the conversation's short code (e.g. "#c6ac") to clipboard with Toast feedback. */
    fun copySessionCode(context: Context, conversationId: String): Boolean {
        val code = shortSessionCode(conversationId)
        if (code.isEmpty()) return false
        val cm = context.getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager ?: return false
        cm.setPrimaryClip(ClipData.newPlainText("session_code", code))
        Toast.makeText(context, "已复制会话编号 $code", Toast.LENGTH_SHORT).show()
        return true
    }

    // 8 distinct Light/Dark-readable accent hues for isolated multi-session collaboration groups.
    private val TEAM_COLORS_LIGHT = intArrayOf(
        Color.parseColor("#047857"), // Emerald
        Color.parseColor("#4338CA"), // Indigo
        Color.parseColor("#B45309"), // Amber
        Color.parseColor("#BE123C"), // Rose
        Color.parseColor("#0E7490"), // Cyan
        Color.parseColor("#6D28D9"), // Violet
        Color.parseColor("#4D7C0F"), // Lime
        Color.parseColor("#0369A1")  // Sky
    )

    private val TEAM_COLORS_DARK = intArrayOf(
        Color.parseColor("#34D399"), // Emerald
        Color.parseColor("#818CF8"), // Indigo
        Color.parseColor("#FBBF24"), // Amber
        Color.parseColor("#FB7185"), // Rose
        Color.parseColor("#22D3EE"), // Cyan
        Color.parseColor("#A78BFA"), // Violet
        Color.parseColor("#A3E635"), // Lime
        Color.parseColor("#38BDF8")  // Sky
    )

    fun teamAccentColor(context: Context, colorIndex: Int): Int {
        val palette = if (ThemeHelper.isNightMode(context)) TEAM_COLORS_DARK else TEAM_COLORS_LIGHT
        val idx = ((colorIndex % palette.size) + palette.size) % palette.size
        return palette[idx]
    }

    fun formatTeamCompactLabel(team: SessionTeamInfo, verbose: Boolean = false): String {
        val displayPeers = if (team.directPeers.isNotEmpty()) team.directPeers else team.peers
        if (displayPeers.isEmpty()) {
            return if (verbose) "⚡ 协同中 (${team.memberCount}) ▾" else "⚡ 协同 ${team.memberCount}"
        }
        val first = displayPeers.first()
        val extraCount = maxOf(team.memberCount - 2, displayPeers.size - 1).coerceAtLeast(0)
        return if (verbose) {
            if (extraCount > 0) {
                "⚡ 协同 ${team.memberCount} · $first +$extraCount ▾"
            } else {
                "⚡ 与 $first 协同 ▾"
            }
        } else {
            if (extraCount > 0) {
                "⚡ $first +$extraCount"
            } else {
                "⚡ $first"
            }
        }
    }

    fun applyTeamBadge(tv: TextView, team: SessionTeamInfo, verbose: Boolean = false) {
        val ctx = tv.context
        val dp = ctx.resources.displayMetrics.density
        val night = ThemeHelper.isNightMode(ctx)
        val accent = teamAccentColor(ctx, team.colorIndex)
        val fillColor = Color.argb(if (night) 46 else 30, Color.red(accent), Color.green(accent), Color.blue(accent))
        val strokeColor = Color.argb(if (night) 120 else 95, Color.red(accent), Color.green(accent), Color.blue(accent))
        val bg = GradientDrawable().apply {
            shape = GradientDrawable.RECTANGLE
            cornerRadius = 999f * dp
            setColor(fillColor)
            setStroke((1f * dp).toInt().coerceAtLeast(1), strokeColor)
        }
        tv.background = bg
        tv.setTextColor(accent)
        tv.setTypeface(null, Typeface.BOLD)
        tv.text = formatTeamCompactLabel(team, verbose = verbose)
    }
}
