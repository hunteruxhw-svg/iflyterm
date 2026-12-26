package io.qzz.ifly.agychat

import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Color
import android.graphics.drawable.GradientDrawable
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.text.Editable
import android.text.Spannable
import android.text.SpannableStringBuilder
import android.text.TextWatcher
import android.text.style.ForegroundColorSpan
import android.view.LayoutInflater
import android.view.View
import android.view.ViewGroup
import android.view.inputmethod.InputMethodManager
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.RadioButton
import android.widget.RadioGroup
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast
import androidx.appcompat.app.AlertDialog
import androidx.appcompat.app.AppCompatActivity
import androidx.core.content.ContextCompat
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import androidx.recyclerview.widget.LinearLayoutManager
import androidx.recyclerview.widget.RecyclerView
import com.journeyapps.barcodescanner.ScanContract
import com.journeyapps.barcodescanner.ScanOptions
import io.qzz.ifly.agychat.data.AgyConversationSummary
import io.qzz.ifly.agychat.data.AgyTabSummary
import io.qzz.ifly.agychat.data.AppUpdateManager
import io.qzz.ifly.agychat.data.ChatSessionStore
import io.qzz.ifly.agychat.data.ConversationsPayload
import io.qzz.ifly.agychat.data.DiagLogStore
import io.qzz.ifly.agychat.data.DiagSyncAgent
import io.qzz.ifly.agychat.data.SessionNotifier
import io.qzz.ifly.agychat.databinding.ActivityMainBinding
import io.qzz.ifly.agychat.databinding.ItemConversationBinding
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

