package io.qzz.ifly.agychat.data

import android.app.Activity
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.provider.Settings
import android.widget.LinearLayout
import android.widget.ProgressBar
import android.widget.TextView
import android.widget.Toast
import androidx.appcompat.app.AlertDialog
import androidx.core.content.ContextCompat
import androidx.core.content.FileProvider
import androidx.lifecycle.DefaultLifecycleObserver
import androidx.lifecycle.LifecycleOwner
import io.qzz.ifly.agychat.BuildConfig
import io.qzz.ifly.agychat.R
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import okhttp3.Call
import okhttp3.HttpUrl.Companion.toHttpUrlOrNull
import okhttp3.OkHttpClient
import okhttp3.Request
import org.json.JSONObject
import java.io.File
import java.io.FileInputStream
import java.io.FileOutputStream
import java.io.IOException
import java.security.MessageDigest
import java.util.Locale
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicReference

data class ReleaseUpdateInfo(
    val versionTag: String,
    val releaseNotes: String,
    val apkName: String,
    val apkRawUrl: String,
    val apkSizeBytes: Long,
    val sha256RawUrl: String,
    val expectedSha256: String,
    val releasePageUrl: String,
    val checkedVia: String
)

/**
 * GitHub Release auto-updater with 3-tier HTTPS download acceleration:
 *   1. Primary Cloudflare Worker proxy (default: https://gh.ifly.qzz.io/)
 *   2. Public GitHub acceleration proxies (https://gh-proxy.com/, https://ghfast.top/)
 *   3. Direct GitHub fallback
 *
 * Security invariants:
 * - Only HTTPS proxy prefixes are permitted (never cleartext HTTP).
 * - Release asset URLs are strictly pinned to https://github.com/kegechen/iflyterm/releases/download/.
 * - Authoritative SHA-256 digests are fetched ONLY from trusted sources (primary proxy or direct GitHub)
 *   and verified Fail-Closed before launching the Android package installer.
 */
object AppUpdateManager {
    const val REPO_SLUG = "kegechen/iflyterm"
    const val DEFAULT_CF_PROXY = "https://gh.ifly.qzz.io/"
    private const val ALLOWED_DOWNLOAD_PREFIX = "https://github.com/$REPO_SLUG/releases/download/"
    private val PUBLIC_GH_PROXIES = listOf(
        "https://gh-proxy.com/",
        "https://ghfast.top/"
    )

    private const val PREF_NAME = "iflyterm_update_prefs"
    private const val KEY_LAST_CHECK_MS = "last_check_ms"
    private const val KEY_SKIPPED_VERSION = "skipped_version"
    private const val KEY_CUSTOM_PROXY = "custom_gh_proxy"
    private const val AUTO_CHECK_INTERVAL_MS = 6L * 3600L * 1000L

    private val safeApkNameRe = Regex("""^[A-Za-z0-9._-]+\.apk$""")
    private val apkVersionRe = Regex("""iFlyTerm-(v\d+\.\d+\.\d+)-arm64-release\.apk""", RegexOption.IGNORE_CASE)

    private val isChecking = AtomicBoolean(false)
    private val isDownloading = AtomicBoolean(false)

    private val checkClient: OkHttpClient by lazy {
        OkHttpClient.Builder()
            .connectTimeout(8, TimeUnit.SECONDS)
            .readTimeout(12, TimeUnit.SECONDS)
            .followRedirects(true)
            .followSslRedirects(true)
            .build()
    }

    private val downloadClient: OkHttpClient by lazy {
        OkHttpClient.Builder()
            .connectTimeout(12, TimeUnit.SECONDS)
            .readTimeout(45, TimeUnit.SECONDS)
            .followRedirects(true)
            .followSslRedirects(true)
            .build()
    }

    private fun prefs(context: Context) =
        context.applicationContext.getSharedPreferences(PREF_NAME, Context.MODE_PRIVATE)

