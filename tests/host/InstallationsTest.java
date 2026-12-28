// SPDX-License-Identifier: GPL-3.0-or-later
package dev.idroid.panel;

import java.io.File;
import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Arrays;
import java.util.Collections;

public final class InstallationsTest {
    private static void same(Object got, Object want) {
        if (want == null ? got != null : !want.equals(got)) throw new AssertionError(got + ", want " + want);
    }

    private static void system(File home, String data) throws IOException {
        Path root = home.toPath().resolve("root");
        Files.createDirectories(root.resolve("sbin"));
        Files.createDirectories(root.resolve("private/var"));
        Files.write(root.resolve("sbin/launchd"), new byte[] {1});
        Files.write(root.resolve("private/var/data"), data.getBytes("UTF-8"));
    }

    static boolean delete(File f) {
        File[] all = f.listFiles();
        if (all != null) for (File c : all) delete(c);
        return f.delete();
    }

    private static String data(File root) throws IOException {
        return new String(Files.readAllBytes(root.toPath().resolve("private/var/data")), "UTF-8");
    }

    /** A root with the user's data that lost what starts it, replaced by an import that is cut short. */
    private static void interrupted(File base) throws IOException {
        File home = Installations.create(base, "24Z1");
        system(home, "precious");
        Files.delete(home.toPath().resolve("root/sbin/launchd"));
        Files.createDirectories(home.toPath().resolve("root.new/sbin"));
        Files.write(home.toPath().resolve("root.new/sbin/launchd"), new byte[] {1});
        same(Installations.setAside(home) != null, true);  // and the app ends here, between the renames
        same(new File(home, "root").exists(), false);

        // The next import, of another build, cleans up first.
        Installations.clean(base, InstallationsTest::delete);
        Installations.create(base, "24Z2");
        same(data(new File(home, "root")), "precious");
        // Once more, to its end this time: the old one is kept beside the new one, also by cleaning.
        Files.createDirectories(home.toPath().resolve("root.new/sbin"));
        Files.write(home.toPath().resolve("root.new/sbin/launchd"), new byte[] {1});
        File kept = Installations.promote(home);
        same(Installations.installed(home), true);
        delete(new File(home, "root"));  // even where the new one goes again
        Installations.clean(base, InstallationsTest::delete);
        same(kept.exists() ? data(kept) : data(new File(home, "root")), "precious");

        // What no import is known to have made stays: an unmarked directory, and a file of the user's.
        File foreign = new File(base, "installs/24Z3"), mixed = Installations.create(base, "24Z4");
        Files.createDirectories(foreign.toPath().resolve("root.new"));
        Files.createDirectories(mixed.toPath().resolve("root.new"));
        Files.write(mixed.toPath().resolve("ikernel.args"), new byte[] {1});
        Installations.clean(base, InstallationsTest::delete);
        same(new File(foreign, "root.new").exists(), true);
        same(new File(mixed, "ikernel.args").exists(), true);
        same(new File(mixed, "root.new").exists(), false);
        delete(new File(base, "installs"));
    }

    public static void main(String[] args) throws IOException {
        File base = Files.createTempDirectory("installations").toFile();
        // As every install was before: the device's directory, with no choice made.
        same(Installations.home(base), base);
        same(Installations.list(base), Collections.emptyList());
        same(Installations.place(base, "24B156", "24B156"), "");
        same(Installations.place(base, "24Z999", "24B156"), "24Z999");
        system(base, "first");
        same(Installations.list(base), Collections.singletonList(""));
        // The known build once more has a place of its own: the first is not written over.
        same(Installations.place(base, "24B156", "24B156"), "24B156");

        // An import goes to a place that is not chosen, so whatever becomes of it the system that
        // was there opens: failed, cancelled, or ended with the app in the middle.
        File other = Installations.create(base, "24Z999");
        same(other, new File(base, "installs/24Z999"));
        Files.createDirectories(other.toPath().resolve("root.new/private/var"));
        same(Installations.home(base), base);
        same(Installations.list(base), Collections.singletonList(""));
        try {
            Installations.choose(base, "24Z999");
            throw new AssertionError("an installation without a system was chosen");
        } catch (IOException expected) { }
        same(Installations.home(base), base);
        Installations.clean(base, InstallationsTest::delete);
        same(other.exists(), false);
        interrupted(base);
        other = Installations.create(base, "24Z999");

        system(other, "second");
        same(Installations.home(base), base);  // still, until it is chosen
        Installations.choose(base, "24Z999");
        same(Installations.home(base), other);
        same(Installations.list(base), Arrays.asList("", "24Z999"));
        same(Installations.place(base, "24Z999", "24B156"), null);

        // Each keeps its own data as the choice goes to and fro.
        Installations.choose(base, "");
        same(Installations.home(base), base);
        same(new String(Files.readAllBytes(base.toPath().resolve("root/private/var/data"))), "first");
        Installations.choose(base, "24Z999");
        same(new String(Files.readAllBytes(Installations.home(base).toPath().resolve("root/private/var/data"))), "second");

        // A choice that is damaged, that leads out of the directory, or whose system is gone is none.
        for (String bad : new String[] {"", "../../x", "a/b", "24B156", "ABCDEFGHIJKLMNOPQ", "."}) {
            Files.write(base.toPath().resolve("installation"), bad.getBytes("UTF-8"));
            same(Installations.home(base), base);
        }
        for (String bad : new String[] {"../x", "a/b", "ABCDEFGHIJKLMNOPQ", ".."}) {
            try {
                Installations.choose(base, bad);
                throw new AssertionError(bad);
            } catch (IllegalArgumentException expected) { }
        }
        // The longest path of a socket in one fits what Linux has for it.
        String socket = "/data/user/999/dev.idroid.panel/files/homeview/installs/ABCDEFGHIJKLMNOP/ipsw-123456789abc.sock";
        same(socket.length() <= 107, true);
        System.out.println("InstallationsTest: done");
    }
}
