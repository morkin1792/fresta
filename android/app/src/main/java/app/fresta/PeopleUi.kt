package app.fresta

import android.content.Intent
import android.text.format.DateUtils
import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.FilterChip
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardCapitalization
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.dp
import com.google.zxing.BarcodeFormat
import com.journeyapps.barcodescanner.BarcodeEncoder
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

/** A device that has access; [added] and [used], the last time, in seconds; [you]: it is this phone. */
data class DeviceKey(val id: String, val model: String, val added: Long, val used: Long, val you: Boolean)

internal fun parseKeys(list: String): List<DeviceKey> = list.split(',').mapNotNull {
    val k = it.split('|')
    if (k.size < 5) null else DeviceKey(k[0], k[1], k[2].toLongOrNull() ?: 0, k[3].toLongOrNull() ?: 0, k[4] == "1")
}

/** Who may connect: a name, which gets in by an access code, or a WhatsApp number, which begins with +; [bytes] in the last seven days, [by] the admin who added it ("" for the owner), [devices] how each one connected now comes in, and its address or ""; [phones] the WhatsApp numbers of who has a name; [code] whether it gets in without WhatsApp; [you] whether this phone is that client; [own] whether this is the server's own WhatsApp account; [keys] its devices; [old] whether it has a code from before each device had a key; [places] how many devices it may have, 0 for any number. */
internal data class Person(val name: String, val admin: Boolean, val bytes: Long, val by: String = "", val devices: List<Pair<String, String>> = emptyList(), val phones: List<String> = emptyList(), val code: Boolean = true, val you: Boolean = false, val own: Boolean = false, val keys: List<DeviceKey> = emptyList(), val old: Boolean = false, val places: Int = 0)

internal fun parsePeople(lines: String): List<Person> = lines.lines().mapNotNull {
    val p = it.split('\t')
    if (p.size < 10) return@mapNotNull null
    val devices = p[5].split(',').filter(String::isNotEmpty).map { d -> d.substringBefore(' ') to d.substringAfter(' ', "") }
    Person(p[0], p[1] == "1", (p[2].toLongOrNull() ?: 0) + (p[3].toLongOrNull() ?: 0), p[4], devices, p[6].split(',').filter(String::isNotEmpty), p[7] == "1", p[8] == "1", p[9] == "1",
        parseKeys(p.getOrElse(10) { "" }), p.getOrNull(11) == "1", p.getOrNull(12)?.toIntOrNull() ?: 0)
}

/** How a client connects: [answer] is its access code or, for a number, the server's own; [already] that it was there before it was added, by [by]; [until] when the code ends, in ms, 0 if it does not (one of an older server); [move]: it is to move this phone's own access. */
private data class Shown(val name: String, val answer: String, val already: Boolean, val by: String, val until: Long = 0, val move: Boolean = false)

private fun shown(name: String, answer: String, added: Boolean = false, move: Boolean = false): Shown {
    val a = answer.split('\t')
    return Shown(name, a[0], added && a.getOrNull(1) == "1", a.getOrElse(2) { "" }, (a.getOrNull(3)?.toLongOrNull() ?: 0).let { if (it > 0) System.currentTimeMillis() + 1000 * it else 0 }, move)
}

