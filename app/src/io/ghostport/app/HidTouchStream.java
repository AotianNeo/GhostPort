package io.ghostport.app;

import java.io.BufferedReader;
import java.io.IOException;
import java.io.InputStreamReader;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.util.Arrays;

/**
 * Dual-protocol persistent TCP_NODELAY binary HID stream for GhostPort v1.0.0:
 *
 *  - Port 22293 (Precision / Apple 5-Finger Touchpad in Go ghostport-engine):
 *      Fixed 36-byte little-endian frames:
 *        [0]      frameType: 0x01=5-finger touch, 0x02=relative mouse, 0x03=release all
 *        [1]      buttons: bit0=left/clickpad, bit1=right, bit2=middle
 *        [2]      contactCount (0..5)
 *        [3]      flags (0)
 *        [4..5]   uint16 LE scanTime (100us ticks, strictly monotonic)
 *        [6..35]  5 x 6-byte contact slots:
 *                   +0 idFlags (bits 0..3 contactId 0..15, bit 4 tipDown 0x10, bit 5 confidence 0x20)
 *                   +1 pressure (0..255)
 *                   +2..+3 uint16 LE x (0..4095)
 *                   +4..+5 uint16 LE y (0..4095)
 *
 *  - Port 22292 (Universal Mouse fast-path in UsbCtl daemon):
 *      Fixed 4-byte frames: [buttons & 0x07, int8 dx, int8 dy, int8 wheel]
 *
 * Zero-allocation pre-allocated ring buffer + lock-light latest-frame coalescing keeps
 * 240Hz-1000Hz gaming-phone touch sampling flowing with <0.1ms overhead and zero lag pileup.
 */
public final class HidTouchStream {
    public static final int PORT_MOUSE = 22292;
    public static final int PORT_PRECISION = 22293;

    public static final int FRAME_SIZE = 36;
    public static final byte FRAME_TYPE_TOUCH = 0x01;
    public static final byte FRAME_TYPE_REL_MOUSE = 0x02;
    public static final byte FRAME_TYPE_RELEASE_ALL = 0x03;

    private static final String HOST = "127.0.0.1";
    private static final int RING_CAP = 24;
    private static final int RATE_CAP = 2048;
    private static final long RATE_WINDOW_NS = 500_000_000L;

    private final DaemonClient mClient;
    private final Object mLock = new Object();

    // Target port state
    private int mTargetPort = PORT_PRECISION;
    private int mConnectedPort = -1;

    // Pre-allocated zero-GC ring buffer for 36-byte precision touch frames
    private final byte[][] mRing = new byte[RING_CAP][FRAME_SIZE];
    private final boolean[] mRingCritical = new boolean[RING_CAP];
    private final int[] mRingDelayBeforeMs = new int[RING_CAP];
    private int mRingHead = 0;
    private int mRingCount = 0;
    private int mLastScanTime = -1;

    // Coalesced relative mouse / wheel / button / click state (works on both 22292 and 22293)
    private int mPendingDx = 0;
    private int mPendingDy = 0;
    private int mPendingWheel = 0;
    private int mButtons = 0;
    private boolean mButtonDirty = false;
    private int mPendingClickMask = 0;
    private boolean mPendingReleaseAll = false;

    private volatile boolean mClosed = false;

    // Socket (owned exclusively by writer thread)
    private Socket mSock;
    private OutputStream mOut;
    private long mLastConnectFailAt = 0L;

    // Real-time 500ms sliding window sent-frame counter (zero-GC circular buffer)
    private final Object mRateLock = new Object();
    private final long[] mRateTsNs = new long[RATE_CAP];
    private int mRateHead = 0;
    private int mRateCount = 0;

    public HidTouchStream(DaemonClient client) {
        this.mClient = client;
        Thread t = new Thread(this::writerLoop, "GhostPortTouchStream");
        t.setDaemon(true);
        t.setPriority(Thread.MAX_PRIORITY);
        t.start();
    }

