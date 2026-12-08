package io.ghostport.app;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;

/**
 * Automatically starts the detached GhostPort root daemon on device boot or APK upgrade
 * without requiring any KernelSU/Magisk module.
 */
public final class BootReceiver extends BroadcastReceiver {
    @Override
    public void onReceive(Context context, Intent intent) {
        if (context == null || intent == null || intent.getAction() == null) return;
        final String action = intent.getAction();
        final boolean forceRestart = Intent.ACTION_MY_PACKAGE_REPLACED.equals(action);
        if (!Intent.ACTION_BOOT_COMPLETED.equals(action) && !forceRestart) {
            return;
        }
        final PendingResult pending = goAsync();
        final Context appCtx = context.getApplicationContext();
        Thread t = new Thread(() -> {
            try {
                DaemonBootstrapper.ensureRunning(appCtx, new DaemonClient(appCtx), forceRestart);
            } catch (Throwable ignored) {
            } finally {
                pending.finish();
            }
        }, "GhostPortBoot");
        t.setDaemon(true);
        t.start();
    }
}
