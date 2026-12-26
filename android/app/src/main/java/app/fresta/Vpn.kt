package app.fresta

import android.content.Context
import android.content.Intent
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.os.Build
import android.os.SystemClock
import android.system.OsConstants
import app.fresta.core.mobile.Listener
import app.fresta.core.mobile.Mobile
import app.fresta.core.mobile.Tunnel
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import java.net.InetSocketAddress
import java.time.LocalDate
import java.util.concurrent.Executors
import kotlin.concurrent.thread

/** Paused: the phone is on the other kind of network than the user chose; no tunnel and no VPN interface exist, the service waits to bring them back. */
enum class Status { Idle, Connecting, Connected, Reconnecting, Paused }

data class UiState(
    val ready: Boolean = false, // whether "linked" is known yet
    val linked: Boolean = false,
    val phone: String = "",
    val status: Status = Status.Idle,
    val networks: String = "any", // the "use the tunnel on" setting: any, mobile or wifi; says what a Paused tunnel waits for
    val mode: String = "", // the mode in use: https, dns, call, files or text ("auto" until Go says which one it is trying)
    val files: Boolean = false, // over a call: long downloads can have files beside it
    val dnsLevel: String = "", // how the access code got through: direct or tcp ("https"); port53, direct-dns, resolver or small ("dns")
    val error: String = "",
    val up: Long = 0,
    val down: Long = 0,
    val upRate: Long = 0, // bytes per second
    val downRate: Long = 0,
    val connectedAt: Long = 0, // SystemClock.elapsedRealtime() when this run first connected; 0 before that
    val speed: Speed? = null,
    val testing: Boolean = false,
    val notice: String = "", // version mismatch with the server: update-server or update-client; ask-number; code-used or code-expired
    val bare: Boolean = false, // connected, but the phone has no VPN (this app's or the other one), so nothing uses the tunnel
    val unlinked: Boolean = false, // WhatsApp removed this phone from the linked devices, and the user has to know
)

data class Speed(val down: Double, val up: Double, val delayMs: Int)

/** A mode that could not be established; the user picks what to do next. */
data class Fallback(val mode: String, val filesUsable: Boolean, val reason: String, val noServer: Boolean = false, val httpsTried: Boolean = false)

/** [done]: WhatsApp is linked, and the server is asked for this phone's key. */
data class Linking(val busy: Boolean = false, val done: Boolean = false, val code: String = "", val failed: Boolean = false, val detail: String = "")

