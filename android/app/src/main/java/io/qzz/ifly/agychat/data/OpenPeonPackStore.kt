package io.qzz.ifly.agychat.data

import android.content.Context
import okhttp3.OkHttpClient
import okhttp3.Request
import org.json.JSONArray
import org.json.JSONObject
import java.io.ByteArrayOutputStream
import java.io.File
import java.io.IOException
import java.net.URLEncoder
import java.security.MessageDigest
import java.util.Locale
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.TimeUnit

data class RegistrySoundPack(
    val name: String,
    val displayName: String,
    val description: String,
    val language: String,
    val trustTier: String,
    val soundCount: Int,
    val totalSizeBytes: Long,
    val sourceRepo: String,
    val sourceRef: String,
    val sourcePath: String,
    val manifestSha256: String,
    val categories: List<String>
)

data class PackInstallResult(
    val pack: AgySoundPack,
    val downloadedCount: Int,
    val skippedCount: Int
)

/**
 * Pure-Android OpenPeon / CESP voice pack store.
 *
 * Lets users browse and install community voice packs directly on Android without requiring
 * any PC hook or peon-ping installation. Packs are persisted under filesDir/openpeon_packs/
 * and strictly verified (HTTPS-only, per-segment RFC 3986 URL encoding, canonical containment,
 * audio extension & MIME checks, 2 MiB clip cap, fail-closed SHA-256 verification).
 */
object OpenPeonPackStore {

    private const val REGISTRY_RAW_URL = "https://raw.githubusercontent.com/PeonPing/registry/main/index.json"
    private const val REGISTRY_PAGES_URL = "https://peonping.github.io/registry/index.json"
    private const val REGISTRY_CACHE_TTL_MS = 10L * 60L * 1000L
    private const val MAX_REGISTRY_BYTES = 2 * 1024 * 1024
    private const val MAX_MANIFEST_BYTES = 512 * 1024
    private const val MAX_CLIP_BYTES = 2 * 1024 * 1024
    private const val MAX_CLIPS_PER_CAT = 24
    private const val MAX_LOCAL_PACKS = 64
    private const val MAX_PATH_SEGMENTS = 8
    private const val MAX_SEGMENT_LEN = 128

    private val SAFE_PACK_NAME_RE = Regex("""^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$""")
    private val SAFE_REPO_RE = Regex("""^[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}$""")
    private val SAFE_REF_RE = Regex("""^[A-Za-z0-9._/-]{1,80}$""")
    private val HEX_SHA256_RE = Regex("""^[a-fA-F0-9]{64}$""")
    private val ALLOWED_EXTS = setOf("mp3", "wav", "ogg", "m4a", "flac")

    private val FEATURED_ORDER = listOf(
        "peon",
        "peasant",
        "glados",
        "sc_kerrigan",
        "sc_battlecruiser",
        "ra2_kirov",
        "dota2_axe",
        "tf2_engineer",
        "duke_nukem",
        "hd2_helldiver"
    ).withIndex().associate { it.value to it.index }

    private val httpClient: OkHttpClient by lazy {
        OkHttpClient.Builder()
            .connectTimeout(8, TimeUnit.SECONDS)
            .readTimeout(15, TimeUnit.SECONDS)
            .callTimeout(25, TimeUnit.SECONDS)
            .followRedirects(true)
            .followSslRedirects(false) // Never allow HTTPS -> HTTP downgrade
            .build()
    }

    private val registryLock = Any()
    private var cachedRegistry: List<RegistrySoundPack>? = null
    private var cachedRegistryAtMs: Long = 0L

    private val localCacheLock = Any()
    private var cachedLocalPacks: List<AgySoundPack>? = null

    private val packLocks = ConcurrentHashMap<String, Any>()

    private fun packLock(name: String): Any =
        packLocks.computeIfAbsent(name.trim().lowercase(Locale.US)) { Any() }

    private fun invalidateLocalCache() {
        synchronized(localCacheLock) {
            cachedLocalPacks = null
        }
    }

