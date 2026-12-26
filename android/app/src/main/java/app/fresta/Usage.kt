package app.fresta

import android.content.Context
import java.time.LocalDate
import java.time.format.DateTimeParseException

/** Payload bytes, each way. */
data class Traffic(val down: Long = 0, val up: Long = 0) {
    val sum get() = down + up
    operator fun plus(o: Traffic) = Traffic(down + o.down, up + o.up)
}

/** A site as one app used it, the app as in [appKey]. An empty name: all that has no line of its own. */
data class Site(val name: String, val app: String)

/** A line of Tunnel.usedBySites. It is in use since [began], after a pause, and was so up to [last], in ms. */
data class SiteUse(val who: String, val name: String, val bytes: Long, val began: Long, val last: Long)

/** A site in use just now, from [began] to [last], with the [bytes] since the last look. */
data class Talk(val site: Site, val bytes: Long, val began: Long, val last: Long)

/**
 * Keeps the list of sites in the order they were used in, without it jumping about. A page brings many
 * other sites with it, which talk on and off. They make one visit of that app: the page stays in front of
 * them, and they come behind it, the latest first. The next page is known by how much it carries as it
 * begins. A guess, and the numbers below are from watching a phone: a small page may come second, and
 * an advertisement may pass for a page.
 */
class Recent {
    /** The site in front, since when, whether it began as a page does, when it last talked, and all that came with it. */
    private class Visit(val lead: Site, val began: Long, var page: Boolean, var heard: Long, val came: MutableSet<Site>) {
        /** Whether what began at [at], and is known up to [now], belongs to this page: a new one silences it at once. */
        fun loads(at: Long, now: Long) = page && at - began < LOADING && (at - began < HOP || heard >= at + GOODBYE || now - at < HOP)
    }

    private val visits = mutableMapOf<String, Visit>() // the last one of each app
    private val carried = mutableMapOf<Site, Pair<Long, Long>>() // since when, and how much

    /** The [list] in its new order, after a look that found these [talks], in the order they began. */
    fun order(talks: List<Talk>, list: Collection<Site>): List<Site> {
        var order = list.toList()
        carried.keys.retainAll(order.toSet())
        val fresh = talks.filter { t ->
            val before = carried[t.site]?.takeIf { it.first == t.began }?.second ?: 0L
            carried[t.site] = t.began to before + t.bytes
            before < USE && before + t.bytes >= USE // less only keeps a connection open
        }
        val now = talks.maxOfOrNull { it.last } ?: return order
        for ((app, all) in talks.groupBy { it.site.app }) {
            val new = fresh.filter { it.site.app == app }
            val last = visits[app]
            val large = all.filter { !helps(it.site) && now - it.began <= BEGINNING && carried.getValue(it.site).second >= PAGE }
            all.find { it.site == last?.lead }?.let {
                last!!.heard = it.last
                if (it in large) last.page = true
            }
            val page = large.firstOrNull { it.site != last?.lead && last?.loads(it.began, now) != true }
            val lead = when {
                page != null -> page
                last != null && new.any { it.site == last.lead } -> all.first { it.site == last.lead } // back after a pause
                last != null && !helps(last.lead) && now - last.heard <= SILENT -> null
                else -> new.firstOrNull { !helps(it.site) } ?: new.firstOrNull().takeIf { last == null }
            }
            val sites = new.map { it.site }
            if (lead != null) {
                visits[app] = Visit(lead.site, lead.began, lead == page || last?.lead == lead.site && last.page, lead.last, (sites + lead.site).toMutableSet())
                // What an app keeps playing stays near the top too.
                val playing = visits.values.map { it.lead }.filter { site -> talks.any { it.site == site } }
                order = (listOf(lead.site) + playing + sites + order).distinct()
            } else if (last != null) {
                val added = sites.filter(last.came::add)
                val others = order - added.toSet()
                val at = others.indexOf(last.lead) + 1
                order = others.take(at) + added + others.drop(at)
            }
        }
        return order
    }

    private companion object {
        const val USE = 1_000L // bytes
        const val PAGE = 70_000L
        const val BEGINNING = 7_000L // ms, as all below
        const val LOADING = 15_000L // what begins in this time belongs to the page, unless that falls silent
        const val HOP = 3_000L
        const val GOODBYE = 1_000L
        const val SILENT = 60_000L // then anything new is a visit

        /** Whether it is one of those that browsers and pages call by themselves, and that nobody visits. */
        fun helps(site: Site) = helpers.any { site.name == it || site.name.endsWith(".$it") }
        val helpers = listOf(
            "googleapis.com", "gstatic.com", "gvt1.com", "gvt2.com", "googleusercontent.com", "googletagmanager.com", "google-analytics.com",
            "googlesyndication.com", "googletagservices.com", "googleadservices.com", "adtrafficquality.google", "doubleclick.net",
        )
    }
}