/** Saved choices. */
object Prefs {
    internal fun prefs(c: Context) = c.getSharedPreferences("prefs", Context.MODE_PRIVATE)
    fun mode(c: Context): String = prefs(c).getString("mode", "auto") ?: "auto"
    fun setMode(c: Context, mode: String) = prefs(c).edit().putString("mode", mode).apply()
    fun server(c: Context): String = prefs(c).getString("server", "") ?: ""
    fun setServer(c: Context, phone: String) = prefs(c).edit().putString("server", phone.trim()).apply()
    /** The [server] that last answered, "" for the phone's own number; null if none did yet. */
    fun goodServer(c: Context): String? = prefs(c).getString("goodServer", null)
    fun setGoodServer(c: Context, phone: String) = prefs(c).edit().putString("goodServer", phone).apply()
    fun share(c: Context): Boolean = prefs(c).getBoolean("share", false)
    fun setShare(c: Context, v: Boolean) = prefs(c).edit().putBoolean("share", v).apply()
    /** On a rooted phone: the hotspot's devices go through the VPN by themselves. */
    fun rootShare(c: Context): Boolean = prefs(c).getBoolean("rootShare", false)
    fun setRootShare(c: Context, v: Boolean) = prefs(c).edit().putBoolean("rootShare", v).apply()
    fun dnsCode(c: Context): String = prefs(c).getString("dnsCode", "") ?: ""
    fun setDnsCode(c: Context, v: String) = prefs(c).edit().putString("dnsCode", v.trim()).apply()
    /** What was in use before an access code that works once, in case that one is not taken. */
    fun codeBefore(c: Context): String = prefs(c).getString("codeBefore", "") ?: ""
    fun setCodeBefore(c: Context, v: String) = prefs(c).edit().putString("codeBefore", v).apply()
    /** This phone's own key, which the server gave it, see [Vpn.onState]. */
    fun givenCode(c: Context): String = prefs(c).getString("givenCode", "") ?: ""
    fun setGivenCode(c: Context, v: String) = prefs(c).edit().putString("givenCode", v).apply()
    /** All in one step, and on the disk before the server's answer is forgotten: without it the phone has no access. */
    fun keepKey(c: Context, key: String) = prefs(c).edit().putString("givenCode", key).putString("dnsCode", key).putString("codeBefore", "").commit()
    /** Which kind of network the tunnel may run on: any, mobile or wifi. */
    fun networks(c: Context): String = prefs(c).getString("networks", "any") ?: "any"
    fun setNetworks(c: Context, v: String) = prefs(c).edit().putString("networks", v).apply()
    fun askedBattery(c: Context): Boolean = prefs(c).getBoolean("askedBattery", false)
    fun setAskedBattery(c: Context) = prefs(c).edit().putBoolean("askedBattery", true).apply()
    /** WhatsApp removed this phone from the linked devices, and it was not linked again. */
    fun unlinked(c: Context): Boolean = prefs(c).getBoolean("unlinked", false)
    fun setUnlinked(c: Context, v: Boolean) = prefs(c).edit().putBoolean("unlinked", v).apply()
    /** The server let this phone manage its clients the last time it was asked. */
    fun admin(c: Context): Boolean = prefs(c).getBoolean("admin", false)
    fun setAdmin(c: Context, v: Boolean) = prefs(c).edit().putBoolean("admin", v).apply()
    /** Packages the user keeps out of the VPN. */
    fun excluded(c: Context): Set<String> = prefs(c).getStringSet("excluded", emptySet())?.toSet() ?: emptySet()
    fun setExcluded(c: Context, v: Set<String>) = prefs(c).edit().putStringSet("excluded", v).apply()
    /** Long downloads over a call are sped up with files. */
    fun callFiles(c: Context): Boolean = prefs(c).getBoolean("callFiles", true)
    fun setCallFiles(c: Context, v: Boolean) = prefs(c).edit().putBoolean("callFiles", v).apply()
    /** Android runs one VPN at a time: on, this app leaves that place to another VPN app and offers it a proxy. */
    fun beside(c: Context): Boolean = prefs(c).getBoolean("beside", false)
    fun setBeside(c: Context, v: Boolean) = prefs(c).edit().putBoolean("beside", v).apply()
    /** The WireGuard server that the file last changed by [throughTunnel] was for. */
    fun wireGuard(c: Context): String = prefs(c).getString("wireGuard", "") ?: ""
    fun setWireGuard(c: Context, endpoint: String) = prefs(c).edit().putString("wireGuard", endpoint).apply()
    const val SHARE_PORT = 8080
}

/** WhatsApp modes need a linked phone, "https" and "dns" an access code. */
fun modeAvailable(id: String, linked: Boolean, hasDns: Boolean) = when (id) {
    "auto" -> true
    "https", "dns" -> hasDns
    else -> linked
}

/**
 * The mode the user's Connect starts: the saved one if it is still usable, else "ask", which takes the fast
 * ways (the access code, then a call) by itself; if none works, the fallback dialog lets the user knowingly
 * pick a slower one. With no way at all "dns" is passed, so Go reports why.
 */
fun resolveMode(saved: String, linked: Boolean, hasDns: Boolean): String =
    if (saved != "auto" && modeAvailable(saved, linked, hasDns)) saved else if (linked || hasDns) "ask" else "dns"

/**
 * The mode for a run the app starts by itself (resuming after a pause, or Android restarting the service):
 * the saved one if usable, else "auto", which Go works out silently (it knows which ways work on the network
 * it is on). With no way at all "dns" is passed, so Go reports why.
 */