    private fun packsRootDir(context: Context): File {
        return File(context.applicationContext.filesDir, "openpeon_packs")
    }

    fun isValidPackName(name: String): Boolean {
        val s = name.trim()
        return SAFE_PACK_NAME_RE.matches(s) && !s.contains("..")
    }

    private fun isValidRepo(repo: String): Boolean {
        val s = repo.trim()
        if (!SAFE_REPO_RE.matches(s)) return false
        val parts = s.split('/')
        if (parts.size != 2) return false
        return parts.all { p -> p.isNotEmpty() && p != "." && p != ".." && !p.contains("..") }
    }

    private fun isValidRef(ref: String): Boolean {
        val s = ref.trim()
        if (!SAFE_REF_RE.matches(s)) return false
        if (s.startsWith("/") || s.endsWith("/") || s.contains("//")) return false
        val segs = s.split('/')
        return segs.none { it.isEmpty() || it == "." || it == ".." || it.contains("..") }
    }

    fun sanitizeRelSoundPath(raw: String): String {
        val norm = raw.trim().replace('\\', '/')
        if (norm.isEmpty() || norm.startsWith("/") || norm.contains(':')) return ""
        if (norm.any { it.code < 0x20 || it.code == 0x7f || it == '?' || it == '#' || it == '%' }) return ""
        val segments = norm.split('/').filter { it.isNotEmpty() }
        if (segments.isEmpty() || segments.size > MAX_PATH_SEGMENTS) return ""
        if (segments.any { it == "." || it == ".." || it.length > MAX_SEGMENT_LEN }) return ""
        val cleaned = segments.joinToString("/")
        val ext = cleaned.substringAfterLast('.', "").lowercase(Locale.US)
        if (ext !in ALLOWED_EXTS) return ""
        return cleaned
    }

    private fun sanitizeSourcePath(raw: String): String? {
        val norm = raw.trim().replace('\\', '/').trim('/')
        if (norm.isEmpty()) return ""
        if (norm.contains(':') || norm.any { it.code < 0x20 || it.code == 0x7f || it == '?' || it == '#' || it == '%' }) {
            return null
        }
        val segments = norm.split('/').filter { it.isNotEmpty() }
        if (segments.size > MAX_PATH_SEGMENTS) return null
        if (segments.any { it == "." || it == ".." || it.length > MAX_SEGMENT_LEN }) return null
        return segments.joinToString("/")
    }

    private fun encodePathSegments(path: String): String {
        if (path.isEmpty()) return ""
        return path.split('/').joinToString("/") { seg ->
            URLEncoder.encode(seg, "UTF-8").replace("+", "%20")
        }
    }

    private fun findPackDir(root: File, packName: String): File? {
        val direct = File(root, packName)
        if (direct.isDirectory) return direct
        val lower = packName.lowercase(Locale.US)
        return root.listFiles()?.firstOrNull { it.isDirectory && it.name.equals(lower, ignoreCase = true) }
    }

    /** Resolves a local audio file strictly contained inside filesDir/openpeon_packs/<packName>. */
    fun resolveLocalClipFile(context: Context, packName: String, relFile: String): File? {
        val cleanPack = packName.trim()
        if (!isValidPackName(cleanPack)) return null
        val cleanRel = sanitizeRelSoundPath(relFile)
        if (cleanRel.isEmpty()) return null
        val packDir = findPackDir(packsRootDir(context), cleanPack) ?: return null
        val rootCanon = runCatching { packDir.canonicalFile }.getOrNull() ?: return null
        val direct = File(packDir, cleanRel)
        val leafFallback = File(File(packDir, "sounds"), cleanRel.substringAfterLast('/'))
        val candidate = when {
            direct.isFile -> direct
            leafFallback.isFile -> leafFallback
            else -> return null
        }
        val candCanon = runCatching { candidate.canonicalFile }.getOrNull() ?: return null
        val rootPrefix = rootCanon.path + File.separator
        if (!candCanon.path.startsWith(rootPrefix)) return null
        if (candCanon.length() <= 0L || candCanon.length() > MAX_CLIP_BYTES) return null
        return candCanon
    }

