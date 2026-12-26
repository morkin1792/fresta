package app.fresta

import androidx.annotation.DrawableRes
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.TextAutoSize
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilterChip
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.ImageBitmap
import androidx.compose.ui.graphics.Path
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.StrokeJoin
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.core.graphics.drawable.toBitmap
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import java.time.LocalDate
import java.time.format.DateTimeFormatter
import java.time.format.TextStyle
import java.util.Locale

// The theme's secondary and tertiary are the download and upload colors, picked to stay apart for
// color-blind eyes on the card surface of each theme. An arrow always goes with them.
private val downColor @Composable get() = MaterialTheme.colorScheme.secondary
private val upColor @Composable get() = MaterialTheme.colorScheme.tertiary
private val muted @Composable get() = MaterialTheme.colorScheme.onSurfaceVariant

@Composable
private fun Card(modifier: Modifier = Modifier, onClick: (() -> Unit)? = null, content: @Composable () -> Unit) {
    val color = MaterialTheme.colorScheme.surfaceContainer
    val shape = RoundedCornerShape(20.dp)
    if (onClick == null) Surface(modifier.fillMaxWidth(), color = color, shape = shape, content = content)
    else Surface(onClick, modifier.fillMaxWidth(), color = color, shape = shape, content = content)
}

/** A figure with its name above; the dot ties it to its line in a chart. */
@Composable
private fun Figure(label: String, value: String, modifier: Modifier = Modifier, dot: Color? = null) {
    Column(modifier.semantics(mergeDescendants = true) {}) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            if (dot != null) {
                Box(Modifier.size(8.dp).background(dot, CircleShape))
                Spacer(Modifier.width(6.dp))
            }
            Text(label, style = MaterialTheme.typography.labelMedium, color = muted, maxLines = 1, overflow = TextOverflow.Ellipsis)
        }
        // A number cut short is worse than a small one: shrink it on narrow screens and with large fonts.
        Text(
            value,
            style = MaterialTheme.typography.titleLarge,
            fontWeight = FontWeight.SemiBold,
            maxLines = 1,
            softWrap = false,
            autoSize = TextAutoSize.StepBased(minFontSize = 12.sp, maxFontSize = MaterialTheme.typography.titleLarge.fontSize),
        )
    }
}

/** While connected: the speed now and over the last minute, and what this connection has carried. */
@Composable
fun LiveStats(ui: UiState) {
    val rates by Vpn.rates.collectAsStateWithLifecycle()
    Column(verticalArrangement = Arrangement.spacedBy(10.dp)) {
        Card {
            Column(Modifier.padding(start = 16.dp, end = 16.dp, top = 14.dp, bottom = 4.dp)) {
                Row {
                    Figure("↓ " + stringResource(R.string.stat_down), rate(ui.downRate), Modifier.weight(1f), downColor)
                    Figure("↑ " + stringResource(R.string.stat_up), rate(ui.upRate), Modifier.weight(1f), upColor)
                }
                Spacer(Modifier.height(10.dp))
                RateChart(rates, Modifier.fillMaxWidth().height(56.dp))
                Row(Modifier.padding(top = 4.dp)) {
                    Text(stringResource(R.string.stat_minute), style = MaterialTheme.typography.labelSmall, color = muted, modifier = Modifier.weight(1f))
                    val peak = rates.maxOfOrNull { maxOf(it.down, it.up) } ?: 0
                    Text(stringResource(R.string.stat_peak, rate(peak)), style = MaterialTheme.typography.labelSmall, color = muted)
                }
                Row(verticalAlignment = Alignment.CenterVertically) {
                    val test = ui.speed
                    Text(
                        when {
                            ui.testing -> stringResource(R.string.speed_measuring)
                            test != null -> stringResource(R.string.speed_tested, test.down, test.up, test.delayMs)
                            else -> stringResource(R.string.speed_none)
                        },
                        style = MaterialTheme.typography.bodySmall,
                        color = muted,
                        modifier = Modifier.weight(1f),
                    )
                    // One height for the button and the spinner, so the row does not jump.
                    Box(Modifier.height(48.dp), contentAlignment = Alignment.Center) {
                        if (ui.testing) {
                            CircularProgressIndicator(Modifier.padding(horizontal = 24.dp).size(18.dp), strokeWidth = 2.dp)
                        } else {
                            TextButton(onClick = { Vpn.testSpeed() }, enabled = ui.status == Status.Connected) {
                                Text(stringResource(R.string.speed_test))
                            }
                        }
                    }
                }
            }
        }
        Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
            Card(Modifier.weight(1f)) {
                Figure("↓ " + stringResource(R.string.stat_downloaded), amount(ui.down), Modifier.padding(horizontal = 16.dp, vertical = 12.dp))
            }
            Card(Modifier.weight(1f)) {
                Figure("↑ " + stringResource(R.string.stat_uploaded), amount(ui.up), Modifier.padding(horizontal = 16.dp, vertical = 12.dp))
            }
        }
    }
}

