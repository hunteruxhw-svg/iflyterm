package io.qzz.ifly.agychat

import android.annotation.SuppressLint
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.graphics.Color
import android.graphics.Rect
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.util.Base64
import android.view.Gravity
import android.view.HapticFeedbackConstants
import android.view.View
import android.view.ViewGroup
import android.view.ViewTreeObserver
import android.webkit.CookieManager
import android.webkit.JsResult
import android.webkit.WebChromeClient
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebSettings
import android.webkit.WebStorage
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.LinearLayout
import android.widget.TextView
import android.widget.Toast
import androidx.appcompat.app.AppCompatActivity
import androidx.core.content.ContextCompat
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsAnimationCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import io.qzz.ifly.agychat.databinding.ActivityTerminalBinding
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

/**
 * In-app raw Windows Terminal WebView powered by the embedded tsnet local proxy
 * (no external system Tailscale VPN required).
 */
class TerminalActivity : AppCompatActivity() {
    companion object {
        const val EXTRA_HOST_ID = "host_id"
        const val EXTRA_WT_PID = "wt_pid"
        const val EXTRA_TITLE = "title"
        private const val PREF_SHORTCUT_BAR_VISIBLE = "term_shortcut_bar_visible"
        private const val MAX_PASTE_CHARS = 65536
        @Volatile
        private var lastLoadedOriginKey: String = ""
    }

