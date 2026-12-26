package io.qzz.ifly.agychat.tsnet

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import org.json.JSONArray
import org.json.JSONObject
import java.net.Inet4Address
import java.net.NetworkInterface

// SECURITY: local_proxy_token is intentionally NEVER stored in TsnetStatus.
data class TsnetStatus(
    val epoch: Long = 0L,
    val mode: String = "", // tsnet | relay | ""
    val state: String = "stopped", // stopped | starting | pairing | needs_login | running | pc_offline | revoked | error
    val authUrl: String = "",
    val tailscaleIp: String = "",
    val hostname: String = "",
    val proxyPort: Int = 0,
    val targetAddr: String = "",
    val targetHost: String = "",
    val scheme: String = "",
    val dialAddr: String = "",
    val relayUrl: String = "",
    val nodeId: String = "",
    val deviceId: String = "",
    val deviceFp: String = "",
    val pcFp: String = "",
    val rttMs: Int = 0,
    val lastError: String = "",
    val lastLog: String = ""
)

data class RelayPairResult(
    val ok: Boolean,
    val deviceId: String = "",
    val pcName: String = "",
    val deviceFp: String = "",
    val error: String = ""
)

object TsnetBridge {
    @Volatile
    var loaded: Boolean = false
        private set

    @Volatile
    var loadError: String = ""
        private set

    @Volatile
    private var appContext: Context? = null

    init {
        try {
            System.loadLibrary("tsnetbridge")
            loaded = true
        } catch (t: Throwable) {
            loaded = false
            loadError = t.message ?: t.toString()
        }
    }

    external fun nativeStart(
        stateDir: String,
        hostname: String,
        targetAddr: String,
        targetHost: String,
        authKey: String,
        epoch: Long
    ): Int

    external fun nativeStartRelay(
        stateDir: String,
        relayUrl: String,
        nodeId: String,
        pcFp: String,
        relayToken: String,
        deviceId: String,
        epoch: Long
    ): Int

    external fun nativePairRelayBytes(
        stateDir: String,
        relayUrl: String,
        nodeId: String,
        pcFp: String,
        relayToken: String,
        pairCode: String,
        devName: String,
        devModel: String,
        appVer: String
    ): ByteArray

    external fun nativeCancelPair()
    external fun nativeResetRelayIdentity(stateDir: String)
    external fun nativeStop()
    external fun nativeLogout()
    external fun nativeStatusJsonBytes(): ByteArray
    external fun nativeLocalProxyTokenBytes(): ByteArray
    external fun nativeLogsTextBytes(): ByteArray
    external fun nativeClearLogs()
    external fun nativeUpdateInterfaces(ifacesJson: String)
    external fun nativeNotifyNetworkChange()
    external fun nativeNotifyNetworkChangeEx(reason: String)

    fun pairRelay(
        stateDir: String,
        relayUrl: String,
        nodeId: String,
        pcFp: String,
        relayToken: String,
        pairCode: String,
        devName: String,
        devModel: String,
        appVer: String
    ): RelayPairResult {
        if (!loaded) {
            return RelayPairResult(ok = false, error = "libtsnetbridge.so 未加载: $loadError")
        }
        return try {
            val raw = String(
                nativePairRelayBytes(stateDir, relayUrl, nodeId, pcFp, relayToken, pairCode, devName, devModel, appVer),
                Charsets.UTF_8
            )
            val obj = JSONObject(raw)
            RelayPairResult(
                ok = obj.optBoolean("ok", false),
                deviceId = obj.optString("device_id", ""),
                pcName = obj.optString("pc_name", ""),
                deviceFp = obj.optString("device_fp", ""),
                error = obj.optString("error", "")
            )
        } catch (t: Throwable) {
            RelayPairResult(ok = false, error = t.message ?: "pair exception")
        }
    }

    fun getLocalProxyToken(): String {
        if (!loaded) return ""
        return runCatching {
            String(nativeLocalProxyTokenBytes(), Charsets.UTF_8)
        }.getOrDefault("")
    }

    fun getLogsText(): String {
        if (!loaded) return "(libtsnetbridge.so 未加载: $loadError)"
        return runCatching {
            String(nativeLogsTextBytes(), Charsets.UTF_8)
        }.getOrElse { "(读取底层隧道日志失败: ${it.message})" }
    }

    fun clearLogs() {
        if (loaded) runCatching { nativeClearLogs() }
    }