class MainActivity : AppCompatActivity() {
    private lateinit var binding: ActivityMainBinding
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main)
    private var pollJob: Job? = null
    private var currentAuthUrl: String = ""
    private var lastLoadedOk = false
    private var lastFetchError: String = ""
    private var appVersionLabel: String = ""
    private var appVersionFull: String = ""
    private var latestPayload: ConversationsPayload? = null
    private var searchQuery: String = ""
    private var isFetchingConversations = false
    private var visibleHistoryLimit: Int = 8
    private var lastConsumedPairUri: String = ""

    private val qrScanLauncher = registerForActivityResult(ScanContract()) { result ->
        val raw = result.contents?.trim().orEmpty()
        if (raw.isEmpty()) return@registerForActivityResult
        val parsed = AgyChatApp.instance.parsePairUri(raw)
        if (parsed == null) {
            Toast.makeText(
                this,
                "未识别到有效的 iFlyTerm 配对二维码（请在电脑运行 wt-mirror pair --relay）",
                Toast.LENGTH_LONG
            ).show()
            return@registerForActivityResult
        }
        showConfirmPairDialog(parsed)
    }

    private fun launchQrScanner() {
        val opts = ScanOptions().apply {
            setCaptureActivity(QrScanActivity::class.java)
            setDesiredBarcodeFormats(ScanOptions.QR_CODE)
            setPrompt("对准电脑终端显示的配对二维码")
            setBeepEnabled(false)
            setOrientationLocked(true)
            setBarcodeImageEnabled(false)
        }
        qrScanLauncher.launch(opts)
    }

    private val adapter = ConversationListAdapter(
        onClick = { row ->
            when (row) {
                is ListRow.TabRow -> {
                    if (row.tab.hasAgy) {
                        val intent = Intent(this, ChatActivity::class.java).apply {
                            putExtra(ChatActivity.EXTRA_CONV_ID, row.tab.conversationId)
                            putExtra(ChatActivity.EXTRA_WT_PID, row.tab.wtPid)
                            putExtra(ChatActivity.EXTRA_TITLE, row.tab.title)
                            putExtra(ChatActivity.EXTRA_CWD, row.tab.cwd)
                        }
                        startActivity(intent)
                    } else {
                        val intent = Intent(this, TerminalActivity::class.java).apply {
                            putExtra(TerminalActivity.EXTRA_WT_PID, row.tab.wtPid)
                            putExtra(TerminalActivity.EXTRA_TITLE, row.tab.title.ifBlank { "终端 #${row.tab.wtPid}" })
                        }
                        startActivity(intent)
                    }
                }
                is ListRow.HistoryRow -> {
                    val intent = Intent(this, ChatActivity::class.java).apply {
                        putExtra(ChatActivity.EXTRA_CONV_ID, row.conv.conversationId)
                        putExtra(ChatActivity.EXTRA_WT_PID, row.conv.boundPid)
                        putExtra(ChatActivity.EXTRA_TITLE, row.conv.title)
                        putExtra(ChatActivity.EXTRA_CWD, AgyChatApp.instance.getLaunchCwd())
                    }
                    startActivity(intent)
                }
                is ListRow.LoadMoreHistory -> {
                    visibleHistoryLimit += 12
                    latestPayload?.let { renderPayload(it) }
                }
                else -> Unit
            }
        },
        onLongClick = { row ->
            if (row is ListRow.TabRow) {
                confirmCloseTab(row.tab)
            }
        }
    )

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        WindowCompat.setDecorFitsSystemWindows(window, false)
        ThemeHelper.applySystemBars(this)
        binding = ActivityMainBinding.inflate(layoutInflater)
        setContentView(binding.root)

        val baseTop = binding.appBarMain.paddingTop
        val baseListBottom = binding.rvConversations.paddingBottom
        ViewCompat.setOnApplyWindowInsetsListener(binding.rootMain) { _, insets ->
            val bars = insets.getInsets(
                WindowInsetsCompat.Type.systemBars() or WindowInsetsCompat.Type.displayCutout()
            )
            binding.appBarMain.setPadding(
                binding.appBarMain.paddingLeft,
                baseTop + bars.top,
                binding.appBarMain.paddingRight,
                binding.appBarMain.paddingBottom
            )
            binding.rvConversations.setPadding(
                binding.rvConversations.paddingLeft,
                binding.rvConversations.paddingTop,
                binding.rvConversations.paddingRight,
                baseListBottom + bars.bottom
            )
            insets
        }
        ViewCompat.requestApplyInsets(binding.rootMain)

        binding.rvConversations.layoutManager = LinearLayoutManager(this)
        binding.rvConversations.adapter = adapter

        resolveAppVersion()
        binding.tvAppVersion.text = appVersionLabel
        SessionNotifier.ensureChannel(this)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU &&
            ContextCompat.checkSelfPermission(this, android.Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
        ) {
            androidx.core.app.ActivityCompat.requestPermissions(
                this,
                arrayOf(android.Manifest.permission.POST_NOTIFICATIONS),
                1001
            )
        }

        // Instant render from in-memory cache so navigating back never flashes a loading screen.
        ChatSessionStore.cachedConversations?.let { cached ->
            lastLoadedOk = true
            binding.cardConnecting.visibility = View.GONE
            renderPayload(cached)
        }

        binding.swipeRefresh.setOnRefreshListener {
            AgyChatApp.instance.pokeNetworkAsync()
            loadConversations(showErrors = true)
        }
        binding.btnTsnetStatus.setOnClickListener { showConnectionDialog() }
        binding.btnAuthSettings.setOnClickListener { showConnectionDialog() }
        binding.btnConnScanQr.setOnClickListener { launchQrScanner() }
        binding.btnConnSettings.setOnClickListener { showConnectionDialog() }
        binding.tvAppVersion.setOnClickListener {
            AppUpdateManager.checkAndPromptIfNeeded(this, scope, manual = true)
        }
        binding.btnConnDiagLog.setOnClickListener {
            startActivity(Intent(this, DiagLogActivity::class.java))
        }
        binding.btnConnRetry.setOnClickListener {
            lastFetchError = ""
            AgyChatApp.instance.pokeNetworkAsync()
            refreshStatusUi()
            loadConversations(showErrors = true)
        }
        binding.btnOpenAuthUrl.setOnClickListener { openAuthInBrowser() }
        binding.btnMainMonitor.setOnClickListener {
            MonitorSheetHelper.show(
                context = this,
                scope = scope
            )
        }
        binding.btnMainDownloads.setOnClickListener {
            startActivity(Intent(this, DownloadManagerActivity::class.java))
        }
        binding.btnNewChat.setOnClickListener { showNewChatDialog() }
        binding.btnMainTerminal.setOnClickListener {
            startActivity(
                Intent(this, TerminalActivity::class.java).apply {
                    putExtra(TerminalActivity.EXTRA_TITLE, "实时终端标签")
                }
            )
        }

        binding.etSearch.addTextChangedListener(object : TextWatcher {
            override fun beforeTextChanged(s: CharSequence?, start: Int, count: Int, after: Int) = Unit
            override fun onTextChanged(s: CharSequence?, start: Int, before: Int, count: Int) = Unit
            override fun afterTextChanged(s: Editable?) {
                searchQuery = s?.toString().orEmpty().trim()
                latestPayload?.let { renderPayload(it) }
            }
        })
        handlePairIntent(intent)
        AppUpdateManager.checkAndPromptIfNeeded(this, scope, manual = false)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        handlePairIntent(intent)
        AppUpdateManager.checkAndPromptIfNeeded(this, scope, manual = false)
    }

    private fun handlePairIntent(intent: Intent?) {
        val raw = intent?.dataString?.trim().orEmpty()
        if (raw.isEmpty()) return
        // Immediately clear Intent data to prevent replay across Activity recreation/rotation.
        intent?.data = null
        if (raw == lastConsumedPairUri) return
        lastConsumedPairUri = raw

        val parsed = AgyChatApp.instance.parsePairUri(raw)
        if (parsed == null) {
            Toast.makeText(this, "配对链接无效（公网中转链接仅支持 wss://）", Toast.LENGTH_LONG).show()
            return
        }
        showConfirmPairDialog(parsed)
    }

    private fun showConfirmPairDialog(parsed: AgyChatApp.ParsedPair) {
        val app = AgyChatApp.instance
        val replacing = app.hasServerConfigured()
        val msg = buildString {
            append("连接模式：${parsed.mode.displayName}\n")
            when (parsed.mode) {
                ConnectionMode.RELAY -> {
                    val host = runCatching { Uri.parse(parsed.relayUrl).host }.getOrNull().orEmpty()
                    append("中转服务器：${host.ifBlank { parsed.relayUrl }}\n")
                    if (parsed.pcName.isNotBlank()) append("电脑名称：${parsed.pcName}\n")
                    append("节点 ID：${parsed.nodeId}\n")
                    val fp = parsed.pcFp
                    val fpShort = if (fp.length >= 24) "${fp.take(12)}...${fp.takeLast(12)}" else fp
                    append("电脑公钥指纹：$fpShort\n")
                    if (fp.length == 64) {
                        append("完整指纹：\n${fp.chunked(16).joinToString("\n")}\n")
                    }
                    append("配对方式：${if (parsed.pairCode.isNotEmpty()) "一次性 E2EE 公钥配对" else "仅导入中转参数"}\n")
                }
                ConnectionMode.TSNET -> {
                    append("目标地址：${parsed.targetAddr}\n")
                    if (parsed.targetHost.isNotBlank()) append("Host：${parsed.targetHost}\n")
                }
                ConnectionMode.DIRECT -> {
                    append("直连地址：${parsed.directUrl}\n")
                }
            }
            if (replacing) {
                append("\n⚠️ 确认后将替换当前已配对的电脑配置，请务必核对来源与电脑指纹。")
            }
        }.trim()

        AlertDialog.Builder(this)
            .setTitle("确认配对新电脑？")
            .setMessage(msg)
            .setPositiveButton("确认配对") { _, _ ->
                executeConfirmedPair(parsed)
            }
            .setNegativeButton("取消", null)
            .show()
    }

    private fun executeConfirmedPair(parsed: AgyChatApp.ParsedPair) {
        val app = AgyChatApp.instance
        lastLoadedOk = false
        lastFetchError = ""
        if (parsed.mode == ConnectionMode.RELAY && parsed.pairCode.isNotEmpty()) {
            Toast.makeText(this, "正在与电脑进行端到端公钥配对...", Toast.LENGTH_SHORT).show()
            refreshStatusUi()
            app.pairAndStartRelayAsync(parsed) { res ->
                runOnUiThread {
                    if (res.ok) {
                        Toast.makeText(
                            this@MainActivity,
                            "E2EE 配对成功：${res.pcName.ifBlank { res.deviceId }}",
                            Toast.LENGTH_LONG
                        ).show()
                    } else {
                        Toast.makeText(
                            this@MainActivity,
                            "配对失败：${res.error.ifBlank { "未知错误" }}",
                            Toast.LENGTH_LONG
                        ).show()
                    }
                    refreshStatusUi()
                }
            }
            return
        }
        app.saveConnectionSettingsAsync(
            mode = parsed.mode,
            targetAddr = parsed.targetAddr,
            targetHost = parsed.targetHost,
            directUrl = parsed.directUrl,
            authKey = "",
            relayUrl = if (parsed.mode == ConnectionMode.RELAY) parsed.relayUrl else app.getRelayUrl(),
            relayNodeId = if (parsed.mode == ConnectionMode.RELAY) parsed.nodeId else app.getRelayNodeId(),
            relayPcFp = if (parsed.mode == ConnectionMode.RELAY) parsed.pcFp else app.getRelayPcFp(),
            relayToken = if (parsed.mode == ConnectionMode.RELAY && parsed.relayToken.isNotBlank()) parsed.relayToken else null,
            relayPcName = if (parsed.mode == ConnectionMode.RELAY) parsed.pcName else app.getRelayPcName()
        )
        val label = when (parsed.mode) {
            ConnectionMode.RELAY -> parsed.pcName.ifBlank { parsed.nodeId.take(12) }
            ConnectionMode.TSNET -> parsed.targetHost.ifBlank { parsed.targetAddr }
            ConnectionMode.DIRECT -> parsed.directUrl
        }
        Toast.makeText(this, "已导入配对配置：$label", Toast.LENGTH_LONG).show()
        refreshStatusUi()
    }

    private fun confirmCloseTab(tab: AgyTabSummary) {
        AlertDialog.Builder(this)
            .setTitle("关闭电脑终端标签？")
            .setMessage("确定要关闭「${tab.title.ifBlank { "PID ${tab.wtPid}" }}」吗？\n历史对话记录仍会保留，之后可随时恢复。")
            .setPositiveButton("关闭标签") { _, _ ->
                scope.launch {
                    try {
                        withContext(Dispatchers.IO) {
                            AgyChatApp.instance.api.closeTab(tab.wtPid)
                        }
                        Toast.makeText(this@MainActivity, "已关闭标签 PID=${tab.wtPid}", Toast.LENGTH_SHORT).show()
                        loadConversations(showErrors = false)
                    } catch (t: Throwable) {
                        Toast.makeText(this@MainActivity, "关闭失败: ${t.message}", Toast.LENGTH_LONG).show()
                    }
                }
            }
            .setNegativeButton("取消", null)
            .show()
    }

    private fun resolveAppVersion() {
        try {
            val pi = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
                packageManager.getPackageInfo(packageName, PackageManager.PackageInfoFlags.of(0))
            } else {
                @Suppress("DEPRECATION")
                packageManager.getPackageInfo(packageName, 0)
            }
            val name = pi.versionName ?: "0.1.6"
            val code = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) pi.longVersionCode else {
                @Suppress("DEPRECATION")
                pi.versionCode.toLong()
            }
            appVersionLabel = "v$name"
            appVersionFull = "iFlyTerm v$name (Build $code)"
        } catch (_: Throwable) {
            appVersionLabel = "v0.3.0"
            appVersionFull = "iFlyTerm v0.3.0"
        }
    }

    override fun onResume() {
        super.onResume()
        AgyChatApp.instance.pokeNetworkAsync()
        // Refresh draft badges immediately when returning from ChatActivity.
        latestPayload?.let { renderPayload(it) }
        startPolling()
    }

    override fun onPause() {
        super.onPause()
        pollJob?.cancel()
    }

    override fun onDestroy() {
        super.onDestroy()
        scope.cancel()
    }

    private fun startPolling() {
        pollJob?.cancel()
        pollJob = scope.launch {
            var tick = 0
            while (isActive) {
                val ready = refreshStatusUi()
                if (ready && (!lastLoadedOk || tick % 4 == 0)) {
                    loadConversations(showErrors = false)
                }
                tick++
                delay(1500)
            }
        }
    }

    private fun refreshStatusUi(): Boolean {
        val app = AgyChatApp.instance
        if (app.isPairingInProgress) {
            setStatusPill("配对中...", R.color.status_amber)
            binding.cardAuthBanner.visibility = View.GONE
            updateConnectingCard(
                show = !lastLoadedOk,
                step1 = "✓  1. 正在连接零信任公网中转",
                step2 = "⏳  2. 正在校验电脑指纹并交换设备公钥...",
                step3 = "○  3. 建立 TLS 1.3 端到端加密隧道",
                headline = "正在完成 E2EE 公钥配对",
                detail = "中转服务器无法解密任何内容，请保持网络畅通",
                inProgress = true
            )
            return false
        }

        if (!app.hasServerConfigured()) {
            setStatusPill("未配对", R.color.status_amber)
            binding.cardAuthBanner.visibility = View.GONE
            updateConnectingCard(
                show = !lastLoadedOk,
                step1 = "○  1. 在电脑运行 wt-mirror pair --relay（或 pair）生成配对二维码",
                step2 = "○  2. 点击下方「扫码配对」或在「连接设置」粘贴配对链接",
                step3 = "○  3. 自动建立端到端加密隧道并同步电脑终端会话",
                headline = "欢迎使用 iFlyTerm · 请先配对电脑",
                detail = "支持「公网加密中转 (E2EE，免 Tailscale)」「内置 Tailscale SDK」「直连模式」三种连接方式。",
                inProgress = false
            )
            return false
        }

        when (app.getConnectionMode()) {
            ConnectionMode.DIRECT -> {
                setStatusPill("直连模式", R.color.accent_blue)
                binding.cardAuthBanner.visibility = View.GONE
                updateConnectingCard(
                    show = !lastLoadedOk,
                    step1 = "✓  1. 已选择直连模式",
                    step2 = "✓  2. 目标：${app.getDirectBaseUrl()}",
                    step3 = if (lastFetchError.isBlank()) "⏳  3. 正在拉取电脑终端会话..." else "✗  3. 连接失败",
                    headline = if (lastFetchError.isBlank()) "正在连接电脑" else "连接电脑超时",
                    detail = lastFetchError,
                    inProgress = lastFetchError.isBlank()
                )
                return true
            }

            ConnectionMode.RELAY -> {
                val st = app.getTsnetStatus()
                val pcLabel = app.getRelayPcName().ifBlank { app.getRelayNodeId().take(12) }
                return when (st.state) {
                    "running" -> {
                        val pill = if (st.rttMs > 0) "中转在线 · ${st.rttMs}ms" else "中转在线"
                        setStatusPill(pill, R.color.status_green)
                        binding.cardAuthBanner.visibility = View.GONE
                        val detailMsg = listOf(lastFetchError, st.lastError)
                            .firstOrNull { it.isNotBlank() }
                            ?: "E2EE 加密目标：$pcLabel"
                        updateConnectingCard(
                            show = !lastLoadedOk,
                            step1 = "✓  1. 已连接零信任公网中转 (WSS 443)",
                            step2 = "✓  2. TLS 1.3 双向证书钉扎隧道就绪 ($pcLabel)",
                            step3 = if (lastFetchError.isBlank()) "⏳  3. 正在拉取电脑终端会话..." else "✗  3. 拉取电脑会话失败",
                            headline = if (lastFetchError.isBlank()) "E2EE 隧道就绪，正在同步会话" else "连接电脑失败",
                            detail = detailMsg,
                            inProgress = lastFetchError.isBlank()
                        )
                        true
                    }
                    "revoked" -> {
                        // Always show top-level revoked alert banner even when cached list is visible!
                        setStatusPill("设备已吊销", R.color.status_red)
                        DiagLogStore.recordFailureSnapshot(this, "relay_device_revoked")
                        binding.cardAuthBanner.visibility = View.VISIBLE
                        binding.tvAuthTitle.text = "此设备已被电脑吊销"
                        binding.tvAuthDesc.text = st.lastError.ifBlank {
                            "该手机证书已从电脑授权列表移除。请在电脑重新运行 wt-mirror pair --relay 获取新配对链接，再点击右侧「连接设置」重新配对。"
                        }
                        binding.btnOpenAuthUrl.isEnabled = false
                        binding.cardConnecting.visibility = View.GONE
                        false
                    }
                    "pc_offline" -> {
                        setStatusPill("电脑离线", R.color.status_amber)
                        binding.cardAuthBanner.visibility = View.GONE
                        updateConnectingCard(
                            show = !lastLoadedOk,
                            step1 = "✓  1. 已连接公网加密中转",
                            step2 = "⏳  2. 目标电脑 ($pcLabel) 当前离线，等待上线...",
                            step3 = "○  3. 电脑上线后将自动建立 E2EE 隧道",
                            headline = "等待目标电脑上线",
                            detail = st.lastError.ifBlank { "请确认电脑已运行 wt-mirror web 且网络畅通" },
                            inProgress = true
                        )
                        false
                    }
                    "error" -> {
                        // WeChat-style calm in-place reconnect: warning amber pill only, no intrusive banner.
                        // Users can tap the status pill anytime to inspect st.lastError and logs.
                        setStatusPill("重连中...", R.color.status_amber)
                        DiagLogStore.recordFailureSnapshot(this, "relay_state_error:${st.lastError}")
                        binding.cardAuthBanner.visibility = View.GONE
                        updateConnectingCard(
                            show = !lastLoadedOk,
                            step1 = "⏳  1. 网络波动，正在自动重连公网中转...",
                            step2 = "○  2. 重建 TLS 1.3 双向钉扎加密隧道",
                            step3 = "○  3. 同步电脑终端会话列表",
                            headline = "连接中（自动重试）",
                            detail = st.lastError.ifBlank { "点击右上角状态胶囊可查看连接详情" },
                            inProgress = true
                        )
                        false
                    }
                    else -> {
                        setStatusPill("中转连接中...", R.color.status_amber)
                        binding.cardAuthBanner.visibility = View.GONE
                        updateConnectingCard(
                            show = !lastLoadedOk,
                            step1 = "⏳  1. 正在连接零信任公网中转...",
                            step2 = "○  2. 建立 TLS 1.3 双向钉扎加密隧道",
                            step3 = "○  3. 拉取电脑终端会话列表",
                            headline = "正在连接电脑 (E2EE)",
                            detail = app.lastPairError.ifBlank { st.lastLog.take(90) },
                            inProgress = true
                        )
                        false
                    }
                }
            }

            ConnectionMode.TSNET -> {
                val st = app.getTsnetStatus()
                currentAuthUrl = st.authUrl
                return when (st.state) {
                    "running" -> {
                        setStatusPill("TS 在线", R.color.status_green)
                        binding.cardAuthBanner.visibility = View.GONE
                        val detailMsg = listOf(lastFetchError, st.lastError)
                            .firstOrNull { it.isNotBlank() }
                            ?: "目标：${app.getTargetAddr()}"
                        updateConnectingCard(
                            show = !lastLoadedOk,
                            step1 = "✓  1. 内置 Tailscale 节点已启动",
                            step2 = "✓  2. 加密隧道已连上 (${st.tailscaleIp.ifBlank { "Tailnet" }})",
                            step3 = if (lastFetchError.isBlank()) "⏳  3. 正在拉取电脑终端会话..." else "✗  3. 拉取电脑会话超时/失败",
                            headline = if (lastFetchError.isBlank()) "隧道就绪，正在同步会话" else "连接电脑失败",
                            detail = detailMsg,
                            inProgress = lastFetchError.isBlank()
                        )
                        true
                    }
                    "needs_login" -> {
                        setStatusPill("需登录 TS", R.color.status_amber)
                        binding.cardAuthBanner.visibility = View.VISIBLE
                        binding.tvAuthTitle.text = "首次使用需登录内置 Tailscale"
                        binding.tvAuthDesc.text = if (st.authUrl.isNotBlank()) {
                            "点击下方按钮在浏览器授权一次，之后自动永久保持连接，无需打开系统 Tailscale 应用。"
                        } else {
                            "正在获取 Tailscale 登录链接，也可以直接点右侧切换公网加密中转或直连模式。"
                        }
                        binding.btnOpenAuthUrl.isEnabled = st.authUrl.isNotBlank()
                        binding.cardConnecting.visibility = View.GONE
                        binding.tvEmptyHint.visibility = View.GONE
                        false
                    }
                    "error" -> {
                        // Calm in-place reconnect on transient Tailscale hiccups; tap pill to view details.
                        setStatusPill("重连中...", R.color.status_amber)
                        DiagLogStore.recordFailureSnapshot(this, "tsnet_state_error:${st.lastError}")
                        binding.cardAuthBanner.visibility = View.GONE
                        updateConnectingCard(
                            show = !lastLoadedOk,
                            step1 = "⏳  1. 网络波动，正在重连内置 Tailscale...",
                            step2 = "○  2. 重建 Tailnet 加密隧道",
                            step3 = "○  3. 同步电脑终端会话列表",
                            headline = "连接中（自动重试）",
                            detail = st.lastError.ifBlank { "点击右上角状态胶囊可查看连接详情" },
                            inProgress = true
                        )
                        false
                    }
                    else -> {
                        setStatusPill("连接中...", R.color.status_amber)
                        binding.cardAuthBanner.visibility = View.GONE
                        updateConnectingCard(
                            show = !lastLoadedOk,
                            step1 = "⏳  1. 正在初始化内置 Tailscale 节点...",
                            step2 = "○  2. 建立 Tailnet 加密隧道",
                            step3 = "○  3. 拉取电脑终端会话列表",
                            headline = "正在连接电脑",
                            detail = st.lastLog.take(90),
                            inProgress = true
                        )
                        false
                    }
                }
            }
        }
    }

    private fun updateConnectingCard(
        show: Boolean,
        step1: String,
        step2: String,
        step3: String,
        headline: String,
        detail: String,
        inProgress: Boolean
    ) {
        if (!show) {
            binding.cardConnecting.visibility = View.GONE
            return
        }
        binding.cardConnecting.visibility = View.VISIBLE
        binding.tvEmptyHint.visibility = View.GONE
        binding.pbConnecting.visibility = if (inProgress) View.VISIBLE else View.GONE
        binding.tvConnHeadline.text = headline
        binding.tvStep1.text = step1
        binding.tvStep2.text = step2
        binding.tvStep3.text = step3

        fun colorForStep(s: String): Int = when {
            s.startsWith("✓") -> R.color.status_green
            s.startsWith("✗") -> R.color.status_red
            s.startsWith("⏳") -> R.color.text_primary
            else -> R.color.text_muted
        }
        binding.tvStep1.setTextColor(ContextCompat.getColor(this, colorForStep(step1)))
        binding.tvStep2.setTextColor(ContextCompat.getColor(this, colorForStep(step2)))
        binding.tvStep3.setTextColor(ContextCompat.getColor(this, colorForStep(step3)))

        if (detail.isNotBlank()) {
            binding.tvConnDetail.visibility = View.VISIBLE
            binding.tvConnDetail.text = detail
        } else {
            binding.tvConnDetail.visibility = View.GONE
        }
    }

    private fun setStatusPill(text: String, colorRes: Int) {
        val color = ContextCompat.getColor(this, colorRes)
        binding.tvTsnetStatus.text = text
        binding.tvTsnetStatus.setTextColor(
            if (colorRes == R.color.status_amber || colorRes == R.color.status_red) {
                color
            } else {
                ContextCompat.getColor(this, R.color.text_primary)
            }
        )
        val dot = binding.viewStatusDot.background as? GradientDrawable
        dot?.setColor(color)
    }

    private fun openAuthInBrowser() {
        val url = currentAuthUrl.trim()
        if (url.isEmpty()) {
            Toast.makeText(this, "登录链接尚未就绪，请稍候", Toast.LENGTH_SHORT).show()
            return
        }
        try {
            startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(url)))
        } catch (t: Throwable) {
            Toast.makeText(this, "打开浏览器失败: ${t.message}", Toast.LENGTH_SHORT).show()
        }
    }

    private fun loadConversations(showErrors: Boolean) {
        if (isFetchingConversations && !showErrors) return
        isFetchingConversations = true
        scope.launch {
            val t0 = System.currentTimeMillis()
            try {
                val payload = withContext(Dispatchers.IO) {
                    AgyChatApp.instance.api.fetchConversations()
                }
                val ms = System.currentTimeMillis() - t0
                if (!lastLoadedOk || lastFetchError.isNotBlank()) {
                    DiagLogStore.log(
                        "API",
                        "fetchConversations OK in ${ms}ms (tabs=${payload.tabs.size}, convs=${payload.conversations.size})"
                    )
                }
                lastLoadedOk = true
                lastFetchError = ""
                ChatSessionStore.cachedConversations = payload
                binding.cardConnecting.visibility = View.GONE
                renderPayload(payload)
                SessionNotifier.onTabsPolled(this@MainActivity, payload.tabs)
                DiagSyncAgent.ensureConnected(AgyChatApp.instance, "conv_loaded")
            } catch (t: Throwable) {
                val ms = System.currentTimeMillis() - t0
                lastFetchError = t.message ?: "连接超时"
                DiagLogStore.log("API", "fetchConversations FAIL in ${ms}ms: ${t.javaClass.simpleName}: $lastFetchError")
                DiagLogStore.recordFailureSnapshot(AgyChatApp.instance, "fetchConversations:$lastFetchError")
                if (showErrors) {
                    Toast.makeText(this@MainActivity, "刷新失败: $lastFetchError", Toast.LENGTH_SHORT).show()
                }
                if (!lastLoadedOk) {
                    refreshStatusUi()
                }
            } finally {
                isFetchingConversations = false
                binding.swipeRefresh.isRefreshing = false
            }
        }
    }

    private fun renderPayload(payload: ConversationsPayload) {
        latestPayload = payload
        val q = searchQuery.lowercase()
        val rows = mutableListOf<ListRow>()
        val chatTabs = payload.tabs.filter { t ->
            t.hasAgy && (q.isEmpty() ||
                t.title.lowercase().contains(q) ||
                t.preview.lowercase().contains(q) ||
                t.provider.lowercase().contains(q) ||
                t.cwd.lowercase().contains(q))
        }
        if (chatTabs.isNotEmpty()) {
            rows.add(ListRow.Header("活跃对话终端（长按可关闭标签）"))
            chatTabs.forEach { rows.add(ListRow.TabRow(it)) }
        }
        val otherTabs = payload.tabs.filter { t ->
            !t.hasAgy && (q.isEmpty() ||
                t.title.lowercase().contains(q) ||
                t.cwd.lowercase().contains(q))
        }
        if (otherTabs.isNotEmpty()) {
            rows.add(ListRow.Header("其他活跃终端（点击直达终端 · 长按可关闭）"))
            otherTabs.forEach { rows.add(ListRow.TabRow(it)) }
        }
        val history = payload.conversations.filter { c ->
            c.boundPid == 0L && (q.isEmpty() ||
                c.title.lowercase().contains(q) ||
                c.provider.lowercase().contains(q) ||
                c.preview.lowercase().contains(q))
        }
        if (history.isNotEmpty()) {
            rows.add(ListRow.Header("历史对话（共 ${history.size} 条 · 可浏览或恢复）"))
            if (q.isNotEmpty()) {
                history.forEach { rows.add(ListRow.HistoryRow(it)) }
            } else {
                history.take(visibleHistoryLimit).forEach { rows.add(ListRow.HistoryRow(it)) }
                val remaining = history.size - visibleHistoryLimit
                if (remaining > 0) {
                    rows.add(ListRow.LoadMoreHistory(remaining))
                }
            }
        }
        adapter.submit(rows)
        binding.tvEmptyHint.visibility = if (rows.isEmpty()) View.VISIBLE else View.GONE
        if (rows.isEmpty()) {
            binding.tvEmptyHint.text = if (q.isNotEmpty()) "未找到包含「$searchQuery」的会话" else "暂无终端会话，点击右上角 + 新建开始"
        }
    }

    private fun showNewChatDialog() {
        val app = AgyChatApp.instance
        val dp = resources.displayMetrics.density
        val (sheet, root) = ThemeHelper.createStyledSheet(this)
        root.addView(ThemeHelper.createSheetHeader(this, "新建对话", "选择预设或输入任意终端命令启动新会话"))

        val box = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(0, (4 * dp).toInt(), 0, (4 * dp).toInt())
        }

        box.addView(ThemeHelper.createFieldLabel(this, "快捷命令预设（点击快速填充）"))

        val presets = listOf(
            "agy" to "agy",
            "claude" to "claude",
            "codex" to "codex",
            "pi" to "pi",
            "pwsh" to "pwsh"
        )
        val presetScroll = android.widget.HorizontalScrollView(this).apply {
            isHorizontalScrollBarEnabled = false
        }
        val presetRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            setPadding(0, (4 * dp).toInt(), 0, (8 * dp).toInt())
        }
        presetScroll.addView(presetRow)

        val etCommand = ThemeHelper.createStyledEditText(this, "启动命令，例如 claude / codex / pi / agy", app.getLaunchCommand())
        val etArgs = ThemeHelper.createStyledEditText(this, "附加参数（可选），例如 --model <model-name>", app.getLaunchArgs())
        val etCwd = ThemeHelper.createStyledEditText(this, "工作目录（留空使用电脑默认目录）", app.getLaunchCwd())

        val tvPreview = TextView(this).apply {
            textSize = 12f
            setTextColor(ContextCompat.getColor(this@MainActivity, R.color.accent_blue))
            setBackgroundResource(R.drawable.bg_tool_card)
            setPadding((12 * dp).toInt(), (9 * dp).toInt(), (12 * dp).toInt(), (9 * dp).toInt())
        }

        fun updatePreview() {
            val c = etCommand.text.toString().trim().ifEmpty { AgyChatApp.DEFAULT_LAUNCH_CMD }
            val a = etArgs.text.toString().trim()
            val full = if (a.isEmpty()) c else "$c $a"
            tvPreview.text = "将在新终端执行：$full"
        }

        val chipViews = mutableListOf<Pair<TextView, String>>()
        fun refreshChips() {
            val cur = etCommand.text.toString().trim()
            for ((tv, cmdVal) in chipViews) {
                val selected = cur == cmdVal
                tv.setBackgroundResource(if (selected) R.drawable.bg_option_selected else R.drawable.bg_option_normal)
                tv.setTextColor(
                    ContextCompat.getColor(
                        this,
                        if (selected) R.color.accent_blue else R.color.text_secondary
                    )
                )
            }
        }

        for ((label, cmdVal) in presets) {
            val chip = TextView(this).apply {
                text = label
                textSize = 12.5f
                setPadding((12 * dp).toInt(), (7 * dp).toInt(), (12 * dp).toInt(), (7 * dp).toInt())
                isClickable = true
                isFocusable = true
                setOnClickListener {
                    etCommand.setText(cmdVal)
                    etCommand.setSelection(cmdVal.length)
                    refreshChips()
                    updatePreview()
                }
            }
            chipViews.add(chip to cmdVal)
            presetRow.addView(
                chip,
                LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.WRAP_CONTENT,
                    ViewGroup.LayoutParams.WRAP_CONTENT
                ).apply { marginEnd = (8 * dp).toInt() }
            )
        }
        box.addView(presetScroll)

        val watcher = object : TextWatcher {
            override fun beforeTextChanged(s: CharSequence?, start: Int, count: Int, after: Int) = Unit
            override fun onTextChanged(s: CharSequence?, start: Int, before: Int, count: Int) = Unit
            override fun afterTextChanged(s: Editable?) {
                refreshChips()
                updatePreview()
            }
        }
        etCommand.addTextChangedListener(watcher)
        etArgs.addTextChangedListener(watcher)
        refreshChips()
        updatePreview()

        box.addView(ThemeHelper.createFieldLabel(this, "启动命令（同时作为恢复历史对话的默认命令）"))
        box.addView(etCommand)
        box.addView(ThemeHelper.createFieldLabel(this, "附加参数（可选）"))
        box.addView(etArgs)
        box.addView(ThemeHelper.createFieldLabel(this, "工作目录"))
        box.addView(etCwd)
        box.addView(
            tvPreview,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                topMargin = (12 * dp).toInt()
            }
        )

        val scroll = ScrollView(this).apply {
            isVerticalScrollBarEnabled = false
            addView(box)
        }
        root.addView(scroll, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, 0, 1f))

        val actions = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            setPadding(0, (14 * dp).toInt(), 0, 0)
        }
        val btnCancel = com.google.android.material.button.MaterialButton(
            this, null, com.google.android.material.R.attr.materialButtonOutlinedStyle
        ).apply {
            text = "取消"
            textSize = 13.5f
            setOnClickListener {
                hideKeyboard(root)
                sheet.dismiss()
            }
        }
        val btnCreate = com.google.android.material.button.MaterialButton(this).apply {
            text = "创建并进入"
            textSize = 13.5f
            setOnClickListener {
                hideKeyboard(root)
                val cmd = etCommand.text.toString().trim().ifEmpty { AgyChatApp.DEFAULT_LAUNCH_CMD }
                val args = etArgs.text.toString().trim()
                val cwd = etCwd.text.toString().trim().ifEmpty { AgyChatApp.DEFAULT_LAUNCH_CWD }
                app.saveLaunchDefaults(cmd, args, cwd)
                sheet.dismiss()
                scope.launch {
                    try {
                        val pid = withContext(Dispatchers.IO) {
                            AgyChatApp.instance.api.createNewSession(cwd, cmd, args)
                        }
                        Toast.makeText(this@MainActivity, "已创建终端标签 PID=$pid", Toast.LENGTH_SHORT).show()
                        delay(1200)
                        loadConversations(showErrors = false)
                        val lowCmd = cmd.lowercase()
                        val isPlainShell = lowCmd == "pwsh" || lowCmd == "pwsh.exe" || lowCmd == "powershell" || lowCmd == "cmd" || lowCmd == "bash"
                        val intent = if (!isPlainShell) {
                            Intent(this@MainActivity, ChatActivity::class.java).apply {
                                putExtra(ChatActivity.EXTRA_WT_PID, pid)
                                putExtra(ChatActivity.EXTRA_TITLE, "$cmd ($cwd)")
                                putExtra(ChatActivity.EXTRA_CWD, cwd)
                            }
                        } else {
                            Intent(this@MainActivity, TerminalActivity::class.java).apply {
                                putExtra(TerminalActivity.EXTRA_WT_PID, pid)
                                putExtra(TerminalActivity.EXTRA_TITLE, "$cmd ($cwd)")
                            }
                        }
                        startActivity(intent)
                    } catch (t: Throwable) {
                        Toast.makeText(this@MainActivity, "创建失败: ${t.message}", Toast.LENGTH_LONG).show()
                    }
                }
            }
        }
        actions.addView(btnCancel, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f).apply { marginEnd = (10 * dp).toInt() })
        actions.addView(btnCreate, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1.6f))
        root.addView(actions)

        sheet.setContentView(root)
        sheet.setOnDismissListener { hideKeyboard(root) }
        sheet.show()
    }

    private fun hideKeyboard(view: View? = currentFocus ?: window.decorView) {
        val imm = getSystemService(Context.INPUT_METHOD_SERVICE) as? InputMethodManager ?: return
        val token = view?.windowToken ?: window.decorView.windowToken
        imm.hideSoftInputFromWindow(token, 0)
    }

    private fun showConnectionDialog() {
        val app = AgyChatApp.instance
        val st = app.getTsnetStatus()
        val curMode = app.getConnectionMode()
        val dp = resources.displayMetrics.density

        val (sheet, root) = ThemeHelper.createStyledSheet(this)
        root.addView(ThemeHelper.createSheetHeader(this, "连接与外观设置", appVersionFull))

        val box = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(0, (2 * dp).toInt(), 0, (4 * dp).toInt())
        }

        // Status summary card
        val tvState = TextView(this).apply {
            text = buildString {
                append("当前模式：${curMode.displayName}  ·  状态：${st.state}")
                if (st.rttMs > 0) append(" (${st.rttMs}ms)")
                append("\n")
                if (curMode == ConnectionMode.RELAY) {
                    if (app.getRelayPcName().isNotBlank()) append("已配对电脑：${app.getRelayPcName()}")
                    if (app.getRelayDeviceId().isNotBlank()) append("  (${app.getRelayDeviceId()})")
                    if (app.getRelayPcName().isNotBlank() || app.getRelayDeviceId().isNotBlank()) append("\n")
                    if (st.deviceFp.length >= 16) append("手机指纹：${st.deviceFp.take(10)}...${st.deviceFp.takeLast(6)}\n")
                } else if (st.tailscaleIp.isNotBlank()) {
                    append("Tailscale IP：${st.tailscaleIp}\n")
                }
                if (st.proxyPort > 0) append("本地鉴权代理：127.0.0.1:${st.proxyPort}\n")
                if (st.lastError.isNotBlank()) append("最近错误：${st.lastError}\n")
            }.trim()
            setTextColor(ContextCompat.getColor(this@MainActivity, R.color.text_secondary))
            textSize = 12f
            setLineSpacing(0f, 1.25f)
            setBackgroundResource(R.drawable.bg_tool_card)
            setPadding((12 * dp).toInt(), (10 * dp).toInt(), (12 * dp).toInt(), (10 * dp).toInt())
        }
        box.addView(tvState)

        // Quick actions row: Paste Pair URI + Diagnostic Log
        val quickRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            setPadding(0, (10 * dp).toInt(), 0, (4 * dp).toInt())
        }
        var selectedMode = curMode

        val relayGroup = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        val etRelayUrl = ThemeHelper.createStyledEditText(this, "中转地址 (wss://relay.example.com/v1)", app.getRelayUrl())
        val etRelayNode = ThemeHelper.createStyledEditText(this, "电脑节点 ID (32位 hex)", app.getRelayNodeId())
        val etRelayPcFp = ThemeHelper.createStyledEditText(this, "电脑公钥指纹 pc_fp (64位 hex)", app.getRelayPcFp())
        val etRelayToken = ThemeHelper.createStyledEditText(this, "中转访问令牌（留空保持已保存令牌）").apply {
            inputType = android.text.InputType.TYPE_CLASS_TEXT or android.text.InputType.TYPE_TEXT_VARIATION_PASSWORD
        }
        relayGroup.addView(ThemeHelper.createFieldLabel(this, "公网中转地址 (wss://)"))
        relayGroup.addView(etRelayUrl)
        relayGroup.addView(ThemeHelper.createFieldLabel(this, "电脑节点 ID"))
        relayGroup.addView(etRelayNode)
        relayGroup.addView(ThemeHelper.createFieldLabel(this, "电脑证书指纹 (pc_fp)"))
        relayGroup.addView(etRelayPcFp)
        relayGroup.addView(ThemeHelper.createFieldLabel(this, "中转访问令牌（可选）"))
        relayGroup.addView(etRelayToken)

        val tsGroup = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        val etTargetAddr = ThemeHelper.createStyledEditText(this, "例如 http://100.x.y.z:7681 或 https://...", app.getTargetAddr())
        val etTargetHost = ThemeHelper.createStyledEditText(this, "可选 HTTPS Host 域名 (HTTP 模式留空)", app.getTargetHost())
        val etAuthKey = ThemeHelper.createStyledEditText(this, "可选：Tailscale AuthKey (tskey-auth-...)").apply {
            inputType = android.text.InputType.TYPE_CLASS_TEXT or android.text.InputType.TYPE_TEXT_VARIATION_PASSWORD
        }
        tsGroup.addView(ThemeHelper.createFieldLabel(this, "目标电脑地址"))
        tsGroup.addView(etTargetAddr)
        tsGroup.addView(ThemeHelper.createFieldLabel(this, "HTTPS Host 域名（可选）"))
        tsGroup.addView(etTargetHost)
        tsGroup.addView(ThemeHelper.createFieldLabel(this, "Tailscale AuthKey（可选）"))
        tsGroup.addView(etAuthKey)

        val directGroup = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        val etDirectUrl = ThemeHelper.createStyledEditText(this, "例如 https://term.example.com 或 http://100.x.y.z:7681", app.getDirectBaseUrl())
        directGroup.addView(ThemeHelper.createFieldLabel(this, "直连服务地址"))
        directGroup.addView(etDirectUrl)

        val etDefaultCmd = ThemeHelper.createStyledEditText(this, "例如 claude / codex / pi / agy", app.getLaunchCommand())
        val etUpdateProxy = ThemeHelper.createStyledEditText(
            this,
            "默认 ${AppUpdateManager.DEFAULT_CF_PROXY}（失败自动降级公共代理与 GitHub）",
            AppUpdateManager.getPrimaryProxy(this)
        )

        // Modern 3-mode selector cards
        val modeOptions = listOf(
            Triple(ConnectionMode.RELAY, "公网加密中转", "零信任 E2EE · 免 Tailscale"),
            Triple(ConnectionMode.TSNET, "内置 Tailscale", "免开系统 VPN"),
            Triple(ConnectionMode.DIRECT, "直连模式", "局域网 / 自定义地址")
        )
        val modeCards = mutableListOf<Triple<ConnectionMode, LinearLayout, TextView>>()

        fun updateModeUi() {
            for ((m, card, titleTv) in modeCards) {
                val active = m == selectedMode
                card.setBackgroundResource(if (active) R.drawable.bg_option_selected else R.drawable.bg_option_normal)
                titleTv.setTextColor(
                    ContextCompat.getColor(
                        this,
                        if (active) R.color.accent_blue else R.color.text_primary
                    )
                )
            }
            relayGroup.visibility = if (selectedMode == ConnectionMode.RELAY) View.VISIBLE else View.GONE
            tsGroup.visibility = if (selectedMode == ConnectionMode.TSNET) View.VISIBLE else View.GONE
            directGroup.visibility = if (selectedMode == ConnectionMode.DIRECT) View.VISIBLE else View.GONE
        }

        val btnScanQr = com.google.android.material.button.MaterialButton(this).apply {
            text = "扫码配对"
            textSize = 12.5f
            setOnClickListener {
                sheet.dismiss()
                launchQrScanner()
            }
        }
        val btnPastePair = com.google.android.material.button.MaterialButton(
            this, null, com.google.android.material.R.attr.materialButtonOutlinedStyle
        ).apply {
            text = "粘贴链接"
            textSize = 12.5f
            setOnClickListener {
                val cm = getSystemService(Context.CLIPBOARD_SERVICE) as? android.content.ClipboardManager
                val clip = cm?.primaryClip?.getItemAt(0)?.coerceToText(this@MainActivity)?.toString().orEmpty()
                val parsed = app.parsePairUri(clip)
                if (parsed == null) {
                    Toast.makeText(
                        this@MainActivity,
                        "剪贴板未检测到有效配对链接（请在电脑运行 wt-mirror pair --relay 或 pair）",
                        Toast.LENGTH_LONG
                    ).show()
                    return@setOnClickListener
                }
                if (parsed.mode == ConnectionMode.RELAY && parsed.pairCode.isNotEmpty()) {
                    sheet.dismiss()
                    showConfirmPairDialog(parsed)
                    return@setOnClickListener
                }
                selectedMode = parsed.mode
                when (parsed.mode) {
                    ConnectionMode.RELAY -> {
                        etRelayUrl.setText(parsed.relayUrl)
                        etRelayNode.setText(parsed.nodeId)
                        etRelayPcFp.setText(parsed.pcFp)
                        if (parsed.relayToken.isNotBlank()) etRelayToken.setText(parsed.relayToken)
                    }
                    ConnectionMode.TSNET -> {
                        etTargetAddr.setText(parsed.targetAddr)
                        etTargetHost.setText(parsed.targetHost)
                        etDirectUrl.setText(parsed.directUrl)
                    }
                    ConnectionMode.DIRECT -> {
                        etDirectUrl.setText(parsed.directUrl)
                    }
                }
                updateModeUi()
                Toast.makeText(this@MainActivity, "已填充配对信息，点「保存并重连」生效", Toast.LENGTH_SHORT).show()
            }
        }
        quickRow.addView(btnScanQr, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f).apply { marginEnd = (8 * dp).toInt() })
        quickRow.addView(btnPastePair, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f))
        box.addView(quickRow)

        val quickRow2 = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            setPadding(0, (4 * dp).toInt(), 0, (4 * dp).toInt())
        }
        val btnCheckUpdate = com.google.android.material.button.MaterialButton(
            this, null, com.google.android.material.R.attr.materialButtonOutlinedStyle
        ).apply {
            text = "检查更新"
            textSize = 12.5f
            setOnClickListener {
                sheet.dismiss()
                AppUpdateManager.checkAndPromptIfNeeded(this@MainActivity, scope, manual = true)
            }
        }
        val btnDiagLog = com.google.android.material.button.MaterialButton(
            this, null, com.google.android.material.R.attr.materialButtonOutlinedStyle
        ).apply {
            text = "诊断日志"
            textSize = 12.5f
            setOnClickListener {
                sheet.dismiss()
                startActivity(Intent(this@MainActivity, DiagLogActivity::class.java))
            }
        }
        quickRow2.addView(btnCheckUpdate, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f).apply { marginEnd = (8 * dp).toInt() })
        quickRow2.addView(btnDiagLog, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f))
        box.addView(quickRow2)

        // Theme selector
        box.addView(ThemeHelper.createFieldLabel(this, "外观主题"))
        box.addView(ThemeHelper.createThemeSelectorRow(this, app.prefs) {
            sheet.dismiss()
        })

        // Mode selector
        box.addView(ThemeHelper.createFieldLabel(this, "连接方式"))
        val modeRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            setPadding(0, (4 * dp).toInt(), 0, (4 * dp).toInt())
        }
        modeOptions.forEachIndexed { idx, (mode, title, sub) ->
            val tvTitle = TextView(this).apply {
                text = title
                textSize = 12.5f
                setTypeface(typeface, android.graphics.Typeface.BOLD)
                maxLines = 1
            }
            val tvSub = TextView(this).apply {
                text = sub
                textSize = 10f
                setTextColor(ContextCompat.getColor(this@MainActivity, R.color.text_muted))
                maxLines = 2
                setPadding(0, (2 * dp).toInt(), 0, 0)
            }
            val card = LinearLayout(this).apply {
                orientation = LinearLayout.VERTICAL
                setPadding((9 * dp).toInt(), (9 * dp).toInt(), (9 * dp).toInt(), (9 * dp).toInt())
                isClickable = true
                isFocusable = true
                addView(tvTitle)
                addView(tvSub)
                setOnClickListener {
                    selectedMode = mode
                    updateModeUi()
                }
            }
            modeCards.add(Triple(mode, card, tvTitle))
            modeRow.addView(
                card,
                LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.MATCH_PARENT, 1f).apply {
                    if (idx > 0) marginStart = (7 * dp).toInt()
                }
            )
        }
        box.addView(modeRow)
        updateModeUi()

        box.addView(relayGroup)
        box.addView(tsGroup)
        box.addView(directGroup)
        box.addView(ThemeHelper.createFieldLabel(this, "默认启动 / 恢复命令"))
        box.addView(etDefaultCmd)
        box.addView(ThemeHelper.createFieldLabel(this, "自升级 GitHub 加速代理（失败自动降级公共代理/直连）"))
        box.addView(etUpdateProxy)

        val scroll = ScrollView(this).apply {
            isVerticalScrollBarEnabled = false
            addView(box)
        }
        val maxScrollH = (resources.displayMetrics.heightPixels * 0.62f).toInt()
        root.addView(scroll, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
        scroll.post {
            if (scroll.height > maxScrollH) {
                scroll.layoutParams = scroll.layoutParams.apply { height = maxScrollH }
            }
        }

        // Bottom actions
        val bottomBar = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = android.view.Gravity.CENTER_VERTICAL
            setPadding(0, (12 * dp).toInt(), 0, 0)
        }
        val btnReset = com.google.android.material.button.MaterialButton(
            this, null, com.google.android.material.R.attr.borderlessButtonStyle
        ).apply {
            text = if (curMode == ConnectionMode.RELAY) "重置密钥" else "注销 TS"
            textSize = 12.5f
            setTextColor(ContextCompat.getColor(this@MainActivity, R.color.status_red))
            setOnClickListener {
                hideKeyboard(root)
                sheet.dismiss()
                lastLoadedOk = false
                if (curMode == ConnectionMode.RELAY) {
                    app.resetRelayIdentityAsync()
                    Toast.makeText(this@MainActivity, "已重置手机设备密钥，请重新粘贴配对链接", Toast.LENGTH_LONG).show()
                } else {
                    app.logoutAndRestartTsnetAsync()
                    Toast.makeText(this@MainActivity, "正在后台注销并重新获取 Tailscale 登录链接...", Toast.LENGTH_SHORT).show()
                }
                refreshStatusUi()
            }
        }
        val btnSave = com.google.android.material.button.MaterialButton(this).apply {
            text = "保存并重连"
            textSize = 13.5f
            setOnClickListener {
                hideKeyboard(root)
                val relayUrl = etRelayUrl.text.toString().trim()
                if (selectedMode == ConnectionMode.RELAY && relayUrl.isNotBlank() && !relayUrl.startsWith("wss://", ignoreCase = true)) {
                    Toast.makeText(this@MainActivity, "中转地址必须使用 wss:// 加密协议", Toast.LENGTH_LONG).show()
                    return@setOnClickListener
                }
                val targetAddr = etTargetAddr.text.toString().trim()
                val targetHost = etTargetHost.text.toString().trim()
                val directUrl = etDirectUrl.text.toString().trim()
                val authKey = etAuthKey.text.toString().trim()
                val relayNode = etRelayNode.text.toString().trim()
                val relayFp = etRelayPcFp.text.toString().trim()
                val relayTokInput = etRelayToken.text.toString().trim()
                val updateProxyInput = etUpdateProxy.text.toString().trim()
                if (!AppUpdateManager.isValidCustomProxy(updateProxyInput)) {
                    Toast.makeText(this@MainActivity, "自升级加速代理仅支持合法的 https:// 地址（留空使用默认代理）", Toast.LENGTH_LONG).show()
                    return@setOnClickListener
                }
                val defaultCmd = etDefaultCmd.text.toString().trim()
                app.saveLaunchDefaults(defaultCmd, app.getLaunchArgs(), app.getLaunchCwd())
                AppUpdateManager.setPrimaryProxy(this@MainActivity, updateProxyInput)
                sheet.dismiss()
                lastLoadedOk = false
                lastFetchError = ""
                app.saveConnectionSettingsAsync(
                    mode = selectedMode,
                    targetAddr = targetAddr,
                    targetHost = targetHost,
                    directUrl = directUrl,
                    authKey = authKey,
                    relayUrl = relayUrl,
                    relayNodeId = relayNode,
                    relayPcFp = relayFp,
                    relayToken = if (relayTokInput.isNotEmpty()) relayTokInput else null
                )
                Toast.makeText(this@MainActivity, "已保存（${selectedMode.displayName}），正在后台连接...", Toast.LENGTH_SHORT).show()
                refreshStatusUi()
            }
        }
        bottomBar.addView(btnReset)
        bottomBar.addView(View(this), LinearLayout.LayoutParams(0, 1, 1f))
        bottomBar.addView(btnSave, LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT))
        root.addView(bottomBar)

        sheet.setContentView(root)
        sheet.setOnDismissListener { hideKeyboard(root) }
        sheet.show()
    }
}

