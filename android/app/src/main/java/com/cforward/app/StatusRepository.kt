package com.cforward.app

import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import org.json.JSONArray
import org.json.JSONObject
import java.net.HttpURLConnection
import java.net.URL

/** One IP row (from the verified list or the top ranking). */
data class IpStat(
    val ip: String,
    val score: Double,
    val lat: Double,
    val speed: Double,
    val successes: Int,
    val verified: Boolean = false,
)

/** Snapshot of the Go core's admin /status response. */
data class StatusSnapshot(
    val poolSize: Int,
    val poolMin: Int,
    val verifiedCount: Int,
    val conns: Int,
    val cfstRunning: Boolean,
    val listen: String,
    val verifiedIps: List<IpStat>,
    val activeIps: List<String>,
)

/**
 * Reads the relay core's admin endpoint (127.0.0.1:18080/status).
 * Returns null when the core is not running (endpoint unreachable).
 */
class StatusRepository {

    suspend fun fetch(): StatusSnapshot? = withContext(Dispatchers.IO) {
        try {
            val conn = (URL(ENDPOINT).openConnection() as HttpURLConnection).apply {
                connectTimeout = 2000
                readTimeout = 2000
            }
            val body = conn.inputStream.bufferedReader().use { it.readText() }
            conn.disconnect()
            parse(JSONObject(body))
        } catch (e: Exception) {
            null
        }
    }

    private fun parse(j: JSONObject): StatusSnapshot {
        val pool = j.getJSONObject("pool")

        val verifiedArr = pool.optJSONArray("verified_ips") ?: JSONArray()
        val verified = ArrayList<IpStat>(verifiedArr.length())
        for (i in 0 until verifiedArr.length()) {
            val e = verifiedArr.getJSONObject(i)
            verified.add(
                IpStat(
                    ip = e.getString("ip"),
                    score = e.optDouble("score"),
                    lat = e.optDouble("lat"),
                    speed = e.optDouble("speed"),
                    successes = e.optInt("successes"),
                    verified = true,
                )
            )
        }

        val segArr = j.optJSONArray("active_segments") ?: JSONArray()
        val active = ArrayList<String>(segArr.length())
        for (i in 0 until segArr.length()) {
            active.add(segArr.getJSONObject(i).optString("ip"))
        }

        return StatusSnapshot(
            poolSize = pool.getInt("size"),
            poolMin = pool.optInt("min"),
            verifiedCount = pool.optInt("verified"),
            conns = j.optInt("active_conns"),
            cfstRunning = j.getJSONObject("cfst").optBoolean("running"),
            listen = j.optString("listen"),
            verifiedIps = verified,
            activeIps = active,
        )
    }

    companion object {
        private const val ENDPOINT = "http://127.0.0.1:18080/status"
    }
}