    /**
     * Validates and normalizes an HTTPS proxy prefix.
     * Rejects cleartext HTTP, embedded credentials, query/fragment, or malformed hosts.
     */
    fun normalizeHttpsProxyPrefix(raw: String): String? {
        val s = raw.trim()
        if (s.isEmpty()) return ""
        if (s.any { it.isWhitespace() || it.code < 0x20 || it.code == 0x7f }) return null
        if (s.startsWith("http://", ignoreCase = true)) return null
        val candidate = if (s.startsWith("https://", ignoreCase = true)) s else "https://$s"
        val parsed = candidate.toHttpUrlOrNull() ?: return null
        if (!parsed.isHttps) return null
        if (parsed.host.isBlank()) return null
        if (parsed.username.isNotEmpty() || parsed.password.isNotEmpty()) return null
        if (parsed.query != null || parsed.fragment != null) return null
        val base = parsed.toString()
        return if (base.endsWith("/")) base else "$base/"
    }

    fun isValidCustomProxy(raw: String): Boolean = normalizeHttpsProxyPrefix(raw) != null

    fun getPrimaryProxy(context: Context): String {
        val saved = prefs(context).getString(KEY_CUSTOM_PROXY, null)?.trim()
        val raw = if (saved.isNullOrEmpty()) DEFAULT_CF_PROXY else saved
        return normalizeHttpsProxyPrefix(raw)?.ifEmpty { DEFAULT_CF_PROXY } ?: DEFAULT_CF_PROXY
    }

    fun setPrimaryProxy(context: Context, raw: String): Boolean {
        val norm = normalizeHttpsProxyPrefix(raw) ?: return false
        val ed = prefs(context).edit()
        if (norm.isEmpty()) {
            ed.remove(KEY_CUSTOM_PROXY)
        } else {
            ed.putString(KEY_CUSTOM_PROXY, norm)
        }
        ed.apply()
        return true
    }

    private data class ProxyTier(val prefix: String, val label: String, val trustedForMetadata: Boolean)

    private fun buildProxyTiers(context: Context): List<ProxyTier> {
        val out = mutableListOf<ProxyTier>()
        val seen = mutableSetOf<String>()
        val primary = getPrimaryProxy(context)
        if (primary.isNotEmpty() && seen.add(primary.lowercase(Locale.ROOT))) {
            val host = primary.toHttpUrlOrNull()?.host.orEmpty().ifBlank { primary }
            out.add(ProxyTier(primary, "$host 加速", trustedForMetadata = true))
        }
        for (pub in PUBLIC_GH_PROXIES) {
            val norm = normalizeHttpsProxyPrefix(pub).orEmpty()
            if (norm.isNotEmpty() && seen.add(norm.lowercase(Locale.ROOT))) {
                val host = norm.toHttpUrlOrNull()?.host.orEmpty().ifBlank { norm }
                out.add(ProxyTier(norm, "公共代理 ($host)", trustedForMetadata = false))
            }
        }
        out.add(ProxyTier("", "GitHub 直连", trustedForMetadata = true))
        return out
    }

    private fun buildTierUrl(prefix: String, rawGithubUrl: String): String {
        return if (prefix.isEmpty()) rawGithubUrl else prefix + rawGithubUrl
    }

    private fun isSafeApkName(name: String): Boolean =
        safeApkNameRe.matches(name) && !name.contains("..")

    fun isNewerVersion(remoteTag: String, currentVersion: String): Boolean {
        val r = parseSemver(remoteTag) ?: return false
        val c = parseSemver(currentVersion) ?: return false
        for (i in 0 until 3) {
            if (r[i] != c[i]) return r[i] > c[i]
        }
        return false
    }

    private fun parseSemver(raw: String): IntArray? {
        val cleaned = raw.trim().removePrefix("v").removePrefix("V").substringBefore('-').substringBefore('+')
        val parts = cleaned.split('.')
        if (parts.size != 3) return null
        val nums = IntArray(3)
        for (i in 0 until 3) {
            val v = parts[i].toIntOrNull() ?: return null
            if (v < 0) return null
            nums[i] = v
        }
        return nums
    }

