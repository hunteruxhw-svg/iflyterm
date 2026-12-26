package io.qzz.ifly.agychat

import android.app.Activity
import android.app.Application
import android.content.SharedPreferences
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.system.Os
import io.qzz.ifly.agychat.data.AgyApiClient
import io.qzz.ifly.agychat.data.DiagLogStore
import io.qzz.ifly.agychat.data.DiagSyncAgent
import io.qzz.ifly.agychat.data.DownloadTaskStore
import io.qzz.ifly.agychat.tsnet.RelayPairResult
import io.qzz.ifly.agychat.tsnet.TsnetBridge
import io.qzz.ifly.agychat.tsnet.TsnetStatus
import okhttp3.Interceptor
import org.json.JSONObject
import java.io.File
import java.io.IOException
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicInteger

enum class ConnectionMode(val prefValue: String, val displayName: String) {
    RELAY("relay", "公网加密中转 (E2EE)"),
    TSNET("tsnet", "内置 Tailscale SDK"),
    DIRECT("direct", "直连模式");

    companion object {
        fun fromPref(v: String?): ConnectionMode = when (v?.lowercase()) {
            "relay" -> RELAY
            "direct" -> DIRECT
            else -> TSNET
        }
    }
}

class AgyChatApp : Application() {
    lateinit var prefs: SharedPreferences
        private set

    lateinit var api: AgyApiClient
        private set

    // Serialized background worker for engine start/stop so JNI never blocks Android UI thread.
    private val tunnelExecutor = Executors.newSingleThreadExecutor { r ->
        Thread(r, "tunnel-lifecycle").apply { isDaemon = true }
    }

    // Separate worker for one-time pairing so pairing I/O never blocks engine stop/cancel.
    private val pairExecutor = Executors.newSingleThreadExecutor { r ->
        Thread(r, "relay-pair-worker").apply { isDaemon = true }
    }

    data class ProxyAuth(val port: Int = 0, val token: String = "")

    @Volatile
    private var proxyAuth: ProxyAuth = ProxyAuth()

    val localProxyPort: Int
        get() = proxyAuth.port

    @Volatile
    var isPairingInProgress: Boolean = false
        private set

    @Volatile
    var lastPairError: String = ""
        private set

    private val startedActivities = AtomicInteger(0)
    private val appHandler = Handler(Looper.getMainLooper())
    private val bgPauseRunnable = Runnable {
        if (startedActivities.get() <= 0) {
            DiagSyncAgent.setBackgroundPaused(true)
        }
    }

    /**
     * Shared OkHttp interceptor mounted on AgyApiClient (API + WS + download) AND DownloadTaskStore (HTTP 206).
     * 1. Enforces cleartext HTTP is ONLY allowed for loopback / RFC1918 LAN / Tailscale CGNAT (100.64.0.0/10).
     * 2. Injects X-TailTerm-Local-Token strictly when usesLocalTunnel() && host == 127.0.0.1 && port == active proxy port.
     */
    val localProxyAuthInterceptor = Interceptor { chain ->
        val req = chain.request()
        val url = req.url
        if (url.scheme.equals("http", ignoreCase = true) && !isPrivateCleartextHost(url.host)) {
            throw IOException("安全策略禁止通过明文 HTTP 连接公网地址（${url.host}），请改用 HTTPS 或公网加密中转")
        }
        val snap = proxyAuth
        val activePort = if (snap.port > 0) snap.port else TsnetBridge.getStatus().proxyPort
        val tok = snap.token.ifEmpty { if (activePort > 0 && TsnetBridge.loaded) TsnetBridge.getLocalProxyToken() else "" }
        if (usesLocalTunnel() &&
            activePort > 0 &&
            tok.isNotEmpty() &&
            url.host == "127.0.0.1" &&
            url.port == activePort
        ) {
            val authed = req.newBuilder()
                .header(LOCAL_TOKEN_HEADER, tok)
                .build()
            return@Interceptor chain.proceed(authed)
        }
        chain.proceed(req)
    }