/**
 * What the tunnel has carried, as counted on this phone. [total] is older than the rest: it also holds
 * what was used before the app kept figures per day and per connection type.
 */
data class Usage(
    val days: Map<LocalDate, Traffic> = emptyMap(),
    val modes: Map<String, Long> = emptyMap(),
    val total: Long = 0,
    /** Per day: a package, or one of the names in [appKey], and what it used. */
    val apps: Map<LocalDate, Map<String, Long>> = emptyMap(),
    /** The latest [SITES] and the [SITES] most used, all with the latest first, and one line for the rest. Until the user clears it, for it says where somebody has been. */
    val sites: Map<Site, Long> = emptyMap(),
) {
    fun add(day: LocalDate, mode: String, t: Traffic) = copy(
        days = days + (day to (days[day] ?: Traffic()) + t),
        modes = modes + (mode to (modes[mode] ?: 0L) + t.sum),
        total = total + t.sum,
    )

    fun addApps(day: LocalDate, used: Map<String, Long>): Usage {
        val before = apps[day].orEmpty()
        return copy(apps = apps + (day to before + used.mapValues { (app, n) -> (before[app] ?: 0L) + n }))
    }

    /** [order] as [Recent] has it. Those that are neither among the latest nor the most used make room and are kept as one sum. */
    fun addSites(used: Map<Site, Long>, order: List<Site> = (used.keys + sites.keys).toList(), count: Int = SITES): Usage {
        val all = sites + used.mapValues { (site, n) -> (sites[site] ?: 0L) + n }
        val named = (order + all.keys).distinct().filter { it.name.isNotEmpty() }
        val most = named.sortedByDescending(all::getValue).take(count).toSet()
        val kept = named.filterIndexed { i, site -> i < count || site in most }.associateWith(all::getValue)
        val others = all.values.sum() - kept.values.sum()
        return copy(sites = if (others > 0) kept + (Site("", "") to others) else kept)
    }

    /** The [count] latest sites, or the most used; the others together at the end. */
    fun listSites(latest: Boolean, count: Int = SITES): List<Pair<Site, Long>> {
        val named = sites.toList().filter { it.first.name.isNotEmpty() }
        val shown = (if (latest) named else named.sortedByDescending { it.second }).take(count)
        val others = sites.values.sum() - shown.sumOf { it.second }
        return if (others > 0) shown + (Site("", "") to others) else shown
    }

    /** The apps' use from [first] on, the most first. */
    fun appsSince(first: LocalDate): List<Pair<String, Long>> =
        apps.filterKeys { it >= first }.values.flatMap { it.entries }.groupBy({ it.key }, { it.value })
            .map { (app, n) -> app to n.sum() }.sortedByDescending { it.second }

    /** From [first] on. */
    fun since(first: LocalDate): Traffic = days.filterKeys { it >= first }.values.fold(Traffic(), Traffic::plus)

    /** Used before there were figures per day. */
    val undated: Long get() = (total - days.values.sumOf { it.sum }).coerceAtLeast(0)
}

/** Bytes since the last look at a counter that starts over with every new tunnel. */
fun delta(now: Long, last: Long): Long = if (now >= last) now - last else now

// ponytail: every day stays in the one preferences file (about 30 bytes a day); drop old ones if it ever matters.
private const val DAY = "day:"
private const val MODE = "used:"
private const val TOTAL = "usedBytes"
private const val APPS = "apps:"
private const val SITES_KEY = "sites"
const val SITES = 100 // lines of each list of sites, about 10 KB for both
private const val APP_DAYS = 62L // the figures per app are the only ones that take some room

// Users of the tunnel that are no app.
const val APP_SYSTEM = "*system"
const val APP_SHARED = "*shared" // devices on the hotspot; with ":" and a name or an address, one of them
const val APP_OTHER_VPN = "*vpn"
const val APP_UNKNOWN = "*unknown"

/** The name to keep the use of [who] under: an Android uid, or one of the others that Tunnel.usedByApps has. [names] are those of devices, by address. */
fun appKey(c: Context, who: String, names: Map<String, String>): String {
    val uid = who.substringBefore('@').toIntOrNull() ?: -5
    val device = who.substringAfter('@', "")
    return if (uid == -2 && device.isNotEmpty()) "$APP_SHARED:${names[device] ?: device}" else appKey(c, uid)
}