/** The last minute, one point a second, newest at the right. Both lines share one scale. */
@Composable
private fun RateChart(rates: List<Traffic>, modifier: Modifier) {
    val down = downColor
    val up = upColor
    val grid = MaterialTheme.colorScheme.outlineVariant
    // The figures above and the peak below say the same in words.
    Canvas(modifier.clearAndSetSemantics {}) {
        val line = 2.dp.toPx()
        // At least 1 Mbps high, so background chatter does not look like a busy line.
        val top = maxOf(125_000L, rates.maxOfOrNull { maxOf(it.down, it.up) } ?: 0L).toFloat()
        val base = size.height - line / 2
        fun x(i: Int) = size.width - (rates.size - 1 - i) * size.width / (Vpn.RATES - 1)
        fun y(v: Long) = base - v / top * (base - line / 2)
        fun path(of: (Traffic) -> Long) = Path().apply {
            rates.forEachIndexed { i, r -> if (i == 0) moveTo(x(i), y(of(r))) else lineTo(x(i), y(of(r))) }
        }
        drawLine(grid, Offset(0f, size.height), Offset(size.width, size.height), 1.dp.toPx())
        if (rates.size < 2) return@Canvas
        val stroke = Stroke(line, cap = StrokeCap.Round, join = StrokeJoin.Round)
        val area = path(Traffic::down).apply {
            lineTo(x(rates.size - 1), size.height)
            lineTo(x(0), size.height)
            close()
        }
        drawPath(area, down.copy(alpha = 0.12f))
        drawPath(path(Traffic::up), up, style = stroke)
        drawPath(path(Traffic::down), down, style = stroke)
    }
}

/** What has been used so far. Connected or not, a tap opens the details. */
@Composable
fun UsageCard(usage: Usage, week: Boolean, onClick: () -> Unit) {
    val today = LocalDate.now()
    Card(onClick = onClick) {
        Column(Modifier.padding(horizontal = 16.dp, vertical = 14.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(stringResource(R.string.usage_title), style = MaterialTheme.typography.titleSmall, modifier = Modifier.weight(1f))
                Text(stringResource(R.string.usage_details), style = MaterialTheme.typography.labelLarge, color = MaterialTheme.colorScheme.primary)
            }
            Spacer(Modifier.height(10.dp))
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Figure(stringResource(R.string.usage_today), amount(usage.since(today).sum), Modifier.weight(1f))
                Figure(stringResource(R.string.usage_month), amount(usage.since(today.withDayOfMonth(1)).sum), Modifier.weight(1f))
                Figure(stringResource(R.string.usage_total), amount(usage.total), Modifier.weight(1f))
            }
            if (week && usage.days.isNotEmpty()) {
                Spacer(Modifier.height(14.dp))
                DayChart(usage, 7, 48.dp, today) { it.dayOfWeek.getDisplayName(TextStyle.SHORT_STANDALONE, Locale.getDefault()) }
            }
        }
    }
}

