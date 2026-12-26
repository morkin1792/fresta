package app.fresta

import android.content.Context
import android.content.Intent
import kotlinx.coroutines.flow.MutableStateFlow
import java.io.File
import java.net.NetworkInterface

/**
 * On a rooted phone: sends the devices on its hotspot through the VPN, without anything to set on them.
 * See res/raw/hotspot.sh, which runs in one root shell for as long as this is on.
 */
object RootShare {
    /** What went wrong last, for the settings: null when nothing did. */
    val error = MutableStateFlow<String?>(null)
    /** The hotspot's interfaces in the tunnel now. */
    val active = MutableStateFlow(emptyList<String>())

    /** What a network interface may be called. The names go to a root shell, so nothing else gets there. */
    val interfaceName = Regex("[A-Za-z0-9][A-Za-z0-9_.-]{0,14}")

    private var shell: Process? = null
    private var said = java.io.BufferedReader(java.io.StringReader("")) // what the shell answers

    // The hotspot's devices, by address: their names, and those it was asked about, as some have none.
    private var names = emptyMap<String, String>()
    private val asked = mutableSetOf<String>()

    /** What the devices with these addresses call themselves, for those that say. Only root is told that. */
    fun names(devices: List<String>): Map<String, String> = if (active.value.isEmpty()) emptyMap() else synchronized(this) {
        if (active.value.isNotEmpty() && asked.addAll(devices)) try {
            val log = mutableListOf<String>()
            // The space keeps a device from naming itself like the shell's own answer.
            ask("dumpsys -t 3 network_stack | grep 'hostname: ' | sed 's/^/ /'; echo fresta 0", log)
            names = deviceNames(log)
        } catch (_: java.io.IOException) {
        }
        names
    }

    /**
     * Whether the phone is rooted at all; whether this app gets root shows when it asks. KernelSU and APatch hide the
     * command from the apps they were not told to allow, so their own app counts too.
     */
    fun possible(c: Context): Boolean = System.getenv("PATH").orEmpty().split(":").any { File(it, "su").exists() } ||
        rootApp(c) != null

    /** The app that decides who gets root, to be opened; null if there is none by a name known here. */
    fun rootApp(c: Context): Intent? = listOf("com.topjohnwu.magisk", "me.weishu.kernelsu", "com.rifsxd.ksunext", "me.bmax.apatch")
        .firstNotNullOfOrNull { c.packageManager.getLaunchIntentForPackage(it) }

    /** Asks for root and reports whether the app has it. Magisk shows its question now; KernelSU and APatch never ask. */
    fun allowed(): Boolean = try {
        val p = ProcessBuilder("su", "-c", "id -u").redirectErrorStream(true).start()
        p.outputStream.close()
        p.inputStream.bufferedReader().readText().trim() == "0"
    } catch (_: java.io.IOException) {
        false
    }

    /** Sends exactly these through the VPN; none ends it. May wait for the user, whom the root app asks. */
    @Synchronized
    fun set(c: Context, announced: List<String>) {
        val hotspots = announced.filter(interfaceName::matches)
        if (hotspots.isEmpty()) return stop()
        val tunnel = NetworkInterface.getNetworkInterfaces()?.toList().orEmpty()
            .firstOrNull { i -> i.inetAddresses.toList().any { it.hostAddress == TunnelService.ADDRESS } }?.name ?: return stop()
        try {
            if (shell?.isAlive != true) {
                val new = ProcessBuilder("su").redirectErrorStream(true).start()
                shell = new
                said = new.inputStream.bufferedReader()
                new.outputStream.write(c.resources.openRawResource(R.raw.hotspot).use { it.readBytes() })
            }
            when (ask("up $tunnel ${hotspots.joinToString(" ")}; echo fresta $?")) {
                null -> fail(c.getString(R.string.root_refused))
                "0" -> {
                    error.value = null
                    active.value = hotspots
                    names = emptyMap() // the addresses may be other devices' now
                    asked.clear()
                }
                else -> fail(c.getString(R.string.root_failed))
            }
        } catch (_: java.io.IOException) { // the root shell is gone, or never came
            fail(c.getString(R.string.root_refused))
        }
    }

    /** Runs a command that ends by saying "fresta" and a result, and returns that; null if the shell ended instead. What it says before goes to [log]. */
    private fun ask(command: String, log: MutableList<String>? = null): String? {
        val p = shell!!
        p.outputStream.write("$command\n".toByteArray())
        p.outputStream.flush()
        while (true) {
            val line = said.readLine() ?: return null
            if (line.startsWith("fresta ")) return line.removePrefix("fresta ")
            log?.add(line)
        }
    }

    private fun fail(why: String) {
        stop()
        error.value = why
    }

    @Synchronized
    fun stop() {
        active.value = emptyList()
        try {
            shell?.outputStream?.close() // the script takes everything back as the shell ends
        } catch (_: java.io.IOException) {
        }
        shell = null
    }
}
