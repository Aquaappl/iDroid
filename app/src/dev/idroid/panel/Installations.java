// SPDX-License-Identifier: GPL-3.0-or-later

package dev.idroid.panel;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.StandardCopyOption;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

/**
 * The systems installed for one device, each in a directory of its own with everything that is
 * its own: root, Data volume, disks, firmware, settings, sockets and logs. The first is the
 * device's directory itself (files/ for the phone), where the only one always was. Others, of
 * another build, are installs/ID beside it. Which one the device is now is in the file
 * `installation`, absent for the first. Device.home gives the chosen one, so what goes by it
 * keeps to that system.
 */
final class Installations {
    private static final String CHOICE = "installation", DIR = "installs";
    /** Sockets are made in an installation, and Linux allows their paths 107 bytes. */
    private static final int MAX_ID = 16;

    private Installations() { }

    static boolean valid(String id) {
        return id != null && !id.isEmpty() && id.length() <= MAX_ID && id.matches("[A-Za-z0-9]+");
    }

    /** The directory of an installation; "" is the first. */
    static File dir(File base, String id) {
        if (id.isEmpty()) return base;
        if (!valid(id)) throw new IllegalArgumentException(id);
        return new File(new File(base, DIR), id);
    }

    /** The installation chosen; the first where the one chosen is gone. */
    static String chosen(File base) {
        File choice = new File(base, CHOICE);
        if (!choice.exists()) return "";
        try {
            String id = new String(Files.readAllBytes(choice.toPath()), StandardCharsets.UTF_8).trim();
            return valid(id) && dir(base, id).isDirectory() ? id : "";
        } catch (IOException e) {
            return "";
        }
    }

    static File home(File base) {
        return dir(base, chosen(base));
    }

    /** Makes the directory of a new installation, which is not chosen until it has a system. */
    static File create(File base, String id) throws IOException {
        File home = dir(base, id);
        Files.createDirectories(home.toPath());
        return home;
    }

    /**
     * The installations that never came to be: no root, whole or not, but what an install that
     * failed or was ended with the app left. The one chosen is never one of them.
     */
    static List<File> unfinished(File base) {
        List<File> all = new ArrayList<>();
        String[] names = new File(base, DIR).list();
        if (names != null) {
            Arrays.sort(names);
            for (String id : names) {
                if (!valid(id) || id.equals(chosen(base))) continue;
                File home = dir(base, id);
                if (home.isDirectory() && !Files.isSymbolicLink(home.toPath())
                        && !Files.exists(new File(home, "root").toPath(), java.nio.file.LinkOption.NOFOLLOW_LINKS)) all.add(home);
            }
        }
        return all;
    }

    /** Chooses an installation that has a system, or the first. */
    static void choose(File base, String id) throws IOException {
        Path choice = new File(base, CHOICE).toPath();
        if (id.isEmpty()) {
            Files.deleteIfExists(choice);
            return;
        }
        if (!installed(dir(base, id))) throw new IOException("no system in installation " + id);
        Path next = new File(base, CHOICE + ".new").toPath();
        Files.write(next, id.getBytes(StandardCharsets.UTF_8));
        Files.move(next, choice, StandardCopyOption.REPLACE_EXISTING, StandardCopyOption.ATOMIC_MOVE);
    }

    static boolean installed(File home) {
        return new File(home, "root/sbin/launchd").exists();
    }

    /** The installations with a system, the first one first. */
    static List<String> list(File base) {
        List<String> all = new ArrayList<>();
        if (installed(base)) all.add("");
        String[] names = new File(base, DIR).list();
        if (names != null) {
            Arrays.sort(names);
            for (String id : names) if (valid(id) && installed(dir(base, id))) all.add(id);
        }
        return all;
    }

    /**
     * Where a system of this build is to be installed: in the first where it is free and the
     * build is the one the app downloads, and in one of its own otherwise. null: it is there.
     */
    static String place(File base, String build, String catalogBuild) {
        if (!valid(build)) throw new IllegalArgumentException(build);
        if (build.equals(catalogBuild) && !installed(base)) return "";
        return installed(dir(base, build)) ? null : build;
    }
}
