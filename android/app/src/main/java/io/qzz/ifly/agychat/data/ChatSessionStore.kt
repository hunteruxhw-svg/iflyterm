package io.qzz.ifly.agychat.data

import android.content.Context
import android.content.SharedPreferences
import android.os.Handler
import android.os.Looper
import io.qzz.ifly.agychat.AgyChatApp
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import java.util.UUID
import java.util.concurrent.Executors

data class QueuedPrompt(
    val id: String = UUID.randomUUID().toString(),
    val text: String,
    val createdAt: Long = System.currentTimeMillis()
)

data class OptimisticPrompt(
    val id: String = "opt-${System.currentTimeMillis()}-${(100..999).random()}",
    val text: String,
    val createdAt: Long = System.currentTimeMillis(),
    var status: String = "sending", // sending | sent | failed
    var errorMsg: String = "",
    var isSteer: Boolean = false
)

/**
 * Application-scoped in-memory cache + warm WebSocket pool (60s idle TTL)
 * + persistent per-session drafts + editable/deletable/steerable send queue.
 */
object ChatSessionStore {
    private const val MAX_CACHED_CHATS = 12
    private const val WARM_WS_TTL_MS = 60_000L

    private val mainHandler = Handler(Looper.getMainLooper())
    private val sendExecutor = Executors.newSingleThreadExecutor { r ->
        Thread(r, "agy-send-queue").apply { isDaemon = true }
    }

    @Volatile
    var cachedConversations: ConversationsPayload? = null

    private val draftPrefs: SharedPreferences
        get() = AgyChatApp.instance.getSharedPreferences("agy_chat_drafts", Context.MODE_PRIVATE)

    class WarmSession(val key: String) {
        var conversationId: String = ""
        var title: String = ""
        var boundPid: Long = 0L
        var runState: String = "idle"
        var hasMore: Boolean = false
        var initialized: Boolean = false
        var pendingQuestion: AgyPendingQuestion? = null
        var contextStats: AgyContextStats? = null
        var runningTasksCount: Int = 0
        val items = mutableListOf<AgyChatItem>()
        val expandedToolIds = mutableSetOf<String>()
        val expandedThinkingIds = mutableSetOf<String>()

        // Per-session unsent draft, local editable queue (while agent is busy), and optimistic in-flight bubbles.
        var draftText: String = ""
        val queuedPrompts = mutableListOf<QueuedPrompt>()
        var queueExpanded: Boolean = true
        val optimisticPrompts = mutableListOf<OptimisticPrompt>()
        var dispatchingQueue: Boolean = false

        var savedFirstPos: Int = -1
        var savedTopOffset: Int = 0
        var savedAtBottom: Boolean = true

        var ws: WebSocket? = null
        var wsConnected: Boolean = false
        var wsGeneration: Long = 0L
        var retryDelayMs: Long = 2_000L
        var listener: Listener? = null
        var idleCloseRunnable: Runnable? = null
        var reconnectRunnable: Runnable? = null

        interface Listener {
            fun onSessionUpdated(session: WarmSession, isIncremental: Boolean)
            fun onConnectionStatus(text: String)
        }
    }

    private val sessions = object : LinkedHashMap<String, WarmSession>(16, 0.75f, true) {
        override fun removeEldestEntry(eldest: MutableMap.MutableEntry<String, WarmSession>?): Boolean {
            if (size > MAX_CACHED_CHATS) {
                eldest?.value?.let { closeWsInternal(it) }
                return true
            }
            return false
        }
    }

    fun sessionKey(conversationId: String, wtPid: Long): String {
        return if (conversationId.isNotBlank()) "conv:$conversationId" else "pid:$wtPid"
    }

    fun getDraftFor(conversationId: String, wtPid: Long): String {
        val convKey = if (conversationId.isNotBlank()) "conv:$conversationId" else ""
        val pidKey = if (wtPid > 0) "pid:$wtPid" else ""
        if (convKey.isNotEmpty()) {
            val v = draftPrefs.getString(convKey, "").orEmpty()
            if (v.isNotBlank()) return v
        }
        if (pidKey.isNotEmpty()) {
            val v = draftPrefs.getString(pidKey, "").orEmpty()
            if (v.isNotBlank()) return v
        }
        return ""
    }