/** One column per day, download and upload together; [picked] stands out. With [onPick] the columns can be tapped. */
@Composable
private fun DayChart(
    usage: Usage,
    count: Int,
    height: Dp,
    picked: LocalDate,
    onPick: ((LocalDate) -> Unit)? = null,
    label: (LocalDate) -> String,
) {
    val today = LocalDate.now()
    val days = (count - 1L downTo 0L).map { today.minusDays(it) }
    val top = days.maxOf { usage.days[it]?.sum ?: 0L }.coerceAtLeast(1)
    val full = MaterialTheme.colorScheme.secondary
    val grid = MaterialTheme.colorScheme.outlineVariant
    Row(Modifier.fillMaxWidth()) {
        for (day in days) {
            val used = usage.days[day]?.sum ?: 0L
            val on = day == picked
            val says = dayName(day) + ": " + amount(used)
            val tap = if (onPick == null) Modifier.clearAndSetSemantics {} else Modifier
                .clickable(remember { MutableInteractionSource() }, indication = null) { onPick(day) }
                .clearAndSetSemantics { contentDescription = says; selected = on }
            Column(Modifier.weight(1f).then(tap), horizontalAlignment = Alignment.CenterHorizontally) {
                Box(Modifier.height(height).fillMaxWidth(), contentAlignment = Alignment.BottomCenter) {
                    Box(Modifier.fillMaxWidth().height(1.dp).background(grid))
                    if (used > 0) {
                        // Never thinner than 2 dp: a day with a little use is not a day without any.
                        val h = maxOf(height * (used.toFloat() / top), 2.dp)
                        Box(
                            Modifier.padding(horizontal = 2.dp).widthIn(max = 24.dp).fillMaxWidth().height(h)
                                .background(full.copy(alpha = if (on) 1f else 0.45f), RoundedCornerShape(topStart = 4.dp, topEnd = 4.dp))
                        )
                    }
                }
                Text(
                    label(day),
                    fontSize = 11.sp,
                    maxLines = 1,
                    softWrap = false,
                    fontWeight = if (on) FontWeight.SemiBold else FontWeight.Normal,
                    color = if (on) MaterialTheme.colorScheme.onSurface else muted,
                )
            }
        }
    }
}

private fun dayName(day: LocalDate): String {
    // The order of day and month is the reader's own.
    val pattern = android.text.format.DateFormat.getBestDateTimePattern(Locale.getDefault(), "EEEMMMd")
    return day.format(DateTimeFormatter.ofPattern(pattern, Locale.getDefault()))
}

private fun split(t: Traffic) = "↓ ${amount(t.down)}   ↑ ${amount(t.up)}"

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun UsageSheet(usage: Usage, onDismiss: () -> Unit) {
    ModalBottomSheet(onDismissRequest = onDismiss, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)) {
        Column(Modifier.verticalScroll(rememberScrollState()).padding(horizontal = 20.dp).navigationBarsPadding()) {
            UsageDetails(usage)
            Spacer(Modifier.height(20.dp))
        }
    }
}

/** One of several users of the data: its name, its amount, and a bar as long as its part of the largest, [top]. */
@Composable
private fun Share(name: String, used: Long, top: Long, note: String = "", icon: (@Composable () -> Unit)? = null) {
    Row(Modifier.semantics(mergeDescendants = true) {}, verticalAlignment = Alignment.CenterVertically) {
        if (icon != null) {
            icon()
            Spacer(Modifier.width(12.dp))
        }
        Column(Modifier.weight(1f)) {
            Row {
                Text(name, style = MaterialTheme.typography.bodyMedium, maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.weight(1f).padding(end = 8.dp))
                Text(amount(used), style = MaterialTheme.typography.bodyMedium, fontWeight = FontWeight.SemiBold)
            }
            if (note.isNotEmpty()) Text(note, style = MaterialTheme.typography.bodySmall, color = muted, maxLines = 1, overflow = TextOverflow.Ellipsis)
            Spacer(Modifier.height(4.dp))
            Box(
                Modifier.fillMaxWidth(maxOf(used.toFloat() / top.coerceAtLeast(1), 0.01f)).height(8.dp)
                    .background(MaterialTheme.colorScheme.secondary, RoundedCornerShape(topEnd = 4.dp, bottomEnd = 4.dp))
            )
        }
    }
}

