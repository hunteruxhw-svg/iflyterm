package io.qzz.ifly.agychat.data

import android.content.Context
import android.os.Handler
import android.os.Looper
import io.qzz.ifly.agychat.AgyChatApp
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import org.json.JSONObject
import java.util.concurrent.Executors

/**
 * Background diagnostic agent over WebSocket (/ws/diag/agent).
 *
 * 1. Offline resilience: when the app cannot connect, DiagLogStore persists all failure logs &
 *    snapshots to local disk (files/logs/tailterm-diag.log).
 * 2. Auto-sync on connect: the moment connectivity returns, this agent opens /ws/diag/agent and
 *    automatically pushes the full diagnostic report (including past offline failures) to the PC.
 * 3. Live pull from PC/MCP: while connected, the PC/MCP can send {"type":"pull","req_id":"..."}
 *    to retrieve a real-time diagnostic snapshot on demand without manual user action.
 */
object DiagSyncAgent {
    private val mainHandler = Handler(Looper.getMainLooper())
    private val worker = Executors.newSingleThreadExecutor { r ->
        Thread(r, "tailterm-diag-agent").apply { isDaemon = true }
    }

    private val stateLock = Any()
    private var ws: WebSocket? = null
    private var wsGen: Long = 0L
    private var connected: Boolean = false
    private var connecting: Boolean = false
    @Volatile
    private var backgroundPaused: Boolean = false

    @Volatile
    private var lastAutoSyncAt: Long = 0L

    private var retryDelayMs: Long = 5_000L
    private var reconnectRunnable: Runnable? = null

    fun setBackgroundPaused(paused: Boolean) {
        backgroundPaused = paused
        if (paused) {
            cancelRetry()
            val old: WebSocket?
            synchronized(stateLock) {
                wsGen++
                old = ws
                ws = null
                connecting = false
                connected = false
            }
            old?.close(1000, "background_sleep")
        } else {
            val ctx = runCatching { AgyChatApp.instance }.getOrNull() ?: return
            if (ctx.resolveBaseUrl().isNotBlank()) {
                ensureConnected(ctx, "foreground_resume")
            }
        }
    }

