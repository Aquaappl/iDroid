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

    public static void main(String[] args) throws IOException {
        File base = Files.createTempDirectory("installations").toFile();
        // As every install was before: the device's directory, with no choice made.
        same(Installations.home(base), base);
        same(Installations.list(base), Collections.emptyList());
        same(Installations.place(base, "24B156", "24B156"), "");
        same(Installations.place(base, "23Z999", "24B156"), "23Z999");
        system(base, "first");
        same(Installations.list(base), Collections.singletonList(""));
        // The known build once more has a place of its own: the first is not written over.
        same(Installations.place(base, "24B156", "24B156"), "24B156");

        Installations.choose(base, "23Z999");
        File other = Installations.home(base);
        same(other, new File(base, "installs/23Z999"));
        same(Installations.installed(other), false);
        system(other, "second");
        same(Installations.list(base), Arrays.asList("", "23Z999"));
        same(Installations.place(base, "23Z999", "24B156"), null);

        // Each keeps its own data as the choice goes to and fro.
        Installations.choose(base, "");
        same(Installations.home(base), base);
        same(new String(Files.readAllBytes(base.toPath().resolve("root/private/var/data"))), "first");
        Installations.choose(base, "23Z999");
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
