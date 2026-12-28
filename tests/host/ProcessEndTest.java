// SPDX-License-Identifier: GPL-3.0-or-later
package dev.idroid.panel;

import java.io.File;
import java.nio.file.Files;

public final class ProcessEndTest {
    private static Process shell(String script, File at) throws Exception {
        Process p = new ProcessBuilder("sh", "-c", script, "sh", at.getPath()).start();
        while (!new File(at, "started").exists()) Thread.sleep(5);
        return p;
    }

    private static void check(boolean ok, String what) {
        if (!ok) throw new AssertionError(what);
    }

    public static void main(String[] args) throws Exception {
        // One that cleans up has ended, and has cleaned up, when await returns.
        File dir = Files.createTempDirectory("processend").toFile();
        String loop = "touch \"$1/started\"; while :; do sleep 0.02; done";
        Process p = shell("trap 'sleep 0.2; touch \"$1/cleaned\"; exit 1' TERM; " + loop, dir);
        long t = System.nanoTime();
        ProcessEnd.request(p, 10_000);
        check(System.nanoTime() - t < 150_000_000L, "request waits");
        ProcessEnd.await(p, 10_000);
        check(!p.isAlive() && new File(dir, "cleaned").exists(), "not let clean up");

        // One that does not listen is ended by force, after the wait and not before; an interrupt
        // does not end the waiting, and is not lost.
        dir = Files.createTempDirectory("processend").toFile();
        p = shell("trap '' TERM; " + loop, dir);
        t = System.nanoTime();
        Thread.currentThread().interrupt();
        ProcessEnd.await(p, 300);
        check(!p.isAlive(), "still alive");
        check(System.nanoTime() - t >= 290_000_000L, "no time to clean up");
        check(Thread.interrupted(), "the interrupt is lost");
        System.out.println("ProcessEndTest: done");
    }
}