/** What an admin does from afar: sees who may connect, lets others in and cuts them off. */
@Composable
internal fun People(connected: Boolean, people: List<Person>?, onPeople: (List<Person>) -> Unit) {
    val scope = rememberCoroutineScope()
    var name by remember { mutableStateOf("") }
    var number by remember { mutableStateOf("") }
    var byCode by remember { mutableStateOf(true) }
    var busy by remember { mutableStateOf(false) }
    var error by remember { mutableStateOf("") }
    var shown by remember { mutableStateOf<Shown?>(null) }
    var open by remember { mutableStateOf<String?>(null) }
    var back by remember { mutableStateOf(false) } // the device just removed can come back by WhatsApp
    val errors = mapOf(
        "down" to stringResource(R.string.people_connect),
    )
    /** Asks the server, one thing at a time, and shows how things are after it: other admins change them too, so also after a refusal. */
    fun ask(what: String, who: String = "") {
        if (busy) return
        busy = true
        error = ""
        back = false
        scope.launch {
            try {
                if (what != "list") {
                    val answer = withContext(Dispatchers.IO) { Vpn.manage(what, who) }
                    if (what in listOf("add", "show", "day")) shown = shown(who, answer, added = what == "add")
                    if (what == "drop") back = answer.split('\t').getOrNull(4) == "1"
                    if (what == "add") {
                        name = ""
                        number = ""
                    }
                }
            } catch (e: Exception) {
                error = errors[e.message] ?: e.message.orEmpty()
            }
            try {
                onPeople(parsePeople(withContext(Dispatchers.IO) { Vpn.manage("list") }))
            } catch (e: Exception) {
                if (error.isEmpty()) error = errors[e.message] ?: e.message.orEmpty()
            }
            busy = false
        }
    }
    Help(R.string.people_help)
    // Also while it connects again: somebody may be scanning it.
    shown?.let {
        CodeDialog(it, onDismiss = { shown = null }, busy = busy, error = error, onDay = { ask("day", it.name) })
    }
    if (!connected) {
        Help(R.string.people_connect)
        return
    }
    people?.forEach { p ->
        // An admin is only the owner's to change, and their code reaches the server itself.
        val tap = if (p.admin) Modifier else Modifier.clickable(enabled = !busy) { open = p.name }
        Row(Modifier.fillMaxWidth().then(tap).padding(vertical = 10.dp), verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text((if (p.code) "🔑" else "") + (if (!p.code || p.name.startsWith("+") || p.phones.isNotEmpty()) "💬" else "") + " " + if (p.you) stringResource(R.string.people_you, p.name) else p.name, style = MaterialTheme.typography.bodyLarge)
                if (p.own) Text(stringResource(R.string.people_own), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
                p.phones.forEach {
                    Text("+$it", style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
                }
                Text(
                    stringResource(R.string.people_used, amount(p.bytes)),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                if (p.by.isNotEmpty()) Text(
                    stringResource(R.string.people_by, p.by),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                if (p.keys.isNotEmpty()) Text(
                    p.keys.map { deviceName(it) }.joinToString(", "),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                if (p.old) Text(stringResource(R.string.people_old), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                p.devices.forEach { (how, address) ->
                    val way = when {
                        how.startsWith("HTTPS") -> "https"
                        how.startsWith("DNS") -> "dns"
                        else -> how.substringBefore('-') // files, text, and video, which is a call
                    }
                    Text(
                        "● " + listOf(modeName(way), address).filter(String::isNotEmpty).joinToString(" · "),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.primary,
                    )
                }
            }
            Text(
                stringResource(if (p.admin) R.string.people_admin else R.string.people_open),
                style = MaterialTheme.typography.labelLarge,
                color = if (p.admin) MaterialTheme.colorScheme.onSurfaceVariant else MaterialTheme.colorScheme.primary,
            )
        }
    }
    Row(Modifier.padding(top = 8.dp), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        FilterChip(selected = byCode, onClick = { byCode = true }, label = { Text(stringResource(R.string.people_by_code)) })
        FilterChip(selected = !byCode, onClick = { byCode = false }, label = { Text(stringResource(R.string.people_by_whatsapp)) })
    }
    Help(if (byCode) R.string.people_by_code_help else R.string.people_by_whatsapp_help)
    if (byCode) {
        OutlinedTextField(
            value = name,
            onValueChange = { name = it },
            label = { Text(stringResource(R.string.people_name)) },
            singleLine = true,
            keyboardOptions = KeyboardOptions(capitalization = KeyboardCapitalization.None, autoCorrectEnabled = false),
            modifier = Modifier.fillMaxWidth().padding(top = 8.dp),
        )
    } else {
        PhoneField(
            value = number,
            onValueChange = { number = it },
            label = stringResource(R.string.people_number),
            modifier = Modifier.fillMaxWidth().padding(top = 8.dp),
            allowEmpty = true,
        )
    }
    Row(Modifier.padding(top = 8.dp), horizontalArrangement = Arrangement.spacedBy(10.dp), verticalAlignment = Alignment.CenterVertically) {
        Button(
            onClick = { ask("add", if (byCode) name.trim() else "+" + codeDigits(number)) },
            enabled = !busy && if (byCode) name.isNotBlank() else wholeNumber(number),
        ) { Text(stringResource(R.string.people_add)) }
        FilledTonalButton(onClick = { ask("list") }, enabled = !busy) { Text(stringResource(R.string.people_list)) }
        if (busy) CircularProgressIndicator(Modifier.size(22.dp), strokeWidth = 2.dp)
    }
    if (error.isNotEmpty()) {
        Text(error, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error, modifier = Modifier.padding(top = 6.dp))
    }
    people?.firstOrNull { it.name == open }?.let { p ->
        val own = people.firstOrNull { it.own }?.name.orEmpty()
        if (shown == null) ClientDialog(p, own, back, busy, error, onDismiss = { open = null; error = ""; back = false }) { what, who ->
            if (what == "remove" && who == p.name) open = null
            ask(what, who)
        }
    }
}

@Composable
internal fun deviceName(k: DeviceKey): String {
    val name = k.model.ifEmpty { stringResource(R.string.devices_unnamed) }
    return if (k.you) stringResource(R.string.devices_this, name) else name
}

private fun day(seconds: Long) = java.text.DateFormat.getDateInstance(java.text.DateFormat.MEDIUM).format(java.util.Date(seconds * 1000))

/** A device with when it was last used, and a button. */
@Composable
private fun DeviceRow(k: DeviceKey, action: Int?, enabled: Boolean, onClick: () -> Unit) {
    Row(Modifier.fillMaxWidth().padding(vertical = 4.dp), verticalAlignment = Alignment.CenterVertically) {
        Column(Modifier.weight(1f)) {
            Text(deviceName(k), style = MaterialTheme.typography.bodyLarge)
            Text(
                stringResource(R.string.devices_when, day(k.added), day(k.used)),
                style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        if (action != null) TextButton(onClick = onClick, enabled = enabled) { Text(stringResource(action), color = MaterialTheme.colorScheme.error) }
    }
}

/** What an admin may do about one client; [own] is the server's own number, [back] that the device just removed can come back. [onDo] gets what to do and with whom or what, see Tunnel.Manage. */
@Composable
private fun ClientDialog(p: Person, own: String, back: Boolean, busy: Boolean, error: String, onDismiss: () -> Unit, onDo: (String, String) -> Unit) {
    val byName = !p.name.startsWith("+")
    var number by remember { mutableStateOf<String?>(null) } // being typed
    var sure by remember { mutableStateOf<Pair<String, String>?>(null) } // what is asked about first
    sure?.let { (what, who) ->
        AlertDialog(
            onDismissRequest = { sure = null },
            title = { Text(stringResource(if (what == "remove") R.string.people_remove_sure else R.string.devices_drop_sure, if (what == "remove") who else p.keys.firstOrNull { it.id == who }?.model.orEmpty())) },
            text = {
                Text(
                    stringResource(
                        when {
                            what == "remove" && who != p.name -> R.string.people_number_remove_help
                            what == "remove" -> R.string.people_remove_help
                            what == "end" -> R.string.people_old_help
                            else -> R.string.devices_drop_help
                        }
                    )
                )
            },
            confirmButton = {
                TextButton(onClick = { sure = null; onDo(what, who) }) { Text(stringResource(R.string.devices_drop), color = MaterialTheme.colorScheme.error) }
            },
            dismissButton = { TextButton(onClick = { sure = null }) { Text(stringResource(R.string.fallback_cancel)) } },
        )
        return
    }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(p.name) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState())) {
                p.keys.forEach { k -> DeviceRow(k, R.string.devices_drop, !busy) { sure = "drop" to k.id } }
                if (back) Text(stringResource(R.string.devices_back), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                if (p.old) {
                    Text(stringResource(R.string.people_old), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error, modifier = Modifier.padding(top = 4.dp))
                    TextButton(onClick = { sure = "end" to p.name }, enabled = !busy) { Text(stringResource(R.string.people_old_end), color = MaterialTheme.colorScheme.error) }
                }
                p.phones.forEach {
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Text("💬 +$it", Modifier.weight(1f))
                        if ("+$it" != own) TextButton(onClick = { sure = "remove" to "+$it" }, enabled = !busy) { Text(stringResource(R.string.devices_drop), color = MaterialTheme.colorScheme.error) }
                    }
                }
                Button(onClick = { onDo("show", p.name) }, enabled = !busy, modifier = Modifier.fillMaxWidth().padding(top = 12.dp)) {
                    Text(stringResource(if (byName) R.string.people_new_code else R.string.people_how))
                }
                if (byName) Help(if (p.places == 1 && p.keys.isNotEmpty()) R.string.people_new_code_moves else R.string.people_new_code_help)
                if (byName) {
                    val typed = number
                    if (typed != null) PhoneField(
                        value = typed, onValueChange = { number = it }, label = stringResource(R.string.people_number),
                        modifier = Modifier.fillMaxWidth().padding(top = 8.dp), allowEmpty = true,
                    )
                    FilledTonalButton(
                        onClick = {
                            if (typed == null) number = "" else {
                                onDo("number", p.name + " +" + codeDigits(typed))
                                number = null
                            }
                        },
                        enabled = !busy && (typed == null || wholeNumber(typed)), modifier = Modifier.fillMaxWidth().padding(top = 8.dp),
                    ) { Text(stringResource(R.string.people_add_number)) }
                    Help(R.string.people_add_number_help)
                }
                if (busy) CircularProgressIndicator(Modifier.padding(top = 8.dp).size(22.dp), strokeWidth = 2.dp)
                if (error.isNotEmpty()) Text(error, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error, modifier = Modifier.padding(top = 6.dp))
            }
        },
        confirmButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.settings_done)) } },
        dismissButton = {
            TextButton(onClick = { sure = "remove" to p.name }, enabled = !busy) { Text(stringResource(R.string.people_remove), color = MaterialTheme.colorScheme.error) }
        },
    )
}

