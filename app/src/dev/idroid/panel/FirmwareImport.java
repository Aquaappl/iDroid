// SPDX-License-Identifier: GPL-3.0-or-later

package dev.idroid.panel;

import android.app.Activity;
import android.content.Context;
import android.content.Intent;
import android.net.Uri;
import android.os.ParcelFileDescriptor;
import android.system.ErrnoException;
import android.system.Os;
import android.system.OsConstants;
import android.util.Log;
import android.widget.Toast;

import java.io.BufferedReader;
import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.IOException;
import java.io.InputStream;
import java.io.StringReader;
import java.util.ArrayList;
import java.util.List;
import java.util.UUID;
import java.util.concurrent.TimeUnit;

/**
 * An IPSW the user has: fwprep says what it is for, the user which of those and whether to go
 * on, and it is installed in a place of its own (Installations), beside what is there.
 */
final class FirmwareImport {
    private static final String TAG = "iDroid";
    /** The metadata of the largest IPSWs is read in seconds, from a slow provider in more. */
    private static final int INSPECT_SECONDS = 120;
    static final int REQUEST = 42;

    private static volatile boolean busy;

    private FirmwareImport() { }

    static void pick(Activity a) {
        Intent pick = new Intent(Intent.ACTION_OPEN_DOCUMENT).setType("*/*").addCategory(Intent.CATEGORY_OPENABLE);
        pick.addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION | Intent.FLAG_GRANT_PERSISTABLE_URI_PERMISSION);
        a.startActivityForResult(pick, REQUEST);
    }

    /** fwprep refused the file; the message is its own. */
    private static final class Refused extends IOException {
        Refused(String why) { super(why); }
    }

    /** Inspects the file picked, and asks what to do with it. */
    static void picked(Activity a, Uri file) {
        if (busy || DownloadService.running()) {
            Toast.makeText(a, R.string.settings_device_busy, Toast.LENGTH_LONG).show();
            return;
        }
        busy = true;
        Toast.makeText(a, R.string.import_inspecting, Toast.LENGTH_SHORT).show();
        final Context app = a.getApplicationContext();
        new Thread(() -> {
            List<FirmwareProfile> found = null;
            String failure = null;
            try {
                found = inspect(app, file);
            } catch (Exception e) {
                Log.e(TAG, "cannot inspect the firmware", e);
                failure = e.getMessage() == null ? e.toString() : e.getMessage();
            } finally {
                busy = false;
            }
            final List<FirmwareProfile> profiles = found;
            final String error = failure;
            a.runOnUiThread(() -> {
                if (a.isFinishing() || a.isDestroyed()) return;
                if (profiles == null) say(a, a.getString(R.string.import_unreadable, error));
                else choose(a, file, profiles);
            });
        }, "inspect firmware").start();
    }

    private static void say(Activity a, String message) {
        Dialogs.builder(a).setTitle(R.string.import_title).setMessage(message)
                .setPositiveButton(android.R.string.ok, null).show();
    }

    private static Device device(FirmwareProfile p) {
        for (Device d : Device.listed()) if (d.model.equals(p.model)) return d;
        return null;
    }

    private static void choose(Activity a, Uri file, List<FirmwareProfile> profiles) {
        List<FirmwareProfile> ours = new ArrayList<>();
        StringBuilder others = new StringBuilder();
        for (FirmwareProfile p : profiles) {
            if (device(p) != null) ours.add(p);
            else others.append(others.length() == 0 ? "" : ", ").append(p.model);
        }
        if (ours.isEmpty()) {
            say(a, a.getString(R.string.import_no_device, others.length() == 0 ? "?" : others.toString()));
            return;
        }
        if (ours.size() == 1) {
            confirm(a, file, ours.get(0));
            return;
        }
        String[] names = new String[ours.size()];
        for (int i = 0; i < names.length; i++) {
            FirmwareProfile p = ours.get(i);
            names[i] = device(p).name + " · " + p.model + (p.board.isEmpty() ? "" : " (" + p.board + ")");
        }
        Dialogs.builder(a).setTitle(R.string.import_choose)
                .setItems(names, (dialog, which) -> confirm(a, file, ours.get(which)))
                .setNegativeButton(android.R.string.cancel, null).show();
    }

    private static int statusText(String status) {
        switch (status) {
            case "verified": return R.string.import_status_verified;
            case "experimental": return R.string.import_status_experimental;
            case "partially-supported": return R.string.import_status_partial;
            case "untested": return R.string.import_status_untested;
            default: return R.string.import_status_unsupported;
        }
    }

    private static void confirm(Activity a, Uri file, FirmwareProfile p) {
        Device d = device(p);
        StringBuilder text = new StringBuilder(a.getString(R.string.import_firmware, p.system, p.version, p.build, d.name))
                .append("\n\n").append(a.getString(statusText(p.installable ? p.status : "unsupported")));
        for (String r : p.reasons) text.append("\n• ").append(r);
        long free = Setup.freeStorage(a);
        boolean room = free >= p.needed || new File(d.home(a), "setup-ignore-space").exists();
        text.append("\n\n").append(a.getString(room ? R.string.import_storage : R.string.device_storage_low,
                room ? Setup.bytes(p.needed) : Setup.bytes(free), room ? Setup.bytes(free) : Setup.bytes(p.needed)));
        String place = null;
        boolean valid = Installations.valid(p.build);
        if (valid) place = Installations.place(d.base(a), p.build, d.build);
        if (valid && place == null) text.append("\n\n").append(a.getString(R.string.import_there));
        Dialogs.Builder b = Dialogs.builder(a).setTitle(R.string.import_title).setMessage(text.toString())
                .setNegativeButton(android.R.string.cancel, null);
        if (p.installable && room && place != null) {
            final String id = place;
            b.setPositiveButton(R.string.import_install, (dialog, which) -> start(a, file, p, d, id));
        }
        b.show();
    }

    /** Makes the app the new installation's, which has no system yet, and installs it. */
    private static void start(Activity a, Uri file, FirmwareProfile p, Device d, String id) {
        if (busy || DownloadService.running() || Installer.busy()) {
            Toast.makeText(a, R.string.settings_device_busy, Toast.LENGTH_LONG).show();
            return;
        }
        busy = true;
        final Context app = a.getApplicationContext();
        new Thread(() -> {
            String error = null;
            try {
                Kernel.switchTo(app, d, id);
            } catch (IOException e) {
                Log.e(TAG, "cannot make an installation", e);
                error = e.getMessage();
            }
            final String failed = error;
            a.runOnUiThread(() -> {
                busy = false;
                if (failed != null) {
                    if (!a.isFinishing() && !a.isDestroyed()) say(a, app.getString(R.string.install_failed, failed));
                    return;
                }
                // The right to read the file is this activity's, which ends here: kept until the
                // install is done with it (FirmwareInstall), where the file's provider allows that.
                try {
                    app.getContentResolver().takePersistableUriPermission(file, Intent.FLAG_GRANT_READ_URI_PERMISSION);
                } catch (SecurityException e) {
                    Log.w(TAG, "the file can be read only while the service that was given it runs");
                }
                DownloadService.startLocal(a, file, p);
                a.startActivity(new Intent(app, SetupActivity.class).putExtra(SetupActivity.FIRMWARE_STEP, true)
                        .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK | Intent.FLAG_ACTIVITY_CLEAR_TASK));
                a.finish();
            });
        }, "prepare installation").start();
    }

    /** What the IPSW is for, in fwprep's words. */
    static List<FirmwareProfile> inspect(Context c, Uri file) throws Exception {
        File home = c.getFilesDir();
        File socket = new File(home, "ipsw-" + UUID.randomUUID().toString().substring(0, 12) + ".sock");
        Process p = null;
        try (ParcelFileDescriptor fd = c.getContentResolver().openFileDescriptor(file, "r")) {
            if (fd == null) throw new IOException("Cannot open local IPSW");
            try {
                Os.lseek(fd.getFileDescriptor(), 0, OsConstants.SEEK_SET);
            } catch (ErrnoException e) {
                throw new IOException(c.getString(R.string.import_not_seekable), e);
            }
            p = new ProcessBuilder(Pin.wrap(c.getApplicationInfo().nativeLibraryDir + "/libfwprep.so",
                    "inspect", "-json", "-local-ipsw-socket", socket.getPath()))
                    .directory(home).redirectError(new File(home, "fwprep-inspect.log")).start();
            final Process process = p;
            Thread watchdog = new Thread(() -> {
                try {
                    if (!process.waitFor(INSPECT_SECONDS, TimeUnit.SECONDS)) process.destroyForcibly();
                } catch (InterruptedException e) {
                    process.destroyForcibly();
                }
            }, "inspect firmware timeout");
            watchdog.setDaemon(true);
            watchdog.start();
            FirmwareInstall.sendFirmwareFd(socket, fd, p, () -> false);
            String out = read(p.getInputStream());
            if (p.waitFor() != 0) throw new Refused(error(out));
            return FirmwareProfile.inspection(out);
        } finally {
            if (p != null) p.destroyForcibly();
            socket.delete();
        }
    }

    private static String error(String out) throws IOException {
        String last = null;
        BufferedReader r = new BufferedReader(new StringReader(out));
        for (String line; (line = r.readLine()) != null; ) if (line.startsWith("error ")) last = line.substring(6);
        return last == null ? "fwprep ended without an answer" : last;
    }

    private static String read(InputStream in) throws IOException {
        ByteArrayOutputStream b = new ByteArrayOutputStream();
        byte[] buf = new byte[8192];
        for (int n; (n = in.read(buf)) > 0; ) b.write(buf, 0, n);
        return b.toString("UTF-8");
    }
}
