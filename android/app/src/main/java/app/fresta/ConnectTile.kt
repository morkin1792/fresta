package app.fresta

import android.annotation.SuppressLint
import android.app.PendingIntent
import android.app.StatusBarManager
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.graphics.drawable.Icon
import android.net.VpnService
import android.os.Build
import android.service.quicksettings.Tile
import android.service.quicksettings.TileService
import androidx.annotation.RequiresApi
import kotlinx.coroutines.Job
import kotlinx.coroutines.MainScope
import kotlinx.coroutines.cancel
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.launch

/** The button in Android's quick settings: connects and disconnects without opening the app. */
class ConnectTile : TileService() {
    private val scope = MainScope()
    private var showing: Job? = null

    override fun onCreate() {
        super.onCreate()
        Vpn.init(this)
    }

    /** The panel is open: keep the button up to date until it closes. */
    override fun onStartListening() {
        showing?.cancel()
        showing = scope.launch { Vpn.ui.map { it.status }.distinctUntilChanged().collect(::show) }
    }

    override fun onStopListening() {
        showing?.cancel()
    }

    override fun onDestroy() {
        scope.cancel()
        super.onDestroy()
    }

    override fun onClick() {
        scope.launch {
            // Right after the process started it is not known yet whether WhatsApp is linked.
            val ui = Vpn.ui.first { it.ready }
            if (ui.status != Status.Idle) {
                Vpn.stop()
                return@launch
            }
            val tile = this@ConnectTile
            val setUp = ui.linked || Prefs.dnsCode(tile).isNotEmpty()
            // Android asks for the VPN permission on a screen of the app. prepare() would switch off the other VPN app.
            val allowed = Prefs.beside(tile) || VpnService.prepare(tile) == null
            if (!setUp || !allowed) return@launch openApp()
            try {
                // Without a mode the app picks the way by itself: nobody is looking at it to be asked.
                startForegroundService(Intent(tile, TunnelService::class.java))
            } catch (_: IllegalStateException) {
                openApp() // Android did not let a service start from here
            }
        }
    }

    @SuppressLint("StartActivityAndCollapseDeprecated")
    private fun openApp() {
        val intent = Intent(this, MainActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        if (Build.VERSION.SDK_INT >= 34) {
            startActivityAndCollapse(PendingIntent.getActivity(this, 2, intent, PendingIntent.FLAG_IMMUTABLE))
        } else {
            @Suppress("DEPRECATION")
            startActivityAndCollapse(intent)
        }
    }

    private fun show(status: Status) {
        val tile = qsTile ?: return
        tile.state = if (status == Status.Idle) Tile.STATE_INACTIVE else Tile.STATE_ACTIVE
        val text = getString(
            when (status) {
                Status.Idle -> R.string.home_idle
                Status.Connecting -> R.string.home_connecting
                Status.Connected -> R.string.home_connected
                Status.Reconnecting -> R.string.home_reconnecting
                Status.Paused -> R.string.tile_paused
            }
        )
        if (Build.VERSION.SDK_INT >= 29) tile.subtitle = text
        tile.contentDescription = getString(R.string.app_name) + ", " + text
        tile.updateTile()
    }
}

/** Android asks the user whether to add the button, and does nothing if it is there already. */
@RequiresApi(33)
fun addTile(c: Context) {
    c.getSystemService(StatusBarManager::class.java).requestAddTileService(
        ComponentName(c, ConnectTile::class.java), c.getString(R.string.app_name),
        Icon.createWithResource(c, R.drawable.ic_stat), c.mainExecutor,
    ) {}
}
