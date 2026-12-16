package com.cforward.app

import android.app.AlarmManager
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.PowerManager
import android.provider.Settings
import android.view.View
import android.widget.Toast
import androidx.core.content.ContextCompat
import androidx.fragment.app.Fragment
import androidx.fragment.app.activityViewModels
import com.cforward.app.databinding.FragmentSettingsBinding

/** Settings tab: relay options and the background keep-alive kit. */
class SettingsFragment : Fragment(R.layout.fragment_settings) {

    private var _binding: FragmentSettingsBinding? = null
    private val binding get() = _binding!!
    private val vm: MainViewModel by activityViewModels()

    override fun onViewCreated(view: View, savedInstanceState: Bundle?) {
        _binding = FragmentSettingsBinding.bind(view)

        loadSettings()

        binding.btnApply.setOnClickListener {
            saveSettings()
            val ctx = requireContext()
            if (vm.state.value.running) {
                RelayControl.restart(ctx)
                toast(getString(R.string.toast_settings_applied))
            } else {
                toast(getString(R.string.toast_settings_saved))
            }
            updateBatteryUi()
        }

        binding.btnBattery.setOnClickListener { requestBatteryExemption() }
        binding.btnAlarm.setOnClickListener { requestExactAlarmPermission() }
    }

    override fun onResume() {
        super.onResume()
        updateBatteryUi()
    }

    override fun onDestroyView() {
        super.onDestroyView()
        _binding = null
    }

    // ---- settings ----

    private fun loadSettings() {
        val prefs = requireContext().getSharedPreferences(KeepAlive.PREFS, Context.MODE_PRIVATE)
        binding.inputPort.setText(prefs.getInt("listen_port", 1234).toString())
        binding.inputTarget.setText(prefs.getInt("target_port", 443).toString())
        binding.inputPoolMin.setText(prefs.getInt("pool_min", 100).toString())
        binding.switchDd.isChecked = prefs.getBoolean("cfst_dd", true)
        binding.switchDebug.isChecked = prefs.getBoolean("debug", false)
        binding.switchBoot.isChecked = prefs.getBoolean("start_on_boot", false)
    }

    private fun saveSettings() {
        requireContext().getSharedPreferences(KeepAlive.PREFS, Context.MODE_PRIVATE).edit()
            .putInt("listen_port", binding.inputPort.text.toString().toIntOrNull() ?: 1234)
            .putInt("target_port", binding.inputTarget.text.toString().toIntOrNull() ?: 443)
            .putInt("pool_min", binding.inputPoolMin.text.toString().toIntOrNull() ?: 100)
            .putBoolean("cfst_dd", binding.switchDd.isChecked)
            .putBoolean("debug", binding.switchDebug.isChecked)
            .putBoolean("start_on_boot", binding.switchBoot.isChecked)
            .apply()
    }

    // ---- keep-alive ----

    private fun updateBatteryUi() {
        val ctx = requireContext()
        val pm = ctx.getSystemService(PowerManager::class.java)
        val exempt = pm?.isIgnoringBatteryOptimizations(ctx.packageName) == true
        binding.batteryStatus.text =
            getString(if (exempt) R.string.keepalive_battery_on else R.string.keepalive_battery_off)
        binding.batteryStatus.setTextColor(
            ContextCompat.getColor(ctx, if (exempt) R.color.ok else R.color.error)
        )
        binding.btnBattery.isEnabled = !exempt
        updateAlarmUi()
    }

    private fun updateAlarmUi() {
        val ctx = requireContext()
        if (Build.VERSION.SDK_INT < 31) {
            binding.alarmRow.visibility = View.GONE
            return
        }
        val am = ctx.getSystemService(AlarmManager::class.java)
        val exact = am?.canScheduleExactAlarms() == true
        binding.alarmRow.visibility = View.VISIBLE
        binding.alarmStatus.text =
            getString(if (exact) R.string.keepalive_alarm_exact else R.string.keepalive_alarm_limited)
        binding.alarmStatus.setTextColor(
            ContextCompat.getColor(ctx, if (exact) R.color.ok else R.color.on_surface)
        )
        binding.btnAlarm.visibility = if (exact) View.GONE else View.VISIBLE
    }

    private fun requestExactAlarmPermission() {
        val ctx = requireContext()
        try {
            startActivity(
                Intent(Settings.ACTION_REQUEST_SCHEDULE_EXACT_ALARM)
                    .setData(Uri.parse("package:${ctx.packageName}"))
            )
        } catch (e: Exception) {
            toast(getString(R.string.toast_battery_manual))
        }
    }

    private fun requestBatteryExemption() {
        val ctx = requireContext()
        val pm = ctx.getSystemService(PowerManager::class.java)
        if (pm != null && pm.isIgnoringBatteryOptimizations(ctx.packageName)) {
            toast(getString(R.string.toast_battery_already))
            updateBatteryUi()
            return
        }
        try {
            startActivity(
                Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS)
                    .setData(Uri.parse("package:${ctx.packageName}"))
            )
        } catch (e: Exception) {
            try {
                startActivity(Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS))
            } catch (e2: Exception) {
                toast(getString(R.string.toast_battery_manual))
            }
        }
    }

    private fun toast(msg: String) = Toast.makeText(requireContext(), msg, Toast.LENGTH_SHORT).show()
}