    fun ensureConnected(context: Context, reason: String = "reachable") {
        if (backgroundPaused) return
        val appCtx = context.applicationContext
        val base = AgyChatApp.instance.resolveBaseUrl()
        if (base.isBlank()) return

        val myGen: Long
        synchronized(stateLock) {
            val curWs = ws
            if (connected && curWs != null) {
                if (DiagLogStore.hasPendingOfflineErrors) {
                    pushReportAsync(appCtx, curWs, "offline_recovery:$reason")
                }
                return
            }
            if (connecting) return
            connecting = true
            wsGen++
            myGen = wsGen
        }

        cancelRetry()
        val device = DiagLogStore.getDeviceLabel()
        val version = DiagLogStore.getVersionLabel(appCtx)

        try {
            val socket = AgyChatApp.instance.api.openDiagWebSocket(
                device = device,
                version = version,
                listener = object : WebSocketListener() {
                    override fun onOpen(webSocket: WebSocket, response: Response) {
                        val valid = synchronized(stateLock) {
                            if (wsGen != myGen || backgroundPaused) {
                                false
                            } else {
                                ws = webSocket
                                connecting = false
                                connected = true
                                retryDelayMs = 5_000L
                                true
                            }
                        }
                        if (!valid) {
                            webSocket.close(1000, "superseded")
                            return
                        }
                        DiagLogStore.log("DiagAgent", "实时诊断通道已连接 ($reason)")
                        val now = System.currentTimeMillis()
                        if (DiagLogStore.hasPendingOfflineErrors || now - lastAutoSyncAt >= 45_000L) {
                            pushReportAsync(appCtx, webSocket, "auto_connect:$reason")
                        }
                    }

                    override fun onMessage(webSocket: WebSocket, text: String) {
                        handleServerCommand(appCtx, webSocket, text)
                    }

                    override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                        val shouldRetry = synchronized(stateLock) {
                            if (wsGen != myGen) return@synchronized false
                            ws = null
                            connecting = false
                            connected = false
                            !backgroundPaused
                        }
                        if (shouldRetry) scheduleReconnect(appCtx)
                    }

                    override fun onClosed(webSocket: WebSocket, code: Int, reasonText: String) {
                        val shouldRetry = synchronized(stateLock) {
                            if (wsGen != myGen) return@synchronized false
                            ws = null
                            connecting = false
                            connected = false
                            !backgroundPaused && reasonText != "background_sleep"
                        }
                        if (shouldRetry) scheduleReconnect(appCtx)
                    }
                }
            )
            synchronized(stateLock) {
                if (wsGen == myGen && !backgroundPaused) {
                    ws = socket
                } else {
                    socket.close(1000, "superseded")
                }
            }
        } catch (_: Throwable) {
            synchronized(stateLock) {
                if (wsGen == myGen) {
                    connecting = false
                    connected = false
                }
            }
            if (!backgroundPaused) scheduleReconnect(appCtx)
        }
    }

    fun reset() {
        cancelRetry()
        val old: WebSocket?
        synchronized(stateLock) {
            wsGen++
            old = ws
            ws = null
            connecting = false
            connected = false
        }
        old?.close(1000, "settings_changed")
    }

    private fun pushReportAsync(appCtx: Context, target: WebSocket?, reason: String) {
        if (target == null) return
        worker.execute {
            runCatching {
                val report = DiagLogStore.buildFullReport(appCtx)
                val payload = JSONObject().apply {
                    put("type", "report")
                    put("device", DiagLogStore.getDeviceLabel())
                    put("version", DiagLogStore.getVersionLabel(appCtx))
                    put("reason", reason)
                    put("report", report)
                }
                if (target.send(payload.toString())) {
                    lastAutoSyncAt = System.currentTimeMillis()
                    DiagLogStore.markOfflineErrorsSynced()
                }
            }
        }
    }

    private fun handleServerCommand(appCtx: Context, target: WebSocket, raw: String) {
        worker.execute {
            runCatching {
                val obj = JSONObject(raw)
                val msgType = obj.optString("type")
                if (msgType == "session_event") {
                    SessionNotifier.notifyEvent(
                        context = appCtx,
                        event = obj.optString("event", ""),
                        wtPid = obj.optLong("wt_pid", 0L),
                        conversationId = obj.optString("conversation_id", ""),
                        title = obj.optString("title", ""),
                        preview = obj.optString("preview", ""),
                        cwd = obj.optString("cwd", "")
                    )
                    return@runCatching
                }
                if (msgType != "pull") return@runCatching
                val reqId = obj.optString("req_id")
                val action = obj.optString("action", "snapshot")
                val reply = JSONObject().apply {
                    put("type", "reply")
                    put("req_id", reqId)
                    put("device", DiagLogStore.getDeviceLabel())
                    put("version", DiagLogStore.getVersionLabel(appCtx))
                }
                if (action == "clear") {
                    DiagLogStore.clear()
                    reply.put("report", "安卓端诊断日志已清空")
                } else {
                    val report = DiagLogStore.buildFullReport(appCtx)
                    reply.put("report", report)
                    DiagLogStore.markOfflineErrorsSynced()
                    lastAutoSyncAt = System.currentTimeMillis()
                }
                target.send(reply.toString())
            }
        }
    }

    private fun cancelRetry() {
        reconnectRunnable?.let { mainHandler.removeCallbacks(it) }
        reconnectRunnable = null
    }

    private fun scheduleReconnect(appCtx: Context) {
        cancelRetry()
        val delay = retryDelayMs
        retryDelayMs = (retryDelayMs * 2).coerceAtMost(30_000L)
        val r = Runnable {
            if (AgyChatApp.instance.resolveBaseUrl().isNotBlank()) {
                ensureConnected(appCtx, "retry")
            }
        }
        reconnectRunnable = r
        mainHandler.postDelayed(r, delay)
    }
}
