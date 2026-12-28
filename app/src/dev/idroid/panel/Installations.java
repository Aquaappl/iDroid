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

    /** In a directory made for an import, until there is a system in it. */
    private static final String IMPORTING = "importing";
    /** A root that did not start, kept with its data beside the one that took its place. */
    static final String KEPT_ROOT = "root.kept-";
    /** All that an import makes before it has a root. */
    private static final String[] STAGING = {"root.new", "root.new.previous", "root.new.failed", "firmware", "disks"};

    /** Makes the directory of a new installation, which is not chosen until it has a system. */
    static File create(File base, String id) throws IOException {
        File home = dir(base, id);
        if (home.isDirectory()) return home;  // whatever is there, it is not this import's alone
        Files.createDirectories(home.toPath());
        if (!id.isEmpty()) Files.write(new File(home, IMPORTING).toPath(), new byte[0]);
        return home;
    }

    private static boolean there(File f) {
        return Files.exists(f.toPath(), java.nio.file.LinkOption.NOFOLLOW_LINKS);
    }

    private static File[] kept(File home) {
        File[] all = home.listFiles((dir, name) -> name.startsWith(KEPT_ROOT));
        if (all == null) return new File[0];
        Arrays.sort(all);
        return all;
    }

    /** First half of putting a new root in place: the one that is there goes aside, with its data. */
    static File setAside(File home) throws IOException {
        File root = new File(home, "root");
        if (!there(root)) return null;
        File to = new File(home, KEPT_ROOT + System.currentTimeMillis());
        if (there(to) || !root.renameTo(to)) throw new IOException("cannot rename " + root);
        return to;
    }

    /** Puts the new root in place of one that does not start, which is kept. Returns that, or null. */
    static File promote(File home) throws IOException {
        File root = new File(home, "root"), staging = new File(home, "root.new"), old = setAside(home);
        if (!staging.renameTo(root)) {
            recover(home);
            throw new IOException("cannot rename " + staging);
        }
        Files.deleteIfExists(new File(home, IMPORTING).toPath());
        return old;
    }

    /** Puts back a root that was set aside when the app ended before the new one took its place. */
    static void recover(File home) throws IOException {
        File[] kept = kept(home);
        File root = new File(home, "root");
        if (kept.length > 0 && !there(root) && !kept[kept.length - 1].renameTo(root))
            throw new IOException("cannot put back " + kept[kept.length - 1]);
    }

    /**
     * Deletes what imports that failed, or were ended with the app, left: by name what an import
     * makes, in directories that are marked as one's, with neither a root nor a kept one. Anything
     * else there stays, and its directory with it.
     */
    static void clean(File base, java.util.function.Predicate<File> delete) {
        String[] names = new File(base, DIR).list();
        if (names == null) return;
        String chosen = chosen(base);
        for (String id : names) {
            if (!valid(id) || id.equals(chosen)) continue;
            File home = dir(base, id), mark = new File(home, IMPORTING);
            if (Files.isSymbolicLink(home.toPath()) || !home.isDirectory()) continue;
            try {
                recover(home);
            } catch (IOException e) {
                continue;  // it is kept where it is
            }
            if (!mark.isFile() || there(new File(home, "root")) || kept(home).length > 0) continue;
            boolean gone = true;
            for (String name : STAGING) {
                File f = new File(home, name);
                if (there(f)) gone &= delete.test(f);
            }
            File[] sockets = home.listFiles((dir, name) -> name.startsWith("ipsw-") && name.endsWith(".sock"));
            if (sockets != null) for (File f : sockets) gone &= f.delete();
            // The mark last, so that a deletion cut short is taken up again.
            String[] left = home.list();
            if (gone && left != null && left.length == 1 && mark.delete()) home.delete();
        }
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
