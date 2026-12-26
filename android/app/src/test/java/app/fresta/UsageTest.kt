package app.fresta

import java.time.LocalDate
import org.junit.Assert.assertEquals
import org.junit.Test

class UsageTest {
    @Test
    fun addsUp() {
        val today = LocalDate.of(2026, 3, 1)
        val u = Usage(total = 1000) // from before there were figures per day
            .add(today.minusDays(1), "call", Traffic(10, 1))
            .add(today, "call", Traffic(20, 2))
            .add(today, "dns", Traffic(30, 3))
        assertEquals(1066L, u.total)
        assertEquals(1000L, u.undated)
        assertEquals(Traffic(50, 5), u.since(today))
        assertEquals(Traffic(50, 5), u.since(today.withDayOfMonth(1)))
        assertEquals(Traffic(60, 6), u.since(today.minusDays(6)))
        assertEquals(mapOf("call" to 33L, "dns" to 33L), u.modes)
    }

    @Test
    fun perApp() {
        val today = LocalDate.of(2026, 3, 1)
        val u = Usage()
            .addApps(today.minusDays(9), mapOf("old" to 500L))
            .addApps(today.minusDays(1), mapOf("a" to 10L, "b" to 7L))
            .addApps(today, mapOf("b" to 5L))
            .addApps(today, mapOf("b" to 1L, APP_SHARED to 2L))
        assertEquals(listOf("b" to 6L, APP_SHARED to 2L), u.appsSince(today))
        assertEquals(listOf("b" to 13L, "a" to 10L, APP_SHARED to 2L), u.appsSince(today.minusDays(6)))
        assertEquals(mapOf("10001" to 30L, "-2" to 3L), parseUsed("10001\t10\t20\n-2\t1\t2\nbroken\n"))
    }

    @Test
    fun perSite() {
        val u = Usage()
            .addSites(mapOf(Site("a.com", "x") to 5L, Site("a.com", "y") to 9L, Site("", "x") to 1L))
            .addSites(mapOf(Site("b.com", "y") to 2L, Site("a.com", "x") to 7L))
        val latest = listOf(Site("b.com", "y") to 2L, Site("a.com", "x") to 12L, Site("a.com", "y") to 9L, Site("", "") to 1L)
        assertEquals(latest, u.sites.toList())
        assertEquals(listOf(latest[1], latest[2], latest[0], latest[3]), u.listSites(false))
        // Kept: the latest and the most used, each up to the limit, and each list shows its own.
        val c = Site("c.com", "x") to 1L
        val cut = u.addSites(mapOf(c), count = 1)
        assertEquals(listOf(c, latest[1], Site("", "") to 12L), cut.sites.toList())
        assertEquals(listOf(c, Site("", "") to 24L), cut.listSites(true, 1))
        assertEquals(listOf(latest[1], Site("", "") to 13L), cut.listSites(false, 1))
        assertEquals(listOf(SiteUse("-2@10.0.0.2", "a.com", 30, 7, 9)), parseSites("-2@10.0.0.2 a.com\t10\t20\t7\t9\nbroken\t1\n"))
    }

