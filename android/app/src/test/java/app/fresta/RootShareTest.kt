package app.fresta

import org.junit.Assert.assertEquals
import org.junit.Test

class RootShareTest {
    /** The names end up in a root shell. */
    @Test
    fun onlyNamesOfInterfaces() {
        val good = listOf("wlan1", "ap0", "swlan0", "rndis0", "bt-pan", "ncm0", "wlan0.1", "softap_0")
        val bad = listOf("", "a b", "wlan0;id", "$(id)", "`id`", "a\nb", "wlan0\n", "-j", "a|b", "../x", "abcdefghijklmnop")
        assertEquals(good, (good + bad).filter(RootShare.interfaceName::matches))
    }
}
