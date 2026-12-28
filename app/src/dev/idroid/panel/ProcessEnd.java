// SPDX-License-Identifier: GPL-3.0-or-later

package dev.idroid.panel;

import java.util.concurrent.TimeUnit;

/** Ends a child that cleans up after itself when it is asked to (SIGTERM), as fwprep does. */
final class ProcessEnd {
    private ProcessEnd() { }

    /** Asks at once, from any thread, and sees to the rest on one of its own. */
    static void request(Process p, long graceMs) {
        p.destroy();
        Thread t = new Thread(() -> await(p, graceMs), "end process");
        t.setDaemon(true);
        t.start();
    }

    /**
     * Asks, waits so long, and then ends it by force. It has ended when this returns, also where
     * the waiting thread is interrupted, which it is again afterwards.
     */
    static void await(Process p, long graceMs) {
        p.destroy();
        boolean interrupted = false;
        long until = System.nanoTime() + graceMs * 1_000_000;
        while (p.isAlive()) {
            long left = until - System.nanoTime();
            if (left <= 0) p.destroyForcibly();
            try {
                if (left > 0) p.waitFor(left, TimeUnit.NANOSECONDS);
                else p.waitFor();
            } catch (InterruptedException e) {
                interrupted = true;
            }
        }
        if (interrupted) Thread.currentThread().interrupt();
    }
}