    @Test
    fun latestSites() {
        val recent = Recent()
        var list = emptyList<Site>()
        // Each: the site ("/y" if the app is another), the second it began in, and how many KB came since the last look.
        fun look(second: Int, vararg talks: Triple<String, Double, Int>) {
            val found = talks.map { (name, began, kb) ->
                Talk(Site(name.substringBefore('/'), name.substringAfter('/', "x")), kb * 1000L, (began * 1000).toLong(), second * 1000L)
            }.sortedBy { it.began }
            list = recent.order(found, (list + found.map { it.site }).distinct())
        }
        fun top(n: Int) = list.take(n).joinToString(" ") { it.name }
        look(97, Triple("video/z", 10.0, 50))
        look(100, Triple("video/z", 10.0, 50), Triple("content-autofill.googleapis.com", 99.0, 9), Triple("page", 99.2, 20))
        assertEquals("page video content-autofill.googleapis.com", top(3)) // not what the browser itself calls first
        look(103, Triple("page", 99.2, 90), Triple("ads", 101.0, 9), Triple("pictures", 101.5, 300))
        assertEquals("page ads pictures", top(3)) // what a page brings does not pass it, however much it is
        look(106, Triple("page", 99.2, 90), Triple("push/y", 104.0, 4), Triple("more", 104.0, 9))
        assertEquals("push page more ads", top(4)) // another app does
        look(118, Triple("ads", 117.0, 9), Triple("page", 99.2, 5), Triple("pictures", 101.5, 300))
        assertEquals("push page more ads", top(4)) // nothing moves when they come and go
        look(121, Triple("small", 119.0, 9), Triple("tiny", 119.0, 0))
        assertEquals("push page small", top(3)) // a small page cannot be told from an advertisement; a sign of life is no use
        look(124, Triple("brought", 122.0, 9))
        assertEquals("push page brought small", top(4))
        look(127, Triple("next", 125.0, 90), Triple("ads", 126.0, 9))
        assertEquals("next", top(1)) // the next page
        look(130, Triple("banner", 128.0, 90), Triple("next", 125.0, 5))
        look(133, Triple("banner", 128.0, 90), Triple("next", 125.0, 5))
        assertEquals("next banner", top(2)) // a large advertisement
        look(136, Triple("page", 129.0, 9), Triple("next", 125.0, 9))
        assertEquals("next page", top(2)) // the other one is still open, and talks
        look(200, Triple("small", 199.0, 9))
        assertEquals("small next", top(2)) // after a long silence anything new is a visit
    }

    @Test
    fun namesOfDevices() {
        val had = "clientId: 01B2, hwAddr: 02:00:00:00:00:01, netAddr: 192.168.28.208/24, expTime: 171,hostname: "
        assertEquals(
            mapOf("192.168.28.208" to "Ana's PC", "192.168.28.9" to "ab"),
            deviceNames(listOf(
                " x - [wlan1.DHCP.Repository] DHCPREQUEST assignedLease $had" + "Ana's PC, reqAddr=null, sidSet=false: created/renewed lease $had" + "Ana's PC",
                " x - [wlan1.DHCP] Transmitting DhcpRequestPacket with lease netAddr: 192.168.28.9/24, expTime: 1,hostname: a;=\tb",
                " x - [wlan1.DHCP.Repository] Offering new generated lease netAddr: 192.168.28.7/24, expTime: 1,hostname: null",
                " fresta 1", " DHCP server /10.0.0.1 hostname: x",
            )),
        )
    }

    @Test
    fun countersStartOver() {
        assertEquals(5L, delta(15, 10))
        assertEquals(0L, delta(10, 10))
        assertEquals(3L, delta(3, 10)) // a new tunnel counts from zero
    }
}

class PeopleTest {
    @Test
    fun keys() {
        val me = parsePeople("ana\t0\t0\t0\t\t\t\t1\t1\t0\t0a|Pixel 9|100|200|1,0b||300|400|0\t1\t3\n").single()
        assertEquals(listOf(DeviceKey("0a", "Pixel 9", 100, 200, true), DeviceKey("0b", "", 300, 400, false)), me.keys)
        assertEquals(true to 3, me.old to me.places)
    }

    @Test
    fun people() {
        assertEquals(
            listOf(Person("ana", false, 30), Person("me", true, 0, you = true), Person("+5511999998888", false, 1, "ana", listOf("HTTPS" to "2001:db8::1", "video-call" to ""), code = false), Person("rui", false, 0, phones = listOf("5511777776666"))),
            parsePeople("ana\t0\t10\t20\t\t\t\t1\t0\t0\nme\t1\t0\t0\t\t\t\t1\t1\t0\n+5511999998888\t0\t1\t0\tana\tHTTPS 2001:db8::1,video-call \t\t0\t0\t0\nrui\t0\t0\t0\t\t\t5511777776666\t1\t0\t0\n"),
        )
    }
}
