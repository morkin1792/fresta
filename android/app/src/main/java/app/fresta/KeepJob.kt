package app.fresta

import android.app.Notification
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.job.JobInfo
import android.app.job.JobParameters
import android.app.job.JobScheduler
import android.app.job.JobService
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import kotlin.concurrent.thread

/**
 * Android runs this every few hours when there is a network of any kind, also while the app is not used: WhatsApp
 * removes a linked device that is not used for about 30 days, so every three days the app connects to it for a moment.
 * Most times there is nothing to do; and if WhatsApp could not be reached, the next time tries again.
 */
class KeepJob : JobService() {
    override fun onStartJob(params: JobParameters): Boolean {
        Vpn.init(this)
        thread {
            if (Vpn.keepLinked()) tell(this, 2, getString(R.string.link_gone)) // now there is time to link it again, and maybe not when the tunnel is needed
            jobFinished(params, false)
        }
        return true
    }

    override fun onStopJob(params: JobParameters): Boolean {
        thread { Vpn.stopKeeping() }
        return false
    }

    companion object {
        private const val JOB_ID = 1
        private const val EVERY = 6 * 60 * 60 * 1000L

        /** Asking again for a job that is there would start its wait over. */
        fun schedule(c: Context) {
            val jobs = c.getSystemService(JobScheduler::class.java)
            if (jobs.getPendingJob(JOB_ID)?.intervalMillis == EVERY) return
            jobs.schedule(
                JobInfo.Builder(JOB_ID, ComponentName(c, KeepJob::class.java)).setPeriodic(EVERY)
                    .setRequiredNetworkType(JobInfo.NETWORK_TYPE_ANY).setPersisted(true).build(),
            )
        }

        /** Without a login to WhatsApp there is nothing to keep: an access code does not expire. */
        fun cancel(c: Context) = c.getSystemService(JobScheduler::class.java).cancel(JOB_ID)
    }
}

/** Tells the user something that they are not in the app to see. */
fun tell(c: Context, id: Int, text: String) {
    ensureChannel(c)
    val open = PendingIntent.getActivity(c, 0, Intent(c, MainActivity::class.java), PendingIntent.FLAG_IMMUTABLE)
    c.getSystemService(NotificationManager::class.java).notify(
        id,
        Notification.Builder(c, TunnelService.CHANNEL).setSmallIcon(R.drawable.ic_stat).setContentTitle(c.getString(R.string.app_name))
            .setContentText(text).setStyle(Notification.BigTextStyle().bigText(text)).setContentIntent(open).setAutoCancel(true).build(),
    )
}
