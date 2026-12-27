package io.qzz.ifly.agychat

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.os.Bundle
import android.widget.Toast
import androidx.appcompat.app.AppCompatActivity
import androidx.core.content.FileProvider
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import io.qzz.ifly.agychat.data.DiagLogStore
import io.qzz.ifly.agychat.databinding.ActivityDiagLogBinding
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.File
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

class DiagLogActivity : AppCompatActivity() {
    private lateinit var binding: ActivityDiagLogBinding
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main)
    private var currentReport: String = ""

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        WindowCompat.setDecorFitsSystemWindows(window, false)
        ThemeHelper.applySystemBars(this)
        binding = ActivityDiagLogBinding.inflate(layoutInflater)
        setContentView(binding.root)

        val baseTop = binding.appBarDiag.paddingTop
        val baseBottom = binding.barDiagActions.paddingBottom
        ViewCompat.setOnApplyWindowInsetsListener(binding.rootDiagLog) { _, insets ->
            val topBars = insets.getInsets(
                WindowInsetsCompat.Type.statusBars() or WindowInsetsCompat.Type.displayCutout()
            )
            val navBars = insets.getInsets(WindowInsetsCompat.Type.navigationBars())
            binding.appBarDiag.setPadding(
                binding.appBarDiag.paddingLeft,
                baseTop + topBars.top,
                binding.appBarDiag.paddingRight,
                binding.appBarDiag.paddingBottom
            )
            binding.barDiagActions.setPadding(
                binding.barDiagActions.paddingLeft,
                binding.barDiagActions.paddingTop,
                binding.barDiagActions.paddingRight,
                baseBottom + navBars.bottom
            )
            WindowInsetsCompat.CONSUMED
        }
        ViewCompat.requestApplyInsets(binding.rootDiagLog)

        binding.btnDiagBack.setOnClickListener { finish() }
        binding.btnDiagRefresh.setOnClickListener { refreshReport() }
        binding.btnDiagClear.setOnClickListener {
            DiagLogStore.clear()
            refreshReport()
            Toast.makeText(this, "已清空日志", Toast.LENGTH_SHORT).show()
        }
        binding.btnDiagMore.setOnClickListener {
            GlobalMoreSheetHelper.show(
                context = this,
                scope = scope,
                pageSubtitle = "连接诊断 · 日志与工具",
                pageGroups = listOf(
                    GlobalMoreSheetHelper.MenuGroup(
                        title = "诊断日志",
                        items = listOf(
                            GlobalMoreSheetHelper.MenuItem.Action(title = "刷新日志") { refreshReport() },
                            GlobalMoreSheetHelper.MenuItem.Action(title = "上传到电脑") { uploadReportToPc() },
                            GlobalMoreSheetHelper.MenuItem.Action(title = "分享日志文件") { shareReportFile() },
                            GlobalMoreSheetHelper.MenuItem.Action(
                                title = "清空日志",
                                isDangerous = true
                            ) {
                                DiagLogStore.clear()
                                refreshReport()
                                Toast.makeText(this, "已清空日志", Toast.LENGTH_SHORT).show()
                            }
                        )
                    )
                ),
                includeDiagShortcut = false
            )
        }
        binding.btnDiagCopy.setOnClickListener {
            val cm = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
            cm.setPrimaryClip(ClipData.newPlainText("iflyterm_diag_log", currentReport))
            Toast.makeText(this, "已复制全部诊断日志，可直接粘贴给终端分析", Toast.LENGTH_LONG).show()
        }
        binding.btnDiagShare.setOnClickListener { shareReportFile() }
        binding.btnDiagUpload.setOnClickListener { uploadReportToPc() }

        refreshReport()
    }

    override fun onDestroy() {
        super.onDestroy()
        scope.cancel()
    }

    private fun refreshReport() {
        currentReport = DiagLogStore.buildFullReport(this)
        binding.tvDiagContent.text = currentReport
    }

    private fun shareReportFile() {
        try {
            val dir = File(cacheDir, "shared_logs").apply { mkdirs() }
            val ts = SimpleDateFormat("yyyyMMdd-HHmmss", Locale.US).format(Date())
            val file = File(dir, "iflyterm-diag-$ts.txt")
            file.writeText(currentReport)
            val uri = FileProvider.getUriForFile(this, "$packageName.fileprovider", file)
            val intent = Intent(Intent.ACTION_SEND).apply {
                type = "text/plain"
                putExtra(Intent.EXTRA_STREAM, uri)
                putExtra(Intent.EXTRA_SUBJECT, "iFlyTerm 诊断日志 $ts")
                addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
            }
            startActivity(Intent.createChooser(intent, "分享诊断日志"))
        } catch (t: Throwable) {
            Toast.makeText(this, "导出失败: ${t.message}", Toast.LENGTH_LONG).show()
        }
    }

    private fun uploadReportToPc() {
        val app = AgyChatApp.instance
        val reqTag = app.currentHostTag()
        val hostLabel = app.getActiveHostName()
        binding.btnDiagUpload.isEnabled = false
        binding.btnDiagUpload.text = "上传中..."
        val report = currentReport
        scope.launch {
            try {
                withContext(Dispatchers.IO) {
                    app.api.uploadDiagLog(
                        report = report,
                        device = DiagLogStore.getDeviceLabel(),
                        version = DiagLogStore.getVersionLabel(this@DiagLogActivity),
                        reason = "manual_upload",
                        hostTag = reqTag
                    )
                }
                Toast.makeText(this@DiagLogActivity, "已上传至主机「$hostLabel」(android-diag.log)", Toast.LENGTH_LONG).show()
            } catch (t: Throwable) {
                Toast.makeText(this@DiagLogActivity, "上传失败（请点复制全部）: ${t.message}", Toast.LENGTH_LONG).show()
            } finally {
                binding.btnDiagUpload.isEnabled = true
                binding.btnDiagUpload.text = "上传到电脑"
            }
        }
    }
}