fun automaticMode(saved: String, linked: Boolean, hasDns: Boolean): String =
    if (saved != "auto" && modeAvailable(saved, linked, hasDns)) saved else if (linked || hasDns) "auto" else "dns"

/**
 * The app's single connection to the Go tunnel. The UI and the VPN service both
 * talk to it; it publishes everything they show as state flows.
 */
object Vpn : Listener {
    val ui = MutableStateFlow(UiState())
    val fallback = MutableStateFlow<Fallback?>(null)
    val linking = MutableStateFlow(Linking())
    /** Mirrors the saved share setting, so a failed enable can flip the switch back. */
    val share = MutableStateFlow(false)
    val shareError = MutableStateFlow("")
    /** The saved setting; the VPN service watches it, see [RootShare]. */
    val rootShare = MutableStateFlow(false)
    /** The server's access code; empty when there is none. */
    val dnsCode = MutableStateFlow("")
    /** The client has all the devices it may have: these, one of which the user may choose to replace. */
    val full = MutableStateFlow<List<DeviceKey>?>(null)
    /** All that was ever used, up to this second; saved now and then. */
    val usage = MutableStateFlow(Usage())
    /** Bytes per second over the last [RATES] seconds of this run, oldest first. */
    val rates = MutableStateFlow<List<Traffic>>(emptyList())
    const val RATES = 60
    /** Asks for the link screen although an access code already opens the home screen. */
    val wantLink = MutableStateFlow(false)

    private lateinit var app: Context
    private lateinit var tunnel: Tunnel

    // Calls into Go can block for a long time (linking waits for the user), so
    // they run one at a time on their own thread.
    private val worker = Executors.newSingleThreadExecutor()
    // Bumped by every start, stop and pause, so a stop queued for an earlier run does not end a later one.
    @Volatile private var gen = 0
    // Whether the running tunnel was asked for "auto" (decides what "noserver" means).
    @Volatile private var auto = false
    // Whether it was asked for "ask", which tries HTTPS before a call.
    @Volatile private var asking = false
    // Whether the user started this run (Connect) or the app did by itself. Only a user's run may show the
    // fallback dialog: after a resume nobody is looking, and Go has already tried every way.
    @Volatile private var byUser = false
    // The server number the running tunnel was given.
    @Volatile private var server = ""
    // A Throwable escaping the single worker thread would kill it; failures that matter set state themselves.
    private fun work(block: () -> Unit) = worker.execute {
        try {
            block()
        } catch (t: Throwable) {
            // reported through state where it matters
        }
    }

    // Guards [pausing] together with the state it decides, so a "stopped" cannot slip between a user's stop and a pause.
    private val lock = Any()
    private var pausing = false

    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    private var stats: Job? = null
    // The counters as last read, guarded by [lock]. They start over with every tunnel.
    private var seen = Traffic()
    private var seenApps = emptyMap<String, Long>()
    private var seenSites = emptyMap<String, SiteUse>()
    private var recent = Recent()

    fun init(context: Context) {
        if (::tunnel.isInitialized) return
        app = context.applicationContext
        tunnel = Tunnel(app.filesDir.absolutePath, this)
        tunnel.setDevice(if (Build.MODEL.startsWith(Build.MANUFACTURER, ignoreCase = true)) Build.MODEL else Build.MANUFACTURER.replaceFirstChar { it.uppercase() } + " " + Build.MODEL)
        share.value = Prefs.share(app)
        rootShare.value = Prefs.rootShare(app)
        dnsCode.value = Prefs.dnsCode(app)
        admin.value = Prefs.admin(app)
        ui.update { it.copy(networks = Prefs.networks(app)) }
        usage.value = loadUsage(app)
        work {
            var linked = false
            var phone = ""
            try {
                linked = tunnel.linked()
                phone = tunnel.phone()
            } catch (_: Exception) {
                linked = false
            } finally {
                // Never leave the UI waiting on "ready".
                ui.update { it.copy(ready = true, linked = linked, phone = phone, unlinked = !linked && Prefs.unlinked(app)) }
                keepLater()
            }
        }
    }

