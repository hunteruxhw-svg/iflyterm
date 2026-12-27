package io.qzz.ifly.agychat.data

import android.content.Context
import android.content.SharedPreferences
import android.os.Handler
import android.os.Looper
import io.qzz.ifly.agychat.AgyChatApp
import io.qzz.ifly.agychat.HostTag
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import org.json.JSONArray
import org.json.JSONObject
import java.util.UUID
import java.util.concurrent.ConcurrentHashMap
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
 * + persistent per-host/per-session drafts + editable/deletable/steerable send queue.
 * All session/conversation/draft namespaces are strictly partitioned by hostId.
 */
object ChatSessionStore {
    private const val MAX_CACHED_CHATS = 16
    private const val WARM_WS_TTL_MS = 60_000L

    private val mainHandler = Handler(Looper.getMainLooper())
    private val sendExecutor = Executors.newSingleThreadExecutor { r ->
        Thread(r, "agy-send-queue").apply { isDaemon = true }
    }

    private val cachedConversationsByHost = ConcurrentHashMap<String, ConversationsPayload>()

    fun getCachedConversations(hostId: String = AgyChatApp.instance.getActiveHostId()): ConversationsPayload? {
        if (hostId.isBlank()) return null
        return cachedConversationsByHost[hostId]
    }

    fun putCachedConversations(hostId: String, payload: ConversationsPayload) {
        if (hostId.isBlank()) return
        cachedConversationsByHost[hostId] = payload
    }

    fun clearHostCache(hostId: String) {
        if (hostId.isBlank()) return
        cachedConversationsByHost.remove(hostId)
        val toClose = mutableListOf<WarmSession>()
        synchronized(sessionsLock) {
            val it = sessions.entries.iterator()
            while (it.hasNext()) {
                val e = it.next()
                if (e.value.hostId == hostId) {
                    toClose.add(e.value)
                    it.remove()
                }
            }
        }
        toClose.forEach { closeWsInternal(it) }
    }

    private val draftPrefs: SharedPreferences
        get() = AgyChatApp.instance.getSharedPreferences("agy_chat_drafts", Context.MODE_PRIVATE)

    data class PendingReplacement(
        val newConversationId: String,
        val newTitle: String,
        val snapshot: ChatSnapshot
    )

    class WarmSession(val hostId: String, @Volatile var key: String) {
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

        var draftText: String = ""
        val queuedPrompts = mutableListOf<QueuedPrompt>()
        var queueExpanded: Boolean = true
        val optimisticPrompts = mutableListOf<OptimisticPrompt>()
        var dispatchingQueue: Boolean = false

        var savedFirstPos: Int = -1
        var savedTopOffset: Int = 0
        var savedAtBottom: Boolean = true

        @Volatile
        var ws: WebSocket? = null
        @Volatile
        var wsConnected: Boolean = false
        @Volatile
        var wsGeneration: Long = 0L
        var retryDelayMs: Long = 2_000L
        var listener: Listener? = null
        var pendingReplacement: PendingReplacement? = null
        var idleCloseRunnable: Runnable? = null
        var reconnectRunnable: Runnable? = null

        interface Listener {
            fun onSessionUpdated(session: WarmSession, isIncremental: Boolean)
            fun onConnectionStatus(text: String)
            fun onConversationReplaced(newConversationId: String, newTitle: String, snap: ChatSnapshot) {}
        }
    }

    private val sessionsLock = Any()
    private val sessions = object : LinkedHashMap<String, WarmSession>(16, 0.75f, true) {
        override fun removeEldestEntry(eldest: MutableMap.MutableEntry<String, WarmSession>?): Boolean {
            if (size > MAX_CACHED_CHATS) {
                eldest?.value?.let { closeWsInternal(it) }
                return true
            }
            return false
        }
    }

    private fun baseSessionKey(conversationId: String, wtPid: Long): String {
        return if (conversationId.isNotBlank()) "conv:$conversationId" else "pid:$wtPid"
    }

    fun sessionKey(hostId: String, conversationId: String, wtPid: Long): String {
        return "$hostId::${baseSessionKey(conversationId, wtPid)}"
    }