    private lateinit var binding: ActivityTerminalBinding
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main)
    private var boundHostId: String = ""
    private var boundEpoch: Long = 0L
    private var wtPid: Long = 0L
    private var targetBaseUrl: String = ""
    private var lastNavBottom = 0
    private var lastImeBottom = 0
    private var lastAppliedBottom = 0
    private var imeAnimationRunning = false
    private var webViewDestroyed = false
    private var hasPausedOnce = false
    private var globalLayoutListener: ViewTreeObserver.OnGlobalLayoutListener? = null
    private val imeSettledRunnable = Runnable { notifyWebImeSettled() }

    private val hostSwitchListener = object : HostSwitchListener {
        override fun onHostSwitched(newHostId: String, newEpoch: Long) {
            if (!isFinishing && !isDestroyed) {
                finish()
            }
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val app = AgyChatApp.instance
        boundHostId = intent.getStringExtra(EXTRA_HOST_ID).orEmpty().ifBlank { app.getActiveHostId() }
        boundEpoch = app.currentHostEpoch()
        if (boundHostId.isNotBlank() && boundHostId != app.getActiveHostId()) {
            finish()
            return
        }

        WindowCompat.setDecorFitsSystemWindows(window, false)
        ThemeHelper.applySystemBars(this)
        binding = ActivityTerminalBinding.inflate(layoutInflater)
        setContentView(binding.root)

        setupInsetsAndImeLifting()

        wtPid = intent.getLongExtra(EXTRA_WT_PID, 0L)
        val title = intent.getStringExtra(EXTRA_TITLE).orEmpty().ifBlank { "原始终端视图" }
        binding.tvTermTitle.text = title
        binding.btnTermBack.setOnClickListener { finish() }
        binding.btnTermReload.setOnClickListener {
            AgyChatApp.instance.pokeNetworkAsync()
            loadTerminalPage()
        }
        binding.btnTermMore.setOnClickListener { showTerminalMoreMenu() }
        setupShortcutKeyBar()

        app.addHostSwitchListener(hostSwitchListener)
        configureWebView()
        loadTerminalPage()
    }

    override fun onStart() {
        super.onStart()
        val app = AgyChatApp.instance
        if (app.getActiveHostId() != boundHostId || app.currentHostEpoch() != boundEpoch) {
            finish()
        }
    }

    override fun onResume() {
        super.onResume()
        if (hasPausedOnce) {
            AgyChatApp.instance.pokeNetworkAsync()
        }
        binding.webViewTerminal.onResume()
    }

    override fun onPause() {
        hasPausedOnce = true
        binding.webViewTerminal.onPause()
        super.onPause()
    }

    override fun onDestroy() {
        AgyChatApp.instance.removeHostSwitchListener(hostSwitchListener)
        scope.cancel()
        if (!::binding.isInitialized) {
            super.onDestroy()
            return
        }
        globalLayoutListener?.let {
            binding.rootTerminal.viewTreeObserver.removeOnGlobalLayoutListener(it)
        }
        ViewCompat.setOnApplyWindowInsetsListener(binding.rootTerminal, null)
        ViewCompat.setWindowInsetsAnimationCallback(binding.rootTerminal, null)
        binding.webViewTerminal.removeCallbacks(imeSettledRunnable)
        try {
            binding.webViewTerminal.evaluateJavascript(
                "window.wtMirrorRelease && window.wtMirrorRelease();",
                null
            )
        } catch (_: Throwable) {
        }
        webViewDestroyed = true
        binding.webViewTerminal.stopLoading()
        binding.webViewTerminal.removeAllViews()
        binding.webViewTerminal.destroy()
        super.onDestroy()
    }

    private fun showTerminalMoreMenu() {
        val barVisible = binding.barTermKeys.visibility == View.VISIBLE
        val termItems = mutableListOf<GlobalMoreSheetHelper.MenuItem>(
            GlobalMoreSheetHelper.MenuItem.Action(
                title = if (barVisible) "隐藏虚拟快捷键栏" else "显示虚拟快捷键栏",
                subtitle = "底部 Esc / Tab / Ctrl+C / 方向键 / 粘贴快捷栏"
            ) { setShortcutBarVisible(!barVisible) },
            GlobalMoreSheetHelper.MenuItem.Action(
                title = "刷新终端连接",
                subtitle = "探测隧道并重新加载 ConPTY 终端"
            ) {
                AgyChatApp.instance.pokeNetworkAsync()
                loadTerminalPage()
            },
            GlobalMoreSheetHelper.MenuItem.Action(
                title = "构建与任务监控",
                subtitle = "查看后台 Task、本机与远端构建状态"
            ) {
                MonitorSheetHelper.show(
                    context = this,
                    scope = scope,
                    wtPid = wtPid,
                    initialTab = MonitorSheetHelper.TAB_TASKS
                )
            },
            GlobalMoreSheetHelper.MenuItem.Action(
                title = "返回对话视图"
            ) { finish() }
        )
        val directUrl = AgyChatApp.instance.getDirectBaseUrl()
        if (AgyChatApp.isValidHttpOrHttpsUrl(directUrl)) {
            termItems.add(
                GlobalMoreSheetHelper.MenuItem.Action(
                    title = "在外部浏览器打开",
                    subtitle = directUrl
                ) { GlobalMoreSheetHelper.openExternalUrl(this, directUrl) }
            )
        }
        GlobalMoreSheetHelper.show(
            context = this,
            scope = scope,
            pageSubtitle = "原始终端 · 视图与连接",
            pageGroups = listOf(
                GlobalMoreSheetHelper.MenuGroup(title = "终端操作", items = termItems)
            )
        )
    }

    @SuppressLint("SetJavaScriptEnabled")
    private fun configureWebView() {
        val wv = binding.webViewTerminal
        wv.setBackgroundColor(Color.parseColor("#0C0C0C"))
        wv.overScrollMode = View.OVER_SCROLL_NEVER
        wv.settings.apply {
            javaScriptEnabled = true
            domStorageEnabled = true
            allowFileAccess = false
            allowContentAccess = false
            @Suppress("DEPRECATION")
            allowFileAccessFromFileURLs = false
            @Suppress("DEPRECATION")
            allowUniversalAccessFromFileURLs = false
            cacheMode = WebSettings.LOAD_DEFAULT
            mixedContentMode = WebSettings.MIXED_CONTENT_NEVER_ALLOW
            setSupportZoom(false)
            builtInZoomControls = false
            displayZoomControls = false
            useWideViewPort = true
            loadWithOverviewMode = true
        }

        wv.webChromeClient = object : WebChromeClient() {
            override fun onProgressChanged(view: WebView?, newProgress: Int) {
                binding.pbTermLoading.progress = newProgress
                binding.pbTermLoading.visibility = if (newProgress in 1..99) View.VISIBLE else View.GONE
            }

            override fun onJsConfirm(
                view: WebView?,
                url: String?,
                message: String?,
                result: JsResult?
            ): Boolean {
                if (isFinishing || isDestroyed) {
                    result?.cancel()
                    return true
                }
                ThemeHelper.showConfirmSheet(
                    context = this@TerminalActivity,
                    title = "确认操作",
                    message = message.orEmpty(),
                    positiveText = "确定",
                    negativeText = "取消",
                    onPositive = { result?.confirm() },
                    onNegative = { result?.cancel() },
                    onCancel = { result?.cancel() }
                )
                return true
            }
        }

        wv.webViewClient = object : WebViewClient() {
            override fun shouldOverrideUrlLoading(view: WebView?, request: WebResourceRequest?): Boolean {
                val url = request?.url?.toString().orEmpty()
                if (url.isBlank()) return false
                val reqU = request?.url ?: return true
                val scheme = reqU.scheme?.lowercase().orEmpty()
                if (scheme != "http" && scheme != "https") {
                    return true
                }
                if (targetBaseUrl.isNotBlank()) {
                    val baseU = runCatching { Uri.parse(targetBaseUrl) }.getOrNull()
                    if (baseU != null &&
                        baseU.scheme.equals(reqU.scheme, ignoreCase = true) &&
                        baseU.host.equals(reqU.host, ignoreCase = true) &&
                        baseU.port == reqU.port
                    ) {
                        return false
                    }
                }
                runCatching {
                    startActivity(Intent(Intent.ACTION_VIEW, reqU))
                }
                return true
            }

            override fun onPageFinished(view: WebView?, url: String?) {
                val app = AgyChatApp.instance
                val modeLabel = when (app.getConnectionMode()) {
                    ConnectionMode.RELAY -> "公网 E2EE 中转"
                    ConnectionMode.TSNET -> "内置 Tailscale"
                    ConnectionMode.DIRECT -> "直连"
                }
                binding.tvTermSubtitle.text = if (wtPid > 0L) {
                    "PID $wtPid · $modeLabel · 返回即切回对话"
                } else {
                    "全部实时终端标签 · $modeLabel"
                }
            }

            override fun onReceivedError(
                view: WebView?,
                request: WebResourceRequest?,
                error: WebResourceError?
            ) {
                if (request?.isForMainFrame == true) {
                    AgyChatApp.instance.pokeNetworkAsync()
                    val desc = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) {
                        error?.description?.toString().orEmpty()
                    } else ""
                    binding.tvTermSubtitle.text = "连接异常${if (desc.isNotBlank()) "：$desc" else ""}（点右上角刷新重试）"
                }
            }
        }
    }

    private fun loadTerminalPage() {
        val app = AgyChatApp.instance
        val base = app.resolveBaseUrl().trim().trimEnd('/')
        if (base.isBlank() || !AgyChatApp.isValidHttpOrHttpsUrl(base)) {
            binding.tvTermSubtitle.text = "隧道尚未就绪或地址无效，请先在首页检查连接设置"
            Toast.makeText(this, "加密隧道尚未就绪，请稍候或检查连接设置", Toast.LENGTH_SHORT).show()
            return
        }
        val parsed = runCatching { Uri.parse(base) }.getOrNull()
        if (parsed?.scheme.equals("http", ignoreCase = true) &&
            !AgyChatApp.isPrivateCleartextHost(parsed?.host.orEmpty())
        ) {
            binding.tvTermSubtitle.text = "安全策略禁止通过明文 HTTP 加载公网终端"
            Toast.makeText(this, "请改用 HTTPS 或公网加密中转连接", Toast.LENGTH_LONG).show()
            return
        }
        targetBaseUrl = base
        val activePort = app.currentActiveProxyPort()
        val tok = app.getLocalProxyToken()
        val isLocalProxy = app.usesLocalTunnel() &&
            activePort > 0 &&
            tok.isNotEmpty() &&
            parsed?.host == "127.0.0.1" &&
            parsed.port == activePort
        val url = buildString {
            append(base)
            append("/?embed=1")
            if (wtPid > 0L) {
                append("&pid=")
                append(wtPid)
            }
        }
        binding.tvTermSubtitle.text = "正在加载实时终端..."

        val tokenTag = if (isLocalProxy) tok.hashCode() else 0
        val originKey = "$boundHostId::$boundEpoch::$base::$tokenTag"
        val needResetStorage = lastLoadedOriginKey != originKey
        if (needResetStorage) {
            // Strictly clear previous host/tunnel's WebView cache, storage, and cookies BEFORE setting new cookie & loading.
            binding.webViewTerminal.clearCache(true)
            binding.webViewTerminal.clearHistory()
            runCatching { WebStorage.getInstance().deleteAllData() }
        }

        val loadAction = {
            if (!isFinishing && !isDestroyed && app.getActiveHostId() == boundHostId && app.currentHostEpoch() == boundEpoch) {
                if (isLocalProxy) {
                    runCatching {
                        val cm = CookieManager.getInstance()
                        cm.setAcceptCookie(true)
                        cm.setCookie(base, "tt_local_token=$tok; Path=/; HttpOnly; SameSite=Strict")
                        if (needResetStorage) {
                            cm.flush()
                        }
                    }
                }
                lastLoadedOriginKey = originKey
                binding.webViewTerminal.loadUrl(url)
            }
        }

        if (needResetStorage) {
            val cm = runCatching { CookieManager.getInstance() }.getOrNull()
            if (cm != null) {
                cm.removeAllCookies {
                    runOnUiThread { loadAction() }
                }
            } else {
                loadAction()
            }
        } else {
            loadAction()
        }
    }

    private fun setupInsetsAndImeLifting() {
        val baseTop = binding.appBarTerminal.paddingTop
        ViewCompat.setOnApplyWindowInsetsListener(binding.rootTerminal) { _, insets ->
            val topBars = insets.getInsets(
                WindowInsetsCompat.Type.statusBars() or WindowInsetsCompat.Type.displayCutout()
            )
            val navBars = insets.getInsets(WindowInsetsCompat.Type.navigationBars())
            val imeBars = insets.getInsets(WindowInsetsCompat.Type.ime())
            val imeChanged = imeBars.bottom != lastImeBottom
            lastNavBottom = navBars.bottom
            lastImeBottom = imeBars.bottom

            binding.appBarTerminal.setPadding(
                binding.appBarTerminal.paddingLeft,
                baseTop + topBars.top,
                binding.appBarTerminal.paddingRight,
                binding.appBarTerminal.paddingBottom
            )
            val targetBottom = maxOf(navBars.bottom, imeBars.bottom)
            // When an IME animation is in flight, defer resizing the WebView until onEnd so
            // xterm.js and ConPTY receive a single clean resize instead of duplicate redraws.
            if (!imeAnimationRunning) {
                if (imeChanged && targetBottom != lastAppliedBottom) {
                    notifyWebImePrepare()
                }
                applyBottomPadding(targetBottom)
                if (imeChanged) {
                    scheduleWebImeSettled()
                }
            }
            WindowInsetsCompat.CONSUMED
        }

        // Do NOT resize the WebView on every IME animation frame (onProgress); doing so floods
        // xterm.js and Windows ConPTY with rapid resize/redraw cycles that jump scrollback to top.
        // Instead lock followBottom in onPrepare and apply the final inset once in onEnd.
        ViewCompat.setWindowInsetsAnimationCallback(
            binding.rootTerminal,
            object : WindowInsetsAnimationCompat.Callback(DISPATCH_MODE_CONTINUE_ON_SUBTREE) {
                override fun onPrepare(animation: WindowInsetsAnimationCompat) {
                    if ((animation.typeMask and WindowInsetsCompat.Type.ime()) != 0) {
                        imeAnimationRunning = true
                        notifyWebImePrepare()
                    }
                }

                override fun onProgress(
                    insets: WindowInsetsCompat,
                    runningAnimations: MutableList<WindowInsetsAnimationCompat>
                ): WindowInsetsCompat {
                    return insets
                }

                override fun onEnd(animation: WindowInsetsAnimationCompat) {
                    if ((animation.typeMask and WindowInsetsCompat.Type.ime()) != 0) {
                        imeAnimationRunning = false
                        val rootInsets = ViewCompat.getRootWindowInsets(binding.rootTerminal)
                        if (rootInsets != null) {
                            lastNavBottom = rootInsets.getInsets(WindowInsetsCompat.Type.navigationBars()).bottom
                            lastImeBottom = rootInsets.getInsets(WindowInsetsCompat.Type.ime()).bottom
                        }
                        applyBottomPadding(maxOf(lastNavBottom, lastImeBottom))
                        scheduleWebImeSettled()
                    }
                }
            }
        )

        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.R) {
            globalLayoutListener = ViewTreeObserver.OnGlobalLayoutListener {
                val r = Rect()
                binding.rootTerminal.getWindowVisibleDisplayFrame(r)
                val screenH = binding.rootTerminal.rootView.height
                val kbH = screenH - r.bottom
                val effective = if (kbH > screenH * 0.15f) maxOf(kbH, lastNavBottom) else maxOf(lastNavBottom, lastImeBottom)
                if (effective != lastAppliedBottom) {
                    notifyWebImePrepare()
                    applyBottomPadding(effective)
                    scheduleWebImeSettled()
                }
            }
            binding.rootTerminal.viewTreeObserver.addOnGlobalLayoutListener(globalLayoutListener)
        }
        ViewCompat.requestApplyInsets(binding.rootTerminal)
    }

    private fun scheduleWebImeSettled() {
        if (!::binding.isInitialized || webViewDestroyed || isFinishing || isDestroyed) return
        binding.webViewTerminal.removeCallbacks(imeSettledRunnable)
        // Wait one animation frame after rootTerminal padding change so WebView has its new layout height.
        binding.webViewTerminal.postOnAnimation(imeSettledRunnable)
    }

    private fun notifyWebImePrepare() {
        if (!::binding.isInitialized || webViewDestroyed || isFinishing || isDestroyed) return
        runCatching {
            binding.webViewTerminal.evaluateJavascript(
                "window.wtMirrorPrepareIme && window.wtMirrorPrepareIme();",
                null
            )
        }
    }

    private fun notifyWebImeSettled() {
        if (!::binding.isInitialized || webViewDestroyed || isFinishing || isDestroyed) return
        runCatching {
            binding.webViewTerminal.evaluateJavascript(
                "window.wtMirrorOnImeSettled && window.wtMirrorOnImeSettled();",
                null
            )
        }
    }

    private fun setupShortcutKeyBar() {
        val visible = AgyChatApp.instance.prefs.getBoolean(PREF_SHORTCUT_BAR_VISIBLE, true)
        binding.barTermKeys.visibility = if (visible) View.VISIBLE else View.GONE
        binding.btnHideTermKeys.setOnClickListener { setShortcutBarVisible(false) }

        val dp = resources.displayMetrics.density
        val container = binding.llTermKeyChips
        container.removeAllViews()

        val keys = listOf(
            Triple("Esc", "\u001b", "esc"),
            Triple("Tab", "\t", ""),
            Triple("Ctrl+C", "\u0003", "ctrl_c"),
            Triple("Ctrl+D", "\u0004", ""),
            Triple("↑", "\u001b[A", ""),
            Triple("↓", "\u001b[B", ""),
            Triple("←", "\u001b[D", ""),
            Triple("→", "\u001b[C", ""),
            Triple("Ctrl+L", "\u000c", ""),
            Triple("Enter", "\r", "enter")
        )
        for ((label, seq, fallbackCtrl) in keys) {
            container.addView(buildShortcutKeyChip(label, dp) {
                sendRawTerminalInput(seq, fallbackCtrl)
            })
        }
        container.addView(buildShortcutKeyChip("粘贴", dp) {
            pasteClipboardToTerminal()
        })
    }

    private fun buildShortcutKeyChip(label: String, dp: Float, onClick: () -> Unit): TextView {
        return TextView(this).apply {
            text = label
            textSize = 12f
            gravity = Gravity.CENTER
            setTextColor(ContextCompat.getColor(this@TerminalActivity, R.color.text_primary))
            setBackgroundResource(R.drawable.bg_pill)
            setPadding((11 * dp).toInt(), (5 * dp).toInt(), (11 * dp).toInt(), (5 * dp).toInt())
            isClickable = true
            isFocusable = true
            layoutParams = LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT,
                (30 * dp).toInt()
            ).apply {
                marginEnd = (6 * dp).toInt()
            }
            setOnClickListener {
                it.performHapticFeedback(HapticFeedbackConstants.VIRTUAL_KEY)
                onClick()
            }
        }
    }

    private fun setShortcutBarVisible(visible: Boolean) {
        AgyChatApp.instance.prefs.edit().putBoolean(PREF_SHORTCUT_BAR_VISIBLE, visible).apply()
        binding.barTermKeys.visibility = if (visible) View.VISIBLE else View.GONE
        scheduleWebImeSettled()
    }

    private fun pasteClipboardToTerminal() {
        val cm = getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager ?: return
        val clip = cm.primaryClip
        if (clip == null || clip.itemCount <= 0) {
            Toast.makeText(this, "剪贴板为空", Toast.LENGTH_SHORT).show()
            return
        }
        val raw = clip.getItemAt(0)?.coerceToText(this)?.toString().orEmpty()
        if (raw.isEmpty()) {
            Toast.makeText(this, "剪贴板为空", Toast.LENGTH_SHORT).show()
            return
        }
        if (raw.length > MAX_PASTE_CHARS) {
            Toast.makeText(this, "剪贴板文本超过 64 KB，已拒绝粘贴以防止终端卡死", Toast.LENGTH_LONG).show()
            return
        }
        // Strip unexpected ASCII control chars (ESC, Ctrl+C, etc.) while keeping tab/CR/LF.
        val cleaned = buildString(raw.length) {
            for (ch in raw) {
                val code = ch.code
                if (code == 0x09 || code == 0x0A || code == 0x0D || (code >= 0x20 && code != 0x7F)) {
                    append(ch)
                }
            }
        }
        if (cleaned.isEmpty()) {
            Toast.makeText(this, "剪贴板仅包含控制字符，已拦截粘贴", Toast.LENGTH_SHORT).show()
            return
        }
        val hasNewline = cleaned.contains('\n') || cleaned.contains('\r')
        if (hasNewline) {
            val previewLines = cleaned.replace("\r\n", "\n").replace('\r', '\n').lines()
            val preview = previewLines.take(4).joinToString("\n") { it.take(120) } +
                if (previewLines.size > 4) "\n…（共 ${previewLines.size} 行）" else ""
            ThemeHelper.showConfirmSheet(
                context = this,
                title = "确认粘贴多行文本到终端？",
                subtitle = "包含换行符，粘贴后可能立即回车执行命令",
                message = preview,
                positiveText = "确认粘贴",
                onPositive = {
                    sendRawTerminalInput(cleaned, fallbackControl = "")
                }
            )
            return
        }
        sendRawTerminalInput(cleaned, fallbackControl = "")
    }

    private fun sendRawTerminalInput(seq: String, fallbackControl: String) {
        if (!::binding.isInitialized || webViewDestroyed || isFinishing || isDestroyed) return
        val app = AgyChatApp.instance
        if (app.getActiveHostId() != boundHostId || app.currentHostEpoch() != boundEpoch) return
        if (seq.length > MAX_PASTE_CHARS) return
        // Base64 transport avoids all JS string-literal escaping edge cases (including U+2028/U+2029).
        val b64 = Base64.encodeToString(seq.toByteArray(Charsets.UTF_8), Base64.NO_WRAP)
        val js = "(function(){if(typeof window.wtMirrorSendInput==='function'){var bin=atob('$b64');var bytes=new Uint8Array(bin.length);for(var i=0;i<bin.length;i++){bytes[i]=bin.charCodeAt(i);}var txt=new TextDecoder('utf-8').decode(bytes);return window.wtMirrorSendInput(txt)?'ok':'fail';}return 'missing';})();"
        runCatching {
            binding.webViewTerminal.evaluateJavascript(js) { rawRes ->
                val res = rawRes?.trim('"').orEmpty()
                if (res == "missing" && fallbackControl.isNotBlank() && wtPid > 0L) {
                    val tag = HostTag(boundHostId, boundEpoch)
                    scope.launch {
                        runCatching {
                            withContext(Dispatchers.IO) {
                                AgyChatApp.instance.api.sendControl(wtPid, "", fallbackControl, hostTag = tag)
                            }
                        }
                    }
                }
            }
        }
    }

    private fun applyBottomPadding(bottomPx: Int) {
        if (bottomPx == lastAppliedBottom) return
        lastAppliedBottom = bottomPx
        binding.rootTerminal.setPadding(
            binding.rootTerminal.paddingLeft,
            binding.rootTerminal.paddingTop,
            binding.rootTerminal.paddingRight,
            bottomPx
        )
    }
}