    override fun onCreate() {
        super.onCreate()
        instance = this
        prefs = getSharedPreferences("agy_chat_prefs", MODE_PRIVATE)
        ThemeHelper.applySavedTheme(prefs)
        migrateLegacyDefaults()
        DiagLogStore.init(this)
        DownloadTaskStore.init(this)
        TsnetBridge.registerNetworkWatcher(this)
        registerForegroundWatcher()

        api = AgyApiClient(
            baseUrlProvider = { resolveBaseUrl() },
            localAuthInterceptor = localProxyAuthInterceptor
        )

        val mode = getConnectionMode()
        DiagLogStore.log(
            "Config",
            "mode=${mode.prefValue} relay=${getRelayUrl().ifBlank { "(empty)" }} node=${getRelayNodeId().ifBlank { "(empty)" }} target=${getTargetAddr().ifBlank { "(empty)" }} direct=${getDirectBaseUrl().ifBlank { "(empty)" }}"
        )

        when (mode) {
            ConnectionMode.RELAY -> if (hasRelayConfigured()) startRelayAsync()
            ConnectionMode.TSNET -> if (getTargetAddr().isNotBlank()) startEmbeddedTsnetAsync()
            ConnectionMode.DIRECT -> Unit
        }
    }

    private fun migrateLegacyDefaults() {
        // Seamless v0.2.10 -> v0.2.11 migration: map legacy KEY_USE_TSNET to KEY_CONN_MODE once.
        if (!prefs.contains(KEY_CONN_MODE)) {
            val legacyTsnet = prefs.getBoolean(KEY_USE_TSNET, true)
            prefs.edit()
                .putString(KEY_CONN_MODE, if (legacyTsnet) ConnectionMode.TSNET.prefValue else ConnectionMode.DIRECT.prefValue)
                .apply()
        }
    }

    fun getConnectionMode(): ConnectionMode =
        ConnectionMode.fromPref(prefs.getString(KEY_CONN_MODE, ConnectionMode.TSNET.prefValue))

    fun isEmbeddedTsnetEnabled(): Boolean = getConnectionMode() == ConnectionMode.TSNET

    fun isRelayEnabled(): Boolean = getConnectionMode() == ConnectionMode.RELAY

    /** True when traffic goes through tsnet-bridge local loopback proxy (both RELAY and TSNET). */
    fun usesLocalTunnel(): Boolean = getConnectionMode() != ConnectionMode.DIRECT

    fun hasRelayConfigured(): Boolean =
        getRelayUrl().isNotBlank() && getRelayNodeId().length == 32 && getRelayPcFp().length == 64

    fun hasServerConfigured(): Boolean = when (getConnectionMode()) {
        ConnectionMode.RELAY -> hasRelayConfigured()
        ConnectionMode.TSNET -> getTargetAddr().isNotBlank()
        ConnectionMode.DIRECT -> getDirectBaseUrl().isNotBlank()
    }

    fun getTargetAddr(): String = prefs.getString(KEY_TARGET_ADDR, DEFAULT_TARGET_ADDR) ?: DEFAULT_TARGET_ADDR
    fun getTargetHost(): String = prefs.getString(KEY_TARGET_HOST, DEFAULT_TARGET_HOST) ?: DEFAULT_TARGET_HOST
    fun getDirectBaseUrl(): String = prefs.getString(KEY_DIRECT_URL, DEFAULT_DIRECT_URL) ?: DEFAULT_DIRECT_URL
    fun getHostname(): String = prefs.getString(KEY_HOSTNAME, DEFAULT_HOSTNAME) ?: DEFAULT_HOSTNAME

    fun getRelayUrl(): String = prefs.getString(KEY_RELAY_URL, "") ?: ""
    fun getRelayNodeId(): String = prefs.getString(KEY_RELAY_NODE_ID, "") ?: ""
    fun getRelayPcFp(): String = prefs.getString(KEY_RELAY_PC_FP, "") ?: ""
    fun getRelayDeviceId(): String = prefs.getString(KEY_RELAY_DEVICE_ID, "") ?: ""
    fun getRelayPcName(): String = prefs.getString(KEY_RELAY_PC_NAME, "") ?: ""