    /**
     * Switch target stream port between PORT_PRECISION (22293) and PORT_MOUSE (22292).
     */
    public void setTargetPort(int port) {
        int normalized = (port == PORT_MOUSE) ? PORT_MOUSE : PORT_PRECISION;
        synchronized (mLock) {
            if (mTargetPort == normalized) return;
            mTargetPort = normalized;
            mRingHead = 0;
            mRingCount = 0;
            mPendingDx = 0;
            mPendingDy = 0;
            mPendingWheel = 0;
            mButtonDirty = false;
            mPendingClickMask = 0;
            mPendingReleaseAll = false;
            mLastScanTime = -1;
            mLock.notify();
        }
        clearRateHistory();
    }

    public int getTargetPort() {
        synchronized (mLock) {
            return mTargetPort;
        }
    }

    /**
     * Enqueue a 5-finger Precision/Apple touch frame (port 22293).
     *
     * @param buttons      Bitmask: bit0=left/clickpad, bit1=right, bit2=middle
     * @param contactCount Number of valid contacts in arrays (0..5)
     * @param ids          Pointer IDs (masked to 0..15)
     * @param tipsDown     Whether each finger is currently touching (false on ACTION_UP/POINTER_UP)
     * @param confidences  Confidence bit per finger (true for valid fingers)
     * @param pressures    Pressure 0..255 per finger
     * @param xs           Normalized X coordinate 0..4095 per finger
     * @param ys           Normalized Y coordinate 0..4095 per finger
     * @param eventTimeMs  MotionEvent timestamp in milliseconds
     * @param critical     True for DOWN/POINTER_DOWN/UP/POINTER_UP transitions (never coalesced away)
     */
    public void sendTouchFrame(
            int buttons,
            int contactCount,
            int[] ids,
            boolean[] tipsDown,
            boolean[] confidences,
            int[] pressures,
            int[] xs,
            int[] ys,
            long eventTimeMs,
            boolean critical) {
        sendTouchFrameDelayed(buttons, contactCount, ids, tipsDown, confidences,
                pressures, xs, ys, eventTimeMs, critical, 0);
    }

    /**
     * Enqueue a 5-finger Precision/Apple touch frame (port 22293) with an optional FIFO pre-send delay
     * (in milliseconds, clamped to 0..200) so atomic clickpad press/release sequences execute on the
     * background writer thread in exact chronological order without blocking the Android UI thread.
     */
    public void sendTouchFrameDelayed(
            int buttons,
            int contactCount,
            int[] ids,
            boolean[] tipsDown,
            boolean[] confidences,
            int[] pressures,
            int[] xs,
            int[] ys,
            long eventTimeMs,
            boolean critical,
            int delayBeforeMs) {
        int cnt = Math.max(0, Math.min(5, contactCount));
        int clampedDelay = Math.max(0, Math.min(200, delayBeforeMs));
        synchronized (mLock) {
            if (mClosed || mTargetPort != PORT_PRECISION) return;
            mButtons = buttons & 0x07;

            // Compute strictly monotonic uint16 scanTime in 100us ticks
            int scan = (int) ((eventTimeMs * 10L) & 0xFFFFL);
            if (mLastScanTime >= 0) {
                int diff = (scan - mLastScanTime) & 0xFFFF;
                if (diff == 0 || diff > 32768) {
                    scan = (mLastScanTime + 1) & 0xFFFF;
                }
            }
            mLastScanTime = scan;

            int slotIdx;
            if (mRingCount < RING_CAP) {
                slotIdx = (mRingHead + mRingCount) % RING_CAP;
                mRingCount++;
            } else if (!critical) {
                // Ring full under backpressure: overwrite newest non-critical move slot to eliminate lag pileup
                int tail = (mRingHead + mRingCount - 1) % RING_CAP;
                if (!mRingCritical[tail]) {
                    slotIdx = tail;
                } else {
                    slotIdx = evictOldestNonCriticalLocked();
                }
            } else {
                // Critical transition (down/up): evict oldest non-critical move frame so transitions never drop
                slotIdx = evictOldestNonCriticalLocked();
            }

            byte[] buf = mRing[slotIdx];
            mRingCritical[slotIdx] = critical;
            mRingDelayBeforeMs[slotIdx] = clampedDelay;

            buf[0] = FRAME_TYPE_TOUCH;
            buf[1] = (byte) (buttons & 0x07);
            buf[2] = (byte) cnt;
            buf[3] = 0;
            buf[4] = (byte) (scan & 0xFF);
            buf[5] = (byte) ((scan >>> 8) & 0xFF);

            for (int i = 0; i < 5; i++) {
                int off = 6 + i * 6;
                if (i < cnt) {
                    int idFlags = (ids[i] & 0x0F)
                            | (tipsDown[i] ? 0x10 : 0)
                            | (confidences[i] ? 0x20 : 0);
                    int p = clamp255(pressures[i]);
                    int x = clamp4095(xs[i]);
                    int y = clamp4095(ys[i]);
                    buf[off] = (byte) idFlags;
                    buf[off + 1] = (byte) p;
                    buf[off + 2] = (byte) (x & 0xFF);
                    buf[off + 3] = (byte) ((x >>> 8) & 0xFF);
                    buf[off + 4] = (byte) (y & 0xFF);
                    buf[off + 5] = (byte) ((y >>> 8) & 0xFF);
                } else {
                    buf[off] = 0;
                    buf[off + 1] = 0;
                    buf[off + 2] = 0;
                    buf[off + 3] = 0;
                    buf[off + 4] = 0;
                    buf[off + 5] = 0;
                }
            }

            mLock.notify();
        }
    }