    private fun keepLater() = try {
        if (ui.value.linked) KeepJob.schedule(app) else KeepJob.cancel(app)
    } catch (_: RuntimeException) { // some phones limit how many jobs there are; the app works without it
    }

    /** For [KeepJob]; blocks for some seconds. True if WhatsApp has removed this phone. */
    fun keepLinked(): Boolean {
        val gone = try {
            tunnel.keepLinked()
        } catch (_: Exception) {
            false
        }
        if (gone) setUnlinked()
        return gone
    }

    fun stopKeeping() = tunnel.stopKeeping()

    /** Saved, as the user may see it only the next time the app starts. */
    private fun setUnlinked() {
        Prefs.setUnlinked(app, true)
        ui.update { it.copy(linked = false, phone = "", unlinked = true) }
    }

    // Set by cancelLink() so the failure it causes in link() is not shown as an error.
    @Volatile private var cancelled = false

    fun link(phone: String) {
        cancelled = false
        linking.value = Linking(busy = true)
        // Keeps the process out of Android's background freeze while the user types the code in WhatsApp.
        try {
            app.startForegroundService(Intent(app, LinkService::class.java)) // ends by itself
        } catch (_: Exception) {
        }
        work {
            try {
                tunnel.link(phone, Prefs.server(app), dnsCode.value.isEmpty())
                linking.value = Linking()
                Prefs.setUnlinked(app, false)
                // Whatever the user did with an earlier access code: a new login gets its own key.
                if (dnsCode.value.isEmpty()) Prefs.setGivenCode(app, "")
                ui.update { it.copy(linked = true, phone = tunnel.phone(), unlinked = false) }
                keepLater()
                wantLink.value = false
            } catch (e: Exception) {
                // The reason is technical, but it is what tells a wrong number from a dead network.
                linking.value = if (cancelled) Linking() else Linking(failed = true, detail = e.message ?: "")
            }
        }
    }

    /** Only cancels, so it runs on the caller's thread: the worker is stuck inside tunnel.link. */
    fun cancelLink() {
        cancelled = true
        tunnel.cancelLink()
    }

    fun unlink() {
        work {
            try {
                tunnel.unlink()
            } catch (_: Exception) {
            }
            // Ask Go: unlink may have failed, so do not assume we are unlinked.
            ui.value = UiState(ready = true, linked = tunnel.linked(), phone = tunnel.phone(), networks = ui.value.networks)
            keepLater()
        }
    }

    /** The mode for a run the app starts by itself; see [automaticMode]. */
    fun defaultMode(c: Context): String {
        val linked = ui.value.let {
            // Right after a start by Android the first check may not have finished: ask Go directly.
            if (it.ready) it.linked else try { tunnel.linked() } catch (_: Exception) { false }
        }
        val code = Prefs.dnsCode(c)
        if (Mobile.isOnceCode(code)) return "auto" // it does not last long, and WhatsApp alone would not use it
        return automaticMode(Prefs.mode(c), linked, code.isNotEmpty())
    }

    fun setDnsCode(code: String) {
        val old = dnsCode.value
        if (Mobile.isOnceCode(code.trim()) && !Mobile.isOnceCode(old)) Prefs.setCodeBefore(app, old)
        Prefs.setDnsCode(app, code)
        dnsCode.value = code.trim()
    }

    /** The next start puts this phone in the place of that device, see [full]. */
    fun replace(id: String) = tunnel.setReplace(id)

    /** The DNS servers of the network the phone is on; DNS mode sends its queries through them. */
    fun setResolvers(csv: String) {
        if (!::tunnel.isInitialized) return
        try {
            tunnel.setResolvers(csv)
        } catch (_: Exception) {
        }
    }

