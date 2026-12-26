package app.fresta

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test
import java.io.ByteArrayOutputStream
import java.util.zip.ZipEntry
import java.util.zip.ZipOutputStream

class WireGuardTest {
    private val file = """
        [Interface]
        PrivateKey = aGVsbG8=
        Address = 10.5.0.2/32
        DNS = 103.86.96.100

        [Peer]
        PublicKey = d29ybGQ=
        AllowedIPs = 0.0.0.0/0, ::/0
        Endpoint = br55.example.com:51820 # São Paulo
        PersistentKeepalive = 25
    """.trimIndent()

    @Test
    fun pointsAtThisPhone() {
        val got = throughTunnel(file, 1082, listOf("a.b", "c.d"))!!
        assertEquals("br55.example.com:51820", got.endpoint)
        assertEquals(
            file.replace("br55.example.com:51820 # São Paulo", "127.0.0.1:1082")
                .replace("[Interface]", "[Interface]\nExcludedApplications = a.b, c.d"),
            got.text,
        )
        assertNull("changed twice", throughTunnel(got.text, 1082, listOf("a.b")))
    }

    @Test
    fun keepsTheUsersChoiceOfApps() {
        val some = file.replace("DNS =", "excludedapplications = x.y,a.b\nDNS =")
        assertEquals("ExcludedApplications = x.y, a.b, c.d", throughTunnel(some, 1082, listOf("a.b", "c.d"))!!.text.lines()[1])
        assertEquals(1, Regex("(?i)excludedapplications").findAll(throughTunnel(some, 1082, listOf("a.b"))!!.text).count())
        val only = file.replace("DNS =", "IncludedApplications = x.y\nDNS =")
        assertEquals(false, throughTunnel(only, 1082, listOf("a.b"))!!.text.contains("Excluded"))
    }

    @Test
    fun refusesOtherFiles() {
        for (bad in listOf("", "client\nremote br55.example.com 1194", file.replace("Endpoint", "#Endpoint"), file.replace("[Interface]", ""), file + "\nEndpoint = b:1", file.replace(":51820", ""))) {
            assertNull(bad, throughTunnel(bad, 1082, emptyList()))
        }
        assertEquals("[2001:db8::1]:51820", throughTunnel(file.replace("br55.example.com", "[2001:db8::1]"), 1082, emptyList())!!.endpoint)
    }

    @Test
    fun readsOneFileOrAnArchive() {
        assertEquals(listOf("" to file), wireGuardFiles(file.byteInputStream()))
        val out = ByteArrayOutputStream()
        ZipOutputStream(out).use {
            for ((name, text) in listOf("home.conf" to file, "dir/work.CONF" to file.replace("br55", "br56"), "read.me" to "x")) {
                it.putNextEntry(ZipEntry(name))
                it.write(text.toByteArray())
            }
        }
        assertEquals(listOf("home" to file, "work" to file.replace("br55", "br56")), wireGuardFiles(out.toByteArray().inputStream()))
        assertEquals(emptyList<Any>(), wireGuardFiles("PK is not an archive".byteInputStream()))
        assertEquals(1 shl 20, wireGuardFiles(ByteArray(3 shl 20).inputStream())[0].second.length)
    }
}
