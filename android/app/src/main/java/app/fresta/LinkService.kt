package app.fresta

import android.app.Notification
import android.app.Service
import android.content.Intent
import android.content.pm.ServiceInfo
import android.os.Build
import android.os.IBinder
import kotlinx.coroutines.Job
import kotlinx.coroutines.MainScope
import kotlinx.coroutines.cancel
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch

/**
 * Runs only while linking: the user leaves the app to type the code into WhatsApp, and
 * without a foreground service Android freezes this process and the connection stalls.
 */
class LinkService : Service() {
    private val scope = MainScope()
    private var waiting: Job? = null

    // Also from onCreate: a service stopped almost at once must still have called startForeground.
    override fun onCreate() {
        super.onCreate()
        goForeground()
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        goForeground()
        // By itself, not by stopService: that can come before Android has made the service, and then ends the app.
        waiting?.cancel()
        waiting = scope.launch {
            Vpn.linking.first { !it.busy }
            stopSelf()
        }
        return START_NOT_STICKY
    }

    private fun goForeground() {
        ensureChannel(this)
        val note = Notification.Builder(this, TunnelService.CHANNEL)
            .setSmallIcon(R.drawable.ic_stat)
            .setContentTitle(getString(R.string.app_name))
            .setContentText(getString(R.string.link_notification))
            .setOngoing(true)
            .build()
        if (Build.VERSION.SDK_INT >= 34) {
            startForeground(1001, note, ServiceInfo.FOREGROUND_SERVICE_TYPE_SHORT_SERVICE)
        } else {
            startForeground(1001, note)
        }
    }

    // The system gives short services about three minutes; linking is shorter, but must not crash if exceeded.
    override fun onTimeout(startId: Int) {
        stopSelf()
    }

    override fun onDestroy() {
        scope.cancel()
        super.onDestroy()
    }

    override fun onBind(intent: Intent?): IBinder? = null
}