private const val SHOWN = 6 // of a list, until the rest is asked for

@Composable
private fun <T> Shortened(list: List<T>, row: @Composable (T) -> Unit) {
    var all by rememberSaveable { mutableStateOf(false) }
    (if (all) list else list.take(SHOWN)).forEach { row(it) }
    if (list.size > SHOWN) {
        TextButton(onClick = { all = !all }) {
            Text(if (all) stringResource(R.string.usage_less) else stringResource(R.string.usage_more, list.size - SHOWN))
        }
    }
}

/** Which apps used the most. Empty before Android 10, which does not say whose a connection is. */
@Composable
private fun AppsCard(usage: Usage, today: LocalDate) {
    if (usage.apps.isEmpty()) return
    val periods = listOf(R.string.usage_today to today, R.string.usage_week to today.minusDays(6), R.string.usage_month to today.withDayOfMonth(1))
    var period by rememberSaveable { mutableStateOf(1) }
    val used = usage.appsSince(periods[period].second)
    Card {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(12.dp)) {
            Text(stringResource(R.string.usage_apps), style = MaterialTheme.typography.titleSmall)
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                periods.forEachIndexed { i, (name, _) ->
                    FilterChip(selected = period == i, onClick = { period = i }, label = { Text(stringResource(name)) })
                }
            }
            if (used.isEmpty()) Text(stringResource(R.string.usage_none), style = MaterialTheme.typography.bodyMedium, color = muted)
            Shortened(used) { (app, n) ->
                val face = appFace(app)
                val note = if (app.startsWith("$APP_SHARED:")) stringResource(R.string.usage_on_hotspot) else ""
                Share(face.name, n, used.first().second, note) { FaceIcon(face) }
            }
        }
    }
}

/** A name with the icon of its own that an app has, or else a [symbol]. */
private class Face(val name: String, val own: ImageBitmap?, @DrawableRes val symbol: Int = R.drawable.ic_apps)

@Composable
private fun FaceIcon(face: Face) {
    if (face.own != null) return Image(face.own, null, Modifier.size(28.dp))
    Box(Modifier.size(28.dp).background(MaterialTheme.colorScheme.secondaryContainer, CircleShape), contentAlignment = Alignment.Center) {
        Icon(painterResource(face.symbol), null, Modifier.size(18.dp), tint = MaterialTheme.colorScheme.onSecondaryContainer)
    }
}

/** The name and the icon of an app, or of what [appKey] has instead. */
@Composable
private fun appFace(app: String): Face {
    val context = LocalContext.current
    when (app) {
        APP_SYSTEM -> return Face(stringResource(R.string.usage_app_system), null, R.drawable.ic_android)
        APP_SHARED -> return Face(stringResource(R.string.usage_app_shared), null, R.drawable.ic_hotspot)
        APP_OTHER_VPN -> return Face(stringResource(R.string.usage_app_vpn), null, R.drawable.ic_vpn)
        APP_UNKNOWN -> return Face(stringResource(R.string.usage_app_unknown), null)
    }
    if (app.startsWith("$APP_SHARED:")) return Face(app.substringAfter(':'), null, R.drawable.ic_hotspot)
    return remember(app) {
        try {
            val pm = context.packageManager
            val info = pm.getApplicationInfo(app, 0)
            Face(pm.getApplicationLabel(info).toString(), pm.getApplicationIcon(info).toBitmap(96, 96).asImageBitmap())
        } catch (_: Exception) {
            Face(app, null) // removed since
        }
    }
}

