package io.hyroute.hyroute_mobile;

import mobile.ProbeBatch;

// Each engine has a serial Flutter task queue. Engine cleanup runs on the UI
// thread and may race a start on that queue. Never hold the lock during Go calls.
final class ProbeSession {
    private ProbeBatch batch;
    private boolean closed;

    boolean prepare() {
        cancel();
        synchronized (this) {
            return !closed;
        }
    }

    boolean attach(ProbeBatch next) {
        synchronized (this) {
            if (!closed) {
                batch = next;
                return true;
            }
        }
        next.cancel();
        return false;
    }

    synchronized ProbeBatch current() {
        return batch;
    }

    void cancel() {
        ProbeBatch old;
        synchronized (this) {
            old = batch;
            batch = null;
        }
        if (old != null) old.cancel();
    }

    void close() {
        synchronized (this) {
            closed = true;
        }
        cancel();
    }
}