    /**
     * Evicts the oldest non-critical entry from a full ring (shifting remaining entries) and returns
     * the freed tail slot index. Caller must hold mLock with mRingCount == RING_CAP.
     */
    private int evictOldestNonCriticalLocked() {
        int evictOffset = 0;
        for (int i = 0; i < mRingCount; i++) {
            int idx = (mRingHead + i) % RING_CAP;
            if (!mRingCritical[idx]) {
                evictOffset = i;
                break;
            }
        }
        if (evictOffset == 0) {
            int reused = mRingHead;
            mRingHead = (mRingHead + 1) % RING_CAP;
            return reused;
        }
        // Shift entries [evictOffset+1 .. RING_CAP-1] down by 1 by swapping byte[] references (zero copy!)
        byte[] freedBuf = mRing[(mRingHead + evictOffset) % RING_CAP];
        for (int i = evictOffset; i < mRingCount - 1; i++) {
            int cur = (mRingHead + i) % RING_CAP;
            int nxt = (mRingHead + i + 1) % RING_CAP;
            mRing[cur] = mRing[nxt];
            mRingCritical[cur] = mRingCritical[nxt];
            mRingDelayBeforeMs[cur] = mRingDelayBeforeMs[nxt];
        }
        int tail = (mRingHead + mRingCount - 1) % RING_CAP;
        mRing[tail] = freedBuf;
        return tail;
    }

    public void addMove(int dx, int dy, int buttons) {
        if (dx == 0 && dy == 0) return;
        synchronized (mLock) {
            if (mClosed) return;
            mPendingDx += dx;
            mPendingDy += dy;
            mButtons = buttons & 0x07;
            mLock.notify();
        }
    }

    public void addWheel(int wheel, int buttons) {
        if (wheel == 0) return;
        synchronized (mLock) {
            if (mClosed) return;
            mPendingWheel += wheel;
            mButtons = buttons & 0x07;
            mLock.notify();
        }
    }

    public void setButtons(int buttons) {
        synchronized (mLock) {
            if (mClosed) return;
            mButtons = buttons & 0x07;
            mButtonDirty = true;
            mLock.notify();
        }
    }

    public void click(int mask) {
        if (mask == 0) return;
        synchronized (mLock) {
            if (mClosed) return;
            mPendingClickMask = mask & 0x07;
            mLock.notify();
        }
    }

