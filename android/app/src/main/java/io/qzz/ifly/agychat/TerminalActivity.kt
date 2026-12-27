package io.qzz.ifly.agychat

import android.annotation.SuppressLint
import android.content.Intent
import android.graphics.Color
import android.graphics.Rect
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.view.View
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
import android.widget.Toast
import androidx.appcompat.app.AppCompatActivity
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

/**
 * In-app raw Windows Terminal WebView powered by the embedded tsnet local proxy
 * (no external system Tailscale VPN required).
 */
class TerminalActivity : AppCompatActivity() {
    companion object {
        const val EXTRA_HOST_ID = "host_id"
        const val EXTRA_WT_PID = "wt_pid"
        const val EXTRA_TITLE = "title"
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
        AgyChatApp.instance.pokeNetworkAsync()
        binding.webViewTerminal.onResume()
    }

    override fun onPause() {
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
        val termItems = mutableListOf<GlobalMoreSheetHelper.MenuItem>(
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
        wv.settings.apply {
            javaScriptEnabled = true
            domStorageEnabled = true
            allowFileAccess = false
            allowContentAccess = false
            @Suppress("DEPRECATION")
            allowFileAccessFromFileURLs = false
            @Suppress("DEPRECATION")
            allowUniversalAccessFromFileURLs = false
            cacheMode = WebSettings.LOAD_NO_CACHE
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

        // Strictly clear previous host's WebView cache, storage, and cookies BEFORE setting new cookie & loading.
        binding.webViewTerminal.clearCache(true)
        binding.webViewTerminal.clearHistory()
        runCatching { WebStorage.getInstance().deleteAllData() }

        val loadAction = {
            if (!isFinishing && !isDestroyed && app.getActiveHostId() == boundHostId && app.currentHostEpoch() == boundEpoch) {
                if (isLocalProxy) {
                    runCatching {
                        val cm = CookieManager.getInstance()
                        cm.setAcceptCookie(true)
                        cm.setCookie(base, "tt_local_token=$tok; Path=/; HttpOnly; SameSite=Strict")
                        cm.flush()
                    }
                }
                binding.webViewTerminal.loadUrl(url)
            }
        }

        val cm = runCatching { CookieManager.getInstance() }.getOrNull()
        if (cm != null) {
            cm.removeAllCookies {
                runOnUiThread { loadAction() }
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
        binding.webViewTerminal.post(imeSettledRunnable)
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