    fun checkAndPromptIfNeeded(
        activity: Activity,
        scope: CoroutineScope,
        manual: Boolean
    ) {
        if (isDownloading.get()) {
            if (manual) Toast.makeText(activity, "更新正在下载中...", Toast.LENGTH_SHORT).show()
            return
        }
        val appCtx = activity.applicationContext
        val p = prefs(appCtx)
        val now = System.currentTimeMillis()
        if (!manual) {
            val last = p.getLong(KEY_LAST_CHECK_MS, 0L)
            if (now - last < AUTO_CHECK_INTERVAL_MS) return
        }
        if (!isChecking.compareAndSet(false, true)) {
            if (manual) Toast.makeText(activity, "正在检查更新，请稍候...", Toast.LENGTH_SHORT).show()
            return
        }
        if (manual) {
            Toast.makeText(activity, "正在检查新版本...", Toast.LENGTH_SHORT).show()
        }

        scope.launch {
            try {
                val result = withContext(Dispatchers.IO) { fetchLatestRelease(appCtx) }
                if (result != null) {
                    p.edit().putLong(KEY_LAST_CHECK_MS, System.currentTimeMillis()).apply()
                }
                if (activity.isFinishing || activity.isDestroyed) return@launch
                if (result == null) {
                    if (manual) {
                        Toast.makeText(activity, "检查更新失败，请稍后重试", Toast.LENGTH_SHORT).show()
                    }
                    return@launch
                }

                val currentVer = BuildConfig.VERSION_NAME
                if (!isNewerVersion(result.versionTag, currentVer)) {
                    if (manual) {
                        Toast.makeText(
                            activity,
                            "当前已是最新版本 (v$currentVer)",
                            Toast.LENGTH_SHORT
                        ).show()
                    }
                    return@launch
                }

                val skipped = p.getString(KEY_SKIPPED_VERSION, "").orEmpty()
                if (!manual && skipped.equals(result.versionTag, ignoreCase = true)) {
                    return@launch
                }

                showUpdateDialog(activity, scope, result)
            } catch (ce: CancellationException) {
                throw ce
            } finally {
                isChecking.set(false)
            }
        }
    }

    /**
     * Fetch release metadata ONLY via trusted tiers (primary CF proxy -> direct GitHub)
     * so an untrusted public proxy can never forge both version metadata and SHA-256 digests.
     */
    private fun fetchLatestRelease(context: Context): ReleaseUpdateInfo? {
        val trustedTiers = buildProxyTiers(context).filter { it.trustedForMetadata }
        val apiRawUrl = "https://api.github.com/repos/$REPO_SLUG/releases/latest"
        val ua = "iFlyTerm-Android/${BuildConfig.VERSION_NAME}"

        for (tier in trustedTiers) {
            try {
                val req = Request.Builder()
                    .url(buildTierUrl(tier.prefix, apiRawUrl))
                    .header("User-Agent", ua)
                    .header("Accept", "application/vnd.github+json")
                    .build()
                checkClient.newCall(req).execute().use { resp ->
                    if (!resp.isSuccessful) return@use
                    val bodyStr = resp.body?.string().orEmpty()
                    if (bodyStr.isBlank()) return@use
                    val parsed = parseReleaseApiJson(bodyStr, tier.label)
                    if (parsed != null) return parsed
                }
            } catch (_: Throwable) {
            }
        }

        // Fallback: fetch SHA256SUMS.txt from latest release (zero GitHub API rate limit).
        val sumsRawUrl = "https://github.com/$REPO_SLUG/releases/latest/download/SHA256SUMS.txt"
        for (tier in trustedTiers) {
            try {
                val req = Request.Builder()
                    .url(buildTierUrl(tier.prefix, sumsRawUrl))
                    .header("User-Agent", ua)
                    .build()
                checkClient.newCall(req).execute().use { resp ->
                    if (!resp.isSuccessful) return@use
                    val text = resp.body?.string().orEmpty()
                    val parsed = parseFromSha256Sums(text, tier.label)
                    if (parsed != null) return parsed
                }
            } catch (_: Throwable) {
            }
        }
        return null
    }