    public void releaseAll() {
        synchronized (mLock) {
            if (mClosed) return;
            mRingHead = 0;
            mRingCount = 0;
            mPendingDx = 0;
            mPendingDy = 0;
            mPendingWheel = 0;
            mButtons = 0;
            mButtonDirty = false;
            mPendingClickMask = 0;
            mPendingReleaseAll = true;
            mLock.notify();
        }
    }

    /**
     * Real-time sent frame rate in Hz measured over a 500ms sliding window.
     */
    public int getMeasuredHz() {
        long now = System.nanoTime();
        long cutoff = now - RATE_WINDOW_NS;
        synchronized (mRateLock) {
            while (mRateCount > 0 && mRateTsNs[mRateHead] < cutoff) {
                mRateHead = (mRateHead + 1) & (RATE_CAP - 1);
                mRateCount--;
            }
            if (mRateCount == 0) return 0;
            int tailIdx = (mRateHead + mRateCount - 1) & (RATE_CAP - 1);
            long newest = mRateTsNs[tailIdx];
            if (now - newest > 350_000_000L) {
                return 0;
            }
            if (mRateCount == 1) {
                return (now - newest <= 200_000_000L) ? 1 : 0;
            }
            long oldest = mRateTsNs[mRateHead];
            long activeSpan = newest - oldest;
            double hz;
            if (activeSpan >= 35_000_000L) {
                hz = ((mRateCount - 1) * 1_000_000_000.0) / (double) activeSpan;
            } else {
                long wallSpan = Math.max(now - oldest, 40_000_000L);
                hz = (mRateCount * 1_000_000_000.0) / (double) wallSpan;
            }
            int rounded = (int) Math.round(hz);
            return Math.max(1, Math.min(2000, rounded));
        }
    }

    private void recordSentFrame() {
        long now = System.nanoTime();
        long cutoff = now - RATE_WINDOW_NS;
        synchronized (mRateLock) {
            while (mRateCount > 0 && mRateTsNs[mRateHead] < cutoff) {
                mRateHead = (mRateHead + 1) & (RATE_CAP - 1);
                mRateCount--;
            }
            if (mRateCount == RATE_CAP) {
                mRateHead = (mRateHead + 1) & (RATE_CAP - 1);
                mRateCount--;
            }
            int idx = (mRateHead + mRateCount) & (RATE_CAP - 1);
            mRateTsNs[idx] = now;
            mRateCount++;
        }
    }

    private void clearRateHistory() {
        synchronized (mRateLock) {
            mRateHead = 0;
            mRateCount = 0;
        }
    }

    public void close() {
        mClosed = true;
        synchronized (mLock) {
            mLock.notifyAll();
        }
        closeSocketQuiet();
    }