/** The devices of this phone's own client, and the way to another phone. */
@Composable
internal fun MyDevices(connected: Boolean, me: Person?, onMe: (Person?) -> Unit) {
    val scope = rememberCoroutineScope()
    var busy by remember { mutableStateOf(false) }
    var error by remember { mutableStateOf("") }
    var shown by remember { mutableStateOf<Shown?>(null) }
    var sure by remember { mutableStateOf<DeviceKey?>(null) }
    var back by remember { mutableStateOf(false) } // the removed device can come back by WhatsApp
    val down = stringResource(R.string.people_connect)
    fun ask(what: String, id: String = "") {
        if (busy) return
        busy = true
        error = ""
        scope.launch {
            try {
                val answer = withContext(Dispatchers.IO) { Vpn.mine(what, id) }
                if (what == "move") shown = shown("", answer, move = true) else back = answer.split('\t').getOrNull(4) == "1"
                onMe(parsePeople(withContext(Dispatchers.IO) { Vpn.mine("me") }).firstOrNull())
            } catch (e: Exception) {
                error = if (e.message == "down") down else e.message.orEmpty()
            }
            busy = false
        }
    }
    shown?.let { CodeDialog(it, onDismiss = { shown = null }) } // also while it connects again
    if (!connected) {
        Help(R.string.devices_connect)
        return
    }
    if (me == null) { // still asking, or an older server
        Help(R.string.devices_wait)
        return
    }
    me.keys.forEach { k -> DeviceRow(k, if (k.you) null else R.string.devices_drop, !busy) { sure = k } }
    if (back) Text(stringResource(R.string.devices_back), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
    if (me.places > 1) Text(stringResource(R.string.devices_places, me.places), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
    FilledTonalButton(onClick = { ask("move") }, enabled = !busy, modifier = Modifier.padding(top = 6.dp)) { Text(stringResource(R.string.devices_move)) }
    Help(R.string.devices_move_help)
    if (error.isNotEmpty()) Text(error, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error, modifier = Modifier.padding(top = 6.dp))
    sure?.let { k ->
        AlertDialog(
            onDismissRequest = { sure = null },
            title = { Text(stringResource(R.string.devices_drop_sure, deviceName(k))) },
            text = { Text(stringResource(R.string.devices_drop_help)) },
            confirmButton = { TextButton(onClick = { sure = null; ask("drop", k.id) }) { Text(stringResource(R.string.devices_drop), color = MaterialTheme.colorScheme.error) } },
            dismissButton = { TextButton(onClick = { sure = null }) { Text(stringResource(R.string.fallback_cancel)) } },
        )
    }
}

/** All places are taken: which device leaves? [onChoice] gets its id, or null. */
@Composable
internal fun FullDialog(devices: List<DeviceKey>, onChoice: (String?) -> Unit) {
    AlertDialog(
        onDismissRequest = { onChoice(null) },
        title = { Text(stringResource(R.string.full_title)) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState())) {
                Text(stringResource(R.string.full_help))
                devices.forEach { k -> DeviceRow(k, R.string.full_replace, true) { onChoice(k.id) } }
            }
        },
        confirmButton = {},
        dismissButton = { TextButton(onClick = { onChoice(null) }) { Text(stringResource(R.string.fallback_cancel)) } },
    )
}

