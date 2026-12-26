package io.qzz.ifly.agychat

import android.app.Activity
import android.content.Context
import android.content.SharedPreferences
import android.content.res.Configuration
import android.graphics.Color
import android.graphics.Typeface
import android.text.InputType
import android.view.Gravity
import android.view.View
import android.view.ViewGroup
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.TextView
import androidx.appcompat.app.AppCompatDelegate
import androidx.core.content.ContextCompat
import androidx.core.view.WindowInsetsControllerCompat
import com.google.android.material.bottomsheet.BottomSheetBehavior
import com.google.android.material.bottomsheet.BottomSheetDialog

enum class AppThemeMode(val prefValue: String, val label: String) {
    SYSTEM("system", "跟随系统"),
    LIGHT("light", "浅色"),
    DARK("dark", "深色");

    companion object {
        fun fromPref(v: String?): AppThemeMode = when (v?.lowercase()) {
            "light" -> LIGHT
            "dark" -> DARK
            else -> SYSTEM
        }
    }
}

object ThemeHelper {
    const val KEY_THEME_MODE = "app_theme_mode"

    fun getThemeMode(prefs: SharedPreferences): AppThemeMode =
        AppThemeMode.fromPref(prefs.getString(KEY_THEME_MODE, AppThemeMode.SYSTEM.prefValue))

    fun applySavedTheme(prefs: SharedPreferences) {
        applyMode(getThemeMode(prefs))
    }

    fun saveAndApplyTheme(prefs: SharedPreferences, mode: AppThemeMode) {
        prefs.edit().putString(KEY_THEME_MODE, mode.prefValue).apply()
        applyMode(mode)
    }

    private fun applyMode(mode: AppThemeMode) {
        val delegateMode = when (mode) {
            AppThemeMode.LIGHT -> AppCompatDelegate.MODE_NIGHT_NO
            AppThemeMode.DARK -> AppCompatDelegate.MODE_NIGHT_YES
            AppThemeMode.SYSTEM -> AppCompatDelegate.MODE_NIGHT_FOLLOW_SYSTEM
        }
        AppCompatDelegate.setDefaultNightMode(delegateMode)
    }

    fun isNightMode(context: Context): Boolean {
        val mask = context.resources.configuration.uiMode and Configuration.UI_MODE_NIGHT_MASK
        return mask == Configuration.UI_MODE_NIGHT_YES
    }

    fun applySystemBars(activity: Activity, forceDark: Boolean = false) {
        val lightIcons = !forceDark && !isNightMode(activity)
        WindowInsetsControllerCompat(activity.window, activity.window.decorView).apply {
            isAppearanceLightStatusBars = lightIcons
            isAppearanceLightNavigationBars = lightIcons
        }
    }

    fun createStyledSheet(context: Context): Pair<BottomSheetDialog, LinearLayout> {
        val dp = context.resources.displayMetrics.density
        val dialog = BottomSheetDialog(context, R.style.ThemeOverlay_TailTerm_BottomSheet)
        val root = LinearLayout(context).apply {
            orientation = LinearLayout.VERTICAL
            setBackgroundResource(R.drawable.bg_bottom_sheet)
            setPadding((18 * dp).toInt(), (10 * dp).toInt(), (18 * dp).toInt(), (18 * dp).toInt())
        }
        // Drag handle pill
        val handle = View(context).apply {
            setBackgroundResource(R.drawable.bg_sheet_handle)
        }
        root.addView(
            handle,
            LinearLayout.LayoutParams((38 * dp).toInt(), (4 * dp).toInt()).apply {
                gravity = Gravity.CENTER_HORIZONTAL
                bottomMargin = (12 * dp).toInt()
            }
        )
        dialog.setOnShowListener {
            val bs = dialog.findViewById<View>(com.google.android.material.R.id.design_bottom_sheet)
            if (bs != null) {
                bs.setBackgroundColor(Color.TRANSPARENT)
                BottomSheetBehavior.from(bs).apply {
                    state = BottomSheetBehavior.STATE_EXPANDED
                    skipCollapsed = true
                }
            }
        }
        return dialog to root
    }

    fun createSheetHeader(context: Context, title: String, subtitle: String = ""): LinearLayout {
        val dp = context.resources.displayMetrics.density
        return LinearLayout(context).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(0, 0, 0, (10 * dp).toInt())
            addView(TextView(context).apply {
                text = title
                textSize = 17.5f
                setTypeface(typeface, Typeface.BOLD)
                setTextColor(ContextCompat.getColor(context, R.color.text_primary))
            })
            if (subtitle.isNotBlank()) {
                addView(TextView(context).apply {
                    text = subtitle
                    textSize = 12f
                    setTextColor(ContextCompat.getColor(context, R.color.text_secondary))
                    setPadding(0, (3 * dp).toInt(), 0, 0)
                })
            }
        }
    }

    fun createStyledEditText(context: Context, hintText: String, initialValue: String = ""): EditText {
        val dp = context.resources.displayMetrics.density
        return EditText(context).apply {
            hint = hintText
            setText(initialValue)
            isSingleLine = true
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
            textSize = 13.5f
            setTextColor(ContextCompat.getColor(context, R.color.text_primary))
            setHintTextColor(ContextCompat.getColor(context, R.color.text_muted))
            setBackgroundResource(R.drawable.bg_input_field)
            setPadding((12 * dp).toInt(), (10 * dp).toInt(), (12 * dp).toInt(), (10 * dp).toInt())
        }
    }

    fun createFieldLabel(context: Context, text: String): TextView {
        val dp = context.resources.displayMetrics.density
        return TextView(context).apply {
            this.text = text
            textSize = 12f
            setTextColor(ContextCompat.getColor(context, R.color.text_secondary))
            setPadding((2 * dp).toInt(), (10 * dp).toInt(), 0, (4 * dp).toInt())
        }
    }

    fun createThemeSelectorRow(
        context: Context,
        prefs: SharedPreferences,
        onChanged: () -> Unit = {}
    ): LinearLayout {
        val dp = context.resources.displayMetrics.density
        val row = LinearLayout(context).apply {
            orientation = LinearLayout.HORIZONTAL
            setPadding(0, (4 * dp).toInt(), 0, (4 * dp).toInt())
        }
        val current = getThemeMode(prefs)
        val views = mutableListOf<Pair<TextView, AppThemeMode>>()

        fun refresh(active: AppThemeMode) {
            for ((tv, m) in views) {
                val sel = m == active
                tv.setBackgroundResource(if (sel) R.drawable.bg_option_selected else R.drawable.bg_option_normal)
                tv.setTextColor(
                    ContextCompat.getColor(
                        context,
                        if (sel) R.color.accent_blue else R.color.text_secondary
                    )
                )
                tv.setTypeface(null, if (sel) Typeface.BOLD else Typeface.NORMAL)
            }
        }

        AppThemeMode.values().forEachIndexed { idx, mode ->
            val chip = TextView(context).apply {
                text = mode.label
                textSize = 12.5f
                gravity = Gravity.CENTER
                setPadding((10 * dp).toInt(), (8 * dp).toInt(), (10 * dp).toInt(), (8 * dp).toInt())
                isClickable = true
                isFocusable = true
                setOnClickListener {
                    if (getThemeMode(prefs) != mode) {
                        refresh(mode)
                        onChanged()
                        saveAndApplyTheme(prefs, mode)
                    }
                }
            }
            views.add(chip to mode)
            row.addView(
                chip,
                LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f).apply {
                    if (idx > 0) marginStart = (8 * dp).toInt()
                }
            )
        }
        refresh(current)
        return row
    }
}