sealed class ListRow {
    data class Header(val title: String) : ListRow()
    data class TabRow(val tab: AgyTabSummary) : ListRow()
    data class HistoryRow(val conv: AgyConversationSummary) : ListRow()
    data class LoadMoreHistory(val remaining: Int) : ListRow()
}

class ConversationListAdapter(
    private val onClick: (ListRow) -> Unit,
    private val onLongClick: (ListRow) -> Unit
) : RecyclerView.Adapter<RecyclerView.ViewHolder>() {

    private var rows: List<ListRow> = emptyList()

    fun submit(newRows: List<ListRow>) {
        rows = newRows
        notifyDataSetChanged()
    }

    override fun getItemViewType(position: Int): Int = when (rows[position]) {
        is ListRow.Header -> 0
        is ListRow.LoadMoreHistory -> 2
        else -> 1
    }

    override fun onCreateViewHolder(parent: ViewGroup, viewType: Int): RecyclerView.ViewHolder {
        val inf = LayoutInflater.from(parent.context)
        return when (viewType) {
            0 -> {
                val v = inf.inflate(R.layout.item_section_header, parent, false) as TextView
                HeaderVH(v)
            }
            2 -> {
                val ctx = parent.context
                val dp = ctx.resources.displayMetrics.density
                val box = LinearLayout(ctx).apply {
                    layoutParams = RecyclerView.LayoutParams(
                        ViewGroup.LayoutParams.MATCH_PARENT,
                        ViewGroup.LayoutParams.WRAP_CONTENT
                    )
                    gravity = android.view.Gravity.CENTER
                    setPadding((16 * dp).toInt(), (10 * dp).toInt(), (16 * dp).toInt(), (14 * dp).toInt())
                }
                val btn = TextView(ctx).apply {
                    textSize = 13f
                    setTextColor(ContextCompat.getColor(ctx, R.color.accent_blue))
                    setBackgroundResource(R.drawable.bg_pill)
                    setPadding((18 * dp).toInt(), (9 * dp).toInt(), (18 * dp).toInt(), (9 * dp).toInt())
                    isClickable = true
                    isFocusable = true
                }
                box.addView(btn)
                LoadMoreVH(box, btn)
            }
            else -> {
                val b = ItemConversationBinding.inflate(inf, parent, false)
                ItemVH(b)
            }
        }
    }

    override fun getItemCount(): Int = rows.size

    override fun onBindViewHolder(holder: RecyclerView.ViewHolder, position: Int) {
        when (val row = rows[position]) {
            is ListRow.Header -> (holder as HeaderVH).tv.text = row.title
            is ListRow.TabRow -> (holder as ItemVH).bindTab(row.tab, { onClick(row) }, { onLongClick(row) })
            is ListRow.HistoryRow -> (holder as ItemVH).bindHistory(row.conv) { onClick(row) }
            is ListRow.LoadMoreHistory -> {
                val vh = holder as LoadMoreVH
                vh.btn.text = "加载更多历史对话（还有 ${row.remaining} 条） ▾"
                vh.btn.setOnClickListener { onClick(row) }
            }
        }
    }

    class HeaderVH(val tv: TextView) : RecyclerView.ViewHolder(tv)
    class LoadMoreVH(view: View, val btn: TextView) : RecyclerView.ViewHolder(view)

    class ItemVH(private val b: ItemConversationBinding) : RecyclerView.ViewHolder(b.root) {
        private fun formatTitleWithProvider(provider: String, rawTitle: String): CharSequence {
            val (tag, colorHex) = when (provider.lowercase()) {
                "claude" -> "[Claude] " to "#D97706"
                "codex" -> "[Codex] " to "#16A34A"
                "pi" -> "[pi] " to "#7C3AED"
                "agy" -> "[Agy] " to "#0284C7"
                else -> return rawTitle
            }
            val sb = SpannableStringBuilder(tag)
            sb.setSpan(ForegroundColorSpan(Color.parseColor(colorHex)), 0, tag.length, Spannable.SPAN_EXCLUSIVE_EXCLUSIVE)
            sb.append(rawTitle)
            return sb
        }

        fun bindTab(tab: AgyTabSummary, click: () -> Unit, longClick: () -> Unit) {
            val baseTitle = tab.title.ifBlank { "终端会话 (PID ${tab.wtPid})" }
            b.tvTitle.text = if (tab.hasAgy) formatTitleWithProvider(tab.provider, baseTitle) else baseTitle
            val draft = if (tab.hasAgy) ChatSessionStore.getDraftFor(tab.conversationId, tab.wtPid).trim() else ""
            if (draft.isNotEmpty()) {
                val sb = SpannableStringBuilder("[草稿] ")
                sb.setSpan(ForegroundColorSpan(Color.parseColor("#F87171")), 0, 4, Spannable.SPAN_EXCLUSIVE_EXCLUSIVE)
                sb.append(draft.replace('\n', ' '))
                b.tvPreview.text = sb
            } else if (!tab.hasAgy) {
                b.tvPreview.text = "点击直接进入应用内实时终端..."
            } else {
                b.tvPreview.text = tab.preview.ifBlank { "点击进入实时对话..." }
            }
            val rel = formatRelativeTime(tab.updatedAt)
            b.tvMeta.text = buildString {
                if (rel.isNotBlank()) append("$rel · ")
                append(tab.cwd.ifBlank { "PID ${tab.wtPid}" })
            }
            val (badgeText, colorRes, bold) = when {
                !tab.hasAgy -> Triple(">_ 终端", R.color.text_secondary, false)
                tab.runState == "needs_review" -> Triple("✋ 待审核", R.color.status_amber, true)
                tab.runState == "error" -> Triple("⚠ 出错", R.color.status_red, true)
                tab.runState == "running" -> Triple("⟳ 运行中", R.color.accent_blue, true)
                else -> Triple("✓ 空闲", R.color.status_green, false)
            }
            b.tvBadge.text = badgeText
            b.tvBadge.setTypeface(null, if (bold) android.graphics.Typeface.BOLD else android.graphics.Typeface.NORMAL)
            val color = ContextCompat.getColor(b.root.context, colorRes)
            b.tvBadge.setTextColor(color)
            (b.viewDot.background as? GradientDrawable)?.setColor(color)
            b.root.setOnClickListener { click() }
            b.root.setOnLongClickListener {
                longClick()
                true
            }
        }

        fun bindHistory(conv: AgyConversationSummary, click: () -> Unit) {
            val baseTitle = conv.title.ifBlank { conv.conversationId.substringAfter(':').take(8) }
            b.tvTitle.text = formatTitleWithProvider(conv.provider, baseTitle)
            val draft = ChatSessionStore.getDraftFor(conv.conversationId, conv.boundPid).trim()
            if (draft.isNotEmpty()) {
                val sb = SpannableStringBuilder("[草稿] ")
                sb.setSpan(ForegroundColorSpan(Color.parseColor("#F87171")), 0, 4, Spannable.SPAN_EXCLUSIVE_EXCLUSIVE)
                sb.append(draft.replace('\n', ' '))
                b.tvPreview.text = sb
            } else {
                b.tvPreview.text = conv.preview.ifBlank { "${conv.messageCount} 条记录" }
            }
            val rel = formatRelativeTime(conv.updatedAt)
            b.tvMeta.text = "${conv.messageCount} 条记录 · ${rel.ifBlank { conv.updatedAt.take(16).replace('T', ' ') }}"
            b.tvBadge.text = "历史"
            val color = ContextCompat.getColor(b.root.context, R.color.text_muted)
            b.tvBadge.setTextColor(color)
            (b.viewDot.background as? GradientDrawable)?.setColor(color)
            b.root.setOnClickListener { click() }
            b.root.setOnLongClickListener(null)
        }
    }
}

fun formatRelativeTime(isoUtc: String): String {
    if (isoUtc.isBlank()) return ""
    return try {
        val sdf = java.text.SimpleDateFormat("yyyy-MM-dd'T'HH:mm:ss", java.util.Locale.US).apply {
            timeZone = java.util.TimeZone.getTimeZone("UTC")
        }
        val ts = sdf.parse(isoUtc.take(19))?.time ?: return ""
        val diffSec = ((System.currentTimeMillis() - ts) / 1000L).coerceAtLeast(0L)
        when {
            diffSec < 60 -> "刚刚"
            diffSec < 3600 -> "${diffSec / 60} 分钟前"
            diffSec < 86400 -> "${diffSec / 3600} 小时前"
            diffSec < 172800 -> {
                val hm = java.text.SimpleDateFormat("HH:mm", java.util.Locale.US).format(java.util.Date(ts))
                "昨天 $hm"
            }
            else -> java.text.SimpleDateFormat("MM-dd HH:mm", java.util.Locale.US).format(java.util.Date(ts))
        }
    } catch (_: Throwable) {
        ""
    }
}
