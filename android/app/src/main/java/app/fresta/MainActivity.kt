package app.fresta

import android.Manifest
import android.content.ClipData
import android.content.ClipDescription
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.net.ConnectivityManager
import android.net.Uri
import android.net.VpnService
import android.os.Build
import android.os.Bundle
import android.os.PowerManager
import android.provider.Settings
import android.os.PersistableBundle
import android.os.SystemClock
import android.telephony.TelephonyManager
import androidx.activity.ComponentActivity
import androidx.activity.compose.BackHandler
import androidx.activity.compose.setContent
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.animation.animateColorAsState
import androidx.compose.animation.core.LinearEasing
import androidx.compose.animation.core.animateDpAsState
import androidx.compose.animation.core.animateFloat
import androidx.compose.animation.core.infiniteRepeatable
import androidx.compose.animation.core.rememberInfiniteTransition
import androidx.compose.animation.core.tween
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.background
import androidx.compose.foundation.Image
import androidx.compose.foundation.clickable
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import com.google.i18n.phonenumbers.NumberParseException
import com.google.i18n.phonenumbers.PhoneNumberUtil
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ColumnScope
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.Checkbox
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.RadioButton
import androidx.compose.material3.Switch
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.produceState
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.ImageBitmap
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.input.VisualTransformation
import androidx.compose.ui.focus.onFocusChanged
import androidx.compose.ui.text.TextRange
import androidx.compose.ui.text.input.TextFieldValue
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import android.widget.Toast
import app.fresta.core.mobile.Mobile
import androidx.core.graphics.drawable.toBitmap
import com.journeyapps.barcodescanner.ScanContract
import com.journeyapps.barcodescanner.ScanOptions
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.withContext
import java.net.Inet4Address
import java.net.NetworkInterface
import java.net.SocketException
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

class MainActivity : ComponentActivity() {
    private var pendingMode = "call"

    private val vpnConsent = registerForActivityResult(ActivityResultContracts.StartActivityForResult()) {
        if (it.resultCode == RESULT_OK) startTunnel(pendingMode)
    }

    // The connection works without the notification, so any answer moves on.
    private val notifications = registerForActivityResult(ActivityResultContracts.RequestPermission()) { askBattery() }
    private val battery = registerForActivityResult(ActivityResultContracts.StartActivityForResult()) { askVpnConsent() }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        pendingMode = savedInstanceState?.getString("pendingMode") ?: pendingMode
        enableEdgeToEdge()
        Vpn.init(this)
        setContent { AppTheme { App(::connect) } }
    }

    override fun onSaveInstanceState(outState: Bundle) {
        super.onSaveInstanceState(outState)
        outState.putString("pendingMode", pendingMode)
    }

    /** Asks for whatever Android still needs to grant, then starts the tunnel. */
    private fun connect(mode: String) {
        pendingMode = mode
        if (Build.VERSION.SDK_INT >= 33 &&
            checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
        ) {
            // Two system dialogs at once would fight; the VPN one follows the answer.
            notifications.launch(Manifest.permission.POST_NOTIFICATIONS)
        } else {
            askBattery()
        }
    }

    /**
     * Asks, once, to be left running when the phone idles: Android otherwise pauses
     * apps it finds idle, and that cuts the tunnel. Whatever the answer, the
     * connection goes ahead; Settings offers it again.
     */
    private fun askBattery() {
        if (!batteryUnrestricted(this) && !Prefs.askedBattery(this)) {
            Prefs.setAskedBattery(this)
            try {
                battery.launch(batteryRequest(this))
                return
            } catch (_: Exception) {
                // no such screen on this device
            }
        }
        askVpnConsent()
    }

    private fun askVpnConsent() {
        // prepare() would switch off the other VPN app.
        val consent = if (Prefs.beside(this)) null else VpnService.prepare(this)
        if (consent != null) vpnConsent.launch(consent) else startTunnel(pendingMode)
    }

    private fun startTunnel(mode: String) {
        startForegroundService(Intent(this, TunnelService::class.java).putExtra(TunnelService.EXTRA_MODE, mode))
    }
}

/**
 * Hands the tunnel's log to any app (a chat, an e-mail) as text, so a problem can be looked into without a
 * computer. The log starts over each time the app starts: share it right after the problem, before closing the app.
 */
private fun shareLog(c: Context) {
    val text = try {
        val f = java.io.File(c.filesDir, "fresta.log")
        val bytes = f.readBytes()
        // Its end is what matters, and a share is limited in size.
        "fresta ${appVersion(c)}, Android ${Build.VERSION.RELEASE}, ${Build.MODEL}\n" + String(bytes, maxOf(0, bytes.size - 60_000), minOf(bytes.size, 60_000), Charsets.UTF_8)
    } catch (_: Exception) {
        ""
    }.ifEmpty { c.getString(R.string.log_empty) }
    try {
        c.startActivity(
            Intent.createChooser(
                Intent(Intent.ACTION_SEND).setType("text/plain").putExtra(Intent.EXTRA_TEXT, text),
                c.getString(R.string.log_share),
            ).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        )
    } catch (_: Exception) {
    }
}

// Both questions go to system services that may refuse or be missing on some
// phones; a settings screen must not die of that, so no answer counts as "fine".
internal fun batteryUnrestricted(c: Context): Boolean = try {
    c.getSystemService(PowerManager::class.java).isIgnoringBatteryOptimizations(c.packageName)
} catch (_: Exception) {
    true
}

internal fun batteryRequest(c: Context) =
    Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS, Uri.parse("package:" + c.packageName))

/** Data Saver is on and this app is not exempt: its data may be cut while in the background. */
internal fun dataRestricted(c: Context): Boolean = try {
    c.getSystemService(ConnectivityManager::class.java).restrictBackgroundStatus == ConnectivityManager.RESTRICT_BACKGROUND_STATUS_ENABLED
} catch (_: Exception) {
    false
}

private val DarkColors = darkColorScheme(
    primary = Color(0xFF1DB981),
    onPrimary = Color(0xFF00281C),
    background = Color(0xFF0B1412),
    onBackground = Color(0xFFE3F1EC),
    surface = Color(0xFF0B1412),
    onSurface = Color(0xFFE3F1EC),
    surfaceVariant = Color(0xFF182622),
    onSurfaceVariant = Color(0xFF9DB5AD),
    surfaceContainerLow = Color(0xFF0F1917),
    surfaceContainer = Color(0xFF14211E),
    surfaceContainerHigh = Color(0xFF1A2925),
    surfaceContainerHighest = Color(0xFF22332E),
    primaryContainer = Color(0xFF0F4634),
    onPrimaryContainer = Color(0xFFBDEFD9),
    secondaryContainer = Color(0xFF1F3B32),
    onSecondaryContainer = Color(0xFFCFEBDF),
    outline = Color(0xFF6E857D),
    outlineVariant = Color(0xFF2B3D37),
    secondary = Color(0xFF17A673), // download, see StatsUi.kt
    tertiary = Color(0xFF4F8FE6), // upload
    error = Color(0xFFFF8A80),
)

private val LightColors = lightColorScheme(
    primary = Color(0xFF0E8F63),
    onPrimary = Color.White,
    background = Color(0xFFF4FAF7),
    onBackground = Color(0xFF0E1F1A),
    surface = Color(0xFFF4FAF7),
    onSurface = Color(0xFF0E1F1A),
    surfaceVariant = Color(0xFFE1EFE9),
    onSurfaceVariant = Color(0xFF51675F),
    surfaceContainerLow = Color(0xFFF4FAF7),
    surfaceContainer = Color.White,
    surfaceContainerHigh = Color(0xFFE7F2ED),
    surfaceContainerHighest = Color(0xFFD9E8E1),
    primaryContainer = Color(0xFFC5EBDB),
    onPrimaryContainer = Color(0xFF00382A),
    secondaryContainer = Color(0xFFD3EBE0),
    onSecondaryContainer = Color(0xFF123A2C),
    outline = Color(0xFF71877F),
    outlineVariant = Color(0xFFD5E3DD),
    secondary = Color(0xFF0E8F63), // download, see StatsUi.kt
    tertiary = Color(0xFF2F6FD0), // upload
)

@Composable
private fun AppTheme(content: @Composable () -> Unit) {
    MaterialTheme(colorScheme = if (isSystemInDarkTheme()) DarkColors else LightColors, content = content)
}

@Composable
private fun App(onConnect: (String) -> Unit) {
    val ui by Vpn.ui.collectAsStateWithLifecycle()
    val dnsCode by Vpn.dnsCode.collectAsStateWithLifecycle()
    val wantLink by Vpn.wantLink.collectAsStateWithLifecycle()
    val link by Vpn.linking.collectAsStateWithLifecycle() // its key can come before it is done
    Surface(Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.background) {
        Box(Modifier.fillMaxSize().safeDrawingPadding()) {
            when {
                !ui.ready -> Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) { CircularProgressIndicator() }
                // An access code is enough to use the app; WhatsApp is linked only when asked for.
                !ui.linked && (dnsCode.isEmpty() || wantLink || link.busy) -> StartScreen(onConnect)
                else -> HomeScreen(ui, onConnect)
            }
        }
    }
}