    fun pushAndroidInterfaces() {
        if (!loaded) return
        try {
            val activeIface = runCatching {
                val cm = appContext?.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
                val net = cm?.activeNetwork
                cm?.getLinkProperties(net)?.interfaceName
            }.getOrNull()
            val arr = JSONArray()
            val en = NetworkInterface.getNetworkInterfaces()
            while (en != null && en.hasMoreElements()) {
                val nif = en.nextElement()
                val obj = JSONObject()
                obj.put("name", nif.name ?: "eth0")
                obj.put("index", nif.index)
                obj.put("mtu", if (nif.mtu > 0) nif.mtu else 1500)
                obj.put("up", runCatching { nif.isUp }.getOrDefault(false))
                obj.put("loop", runCatching { nif.isLoopback }.getOrDefault(false))
                obj.put("active", !activeIface.isNullOrBlank() && nif.name == activeIface)
                val addrs = JSONArray()
                for (ia in nif.interfaceAddresses) {
                    val addr = ia.address ?: continue
                    val hostAddr = addr.hostAddress?.substringBefore('%') ?: continue
                    val prefix = ia.networkPrefixLength.toInt()
                    if (prefix > 0) {
                        addrs.put("$hostAddr/$prefix")
                    } else if (addr is Inet4Address) {
                        addrs.put("$hostAddr/32")
                    } else {
                        addrs.put("$hostAddr/128")
                    }
                }
                obj.put("addrs", addrs)
                arr.put(obj)
            }
            nativeUpdateInterfaces(arr.toString())
        } catch (_: Throwable) {
        }
    }

    fun registerNetworkWatcher(context: Context) {
        appContext = context.applicationContext
        if (!loaded) return
        pushAndroidInterfaces()
        try {
            val cm = context.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
                ?: return
            val req = NetworkRequest.Builder()
                .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
                .build()
            cm.registerNetworkCallback(req, object : ConnectivityManager.NetworkCallback() {
                override fun onAvailable(network: Network) {
                    io.qzz.ifly.agychat.data.DiagLogStore.log("Net", "Network available: $network")
                    pushAndroidInterfaces()
                    nativeNotifyNetworkChangeEx("available")
                }

                override fun onLinkPropertiesChanged(network: Network, linkProperties: LinkProperties) {
                    io.qzz.ifly.agychat.data.DiagLogStore.log("Net", "LinkProperties changed: iface=${linkProperties.interfaceName}")
                    pushAndroidInterfaces()
                    nativeNotifyNetworkChangeEx("link_changed")
                }

                override fun onLost(network: Network) {
                    // onLost MUST NOT consume onAvailable's debounce window.
                    io.qzz.ifly.agychat.data.DiagLogStore.log("Net", "Network lost: $network")
                    pushAndroidInterfaces()
                    nativeNotifyNetworkChangeEx("lost")
                }
            })
        } catch (_: Throwable) {
        }
    }

    fun getStatus(): TsnetStatus {
        if (!loaded) {
            return TsnetStatus(state = "error", lastError = "libtsnetbridge.so 加载失败: $loadError")
        }
        return try {
            val raw = String(nativeStatusJsonBytes(), Charsets.UTF_8)
            val json = JSONObject(raw)
            TsnetStatus(
                epoch = json.optLong("epoch", 0L),
                mode = json.optString("mode", ""),
                state = json.optString("state", "stopped"),
                authUrl = json.optString("auth_url", ""),
                tailscaleIp = json.optString("tailscale_ip", ""),
                hostname = json.optString("hostname", ""),
                proxyPort = json.optInt("proxy_port", 0),
                targetAddr = json.optString("target_addr", ""),
                targetHost = json.optString("target_host", ""),
                scheme = json.optString("scheme", ""),
                dialAddr = json.optString("dial_addr", ""),
                relayUrl = json.optString("relay_url", ""),
                nodeId = json.optString("node_id", ""),
                deviceId = json.optString("device_id", ""),
                deviceFp = json.optString("device_fp", ""),
                pcFp = json.optString("pc_fp", ""),
                rttMs = json.optInt("rtt_ms", 0),
                lastError = json.optString("last_error", ""),
                lastLog = json.optString("last_log", "")
            )
        } catch (t: Throwable) {
            TsnetStatus(state = "error", lastError = t.message ?: "status parse error")
        }
    }
}
