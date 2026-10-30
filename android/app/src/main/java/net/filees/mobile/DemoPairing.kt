package net.filees.mobile

import android.annotation.SuppressLint
import android.content.Context
import android.provider.Settings
import androidbind.Androidbind
import org.json.JSONObject
import java.net.UnknownHostException
import java.util.UUID

/**
 * The two kinds of pairing code share one entry. A desktop's code carries a
 * token; the demo server's public code (implementation notes (not distributed))
 * carries none and the server issues one against this installation.
 */
object DemoPairing {
    /** Pairs from a parsed code. Returns why the demo server refused, or null once paired. */
    fun pair(context: Context, code: JSONObject, address: String, hostKey: String): String? {
        val storeDir = context.filesDir.absolutePath
        if (!code.optBoolean("demo", false)) {
            Androidbind.pairJSON(storeDir, address, hostKey, code.getString("token"))
            return null
        }
        // A public code names the server by host; Go's resolver often fails on mobile data.
        val dial = try {
            DialAddress.resolve(address)
        } catch (_: UnknownHostException) {
            address
        }
        val result = JSONObject(Androidbind.pairDemoJSON(storeDir, dial, hostKey, installationUid(context)))
        return refusalMessage(context, result.getString("status"))
    }

    private fun refusalMessage(context: Context, status: String): String? = when (status) {
        "paired" -> null
        "demo_installation_used" -> context.getString(R.string.demo_refused_used)
        "demo_phone_active" -> context.getString(R.string.demo_refused_active)
        "demo_address_cooling_down" -> context.getString(R.string.demo_refused_address)
        "demo_capacity" -> context.getString(R.string.demo_refused_capacity)
        "demo_request_pending" -> context.getString(R.string.demo_refused_pending)
        else -> context.getString(R.string.error_pair)
    }

    // ANDROID_ID survives a reinstall, unlike anything the app stores, and that is
    // the point of the gate. The server only ever sees it derived, and keeps a keyed
    // hash of that.
    @SuppressLint("HardwareIds")
    private fun installationUid(context: Context): String {
        val androidId = Settings.Secure.getString(context.contentResolver, Settings.Secure.ANDROID_ID)
            ?: throw IllegalStateException("no ANDROID_ID")
        return UUID.nameUUIDFromBytes("filees-demo-phone:$androidId".toByteArray()).toString()
    }
}