private fun appKey(c: Context, uid: Int): String = when {
    uid == -2 -> APP_SHARED
    uid == -3 -> APP_OTHER_VPN
    uid == -4 || uid in 0..9999 -> APP_SYSTEM
    uid < 0 -> APP_UNKNOWN
    // Several packages can have one uid (Google's services do): always the same one stands for them.
    else -> c.packageManager.getPackagesForUid(uid)?.minOrNull() ?: APP_UNKNOWN
}

private val lease = Regex("netAddr: ([0-9.]+)/.*?hostname: (.*?)(?:, reqAddr=.*)?$")

/**
 * The names that devices gave themselves as they joined the hotspot, by address, from what Android's own
 * log of that says. ponytail: two devices of one name share a line.
 */
fun deviceNames(log: List<String>): Map<String, String> = log.mapNotNull { line ->
    val (address, said) = lease.find(line)?.destructured ?: return@mapNotNull null
    // It comes from outside, and is saved between separators.
    val name = said.filter { it.isLetterOrDigit() || it in " ._-'()" }.trim().take(40)
    if (name.isEmpty() || name == "null") null else address to name
}.toMap()

/** Reads the lines of Tunnel.usedByApps: a uid, bytes down, bytes up. */
fun parseUsed(lines: String): Map<String, Long> = lines.lineSequence().mapNotNull { line ->
    val (name, down, up) = line.split("\t").takeIf { it.size == 3 } ?: return@mapNotNull null
    name to (down.toLongOrNull() ?: 0L) + (up.toLongOrNull() ?: 0L)
}.toMap()

/** Reads the lines of Tunnel.usedBySites: a uid and a site, bytes down, bytes up, [SiteUse.began] and [SiteUse.last]. */
fun parseSites(lines: String): List<SiteUse> = lines.lineSequence().mapNotNull { line ->
    val p = line.split("\t").takeIf { it.size == 5 } ?: return@mapNotNull null
    val n = p.drop(1).map { it.toLongOrNull() ?: return@mapNotNull null }
    SiteUse(p[0].substringBefore(' '), p[0].substringAfter(' '), n[0] + n[1], n[2], n[3])
}.toList()

fun loadUsage(c: Context): Usage {
    val days = mutableMapOf<LocalDate, Traffic>()
    val modes = mutableMapOf<String, Long>()
    val apps = mutableMapOf<LocalDate, Map<String, Long>>()
    val all = Prefs.prefs(c).all
    for ((key, value) in all) {
        if (key.startsWith(DAY) && value is String) {
            val (down, up) = value.split(",").mapNotNull { it.toLongOrNull() }.takeIf { it.size == 2 } ?: continue
            try {
                days[LocalDate.parse(key.removePrefix(DAY))] = Traffic(down, up)
            } catch (_: DateTimeParseException) {
            }
        } else if (key.startsWith(APPS) && value is String) {
            try {
                apps[LocalDate.parse(key.removePrefix(APPS))] = value.split(";").mapNotNull {
                    val (app, n) = it.split("=").takeIf { p -> p.size == 2 } ?: return@mapNotNull null
                    app to (n.toLongOrNull() ?: 0L)
                }.toMap()
            } catch (_: DateTimeParseException) {
            }
        } else if (key.startsWith(MODE) && value is Long) {
            modes[key.removePrefix(MODE)] = value
        }
    }
    val sites = (all[SITES_KEY] as? String).orEmpty().lineSequence().mapNotNull { line ->
        val (name, app, n) = line.split("\t").takeIf { it.size == 3 } ?: return@mapNotNull null
        Site(name, app) to (n.toLongOrNull() ?: 0L)
    }.toMap()
    return Usage(days, modes, all[TOTAL] as? Long ?: 0L, apps, sites)
}

fun saveUsage(c: Context, u: Usage) {
    val e = Prefs.prefs(c).edit().putLong(TOTAL, u.total)
    u.days.forEach { (day, t) -> e.putString(DAY + day, "${t.down},${t.up}") }
    u.modes.forEach { (mode, n) -> e.putLong(MODE + mode, n) }
    val oldest = LocalDate.now().minusDays(APP_DAYS)
    u.apps.forEach { (day, used) ->
        if (day < oldest) e.remove(APPS + day) else e.putString(APPS + day, used.entries.joinToString(";") { "${it.key}=${it.value}" })
    }
    e.putString(SITES_KEY, u.sites.entries.joinToString("\n") { (site, n) -> "${site.name}\t${site.app}\t$n" })
    e.apply()
}