    fun saveDraft(session: WarmSession, text: String) {
        session.draftText = text
        val key = sessionKey(session.conversationId, session.boundPid)
        val ed = draftPrefs.edit()
        if (text.isEmpty()) {
            ed.remove(key)
            if (session.boundPid > 0) ed.remove("pid:${session.boundPid}")
        } else {
            ed.putString(key, text)
        }
        ed.apply()
    }

    @Synchronized
    fun getOrCreate(conversationId: String, wtPid: Long, fallbackTitle: String): WarmSession {
        val key = sessionKey(conversationId, wtPid)
        var s = sessions[key]
        if (s == null && conversationId.isNotBlank() && wtPid > 0) {
            val byPid = sessions.remove("pid:$wtPid")
            if (byPid != null) {
                byPid.conversationId = conversationId
                sessions[key] = byPid
                s = byPid
            }
        }
        if (s == null) {
            s = WarmSession(key).apply {
                this.conversationId = conversationId
                this.boundPid = wtPid
                this.title = fallbackTitle
                this.draftText = getDraftFor(conversationId, wtPid)
            }
            sessions[key] = s
        } else {
            if (wtPid > 0) s.boundPid = wtPid
            if (s.title.isBlank() && fallbackTitle.isNotBlank()) s.title = fallbackTitle
            if (s.draftText.isEmpty()) {
                val persisted = getDraftFor(s.conversationId, s.boundPid)
                if (persisted.isNotEmpty()) s.draftText = persisted
            }
        }
        return s
    }

    fun enqueuePrompt(session: WarmSession, text: String) {
        session.queuedPrompts.add(QueuedPrompt(text = text))
        session.listener?.onSessionUpdated(session, isIncremental = true)
    }

    fun removeQueuedPrompt(session: WarmSession, id: String): QueuedPrompt? {
        val idx = session.queuedPrompts.indexOfFirst { it.id == id }
        if (idx < 0) return null
        val removed = session.queuedPrompts.removeAt(idx)
        session.listener?.onSessionUpdated(session, isIncremental = true)
        return removed
    }

    /** Immediately sends text (normal Enter or Alt+M steer) with 0ms optimistic bubble feedback. */
    fun dispatchNow(
        session: WarmSession,
        text: String,
        steer: Boolean = false,
        onError: ((String) -> Unit)? = null
    ) {
        val opt = OptimisticPrompt(text = text, status = "sending", isSteer = steer)
        session.optimisticPrompts.add(opt)
        session.runState = "running"
        session.listener?.onSessionUpdated(session, isIncremental = true)

        val pid = session.boundPid
        val convId = session.conversationId
        sendExecutor.execute {
            try {
                AgyChatApp.instance.api.sendPrompt(
                    wtPid = pid,
                    conversationId = convId,
                    text = text,
                    mode = if (steer) "steer" else ""
                )
                mainHandler.post {
                    opt.status = "sent"
                    session.listener?.onSessionUpdated(session, isIncremental = true)
                }
            } catch (t: Throwable) {
                val msg = t.message ?: "发送失败"
                mainHandler.post {
                    opt.status = "failed"
                    opt.errorMsg = msg
                    session.listener?.onSessionUpdated(session, isIncremental = true)
                    onError?.invoke(msg)
                }
            }
        }
    }

    fun retryOptimistic(session: WarmSession, optId: String) {
        val idx = session.optimisticPrompts.indexOfFirst { it.id == optId }
        if (idx < 0) return
        val old = session.optimisticPrompts.removeAt(idx)
        dispatchNow(session, old.text, steer = old.isSteer)
    }

    fun removeOptimistic(session: WarmSession, optId: String) {
        val idx = session.optimisticPrompts.indexOfFirst { it.id == optId }
        if (idx >= 0) {
            session.optimisticPrompts.removeAt(idx)
            session.listener?.onSessionUpdated(session, isIncremental = true)
        }
    }

