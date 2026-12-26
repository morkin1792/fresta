package app.fresta

import java.io.InputStream
import java.util.zip.ZipInputStream

/** A WireGuard file changed to connect through this app: [text] is the new file, [endpoint] the server ("host:port") it was for. */
data class WireGuardFile(val endpoint: String, val text: String)

/**
 * Changes a WireGuard file so that its app connects to this phone's [port], from where the tunnel carries it on to
 * the real server, and leaves the apps in [outside] out of that VPN: were this app inside, the two would go in circles.
 * Null if [conf] is not a WireGuard file with one server, or was changed here before.
 */
fun throughTunnel(conf: String, port: Int, outside: List<String>): WireGuardFile? {
    val here = "127.0.0.1:$port"
    val setting = Regex("""^\s*(\w+)\s*=\s*(.*?)\s*(#.*)?$""")
    val lines = conf.removePrefix("﻿").lines()
    fun find(key: String) = lines.indices.filter { setting.find(lines[it])?.groupValues?.get(1).equals(key, ignoreCase = true) }
    fun value(line: Int) = setting.find(lines[line])!!.groupValues[2]

    val header = lines.indexOfFirst { it.trim().equals("[Interface]", ignoreCase = true) }
    // ponytail: one server per file, which is what VPN providers give; several would each need a port of their own.
    val at = find("Endpoint").singleOrNull() ?: return null
    val endpoint = value(at)
    if (header < 0 || endpoint == here || !Regex(""".+:\d+""").matches(endpoint)) return null

    val excluded = find("ExcludedApplications")
    val apps = (excluded.flatMap { value(it).split(",") }.map { it.trim() } + outside).filter { it.isNotEmpty() }.distinct()
    val text = buildList {
        lines.forEachIndexed { i, line ->
            if (i == at) add("Endpoint = $here") else if (i !in excluded) add(line)
            // A file that names the apps it is for already leaves out the rest, and WireGuard refuses both settings together.
            if (i == header && find("IncludedApplications").isEmpty()) add("ExcludedApplications = ${apps.joinToString()}")
        }
    }
    return WireGuardFile(endpoint, text.joinToString("\n"))
}

/**
 * The files in what the user picked, each with its name: one .conf, or those in the .zip that the WireGuard app
 * makes with "Export tunnels to zip file". They may not be WireGuard files at all: [throughTunnel] finds out.
 */
fun wireGuardFiles(picked: InputStream): List<Pair<String, String>> {
    val bytes = picked.upTo(1 shl 20) // the user may pick a video by mistake
    if (bytes.size < 2 || bytes[0] != 'P'.code.toByte() || bytes[1] != 'K'.code.toByte()) return listOf("" to String(bytes))
    return ZipInputStream(bytes.inputStream()).use { zip ->
        generateSequence { zip.nextEntry }.take(1000).filter { it.name.endsWith(".conf", ignoreCase = true) }
            .map { it.name.substringAfterLast('/').dropLast(5) to String(zip.upTo(64 shl 10)) }.toList()
    }
}

/** The next [most] bytes, or all there are (readNBytes is only in newer versions of Android). */
private fun InputStream.upTo(most: Int): ByteArray {
    val out = java.io.ByteArrayOutputStream()
    val part = ByteArray(8192)
    while (out.size() < most) {
        val n = read(part, 0, minOf(part.size, most - out.size()))
        if (n < 0) break
        out.write(part, 0, n)
    }
    return out.toByteArray()
}
