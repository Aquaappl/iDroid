// SPDX-License-Identifier: GPL-3.0-or-later

package dev.idroid.panel;

import android.content.Context;
import android.os.SystemClock;
import android.util.Log;

import java.io.File;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.concurrent.TimeUnit;

/**
 * How far a boot got, for the firmware's compatibility report (tools/fwprep/report.go), which
 * is kept in the root: the milestones the app can see, each recorded as it is reached. The app
 * sees no more than these: whether apps open is for the user to say.
 */
final class CompatReport {
    private static final String TAG = "iDroid";
    /** The Home Screen up for this long is a system that runs. */
    private static final long STABLE_MS = 5 * 60_000;

    private CompatReport() { }

    /** Watches a boot of an iPhone's or iPad's system to its end or until it is stable. */
    static void watch(Context c, BootStats boot, Process process, File home) {
        final Context app = c.getApplicationContext();
        final File root = new File(home, "root");
        Thread t = new Thread(() -> {
            try {
                follow(app, boot, process, root);
            } catch (InterruptedException e) {
                // the app ends
            }
        }, "compatibility report");
        t.setDaemon(true);
        t.start();
    }

    private static void follow(Context c, BootStats boot, Process process, File root) throws InterruptedException {
        record(c, root, true);
        boolean kernel = false, launchd = false;
        File ready = new File(root, "private/var/idroid/home-ready");
        while (process.isAlive()) {
            boolean home = ready.exists();
            long connected, first;
            synchronized (boot) {
                connected = boot.connected;
                first = boot.first;
            }
            if (!kernel && (connected >= 0 || home)) {
                kernel = true;
                record(c, root, false, "kernel-initialized=reached");
            }
            // The window server draws, and it is launchd that starts it.
            if (!launchd && (first >= 0 || home)) {
                launchd = true;
                record(c, root, false, "launchd-started=reached");
            }
            if (home) {
                // Written by iDroid's own daemon once SpringBoard has finished starting.
                record(c, root, false, "services-initialized=reached", "springboard-started=reached", "home-screen=reached");
                if (!process.waitFor(STABLE_MS, TimeUnit.MILLISECONDS)) record(c, root, false, "stable-runtime=reached");
                return;
            }
            SystemClock.sleep(2000);
        }
        // Only an end nobody asked for says something of the firmware.
        if (Kernel.stats != boot) return;
        String at = !kernel ? "kernel-initialized" : !launchd ? "launchd-started" : "home-screen";
        record(c, root, false, at + "=failed:the system ended with status " + process.exitValue()
                + " before its Home Screen was up (ikernel.log)");
    }

    private static void record(Context c, File root, boolean begin, String... milestones) throws InterruptedException {
        List<String> cmd = new ArrayList<>(Arrays.asList(c.getApplicationInfo().nativeLibraryDir + "/libfwprep.so",
                "report", "-root", root.getPath()));
        if (begin) cmd.add("-boot");
        for (String m : milestones) {
            cmd.add("-set");
            cmd.add(m);
        }
        try {
            Pin.wrap(cmd);
            Process p = new ProcessBuilder(cmd).redirectErrorStream(true)
                    .redirectOutput(new File(root.getParentFile(), "compatibility.log")).start();
            if (!p.waitFor(30, TimeUnit.SECONDS)) p.destroyForcibly();
            else if (p.exitValue() != 0) Log.w(TAG, "cannot record the boot's milestones (compatibility.log)");
        } catch (java.io.IOException e) {
            Log.w(TAG, "cannot record the boot's milestones", e);
        }
    }
}