    private fun parseReleaseApiJson(bodyStr: String, checkedVia: String): ReleaseUpdateInfo? {
        val root = JSONObject(bodyStr)
        val tag = root.optString("tag_name").trim()
        if (parseSemver(tag) == null) return null
        val notes = root.optString("body").trim()
        // Always pin release page URL to the canonical GitHub repo tag URL.
        val canonicalReleasePage = "https://github.com/$REPO_SLUG/releases/tag/$tag"
        val assets = root.optJSONArray("assets") ?: return null
        var apkName = ""
        var apkUrl = ""
        var apkSize = 0L
        var shaUrl = ""
        for (i in 0 until assets.length()) {
            val a = assets.optJSONObject(i) ?: continue
            val name = a.optString("name").trim()
            val dl = a.optString("browser_download_url").trim()
            if (!dl.startsWith(ALLOWED_DOWNLOAD_PREFIX)) continue
            if (name.equals("SHA256SUMS.txt", ignoreCase = true)) {
                shaUrl = dl
            }
            if (isSafeApkName(name) &&
                !name.contains("unsigned", ignoreCase = true) &&
                !name.contains("debug", ignoreCase = true)
            ) {
                apkName = name
                apkUrl = dl
                apkSize = a.optLong("size", 0L)
            }
        }
        if (apkName.isBlank() || apkUrl.isBlank()) return null
        return ReleaseUpdateInfo(
            versionTag = tag,
            releaseNotes = notes,
            apkName = apkName,
            apkRawUrl = apkUrl,
            apkSizeBytes = apkSize,
            sha256RawUrl = shaUrl.ifBlank { "$ALLOWED_DOWNLOAD_PREFIX$tag/SHA256SUMS.txt" },
            expectedSha256 = "",
            releasePageUrl = canonicalReleasePage,
            checkedVia = checkedVia
        )
    }

    private fun parseFromSha256Sums(text: String, checkedVia: String): ReleaseUpdateInfo? {
        for (rawLine in text.lineSequence()) {
            val line = rawLine.trim()
            val match = apkVersionRe.find(line) ?: continue
            val sha = line.substringBefore(' ').trim().lowercase(Locale.ROOT)
            val tag = match.groupValues[1]
            val apkName = match.value
            if (!isSafeApkName(apkName)) continue
            val validSha = if (sha.length == 64 && sha.all { it in '0'..'9' || it in 'a'..'f' }) sha else ""
            if (validSha.isEmpty()) continue
            return ReleaseUpdateInfo(
                versionTag = tag,
                releaseNotes = "",
                apkName = apkName,
                apkRawUrl = "$ALLOWED_DOWNLOAD_PREFIX$tag/$apkName",
                apkSizeBytes = 0L,
                sha256RawUrl = "$ALLOWED_DOWNLOAD_PREFIX$tag/SHA256SUMS.txt",
                expectedSha256 = validSha,
                releasePageUrl = "https://github.com/$REPO_SLUG/releases/tag/$tag",
                checkedVia = checkedVia
            )
        }
        return null
    }

    /** Fetch authoritative SHA-256 ONLY from trusted tiers (primary proxy or direct GitHub). */
    private fun fetchExpectedSha256(context: Context, info: ReleaseUpdateInfo): String {
        if (info.expectedSha256.length == 64) return info.expectedSha256
        if (!info.sha256RawUrl.startsWith(ALLOWED_DOWNLOAD_PREFIX)) return ""
        val ua = "iFlyTerm-Android/${BuildConfig.VERSION_NAME}"
        for (tier in buildProxyTiers(context).filter { it.trustedForMetadata }) {
            try {
                val req = Request.Builder()
                    .url(buildTierUrl(tier.prefix, info.sha256RawUrl))
                    .header("User-Agent", ua)
                    .build()
                checkClient.newCall(req).execute().use { resp ->
                    if (!resp.isSuccessful) return@use
                    val text = resp.body?.string().orEmpty()
                    for (line in text.lineSequence()) {
                        val trimmed = line.trim()
                        if (trimmed.endsWith(info.apkName, ignoreCase = true)) {
                            val hex = trimmed.substringBefore(' ').trim().lowercase(Locale.ROOT)
                            if (hex.length == 64 && hex.all { it in '0'..'9' || it in 'a'..'f' }) {
                                return hex
                            }
                        }
                    }
                }
            } catch (_: Throwable) {
            }
        }
        return ""
    }