    private fun maybeAutoDispatchQueue(session: WarmSession) {
        if (session.runState != "idle") return
        if (session.boundPid <= 0L) return
        if (session.queuedPrompts.isEmpty()) return
        if (session.dispatchingQueue) return
        // Wait if an optimistic message is still in flight.
        if (session.optimisticPrompts.any { it.status == "sending" }) return

        session.dispatchingQueue = true
        val next = session.queuedPrompts.removeAt(0)
        dispatchNow(session, next.text, steer = false)
        mainHandler.postDelayed({ session.dispatchingQueue = false }, 1200L)
    }

    fun attach(
        session: WarmSession,
        pageSize: Int,
        listener: WarmSession.Listener
    ) {
        session.idleCloseRunnable?.let { mainHandler.removeCallbacks(it) }
        session.idleCloseRunnable = null
        session.listener = listener

        if (session.ws != null && session.wsConnected) {
            return
        }
        ensureConnected(session, pageSize)
    }

    fun detach(session: WarmSession, listener: WarmSession.Listener) {
        if (session.listener !== listener) return
        session.listener = null
        session.idleCloseRunnable?.let { mainHandler.removeCallbacks(it) }
        val r = Runnable {
            if (session.listener == null) {
                closeWsInternal(session)
            }
        }
        session.idleCloseRunnable = r
        mainHandler.postDelayed(r, WARM_WS_TTL_MS)
    }

    fun forceReconnect(session: WarmSession, pageSize: Int) {
        closeWsInternal(session)
        ensureConnected(session, pageSize)
    }

    fun prependOlder(session: WarmSession, older: List<AgyChatItem>, hasMore: Boolean): Int {
        val existingIds = session.items.map { it.id }.toHashSet()
        val toInsert = older.filter { existingIds.add(it.id) }
        session.hasMore = hasMore
        if (toInsert.isNotEmpty()) {
            session.items.addAll(0, toInsert)
        }
        return toInsert.size
    }

    private fun scheduleChatReconnect(session: WarmSession, pageSize: Int, statusText: String) {
        if (session.listener == null) return
        session.reconnectRunnable?.let { mainHandler.removeCallbacks(it) }
        session.listener?.onConnectionStatus(statusText)
        val delay = session.retryDelayMs
        session.retryDelayMs = (session.retryDelayMs * 2).coerceAtMost(15_000L)
        val retry = Runnable {
            session.reconnectRunnable = null
            if (session.listener != null) {
                ensureConnected(session, pageSize)
            }
        }
        session.reconnectRunnable = retry
        mainHandler.postDelayed(retry, delay)
    }

