package io.qzz.ifly.agychat

import android.app.Activity
import android.graphics.Typeface
import android.text.TextUtils
import android.view.Gravity
import android.view.View
import android.view.ViewGroup
import android.widget.LinearLayout
import android.widget.SeekBar
import android.widget.TextView
import android.widget.Toast
import androidx.core.content.ContextCompat
import androidx.lifecycle.DefaultLifecycleObserver
import androidx.lifecycle.LifecycleOwner
import com.google.android.material.button.MaterialButton
import com.google.android.material.materialswitch.MaterialSwitch
import io.qzz.ifly.agychat.data.AgySoundPack
import io.qzz.ifly.agychat.data.AgySoundPacksPayload
import io.qzz.ifly.agychat.data.SoundEffectManager
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.util.concurrent.atomic.AtomicBoolean

/**
 * WeChat-Settings style BottomSheet for configuring mobile voice/sound effects
 * (independent from PC peon-ping playback, supporting PC OpenPeon packs + local cache + audition).
 */
object SoundSettingsSheetHelper {

    fun show(activity: Activity, scope: CoroutineScope) {
        if (activity.isFinishing || activity.isDestroyed) return
        val dp = activity.resources.displayMetrics.density
        val app = AgyChatApp.instance
        val hostId = app.getActiveHostId()
        val hostEpoch = app.currentHostEpoch()
        val reqTag = HostTag(hostId, hostEpoch)

        val (sheet, root) = ThemeHelper.createStyledSheet(activity)
        root.addView(
            ThemeHelper.createSheetHeader(
                activity,
                "手机端语音音效",
                "完全独立于电脑端播放，可复用电脑已装语音包并缓存到手机"
            )
        )

        val body = LinearLayout(activity).apply { orientation = LinearLayout.VERTICAL }

        // 1. Master switch card
        val masterCard = createGroupCard(activity)
        val masterSwitchRow = buildSwitchRow(
            activity = activity,
            title = "启用手机端语音音效",
            subtitle = "关闭后完全静音，不影响电脑端 Hook 音效",
            checked = SoundEffectManager.isEnabled()
        ) { checked ->
            SoundEffectManager.setEnabled(checked)
        }
        masterCard.addView(masterSwitchRow)
        body.addView(masterCard)

        // 2. Volume & playback rules card
        body.addView(ThemeHelper.createFieldLabel(activity, "音量与播放策略"))
        val rulesCard = createGroupCard(activity)

        val volRow = LinearLayout(activity).apply {
            orientation = LinearLayout.VERTICAL
            setPadding((14 * dp).toInt(), (10 * dp).toInt(), (14 * dp).toInt(), (10 * dp).toInt())
        }
        val volTop = LinearLayout(activity).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
        }
        val tvVolLabel = TextView(activity).apply {
            text = "播放音量"
            textSize = 14f
            setTextColor(ContextCompat.getColor(activity, R.color.text_primary))
        }
        val tvVolPct = TextView(activity).apply {
            text = "${(SoundEffectManager.getVolume() * 100f).toInt()}%"
            textSize = 13f
            setTypeface(typeface, Typeface.BOLD)
            setTextColor(ContextCompat.getColor(activity, R.color.accent_blue))
        }
        volTop.addView(tvVolLabel, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f))
        volTop.addView(tvVolPct)
        volRow.addView(volTop)

        val seekVol = SeekBar(activity).apply {
            max = 100
            progress = (SoundEffectManager.getVolume() * 100f).toInt()
            setOnSeekBarChangeListener(object : SeekBar.OnSeekBarChangeListener {
                override fun onProgressChanged(sb: SeekBar?, progress: Int, fromUser: Boolean) {
                    tvVolPct.text = "$progress%"
                    if (fromUser) {
                        SoundEffectManager.setVolume(progress / 100f)
                    }
                }
                override fun onStartTrackingTouch(sb: SeekBar?) = Unit
                override fun onStopTrackingTouch(sb: SeekBar?) = Unit
            })
        }
        volRow.addView(
            seekVol,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                topMargin = (4 * dp).toInt()
            }
        )
        rulesCard.addView(volRow)
        rulesCard.addView(createDivider(activity))
        rulesCard.addView(
            buildSwitchRow(
                activity = activity,
                title = "静音 / 震动时不播放",
                subtitle = "尊重系统响铃模式，避免公共场合意外外放",
                checked = SoundEffectManager.isRespectSilentMode()
            ) { checked ->
                SoundEffectManager.setRespectSilentMode(checked)
            }
        )
        rulesCard.addView(createDivider(activity))
        rulesCard.addView(
            buildSwitchRow(
                activity = activity,
                title = "后台运行时也播放",
                subtitle = "切到后台或锁屏收到事件提醒时同步播报语音",
                checked = SoundEffectManager.isPlayInBackground()
            ) { checked ->
                SoundEffectManager.setPlayInBackground(checked)
            }
        )
        body.addView(rulesCard)

        // 3. Core 4 events card
        body.addView(ThemeHelper.createFieldLabel(activity, "触发事件（4 类核心事件）"))
        val eventsCard = createGroupCard(activity)
        val eventDefs = listOf(
            Triple(SoundEffectManager.CAT_COMPLETE, "任务完成 (task.complete)", "AI 本轮思考与执行结束时提醒"),
            Triple(SoundEffectManager.CAT_INPUT_REQUIRED, "等待确认 / 提问 (input.required)", "弹出确认卡片或需要你审批时提醒"),
            Triple(SoundEffectManager.CAT_ERROR, "执行出错 (task.error)", "会话或工具执行异常出错时提醒"),
            Triple(SoundEffectManager.CAT_ACKNOWLEDGE, "开始执行 (task.acknowledge)", "发送指令或 Agent 开始处理时提示")
        )
        eventDefs.forEachIndexed { idx, (cat, title, sub) ->
            if (idx > 0) eventsCard.addView(createDivider(activity))
            eventsCard.addView(
                buildSwitchRow(
                    activity = activity,
                    title = title,
                    subtitle = sub,
                    checked = SoundEffectManager.isCategoryEnabled(cat)
                ) { checked ->
                    SoundEffectManager.setCategoryEnabled(cat, checked)
                }
            )
        }
        body.addView(eventsCard)

        // 4. Voice packs card (async populated from PC + local fallback)
        body.addView(ThemeHelper.createFieldLabel(activity, "语音包选择（支持点击试听）"))
        val packsCard = createGroupCard(activity)
        val packsContainer = LinearLayout(activity).apply { orientation = LinearLayout.VERTICAL }
        packsCard.addView(packsContainer)
        body.addView(packsCard)

        val btnPrecache = MaterialButton(
            activity, null, com.google.android.material.R.attr.materialButtonOutlinedStyle
        ).apply {
            text = "预缓存当前语音包到本地（离线秒播）"
            textSize = 12.5f
            visibility = View.GONE
        }
        body.addView(
            btnPrecache,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                topMargin = (10 * dp).toInt()
            }
        )

        var loadedPayload: AgySoundPacksPayload? = SoundEffectManager.getCachedPacks(hostId)
        val sheetAlive = AtomicBoolean(true)
        var precachingPackName: String? = null
        var precachingBtnText = ""

        fun renderPacks(payload: AgySoundPacksPayload?, loading: Boolean) {
            packsContainer.removeAllViews()
            val selected = SoundEffectManager.getSelectedPack()

            fun addPackOption(id: String, title: String, subtitle: String, showPreview: Boolean = true) {
                if (packsContainer.childCount > 0) {
                    packsContainer.addView(createDivider(activity))
                }
                val isSelected = selected.equals(id, ignoreCase = true)
                val row = LinearLayout(activity).apply {
                    orientation = LinearLayout.HORIZONTAL
                    gravity = Gravity.CENTER_VERTICAL
                    setPadding((14 * dp).toInt(), (10 * dp).toInt(), (10 * dp).toInt(), (10 * dp).toInt())
                    isClickable = true
                    isFocusable = true
                    setOnClickListener {
                        SoundEffectManager.setSelectedPack(id)
                        renderPacks(loadedPayload, loading = false)
                    }
                }
                val radio = TextView(activity).apply {
                    text = if (isSelected) "●" else "○"
                    textSize = 15f
                    setTextColor(
                        ContextCompat.getColor(
                            activity,
                            if (isSelected) R.color.accent_blue else R.color.text_muted
                        )
                    )
                    setPadding(0, 0, (10 * dp).toInt(), 0)
                }
                row.addView(radio)

                val textCol = LinearLayout(activity).apply { orientation = LinearLayout.VERTICAL }
                textCol.addView(TextView(activity).apply {
                    text = title
                    textSize = 13.5f
                    setTypeface(typeface, if (isSelected) Typeface.BOLD else Typeface.NORMAL)
                    setTextColor(
                        ContextCompat.getColor(
                            activity,
                            if (isSelected) R.color.accent_blue else R.color.text_primary
                        )
                    )
                    maxLines = 1
                    ellipsize = TextUtils.TruncateAt.END
                })
                if (subtitle.isNotBlank()) {
                    textCol.addView(TextView(activity).apply {
                        text = subtitle
                        textSize = 11.5f
                        setTextColor(ContextCompat.getColor(activity, R.color.text_muted))
                        maxLines = 1
                        ellipsize = TextUtils.TruncateAt.END
                    })
                }
                row.addView(textCol, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f))

                if (showPreview) {
                    val btnTry = TextView(activity).apply {
                        text = "试听"
                        textSize = 12f
                        setTypeface(typeface, Typeface.BOLD)
                        setTextColor(ContextCompat.getColor(activity, R.color.accent_blue))
                        setBackgroundResource(R.drawable.bg_badge_version)
                        setPadding((10 * dp).toInt(), (5 * dp).toInt(), (10 * dp).toInt(), (5 * dp).toInt())
                        isClickable = true
                        isFocusable = true
                        setOnClickListener {
                            SoundEffectManager.previewSound(
                                hostId = hostId,
                                hostTag = reqTag,
                                packChoice = id,
                                category = SoundEffectManager.CAT_COMPLETE
                            ) { msg ->
                                if (sheetAlive.get() && sheet.isShowing && !activity.isFinishing && !activity.isDestroyed) {
                                    Toast.makeText(activity, msg, Toast.LENGTH_SHORT).show()
                                }
                            }
                        }
                    }
                    row.addView(btnTry)
                }
                packsContainer.addView(row)
            }

            val autoSub = when {
                payload != null && payload.available && payload.defaultPack.isNotBlank() ->
                    "当前电脑默认：${payload.defaultPack}"
                loading -> "正在读取电脑已装语音包…"
                else -> "电脑未装语音包时自动回退内置提示音"
            }
            addPackOption(SoundEffectManager.PACK_AUTO, "跟随电脑默认语音包", autoSub)
            addPackOption(SoundEffectManager.PACK_BUILTIN, "轻量内置提示音", "无需联网，按事件播放不同短提示音")

            val pcPacks = payload?.packs.orEmpty()
            for (p in pcPacks) {
                val clipCount = p.categories.values.sumOf { it.size }
                val sub = buildString {
                    append(p.name)
                    if (p.language.isNotBlank()) append(" · ").append(p.language)
                    append(" · ").append(clipCount).append(" 条语音")
                }
                addPackOption(p.name, p.displayName, sub)
            }

            val activePcPack: AgySoundPack? = if (payload != null && payload.available && selected != SoundEffectManager.PACK_BUILTIN) {
                if (selected == SoundEffectManager.PACK_AUTO) {
                    payload.packs.firstOrNull { it.name.equals(payload.defaultPack, ignoreCase = true) }
                        ?: payload.packs.firstOrNull()
                } else {
                    payload.packs.firstOrNull { it.name.equals(selected, ignoreCase = true) }
                }
            } else {
                null
            }
            if (activePcPack != null) {
                btnPrecache.visibility = View.VISIBLE
                val busy = precachingPackName != null
                btnPrecache.isEnabled = !busy
                btnPrecache.text = if (busy && precachingBtnText.isNotEmpty()) {
                    precachingBtnText
                } else {
                    "预缓存「${activePcPack.displayName}」到本地"
                }
                btnPrecache.setOnClickListener {
                    if (precachingPackName != null) return@setOnClickListener
                    precachingPackName = activePcPack.name
                    precachingBtnText = "正在缓存语音包…"
                    btnPrecache.isEnabled = false
                    btnPrecache.text = precachingBtnText
                    SoundEffectManager.precachePack(
                        hostId = hostId,
                        hostTag = reqTag,
                        pack = activePcPack,
                        isCancelled = { !sheetAlive.get() },
                        onProgress = { done, total ->
                            if (sheetAlive.get() && sheet.isShowing && precachingPackName == activePcPack.name) {
                                precachingBtnText = "正在缓存 ($done/$total)…"
                                btnPrecache.text = precachingBtnText
                            }
                        },
                        onFinished = { ok, failed ->
                            if (precachingPackName == activePcPack.name) {
                                precachingPackName = null
                                precachingBtnText = ""
                            }
                            if (sheetAlive.get() && sheet.isShowing && !activity.isFinishing && !activity.isDestroyed) {
                                renderPacks(loadedPayload, loading = false)
                                val msg = if (failed == 0) "已缓存 $ok 条语音到本地" else "已缓存 $ok 条（$failed 条失败）"
                                Toast.makeText(activity, msg, Toast.LENGTH_SHORT).show()
                            }
                        }
                    )
                }
            } else {
                btnPrecache.visibility = View.GONE
            }
        }

        renderPacks(loadedPayload, loading = loadedPayload == null)

        val maxH = (activity.resources.displayMetrics.heightPixels * 0.74f).toInt()
        val scroll = MaxHeightScrollView(activity, maxH).apply {
            isVerticalScrollBarEnabled = false
            addView(body)
        }
        root.addView(
            scroll,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT)
        )

        var fetchJob: Job? = null
        if (hostId.isNotBlank()) {
            fetchJob = scope.launch {
                try {
                    val fresh = withContext(Dispatchers.IO) {
                        app.api.fetchSoundPacks(refresh = false, hostTag = reqTag)
                    }
                    if (!sheet.isShowing || activity.isFinishing || activity.isDestroyed ||
                        app.getActiveHostId() != reqTag.hostId || app.currentHostEpoch() != reqTag.epoch
                    ) {
                        return@launch
                    }
                    SoundEffectManager.putCachedPacks(hostId, fresh)
                    loadedPayload = fresh
                    renderPacks(fresh, loading = false)
                } catch (e: CancellationException) {
                    throw e
                } catch (_: Throwable) {
                    if (sheet.isShowing && !activity.isFinishing && !activity.isDestroyed) {
                        renderPacks(loadedPayload, loading = false)
                    }
                }
            }
        }

        sheet.setContentView(root)
        val switchListener = object : HostSwitchListener {
            override fun onHostSwitched(newHostId: String, newEpoch: Long) {
                if (sheet.isShowing) runCatching { sheet.dismiss() }
            }
        }
        val owner = activity as? LifecycleOwner
        val observer = owner?.let {
            object : DefaultLifecycleObserver {
                override fun onDestroy(owner: LifecycleOwner) {
                    if (sheet.isShowing) runCatching { sheet.dismiss() }
                }
            }
        }
        val cleanup = {
            sheetAlive.set(false)
            fetchJob?.cancel()
            app.removeHostSwitchListener(switchListener)
            if (owner != null && observer != null) {
                owner.lifecycle.removeObserver(observer)
            }
        }
        app.addHostSwitchListener(switchListener)
        if (owner != null && observer != null) {
            owner.lifecycle.addObserver(observer)
        }
        sheet.setOnDismissListener { cleanup() }
        runCatching { sheet.show() }.onFailure { cleanup() }
    }

    private fun createGroupCard(activity: Activity): LinearLayout {
        return LinearLayout(activity).apply {
            orientation = LinearLayout.VERTICAL
            setBackgroundResource(R.drawable.bg_settings_group)
            clipToOutline = true
        }
    }

    private fun createDivider(activity: Activity): View {
        val dp = activity.resources.displayMetrics.density
        return View(activity).apply {
            setBackgroundColor(ContextCompat.getColor(activity, R.color.border_subtle))
            layoutParams = LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, 1).apply {
                marginStart = (14 * dp).toInt()
            }
        }
    }

    private fun buildSwitchRow(
        activity: Activity,
        title: String,
        subtitle: String,
        checked: Boolean,
        onToggle: (Boolean) -> Unit
    ): LinearLayout {
        val dp = activity.resources.displayMetrics.density
        val row = LinearLayout(activity).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setPadding((14 * dp).toInt(), (10 * dp).toInt(), (12 * dp).toInt(), (10 * dp).toInt())
        }
        val col = LinearLayout(activity).apply { orientation = LinearLayout.VERTICAL }
        col.addView(TextView(activity).apply {
            text = title
            textSize = 14f
            setTextColor(ContextCompat.getColor(activity, R.color.text_primary))
        })
        if (subtitle.isNotBlank()) {
            col.addView(TextView(activity).apply {
                text = subtitle
                textSize = 11.5f
                setTextColor(ContextCompat.getColor(activity, R.color.text_muted))
            })
        }
        row.addView(col, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f).apply {
            marginEnd = (10 * dp).toInt()
        })
        val sw = MaterialSwitch(activity).apply {
            isChecked = checked
            setOnCheckedChangeListener { _, isChecked -> onToggle(isChecked) }
        }
        row.addView(sw)
        row.setOnClickListener { sw.toggle() }
        return row
    }
}
