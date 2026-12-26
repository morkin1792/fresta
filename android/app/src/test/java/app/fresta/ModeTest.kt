package app.fresta

import org.junit.Assert.assertEquals
import org.junit.Test

class ModeTest {
    @Test
    fun onlyTheUserIsAsked() {
        assertEquals("ask", resolveMode("auto", linked = true, hasDns = false))
        assertEquals("ask", resolveMode("auto", linked = false, hasDns = true))
        assertEquals("auto", automaticMode("auto", linked = true, hasDns = true))
    }

    @Test
    fun savedChoiceCountsWhileUsable() {
        assertEquals("text", resolveMode("text", linked = true, hasDns = true))
        assertEquals("ask", resolveMode("text", linked = false, hasDns = true))
        assertEquals("ask", resolveMode("dns", linked = true, hasDns = false))
        assertEquals("https", resolveMode("https", linked = false, hasDns = true))
        assertEquals("ask", resolveMode("https", linked = true, hasDns = false))
        assertEquals("auto", automaticMode("dns", linked = true, hasDns = false))
    }

    @Test
    fun nothingSetUp() {
        assertEquals("dns", resolveMode("auto", linked = false, hasDns = false))
        assertEquals("dns", automaticMode("call", linked = false, hasDns = false))
    }
}
