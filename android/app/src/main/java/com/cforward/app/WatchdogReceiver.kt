package com.cforward.app

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent

/**
 * Alarm trampoline: revives the relay when it should be running, then chains
 * the next watchdog check.
 */
class WatchdogReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (RelayControl.wanted(context)) {
            try {
                RelayControl.start(context)
            } catch (_: Exception) {
                // background start restriction; the chain is re-armed below
            }
            KeepAlive.schedule(context)
        } else {
            KeepAlive.cancel(context)
        }
    }
}