    fun listLocalPacks(context: Context, forceRefresh: Boolean = false): List<AgySoundPack> {
        if (!forceRefresh) {
            synchronized(localCacheLock) {
                cachedLocalPacks?.let { return it }
            }
        }
        val root = packsRootDir(context)
        cleanupStaleTempDirs(root)
        val dirs = root.listFiles()
            ?.filter { it.isDirectory && isValidPackName(it.name) }
            ?.sortedBy { it.name.lowercase(Locale.US) }
            ?: emptyList()
        val out = ArrayList<AgySoundPack>()
        for (dir in dirs.take(MAX_LOCAL_PACKS)) {
            loadLocalPackFromDir(context, dir.name, dir)?.let { out.add(it) }
        }
        synchronized(localCacheLock) {
            cachedLocalPacks = out
        }
        return out
    }

    fun getLocalPack(context: Context, packName: String): AgySoundPack? {
        val clean = packName.trim()
        if (!isValidPackName(clean)) return null
        val cached = listLocalPacks(context).firstOrNull { it.name.equals(clean, ignoreCase = true) }
        if (cached != null) return cached
        val dir = findPackDir(packsRootDir(context), clean) ?: return null
        return loadLocalPackFromDir(context, dir.name, dir)
    }

    fun deleteLocalPack(context: Context, packName: String): Boolean {
        val clean = packName.trim()
        if (!isValidPackName(clean)) return false
        synchronized(packLock(clean)) {
            val dir = findPackDir(packsRootDir(context), clean)
            val removed = if (dir != null && dir.exists()) {
                runCatching { dir.deleteRecursively() }.getOrDefault(false)
            } else {
                false
            }
            invalidateLocalCache()
            return removed
        }
    }

    private fun cleanupStaleTempDirs(root: File) {
        val cutoff = System.currentTimeMillis() - 5L * 60L * 1000L
        root.listFiles()?.forEach { f ->
            if (f.isDirectory && (f.name.startsWith(".tmp_") || f.name.startsWith(".bak_")) && f.lastModified() < cutoff) {
                runCatching { f.deleteRecursively() }
            }
        }
    }

    private fun loadLocalPackFromDir(context: Context, packName: String, packDir: File): AgySoundPack? {
        val manifestFile = File(packDir, "openpeon.json").takeIf { it.isFile && it.length() in 1..MAX_MANIFEST_BYTES }
            ?: File(packDir, "manifest.json").takeIf { it.isFile && it.length() in 1..MAX_MANIFEST_BYTES }
            ?: return null
        val raw = runCatching { manifestFile.readText(Charsets.UTF_8) }.getOrNull() ?: return null
        val root = runCatching { JSONObject(raw) }.getOrNull() ?: return null
        val catsObj = root.optJSONObject("categories") ?: return null

        val cats = LinkedHashMap<String, List<AgySoundClip>>()
        var total = 0
        for (catName in SoundEffectManager.CORE_CATEGORIES) {
            val catEntry = catsObj.optJSONObject(catName) ?: continue
            val arr = catEntry.optJSONArray("sounds") ?: continue
            val clips = ArrayList<AgySoundClip>()
            val seen = HashSet<String>()
            for (i in 0 until arr.length()) {
                if (clips.size >= MAX_CLIPS_PER_CAT) break
                val o = arr.optJSONObject(i) ?: continue
                val rel = sanitizeRelSoundPath(o.optString("file", ""))
                if (rel.isEmpty() || !seen.add(rel.lowercase(Locale.US))) continue
                if (resolveLocalClipFile(context, packName, rel) == null) continue
                clips.add(AgySoundClip(file = rel, label = o.optString("label", "").trim().take(80)))
            }
            if (clips.isNotEmpty()) {
                cats[catName] = clips
                total += clips.size
            }
        }
        if (total == 0) return null
        val display = root.optString("display_name", "").trim().ifBlank { packName }.take(64)
        val lang = root.optString("language", "").trim().take(16)
        return AgySoundPack(
            name = packName,
            displayName = display,
            language = lang,
            categories = cats
        )
    }