    fun getDraftFor(
        conversationId: String,
        wtPid: Long,
        hostId: String = AgyChatApp.instance.getActiveHostId()
    ): String {
        if (hostId.isBlank()) return ""
        val convBase = if (conversationId.isNotBlank()) "conv:$conversationId" else ""
        val pidBase = if (wtPid > 0) "pid:$wtPid" else ""

        if (convBase.isNotEmpty()) {
            val v = draftPrefs.getString("$hostId::$convBase", "").orEmpty()
            if (v.isNotBlank()) return v
        }
        if (pidBase.isNotEmpty()) {
            val v = draftPrefs.getString("$hostId::$pidBase", "").orEmpty()
            if (v.isNotBlank()) return v
        }

        // Legacy fallback ONLY for the single migrated host, promoting to namespaced key & removing old key.
        if (hostId == HostStore.migratedLegacyHostId) {
            if (convBase.isNotEmpty()) {
                val legacy = draftPrefs.getString(convBase, "").orEmpty()
                if (legacy.isNotBlank()) {
                    draftPrefs.edit().putString("$hostId::$convBase", legacy).remove(convBase).apply()
                    return legacy
                }
            }
            if (pidBase.isNotEmpty()) {
                val legacy = draftPrefs.getString(pidBase, "").orEmpty()
                if (legacy.isNotBlank()) {
                    draftPrefs.edit().putString("$hostId::$pidBase", legacy).remove(pidBase).apply()
                    return legacy
                }
            }
        }
        return ""
    }

    fun saveDraft(session: WarmSession, text: String) {
        session.draftText = text
        val hostId = session.hostId
        val convBase = if (session.conversationId.isNotBlank()) "conv:${session.conversationId}" else ""
        val pidBase = if (session.boundPid > 0) "pid:${session.boundPid}" else ""
        val primaryKey = sessionKey(hostId, session.conversationId, session.boundPid)
        val ed = draftPrefs.edit()
        if (text.isEmpty()) {
            ed.remove(primaryKey)
            if (pidBase.isNotEmpty()) ed.remove("$hostId::$pidBase")
            if (hostId == HostStore.migratedLegacyHostId) {
                if (convBase.isNotEmpty()) ed.remove(convBase)
                if (pidBase.isNotEmpty()) ed.remove(pidBase)
            }
        } else {
            ed.putString(primaryKey, text)
        }
        ed.apply()
    }

    private fun queueKey(hostId: String, conversationId: String, wtPid: Long): String {
        return "queue::${sessionKey(hostId, conversationId, wtPid)}"
    }

    private fun loadQueuedFor(
        conversationId: String,
        wtPid: Long,
        hostId: String
    ): MutableList<QueuedPrompt> {
        if (hostId.isBlank()) return mutableListOf()
        val raw = buildList {
            if (conversationId.isNotBlank()) add("queue::$hostId::conv:$conversationId")
            if (wtPid > 0L) add("queue::$hostId::pid:$wtPid")
        }.firstNotNullOfOrNull { k ->
            draftPrefs.getString(k, null)?.takeIf { it.isNotBlank() }
        } ?: return mutableListOf()

        val out = mutableListOf<QueuedPrompt>()
        runCatching {
            val arr = JSONArray(raw)
            for (i in 0 until arr.length()) {
                val o = arr.optJSONObject(i) ?: continue
                val txt = o.optString("text", "")
                if (txt.isNotBlank()) {
                    out.add(
                        QueuedPrompt(
                            id = o.optString("id", UUID.randomUUID().toString()),
                            text = txt,
                            createdAt = o.optLong("created_at", System.currentTimeMillis())
                        )
                    )
                }
            }
        }
        return out
    }

    private fun persistQueue(session: WarmSession) {
        if (session.hostId.isBlank()) return
        val primaryKey = queueKey(session.hostId, session.conversationId, session.boundPid)
        val pidKey = if (session.boundPid > 0L) "queue::${session.hostId}::pid:${session.boundPid}" else ""
        val ed = draftPrefs.edit()
        if (session.queuedPrompts.isEmpty()) {
            ed.remove(primaryKey)
            if (pidKey.isNotEmpty()) ed.remove(pidKey)
        } else {
            val arr = JSONArray()
            for (q in session.queuedPrompts) {
                arr.put(
                    JSONObject().apply {
                        put("id", q.id)
                        put("text", q.text)
                        put("created_at", q.createdAt)
                    }
                )
            }
            ed.putString(primaryKey, arr.toString())
            if (session.conversationId.isNotBlank() && pidKey.isNotEmpty() && pidKey != primaryKey) {
                ed.remove(pidKey)
            }
        }
        ed.apply()
    }

