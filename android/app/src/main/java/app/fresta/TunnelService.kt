package app.fresta

import android.app.ActivityManager
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.content.pm.PackageManager
import android.content.pm.ServiceInfo
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.net.Network
import android.net.NetworkRequest
import android.net.VpnService
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.ParcelFileDescriptor
import android.os.PowerManager
import androidx.core.content.ContextCompat
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.MainScope
import kotlinx.coroutines.delay
import kotlinx.coroutines.cancel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.drop
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.launch
import kotlin.concurrent.thread

/** The low-importance channel shared by the tunnel and linking notifications. */
fun ensureChannel(c: Context) {
    val manager = c.getSystemService(NotificationManager::class.java)
    if (manager.getNotificationChannel(TunnelService.CHANNEL) == null) {
        manager.createNotificationChannel(
            NotificationChannel(TunnelService.CHANNEL, c.getString(R.string.notif_channel), NotificationManager.IMPORTANCE_LOW)
        )
    }
}

/** Owns the VPN interface and keeps the tunnel alive while the app is in the background. */
class TunnelService : VpnService() {
    private val scope = MainScope()
    private var watching = false
    private var lastStartId = 0

    // Everything the network callbacks touch is main-thread only: they are registered with the main handler.
    private val main = Handler(Looper.getMainLooper())

    // This app's traffic stays outside the VPN, so its own network is the real one (Wi-Fi, mobile data).
    // When that becomes another network the call carrying the tunnel is bound to the old one: say so, and
    // it is replaced at once.
    private var network: Network? = null
    private var movedPending = false // the network changed: reconnect once things settle
    private var lastKind = "" // of the network, see networkKind