    fun fetchRegistryIndex(
        forceRefresh: Boolean = false,
        isCancelled: () -> Boolean = { false }
    ): List<RegistrySoundPack> {
        if (!forceRefresh) {
            synchronized(registryLock) {
                val cached = cachedRegistry
                if (cached != null && System.currentTimeMillis() - cachedRegistryAtMs < REGISTRY_CACHE_TTL_MS) {
                    return cached
                }
            }
        }
        val candidates = listOf(
            "https://gh-proxy.com/$REGISTRY_RAW_URL",
            "https://ghfast.top/$REGISTRY_RAW_URL",
            "https://cdn.jsdelivr.net/gh/PeonPing/registry@main/index.json",
            REGISTRY_RAW_URL,
            REGISTRY_PAGES_URL
        )
        var lastErr: Throwable? = null
        var parsedResult: List<RegistrySoundPack>? = null
        for (url in candidates) {
            if (isCancelled()) throw IOException("已取消加载")
            try {
                val bytes = downloadBytes(url, MAX_REGISTRY_BYTES, expectBinaryAudio = false, isCancelled = isCancelled)
                val parsed = parseRegistryJson(String(bytes, Charsets.UTF_8))
                if (parsed.isEmpty()) {
                    throw IOException("目录为空")
                }
                parsedResult = parsed
                break
            } catch (t: Throwable) {
                lastErr = t
            }
        }
        val finalList = parsedResult
            ?: throw IOException("无法拉取社区语音包目录：${lastErr?.message ?: "网络不可用"}")
        synchronized(registryLock) {
            cachedRegistry = finalList
            cachedRegistryAtMs = System.currentTimeMillis()
        }
        return finalList
    }

    internal fun parseRegistryJson(raw: String): List<RegistrySoundPack> {
        val root = JSONObject(raw)
        val arr = root.optJSONArray("packs") ?: JSONArray()
        val out = ArrayList<RegistrySoundPack>(arr.length())
        val seen = HashSet<String>()
        for (i in 0 until arr.length()) {
            val o = arr.optJSONObject(i) ?: continue
            val name = o.optString("name", "").trim()
            if (!isValidPackName(name) || !seen.add(name.lowercase(Locale.US))) continue
            val repo = o.optString("source_repo", "").trim()
            val ref = o.optString("source_ref", "").trim()
            val srcPath = sanitizeSourcePath(o.optString("source_path", "")) ?: continue
            if (!isValidRepo(repo) || !isValidRef(ref)) continue
            val catsArr = o.optJSONArray("categories")
            val cats = mutableListOf<String>()
            if (catsArr != null) {
                for (j in 0 until catsArr.length()) {
                    val c = catsArr.optString(j, "").trim()
                    if (c.isNotEmpty()) cats.add(c)
                }
            }
            // Only surface packs that include at least one of the 4 core categories (or omit category list).
            if (cats.isNotEmpty() && cats.none { it in SoundEffectManager.CORE_CATEGORIES }) continue
            val rawSha = o.optString("manifest_sha256", "").trim()
            // Fail-closed: reject entries with malformed non-empty SHA-256 instead of silently skipping verification.
            if (rawSha.isNotEmpty() && !HEX_SHA256_RE.matches(rawSha)) continue
            out.add(
                RegistrySoundPack(
                    name = name,
                    displayName = o.optString("display_name", "").trim().ifBlank { name }.take(64),
                    description = o.optString("description", "").trim().take(120),
                    language = o.optString("language", "").trim().take(16),
                    trustTier = o.optString("trust_tier", "").trim().lowercase(Locale.US),
                    soundCount = o.optInt("sound_count", 0).coerceAtLeast(0),
                    totalSizeBytes = o.optLong("total_size_bytes", 0L).coerceAtLeast(0L),
                    sourceRepo = repo,
                    sourceRef = ref,
                    sourcePath = srcPath,
                    manifestSha256 = rawSha,
                    categories = cats
                )
            )
        }
        out.sortWith(
            compareBy<RegistrySoundPack>(
                { FEATURED_ORDER[it.name.lowercase(Locale.US)] ?: Int.MAX_VALUE },
                {
                    when (it.trustTier) {
                        "official" -> 0
                        "verified" -> 1
                        else -> 2
                    }
                },
                { it.displayName.lowercase(Locale.US) }
            )
        )
        return out
    }