    private fun ensureConnected(session: WarmSession, pageSize: Int) {
        if (session.ws != null) return
        session.reconnectRunnable?.let { mainHandler.removeCallbacks(it) }
        session.reconnectRunnable = null

        if (!session.initialized) {
            session.listener?.onConnectionStatus("正在连接实时流...")
        }

        val myGen = ++session.wsGeneration
        try {
            session.ws = AgyChatApp.instance.api.openChatWebSocket(
                conversationId = session.conversationId,
                wtPid = session.boundPid,
                limit = pageSize,
                listener = object : WebSocketListener() {
                    override fun onOpen(webSocket: WebSocket, response: Response) {
                        DiagLogStore.log("WS", "chat WS opened key=${session.key} pid=${session.boundPid}")
                        DiagSyncAgent.ensureConnected(AgyChatApp.instance, "chat_ws_open")
                        mainHandler.post {
                            if (session.wsGeneration != myGen || session.ws !== webSocket) return@post
                            session.wsConnected = true
                            session.retryDelayMs = 2_000L
                            session.listener?.onSessionUpdated(session, isIncremental = true)
                        }
                    }

                    override fun onMessage(webSocket: WebSocket, text: String) {
                        val snap = runCatching { AgyJsonParser.parseChatSnapshot(text) }.getOrNull() ?: return
                        mainHandler.post {
                            if (session.wsGeneration != myGen || session.ws !== webSocket) return@post
                            applySnapshot(session, snap)
                        }
                    }

                    override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                        val code = response?.code ?: 0
                        DiagLogStore.log("WS", "chat WS failure key=${session.key} http=$code err=${t.javaClass.simpleName}: ${t.message}")
                        DiagLogStore.recordFailureSnapshot(AgyChatApp.instance, "chat_ws_failure:$code:${t.message}")
                        AgyChatApp.instance.pokeNetworkAsync()
                        mainHandler.post {
                            if (session.wsGeneration != myGen || session.ws !== webSocket) return@post
                            session.ws = null
                            session.wsConnected = false
                            scheduleChatReconnect(session, pageSize, "连接断开，重连中...")
                        }
                    }

                    override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                        DiagLogStore.log("WS", "chat WS closed key=${session.key} code=$code reason=$reason")
                        mainHandler.post {
                            if (session.wsGeneration != myGen || session.ws !== webSocket) return@post
                            session.ws = null
                            session.wsConnected = false
                            if (reason != "idle") {
                                scheduleChatReconnect(session, pageSize, "服务连接已重置，正在重连...")
                            }
                        }
                    }
                }
            )
        } catch (t: Throwable) {
            DiagLogStore.log("WS", "chat WS open threw: ${t.message}")
            scheduleChatReconnect(session, pageSize, "连接等待中，正在重试...")
        }
    }

    fun applySnapshot(session: WarmSession, snap: ChatSnapshot) {
        val convChanged = snap.conversationId.isNotBlank() &&
            session.conversationId.isNotBlank() &&
            snap.conversationId != session.conversationId
        if (snap.conversationId.isNotBlank()) {
            session.conversationId = snap.conversationId
        }
        if (snap.boundPid > 0) {
            session.boundPid = snap.boundPid
        }
        if (snap.title.isNotBlank()) {
            session.title = snap.title
        }
        session.runState = snap.runState
        session.pendingQuestion = snap.pendingQuestion
        if (snap.context != null && (snap.context.contextUsed > 0 || snap.context.totalSteps > 0)) {
            session.contextStats = snap.context
        }
        session.runningTasksCount = snap.runningTasksCount

        val incremental: Boolean
        if (!session.initialized || convChanged) {
            session.items.clear()
            session.items.addAll(snap.items)
            session.hasMore = snap.hasMore
            session.initialized = true
            incremental = false
        } else {
            val idxById = HashMap<String, Int>(session.items.size)
            for (i in session.items.indices) {
                idxById[session.items[i].id] = i
            }
            for (incoming in snap.items) {
                val idx = idxById[incoming.id]
                if (idx != null) {
                    session.items[idx] = incoming
                } else {
                    session.items.add(incoming)
                }
            }
            if (!snap.hasMore) {
                session.hasMore = false
            }
            incremental = true
        }

        // Reconcile optimistic sent bubbles once real transcript user messages arrive.
        if (session.optimisticPrompts.isNotEmpty()) {
            val recentUserTexts = session.items.takeLast(8)
                .filter { it.role == "user" }
                .map { it.content.trim() }
                .toSet()
            val now = System.currentTimeMillis()
            session.optimisticPrompts.removeAll { opt ->
                opt.status != "failed" && (
                    recentUserTexts.contains(opt.text.trim()) ||
                        (opt.status == "sent" && now - opt.createdAt > 15_000L)
                    )
            }
        }

        maybeAutoDispatchQueue(session)
        session.listener?.onSessionUpdated(session, isIncremental = incremental)
    }

    private fun closeWsInternal(session: WarmSession) {
        session.wsGeneration++
        session.idleCloseRunnable?.let { mainHandler.removeCallbacks(it) }
        session.idleCloseRunnable = null
        session.reconnectRunnable?.let { mainHandler.removeCallbacks(it) }
        session.reconnectRunnable = null
        session.ws?.close(1000, "idle")
        session.ws = null
        session.wsConnected = false
    }
}
