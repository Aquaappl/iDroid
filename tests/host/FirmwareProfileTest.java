// SPDX-License-Identifier: GPL-3.0-or-later
package dev.idroid.panel;

import java.nio.file.Files;
import java.nio.file.Paths;
import java.util.List;

/** The app reads what `fwprep inspect -json` prints: a kept answer, about a made-up firmware. */
public final class FirmwareProfileTest {
    private static void check(boolean ok, String what) {
        if (!ok) throw new AssertionError(what);
    }

    public static void main(String[] args) throws Exception {
        String json = new String(Files.readAllBytes(Paths.get(args[0])), "UTF-8");
        List<FirmwareProfile> all = FirmwareProfile.inspection(json);
        check(all.size() == 2, "profiles: " + all.size());
        FirmwareProfile phone = all.get(0), other = all.get(1);
        check(phone.model.equals("iPhone14,7") && phone.board.equals("d27ap"), "device");
        check(phone.system.equals("iOS") && phone.version.equals("27.4") && phone.build.equals("24Z999"), "system");
        check(phone.installable && phone.status.equals("untested") && !phone.reasons.isEmpty(), "compatibility");
        check(!other.installable && other.status.equals("unsupported"), "an unsupported model");
        check(phone.fingerprint.length() == 64 && !phone.fingerprint.equals(other.fingerprint), "fingerprint");
        long[] w = phone.weights();
        check(w.length == 5 && w[0] > 0 && w[1] > 0 && phone.needed > w[0] + w[1], "storage");
        try {
            FirmwareProfile.inspection(json.replace("\"schema\": 1", "\"schema\": 2"));
            throw new AssertionError("a newer schema is read");
        } catch (org.json.JSONException expected) { }
        System.out.println("FirmwareProfileTest: done");
    }
}