    /**
     * Downloads openpeon.json + core 4 categories' clips into a staging dir, verifies SHA-256
     * digests when declared, and atomically installs into filesDir/openpeon_packs/<packName>.
     */
    fun installPackFromRegistry(
        context: Context,
        entry: RegistrySoundPack,
        isCancelled: () -> Boolean = { false },
        onProgress: (done: Int, total: Int) -> Unit
    ): PackInstallResult {
        if (!isValidPackName(entry.name)) throw IOException("非法语音包名")
        if (!isValidRepo(entry.sourceRepo) || !isValidRef(entry.sourceRef)) {
            throw IOException("语音包源地址不合法")
        }
        val cleanPath = sanitizeSourcePath(entry.sourcePath) ?: throw IOException("语音包路径不合法")
        if (entry.manifestSha256.isNotEmpty() && !HEX_SHA256_RE.matches(entry.manifestSha256)) {
            throw IOException("语音包清单校验值格式非法")
        }

        val existingLocal = listLocalPacks(context)
        val alreadyExists = existingLocal.any { it.name.equals(entry.name, ignoreCase = true) }
        if (!alreadyExists && existingLocal.size >= MAX_LOCAL_PACKS) {
            throw IOException("本机语音包数量已达上限（$MAX_LOCAL_PACKS 套），请先删除不常用的语音包")
        }

        val basePrefixes = buildRawBaseUrls(entry.sourceRepo, entry.sourceRef, cleanPath)
        var preferredIdx = 0
        var manifestBytes: ByteArray? = null
        var mfJson: JSONObject? = null
        var lastErr: Throwable? = null
        for ((idx, base) in basePrefixes.withIndex()) {
            if (isCancelled()) throw IOException("已取消下载")
            try {
                val candidate = downloadBytes("$base/openpeon.json", MAX_MANIFEST_BYTES, expectBinaryAudio = false, isCancelled = isCancelled)
                if (entry.manifestSha256.isNotEmpty()) {
                    val actual = sha256Hex(candidate)
                    if (!actual.equals(entry.manifestSha256, ignoreCase = true)) {
                        throw IOException("manifest 校验失败")
                    }
                }
                val parsedMf = JSONObject(String(candidate, Charsets.UTF_8))
                if (parsedMf.optJSONObject("categories") == null) {
                    throw IOException("语音包清单缺少 categories")
                }
                manifestBytes = candidate
                mfJson = parsedMf
                preferredIdx = idx
                break
            } catch (t: Throwable) {
                lastErr = t
            }
        }
        val mfRawBytes = manifestBytes ?: throw IOException("拉取语音包清单失败：${lastErr?.message ?: "网络异常"}")
        val catsObj = mfJson!!.getJSONObject("categories")

        data class ClipDownloadSpec(val relPath: String, val expectedSha256: String)
        val specs = ArrayList<ClipDownloadSpec>()
        val seenFiles = HashSet<String>()
        for (cat in SoundEffectManager.CORE_CATEGORIES) {
            val catObj = catsObj.optJSONObject(cat) ?: continue
            val arr = catObj.optJSONArray("sounds") ?: continue
            var catAdded = 0
            for (i in 0 until arr.length()) {
                if (catAdded >= MAX_CLIPS_PER_CAT) break
                val so = arr.optJSONObject(i) ?: continue
                val rel = sanitizeRelSoundPath(so.optString("file", ""))
                if (rel.isEmpty()) continue
                val rawSha = so.optString("sha256", "").trim()
                if (rawSha.isNotEmpty() && !HEX_SHA256_RE.matches(rawSha)) continue
                catAdded++
                if (seenFiles.add(rel.lowercase(Locale.US))) {
                    specs.add(ClipDownloadSpec(rel, rawSha))
                }
            }
        }
        if (specs.isEmpty()) {
            throw IOException("该语音包不含 4 类核心事件音频")
        }

        val rootDir = packsRootDir(context).apply { mkdirs() }
        val stageDir = File(rootDir, ".tmp_${entry.name}_${System.nanoTime()}").apply { mkdirs() }
        val stageCanon = stageDir.canonicalFile
        val orderedBases = buildList {
            add(basePrefixes[preferredIdx])
            for ((idx, b) in basePrefixes.withIndex()) {
                if (idx != preferredIdx) add(b)
            }
        }

        try {
            File(stageDir, "openpeon.json").writeBytes(mfRawBytes)
            val total = specs.size
            var downloaded = 0
            var skipped = 0
            for ((idx, spec) in specs.withIndex()) {
                if (isCancelled()) throw IOException("已取消下载")
                var clipData: ByteArray? = null
                val relVariants = if (spec.relPath.contains('/')) {
                    listOf(spec.relPath, "sounds/${spec.relPath.substringAfterLast('/')}")
                } else {
                    listOf("sounds/${spec.relPath}", spec.relPath)
                }.distinct()

                outer@ for (base in orderedBases) {
                    for (rv in relVariants) {
                        if (isCancelled()) throw IOException("已取消下载")
                        val encodedRv = encodePathSegments(rv)
                        val bytes = runCatching {
                            downloadBytes("$base/$encodedRv", MAX_CLIP_BYTES, expectBinaryAudio = true, isCancelled = isCancelled)
                        }.getOrNull() ?: continue
                        if (spec.expectedSha256.isNotEmpty() &&
                            !sha256Hex(bytes).equals(spec.expectedSha256, ignoreCase = true)
                        ) {
                            continue
                        }
                        clipData = bytes
                        break@outer
                    }
                }
                if (clipData != null) {
                    val outFile = File(stageDir, spec.relPath)
                    val outCanon = outFile.canonicalFile
                    if (outCanon.path.startsWith(stageCanon.path + File.separator)) {
                        outCanon.parentFile?.mkdirs()
                        outCanon.writeBytes(clipData)
                        downloaded++
                    } else {
                        skipped++
                    }
                } else {
                    skipped++
                }
                onProgress(idx + 1, total)
            }
            if (downloaded == 0) {
                throw IOException("未能下载到有效音频文件，请稍后重试")
            }
            if (isCancelled()) {
                throw IOException("已取消下载")
            }

            // Per-pack mutex protects atomic swap + rollback against concurrent delete/reinstall.
            val canonicalName = entry.name.lowercase(Locale.US)
            synchronized(packLock(canonicalName)) {
                if (isCancelled()) throw IOException("已取消下载")
                val existingDir = findPackDir(rootDir, canonicalName)
                val finalDir = File(rootDir, canonicalName)
                val backupDir = File(rootDir, ".bak_${canonicalName}_${System.nanoTime()}")
                var backedUp = false
                try {
                    if (existingDir != null && existingDir.exists()) {
                        if (existingDir.renameTo(backupDir)) {
                            backedUp = true
                        } else {
                            existingDir.deleteRecursively()
                        }
                    }
                    if (!stageDir.renameTo(finalDir)) {
                        stageDir.copyRecursively(finalDir, overwrite = true)
                        stageDir.deleteRecursively()
                    }
                } catch (swapErr: Throwable) {
                    runCatching { finalDir.deleteRecursively() }
                    if (backedUp && backupDir.exists()) {
                        runCatching { backupDir.renameTo(existingDir ?: finalDir) }
                    }
                    throw swapErr
                } finally {
                    if (backupDir.exists()) {
                        runCatching { backupDir.deleteRecursively() }
                    }
                }
                invalidateLocalCache()
            }

            val loaded = getLocalPack(context, canonicalName)
                ?: throw IOException("安装完成但无法解析本地语音包")
            return PackInstallResult(pack = loaded, downloadedCount = downloaded, skippedCount = skipped)
        } catch (t: Throwable) {
            runCatching { stageDir.deleteRecursively() }
            throw t
        }
    }