    // The callbacks only say when to look. A default-network callback would also report this app's own VPN
    // as the new network (Android shows a VPN to the app that made it, even an app kept out of it), and
    // the tunnel would be dropped a second after every connect.
    private val networkWatch = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(n: Network) = look()
        override fun onLost(n: Network) = look()
        override fun onCapabilitiesChanged(n: Network, caps: NetworkCapabilities) = look()
    }

    /** Called often (each change of signal strength): only another network, or another kind, counts. */
    private fun look() {
        val now = try {
            getSystemService(ConnectivityManager::class.java).activeNetwork
        } catch (_: Exception) {
            null
        }
        val kind = networkKind()
        if ((now == null || now == network) && kind == lastKind) return
        val moved = now != null && now != network
        if (now != null) network = now
        lastKind = kind
        react(moved)
    }
    /** The interfaces of the hotspot, USB or Bluetooth sharing that is on. Android tells everybody, at once and on each change. */
    private val hotspots = MutableStateFlow(emptyList<String>())
    private val hotspotWatch = object : BroadcastReceiver() {
        override fun onReceive(c: Context, i: Intent) {
            hotspots.value = i.getStringArrayListExtra("tetherArray").orEmpty()
        }
    }
    private var changeJob: Job? = null
    private var watchingNetwork = false

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        // Before the stop branch, so stopSelf(lastStartId) is not ignored after the Disconnect button.
        lastStartId = startId
        if (intent?.action == ACTION_STOP) {
            Vpn.init(this)
            Vpn.stop()
            // Nothing running (e.g. a stale notification button): do not keep the service around.
            if (Vpn.ui.value.status == Status.Idle) stopSelf(startId)
            return START_NOT_STICKY
        }
        val note = notification(getString(R.string.home_connecting), "")
        try {
            if (Build.VERSION.SDK_INT >= 34) {
                // The first kind is only allowed to the phone's current VPN app.
                startForeground(
                    NOTE_ID, note,
                    if (Prefs.beside(this)) ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE
                    else ServiceInfo.FOREGROUND_SERVICE_TYPE_SYSTEM_EXEMPTED,
                )
            } else {
                startForeground(NOTE_ID, note)
            }
        } catch (e: RuntimeException) {
            // A restart by Android after the VPN permission went to another app: not allowed from the background.
            if (intent != null) throw e
            stopSelf(startId)
            return START_NOT_STICKY
        }
        Vpn.init(this)

        // A mode in the intent is the user's Connect; without one Android restarted the service by itself.
        val asked = intent?.getStringExtra(EXTRA_MODE)
        // Connect was tapped twice: the second one would end the first.
        if (watching && asked != null && Vpn.ui.value.status != Status.Idle && Vpn.ui.value.status != Status.Paused) return START_STICKY
        getSystemService(NotificationManager::class.java).cancel(OVER_ID)
        val mode = asked ?: Vpn.defaultMode(this)
        if (wrongNetwork()) {
            Vpn.startPaused(mode)
        } else if (!buildAndStart(mode, byUser = asked != null)) {
            return START_NOT_STICKY
        }

        if (!watchingNetwork) {
            try {
                network = getSystemService(ConnectivityManager::class.java).activeNetwork // with none, the first to come is news
                getSystemService(ConnectivityManager::class.java).registerNetworkCallback(
                    // The builder's defaults leave VPNs out.
                    NetworkRequest.Builder().addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET).build(),
                    networkWatch, main,
                )
                watchingNetwork = true
            } catch (_: Exception) {
                // without it a change of network is still noticed, a few seconds later
            }
        }
        if (!watching) {
            watching = true
            ContextCompat.registerReceiver(this, hotspotWatch, IntentFilter("android.net.conn.TETHER_STATE_CHANGED"), ContextCompat.RECEIVER_EXPORTED)
            scope.launch(Dispatchers.IO) {
                val running = Vpn.ui.map { it.status != Status.Idle && it.status != Status.Paused }
                combine(running, Vpn.rootShare, hotspots) { runs, on, list -> if (runs && on && !Prefs.beside(this@TunnelService)) list else emptyList() }
                    .distinctUntilChanged().collect { RootShare.set(this@TunnelService, it) }
            }
            // Changing the setting while the tunnel runs takes effect at once.
            scope.launch { Vpn.ui.map { it.networks }.distinctUntilChanged().drop(1).collect { react(false, now = true) } }
            scope.launch {
                val power = getSystemService(PowerManager::class.java)
                var shown = ""
                // The rates change about once a second while connected, and so does the notification,
                // except for nobody: with the screen off only a new title is worth waking the system for.
                Vpn.ui.map { Note(it.status, if (it.mode == "call" && it.files) "call+files" else it.mode, it.downRate, it.upRate, it.networks, it.bare) }.distinctUntilChanged().collect { n ->
                    if (n.status == Status.Idle) {
                        // Nothing else says that the phone is on its normal connection again.
                        val error = Vpn.ui.value.error
                        if (error.isNotEmpty() && !inFront()) tell(this@TunnelService, OVER_ID, error)
                        // Only the latest start id, so a newer start on this instance survives.
                        stopForeground(STOP_FOREGROUND_REMOVE)
                        stopSelf(lastStartId)
                    } else {
                        val mode = modeText(n.mode)
                        val title = when {
                            n.status == Status.Paused -> waitingText(n.networks)
                            n.bare -> getString(R.string.home_bare)
                            mode.isEmpty() -> statusText(n.status)
                            else -> statusText(n.status) + " · " + mode
                        }
                        if (title == shown && !power.isInteractive) return@collect
                        shown = title
                        val speed = if (n.status == Status.Connected) "↓ ${rate(n.down)}   ↑ ${rate(n.up)}" else ""
                        getSystemService(NotificationManager::class.java).notify(NOTE_ID, notification(title, speed))
                        // A pause can end while the phone already is on a chosen network again (it moved during the pause).
                        if (n.status == Status.Paused) react(false, now = true)
                    }
                }
            }
        }
        // Killed for memory: Android starts the service again, without an intent. Without this the tunnel would
        // stay down, and the phone on its normal connection, until somebody noticed.
        return START_STICKY
    }

    /**
     * Builds the VPN interface (null when that failed: the error is reported and the service is stopping).
     */
    private fun establishTun(): ParcelFileDescriptor? {
        var setupError: String? = null
        val tun = try {
            Builder().apply {
                setSession(getString(R.string.app_name))
                setMtu(1500)
                // IPv4 only. The tunnel's exit is the server, and a server without
                // IPv6 cannot reach an IPv6 address: sites that have one (Google,
                // YouTube) would connect and then get nothing. With no IPv6 address
                // or route here Android blocks IPv6 for the apps in the VPN, so
                // they use IPv4 at once and nothing goes around the tunnel.
                addAddress(ADDRESS, 32)
                addRoute("0.0.0.0", 0)
                addDnsServer("1.1.1.1")
                addDnsServer("8.8.8.8")
                // This app's own connections go straight out, not back into the tunnel;
                // so do the apps the user chose. WhatsApp is an app like any other, also
                // when the tunnel goes through it: the phone gets none of those messages.
                for (pkg in Prefs.excluded(this@TunnelService) + packageName) {
                    try {
                        addDisallowedApplication(pkg)
                    } catch (_: PackageManager.NameNotFoundException) {
                    }
                }
            }.establish()
        } catch (e: Exception) {
            setupError = e.message ?: e.javaClass.simpleName
            null
        }
        if (tun == null) {
            // null from establish() means no consent; an exception is a setup problem.
            val text = if (setupError == null) getString(R.string.error_vpn_permission) else getString(R.string.error_vpn_setup, setupError)
            Vpn.onState("stopped", text)
            stopForeground(STOP_FOREGROUND_REMOVE)
            stopSelf()
        }
        return tun
    }

    /**
     * Builds the VPN interface and starts the Go tunnel; also how a paused tunnel comes back.
     * False when the interface could not be built: the error is reported and the service is stopping.
     */
    private fun buildAndStart(mode: String, byUser: Boolean): Boolean {
        val fd = if (Prefs.beside(this)) -1 else (establishTun() ?: return false).detachFd()
        refreshResolvers()
        Vpn.start(fd, mode, byUser)
        return true
    }

    /** On a network of a kind the user did not choose. Having no network at all is not that. */
    private fun wrongNetwork(): Boolean {
        val want = Prefs.networks(this)
        val kind = networkKind()
        return want != "any" && (kind == "mobile" || kind == "wifi") && kind != want
    }

    /**
     * The network situation may have changed (or the setting did). Main thread only.
     * Coming back to the chosen kind is the moment that counts: the interface and the tunnel start at once, so
     * the phone's requests wait inside the VPN instead of leaking out. Leaving it, and a move to another
     * network, wait for the last change of a burst; [now] (the setting changed) does not wait.
     */
    private fun react(moved: Boolean, now: Boolean = false) {
        movedPending = movedPending || moved
        changeJob?.cancel()
        if (Vpn.ui.value.status == Status.Paused) {
            // Having no network at all is no reason to come back: there is nothing to connect over.
            if (!wrongNetwork() && networkKind() != "none") {
                movedPending = false
                buildAndStart(Vpn.defaultMode(this), byUser = false)
            }
        } else if (now) {
            settle()
        } else {
            changeJob = scope.launch {
                delay(1000)
                settle()
            }
        }
    }

    /** Pauses a running tunnel on the wrong kind of network, or makes it reconnect after the phone moved. */
    private fun settle() {
        val moved = movedPending
        movedPending = false
        when (Vpn.ui.value.status) {
            Status.Idle, Status.Paused -> {}
            else -> if (wrongNetwork()) {
                Vpn.pause()
            } else if (moved) {
                refreshResolvers()
                Vpn.networkChanged()
            }
        }
    }

    /** Tells the tunnel which DNS servers the real network has: DNS mode sends its queries through them. */
    private fun refreshResolvers() {
        val csv = try {
            val cm = getSystemService(ConnectivityManager::class.java)
            cm.getLinkProperties(cm.activeNetwork)?.dnsServers.orEmpty()
                .filter { !it.isLinkLocalAddress } // IPv6 ones too: some mobile networks have no others
                .mapNotNull { it.hostAddress }
                .joinToString(",")
        } catch (_: Exception) {
            ""
        }
        Vpn.setResolvers(csv)
    }

    private fun statusText(status: Status): String = when (status) {
        Status.Connected -> getString(R.string.home_connected)
        Status.Reconnecting -> getString(R.string.home_reconnecting)
        else -> getString(R.string.home_connecting)
    }

    private fun waitingText(networks: String): String = getString(
        when (networks) {
            "mobile" -> R.string.home_waiting_mobile
            "wifi" -> R.string.home_waiting_wifi
            else -> R.string.home_connecting // "any" never waits; only seen for a moment while the setting changes
        }
    )

    private data class Note(val status: Status, val mode: String, val down: Long, val up: Long, val networks: String, val bare: Boolean)

    private fun modeText(mode: String): String = when (mode) {
        "call" -> getString(R.string.mode_call)
        "call+files" -> getString(R.string.mode_call_files)
        "files" -> getString(R.string.mode_files)
        "text" -> getString(R.string.mode_text)
        "https" -> getString(R.string.mode_https)
        "dns" -> getString(R.string.mode_dns)
        else -> "" // not settled yet
    }

    private fun notification(title: String, text: String): Notification {
        ensureChannel(this)
        val open = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java), PendingIntent.FLAG_IMMUTABLE
        )
        val stop = PendingIntent.getService(
            this, 1, Intent(this, TunnelService::class.java).setAction(ACTION_STOP), PendingIntent.FLAG_IMMUTABLE
        )
        return Notification.Builder(this, CHANNEL)
            .setSmallIcon(R.drawable.ic_stat)
            .setContentTitle(title)
            .setContentText(text)
            .setContentIntent(open)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setShowWhen(false)
            .addAction(Notification.Action.Builder(null, getString(R.string.notif_disconnect), stop).build())
            .build()
    }

    /** Whether the user has the app open. */
    private fun inFront(): Boolean {
        val me = ActivityManager.RunningAppProcessInfo()
        ActivityManager.getMyMemoryState(me)
        return me.importance <= ActivityManager.RunningAppProcessInfo.IMPORTANCE_FOREGROUND
    }

    /** The user turned the VPN off from system settings, or another VPN took over. */
    override fun onRevoke() {
        if (!Prefs.beside(this)) Vpn.stop()
        super.onRevoke()
    }

    override fun onDestroy() {
        if (watchingNetwork) {
            try {
                getSystemService(ConnectivityManager::class.java).unregisterNetworkCallback(networkWatch)
            } catch (_: Exception) {
            }
        }
        if (watching) unregisterReceiver(hotspotWatch)
        scope.cancel()
        thread { RootShare.stop() } // it may be waiting for the user's answer
        if (Vpn.ui.value.status != Status.Idle) Vpn.stop()
        super.onDestroy()
    }

    companion object {
        const val ACTION_STOP = "app.fresta.STOP"
        const val EXTRA_MODE = "mode"
        const val CHANNEL = "connection"
        /** This phone's own, inside the VPN. */
        const val ADDRESS = "10.66.0.2"
        private const val NOTE_ID = 1
        private const val OVER_ID = 3 // 2 is KeepJob's
    }
}

