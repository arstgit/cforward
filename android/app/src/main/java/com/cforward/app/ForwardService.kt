package com.cforward.app

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Intent
import android.content.pm.ServiceInfo
import android.os.Build
import android.os.IBinder
import android.util.Log
import org.json.JSONObject
import java.io.File
import java.io.IOException
import java.net.HttpURLConnection
import java.net.URL

/**
 * Foreground service that runs the cforward Go binary as a child process and
 * restarts it if it dies. The Go binary, cfst and ip.txt live in the app's
 * private files dir (assets are extracted once on first start).
 */
class ForwardService : Service() {

    companion object {
        private const val TAG = "cforward"
        private const val NOTIF_ID = 1

        // Power: refresh the notification at most every 30s and only on change.
        private const val NOTIF_INTERVAL_MS = 30_000L
        // While the core is still booting ("starting…"), retry this often so the
        // transient state ends quickly instead of lingering for the full 30s.
        private const val STARTING_INTERVAL_MS = 3_000L

        /** True while this service instance is alive (used by nothing critical; debug/UI aid). */
        @Volatile var running = false
            private set
    }

    private var process: Process? = null
    @Volatile private var processStartedAt = 0L
    private var stopping = false
    @Volatile private var notifStopping = false
    private var notifThread: Thread? = null
    @Volatile private var lastNotifText: String? = null
    private var adminUnreachableSince = 0L
    private var adminWarned = false

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        val nm = getSystemService(NotificationManager::class.java)
        nm.createNotificationChannel(
            NotificationChannel("cforward", "cforward relay", NotificationManager.IMPORTANCE_LOW)
        )
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        stopping = false
        notifStopping = false
        try {
            // Android 14+ (API 34) REQUIRES startForeground with a foreground
            // service type matching the manifest, otherwise the app crashes with
            // MissingForegroundServiceTypeException.
            val initial = buildNotification(getString(R.string.notif_starting))
            when {
                Build.VERSION.SDK_INT >= 34 ->
                    startForeground(NOTIF_ID, initial, ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE)
                Build.VERSION.SDK_INT >= 29 ->
                    startForeground(NOTIF_ID, initial, 0)
                else ->
                    startForeground(NOTIF_ID, initial)
            }
            extractAssets()
            writeConfig()
            startProcess()
            startNotifUpdates()
            KeepAlive.schedule(this) // chain the watchdog while the relay is wanted
            running = true
            // Keep the watchdog chain alive: it revives us within seconds if the
            // system kills the process, at negligible battery cost.
            KeepAlive.schedule(this)
        } catch (e: Exception) {
            Log.e(TAG, "start failed", e)
            writeLog("start failed: ${e}")
        }
        return START_STICKY
    }

    override fun onDestroy() {
        stopping = true
        notifStopping = true
        running = false
        process?.destroy()
        process = null
        // If the relay should be running, come back within seconds (the system
        // may have killed us; a user stop clears the "wanted" flag first).
        if (RelayControl.wanted(this)) {
            KeepAlive.schedule(this, KeepAlive.QUICK_MS)
        }
        super.onDestroy()
    }

    /** Swiping the app away must not take the relay down: re-arm a quick check. */
    override fun onTaskRemoved(rootIntent: Intent?) {
        if (RelayControl.wanted(this)) {
            KeepAlive.schedule(this, KeepAlive.QUICK_MS)
        }
        super.onTaskRemoved(rootIntent)
    }

    // ---- notification ----

    private fun buildNotification(text: String): Notification {
        val pi = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
        return Notification.Builder(this, "cforward")
            .setSmallIcon(R.drawable.ic_launcher_foreground)
            .setContentTitle(getString(R.string.notif_title))
            .setContentText(text)
            .setContentIntent(pi)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .build()
    }

    /**
     * Refreshes the notification with live pool stats. While the core is still
     * booting ("starting…"), retries every 3s; once stats flow, settles into
     * the 30s cadence. Updates are skipped when the text is unchanged.
     */
    private fun startNotifUpdates() {
        if (notifThread != null) return
        notifThread = Thread {
            while (!notifStopping) {
                val text = fetchSummary()
                val starting = text == getString(R.string.notif_starting)
                noteAdminState(starting)
                if (text != lastNotifText) {
                    lastNotifText = text
                    try {
                        getSystemService(NotificationManager::class.java)
                            .notify(NOTIF_ID, buildNotification(text))
                    } catch (_: Exception) {
                    }
                }
                try {
                    Thread.sleep(if (starting) STARTING_INTERVAL_MS else NOTIF_INTERVAL_MS)
                } catch (_: InterruptedException) {
                    return@Thread
                }
            }
        }.apply { isDaemon = true; start() }
    }

    /**
     * Diagnoses a permanently unreachable admin endpoint (the relay may still
     * work): logs once per episode after 90s, e.g. port 18080 occupied.
     */
    private fun noteAdminState(starting: Boolean) {
        if (!starting) {
            adminUnreachableSince = 0L
            adminWarned = false
            return
        }
        val now = System.currentTimeMillis()
        if (adminUnreachableSince == 0L) {
            adminUnreachableSince = now
        } else if (!adminWarned && now - adminUnreachableSince > 90_000) {
            adminWarned = true
            writeLog("admin endpoint unreachable for >90s while the process is alive — is port 18080 occupied?")
        }
    }

    private fun fetchSummary(): String {
        return try {
            val conn = URL("http://127.0.0.1:18080/status").openConnection() as HttpURLConnection
            conn.connectTimeout = 1500
            conn.readTimeout = 1500
            val body = conn.inputStream.bufferedReader().readText()
            conn.disconnect()
            // Lenient parse: an older core may lack newer fields (e.g. "verified").
            // A valid response always means the relay is running — never show
            // "starting…" just because a field is missing.
            val j = JSONObject(body)
            val pool = j.optJSONObject("pool")
            val size = pool?.optInt("size", -1) ?: -1
            if (pool == null || size < 0) {
                getString(R.string.notif_running_nodata)
            } else {
                val verified = pool.optInt(
                    "verified", pool.optJSONArray("verified_ips")?.length() ?: 0
                )
                getString(R.string.notif_stats, size, verified, j.optInt("active_conns", 0))
            }
        } catch (e: Exception) {
            if (process?.isAlive != true) {
                getString(R.string.notif_stopped)
            } else if (System.currentTimeMillis() - processStartedAt > 60_000) {
                // Alive but the admin endpoint stays unreachable: the relay may
                // still be serving; don't claim "starting" forever.
                getString(R.string.notif_running_nodata)
            } else {
                getString(R.string.notif_starting)
            }
        }
    }

    // ---- files & config ----

    /**
     * Copies bundled binaries/data from assets to filesDir. Re-extraction is
     * forced whenever the app version changes, otherwise an in-place app update
     * would keep running the old core binary forever (the files already exist).
     */
    private fun extractAssets() {
        val prefs = getSharedPreferences("cforward", MODE_PRIVATE)
        val currentVersion = appVersionCode()
        val force = prefs.getInt("assets_version", 0) != currentVersion

        val pairs = listOf(
            "bin/cforward" to File(File(filesDir, "bin"), "cforward"),
            "cfst/cfst" to File(File(filesDir, "cfst"), "cfst"),
            "cfst/ip.txt" to File(File(filesDir, "cfst"), "ip.txt"),
        )
        for ((asset, out) in pairs) {
            try {
                if (force || !out.exists() || out.length() == 0L) {
                    out.parentFile?.mkdirs()
                    assets.open(asset).use { input -> out.outputStream().use { input.copyTo(it) } }
                    if (force) writeLog("assets re-extracted for app version $currentVersion: $asset")
                }
                // always force the executable bit (owner + group + other)
                out.setExecutable(true, true)
                out.setReadable(true, false)
            } catch (e: Exception) {
                Log.e(TAG, "extract $asset failed", e)
                writeLog("extract $asset failed: $e")
            }
        }
        if (force) {
            prefs.edit().putInt("assets_version", currentVersion).apply()
        }
    }

    private fun appVersionCode(): Int {
        return try {
            val pi = packageManager.getPackageInfo(packageName, 0)
            @Suppress("DEPRECATION")
            if (Build.VERSION.SDK_INT >= 28) pi.longVersionCode.toInt() else pi.versionCode
        } catch (e: Exception) {
            0
        }
    }

    /** Writes config.json from the current UI settings. */
    private fun writeConfig() {
        val prefs = getSharedPreferences("cforward", MODE_PRIVATE)
        val listenPort = prefs.getInt("listen_port", 1234)
        val cfg = """
        {
          "listen": "127.0.0.1:$listenPort",
          "target_port": ${prefs.getInt("target_port", 443)},
          "pool_file": "${File(filesDir, "pool.json").absolutePath}",
          "pool_min": ${prefs.getInt("pool_min", 100)},
          "pool_max": 200,
          "cfst_dir": "${File(filesDir, "cfst").absolutePath}",
          "cfst_dd": ${prefs.getBoolean("cfst_dd", true)},
          "debug": ${prefs.getBoolean("debug", false)},
          "dead_skip": "60s",
          "admin_addr": "127.0.0.1:18080"
        }
        """.trimIndent()
        File(filesDir, "config.json").writeText(cfg)
    }

    // ---- process ----

    @Synchronized
    private fun startProcess() {
        if (process?.isAlive == true) return
        killStrayCores()
        val bin = File(filesDir, "bin/cforward").absolutePath
        val cfg = File(filesDir, "config.json").absolutePath
        val log = File(filesDir, "cforward.log")
        val args = listOf("-config", cfg)

        // Some hardened ROMs block execve() of binaries in the app data dir
        // (SELinux: no execute_no_trans on app_data_file). Fall back to loading
        // the static PIE via /system/bin/linker64, which only needs read+mmap.
        process = startWithFallback(bin, args, log)
        if (process != null) processStartedAt = System.currentTimeMillis()
        if (process == null) {
            val diag = StringBuilder("exec failed (direct + linker64)\n")
            diag.append("canExecute=").append(File(bin).canExecute())
            diag.append(" perms=").append(permsOf(File(bin)))
            diag.append("\n").append(lsLZ(File(bin)))
            writeLog(diag.toString())
            return
        }
        monitor()
    }

    /**
     * Kills leftover "cforward" processes from earlier runs. App updates and
     * force-stops can orphan the native core; a stray holds :1234 and :18080,
     * making the new core fail to bind while stale state poisons the UI.
     * Sends SIGTERM so the stray flushes pool.json before exiting.
     */
    private fun killStrayCores() {
        try {
            val ps = Runtime.getRuntime().exec(arrayOf("/system/bin/ps", "-A", "-o", "PID,NAME"))
            val out = ps.inputStream.bufferedReader().readText()
            ps.waitFor()
            for (line in out.lineSequence()) {
                val parts = line.trim().split(Regex("\\s+"))
                if (parts.size < 2 || parts[1] != "cforward") continue
                val pid = parts[0].toIntOrNull() ?: continue
                try {
                    Runtime.getRuntime()
                        .exec(arrayOf("/system/bin/kill", "-TERM", pid.toString()))
                        .waitFor()
                    writeLog("killed stray core pid=$pid")
                } catch (e: Exception) {
                    writeLog("stray core kill failed pid=$pid: $e")
                }
            }
        } catch (e: Exception) {
            writeLog("stray core scan failed: $e")
        }
    }

    private fun startWithFallback(bin: String, args: List<String>, log: File): Process? {
        // 1) direct execve
        try {
            val pb = ProcessBuilder(listOf(bin) + args)
            pb.redirectErrorStream(true)
            pb.redirectOutput(ProcessBuilder.Redirect.appendTo(log))
            return pb.start()
        } catch (e: IOException) {
            writeLog("direct exec failed (${e}); retrying via linker64")
        }
        // 2) linker64 manual load (bypasses execute_no_trans)
        try {
            val pb = ProcessBuilder(listOf("/system/bin/linker64", bin) + args)
            pb.redirectErrorStream(true)
            pb.redirectOutput(ProcessBuilder.Redirect.appendTo(log))
            val p = pb.start()
            writeLog("started via /system/bin/linker64")
            return p
        } catch (e: IOException) {
            Log.e(TAG, "linker64 exec failed", e)
        }
        return null
    }

    /** Waits for the process; restarts it (with a short backoff) unless we are stopping. */
    private fun monitor() {
        val p = process ?: return
        Thread {
            try {
                p.waitFor()
            } catch (_: InterruptedException) {
                return@Thread
            }
            if (stopping) return@Thread
            Thread.sleep(3000)
            if (!stopping) startProcess()
        }.apply { isDaemon = true; start() }
    }

    private fun permsOf(f: File): String {
        return try {
            java.nio.file.Files.getPosixFilePermissions(f.toPath()).toString()
        } catch (e: Exception) {
            "n/a (${e})"
        }
    }

    private fun lsLZ(f: File): String {
        return try {
            val p = Runtime.getRuntime().exec(
                arrayOf("/system/bin/ls", "-lZ", f.absolutePath)
            )
            p.inputStream.bufferedReader().readText().trim()
        } catch (e: Exception) {
            "ls -lZ failed: ${e}"
        }
    }

    private fun writeLog(msg: String) {
        try {
            File(filesDir, "cforward.log").appendText(msg + "\n")
        } catch (_: Exception) {
        }
    }
}