// ---- First screens ---------------------------------------------------------------

private fun validDnsCode(code: String): Boolean = try {
    Mobile.checkDNSCode(code.trim())
    true
} catch (_: Exception) {
    false
}

@Composable
private fun DnsCodeError(kept: Boolean = false) {
    Text(
        stringResource(if (kept) R.string.dns_invalid_kept else R.string.dns_invalid),
        style = MaterialTheme.typography.bodySmall,
        color = MaterialTheme.colorScheme.error,
        modifier = Modifier.padding(top = 4.dp),
    )
}

/** The two ways in, side by side: the app works with either, and the other can be added later in Settings. */
@Composable
private fun StartScreen(onConnect: (String) -> Unit) {
    val link by Vpn.linking.collectAsStateWithLifecycle()
    val ui by Vpn.ui.collectAsStateWithLifecycle()
    val dnsCode by Vpn.dnsCode.collectAsStateWithLifecycle()
    // Straight to WhatsApp when that is what the user is here for: from Settings, or after losing the link.
    var way by rememberSaveable { mutableStateOf(if (dnsCode.isNotEmpty() || link.busy || ui.unlinked) "whatsapp" else "") }
    val back: () -> Unit = {
        Vpn.cancelLink()
        if (dnsCode.isNotEmpty()) Vpn.wantLink.value = false else way = ""
    }
    BackHandler(enabled = way.isNotEmpty(), onBack = back)
    Column(Modifier.fillMaxSize().verticalScroll(rememberScrollState()).padding(horizontal = 24.dp)) {
        // The same height with and without the button, so the titles line up.
        Box(Modifier.padding(top = 8.dp).height(48.dp), contentAlignment = Alignment.CenterStart) {
            if (way.isNotEmpty()) {
                TextButton(onClick = back, contentPadding = PaddingValues(0.dp)) { Text("‹  " + stringResource(R.string.link_back)) }
            }
        }
        // What was there is of no use any more, so the user is here again: why.
        if (ui.error.isNotEmpty()) {
            Text(ui.error, color = MaterialTheme.colorScheme.error, modifier = Modifier.padding(bottom = 16.dp))
        }
        when (way) {
            "whatsapp" -> LinkScreen()
            "dns" -> DnsScreen(onConnect)
            else -> {
                Title(R.string.start_title, R.string.start_body)
                Way(R.string.start_whatsapp, R.string.start_whatsapp_desc) { way = "whatsapp" }
                Spacer(Modifier.height(12.dp))
                Way(R.string.start_dns, R.string.start_dns_desc) { way = "dns" }
                Spacer(Modifier.height(20.dp))
                Text(
                    stringResource(R.string.start_later),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        }
        Spacer(Modifier.height(24.dp))
    }
}

@Composable
private fun Title(title: Int, body: Int) {
    Text(stringResource(title), style = MaterialTheme.typography.headlineMedium, fontWeight = FontWeight.SemiBold)
    Spacer(Modifier.height(10.dp))
    Text(stringResource(body), style = MaterialTheme.typography.bodyLarge, color = MaterialTheme.colorScheme.onSurfaceVariant)
    Spacer(Modifier.height(20.dp))
}

@Composable
private fun Way(title: Int, description: Int, onClick: () -> Unit) {
    Surface(onClick = onClick, color = MaterialTheme.colorScheme.surfaceContainer, shape = RoundedCornerShape(16.dp), modifier = Modifier.fillMaxWidth()) {
        Row(Modifier.padding(20.dp), verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text(stringResource(title), style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.SemiBold)
                Spacer(Modifier.height(6.dp))
                Text(
                    stringResource(description),
                    style = MaterialTheme.typography.bodyMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            Text("›", style = MaterialTheme.typography.headlineMedium, color = MaterialTheme.colorScheme.primary, modifier = Modifier.padding(start = 16.dp))
        }
    }
}

@Composable
private fun DnsScreen(onConnect: (String) -> Unit) {
    var code by rememberSaveable { mutableStateOf("") }
    var badCode by rememberSaveable { mutableStateOf(false) }
    Title(R.string.dns_title, R.string.dns_body)
    ScanButton(Modifier.fillMaxWidth().height(52.dp)) {
        code = it
        badCode = !validDnsCode(it)
        if (!badCode) useCode(it, onConnect)
    }
    Spacer(Modifier.height(12.dp))
    CodeField(code, badCode) { code = it; badCode = false }
    if (badCode) DnsCodeError()
    Spacer(Modifier.height(18.dp))
    Button(
        onClick = { if (validDnsCode(code)) useCode(code, onConnect) else badCode = true },
        enabled = code.isNotBlank(),
        modifier = Modifier.fillMaxWidth().height(52.dp),
    ) { Text(stringResource(R.string.dns_use_it)) }
}

/** Saves the code. One that works once does not last long, so it is used at once. */
private fun useCode(code: String, onConnect: (String) -> Unit) {
    Vpn.setDnsCode(code)
    if (Mobile.isOnceCode(code.trim())) onConnect("ask")
}

/** For an access code. It works like a password, so the keyboard must not learn it, suggest it or correct it. */
private val codeKeyboard = KeyboardOptions(keyboardType = KeyboardType.Password)

/** The access code lets anybody in who sees it, so it shows only while the eye is on. */
@Composable
internal fun CodeField(code: String, bad: Boolean, modifier: Modifier = Modifier, onChange: (String) -> Unit) {
    var shown by remember { mutableStateOf(false) }
    OutlinedTextField(
        value = code,
        // The whole message with the code in it can be pasted too.
        onValueChange = { onChange(Mobile.findDNSCode(it).ifEmpty { it }) },
        label = { Text(stringResource(R.string.dns_code_label)) },
        singleLine = true,
        keyboardOptions = codeKeyboard,
        visualTransformation = if (shown) VisualTransformation.None else PasswordVisualTransformation(),
        trailingIcon = {
            IconButton(onClick = { shown = !shown }) {
                Icon(
                    painterResource(if (shown) R.drawable.ic_eye_off else R.drawable.ic_eye),
                    contentDescription = stringResource(if (shown) R.string.code_hide else R.string.code_show),
                )
            }
        },
        isError = bad,
        modifier = modifier.fillMaxWidth(),
    )
}

/** Reads an access code off the QR code the server shows. [onCode] gets whatever text the code held. */
@Composable
private fun ScanButton(modifier: Modifier = Modifier, onCode: (String) -> Unit) {
    val prompt = stringResource(R.string.scan_prompt)
    val scan = rememberLauncherForActivityResult(ScanContract()) { it.contents?.let { text -> onCode(text.trim()) } }
    FilledTonalButton(
        onClick = {
            scan.launch(ScanOptions().setDesiredBarcodeFormats(ScanOptions.QR_CODE).setPrompt(prompt).setBeepEnabled(false))
        },
        modifier = modifier,
    ) { Text(stringResource(R.string.scan)) }
}

@Composable
private fun LinkScreen() {
    val link by Vpn.linking.collectAsStateWithLifecycle()
    val ui by Vpn.ui.collectAsStateWithLifecycle()
    // PhoneField fills in the "+CC " of the default country on its own.
    var phone by rememberSaveable { mutableStateOf("") }
    Title(R.string.link_title, R.string.link_body)
    if (ui.unlinked) {
        Surface(color = MaterialTheme.colorScheme.surfaceContainerHigh, shape = RoundedCornerShape(16.dp), modifier = Modifier.fillMaxWidth()) {
            Text(
                stringResource(R.string.link_gone),
                style = MaterialTheme.typography.bodyMedium,
                color = MaterialTheme.colorScheme.error,
                modifier = Modifier.padding(16.dp),
            )
        }
        Spacer(Modifier.height(12.dp))
    }
    Surface(color = MaterialTheme.colorScheme.surfaceContainerHigh, shape = RoundedCornerShape(16.dp), modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp)) {
            Text(
                stringResource(R.string.link_risk),
                style = MaterialTheme.typography.bodyMedium,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            Spacer(Modifier.height(8.dp))
            Text(
                stringResource(R.string.link_trust),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
    }
    Spacer(Modifier.height(20.dp))
    when {
        !link.busy -> {
            PhoneField(phone, { phone = it }, stringResource(R.string.link_phone_label), Modifier.fillMaxWidth())
            if (link.failed) {
                Spacer(Modifier.height(8.dp))
                Text(stringResource(R.string.link_failed), color = MaterialTheme.colorScheme.error)
                if (link.detail.isNotEmpty()) {
                    Text(
                        link.detail,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
            Spacer(Modifier.height(18.dp))
            Button(
                onClick = { Vpn.link(phone) },
                enabled = phone.count { it.isDigit() } >= 8,
                modifier = Modifier.fillMaxWidth().height(52.dp),
            ) {
                Text(stringResource(if (link.failed) R.string.link_retry else R.string.link_get_code))
            }
        }
        link.done -> Waiting(stringResource(R.string.link_key))
        link.code.isEmpty() -> Waiting(stringResource(R.string.link_preparing))
        else -> {
            CodeCard(link.code)
            Spacer(Modifier.height(24.dp))
            Text(stringResource(R.string.link_steps_title), style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
            Spacer(Modifier.height(12.dp))
            listOf(
                R.string.link_step1, R.string.link_step2, R.string.link_step3, R.string.link_step4, R.string.link_step5,
            ).forEachIndexed { i, step -> Step(i + 1, stringResource(step)) }
            Spacer(Modifier.height(20.dp))
            Waiting(stringResource(R.string.link_waiting))
        }
    }
    if (link.busy) {
        // Lets the user fix a wrong number; the field comes back with it.
        TextButton(onClick = { Vpn.cancelLink() }) { Text(stringResource(if (link.done) R.string.link_skip else R.string.link_change_number)) }
    }
}

/** Country chip (flag only: the code lives in the text) + number field + country picker. */
@Composable
internal fun PhoneField(
    value: String,
    onValueChange: (String) -> Unit,
    label: String,
    modifier: Modifier = Modifier,
    allowEmpty: Boolean = false,
    supportingText: String? = null,
) {
    val context = LocalContext.current
    // ~240 libphonenumber lookups: build once, off the main thread. Empty while loading; country() works without it.
    val countries by produceState(emptyList<Country>()) { this.value = withContext(Dispatchers.Default) { buildCountries() } }
    fun norm(v: String) = if (v.isEmpty()) "" else "+" + v.filter { it.isDigit() || it == ' ' }.trimStart()
    var region by rememberSaveable {
        mutableStateOf(
            defaultRegion(context).let { d -> if (value.isEmpty()) d else regionForText(value, d) ?: d }
        )
    }
    // Not from the list, which may still be loading.
    fun country() = makeCountry(region)
    // With allowEmpty a bare "+CC " is only a prefix, not a number.
    fun report(text: String) = if (allowEmpty && codeDigits(text).let { it.isEmpty() || it == country().code.toString() }) "" else text
    var tf by remember {
        mutableStateOf(norm(value).let { n -> TextFieldValue(if (n.isEmpty() && !allowEmpty) "+${country().code} " else n, TextRange(Int.MAX_VALUE)) })
    }
    var picking by rememberSaveable { mutableStateOf(false) }
    // The parent never sees the initial "+CC ", so tell it.
    LaunchedEffect(Unit) { if (value.isEmpty() && !allowEmpty) onValueChange(tf.text) }
    // Follow outside changes, but not the echo of our own.
    LaunchedEffect(value) {
        if (norm(value) != report(tf.text) && !(value.isEmpty() && !allowEmpty && tf.text.isNotEmpty())) {
            val n = norm(value)
            tf = TextFieldValue(n, TextRange(n.length))
            if (n.isNotEmpty()) regionForText(n, region)?.let { region = it }
        }
    }
    OutlinedTextField(
        value = tf,
        onValueChange = { nv ->
            // Free text, but always one leading "+" (put it back if deleted).
            val digits = nv.text.filter { it.isDigit() || it == ' ' }.trimStart()
            if (allowEmpty && codeDigits(digits).isEmpty()) {
                tf = TextFieldValue("")
                onValueChange("")
            } else {
                val text = "+$digits"
                // Keep the user's cursor unless we rewrote their text (then the end is the only sane place).
                tf = TextFieldValue(text, if (text == nv.text) nv.selection else TextRange(text.length))
                regionForText(text, region)?.let { region = it }
                onValueChange(report(text))
            }
        },
        leadingIcon = {
            val c = country()
            Row(
                Modifier.clickable { picking = true }.padding(start = 12.dp, end = 4.dp)
                    .semantics(mergeDescendants = true) { contentDescription = c.name; role = Role.Button },
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text("${c.flag} ▾", style = MaterialTheme.typography.bodyLarge)
            }
        },
        label = { Text(label) },
        placeholder = { Text(stringResource(R.string.link_phone_hint)) },
        supportingText = supportingText?.let { { Text(it) } },
        singleLine = true,
        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Phone),
        modifier = modifier.onFocusChanged { f ->
            // Show the "+CC " prefix on first focus, and drop it again if nothing was typed.
            if (allowEmpty) {
                if (f.isFocused && tf.text.isEmpty()) tf = TextFieldValue("+${country().code} ", TextRange(Int.MAX_VALUE))
                else if (!f.isFocused && report(tf.text).isEmpty()) tf = TextFieldValue("")
            }
        },
    )
    if (picking) {
        CountrySheet(countries, onDismiss = { picking = false }) { c ->
            val text = withCode(tf.text, country().code, c.code)
            tf = TextFieldValue(text, TextRange(text.length))
            region = c.region
            picking = false
            onValueChange(report(text))
        }
    }
}

private data class Country(val region: String, val name: String, val code: Int, val flag: String)

private fun makeCountry(r: String): Country {
    // Flag = the two regional-indicator code points for the ISO letters.
    val flag = String(intArrayOf(0x1F1E6 + (r[0] - 'A'), 0x1F1E6 + (r[1] - 'A')), 0, 2)
    return Country(r, Locale("", r).getDisplayCountry(Locale.getDefault()), PhoneNumberUtil.getInstance().getCountryCodeForRegion(r), flag)
}

private fun buildCountries(): List<Country> {
    // Collator, so accented names sort where a reader expects them.
    val collator = java.text.Collator.getInstance(Locale.getDefault())
    return PhoneNumberUtil.getInstance().supportedRegions.map(::makeCountry).sortedWith { a, b -> collator.compare(a.name, b.name) }
}

/** The SIM's country, then the network's, then the locale's; Brazil if none is a known region. */
private fun defaultRegion(context: Context): String {
    val tm = context.getSystemService(TelephonyManager::class.java)
    val known = PhoneNumberUtil.getInstance().supportedRegions // the same set the country list is built from
    return listOf(tm?.simCountryIso, tm?.networkCountryIso, Locale.getDefault().country)
        .mapNotNull { it?.uppercase() }
        .firstOrNull { it in known } ?: "BR"
}

/** Digits after the "+", spaces dropped. */
internal fun codeDigits(text: String) = text.filter { it.isDigit() }

/** Whether it is long enough for its country, and not too long. */
internal fun wholeNumber(text: String): Boolean = try {
    PhoneNumberUtil.getInstance().let { it.isPossibleNumberWithReason(it.parse("+" + codeDigits(text), null)) == PhoneNumberUtil.ValidationResult.IS_POSSIBLE }
} catch (_: NumberParseException) {
    false
}

/** The region for the longest known calling code the text starts with; the current one if it shares that code. */
private fun regionForText(text: String, current: String): String? {
    val digits = codeDigits(text)
    val util = PhoneNumberUtil.getInstance()
    for (n in minOf(3, digits.length) downTo 1) {
        val code = digits.take(n).toInt()
        if (util.getCountryCodeForRegion(current) == code) return current
        // "001" (non-geographic, e.g. +800) and "ZZ" (unknown) are not in the country list.
        val r = util.getRegionCodeForCountryCode(code)
        if (r in util.supportedRegions) return r
    }
    return null
}

/** Swaps the calling-code prefix for [code], keeping the national digits typed so far. */
private fun withCode(text: String, old: Int, code: Int): String {
    val digits = codeDigits(text)
    val national = if (digits.startsWith(old.toString())) digits.drop(old.toString().length) else digits
    return "+$code $national"
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun CountrySheet(countries: List<Country>, onDismiss: () -> Unit, onPick: (Country) -> Unit) {
    var query by remember { mutableStateOf("") }
    val shown = remember(query, countries) {
        val q = query.trim().removePrefix("+")
        val digits = q.filter { it.isDigit() }
        if (q.isEmpty()) countries
        else countries.filter { it.name.contains(q, ignoreCase = true) || (digits.isNotEmpty() && it.code.toString().contains(digits)) }
    }
    ModalBottomSheet(onDismissRequest = onDismiss) {
        Column(Modifier.padding(horizontal = 12.dp).navigationBarsPadding().imePadding()) {
            OutlinedTextField(
                value = query,
                onValueChange = { query = it },
                label = { Text(stringResource(R.string.country_search)) },
                singleLine = true,
                modifier = Modifier.fillMaxWidth().padding(horizontal = 12.dp),
            )
            Spacer(Modifier.height(8.dp))
            LazyColumn {
                items(shown, key = { it.region }) { c ->
                    Row(
                        Modifier.fillMaxWidth().clickable { onPick(c) }.padding(horizontal = 12.dp, vertical = 12.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(c.flag, fontSize = 22.sp)
                        Spacer(Modifier.width(14.dp))
                        Text(c.name, Modifier.weight(1f), style = MaterialTheme.typography.bodyLarge)
                        Text("+${c.code}", color = MaterialTheme.colorScheme.onSurfaceVariant)
                    }
                }
            }
        }
    }
}

@Composable
private fun Waiting(text: String) {
    Row(verticalAlignment = Alignment.CenterVertically) {
        CircularProgressIndicator(Modifier.size(20.dp), strokeWidth = 2.dp)
        Spacer(Modifier.width(12.dp))
        Text(text, color = MaterialTheme.colorScheme.onSurfaceVariant)
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun CodeCard(code: String) {
    val context = LocalContext.current
    // The code is typed into WhatsApp on this same phone, so have it ready to paste.
    LaunchedEffect(code) { copy(context, code) }
    Surface(
        color = MaterialTheme.colorScheme.surfaceContainerHigh,
        shape = RoundedCornerShape(24.dp),
        modifier = Modifier.fillMaxWidth(),
    ) {
        Column(Modifier.padding(20.dp), horizontalAlignment = Alignment.CenterHorizontally) {
            Text(stringResource(R.string.link_code_title), color = MaterialTheme.colorScheme.onSurfaceVariant)
            Spacer(Modifier.height(8.dp))
            Text(
                code,
                fontFamily = FontFamily.Monospace,
                fontWeight = FontWeight.Bold,
                fontSize = 34.sp,
                letterSpacing = 3.sp,
                color = MaterialTheme.colorScheme.primary,
            )
            Spacer(Modifier.height(4.dp))
            Text(
                stringResource(R.string.link_code_copied),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            Spacer(Modifier.height(16.dp))
            FlowRow(horizontalArrangement = Arrangement.spacedBy(12.dp, Alignment.CenterHorizontally), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                OutlinedButton(onClick = { copy(context, code) }) { Text(stringResource(R.string.link_copy)) }
                listOf(
                    "com.whatsapp" to R.string.link_open_whatsapp,
                    "com.whatsapp.w4b" to R.string.link_open_whatsapp_business,
                ).forEach { (pkg, label) ->
                    val launch = remember(pkg) { context.packageManager.getLaunchIntentForPackage(pkg) }
                    if (launch != null) Button(onClick = { context.startActivity(launch) }) { Text(stringResource(label)) }
                }
            }
        }
    }
}

@Composable
private fun Step(number: Int, text: String) {
    Row(Modifier.padding(vertical = 6.dp), verticalAlignment = Alignment.CenterVertically) {
        Box(
            Modifier.size(26.dp).background(MaterialTheme.colorScheme.primary, CircleShape),
            contentAlignment = Alignment.Center,
        ) {
            Text("$number", color = MaterialTheme.colorScheme.onPrimary, fontWeight = FontWeight.Bold, fontSize = 13.sp)
        }
        Spacer(Modifier.width(14.dp))
        Text(text, style = MaterialTheme.typography.bodyLarge)
    }
}

internal fun copy(context: Context, code: String, secret: Boolean = true) {
    val clip = ClipData.newPlainText("code", code)
    // Keeps the linking code out of clipboard previews.
    if (secret && Build.VERSION.SDK_INT >= 33) {
        clip.description.extras = PersistableBundle().apply { putBoolean(ClipDescription.EXTRA_IS_SENSITIVE, true) }
    }
    context.getSystemService(ClipboardManager::class.java).setPrimaryClip(clip)
}

// ---- Home ------------------------------------------------------------------

private val modes = listOf(
    Triple("auto", R.string.mode_auto, R.string.mode_auto_desc),
    Triple("https", R.string.mode_https, R.string.mode_https_desc),
    Triple("call", R.string.mode_call, R.string.mode_call_desc),
    Triple("files", R.string.mode_files, R.string.mode_files_desc),
    Triple("text", R.string.mode_text, R.string.mode_text_desc),
    Triple("dns", R.string.mode_dns, R.string.mode_dns_desc),
)

@Composable
private fun modeInUse(ui: UiState): String = if (ui.mode == "call" && ui.files) stringResource(R.string.mode_call_files) else modeName(ui.mode)

@Composable
internal fun modeName(mode: String): String = stringResource(modes.firstOrNull { it.first == mode }?.second ?: R.string.mode_call)

@Composable
private fun Notice(text: Int) {
    Surface(color = MaterialTheme.colorScheme.surfaceContainerHigh, shape = RoundedCornerShape(16.dp), modifier = Modifier.fillMaxWidth()) {
        Text(
            stringResource(text),
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.error,
            modifier = Modifier.padding(12.dp),
        )
    }
}

@Composable
private fun HomeScreen(ui: UiState, onConnect: (String) -> Unit) {
    val context = LocalContext.current
    var savedMode by remember { mutableStateOf(Prefs.mode(context)) }
    val dnsCode by Vpn.dnsCode.collectAsStateWithLifecycle()
    // A saved choice may no longer be possible (unlinked, code removed).
    val mode = if (modeAvailable(savedMode, ui.linked, dnsCode.isNotEmpty())) savedMode else "auto"
    var showModes by remember { mutableStateOf(false) }
    // Android may restart the app while a file or QR screen opened from the settings is in front, and what
    // that screen returns is lost unless the settings are still there.
    var showSettings by rememberSaveable { mutableStateOf(false) }
    var showUsage by remember { mutableStateOf(false) }
    val usage by Vpn.usage.collectAsStateWithLifecycle()
    val fallback by Vpn.fallback.collectAsStateWithLifecycle()
    val beside = Prefs.beside(context)
    val outside = Prefs.excluded(context).size
    val active = ui.status != Status.Idle
    // A run that drops keeps its figures on screen while it reconnects.
    val live = ui.status == Status.Connected || ui.status == Status.Reconnecting

    BoxWithConstraints(Modifier.fillMaxSize()) {
        // Fills the screen when everything fits and scrolls when it does not (landscape, large fonts).
        Column(
            Modifier.fillMaxWidth().verticalScroll(rememberScrollState()).heightIn(min = maxHeight)
                .padding(horizontal = 20.dp, vertical = 12.dp),
            horizontalAlignment = Alignment.CenterHorizontally,
            verticalArrangement = Arrangement.SpaceBetween,
        ) {
            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                Text(
                    stringResource(R.string.app_name),
                    style = MaterialTheme.typography.titleLarge,
                    fontWeight = FontWeight.SemiBold,
                    modifier = Modifier.padding(start = 4.dp),
                )
                Spacer(Modifier.weight(1f))
                IconButton(onClick = { showSettings = true }) {
                    Icon(painterResource(R.drawable.ic_settings), contentDescription = stringResource(R.string.settings_title))
                }
            }
            HomeStatus(ui, beside, outside) {
                // A code that is still to be used is, whatever way is chosen for later.
                if (active) Vpn.stop() else onConnect(resolveMode(if (Mobile.isOnceCode(dnsCode)) "auto" else mode, ui.linked, dnsCode.isNotEmpty()))
            }
            Column(
                Modifier.widthIn(max = 560.dp),
                horizontalAlignment = Alignment.CenterHorizontally,
                verticalArrangement = Arrangement.spacedBy(10.dp),
            ) {
                if (ui.unlinked) Notice(R.string.notice_unlinked)
                if (live) {
                    if (ui.notice.isNotEmpty()) Notice(
                        when (ui.notice) {
                            "update-client" -> R.string.notice_update_client
                            "ask-number" -> R.string.notice_ask_number
                            "code-used" -> R.string.error_code_used
                            "code-expired" -> R.string.error_code_expired
                            else -> R.string.notice_update_server
                        }
                    )
                    LiveStats(ui)
                }
                if (usage.total > 0) UsageCard(usage, week = !live) { showUsage = true }
                // The way in use is under the title while connected, and can only be changed when not.
                if (!active) {
                    Surface(onClick = { showModes = true }, shape = RoundedCornerShape(50), color = MaterialTheme.colorScheme.surfaceContainerHigh) {
                        Row(Modifier.padding(horizontal = 18.dp, vertical = 12.dp)) {
                            Text(stringResource(R.string.mode_title) + ": ", color = MaterialTheme.colorScheme.onSurfaceVariant)
                            Text(modeName(mode) + "  ▾", fontWeight = FontWeight.SemiBold)
                        }
                    }
                    if (ui.linked && ui.phone.isNotEmpty()) {
                        Text(
                            stringResource(R.string.home_linked, ui.phone),
                            style = MaterialTheme.typography.labelMedium,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                }
            }
        }
    }

    if (showModes) {
        ModeSheet(mode, ui.linked, dnsCode.isNotEmpty(), onDismiss = { showModes = false }) {
            savedMode = it
            Prefs.setMode(context, it)
            showModes = false
        }
    }
    if (showSettings) SettingsSheet(onConnect) { showSettings = false }
    val full by Vpn.full.collectAsStateWithLifecycle()
    full?.let { devices ->
        FullDialog(devices) { id ->
            Vpn.full.value = null
            if (id != null) {
                Vpn.replace(id)
                onConnect(resolveMode("auto", ui.linked, dnsCode.isNotEmpty()))
            } else if (Mobile.isOnceCode(dnsCode)) {
                Prefs.codeBefore(context).let { if (it.isNotEmpty()) Vpn.setDnsCode(it) } // it goes on with what it had
            }
        }
    }
    if (showUsage) UsageSheet(usage) { showUsage = false }
    fallback?.let { failed ->
        FallbackDialog(failed, dnsCode.isNotEmpty()) { choice ->
            Vpn.fallback.value = null
            if (choice != null) onConnect(choice)
        }
    }
}

private const val LOCAL_PROXY_PORT = Mobile.SocksLocalPort.toInt()
private const val WIREGUARD_PORT = Mobile.WireGuardPort.toInt()

/** The big button and, under it, what the connection is doing. [outside]: how many apps the user keeps out of the VPN. */
@Composable
internal fun HomeStatus(ui: UiState, beside: Boolean, outside: Int, onTap: () -> Unit) {
    val active = ui.status != Status.Idle
    Column(Modifier.padding(vertical = 16.dp), horizontalAlignment = Alignment.CenterHorizontally) {
        val title = stringResource(
            when (ui.status) {
                Status.Idle -> R.string.home_idle
                Status.Connecting -> R.string.home_connecting
                Status.Connected -> if (ui.bare) R.string.home_bare else R.string.home_connected
                Status.Reconnecting -> R.string.home_reconnecting
                Status.Paused -> if (ui.networks == "mobile") R.string.home_waiting_mobile else R.string.home_waiting_wifi
            }
        )
        ConnectButton(if (ui.bare) Status.Paused else ui.status, title, onTap) // not the look of all being well
        Spacer(Modifier.height(if (ui.connectedAt == 0L) 20.dp else 8.dp))
        Text(title, style = MaterialTheme.typography.headlineSmall, fontWeight = FontWeight.SemiBold)
        Spacer(Modifier.height(6.dp))
        when {
            ui.status == Status.Paused -> Text(
                stringResource(R.string.home_paused_hint),
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                textAlign = TextAlign.Center,
            )
            // Without these the user would think the whole phone is in the tunnel.
            ui.bare -> Text(
                stringResource(if (beside) R.string.beside_bare else R.string.home_bare_help),
                color = MaterialTheme.colorScheme.error,
                textAlign = TextAlign.Center,
            )
            ui.status == Status.Connected && beside -> Text(
                stringResource(R.string.beside_home, modeInUse(ui)),
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                textAlign = TextAlign.Center,
            )
            active -> Text(
                stringResource(R.string.home_via, modeInUse(ui)) + if (ui.connectedAt == 0L) "" else " · " + sinceText(ui.connectedAt),
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            ui.error.isNotEmpty() -> Text(
                stringResource(R.string.home_error, ui.error),
                color = MaterialTheme.colorScheme.error,
                textAlign = TextAlign.Center,
            )
            else -> Text(
                stringResource(if (beside) R.string.beside_idle_hint else R.string.home_idle_hint),
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                textAlign = TextAlign.Center,
            )
        }
        if (ui.status == Status.Reconnecting && ui.error.isNotEmpty()) {
            Spacer(Modifier.height(2.dp))
            Text(
                stringResource(R.string.home_offline, ui.error),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                textAlign = TextAlign.Center,
            )
        }
        if (ui.status == Status.Connected) {
            val level = when (ui.dnsLevel) {
                "direct" -> R.string.dns_level_direct
                "tcp" -> R.string.dns_level_tcp
                "port53" -> R.string.dns_level_port53
                "direct-dns" -> R.string.dns_level_direct_dns
                "resolver" -> R.string.dns_level_resolver
                "small" -> R.string.dns_level_small
                else -> null
            }
            if ((ui.mode == "https" || ui.mode == "dns") && level != null) {
                Spacer(Modifier.height(2.dp))
                Text(
                    stringResource(level),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    textAlign = TextAlign.Center,
                )
            }
            if (outside > 0 && !beside) {
                Spacer(Modifier.height(2.dp))
                Text(
                    stringResource(R.string.home_outside, outside),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    textAlign = TextAlign.Center,
                )
            }
            Spacer(Modifier.height(2.dp))
            Text(
                stringResource(R.string.home_connected_hint),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                textAlign = TextAlign.Center,
            )
        }
    }
}

@Composable
private fun ConnectButton(status: Status, label: String, onClick: () -> Unit) {
    val scheme = MaterialTheme.colorScheme
    val busy = status == Status.Connecting || status == Status.Reconnecting
    val fill by animateColorAsState(if (status == Status.Connected) scheme.primary else scheme.surfaceContainerHigh, label = "fill")
    val glyph by animateColorAsState(
        when {
            status == Status.Connected -> scheme.onPrimary
            busy || status == Status.Paused -> scheme.primary // waiting, not spinning
            else -> scheme.onSurfaceVariant
        },
        label = "glyph",
    )
    // Smaller once connected: the figures need the room then.
    val across by animateDpAsState(if (status == Status.Connected || status == Status.Reconnecting) 148.dp else 212.dp, label = "size")

    Box(Modifier.size(across), contentAlignment = Alignment.Center) {
        // Drawn frame by frame, so only while it shows something that moves.
        // The spinner runs only while there is something to wait for: an animation draws every frame.
        if (busy) {
            val angle by rememberInfiniteTransition(label = "motion")
                .animateFloat(0f, 360f, infiniteRepeatable(tween(1400, easing = LinearEasing)), label = "angle")
            Canvas(Modifier.fillMaxSize()) {
                val inset = 4.dp.toPx()
                drawArc(
                    color = scheme.primary,
                    startAngle = angle,
                    sweepAngle = 110f,
                    useCenter = false,
                    topLeft = Offset(inset, inset),
                    size = Size(size.width - 2 * inset, size.height - 2 * inset),
                    style = Stroke(4.dp.toPx(), cap = StrokeCap.Round),
                )
            }
        } else if (status == Status.Connected) {
            Box(Modifier.fillMaxSize().background(scheme.primary.copy(alpha = 0.14f), CircleShape))
        }
        Surface(
            onClick = onClick,
            shape = CircleShape,
            color = fill,
            shadowElevation = 4.dp,
            modifier = Modifier.size(across * 0.78f).semantics {
                contentDescription = label
                role = Role.Button
            },
        ) {
            // A power symbol: a ring open at the top, with a bar through the gap.
            Canvas(Modifier.fillMaxSize().padding(across * 0.25f)) {
                val width = size.width * 0.11f
                drawArc(glyph, startAngle = -55f, sweepAngle = 290f, useCenter = false, style = Stroke(width, cap = StrokeCap.Round))
                drawLine(
                    glyph,
                    start = Offset(size.width / 2, -size.width * 0.05f),
                    end = Offset(size.width / 2, size.height * 0.44f),
                    strokeWidth = width,
                    cap = StrokeCap.Round,
                )
            }
        }
    }
}

/** How long the run has been up, kept moving while there is no traffic to redraw for. */
@Composable
private fun sinceText(connectedAt: Long): String {
    var now by remember { mutableStateOf(SystemClock.elapsedRealtime()) }
    LaunchedEffect(connectedAt) {
        while (true) {
            now = SystemClock.elapsedRealtime()
            delay(1000)
        }
    }
    return duration((now - connectedAt).coerceAtLeast(0))
}

/**
 * The phone's address on its hotspot, where the devices there reach it. Not those on networks the phone itself is on,
 * such as a Wi-Fi beside the hotspot: the proxies let nobody in from there.
 */
private fun hotspotAddresses(): List<String> = try {
    val ifaces = NetworkInterface.getNetworkInterfaces().toList()
        .filter { it.isUp && !it.isLoopback && listOf("rmnet", "ccmni").none { p -> it.name.startsWith(p) } } // not cellular
    fun addrs(list: List<NetworkInterface>) = list
        .flatMap { it.inetAddresses.toList() }
        .filter { it is Inet4Address && it.isSiteLocalAddress && it.hostAddress != TunnelService.ADDRESS }
        .mapNotNull { it.hostAddress }
        .filterNot(Vpn::onNetwork)
    // Wi-Fi and hotspot interfaces first; anything else only if they have nothing.
    val wifi = ifaces.filter { i -> listOf("wlan", "ap", "swlan", "softap").any { i.name.startsWith(it) } }
    addrs(wifi).ifEmpty { addrs(ifaces) }
} catch (_: SocketException) {
    emptyList()
}

internal fun rate(bytesPerSecond: Long): String {
    val bits = bytesPerSecond * 8
    return if (bits >= 1_000_000) String.format(Locale.getDefault(), "%.1f Mbps", bits / 1e6) else "${bits / 1000} kbps"
}

internal fun amount(bytes: Long): String = when {
    bytes >= 1 shl 30 -> String.format(Locale.getDefault(), "%.2f GB", bytes / 1073741824.0)
    bytes >= 100 shl 20 -> "${bytes shr 20} MB" // the decimal would change every second and say nothing
    bytes >= 1 shl 20 -> String.format(Locale.getDefault(), "%.1f MB", bytes / 1048576.0)
    else -> "${bytes / 1024} KB"
}

private fun duration(millis: Long): String {
    val s = millis / 1000
    return if (s >= 3600) String.format(Locale.ROOT, "%d:%02d:%02d", s / 3600, s / 60 % 60, s % 60)
    else String.format(Locale.ROOT, "%02d:%02d", s / 60, s % 60)
}

// ---- Sheets and dialogs ----------------------------------------------------

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun ModeSheet(current: String, linked: Boolean, hasDns: Boolean, onDismiss: () -> Unit, onPick: (String) -> Unit) {
    ModalBottomSheet(onDismissRequest = onDismiss) {
        Column(Modifier.padding(horizontal = 12.dp).navigationBarsPadding()) {
            Text(
                stringResource(R.string.mode_title),
                style = MaterialTheme.typography.titleLarge,
                fontWeight = FontWeight.SemiBold,
                modifier = Modifier.padding(horizontal = 12.dp, vertical = 8.dp),
            )
            modes.filter { modeAvailable(it.first, linked, hasDns) }.forEach { (id, name, description) ->
                Row(
                    Modifier.fillMaxWidth().selectable(id == current, role = Role.RadioButton) { onPick(id) }.padding(horizontal = 4.dp, vertical = 10.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    RadioButton(selected = id == current, onClick = null, modifier = Modifier.padding(horizontal = 10.dp))
                    Column {
                        Text(stringResource(name), style = MaterialTheme.typography.titleMedium)
                        Text(
                            stringResource(if (id == "auto" && !linked) R.string.mode_auto_desc_dns else description),
                            style = MaterialTheme.typography.bodyMedium,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                }
            }
            if (!hasDns) Box(Modifier.padding(horizontal = 12.dp)) { Help(R.string.mode_more_later) }
            Spacer(Modifier.height(16.dp))
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun SettingsSheet(onConnect: (String) -> Unit, onDismiss: () -> Unit) {
    val context = LocalContext.current
    val ui by Vpn.ui.collectAsStateWithLifecycle()
    var server by remember { mutableStateOf(Prefs.server(context).ifEmpty { ui.phone }) }
    // What stays in use while the field is empty or holds half a number.
    val goodServer = remember { Prefs.goodServer(context) ?: Prefs.server(context) }
    val linked = ui.linked
    // Linking and unlinking occupy the worker thread that Disconnect needs, and unlinking stops a running tunnel.
    val idle = ui.status == Status.Idle
    val dnsCode by Vpn.dnsCode.collectAsStateWithLifecycle()
    // The phone's own key is nothing to look at, or to pass on: the field is for another code.
    val ownKey = dnsCode.isNotEmpty() && dnsCode == Prefs.givenCode(context)
    var dns by remember(dnsCode) { mutableStateOf(if (ownKey) "" else dnsCode) }
    val dnsBad = dns.isNotBlank() && !validDnsCode(dns)
    val share by Vpn.share.collectAsStateWithLifecycle()
    val shareError by Vpn.shareError.collectAsStateWithLifecycle()
    val rooted = remember { RootShare.possible(context) }
    val rootShare by Vpn.rootShare.collectAsStateWithLifecycle()
    val rootError by RootShare.error.collectAsStateWithLifecycle()
    val rootActive by RootShare.active.collectAsStateWithLifecycle()
    // Polled: the hotspot may be turned on after the switch, and the address only exists then.
    var addresses by remember { mutableStateOf(emptyList<String>()) }
    // Polled too: both are changed on system screens the user comes back from.
    var beside by remember { mutableStateOf(Prefs.beside(context)) }
    var callFiles by remember { mutableStateOf(Prefs.callFiles(context)) }
    val connected = ui.status == Status.Connected
    val admin by Vpn.admin.collectAsStateWithLifecycle()
    var people by remember { mutableStateOf<List<Person>?>(null) }
    var me by remember { mutableStateOf<Person?>(null) }
    LaunchedEffect(connected, dnsCode) { // also when it has just got its key; the answer also says whether this phone is an admin
        var tries = 0
        while (connected) {
            val answer = withContext(Dispatchers.IO) { runCatching { parsePeople(Vpn.manage("list")) } }
            answer.onSuccess { people = it }
            withContext(Dispatchers.IO) { runCatching { parsePeople(Vpn.mine("me")) } }.onSuccess { me = it.firstOrNull() }
            // An older server does not know "me", so that is not asked for ever.
            if ((answer.isSuccess || answer.exceptionOrNull()?.message in listOf("denied", "old")) && (me != null || ++tries > 3)) break
            delay(5000) // a slow line can lose the question
        }
    }
    var showApps by remember { mutableStateOf(false) }
    var excludedCount by remember { mutableStateOf(Prefs.excluded(context).size) }
    var battery by remember { mutableStateOf(batteryUnrestricted(context)) }
    var dataSaver by remember { mutableStateOf(dataRestricted(context)) }
    LaunchedEffect(Unit) {
        while (true) {
            battery = batteryUnrestricted(context)
            dataSaver = dataRestricted(context)
            delay(1000)
        }
    }
    LaunchedEffect(share) {
        while (share) {
            addresses = withContext(Dispatchers.IO) { hotspotAddresses() }
            delay(2000)
        }
        addresses = emptyList()
    }
    if (showApps) {
        AppsSheet {
            showApps = false
            excludedCount = Prefs.excluded(context).size
        }
    }
    ModalBottomSheet(onDismissRequest = onDismiss, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)) {
        Column(Modifier.padding(horizontal = 16.dp).navigationBarsPadding().imePadding().verticalScroll(rememberScrollState())) {
            Text(stringResource(R.string.settings_title), style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.SemiBold)
            Section("WhatsApp") {
                if (linked) {
                    PhoneField(
                        value = server,
                        onValueChange = {
                            server = it
                            // Its own number is saved as none, and so follows the phone if that is linked to another.
                            Prefs.setServer(context, if (codeDigits(it) == codeDigits(ui.phone)) "" else if (wholeNumber(it)) it else goodServer)
                        },
                        label = stringResource(R.string.settings_server),
                        modifier = Modifier.fillMaxWidth(),
                        allowEmpty = true,
                        supportingText = if (codeDigits(server) == codeDigits(ui.phone) || wholeNumber(server)) stringResource(R.string.settings_server_help)
                        else stringResource(R.string.settings_server_kept, codeDigits(goodServer.ifEmpty { ui.phone })),
                    )
                    Spacer(Modifier.height(8.dp))
                }
                if (!idle) {
                    Help(R.string.settings_disconnect_first)
                } else if (linked) {
                    OutlinedButton(
                        onClick = {
                            Vpn.unlink()
                            onDismiss()
                        },
                        colors = ButtonDefaults.outlinedButtonColors(contentColor = MaterialTheme.colorScheme.error),
                    ) { Text(stringResource(R.string.settings_unlink)) }
                    Help(R.string.settings_unlink_help)
                } else {
                    FilledTonalButton(onClick = {
                        Vpn.wantLink.value = true
                        onDismiss()
                    }) { Text(stringResource(R.string.settings_link_whatsapp)) }
                }
            }
            Section(stringResource(R.string.settings_dns_title)) {
                Help(if (ownKey) R.string.settings_dns_given else R.string.settings_dns_help)
                if (idle) {
                    // A code that is still to be used can be taken back: then what was there before counts again.
                    val before = if (Mobile.isOnceCode(dnsCode)) Prefs.codeBefore(context) else ""
                    val setCode: (String) -> Unit = {
                        dns = it
                        // Without WhatsApp the code is the only way in: an empty field never replaces it.
                        if (it.isBlank()) {
                            if (before.isNotEmpty() || linked && !ownKey) Vpn.setDnsCode(before)
                        } else if (validDnsCode(it)) {
                            useCode(it, onConnect)
                            if (Mobile.isOnceCode(it.trim())) onDismiss()
                        }
                    }
                    // Typed text counts only with the button: the beginning of a code can look like a whole one.
                    CodeField(dns, dnsBad, Modifier.padding(top = 8.dp)) { dns = it }
                    if (dns.trim() != (if (ownKey) "" else dnsCode)) {
                        Button(onClick = { setCode(dns) }, enabled = !dnsBad && (dns.isNotBlank() || linked || before.isNotEmpty()), modifier = Modifier.padding(top = 6.dp)) {
                            Text(stringResource(R.string.dns_use_it))
                        }
                    }
                    // A saved code keeps working while the field holds something else: say so.
                    if (dnsBad) DnsCodeError(kept = dnsCode.isNotEmpty())
                    if (!linked && !ownKey && before.isEmpty() && dns.isBlank()) Help(R.string.settings_dns_keep)
                    ScanButton(Modifier.padding(top = 6.dp), setCode)
                } else {
                    Help(R.string.settings_code_disconnect)
                }
            }
            if (dnsCode.isNotEmpty() || linked) Section(stringResource(R.string.devices_title)) { MyDevices(connected, me) { me = it } }
            if (admin) Section(stringResource(R.string.people_title)) { People(connected, people) { people = it } }
            Section(stringResource(R.string.networks_title)) {
                listOf("any" to R.string.networks_any, "mobile" to R.string.networks_mobile, "wifi" to R.string.networks_wifi).forEach { (id, name) ->
                    Row(
                        Modifier.fillMaxWidth().selectable(ui.networks == id, role = Role.RadioButton) { Vpn.setNetworks(id) }.padding(vertical = 10.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        RadioButton(selected = ui.networks == id, onClick = null, modifier = Modifier.padding(end = 14.dp))
                        Text(stringResource(name), style = MaterialTheme.typography.bodyLarge)
                    }
                }
                Help(R.string.networks_help)
            }
            if (linked) Section(stringResource(R.string.callfiles_title), {
                Switch(checked = callFiles, onCheckedChange = { callFiles = it; Prefs.setCallFiles(context, it) })
            }) {
                Help(R.string.callfiles_help)
            }
            Section(stringResource(R.string.apps_title)) {
                Help(R.string.apps_help)
                FilledTonalButton(onClick = { showApps = true }, modifier = Modifier.padding(top = 6.dp)) {
                    Text(if (excludedCount == 0) stringResource(R.string.apps_choose) else stringResource(R.string.apps_count, excludedCount))
                }
            }
            Section(stringResource(R.string.beside_title), {
                Switch(checked = beside, enabled = idle, onCheckedChange = { beside = it; Prefs.setBeside(context, it) })
            }) {
                Help(R.string.beside_help)
                if (!idle) Help(R.string.beside_disconnect_first)
                if (beside) {
                    WireGuardSteps()
                    StepsTitle(R.string.beside_openvpn)
                    Step(1, stringResource(R.string.beside_openvpn_proxy))
                    CopyRow(R.string.copy_address_socks, "127.0.0.1")
                    CopyRow(R.string.copy_port_socks, "$LOCAL_PROXY_PORT")
                    Spacer(Modifier.height(6.dp))
                    Step(2, stringResource(R.string.beside_openvpn_apps, stringResource(R.string.app_name)))
                    Step(3, stringResource(R.string.beside_order))
                }
            }
            if (rooted) {
                Section(stringResource(R.string.root_title), {
                    Switch(checked = rootShare, enabled = !beside, onCheckedChange = { Vpn.setRootShare(it) })
                }) {
                    Help(R.string.root_help)
                    if (beside) Help(R.string.root_not_beside)
                    if (rootError != null || rootActive.isNotEmpty()) {
                        Text(
                            rootError ?: stringResource(R.string.root_active),
                            style = MaterialTheme.typography.bodySmall,
                            color = if (rootError != null) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.primary,
                            modifier = Modifier.padding(top = 4.dp),
                        )
                    }
                    val rootApp = remember { RootShare.rootApp(context) }
                    if (rootError != null && rootApp != null) {
                        FilledTonalButton(onClick = { context.startActivity(rootApp) }, modifier = Modifier.padding(top = 6.dp)) {
                            Text(stringResource(R.string.root_open, rootApp.resolveActivityInfo(context.packageManager, 0).loadLabel(context.packageManager)))
                        }
                    }
                }
            }
            Section(stringResource(R.string.share_title), { Switch(checked = share, onCheckedChange = { Vpn.setShare(it) }) }) {
                Help(R.string.share_help)
                if (shareError.isNotEmpty()) {
                    Text(
                        shareError,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.error,
                        modifier = Modifier.padding(top = 4.dp),
                    )
                }
                if (share) {
                    Text(
                        stringResource(if (addresses.isEmpty()) R.string.share_no_address else R.string.share_steps),
                        style = MaterialTheme.typography.bodyMedium,
                        modifier = Modifier.padding(top = 8.dp),
                    )
                    addresses.forEach { CopyRow(R.string.copy_host, it) }
                    CopyRow(R.string.copy_port_http, "${Prefs.SHARE_PORT}")
                    CopyRow(R.string.copy_port_socks, "${Mobile.SocksSharePort}")
                }
            }
            Section(stringResource(R.string.bg_title)) {
                Help(if (battery) R.string.bg_battery_ok else R.string.bg_battery_help)
                if (!battery) {
                    FilledTonalButton(
                        onClick = {
                            try {
                                context.startActivity(batteryRequest(context))
                            } catch (_: Exception) {
                            }
                        },
                        modifier = Modifier.padding(top = 6.dp),
                    ) { Text(stringResource(R.string.bg_battery_allow)) }
                }
                if (dataSaver) {
                    Help(R.string.bg_data_help)
                    FilledTonalButton(
                        onClick = {
                            try {
                                context.startActivity(
                                    Intent(Settings.ACTION_IGNORE_BACKGROUND_DATA_RESTRICTIONS_SETTINGS, Uri.parse("package:" + context.packageName))
                                )
                            } catch (_: Exception) {
                            }
                        },
                        modifier = Modifier.padding(top = 6.dp),
                    ) { Text(stringResource(R.string.bg_data_allow)) }
                }
            }
            Section(stringResource(R.string.tile_title)) {
                Help(R.string.tile_help)
                if (Build.VERSION.SDK_INT >= 33) {
                    FilledTonalButton(onClick = { addTile(context) }, modifier = Modifier.padding(top = 6.dp)) { Text(stringResource(R.string.tile_add)) }
                }
            }
            Section(stringResource(R.string.log_title)) {
                Help(R.string.log_share_help)
                FilledTonalButton(onClick = { shareLog(context) }, modifier = Modifier.padding(top = 6.dp)) { Text(stringResource(R.string.log_share)) }
            }
            Row(Modifier.fillMaxWidth().padding(top = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                Text(
                    stringResource(R.string.settings_version, appVersion(context)),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    modifier = Modifier.weight(1f).padding(start = 4.dp),
                )
                TextButton(onClick = onDismiss) { Text(stringResource(R.string.settings_done)) }
            }
            Spacer(Modifier.height(8.dp))
        }
    }
}

private fun appVersion(c: Context): String = c.packageManager.getPackageInfo(c.packageName, 0).versionName ?: ""

/** A value to type somewhere else: large, and a tap copies it. */
@Composable
private fun CopyRow(label: Int, value: String) {
    val context = LocalContext.current
    Surface(
        onClick = {
            copy(context, value, secret = false)
            // Newer versions of Android show what was copied themselves.
            if (Build.VERSION.SDK_INT < 33) Toast.makeText(context, context.getString(R.string.copied, value), Toast.LENGTH_SHORT).show()
        },
        color = MaterialTheme.colorScheme.surfaceContainerHighest,
        shape = RoundedCornerShape(12.dp),
        modifier = Modifier.fillMaxWidth().padding(top = 8.dp),
    ) {
        Row(Modifier.padding(horizontal = 14.dp, vertical = 10.dp), verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text(stringResource(label), style = MaterialTheme.typography.labelMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
                Text(value, style = MaterialTheme.typography.titleLarge, fontFamily = FontFamily.Monospace, fontWeight = FontWeight.SemiBold)
            }
            Text(stringResource(R.string.copy_action), style = MaterialTheme.typography.labelLarge, color = MaterialTheme.colorScheme.primary)
        }
    }
}

@Composable
private fun StepsTitle(title: Int) {
    Text(stringResource(title), style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(top = 18.dp, bottom = 4.dp))
}

/** Takes the user's WireGuard file and gives back a copy that connects through this app. */
@Composable
internal fun WireGuardSteps() {
    val context = LocalContext.current
    var endpoint by remember { mutableStateOf(Prefs.wireGuard(context)) }
    var failed by remember { mutableStateOf(false) }
    // Survives a rotation while the system's file screens are open.
    var changed by rememberSaveable { mutableStateOf("") }
    var server by rememberSaveable { mutableStateOf("") }
    val save = rememberLauncherForActivityResult(ActivityResultContracts.CreateDocument("application/octet-stream")) { uri ->
        if (uri != null) try {
            context.contentResolver.openOutputStream(uri, "wt")!!.use { it.write(changed.toByteArray()) }
            Prefs.setWireGuard(context, server)
            endpoint = server
        } catch (_: Exception) {
            failed = true
        }
        changed = "" // it holds a private key
    }
    var several by remember { mutableStateOf(emptyList<Pair<String, WireGuardFile>>()) }
    val use: (WireGuardFile) -> Unit = {
        several = emptyList()
        changed = it.text
        server = it.endpoint
        // WireGuard names the VPN after the file and takes no "(1)" in it, which Android adds to a name in use.
        save.launch("fresta-" + SimpleDateFormat("HHmmss", Locale.US).format(Date()) + ".conf")
    }
    val open = rememberLauncherForActivityResult(ActivityResultContracts.OpenDocument()) { uri ->
        if (uri != null) {
            val files = try {
                val outside = outsideOtherVpn(context)
                context.contentResolver.openInputStream(uri)!!.use(::wireGuardFiles)
                    .mapNotNull { (name, conf) -> throughTunnel(conf, WIREGUARD_PORT, outside)?.let { name to it } }
            } catch (_: Exception) {
                emptyList()
            }
            failed = files.isEmpty()
            if (files.size == 1) use(files[0].second) else several = files
        }
    }
    if (several.isNotEmpty()) WhichVpn(several, onDismiss = { several = emptyList() }, onPick = use)
    StepsTitle(R.string.beside_wireguard)
    Step(1, stringResource(R.string.beside_wireguard_pick))
    FilledTonalButton(onClick = { open.launch(arrayOf("*/*")) }, modifier = Modifier.padding(start = 40.dp)) {
        Text(stringResource(R.string.beside_wireguard_open))
    }
    if (failed || endpoint.isNotEmpty()) {
        Text(
            if (failed) stringResource(R.string.beside_wireguard_bad) else stringResource(R.string.beside_wireguard_ready, endpoint),
            style = MaterialTheme.typography.bodySmall,
            color = if (failed) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.primary,
            modifier = Modifier.padding(start = 40.dp, bottom = 6.dp),
        )
    }
    Step(2, stringResource(R.string.beside_wireguard_import))
    Step(3, stringResource(R.string.beside_order))
}

/** The archive has more than one VPN, and only one at a time can go through this app. */
@Composable
internal fun WhichVpn(files: List<Pair<String, WireGuardFile>>, onDismiss: () -> Unit, onPick: (WireGuardFile) -> Unit) {
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(stringResource(R.string.beside_wireguard_which)) },
        text = {
            LazyColumn {
                items(files) { (name, file) ->
                    Column(Modifier.fillMaxWidth().clickable { onPick(file) }.padding(vertical = 10.dp)) {
                        Text(name, style = MaterialTheme.typography.bodyLarge)
                        Text(file.endpoint, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
                    }
                }
            }
        },
        confirmButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.fallback_cancel)) } },
    )
}

/** This app and those the user chose; only those installed, as WireGuard refuses a file that names an app the phone does not have. */
private fun outsideOtherVpn(c: Context) = (Prefs.excluded(c) + c.packageName).filter {
    try {
        c.packageManager.getPackageInfo(it, 0)
        true
    } catch (_: PackageManager.NameNotFoundException) {
        false
    }
}

/** One subject in Settings, on a card of its own. */
@Composable
private fun Section(title: String, trailing: @Composable () -> Unit = {}, content: @Composable ColumnScope.() -> Unit) {
    Surface(
        color = MaterialTheme.colorScheme.surfaceContainer,
        shape = RoundedCornerShape(20.dp),
        modifier = Modifier.fillMaxWidth().padding(top = 12.dp),
    ) {
        Column(Modifier.padding(16.dp)) {
            Row(Modifier.padding(bottom = 4.dp), verticalAlignment = Alignment.CenterVertically) {
                Text(title, style = MaterialTheme.typography.titleMedium, modifier = Modifier.weight(1f))
                trailing()
            }
            content()
        }
    }
}

@Composable
internal fun Help(text: Int) {
    Text(
        stringResource(text),
        style = MaterialTheme.typography.bodySmall,
        color = MaterialTheme.colorScheme.onSurfaceVariant,
        modifier = Modifier.padding(top = 4.dp),
    )
}

private data class AppEntry(val pkg: String, val label: String)

/** The apps a person can open, by name; this one is left out, as it never uses the VPN. */
private fun launchableApps(c: Context): List<AppEntry> {
    val pm = c.packageManager
    return pm.queryIntentActivities(Intent(Intent.ACTION_MAIN).addCategory(Intent.CATEGORY_LAUNCHER), 0)
        .map { it.activityInfo.applicationInfo }
        .distinctBy { it.packageName }
        .filter { it.packageName != c.packageName }
        .map { AppEntry(it.packageName, pm.getApplicationLabel(it).toString()) }
        .sortedWith(compareBy(java.text.Collator.getInstance(Locale.getDefault())) { it.label })
}

/** Picks the apps that stay outside the VPN. Saved as each box is ticked; used from the next connection. */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun AppsSheet(onDismiss: () -> Unit) {
    val context = LocalContext.current
    var excluded by remember { mutableStateOf(Prefs.excluded(context)) }
    // The chosen ones come first, as they were when the sheet opened: rows must not jump while ticking.
    val first = remember { excluded }
    val apps by produceState<List<AppEntry>?>(null) { value = withContext(Dispatchers.IO) { launchableApps(context) } }
    var query by remember { mutableStateOf("") }
    val shown = remember(apps, query) {
        val q = query.trim()
        (apps ?: emptyList())
            .filter { q.isEmpty() || it.label.contains(q, ignoreCase = true) || it.pkg.contains(q, ignoreCase = true) }
            .sortedByDescending { it.pkg in first }
    }
    ModalBottomSheet(onDismissRequest = onDismiss) {
        Column(Modifier.padding(horizontal = 12.dp).navigationBarsPadding().imePadding()) {
            Text(
                stringResource(R.string.apps_title),
                style = MaterialTheme.typography.titleLarge,
                fontWeight = FontWeight.SemiBold,
                modifier = Modifier.padding(horizontal = 12.dp),
            )
            Spacer(Modifier.height(8.dp))
            OutlinedTextField(
                value = query,
                onValueChange = { query = it },
                label = { Text(stringResource(R.string.apps_search)) },
                singleLine = true,
                modifier = Modifier.fillMaxWidth().padding(horizontal = 12.dp),
            )
            Spacer(Modifier.height(8.dp))
            if (apps == null) {
                CircularProgressIndicator(Modifier.padding(24.dp).align(Alignment.CenterHorizontally))
            }
            LazyColumn(Modifier.weight(1f, fill = false)) {
                items(shown, key = { it.pkg }) { app ->
                    val on = app.pkg in excluded
                    Row(
                        Modifier.fillMaxWidth().clickable {
                            excluded = if (on) excluded - app.pkg else excluded + app.pkg
                            Prefs.setExcluded(context, excluded)
                        }.padding(horizontal = 12.dp, vertical = 8.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        AppIcon(app.pkg)
                        Spacer(Modifier.width(14.dp))
                        Column(Modifier.weight(1f)) {
                            Text(app.label, style = MaterialTheme.typography.bodyLarge, maxLines = 1)
                            Text(app.pkg, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1)
                        }
                        Checkbox(checked = on, onCheckedChange = null)
                    }
                }
            }
            TextButton(onClick = onDismiss, modifier = Modifier.align(Alignment.End).padding(horizontal = 12.dp)) {
                Text(stringResource(R.string.settings_done))
            }
            Spacer(Modifier.height(8.dp))
        }
    }
}

@Composable
private fun AppIcon(pkg: String) {
    val context = LocalContext.current
    val icon by produceState<ImageBitmap?>(null, pkg) {
        value = withContext(Dispatchers.IO) {
            try {
                context.packageManager.getApplicationIcon(pkg).toBitmap(96, 96).asImageBitmap()
            } catch (_: Exception) {
                null // uninstalled meanwhile, or an icon that cannot be drawn
            }
        }
    }
    Box(Modifier.size(36.dp)) {
        icon?.let { Image(it, contentDescription = null, modifier = Modifier.fillMaxSize()) }
    }
}

/** Shown when a mode could not connect at all. [onChoice] gets the mode to try next, or null. */
@Composable
private fun FallbackDialog(failed: Fallback, hasDns: Boolean, onChoice: (String?) -> Unit) {
    val call = failed.mode == "call" && !failed.noServer
    val codeOptions = hasDns && failed.mode != "https" && failed.mode != "dns"
    AlertDialog(
        onDismissRequest = { onChoice(null) },
        title = {
            Text(
                if (failed.noServer) stringResource(R.string.fallback_noserver_title)
                else if (call) stringResource(R.string.fallback_call_title)
                else stringResource(R.string.fallback_other_title, modeName(failed.mode))
            )
        },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState()), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(
                    when {
                        failed.noServer -> failed.reason
                        call -> stringResource(R.string.fallback_call_body)
                        else -> stringResource(R.string.fallback_other_body)
                    }
                )
                Spacer(Modifier.height(4.dp))
                if (call && failed.filesUsable) {
                    FilledTonalButton(onClick = { onChoice("files") }, modifier = Modifier.fillMaxWidth()) {
                        Text(stringResource(R.string.fallback_use_files), textAlign = TextAlign.Center)
                    }
                }
                if (failed.mode != "text" && !failed.noServer) {
                    FilledTonalButton(onClick = { onChoice("text") }, modifier = Modifier.fillMaxWidth()) {
                        Text(stringResource(R.string.fallback_use_text), textAlign = TextAlign.Center)
                    }
                }
                if (codeOptions && !failed.httpsTried) {
                    FilledTonalButton(onClick = { onChoice("https") }, modifier = Modifier.fillMaxWidth()) {
                        Text(stringResource(R.string.fallback_use_https), textAlign = TextAlign.Center)
                    }
                }
                if (codeOptions) {
                    FilledTonalButton(onClick = { onChoice("dns") }, modifier = Modifier.fillMaxWidth()) {
                        Text(stringResource(R.string.fallback_use_dns), textAlign = TextAlign.Center)
                    }
                }
                if (!failed.noServer) {
                    OutlinedButton(onClick = { onChoice(failed.mode) }, modifier = Modifier.fillMaxWidth()) {
                        Text(stringResource(R.string.fallback_retry))
                    }
                }
            }
        },
        confirmButton = {},
        dismissButton = { TextButton(onClick = { onChoice(null) }) { Text(stringResource(R.string.fallback_cancel)) } },
    )
}