    private fun registerForegroundWatcher() {
        registerActivityLifecycleCallbacks(object : ActivityLifecycleCallbacks {
            override fun onActivityStarted(activity: Activity) {
                val prev = startedActivities.getAndIncrement()
                appHandler.removeCallbacks(bgPauseRunnable)
                if (prev == 0) {
                    DiagSyncAgent.setBackgroundPaused(false)
                }
            }
            override fun onActivityStopped(activity: Activity) {
                if (startedActivities.decrementAndGet() <= 0) {
                    startedActivities.set(0)
                    appHandler.removeCallbacks(bgPauseRunnable)
                    appHandler.postDelayed(bgPauseRunnable, 60_000L)
                }
            }
            override fun onActivityCreated(a: Activity, s: Bundle?) = Unit
            override fun onActivityResumed(a: Activity) = Unit
            override fun onActivityPaused(a: Activity) = Unit
            override fun onActivitySaveInstanceState(a: Activity, out: Bundle) = Unit
            override fun onActivityDestroyed(a: Activity) = Unit
        })
    }

    fun getRelayStateDir(): File {
        val dir = File(noBackupFilesDir, "relay-state").apply { mkdirs() }
        runCatching { Os.chmod(dir.absolutePath, 0b111_000_000) } // 0700
        return dir
    }

    fun getTsnetStateDir(): File {
        val target = File(noBackupFilesDir, "tsnet-state")
        val legacy = File(filesDir, "tsnet-state")
        if (!target.exists() && legacy.exists() && legacy.isDirectory) {
            runCatching {
                if (!legacy.renameTo(target)) {
                    legacy.copyRecursively(target, overwrite = true)
                    legacy.deleteRecursively()
                }
            }
        }
        target.mkdirs()
        runCatching { Os.chmod(target.absolutePath, 0b111_000_000) } // 0700
        return target
    }

    private fun relaySecretFile(): File = File(getRelayStateDir(), "relay-secret.json")

    // SECURITY: relay_token is stored exclusively under noBackupFilesDir (never SharedPreferences),
    // written atomically via 0600 temp file + rename to eliminate TOCTOU permission windows.
    fun getRelayToken(): String {
        return runCatching {
            val f = relaySecretFile()
            if (!f.exists()) return ""
            JSONObject(f.readText(Charsets.UTF_8)).optString("relay_token", "")
        }.getOrDefault("")
    }

    fun saveRelayToken(token: String) {
        runCatching {
            val dir = getRelayStateDir()
            val dst = relaySecretFile()
            val tmp = File(dir, "relay-secret.tmp.${System.nanoTime()}")
            tmp.createNewFile()
            runCatching { Os.chmod(tmp.absolutePath, 0b110_000_000) } // 0600 before writing secret
            val obj = JSONObject().put("relay_token", token.trim())
            tmp.writeText(obj.toString(), Charsets.UTF_8)
            if (!tmp.renameTo(dst)) {
                dst.writeText(obj.toString(), Charsets.UTF_8)
                runCatching { Os.chmod(dst.absolutePath, 0b110_000_000) }
                tmp.delete()
            }
        }
    }

    fun getLaunchCommand(): String = prefs.getString(KEY_LAUNCH_CMD, DEFAULT_LAUNCH_CMD) ?: DEFAULT_LAUNCH_CMD
    fun getLaunchArgs(): String = prefs.getString(KEY_LAUNCH_ARGS, "") ?: ""
    fun getLaunchCwd(): String = prefs.getString(KEY_LAUNCH_CWD, DEFAULT_LAUNCH_CWD) ?: DEFAULT_LAUNCH_CWD

    fun saveLaunchDefaults(command: String, args: String, cwd: String) {
        prefs.edit()
            .putString(KEY_LAUNCH_CMD, command.trim().ifBlank { DEFAULT_LAUNCH_CMD })
            .putString(KEY_LAUNCH_ARGS, args.trim())
            .putString(KEY_LAUNCH_CWD, cwd.trim())
            .apply()
    }

    data class ParsedPair(
        val mode: ConnectionMode,
        // Legacy / Tailscale / Direct fields
        val targetAddr: String = "",
        val targetHost: String = "",
        val directUrl: String = "",
        // Relay E2EE fields
        val relayUrl: String = "",
        val nodeId: String = "",
        val pcFp: String = "",
        val pairCode: String = "",
        val relayToken: String = "",
        val pcName: String = ""
    )