/** Whether the phone has a VPN on, this app's or another one's. */
fun Context.hasVpn(): Boolean = try {
    val cm = getSystemService(ConnectivityManager::class.java)
    @Suppress("DEPRECATION") // its replacement only tells of changes
    cm.allNetworks.any { cm.getNetworkCapabilities(it)?.hasTransport(NetworkCapabilities.TRANSPORT_VPN) == true }
} catch (_: Exception) {
    true // unknown: raise no alarm
}

/** Android tried this network and did not get to the internet: a Wi-Fi that wants the user to sign in, or blocks it. */
fun Context.noInternet(): Boolean = try {
    val cm = getSystemService(ConnectivityManager::class.java)
    cm.getNetworkCapabilities(cm.activeNetwork)?.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED) == false
} catch (_: Exception) {
    false
}

/** The kind of network the phone is on: "mobile", "wifi" (anything else), "none", or "?". This app is outside its own VPN, so it is never that. */
fun Context.networkKind(): String {
    try {
        val cm = getSystemService(ConnectivityManager::class.java)
        val caps = cm.getNetworkCapabilities(cm.activeNetwork ?: return "none") ?: return "none"
        return if (caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR)) "mobile" else "wifi"
    } catch (_: Exception) {
        return "?" // never crash on a system service: treated as allowed
    }
}
