package io.qzz.ifly.agychat.data

import android.app.Activity
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.provider.Settings
import android.view.View
import android.widget.Toast
import androidx.core.content.FileProvider
import com.google.android.material.snackbar.Snackbar
import io.qzz.ifly.agychat.BuildConfig
import io.qzz.ifly.agychat.DownloadManagerActivity
import io.qzz.ifly.agychat.ThemeHelper
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import okhttp3.HttpUrl.Companion.toHttpUrlOrNull
import okhttp3.OkHttpClient
import okhttp3.Request
import org.json.JSONObject
import java.io.File
import java.io.FileInputStream
import java.security.MessageDigest
import java.util.Locale
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean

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
    internal const val ALLOWED_DOWNLOAD_PREFIX = "https://github.com/$REPO_SLUG/releases/download/"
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

    private val checkClient: OkHttpClient by lazy {
        OkHttpClient.Builder()
            .connectTimeout(8, TimeUnit.SECONDS)
            .readTimeout(12, TimeUnit.SECONDS)
            .followRedirects(true)
            .followSslRedirects(false)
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

    internal data class ProxyTier(val prefix: String, val label: String, val trustedForMetadata: Boolean)

    internal fun buildProxyTiers(context: Context): List<ProxyTier> {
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

    internal fun buildTierUrl(prefix: String, rawGithubUrl: String): String {
        return if (prefix.isEmpty()) rawGithubUrl else prefix + rawGithubUrl
    }

    internal fun isSafeApkName(name: String): Boolean =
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
                    if (!resp.isSuccessful || !resp.request.url.isHttps) return@use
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
                    if (!resp.isSuccessful || !resp.request.url.isHttps) return@use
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
    internal fun fetchExpectedSha256(context: Context, info: ReleaseUpdateInfo): String {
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
                    if (!resp.isSuccessful || !resp.request.url.isHttps) return@use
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

    internal fun sha256File(file: File): String {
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
        val notes = info.releaseNotes.ifBlank { "包含体验优化与稳定性修复。" }.take(1200)
        val primaryHost = getPrimaryProxy(activity).toHttpUrlOrNull()?.host.orEmpty().ifBlank { "CF 代理" }
        val msg = buildString {
            append("安装包：${info.apkName} ($sizeText)\n")
            append("下载策略：优先 $primaryHost 加速，失败自动降级公共代理与 GitHub 直连，支持后台下载管理并在安装前强制校验 SHA-256。\n\n")
            append("更新内容：\n")
            append(notes)
        }
        ThemeHelper.showConfirmSheet(
            context = activity,
            title = "发现新版本 ${info.versionTag}",
            subtitle = "当前版本 v${BuildConfig.VERSION_NAME}",
            message = msg,
            positiveText = "后台下载更新",
            neutralText = "忽略此版本",
            negativeText = "稍后再说",
            onPositive = {
                enqueueUpdateToDownloadManager(activity, scope, info)
            },
            onNeutral = {
                prefs(activity).edit().putString(KEY_SKIPPED_VERSION, info.versionTag).apply()
            }
        )
    }

    private fun enqueueUpdateToDownloadManager(
        activity: Activity,
        scope: CoroutineScope,
        info: ReleaseUpdateInfo
    ) {
        if (!isSafeApkName(info.apkName) || !info.apkRawUrl.startsWith(ALLOWED_DOWNLOAD_PREFIX)) {
            Toast.makeText(activity, "更新包元信息校验失败，已中止下载", Toast.LENGTH_LONG).show()
            return
        }
        val appCtx = activity.applicationContext
        scope.launch {
            val (task, alreadyVerifiedReady) = withContext(Dispatchers.IO) {
                DownloadTaskStore.enqueueAppUpdate(appCtx, info)
            }
            if (activity.isFinishing || activity.isDestroyed) return@launch
            if (alreadyVerifiedReady && task.localPath.isNotBlank()) {
                launchApkInstaller(activity, File(task.localPath))
                return@launch
            }
            val anchor: View? = activity.findViewById(android.R.id.content)
            if (anchor != null) {
                Snackbar.make(anchor, "已加入后台下载管理：${info.apkName}", Snackbar.LENGTH_LONG)
                    .setAction("下载管理") {
                        activity.startActivity(
                            Intent(activity, DownloadManagerActivity::class.java).apply {
                                putExtra(DownloadManagerActivity.EXTRA_HIGHLIGHT_TASK_ID, task.id)
                            }
                        )
                    }
                    .show()
            } else {
                Toast.makeText(activity, "已加入后台下载管理：${info.apkName}", Toast.LENGTH_LONG).show()
            }
        }
    }

    internal fun launchApkInstaller(activity: Activity, apkFile: File) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O && !activity.packageManager.canRequestPackageInstalls()) {
            Toast.makeText(activity, "请先允许「安装未知应用」权限，返回后可在下载管理中一键安装", Toast.LENGTH_LONG).show()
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
}