    private fun sha256File(file: File): String {
        val digest = MessageDigest.getInstance("SHA-256")
        FileInputStream(file).use { input ->
            val buf = ByteArray(32 * 1024)
            while (true) {
                val n = input.read(buf)
                if (n <= 0) break
                digest.update(buf, 0, n)
            }
        }
        return digest.digest().joinToString("") { "%02x".format(it) }
    }

    private fun showUpdateDialog(
        activity: Activity,
        scope: CoroutineScope,
        info: ReleaseUpdateInfo
    ) {
        val sizeText = if (info.apkSizeBytes > 0) {
            String.format(Locale.US, "%.1f MB", info.apkSizeBytes / (1024.0 * 1024.0))
        } else {
            "未知大小"
        }
        val notes = info.releaseNotes.ifBlank { "包含体验优化与稳定性修复。" }.take(900)
        val primaryHost = getPrimaryProxy(activity).toHttpUrlOrNull()?.host.orEmpty().ifBlank { "CF 代理" }
        val msg = buildString {
            append("发现新版本 ${info.versionTag}（当前 v${BuildConfig.VERSION_NAME}）\n")
            append("安装包：${info.apkName} ($sizeText)\n")
            append("下载策略：优先 $primaryHost 加速，失败自动降级公共代理与 GitHub 直连，安装前强制校验 SHA-256。\n\n")
            append("更新内容：\n")
            append(notes)
        }
        AlertDialog.Builder(activity)
            .setTitle("发现新版本 ${info.versionTag}")
            .setMessage(msg)
            .setPositiveButton("立即下载更新") { _, _ ->
                startDownloadAndInstall(activity, scope, info)
            }
            .setNeutralButton("忽略此版本") { _, _ ->
                prefs(activity).edit().putString(KEY_SKIPPED_VERSION, info.versionTag).apply()
            }
            .setNegativeButton("稍后再说", null)
            .show()
    }