    /** Applies at once; the Go side also remembers it for later starts. */
    fun setShare(on: Boolean) {
        Prefs.setShare(app, on)
        share.value = on
        shareError.value = ""
        work {
            try {
                tunnel.setShare(if (on) Prefs.SHARE_PORT.toLong() else 0L)
            } catch (e: Exception) {
                // E.g. the port is busy: do not leave the switch on for something that is not running.
                Prefs.setShare(app, false)
                share.value = false
                shareError.value = e.message ?: ""
            }
        }
    }

    /** Asks for root at once, while the user is looking, and stays off without it. */
    fun setRootShare(on: Boolean) {
        rootShare.value = on
        RootShare.error.value = null
        thread {
            if (on && !RootShare.allowed()) {
                rootShare.value = false
                RootShare.error.value = app.getString(R.string.root_refused)
            }
            Prefs.setRootShare(app, rootShare.value)
        }
    }

    /** The service watches [UiState.networks] and pauses or resumes the tunnel at once. */
    fun setNetworks(v: String) {
        Prefs.setNetworks(app, v)
        ui.update { it.copy(networks = v) }
    }

    /** Called by the VPN service instead of [start] when it begins on the other kind of network than the user chose. */
    fun startPaused(mode: String) {
        ui.update { it.copy(status = Status.Paused, mode = if (mode == "ask") "auto" else mode, error = "", up = 0, down = 0, connectedAt = 0) }
    }

    /** Called by the VPN service. Takes ownership of [fd], the VPN interface. [byUser]: see the field of that name. */
    fun start(fd: Int, mode: String, byUser: Boolean) {
        synchronized(lock) {
            gen++
            auto = mode == "auto"
            asking = mode == "ask"
            this.byUser = byUser
            seen = Traffic()
            seenApps = emptyMap()
            seenSites = emptyMap()
            rates.value = emptyList()
        }
        ui.update { it.copy(status = Status.Connecting, mode = if (mode == "ask") "auto" else mode, error = "", up = 0, down = 0, connectedAt = 0) }
        if (linking.value.busy) cancelLink() // it would wait for that, with the phone's traffic already held back
        work {
            try {
                tunnel.setWireGuard(Prefs.wireGuard(app))
                server = Prefs.server(app)
                val code = Prefs.dnsCode(app)
                val before = Prefs.codeBefore(app)
                tunnel.setBefore(before)
                tunnel.setCallOnly(!Prefs.callFiles(app))
                tunnel.start(
                    fd.toLong(), mode, server, code,
                    (if (Mobile.isOnceCode(code)) before else code) == Prefs.givenCode(app), // one that the user chose, or took away, stays so
                    !byUser, // the phone started, or came back to a chosen network: the first try may be too early
                    if (Prefs.share(app)) Prefs.SHARE_PORT.toLong() else 0L,
                )
            } catch (e: Exception) {
                onState("stopped", e.message ?: "")
            }
        }
    }

    /** Go hands over every socket it opens outward; the tunnel follows the phone's default network, so there is nothing to tie. */
    override fun bindSocket(fd: Long) {
        // Intentionally empty.
    }

    /** Whose connection it is that comes from the VPN interface. Android tells that to the VPN app since version 10. */
    override fun appOf(udp: Boolean, from: String, fromPort: Long, to: String, toPort: Long): Long {
        val uid = if (Build.VERSION.SDK_INT < 29) -1L else try {
            app.getSystemService(ConnectivityManager::class.java).getConnectionOwnerUid(
                if (udp) OsConstants.IPPROTO_UDP else OsConstants.IPPROTO_TCP,
                InetSocketAddress(from, fromPort.toInt()), InetSocketAddress(to, toPort.toInt()),
            ).toLong()
        } catch (_: Exception) {
            -1
        }
        // Neither an app's nor from this phone's address: from a device on the hotspot, if those are let in.
        return if (uid < 0 && from != TunnelService.ADDRESS && RootShare.active.value.isNotEmpty()) -2 else uid
    }