    private fun isLowerHex(s: String, expectedLen: Int): Boolean {
        if (s.length != expectedLen) return false
        for (c in s) {
            if (!((c in '0'..'9') || (c in 'a'..'f'))) return false
        }
        return true
    }

    private fun sanitizeDisplay(s: String, maxLen: Int = 64): String {
        val sb = StringBuilder()
        for (ch in s.trim()) {
            if (ch.code < 0x20 || ch.code == 0x7F) continue
            sb.append(ch)
            if (sb.length >= maxLen) break
        }
        return sb.toString().trim()
    }

    fun parsePairUri(raw: String): ParsedPair? {
        val text = raw.trim()
        if (text.isEmpty()) return null
        val uri = runCatching { android.net.Uri.parse(text) }.getOrNull() ?: return null
        if (!uri.scheme.equals("iflyterm", ignoreCase = true) &&
            !uri.scheme.equals("tailterm", ignoreCase = true) &&
            !uri.scheme.equals("agychat", ignoreCase = true)
        ) return null

        val modeParam = uri.getQueryParameter("mode")?.trim()?.lowercase().orEmpty()
        if (modeParam == "relay") {
            val relayUrl = uri.getQueryParameter("relay")?.trim().orEmpty()
            val nodeId = uri.getQueryParameter("node")?.trim()?.lowercase().orEmpty()
            val pcFp = uri.getQueryParameter("fp")?.trim()?.lowercase().orEmpty()
            val code = uri.getQueryParameter("code")?.trim()?.lowercase().orEmpty()
            val rt = uri.getQueryParameter("rt")?.trim().orEmpty()
            val name = sanitizeDisplay(uri.getQueryParameter("name").orEmpty(), 64)

            // Strictly enforce wss:// and valid cryptographic field lengths.
            if (!relayUrl.startsWith("wss://", ignoreCase = true)) return null
            if (!isLowerHex(nodeId, 32) || !isLowerHex(pcFp, 64)) return null
            if (code.isNotEmpty() && !isLowerHex(code, 32)) return null

            return ParsedPair(
                mode = ConnectionMode.RELAY,
                relayUrl = relayUrl,
                nodeId = nodeId,
                pcFp = pcFp,
                pairCode = code,
                relayToken = rt,
                pcName = name
            )
        }

        // Backwards-compatible Tailscale / Direct pair URI (strictly validate http/https scheme).
        val addr = uri.getQueryParameter("addr")?.trim().orEmpty()
        val host = uri.getQueryParameter("host")?.trim().orEmpty()
        val direct = uri.getQueryParameter("direct")?.trim().orEmpty()
        if (addr.isBlank() && direct.isBlank()) return null
        if (direct.isNotBlank() && !isValidHttpOrHttpsUrl(direct)) return null
        if (addr.contains("://") && !isValidHttpOrHttpsUrl(addr)) return null
        val cleanAddrNoScheme = addr.removePrefix("http://").removePrefix("https://")
        val resolvedDirect = direct.ifBlank {
            when {
                addr.startsWith("http://", ignoreCase = true) || addr.startsWith("https://", ignoreCase = true) -> addr
                host.isNotBlank() -> "https://$host:${cleanAddrNoScheme.substringAfter(':', "7681")}"
                else -> "http://$cleanAddrNoScheme"
            }
        }
        if (!isValidHttpOrHttpsUrl(resolvedDirect)) return null
        return ParsedPair(
            mode = if (addr.isNotBlank()) ConnectionMode.TSNET else ConnectionMode.DIRECT,
            targetAddr = addr,
            targetHost = host,
            directUrl = resolvedDirect
        )
    }

