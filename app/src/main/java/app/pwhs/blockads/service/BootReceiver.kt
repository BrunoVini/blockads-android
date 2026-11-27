package app.pwhs.blockads.service

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.os.Build
import app.pwhs.blockads.data.datastore.AppPreferences
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch
import timber.log.Timber

class BootReceiver : BroadcastReceiver() {

    override fun onReceive(context: Context, intent: Intent) {
        val intentAction = intent.action
        if (intentAction != Intent.ACTION_BOOT_COMPLETED &&
            intentAction != Intent.ACTION_MY_PACKAGE_REPLACED &&
            intentAction != Intent.ACTION_LOCKED_BOOT_COMPLETED
        ) return

        val pendingResult = goAsync()

        CoroutineScope(SupervisorJob() + Dispatchers.IO).launch {
            try {
                val userManager = context.getSystemService(Context.USER_SERVICE) as? android.os.UserManager
                val isLocked = Build.VERSION.SDK_INT >= Build.VERSION_CODES.N &&
                        userManager != null && !userManager.isUserUnlocked

                // NOTE: before unlock the services can't read their credential-encrypted
                // Room/DataStore state. BOOT_COMPLETED follows the unlock (and always-on VPN
                // starts the service on its own), so there is nothing to do yet.
                if (isLocked) {
                    Timber.d("Skipping auto-start until the user unlocks ($intentAction)")
                    return@launch
                }

                val prefs = AppPreferences(context)
                val autoReconnect = prefs.autoReconnect.first()
                val wasEnabled = prefs.vpnEnabled.first()
                val routingMode = prefs.routingMode.first()

                if (autoReconnect && wasEnabled) {
                    val trigger = when (intentAction) {
                        Intent.ACTION_MY_PACKAGE_REPLACED -> "app update"
                        else -> "boot"
                    }
                    if (routingMode == AppPreferences.ROUTING_MODE_ROOT) {
                        Timber.d("Auto-starting Root Proxy mode after $trigger")
                        val serviceIntent = Intent(context, RootProxyService::class.java).apply {
                            action = RootProxyService.ACTION_START
                            putExtra(RootProxyService.EXTRA_STARTED_FROM_BOOT, true)
                        }
                        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
                            context.startForegroundService(serviceIntent)
                        } else {
                            context.startService(serviceIntent)
                        }
                    } else {
                        Timber.d("Auto-reconnecting VPN after $trigger")
                        val serviceIntent = Intent(context, AdBlockVpnService::class.java).apply {
                            action = AdBlockVpnService.ACTION_START
                            putExtra(AdBlockVpnService.EXTRA_STARTED_FROM_BOOT, true)
                        }
                        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
                            context.startForegroundService(serviceIntent)
                        } else {
                            context.startService(serviceIntent)
                        }
                    }
                }
            } catch (e: Exception) {
                Timber.e(e, "Error starting service after boot")
            } finally {
                pendingResult?.finish()
            }
        }
    }
}
