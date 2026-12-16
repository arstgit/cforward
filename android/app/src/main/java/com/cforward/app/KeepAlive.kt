package com.cforward.app

import android.app.AlarmManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.os.Build
import androidx.core.content.ContextCompat

/**
 * Watchdog that revives the relay if the system kills it.
 *
 * One alarm is chained every [INTERVAL_MS]; each wakeup costs <100ms of CPU, so
 * the battery impact is negligible. Exact alarms are preferred (they are also an
 * exemption from the Android 12+ background foreground-service-start
 * restrictions); if the exact-alarm permission is unavailable the alarm falls
 * back to an inexact allow-while-idle one.
 */
object KeepAlive {

    const val PREFS = "cforward"
    const val KEY_WANTED = "relay_wanted"
    const val KEY_WATCHDOG_NEXT = "watchdog_next"

    const val INTERVAL_MS = 15 * 60 * 1000L
    const val QUICK_MS = 3_000L

    private const val REQUEST = 1001

    fun schedule(context: Context, delayMs: Long = INTERVAL_MS) {
        val am = context.getSystemService(AlarmManager::class.java) ?: return
        val pi = pendingIntent(context)
        val at = System.currentTimeMillis() + delayMs
        try {
            if (Build.VERSION.SDK_INT >= 31 && am.canScheduleExactAlarms()) {
                am.setExactAndAllowWhileIdle(AlarmManager.RTC_WAKEUP, at, pi)
            } else {
                am.setAndAllowWhileIdle(AlarmManager.RTC_WAKEUP, at, pi)
            }
        } catch (e: SecurityException) {
            try {
                am.setAndAllowWhileIdle(AlarmManager.RTC_WAKEUP, at, pi)
            } catch (_: Exception) {
            }
        } catch (_: Exception) {
        }
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
            .edit().putLong(KEY_WATCHDOG_NEXT, at).apply()
    }

    fun cancel(context: Context) {
        val am = context.getSystemService(AlarmManager::class.java) ?: return
        am.cancel(pendingIntent(context))
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
            .edit().putLong(KEY_WATCHDOG_NEXT, 0).apply()
    }

    private fun pendingIntent(context: Context): PendingIntent =
        PendingIntent.getBroadcast(
            context, REQUEST, Intent(context, WatchdogReceiver::class.java),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
}

/**
 * Single entry point for start/stop so the "relay wanted" flag, the watchdog
 * chain and the service lifecycle stay consistent.
 */
object RelayControl {

    fun start(context: Context) {
        setWanted(context, true)
        try {
            ContextCompat.startForegroundService(context, Intent(context, ForwardService::class.java))
        } catch (_: Exception) {
            // background start restriction; the watchdog chain will retry
        }
        KeepAlive.schedule(context)
    }

    fun stop(context: Context) {
        setWanted(context, false)
        context.stopService(Intent(context, ForwardService::class.java))
        KeepAlive.cancel(context)
    }

    fun restart(context: Context) {
        stop(context)
        start(context)
    }

    fun wanted(context: Context): Boolean =
        context.getSharedPreferences(KeepAlive.PREFS, Context.MODE_PRIVATE)
            .getBoolean(KeepAlive.KEY_WANTED, false)

    private fun setWanted(context: Context, wanted: Boolean) {
        context.getSharedPreferences(KeepAlive.PREFS, Context.MODE_PRIVATE)
            .edit().putBoolean(KeepAlive.KEY_WANTED, wanted).apply()
    }
}