    fun getOrCreate(
        conversationId: String,
        wtPid: Long,
        fallbackTitle: String,
        hostId: String = AgyChatApp.instance.getActiveHostId()
    ): WarmSession {
        var wsToClose: WarmSession? = null
        val result = synchronized(sessionsLock) {
            val key = sessionKey(hostId, conversationId, wtPid)
            var s = sessions[key]
            if (s == null && conversationId.isNotBlank() && wtPid > 0) {
                val byPid = sessions.remove("$hostId::pid:$wtPid")
                if (byPid != null) {
                    byPid.key = key
                    byPid.conversationId = conversationId
                    sessions[key] = byPid
                    s = byPid
                }
            }
            if (s == null) {
                s = WarmSession(hostId, key).apply {
                    this.conversationId = conversationId
                    this.boundPid = wtPid
                    this.title = fallbackTitle
                    this.draftText = getDraftFor(conversationId, wtPid, hostId)
                    this.queuedPrompts.addAll(loadQueuedFor(conversationId, wtPid, hostId))
                }
                sessions[key] = s
            } else {
                if (wtPid > 0) {
                    s.boundPid = wtPid
                } else if (conversationId.isNotBlank() && s.boundPid > 0L) {
                    // Opening a historical conversation (wtPid == 0) must not inherit a stale tab PID.
                    s.boundPid = 0L
                    s.pendingReplacement = null
                    wsToClose = s
                }
                if (s.title.isBlank() && fallbackTitle.isNotBlank()) s.title = fallbackTitle
                if (s.draftText.isEmpty()) {
                    val persisted = getDraftFor(s.conversationId, s.boundPid, hostId)
                    if (persisted.isNotEmpty()) s.draftText = persisted
                }
                if (s.queuedPrompts.isEmpty()) {
                    val persistedQueue = loadQueuedFor(s.conversationId, s.boundPid, hostId)
                    if (persistedQueue.isNotEmpty()) s.queuedPrompts.addAll(persistedQueue)
                }
            }
            s
        }
        wsToClose?.let { closeWsInternal(it) }
        return result
    }

    /** Detaches an old session from its previous live terminal tab without mutating its chat history. */
    fun releaseTabBinding(session: WarmSession, listener: WarmSession.Listener) {
        if (session.listener === listener) {
            session.listener = null
        }
        session.boundPid = 0L
        session.pendingReplacement = null
        session.optimisticPrompts.clear()
        if (session.runState == "running") {
            session.runState = "idle"
        }
        closeWsInternal(session)
    }

    /** Creates a brand-new blank WarmSession for a live terminal tab after /clear or /new. */
    fun resetFreshPidSession(
        wtPid: Long,
        fallbackTitle: String = "新对话",
        hostId: String = AgyChatApp.instance.getActiveHostId()
    ): WarmSession {
        var oldToClose: WarmSession? = null
        val fresh = synchronized(sessionsLock) {
            val key = sessionKey(hostId, "", wtPid)
            oldToClose = sessions.remove(key)
            WarmSession(hostId, key).apply {
                this.conversationId = ""
                this.boundPid = wtPid
                this.title = fallbackTitle.ifBlank { "新对话" }
                this.draftText = getDraftFor("", wtPid, hostId)
            }.also { sessions[key] = it }
        }
        oldToClose?.let { closeWsInternal(it) }
        return fresh
    }

    fun onHostSwitched(newHostId: String) {
        // Unconditionally close ALL warm WebSockets even on same-host forceRestart (e.g. URL/mode edit).
        val list = synchronized(sessionsLock) { sessions.values.toList() }
        for (s in list) {
            closeWsInternal(s)
            s.dispatchingQueue = false
        }
    }

    fun enqueuePrompt(session: WarmSession, text: String) {
        session.queuedPrompts.add(QueuedPrompt(text = text))
        persistQueue(session)
        session.listener?.onSessionUpdated(session, isIncremental = true)
    }

    fun removeQueuedPrompt(session: WarmSession, id: String): QueuedPrompt? {
        val idx = session.queuedPrompts.indexOfFirst { it.id == id }
        if (idx < 0) return null
        val removed = session.queuedPrompts.removeAt(idx)
        persistQueue(session)
        session.listener?.onSessionUpdated(session, isIncremental = true)
        return removed
    }