    private fun startDownloadAndInstall(
        activity: Activity,
        scope: CoroutineScope,
        info: ReleaseUpdateInfo
    ) {
        if (!isSafeApkName(info.apkName) || !info.apkRawUrl.startsWith(ALLOWED_DOWNLOAD_PREFIX)) {
            Toast.makeText(activity, "更新包元信息校验失败，已中止下载", Toast.LENGTH_LONG).show()
            return
        }
        if (!isDownloading.compareAndSet(false, true)) {
            Toast.makeText(activity, "已有更新任务正在下载", Toast.LENGTH_SHORT).show()
            return
        }

        val dp = activity.resources.displayMetrics.density
        val box = LinearLayout(activity).apply {
            orientation = LinearLayout.VERTICAL
            setPadding((20 * dp).toInt(), (14 * dp).toInt(), (20 * dp).toInt(), (8 * dp).toInt())
        }
        val tvStatus = TextView(activity).apply {
            text = "正在获取权威 SHA-256 校验值..."
            textSize = 13f
            setTextColor(ContextCompat.getColor(activity, R.color.text_primary))
        }
        val pb = ProgressBar(activity, null, android.R.attr.progressBarStyleHorizontal).apply {
            isIndeterminate = true
            max = 100
        }
        box.addView(tvStatus)
        box.addView(
            pb,
            LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply { topMargin = (12 * dp).toInt() }
        )

        val cancelled = AtomicBoolean(false)
        val activeCall = AtomicReference<Call?>(null)
        val progressDialog = AlertDialog.Builder(activity)
            .setTitle("正在下载 ${info.versionTag}")
            .setView(box)
            .setCancelable(false)
            .setNegativeButton("取消") { _, _ ->
                cancelled.set(true)
                activeCall.get()?.cancel()
            }
            .show()

        val owner = activity as? LifecycleOwner
        val lifecycleObserver = object : DefaultLifecycleObserver {
            override fun onDestroy(owner: LifecycleOwner) {
                cancelled.set(true)
                activeCall.get()?.cancel()
                if (progressDialog.isShowing) {
                    runCatching { progressDialog.dismiss() }
                }
            }
        }
        owner?.lifecycle?.addObserver(lifecycleObserver)
        progressDialog.setOnDismissListener {
            owner?.lifecycle?.removeObserver(lifecycleObserver)
        }

        scope.launch {
            try {
                val apkFile = withContext(Dispatchers.IO) {
                    val expectedSha = fetchExpectedSha256(activity.applicationContext, info)
                    if (expectedSha.length != 64) {
                        throw IOException("无法获取权威 SHA-256 校验值，已拒绝不安全安装")
                    }

                    val updatesDir = File(activity.cacheDir, "updates").apply { mkdirs() }
                    val canonicalDir = updatesDir.canonicalPath
                    val targetFile = File(updatesDir, info.apkName)
                    val partFile = File(updatesDir, "${info.apkName}.part")
                    if (!targetFile.canonicalPath.startsWith(canonicalDir + File.separator) ||
                        !partFile.canonicalPath.startsWith(canonicalDir + File.separator)
                    ) {
                        throw IOException("非法安装包路径")
                    }

                    updatesDir.listFiles()?.forEach { old ->
                        if (old.isFile && old.name != info.apkName && old.name != partFile.name) {
                            runCatching { old.delete() }
                        }
                    }

                    // Reuse verified cached APK if user just returned from unknown-sources permission settings.
                    if (targetFile.isFile && targetFile.length() >= 100_000L) {
                        val existingSha = runCatching { sha256File(targetFile) }.getOrDefault("")
                        if (existingSha.equals(expectedSha, ignoreCase = true)) {
                            DiagLogStore.log("Update", "Reusing verified cached APK ${info.apkName}")
                            return@withContext targetFile
                        }
                        runCatching { targetFile.delete() }
                    }

                    val tiers = buildProxyTiers(activity.applicationContext)
                    val ua = "iFlyTerm-Android/${BuildConfig.VERSION_NAME}"
                    var lastErr: Throwable? = null

                    try {
                        for (tier in tiers) {
                            if (cancelled.get()) throw IOException("已取消下载")
                            withContext(Dispatchers.Main) {
                                if (progressDialog.isShowing) {
                                    pb.isIndeterminate = true
                                    tvStatus.text = "尝试通过 ${tier.label} 下载..."
                                }
                            }
                            try {
                                runCatching { partFile.delete() }
                                val req = Request.Builder()
                                    .url(buildTierUrl(tier.prefix, info.apkRawUrl))
                                    .header("User-Agent", ua)
                                    .build()
                                val call = downloadClient.newCall(req)
                                activeCall.set(call)
                                call.execute().use { resp ->
                                    if (!resp.isSuccessful) {
                                        throw IOException("HTTP ${resp.code}")
                                    }
                                    val body = resp.body ?: throw IOException("响应体为空")
                                    val total = body.contentLength().takeIf { it > 0 } ?: info.apkSizeBytes
                                    val digest = MessageDigest.getInstance("SHA-256")
                                    var downloaded = 0L
                                    var lastUiMs = 0L
                                    body.byteStream().use { input ->
                                        FileOutputStream(partFile).use { output ->
                                            val buf = ByteArray(32 * 1024)
                                            while (true) {
                                                if (cancelled.get()) throw IOException("已取消下载")
                                                val n = input.read(buf)
                                                if (n <= 0) break
                                                output.write(buf, 0, n)
                                                digest.update(buf, 0, n)
                                                downloaded += n
                                                val now = System.currentTimeMillis()
                                                if (now - lastUiMs >= 180L) {
                                                    lastUiMs = now
                                                    val snapDl = downloaded
                                                    withContext(Dispatchers.Main) {
                                                        if (progressDialog.isShowing) {
                                                            if (total > 0) {
                                                                pb.isIndeterminate = false
                                                                pb.progress = ((snapDl * 100L) / total).toInt().coerceIn(0, 100)
                                                                tvStatus.text = "${tier.label} · ${formatMb(snapDl)} / ${formatMb(total)} (${pb.progress}%)"
                                                            } else {
                                                                tvStatus.text = "${tier.label} · 已下载 ${formatMb(snapDl)}"
                                                            }
                                                        }
                                                    }
                                                }
                                            }
                                        }
                                    }
                                    if (downloaded < 100_000L) {
                                        throw IOException("安装包体积异常 (${downloaded}B)")
                                    }
                                    val actualSha = digest.digest().joinToString("") { "%02x".format(it) }
                                    if (!actualSha.equals(expectedSha, ignoreCase = true)) {
                                        runCatching { partFile.delete() }
                                        throw IOException("SHA-256 校验失败，切换下一通道")
                                    }
                                    if (targetFile.exists()) targetFile.delete()
                                    if (!partFile.renameTo(targetFile)) {
                                        partFile.copyTo(targetFile, overwrite = true)
                                        partFile.delete()
                                    }
                                    DiagLogStore.log("Update", "Downloaded ${info.apkName} via ${tier.label} (${downloaded}B, sha=${actualSha.take(12)})")
                                    return@withContext targetFile
                                }
                            } catch (t: Throwable) {
                                runCatching { partFile.delete() }
                                lastErr = t
                                DiagLogStore.log("Update", "Tier ${tier.label} failed: ${t.message}")
                                if (cancelled.get()) throw t
                            } finally {
                                activeCall.set(null)
                            }
                        }
                        throw lastErr ?: IOException("所有下载通道均失败")
                    } finally {
                        if (cancelled.get()) {
                            runCatching { partFile.delete() }
                        }
                    }
                }

                if (progressDialog.isShowing) progressDialog.dismiss()
                if (!activity.isFinishing && !activity.isDestroyed) {
                    launchApkInstaller(activity, apkFile)
                }
            } catch (ce: CancellationException) {
                cancelled.set(true)
                activeCall.get()?.cancel()
                if (progressDialog.isShowing) runCatching { progressDialog.dismiss() }
                throw ce
            } catch (t: Throwable) {
                if (progressDialog.isShowing) progressDialog.dismiss()
                if (!cancelled.get() && !activity.isFinishing && !activity.isDestroyed) {
                    AlertDialog.Builder(activity)
                        .setTitle("下载更新失败")
                        .setMessage("错误：${t.message}\n\n也可以直接前往 GitHub Release 页面手动下载。")
                        .setPositiveButton("浏览器打开 Release") { _, _ ->
                            runCatching {
                                activity.startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(info.releasePageUrl)))
                            }
                        }
                        .setNegativeButton("关闭", null)
                        .show()
                }
            } finally {
                isDownloading.set(false)
            }
        }
    }

    private fun launchApkInstaller(activity: Activity, apkFile: File) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O && !activity.packageManager.canRequestPackageInstalls()) {
            Toast.makeText(activity, "请先允许「安装未知应用」权限，返回后再次点击更新将直接安装", Toast.LENGTH_LONG).show()
            runCatching {
                activity.startActivity(
                    Intent(
                        Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                        Uri.parse("package:${activity.packageName}")
                    )
                )
            }
            return
        }
        val uri = FileProvider.getUriForFile(
            activity,
            "${activity.packageName}.fileprovider",
            apkFile
        )
        val intent = Intent(Intent.ACTION_VIEW).apply {
            setDataAndType(uri, "application/vnd.android.package-archive")
            addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
            addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        }
        runCatching {
            activity.startActivity(intent)
        }.onFailure {
            Toast.makeText(activity, "无法调起系统安装器：${it.message}", Toast.LENGTH_LONG).show()
        }
    }

    private fun formatMb(bytes: Long): String =
        String.format(Locale.US, "%.1f MB", bytes / (1024.0 * 1024.0))
}