    fun saveConnectionSettingsAsync(
        mode: ConnectionMode,
        targetAddr: String,
        targetHost: String,
        directUrl: String,
        authKey: String,
        relayUrl: String = getRelayUrl(),
        relayNodeId: String = getRelayNodeId(),
        relayPcFp: String = getRelayPcFp(),
        relayToken: String? = null,
        relayPcName: String = getRelayPcName()
    ) {
        val cleanAddr = targetAddr.trim()
        val cleanHost = targetHost.trim()
        val cleanDirect = directUrl.trim().let { if (it.isEmpty() || isValidHttpOrHttpsUrl(it)) it else "" }
        val cleanRelayUrl = relayUrl.trim()
        val cleanNode = relayNodeId.trim().lowercase()
        val cleanFp = relayPcFp.trim().lowercase()

        prefs.edit()
            .putString(KEY_CONN_MODE, mode.prefValue)
            .putBoolean(KEY_USE_TSNET, mode == ConnectionMode.TSNET)
            .putString(KEY_TARGET_ADDR, cleanAddr)
            .putString(KEY_TARGET_HOST, cleanHost)
            .putString(KEY_DIRECT_URL, cleanDirect)
            .putString(KEY_RELAY_URL, cleanRelayUrl)
            .putString(KEY_RELAY_NODE_ID, cleanNode)
            .putString(KEY_RELAY_PC_FP, cleanFp)
            .putString(KEY_RELAY_PC_NAME, sanitizeDisplay(relayPcName, 64))
            .apply()

        if (relayToken != null) {
            saveRelayToken(relayToken)
        }

        lastPairError = ""
        DiagLogStore.log(
            "Config",
            "saveSettings mode=${mode.prefValue} relay=$cleanRelayUrl node=$cleanNode target=$cleanAddr direct=$cleanDirect"
        )
        DiagSyncAgent.reset()

        when (mode) {
            ConnectionMode.RELAY -> if (hasRelayConfigured()) startRelayAsync() else stopTunnelAsync()
            ConnectionMode.TSNET -> if (cleanAddr.isNotBlank()) startEmbeddedTsnetAsync(authKey.trim()) else stopTunnelAsync()
            ConnectionMode.DIRECT -> stopTunnelAsync()
        }
    }

    /**
     * Executes one-time E2EE public-key pairing via ALPN tailterm-pair/1 in a dedicated worker,
     * discards pairCode immediately from memory (never persisted), saves verified device_id,
     * and launches the mTLS+yamux business tunnel.
     */
    fun pairAndStartRelayAsync(
        parsed: ParsedPair,
        onResult: (RelayPairResult) -> Unit
    ) {
        if (!TsnetBridge.loaded) {
            onResult(RelayPairResult(ok = false, error = "libtsnetbridge.so 未加载"))
            return
        }
        isPairingInProgress = true
        lastPairError = ""
        DiagSyncAgent.reset()

        pairExecutor.execute {
            val stateDir = getRelayStateDir().absolutePath
            val devName = "${Build.MANUFACTURER} ${Build.MODEL}".trim()
            val devModel = Build.MODEL.orEmpty()
            val appVer = DiagLogStore.getVersionLabel(this)
            val existingHost = runCatching { android.net.Uri.parse(getRelayUrl()).host }.getOrNull().orEmpty()
            val newHost = runCatching { android.net.Uri.parse(parsed.relayUrl).host }.getOrNull().orEmpty()
            val effectiveToken = when {
                parsed.relayToken.isNotBlank() -> parsed.relayToken
                existingHost.isNotBlank() && existingHost.equals(newHost, ignoreCase = true) -> getRelayToken()
                else -> ""
            }

            val res = TsnetBridge.pairRelay(
                stateDir = stateDir,
                relayUrl = parsed.relayUrl,
                nodeId = parsed.nodeId,
                pcFp = parsed.pcFp,
                relayToken = effectiveToken,
                pairCode = parsed.pairCode,
                devName = devName,
                devModel = devModel,
                appVer = appVer
            )

            isPairingInProgress = false
            if (res.ok) {
                lastPairError = ""
                saveRelayToken(effectiveToken)
                prefs.edit()
                    .putString(KEY_CONN_MODE, ConnectionMode.RELAY.prefValue)
                    .putBoolean(KEY_USE_TSNET, false)
                    .putString(KEY_RELAY_URL, parsed.relayUrl)
                    .putString(KEY_RELAY_NODE_ID, parsed.nodeId)
                    .putString(KEY_RELAY_PC_FP, parsed.pcFp)
                    .putString(KEY_RELAY_DEVICE_ID, res.deviceId)
                    .putString(KEY_RELAY_PC_NAME, sanitizeDisplay(res.pcName.ifBlank { parsed.pcName }, 64))
                    .apply()
                DiagLogStore.log("Relay", "pairing succeeded: deviceId=${res.deviceId} pc=${res.pcName}")
                startRelayAsync()
            } else {
                lastPairError = res.error.ifBlank { "配对失败" }
                DiagLogStore.log("Relay", "pairing failed: $lastPairError")
            }
            onResult(res)
        }
    }

