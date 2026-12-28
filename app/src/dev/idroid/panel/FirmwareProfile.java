// SPDX-License-Identifier: GPL-3.0-or-later

package dev.idroid.panel;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.List;

/**
 * A firmware as fwprep describes it (tools/fwprep/profile.go), read from its JSON. What is in
 * an IPSW, whether iDroid can install it and what it needs are fwprep's to say; nothing of it
 * is worked out here.
 */
final class FirmwareProfile {
    /** The schema of the JSON this reads. A newer one may say things in another way. */
    private static final int SCHEMA = 1;

    final String model, board, system, version, build, status;
    final boolean installable;
    final List<String> reasons = new ArrayList<>();
    final long needed;
    /** Of the archive and what was chosen in it: an install goes on only with the same. */
    final String fingerprint;
    /** What an install writes in fwprep's "system" and "cryptex" steps, about. */
    final long systemBytes, cryptexBytes;

    private FirmwareProfile(JSONObject p) throws JSONException {
        if (p.getInt("schema") != SCHEMA) throw new JSONException("firmware profile of schema " + p.getInt("schema"));
        JSONObject os = p.getJSONObject("os"), device = p.getJSONObject("device");
        system = os.getString("family");
        version = os.getString("version");
        build = os.getString("build");
        model = device.getString("productType");
        board = device.optString("boardConfig", "");
        JSONObject c = p.getJSONObject("compatibility");
        status = c.getString("status");
        installable = c.getBoolean("installable");
        JSONArray why = c.optJSONArray("reasons");
        for (int i = 0; why != null && i < why.length(); i++) reasons.add(why.getString(i));
        JSONObject storage = p.optJSONObject("storage"), archive = p.optJSONObject("archive");
        fingerprint = archive == null ? "" : archive.getString("fingerprint");
        needed = storage == null ? 0 : storage.getLong("needed");
        long unpacked = storage == null ? 0 : storage.getLong("unpacked");
        long system = size(archive, "system"), cryptex = size(archive, "osCryptex");
        // The images' share of what is written: a cryptex grows a little more, which a progress
        // bar can do without.
        systemBytes = system + cryptex == 0 ? unpacked : (long) (unpacked * ((double) system / (system + cryptex)));
        cryptexBytes = unpacked - systemBytes;
    }

    private static long size(JSONObject archive, String member) {
        JSONObject m = archive == null ? null : archive.optJSONObject(member);
        return m == null ? 0 : m.optLong("size");
    }

    /** The profiles in `fwprep inspect -json`'s output. */
    static List<FirmwareProfile> inspection(String json) throws JSONException {
        JSONArray all = new JSONObject(json).getJSONArray("profiles");
        List<FirmwareProfile> profiles = new ArrayList<>();
        for (int i = 0; i < all.length(); i++) profiles.add(new FirmwareProfile(all.getJSONObject(i)));
        return profiles;
    }

    static FirmwareProfile of(String json) throws JSONException {
        return new FirmwareProfile(new JSONObject(json));
    }

    /** FirmwareInstall's weights, in its steps' order. */
    long[] weights() {
        return new long[] {systemBytes, cryptexBytes, 10_000_000L, 10_000_000L, 300_000_000L};
    }
}