    /** Immediately sends text (normal Enter or Alt+M steer) with strict HostTag isolation. */
    fun dispatchNow(
        session: WarmSession,
        text: String,
        steer: Boolean = false,
        onError: ((String) -> Unit)? = null
    ) {
        val app = AgyChatApp.instance
        val expectedHostId = session.hostId
        val expectedEpoch = app.currentHostEpoch()
        if (expectedHostId != app.getActiveHostId()) {
            onError?.invoke("已切换主机，无法向旧主机发送消息")
            return
        }

        val opt = OptimisticPrompt(text = text, status = "sending", isSteer = steer)
        session.optimisticPrompts.add(opt)
        session.runState = "running"
        session.listener?.onSessionUpdated(session, isIncremental = true)

        val pid = session.boundPid
        val convId = session.conversationId
        val tag = HostTag(expectedHostId, expectedEpoch)
        sendExecutor.execute {
            try {
                if (app.getActiveHostId() != expectedHostId || app.currentHostEpoch() != expectedEpoch) {
                    throw IllegalStateException("已切换主机")
                }
                app.api.sendPrompt(
                    wtPid = pid,
                    conversationId = convId,
                    text = text,
                    mode = if (steer) "steer" else "",
                    hostTag = tag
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
        val app = AgyChatApp.instance
        if (session.hostId != app.getActiveHostId()) return
        if (session.runState != "idle") return
        if (session.boundPid <= 0L) return
        if (session.queuedPrompts.isEmpty()) return
        if (session.dispatchingQueue) return
        if (session.optimisticPrompts.any { it.status == "sending" }) return

        session.dispatchingQueue = true
        val next = session.queuedPrompts.removeAt(0)
        persistQueue(session)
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

        val pending = session.pendingReplacement
        if (pending != null) {
            session.pendingReplacement = null
            listener.onConversationReplaced(pending.newConversationId, pending.newTitle, pending.snapshot)
            return
        }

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
        val app = AgyChatApp.instance
        if (session.listener == null || session.hostId != app.getActiveHostId()) return
        session.reconnectRunnable?.let { mainHandler.removeCallbacks(it) }
        session.listener?.onConnectionStatus(statusText)
        val delay = session.retryDelayMs
        session.retryDelayMs = (session.retryDelayMs * 2).coerceAtMost(15_000L)
        val retry = Runnable {
            session.reconnectRunnable = null
            if (session.listener != null && session.hostId == app.getActiveHostId()) {
                ensureConnected(session, pageSize)
            }
        }
        session.reconnectRunnable = retry
        mainHandler.postDelayed(retry, delay)
    }

    private fun ensureConnected(session: WarmSession, pageSize: Int) {
        val app = AgyChatApp.instance
        if (session.ws != null || session.hostId != app.getActiveHostId()) return
        session.reconnectRunnable?.let { mainHandler.removeCallbacks(it) }
        session.reconnectRunnable = null

        if (!session.initialized) {
            session.listener?.onConnectionStatus("正在连接实时流...")
        }

        val myGen = ++session.wsGeneration
        val myEpoch = app.currentHostEpoch()
        val myHostId = session.hostId
        try {
            session.ws = app.api.openChatWebSocket(
                conversationId = session.conversationId,
                wtPid = session.boundPid,
                limit = pageSize,
                hostTag = HostTag(myHostId, myEpoch),
                listener = object : WebSocketListener() {
                    override fun onOpen(webSocket: WebSocket, response: Response) {
                        if (session.wsGeneration != myGen || app.currentHostEpoch() != myEpoch || app.getActiveHostId() != myHostId) {
                            webSocket.close(1000, "host_switched")
                            return
                        }
                        DiagLogStore.log("WS", "chat WS opened key=${session.key} pid=${session.boundPid}")
                        DiagSyncAgent.ensureConnected(app, "chat_ws_open")
                        mainHandler.post {
                            if (session.wsGeneration != myGen || session.ws !== webSocket) return@post
                            session.wsConnected = true
                            session.retryDelayMs = 2_000L
                            session.listener?.onSessionUpdated(session, isIncremental = true)
                        }
                    }

                    override fun onMessage(webSocket: WebSocket, text: String) {
                        if (session.wsGeneration != myGen || app.currentHostEpoch() != myEpoch) return
                        val snap = runCatching { AgyJsonParser.parseChatSnapshot(text) }.getOrNull() ?: return
                        mainHandler.post {
                            if (session.wsGeneration != myGen || session.ws !== webSocket) return@post
                            applySnapshot(session, snap)
                        }
                    }

                    override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                        // Guard BEFORE calling pokeNetwork/recordFailureSnapshot so host-switch teardown is silent.
                        if (session.wsGeneration != myGen || app.currentHostEpoch() != myEpoch || app.getActiveHostId() != myHostId) {
                            return
                        }
                        val code = response?.code ?: 0
                        DiagLogStore.log("WS", "chat WS failure key=${session.key} http=$code err=${t.javaClass.simpleName}: ${t.message}")
                        DiagLogStore.recordFailureSnapshot(app, "chat_ws_failure:$code:${t.message}")
                        app.pokeNetworkAsync()
                        mainHandler.post {
                            if (session.wsGeneration != myGen || session.ws !== webSocket) return@post
                            session.ws = null
                            session.wsConnected = false
                            scheduleChatReconnect(session, pageSize, "连接断开，重连中...")
                        }
                    }

                    override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                        if (session.wsGeneration != myGen || app.currentHostEpoch() != myEpoch) return
                        DiagLogStore.log("WS", "chat WS closed key=${session.key} code=$code reason=$reason")
                        mainHandler.post {
                            if (session.wsGeneration != myGen || session.ws !== webSocket) return@post
                            session.ws = null
                            session.wsConnected = false
                            if (reason != "idle" && reason != "host_switched") {
                                scheduleChatReconnect(session, pageSize, "服务连接已重置，正在重连...")
                            }
                        }
                    }
                }
            )
        } catch (t: Throwable) {
            if (session.wsGeneration == myGen && app.currentHostEpoch() == myEpoch) {
                DiagLogStore.log("WS", "chat WS open threw: ${t.message}")
                scheduleChatReconnect(session, pageSize, "连接等待中，正在重试...")
            }
        }
    }

    fun applySnapshot(session: WarmSession, snap: ChatSnapshot) {
        val snapCleared = snap.type == "snapshot" &&
            snap.conversationId.isBlank() &&
            snap.items.isEmpty() &&
            snap.totalCount == 0
        val switchedToDifferentConv = session.conversationId.isNotBlank() &&
            ((snap.conversationId.isNotBlank() && snap.conversationId != session.conversationId) || snapCleared)
        if (switchedToDifferentConv) {
            // Preserve the old historical WarmSession intact; hand off to the active UI to switch cleanly.
            val listener = session.listener
            val nextTitle = snap.title.ifBlank { if (snap.conversationId.isBlank()) "新对话" else "" }
            session.boundPid = 0L
            session.optimisticPrompts.clear()
            session.runState = "idle"
            closeWsInternal(session)
            if (listener != null) {
                session.pendingReplacement = null
                listener.onConversationReplaced(snap.conversationId, nextTitle, snap)
            } else {
                // Deliver immediately on next attach if the swap arrived while ChatActivity was backgrounded.
                session.pendingReplacement = PendingReplacement(snap.conversationId, nextTitle, snap)
            }
            return
        }

        val promotedFromBlank = session.conversationId.isBlank() && snap.conversationId.isNotBlank()
        if (promotedFromBlank) {
            var displaced: WarmSession? = null
            synchronized(sessionsLock) {
                val oldKey = session.key
                val newKey = sessionKey(session.hostId, snap.conversationId, session.boundPid)
                if (oldKey != newKey) {
                    if (sessions[oldKey] === session) {
                        sessions.remove(oldKey)
                    }
                    val existing = sessions[newKey]
                    if (existing != null && existing !== session) {
                        displaced = existing
                    }
                    session.key = newKey
                    sessions[newKey] = session
                }
            }
            displaced?.let { old ->
                closeWsInternal(old)
                if (old.queuedPrompts.isNotEmpty()) {
                    val existingIds = session.queuedPrompts.map { it.id }.toHashSet()
                    val toMerge = old.queuedPrompts.filter { existingIds.add(it.id) }
                    if (toMerge.isNotEmpty()) {
                        session.queuedPrompts.addAll(0, toMerge)
                    }
                }
                if (session.draftText.isEmpty() && old.draftText.isNotEmpty()) {
                    session.draftText = old.draftText
                }
            }
            session.conversationId = snap.conversationId
            if (session.queuedPrompts.isEmpty()) {
                val persisted = loadQueuedFor(snap.conversationId, session.boundPid, session.hostId)
                if (persisted.isNotEmpty()) session.queuedPrompts.addAll(persisted)
            } else {
                persistQueue(session)
            }
        } else if (snap.conversationId.isNotBlank()) {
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
        if (snapCleared) {
            session.contextStats = null
            session.expandedToolIds.clear()
            session.expandedThinkingIds.clear()
            session.optimisticPrompts.clear()
        } else if (snap.context != null && (snap.context.contextUsed > 0 || snap.context.totalSteps > 0)) {
            session.contextStats = snap.context
        }
        session.runningTasksCount = snap.runningTasksCount

        val incremental: Boolean
        if (!session.initialized || snap.type == "snapshot" || promotedFromBlank) {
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
        val old = session.ws
        session.ws = null
        session.wsConnected = false
        old?.close(1000, "host_switched")
    }
}