    private fun buildRawBaseUrls(repo: String, ref: String, cleanPath: String): List<String> {
        val encRef = encodePathSegments(ref)
        val encPath = encodePathSegments(cleanPath)
        val rawPath = if (encPath.isEmpty()) "$repo/$encRef" else "$repo/$encRef/$encPath"
        val rawUrl = "https://raw.githubusercontent.com/$rawPath"
        val jsdPath = if (encPath.isEmpty()) "$repo@$encRef" else "$repo@$encRef/$encPath"
        return listOf(
            "https://gh-proxy.com/$rawUrl",
            "https://ghfast.top/$rawUrl",
            "https://cdn.jsdelivr.net/gh/$jsdPath",
            rawUrl
        )
    }

    private fun downloadBytes(
        url: String,
        maxBytes: Int,
        expectBinaryAudio: Boolean,
        isCancelled: () -> Boolean
    ): ByteArray {
        if (!url.startsWith("https://", ignoreCase = true)) {
            throw IOException("仅允许 HTTPS 下载源")
        }
        val req = Request.Builder()
            .url(url)
            .header("User-Agent", "iFlyTerm-Android")
            .get()
            .build()
        val call = httpClient.newCall(req)
        call.execute().use { resp ->
            if (!resp.request.url.isHttps) {
                throw IOException("已拦截非 HTTPS 重定向")
            }
            if (!resp.isSuccessful) {
                throw IOException("HTTP ${resp.code}")
            }
            if (expectBinaryAudio) {
                val ct = resp.header("Content-Type").orEmpty().lowercase(Locale.US)
                if (ct.startsWith("text/") || ct.contains("json") || ct.contains("xml") || ct.contains("html")) {
                    throw IOException("返回内容非音频 ($ct)")
                }
            }
            val body = resp.body ?: throw IOException("空响应")
            if (body.contentLength() > maxBytes) {
                throw IOException("文件超过大小上限")
            }
            val out = ByteArrayOutputStream()
            val buf = ByteArray(8192)
            body.byteStream().use { ins ->
                while (true) {
                    if (isCancelled()) {
                        call.cancel()
                        throw IOException("已取消下载")
                    }
                    val n = ins.read(buf)
                    if (n <= 0) break
                    if (out.size() + n > maxBytes) {
                        throw IOException("文件超过大小上限")
                    }
                    out.write(buf, 0, n)
                }
            }
            val bytes = out.toByteArray()
            if (bytes.isEmpty()) throw IOException("响应为空")
            if (expectBinaryAudio && looksLikeHtmlPage(bytes)) {
                throw IOException("返回了 HTML 拦截页而非音频")
            }
            return bytes
        }
    }

    private fun looksLikeHtmlPage(bytes: ByteArray): Boolean {
        val head = String(bytes, 0, minOf(bytes.size, 64), Charsets.US_ASCII).trimStart().lowercase(Locale.US)
        return head.startsWith("<!doctype") || head.startsWith("<html") || head.startsWith("<?xml")
    }

    private fun sha256Hex(bytes: ByteArray): String {
        return MessageDigest.getInstance("SHA-256")
            .digest(bytes)
            .joinToString("") { "%02x".format(it) }
    }
}