    fun startRelayAsync() {
        if (!TsnetBridge.loaded) {
            DiagLogStore.log("Relay", "skip start: native library not loaded (${TsnetBridge.loadError})")
            return
        }
        tunnelExecutor.execute {
            val stateDir = getRelayStateDir().absolutePath
            proxyAuth = ProxyAuth()
            val port = TsnetBridge.nativeStartRelay(
                stateDir,
                getRelayUrl(),
                getRelayNodeId(),
                getRelayPcFp(),
                getRelayToken(),
                getRelayDeviceId()
            )
            val tok = if (port > 0) TsnetBridge.getLocalProxyToken() else ""
            proxyAuth = if (port > 0) ProxyAuth(port, tok) else ProxyAuth()
            DiagLogStore.log("Relay", "nativeStartRelay returned proxyPort=${proxyAuth.port}")
        }
    }

    fun startEmbeddedTsnetAsync(authKey: String = "") {
        if (!TsnetBridge.loaded) {
            DiagLogStore.log("Tsnet", "skip start: native library not loaded (${TsnetBridge.loadError})")
            return
        }
        tunnelExecutor.execute {
            DiagLogStore.log("Tsnet", "starting tsnet hostname=${getHostname()} target=${getTargetAddr()} host=${getTargetHost()}")
            TsnetBridge.pushAndroidInterfaces()
            val stateDir = getTsnetStateDir()
            proxyAuth = ProxyAuth()
            val port = TsnetBridge.nativeStart(
                stateDir.absolutePath,
                getHostname(),
                getTargetAddr(),
                getTargetHost(),
                authKey
            )
            val tok = if (port > 0) TsnetBridge.getLocalProxyToken() else ""
            proxyAuth = if (port > 0) ProxyAuth(port, tok) else ProxyAuth()
            DiagLogStore.log("Tsnet", "nativeStart returned proxyPort=${proxyAuth.port}")
        }
    }

    fun stopTunnelAsync() {
        if (!TsnetBridge.loaded) return
        tunnelExecutor.execute {
            DiagLogStore.flushNativeLogsToDisk("before_stop")
            DiagLogStore.log("Tunnel", "stopping embedded tunnel")
            TsnetBridge.nativeStop()
            proxyAuth = ProxyAuth()
        }
    }

    fun logoutAndRestartTsnetAsync() {
        if (!TsnetBridge.loaded) return
        DiagSyncAgent.reset()
        tunnelExecutor.execute {
            DiagLogStore.log("Tsnet", "logoutAndRestartTsnet triggered")
            TsnetBridge.nativeLogout()
            proxyAuth = ProxyAuth()
            TsnetBridge.pushAndroidInterfaces()
            val stateDir = getTsnetStateDir()
            val port = TsnetBridge.nativeStart(
                stateDir.absolutePath,
                getHostname(),
                getTargetAddr(),
                getTargetHost(),
                ""
            )
            val tok = if (port > 0) TsnetBridge.getLocalProxyToken() else ""
            proxyAuth = if (port > 0) ProxyAuth(port, tok) else ProxyAuth()
            DiagLogStore.log("Tsnet", "restart after logout proxyPort=${proxyAuth.port}")
        }
    }

    fun resetRelayIdentityAsync() {
        if (!TsnetBridge.loaded) return
        DiagSyncAgent.reset()
        tunnelExecutor.execute {
            TsnetBridge.nativeResetRelayIdentity(getRelayStateDir().absolutePath)
            proxyAuth = ProxyAuth()
            prefs.edit().remove(KEY_RELAY_DEVICE_ID).apply()
            DiagLogStore.log("Relay", "reset local device identity")
        }
    }

    /** Wakes up active tunnel (RELAY or TSNET) & clears stale idle HTTP sockets after sleep / Wi-Fi <-> 5G switch. */
    fun pokeNetworkAsync() {
        if (!usesLocalTunnel() || !TsnetBridge.loaded) return
        tunnelExecutor.execute {
            DiagLogStore.log("Net", "pokeNetworkAsync mode=${getConnectionMode().prefValue}")
            if (isEmbeddedTsnetEnabled()) {
                TsnetBridge.pushAndroidInterfaces()
            }
            TsnetBridge.nativeNotifyNetworkChangeEx("available")
        }
    }