/** What a client needs: the access code, to scan from this screen, or as a message with what to do. */
@Composable
private fun CodeDialog(client: Shown, onDismiss: () -> Unit, busy: Boolean = false, error: String = "", onDay: (() -> Unit)? = null) {
    val (name, answer) = client
    val context = LocalContext.current
    val far = client.until - System.currentTimeMillis() > 3_600_000
    val until = DateUtils.formatDateTime(context, client.until, DateUtils.FORMAT_SHOW_TIME or if (far) DateUtils.FORMAT_SHOW_DATE else 0)
    val byCode = '/' in answer // and not the server's number
    val message = if (byCode) stringResource(R.string.people_message, APP_PAGE) + "\n\n" + answer
    else stringResource(R.string.people_message_whatsapp, APP_PAGE, answer.ifEmpty { "?" }) // none while the server is not on WhatsApp
    val qr = remember(answer) { if (byCode) BarcodeEncoder().encodeBitmap(answer, BarcodeFormat.QR_CODE, 640, 640).asImageBitmap() else null }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(if (client.move) stringResource(R.string.devices_move) else stringResource(if (byCode) R.string.people_code else R.string.people_may, name)) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState()), horizontalAlignment = Alignment.CenterHorizontally) {
                if (client.already) Text(
                    stringResource(R.string.people_already) + if (client.by.isEmpty()) "" else " " + stringResource(R.string.people_by, client.by) + ".",
                    modifier = Modifier.padding(bottom = 12.dp),
                )
                if (qr != null) Image(
                    qr, contentDescription = stringResource(R.string.people_qr),
                    modifier = Modifier.size(220.dp).background(Color.White, RoundedCornerShape(12.dp)).padding(6.dp),
                )
                if (client.until > 0) Text(stringResource(R.string.people_until, until), fontWeight = FontWeight.SemiBold, textAlign = TextAlign.Center, modifier = Modifier.padding(top = 12.dp))
                Text(if (client.move) stringResource(R.string.devices_move_code) else if (byCode) stringResource(R.string.people_code_help) else message, style = MaterialTheme.typography.bodySmall, modifier = Modifier.padding(top = 12.dp))
                Row(Modifier.padding(top = 8.dp), horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                    Button(onClick = {
                        val send = Intent(Intent.ACTION_SEND).setType("text/plain").putExtra(Intent.EXTRA_TEXT, message)
                        context.startActivity(Intent.createChooser(send, null))
                    }) { Text(stringResource(R.string.people_send)) }
                    FilledTonalButton(onClick = { copy(context, if (byCode) answer else message, secret = byCode) }) { Text(stringResource(R.string.copy_action)) }
                }
                if (client.until > 0 && !far && onDay != null) TextButton(onClick = onDay, enabled = !busy) { Text(stringResource(R.string.people_day)) }
                if (error.isNotEmpty()) Text(error, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
            }
        },
        confirmButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.settings_done)) } },
    )
}

private const val APP_PAGE = "https://github.com/morkin1792/fresta/releases/latest"
