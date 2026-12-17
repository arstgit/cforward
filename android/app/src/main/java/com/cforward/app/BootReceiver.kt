package com.cforward.app

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent

/**
 * Boot / update / unlock triggers. BOOT_COMPLETED and MY_PACKAGE_REPLACED start
 * the relay when "Start on boot" is enabled; USER_PRESENT revives a relay that
 * was killed while the screen was locked (a common pattern on Chinese ROMs).
 */
class BootReceiver : BroadcastReceiver() {

    override fun onReceive(context: Context, intent: Intent) {
        when (intent.action) {
            Intent.ACTION_BOOT_COMPLETED,
            "android.intent.action.QUICKBOOT_POWERON" -> {
                val prefs = context.getSharedPreferences(KeepAlive.PREFS, Context.MODE_PRIVATE)
                if (prefs.getBoolean("start_on_boot", false)) {
                    try {
                        RelayControl.start(context)
                    } catch (_: Exception) {
                    }
                }
            }

            // App updated: the process was killed by the installer. Revive the
            // relay so the (re-extracted) new core starts right away.
            Intent.ACTION_MY_PACKAGE_REPLACED -> {
                if (RelayControl.wanted(context)) {
                    try {
                        RelayControl.start(context)
                    } catch (_: Exception) {
                    }
                }
            }

            Intent.ACTION_USER_PRESENT -> {
                if (RelayControl.wanted(context)) {
                    try {
                        RelayControl.start(context)
                    } catch (_: Exception) {
                    }
                }
            }

            else -> return
        }
    }
}