    fun getTsnetStatus(): TsnetStatus = TsnetBridge.getStatus()

    fun getLocalProxyToken(): String {
        val snap = proxyAuth
        if (snap.token.isNotEmpty()) return snap.token
        if (!TsnetBridge.loaded) return ""
        val fresh = TsnetBridge.getLocalProxyToken()
        if (fresh.isNotEmpty()) proxyAuth = snap.copy(token = fresh)
        return fresh
    }

    fun currentActiveProxyPort(): Int {
        val p = proxyAuth.port
        if (p > 0) return p
        return TsnetBridge.getStatus().proxyPort
    }

    fun resolveBaseUrl(): String {
        return if (usesLocalTunnel()) {
            val status = TsnetBridge.getStatus()
            val port = if (status.proxyPort > 0) status.proxyPort else proxyAuth.port
            if (port > 0 && status.state == "running") {
                "http://127.0.0.1:$port"
            } else {
                ""
            }
        } else {
            val direct = getDirectBaseUrl().trim()
            if (isValidHttpOrHttpsUrl(direct)) direct else ""
        }
    }

    companion object {
        lateinit var instance: AgyChatApp
            private set

        const val LOCAL_TOKEN_HEADER = "X-TailTerm-Local-Token"

        fun isValidHttpOrHttpsUrl(raw: String): Boolean {
            val u = runCatching { android.net.Uri.parse(raw.trim()) }.getOrNull() ?: return false
            val scheme = u.scheme?.lowercase() ?: return false
            if (scheme != "http" && scheme != "https") return false
            return !u.host.isNullOrBlank()
        }

        fun isPrivateCleartextHost(host: String): Boolean {
            val h = host.trim().lowercase().trim('[', ']')
            if (h == "localhost" || h == "127.0.0.1" || h == "::1" || h.endsWith(".local") || h.endsWith(".ts.net")) {
                return true
            }
            val parts = h.split('.')
            if (parts.size == 4) {
                val a = parts[0].toIntOrNull() ?: return false
                val b = parts[1].toIntOrNull() ?: return false
                val c = parts[2].toIntOrNull() ?: return false
                val d = parts[3].toIntOrNull() ?: return false
                if (a !in 0..255 || b !in 0..255 || c !in 0..255 || d !in 0..255) return false
                if (a == 10 || a == 127) return true
                if (a == 192 && b == 168) return true
                if (a == 172 && b in 16..31) return true
                if (a == 100 && b in 64..127) return true // Tailscale CGNAT 100.64.0.0/10
            }
            return false
        }

        const val KEY_PREFS_VER = "prefs_schema_ver"
        const val KEY_CONN_MODE = "connection_mode"
        const val KEY_USE_TSNET = "use_embedded_tsnet"
        const val KEY_TARGET_ADDR = "tsnet_target_addr"
        const val KEY_TARGET_HOST = "tsnet_target_host"
        const val KEY_DIRECT_URL = "direct_base_url"
        const val KEY_HOSTNAME = "tsnet_hostname"
        const val KEY_RELAY_URL = "relay_url"
        const val KEY_RELAY_NODE_ID = "relay_node_id"
        const val KEY_RELAY_PC_FP = "relay_pc_fp"
        const val KEY_RELAY_DEVICE_ID = "relay_device_id"
        const val KEY_RELAY_PC_NAME = "relay_pc_name"
        const val KEY_LAUNCH_CMD = "launch_command"
        const val KEY_LAUNCH_ARGS = "launch_args"
        const val KEY_LAUNCH_CWD = "launch_cwd"

        const val DEFAULT_TARGET_ADDR = ""
        const val DEFAULT_TARGET_HOST = ""
        const val DEFAULT_DIRECT_URL = ""
        const val DEFAULT_HOSTNAME = "iflyterm-android"
        const val DEFAULT_LAUNCH_CMD = "agy"
        const val DEFAULT_LAUNCH_CWD = ""
    }
}