    private void writerLoop() {
        try {
            android.os.Process.setThreadPriority(android.os.Process.THREAD_PRIORITY_URGENT_DISPLAY);
        } catch (Throwable ignored) {
        }

        final byte[] pkt4 = new byte[4];
        final byte[] pkt36 = new byte[FRAME_SIZE];
        final byte[] touchCopy = new byte[FRAME_SIZE];

        while (!mClosed) {
            int port;
            boolean hasTouch = false;
            int touchDelayMs = 0;
            boolean releaseAll;
            int dx, dy, wheel, buttons, clickMask;
            boolean btnDirty;

            synchronized (mLock) {
                while (!mClosed
                        && mRingCount == 0
                        && mPendingDx == 0
                        && mPendingDy == 0
                        && mPendingWheel == 0
                        && !mButtonDirty
                        && mPendingClickMask == 0
                        && !mPendingReleaseAll
                        && (mConnectedPort < 0 || mConnectedPort == mTargetPort)) {
                    try {
                        mLock.wait();
                    } catch (InterruptedException ie) {
                        if (mClosed) return;
                    }
                }
                if (mClosed) return;
                port = mTargetPort;

                if (mConnectedPort >= 0 && mConnectedPort != port) {
                    // Port switched; close old socket outside lock
                    releaseAll = false;
                    dx = dy = wheel = clickMask = 0;
                    buttons = mButtons;
                    btnDirty = false;
                } else if (mRingCount > 0 && port == PORT_PRECISION) {
                    System.arraycopy(mRing[mRingHead], 0, touchCopy, 0, FRAME_SIZE);
                    touchDelayMs = mRingDelayBeforeMs[mRingHead];
                    mRingDelayBeforeMs[mRingHead] = 0;
                    mRingHead = (mRingHead + 1) % RING_CAP;
                    mRingCount--;
                    hasTouch = true;
                    releaseAll = false;
                    dx = dy = wheel = clickMask = 0;
                    buttons = mButtons;
                    btnDirty = false;
                } else {
                    releaseAll = mPendingReleaseAll;
                    dx = mPendingDx;
                    dy = mPendingDy;
                    wheel = mPendingWheel;
                    buttons = mButtons;
                    btnDirty = mButtonDirty;
                    clickMask = mPendingClickMask;
                    mPendingReleaseAll = false;
                    mPendingDx = 0;
                    mPendingDy = 0;
                    mPendingWheel = 0;
                    mButtonDirty = false;
                    mPendingClickMask = 0;
                }
            }

            if (mConnectedPort >= 0 && mConnectedPort != port) {
                closeSocketQuiet();
                continue;
            }

            if (!hasTouch && !releaseAll && dx == 0 && dy == 0 && wheel == 0 && !btnDirty && clickMask == 0) {
                continue;
            }

            if (hasTouch && touchDelayMs > 0) {
                long deadlineNs = System.nanoTime() + touchDelayMs * 1_000_000L;
                boolean aborted = false;
                synchronized (mLock) {
                    while (!mClosed && !mPendingReleaseAll && mTargetPort == port) {
                        long remMs = (deadlineNs - System.nanoTime() + 999_999L) / 1_000_000L;
                        if (remMs <= 0L) break;
                        try {
                            mLock.wait(remMs);
                        } catch (InterruptedException ie) {
                            aborted = true;
                            break;
                        }
                    }
                    if (mClosed || mPendingReleaseAll || mTargetPort != port) {
                        aborted = true;
                    }
                }
                if (aborted) continue;
            }

            if (!ensureConnected(port)) {
                continue;
            }

            try {
                if (port == PORT_PRECISION) {
                    if (hasTouch) {
                        mOut.write(touchCopy, 0, FRAME_SIZE);
                        recordSentFrame();
                    }
                    if (releaseAll) {
                        Arrays.fill(pkt36, (byte) 0);
                        pkt36[0] = FRAME_TYPE_RELEASE_ALL;
                        mOut.write(pkt36, 0, FRAME_SIZE);
                        recordSentFrame();
                    }
                    while (dx != 0 || dy != 0 || wheel != 0) {
                        int sx = clamp127(dx);
                        int sy = clamp127(dy);
                        int sw = clamp127(wheel);
                        dx -= sx;
                        dy -= sy;
                        wheel -= sw;
                        Arrays.fill(pkt36, (byte) 0);
                        pkt36[0] = FRAME_TYPE_REL_MOUSE;
                        pkt36[1] = (byte) (buttons & 0x07);
                        pkt36[2] = (byte) sx;
                        pkt36[3] = (byte) sy;
                        pkt36[4] = (byte) sw;
                        mOut.write(pkt36, 0, FRAME_SIZE);
                        recordSentFrame();
                        btnDirty = false;
                    }
                    if (btnDirty) {
                        Arrays.fill(pkt36, (byte) 0);
                        pkt36[0] = FRAME_TYPE_REL_MOUSE;
                        pkt36[1] = (byte) (buttons & 0x07);
                        mOut.write(pkt36, 0, FRAME_SIZE);
                        recordSentFrame();
                    }
                    if (clickMask != 0) {
                        Arrays.fill(pkt36, (byte) 0);
                        pkt36[0] = FRAME_TYPE_REL_MOUSE;
                        pkt36[1] = (byte) (clickMask & 0x07);
                        mOut.write(pkt36, 0, FRAME_SIZE);
                        recordSentFrame();
                        try { Thread.sleep(16L); } catch (InterruptedException ignored) {}
                        pkt36[1] = (byte) (buttons & 0x07);
                        mOut.write(pkt36, 0, FRAME_SIZE);
                        recordSentFrame();
                    }
                } else {
                    // Port 22292: 4-byte universal mouse protocol
                    if (releaseAll) {
                        pkt4[0] = 0;
                        pkt4[1] = 0;
                        pkt4[2] = 0;
                        pkt4[3] = 0;
                        mOut.write(pkt4, 0, 4);
                        recordSentFrame();
                    }
                    while (dx != 0 || dy != 0 || wheel != 0) {
                        int sx = clamp127(dx);
                        int sy = clamp127(dy);
                        int sw = clamp127(wheel);
                        dx -= sx;
                        dy -= sy;
                        wheel -= sw;
                        pkt4[0] = (byte) (buttons & 0x07);
                        pkt4[1] = (byte) sx;
                        pkt4[2] = (byte) sy;
                        pkt4[3] = (byte) sw;
                        mOut.write(pkt4, 0, 4);
                        recordSentFrame();
                        btnDirty = false;
                    }
                    if (btnDirty) {
                        pkt4[0] = (byte) (buttons & 0x07);
                        pkt4[1] = 0;
                        pkt4[2] = 0;
                        pkt4[3] = 0;
                        mOut.write(pkt4, 0, 4);
                        recordSentFrame();
                    }
                    if (clickMask != 0) {
                        pkt4[0] = (byte) (clickMask & 0x07);
                        pkt4[1] = 0;
                        pkt4[2] = 0;
                        pkt4[3] = 0;
                        mOut.write(pkt4, 0, 4);
                        recordSentFrame();
                        try { Thread.sleep(16L); } catch (InterruptedException ignored) {}
                        pkt4[0] = (byte) (buttons & 0x07);
                        mOut.write(pkt4, 0, 4);
                        recordSentFrame();
                    }
                }
            } catch (IOException e) {
                closeSocketQuiet();
            }
        }
    }