    /** Whether [ip] is this phone's on a network that leads to the internet, or should: a hotspot of its own is none. */
    override fun onNetwork(ip: String): Boolean = try {
        val cm = app.getSystemService(ConnectivityManager::class.java)
        @Suppress("DEPRECATION") // its replacement only tells of changes
        cm.allNetworks.any { n ->
            cm.getNetworkCapabilities(n)?.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET) == true &&
                cm.getLinkProperties(n)?.linkAddresses.orEmpty().any { it.address.hostAddress == ip }
        }
    } catch (_: Exception) {
        false // Go knows the network in use by itself
    }

    /** Runs on its own thread: the test blocks for up to 30 s and stop() must not queue behind it. */
    /** Whether to offer managing the server's clients. Only that: the server checks each time. */
    val admin = MutableStateFlow(false)

    /** See Tunnel.Manage. It waits for the server, so never on the main thread. */
    fun manage(what: String, name: String = ""): String {
        val answer = try {
            tunnel.manage(what, name)
        } catch (e: Exception) {
            if (e.message == "denied" || e.message == "old") setAdmin(false)
            throw e
        }
        setAdmin(true)
        return answer
    }

    /** The same for what anybody may ask about their own devices: "me", "move" and "drop". */
    fun mine(what: String, id: String = ""): String = tunnel.manage(what, id)

    private fun setAdmin(v: Boolean) {
        if (admin.value == v) return
        admin.value = v
        Prefs.setAdmin(app, v)
    }

    /** [asked]: by the user, and not just after connecting. */
    fun testSpeed(asked: Boolean = true) {
        var go = false
        ui.update {
            go = it.status == Status.Connected && !it.testing
            if (go) it.copy(testing = true) else it
        }
        if (!go) return
        thread {
            try {
                tunnel.speedTest(asked)
            } catch (_: Throwable) {
            } finally {
                // The "speed" state normally clears this first; this covers a test that ends without one.
                ui.update { it.copy(testing = false) }
            }
        }
    }

    /** The phone moved to another network: reconnect now instead of finding the old path dead later. */
    fun networkChanged() {
        if (!::tunnel.isInitialized) return
        try {
            tunnel.networkChanged() // returns at once
        } catch (_: Exception) {
        }
    }

    /**
     * Takes the Go tunnel down but ends in Paused, not Idle, so the service stays. [pausing] tells the
     * "stopped" event Go sends (or the fallback below) to do that; both go through idle() under [lock].
     */
    fun pause() {
        if (!::tunnel.isInitialized) return
        synchronized(lock) {
            if (pausing || ui.value.status == Status.Idle || ui.value.status == Status.Paused) return
            pausing = true
            gen++
        }
        work {
            try {
                tunnel.stop()
            } finally {
                // Go may not have reported "stopped" (e.g. nothing was running): do not stay half paused.
                if (pausing) idle("")
            }
        }
    }

    fun stop() {
        if (!::tunnel.isInitialized) return
        val g: Int
        synchronized(lock) {
            gen++
            g = gen
            // A real stop wins over a pause in flight: its "stopped" must now end in Idle.
            pausing = false
            // Paused has no Go tunnel, so nothing would ever report "stopped": go Idle here.
            if (ui.value.status == Status.Paused) {
                idle("")
                return
            }
        }
        work {
            tunnel.stop()
            // Go reports nothing when no tunnel was running (e.g. a start that failed early): never stay half stopped.
            if (g == gen && ui.value.status != Status.Idle) idle("")
        }
    }

    override fun onCode(code: String) {
        linking.update { it.copy(code = code) }
    }

    override fun onState(state: String, detail: String) {
        when (state) {
            "connecting" -> ui.update { it.copy(status = Status.Connecting, mode = detail, error = "") }
            "up" -> {
                val first = ui.value.status == Status.Connecting // not after a reconnect
                ui.update {
                    // The time goes with the bytes: both are of the whole run, across reconnects.
                    it.copy(
                        status = Status.Connected, mode = detail, error = "",
                        connectedAt = if (it.connectedAt == 0L) SystemClock.elapsedRealtime() else it.connectedAt,
                    )
                }
                var level = ""
                if (detail != "https" && detail != "dns") {
                    Prefs.setGoodServer(app, server)
                } else {
                    level = try {
                        tunnel.dnsLevel()
                    } catch (_: Exception) {
                        ""
                    }
                    ui.update { it.copy(dnsLevel = level) }
                }
                watchStats()
                // The test moves as much as the line can carry for 12 s, often 20 MB or more: not each time the app comes
                // back by itself after a pause. Over a slow line (text mode, DNS through a resolver) it would also
                // fill the line for many seconds. Nor on mobile data, which often has a limit. The button stays.
                if (first && byUser && app.networkKind() != "mobile" && detail != "text" && !(detail == "dns" && level != "port53")) testSpeed(asked = false)
            }
            "speed" -> {
                val p = detail.split("|")
                val s = try {
                    if (p.size == 3) Speed(p[0].toDouble(), p[1].toDouble(), p[2].trim().toInt()) else null
                } catch (_: NumberFormatException) {
                    null
                }
                ui.update { it.copy(speed = s ?: it.speed, testing = false) }
            }
            "reconnecting" -> ui.update {
                // Shown only when WhatsApp itself is out of reach: then it is the network, not the tunnel.
                it.copy(status = Status.Reconnecting, error = if (detail.startsWith("cannot reach WhatsApp: ")) detail.substringAfter(": ") else "")
            }
            "unavailable" -> {
                val parts = detail.split("|", limit = 3)
                if (byUser) {
                    fallback.value = Fallback(parts[0], parts.getOrNull(1) == "true", parts.getOrNull(2) ?: "", httpsTried = asking)
                    idle("")
                } else {
                    idle(parts.getOrNull(2) ?: "")
                }
            }
            "stopped" -> idle(detail)
            "noserver" -> {
                val failed = ui.value.mode
                val why = if (Mobile.NoneLinked in detail) app.getString(R.string.error_none_linked, ui.value.phone) else app.getString(R.string.error_no_server)
                if (failed == "https" || failed == "dns") {
                    // Automatic goes on to DNS by itself; the user chose one of the two.
                    idle(app.getString(if (failed == "https" && app.noInternet()) R.string.error_https_closed else R.string.error_no_dns))
                } else if (auto || !byUser) {
                    // Go already tried the access code too when there was a code: another mode would not help. And nobody
                    // is there to pick one after a resume.
                    idle(why)
                } else if (dnsCode.value.isNotEmpty()) {
                    fallback.value = Fallback(failed, false, why, noServer = true, httpsTried = asking)
                    idle("")
                } else {
                    idle(why)
                }
            }
            "badcode" -> { // the tunnel may go on by WhatsApp, or end as "denied"
                setDnsCode(Prefs.codeBefore(app))
                ui.update { it.copy(notice = if (detail == "used") "code-used" else "code-expired") }
            }
            // The key stays: a network that opens encrypted connections can bring this answer about too.
            "denied" -> idle(app.getString(when (detail) {
                "used" -> R.string.error_code_used
                "expired" -> R.string.error_code_expired
                else -> R.string.error_dns_denied
            }))
            "full" -> {
                full.value = parseKeys(detail.replace('\n', ','))
                idle(app.getString(R.string.error_full))
            }
            "gone" -> {
                Prefs.setGivenCode(app, "")
                if (Mobile.isOnceCode(dnsCode.value)) Prefs.setCodeBefore(app, "") else setDnsCode("") // a new code is still to be used
                idle(app.getString(R.string.error_gone))
            }
            "unlinked" -> {
                // With an access code the home screen stays, so the reason has to show there.
                idle(if (dnsCode.value.isNotEmpty()) app.getString(R.string.link_gone) else "")
                setUnlinked()
            }
            "code" -> { // in exchange for an access code, or for coming by WhatsApp
                Prefs.keepKey(app, detail)
                dnsCode.value = detail
            }
            "linked" -> linking.update { it.copy(done = true) }
            "files" -> ui.update { it.copy(files = detail == "on" || detail == "work") }
            "notice" -> if (detail == "unlinked") setUnlinked() else ui.update { it.copy(notice = detail) }
        }
    }

    /** The tunnel is over: Idle, or Paused when [pause] asked for it (then the error is not worth showing). */
    private fun idle(error: String) = synchronized(lock) {
        val paused = pausing
        pausing = false
        stats?.cancel()
        saveUsage(app, usage.value)
        ui.update {
            it.copy(
                status = if (paused) Status.Paused else Status.Idle, error = if (paused) "" else error.ifEmpty { if (it.status == Status.Idle) it.error else "" }, // an error already shown survives the "stopped" that follows it
                up = 0, down = 0, upRate = 0, downRate = 0, speed = null, testing = false, notice = "", dnsLevel = "", files = false, bare = false,
            )
        }
    }

    private fun watchStats() = synchronized(lock) {
        stats?.cancel()
        stats = scope.launch {
            var ticks = 0
            while (isActive) {
                delay(1000)
                val bare = !app.hasVpn()
                ui.update { it.copy(bare = bare && it.status == Status.Connected) }
                var apps: Map<String, Long>? = null
                var sites = emptyList<SiteUse>()
                var names = emptyMap<String, String>()
                val now = try {
                    if (ticks % 3 == 0) {
                        apps = parseUsed(tunnel.usedByApps())
                        sites = parseSites(tunnel.usedBySites())
                        names = RootShare.names(apps.keys.filter { '@' in it }.map { it.substringAfter('@') })
                    }
                    Traffic(tunnel.bytesDown(), tunnel.bytesUp())
                } catch (_: Exception) {
                    continue // keep the last numbers; try again next second
                }
                synchronized(lock) {
                    // idle() cancels under the same lock: a late look must not count an ended run again.
                    if (isActive) {
                        count(now)
                        apps?.let {
                            countApps(it, names)
                            countSites(sites, names)
                        }
                        // Android may end the process without notice; at most half a minute of figures goes with it.
                        if (++ticks % 30 == 0) saveUsage(app, usage.value)
                    }
                }
            }
        }
    }

    private fun countApps(now: Map<String, Long>, names: Map<String, String>) {
        val used = now.mapValues { (who, n) -> delta(n, seenApps[who] ?: 0L) }.filterValues { it > 0 }.entries
            .groupBy({ appKey(app, it.key, names) }, { it.value }).mapValues { it.value.sum() }
        seenApps = now
        if (used.isNotEmpty()) usage.update { it.addApps(LocalDate.now(), used) }
    }

    private fun countSites(now: List<SiteUse>, names: Map<String, String>) {
        val used = linkedMapOf<Site, Long>()
        val talks = linkedMapOf<Site, Talk>()
        val list = usage.value.sites.keys
        for (s in now) {
            val before = seenSites["${s.who} ${s.name}"]
            val n = delta(s.bytes, before?.bytes ?: 0L)
            if (n <= 0) continue
            val site = Site(s.name, appKey(app, s.who, names))
            used[site] = (used[site] ?: 0L) + n
            talks[site] = Talk(site, n, s.began, s.last)
        }
        seenSites = now.associateBy { "${it.who} ${it.name}" }
        if (used.isEmpty()) return
        val order = recent.order(talks.values.toList(), list)
        usage.update { it.addSites(used, order) }
    }

    /** Forgets which sites were used. A connection goes on counting from here. */
    fun clearSites() = synchronized(lock) {
        usage.update { it.copy(sites = emptyMap()) }
        recent = Recent()
        saveUsage(app, usage.value)
    }

    private fun count(now: Traffic) {
        val d = Traffic(delta(now.down, seen.down), delta(now.up, seen.up))
        seen = now
        rates.update { (it + d).takeLast(RATES) }
        ui.update { it.copy(up = it.up + d.up, down = it.down + d.down, upRate = d.up, downRate = d.down) }
        if (d.sum > 0) usage.update { it.add(LocalDate.now(), ui.value.mode, d) }
    }
}