/** Where the data went, one line for each app that used a site. */
@Composable
private fun SitesCard(usage: Usage) {
    if (usage.sites.isEmpty()) return
    var latest by rememberSaveable { mutableStateOf(true) }
    val sites = remember(usage.sites, latest) { usage.listSites(latest) }
    val top = sites.maxOf { it.second }
    Card {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(12.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Column(Modifier.weight(1f)) {
                    Text(stringResource(R.string.usage_sites), style = MaterialTheme.typography.titleSmall)
                    Text(stringResource(R.string.usage_sites_note, SITES), style = MaterialTheme.typography.bodySmall, color = muted)
                }
                TextButton(onClick = { Vpn.clearSites() }) { Text(stringResource(R.string.usage_sites_clear)) }
            }
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                FilterChip(selected = latest, onClick = { latest = true }, label = { Text(stringResource(R.string.usage_sites_latest)) })
                FilterChip(selected = !latest, onClick = { latest = false }, label = { Text(stringResource(R.string.usage_sites_most)) })
            }
            Shortened(sites) { (site, n) ->
                if (site.name.isEmpty()) {
                    val face = Face(stringResource(R.string.usage_sites_rest), null, R.drawable.ic_site)
                    Share(face.name, n, top) { FaceIcon(face) }
                } else {
                    val face = appFace(site.app)
                    Share(site.name, n, top, face.name) { FaceIcon(face) }
                }
            }
        }
    }
}

@Composable
fun UsageDetails(usage: Usage) {
    val today = LocalDate.now()
    var picked by remember { mutableStateOf(today) }
    Column(verticalArrangement = Arrangement.spacedBy(10.dp)) {
        Column(Modifier.padding(horizontal = 4.dp)) {
            Text(stringResource(R.string.usage_title), style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.SemiBold)
            Spacer(Modifier.height(8.dp))
            Text(amount(usage.total), fontSize = 48.sp, lineHeight = 54.sp, fontWeight = FontWeight.SemiBold)
            Text(stringResource(R.string.usage_total_note), style = MaterialTheme.typography.bodyMedium, color = muted)
        }
        Spacer(Modifier.height(2.dp))
        Card {
            Column {
                listOf(
                    R.string.usage_today to today,
                    R.string.usage_week to today.minusDays(6),
                    R.string.usage_month to today.withDayOfMonth(1),
                ).forEach { (name, first) ->
                    val t = usage.since(first)
                    Row(
                        Modifier.semantics(mergeDescendants = true) {}.padding(horizontal = 16.dp, vertical = 10.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Column(Modifier.weight(1f)) {
                            Text(stringResource(name), style = MaterialTheme.typography.bodyLarge)
                            Text(split(t), style = MaterialTheme.typography.bodySmall, color = muted)
                        }
                        Text(amount(t.sum), style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
                    }
                }
            }
        }
        AppsCard(usage, today)
        SitesCard(usage)
        if (usage.days.isNotEmpty()) {
            Card {
                Column(Modifier.padding(16.dp)) {
                    val t = usage.days[picked] ?: Traffic()
                    Text(stringResource(R.string.usage_days), style = MaterialTheme.typography.titleSmall)
                    Spacer(Modifier.height(6.dp))
                    Text(dayName(picked) + ": " + amount(t.sum), style = MaterialTheme.typography.bodyMedium)
                    Text(split(t), style = MaterialTheme.typography.bodySmall, color = muted)
                    Spacer(Modifier.height(14.dp))
                    DayChart(usage, 14, 96.dp, picked, { picked = it }) { it.dayOfMonth.toString() }
                }
            }
            Card {
                Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(12.dp)) {
                    Text(stringResource(R.string.usage_modes), style = MaterialTheme.typography.titleSmall)
                    val top = usage.modes.values.maxOrNull()?.coerceAtLeast(1) ?: 1
                    usage.modes.entries.sortedByDescending { it.value }.forEach { (mode, used) -> Share(modeName(mode), used, top) }
                }
            }
        }
        val note = stringResource(R.string.usage_note) +
            if (usage.undated > 0) " " + stringResource(R.string.usage_undated, amount(usage.undated)) else ""
        Text(note, style = MaterialTheme.typography.bodySmall, color = muted, modifier = Modifier.padding(horizontal = 4.dp))
    }
}