    private boolean ensureConnected(int port) {
        if (mOut != null && mSock != null && !mSock.isClosed() && mSock.isConnected() && mConnectedPort == port) {
            return true;
        }
        closeSocketQuiet();
        long now = System.currentTimeMillis();
        if (now - mLastConnectFailAt < 350L) {
            return false;
        }
        String token = mClient.readToken();
        if (token == null || token.isEmpty()) {
            mLastConnectFailAt = now;
            return false;
        }
        try {
            Socket s = new Socket();
            s.setTcpNoDelay(true);
            s.setSendBufferSize(65536);
            s.connect(new InetSocketAddress(HOST, port), 800);
            s.setSoTimeout(1500);
            OutputStream out = s.getOutputStream();
            out.write((token + "\n").getBytes(StandardCharsets.US_ASCII));
            out.flush();
            BufferedReader br = new BufferedReader(new InputStreamReader(s.getInputStream(), StandardCharsets.US_ASCII));
            String resp = br.readLine();
            if (!"OK".equals(resp)) {
                try { s.close(); } catch (Throwable ignored) {}
                mLastConnectFailAt = now;
                return false;
            }
            s.setSoTimeout(0);
            mSock = s;
            mOut = out;
            mConnectedPort = port;
            return true;
        } catch (Throwable t) {
            mLastConnectFailAt = now;
            closeSocketQuiet();
            return false;
        }
    }

    private void closeSocketQuiet() {
        OutputStream o = mOut;
        Socket s = mSock;
        mOut = null;
        mSock = null;
        mConnectedPort = -1;
        if (o != null) { try { o.close(); } catch (Throwable ignored) {} }
        if (s != null) { try { s.close(); } catch (Throwable ignored) {} }
    }

    private static int clamp127(int v) {
        if (v > 127) return 127;
        if (v < -127) return -127;
        return v;
    }

    private static int clamp255(int v) {
        if (v > 255) return 255;
        if (v < 0) return 0;
        return v;
    }

    private static int clamp4095(int v) {
        if (v > 4095) return 4095;
        if (v < 0) return 0;
        return v;
    }
}
