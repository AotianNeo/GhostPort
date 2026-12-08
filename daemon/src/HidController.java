import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Paths;
import java.util.HashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;

/**
 * GhostPort USB HID Boot-Protocol Keyboard + 3-Button Wheel Mouse controller via Linux ConfigFS f_hid.
 * Supports no_out_endpoint=1 (macOS/BIOS safe), full F1-F12 + navigation keymaps,
 * standard 4-byte BIOS-compatible Boot Mouse reports, and exact MAJOR:MINOR -> /dev/hidgN lookup.
 */
public final class HidController {
    public static final String HID_KBD_FUNC = "hid.kbd";
    public static final String HID_MOUSE_FUNC = "hid.mouse";
    public static final String HID_KBD_DIR = "/config/usb_gadget/g1/functions/" + HID_KBD_FUNC;
    public static final String HID_MOUSE_DIR = "/config/usb_gadget/g1/functions/" + HID_MOUSE_FUNC;

    // USB HID Modifier bits
    public static final int MOD_LCTRL = 0x01;
    public static final int MOD_LSHIFT = 0x02;
    public static final int MOD_LALT = 0x04;
    public static final int MOD_LGUI = 0x08;
    public static final int MOD_RCTRL = 0x10;
    public static final int MOD_RSHIFT = 0x20;
    public static final int MOD_RALT = 0x40;
    public static final int MOD_RGUI = 0x80;

    // Standard 63-byte USB HID 1.11 Appendix B.1 Boot Keyboard Report Descriptor
    private static final byte[] KBD_DESC = new byte[]{
            (byte) 0x05, (byte) 0x01, // Usage Page (Generic Desktop)
            (byte) 0x09, (byte) 0x06, // Usage (Keyboard)
            (byte) 0xA1, (byte) 0x01, // Collection (Application)
            (byte) 0x05, (byte) 0x07, //   Usage Page (Key Codes)
            (byte) 0x19, (byte) 0xE0, //   Usage Minimum (224)
            (byte) 0x29, (byte) 0xE7, //   Usage Maximum (231)
            (byte) 0x15, (byte) 0x00, //   Logical Minimum (0)
            (byte) 0x25, (byte) 0x01, //   Logical Maximum (1)
            (byte) 0x75, (byte) 0x01, //   Report Size (1)
            (byte) 0x95, (byte) 0x08, //   Report Count (8)
            (byte) 0x81, (byte) 0x02, //   Input (Data, Variable, Absolute) ; Modifier byte
            (byte) 0x95, (byte) 0x01, //   Report Count (1)
            (byte) 0x75, (byte) 0x08, //   Report Size (8)
            (byte) 0x81, (byte) 0x03, //   Input (Constant) ; Reserved byte
            (byte) 0x95, (byte) 0x05, //   Report Count (5)
            (byte) 0x75, (byte) 0x01, //   Report Size (1)
            (byte) 0x05, (byte) 0x08, //   Usage Page (LEDs)
            (byte) 0x19, (byte) 0x01, //   Usage Minimum (1)
            (byte) 0x29, (byte) 0x05, //   Usage Maximum (5)
            (byte) 0x91, (byte) 0x02, //   Output (Data, Variable, Absolute) ; LED report
            (byte) 0x95, (byte) 0x01, //   Report Count (1)
            (byte) 0x75, (byte) 0x03, //   Report Size (3)
            (byte) 0x91, (byte) 0x03, //   Output (Constant) ; LED padding
            (byte) 0x95, (byte) 0x06, //   Report Count (6)
            (byte) 0x75, (byte) 0x08, //   Report Size (8)
            (byte) 0x15, (byte) 0x00, //   Logical Minimum (0)
            (byte) 0x25, (byte) 0x65, //   Logical Maximum (101)
            (byte) 0x05, (byte) 0x07, //   Usage Page (Key Codes)
            (byte) 0x19, (byte) 0x00, //   Usage Minimum (0)
            (byte) 0x29, (byte) 0x65, //   Usage Maximum (101)
            (byte) 0x81, (byte) 0x00, //   Input (Data, Array) ; 6 Key bytes
            (byte) 0xC0               // End Collection
    };

    // Standard 52-byte USB HID Boot Mouse + Scroll Wheel Report Descriptor (4-byte report)
    private static final byte[] MOUSE_DESC = new byte[]{
            (byte) 0x05, (byte) 0x01, // Usage Page (Generic Desktop)
            (byte) 0x09, (byte) 0x02, // Usage (Mouse)
            (byte) 0xA1, (byte) 0x01, // Collection (Application)
            (byte) 0x09, (byte) 0x01, //   Usage (Pointer)
            (byte) 0xA1, (byte) 0x00, //   Collection (Physical)
            (byte) 0x05, (byte) 0x09, //     Usage Page (Buttons)
            (byte) 0x19, (byte) 0x01, //     Usage Minimum (1)
            (byte) 0x29, (byte) 0x03, //     Usage Maximum (3)
            (byte) 0x15, (byte) 0x00, //     Logical Minimum (0)
            (byte) 0x25, (byte) 0x01, //     Logical Maximum (1)
            (byte) 0x95, (byte) 0x03, //     Report Count (3)
            (byte) 0x75, (byte) 0x01, //     Report Size (1)
            (byte) 0x81, (byte) 0x02, //     Input (Data, Variable, Absolute) ; 3 buttons
            (byte) 0x95, (byte) 0x01, //     Report Count (1)
            (byte) 0x75, (byte) 0x05, //     Report Size (5)
            (byte) 0x81, (byte) 0x03, //     Input (Constant) ; 5-bit padding
            (byte) 0x05, (byte) 0x01, //     Usage Page (Generic Desktop)
            (byte) 0x09, (byte) 0x30, //     Usage (X)
            (byte) 0x09, (byte) 0x31, //     Usage (Y)
            (byte) 0x09, (byte) 0x38, //     Usage (Wheel)
            (byte) 0x15, (byte) 0x81, //     Logical Minimum (-127)
            (byte) 0x25, (byte) 0x7F, //     Logical Maximum (127)
            (byte) 0x75, (byte) 0x08, //     Report Size (8)
            (byte) 0x95, (byte) 0x03, //     Report Count (3)
            (byte) 0x81, (byte) 0x06, //     Input (Data, Variable, Relative) ; X, Y, Wheel
            (byte) 0xC0,              //   End Collection
            (byte) 0xC0               // End Collection
    };

    private static final Map<String, Integer> KEY_NAMES = new HashMap<>();
    private static final Map<Character, int[]> ASCII_MAP = new HashMap<>();

    static {
        // Letters a-z (HID Usage 0x04..0x1D)
        for (char c = 'a'; c <= 'z'; c++) {
            int code = 0x04 + (c - 'a');
            KEY_NAMES.put(String.valueOf(c), code);
            ASCII_MAP.put(c, new int[]{0, code});
            ASCII_MAP.put(Character.toUpperCase(c), new int[]{MOD_LSHIFT, code});
        }
        // Digits 1-9, 0 (0x1E..0x27)
        String digits = "1234567890";
        String shiftedDigits = "!@#$%^&*()";
        for (int i = 0; i < digits.length(); i++) {
            int code = 0x1E + i;
            KEY_NAMES.put(String.valueOf(digits.charAt(i)), code);
            ASCII_MAP.put(digits.charAt(i), new int[]{0, code});
            ASCII_MAP.put(shiftedDigits.charAt(i), new int[]{MOD_LSHIFT, code});
        }
        // Punctuation & whitespace
        ASCII_MAP.put('\n', new int[]{0, 0x28});
        ASCII_MAP.put('\r', new int[]{0, 0x28});
        ASCII_MAP.put('\t', new int[]{0, 0x2B});
        ASCII_MAP.put(' ', new int[]{0, 0x2C});
        ASCII_MAP.put('-', new int[]{0, 0x2D}); ASCII_MAP.put('_', new int[]{MOD_LSHIFT, 0x2D});
        ASCII_MAP.put('=', new int[]{0, 0x2E}); ASCII_MAP.put('+', new int[]{MOD_LSHIFT, 0x2E});
        ASCII_MAP.put('[', new int[]{0, 0x2F}); ASCII_MAP.put('{', new int[]{MOD_LSHIFT, 0x2F});
        ASCII_MAP.put(']', new int[]{0, 0x30}); ASCII_MAP.put('}', new int[]{MOD_LSHIFT, 0x30});
        ASCII_MAP.put('\\', new int[]{0, 0x31}); ASCII_MAP.put('|', new int[]{MOD_LSHIFT, 0x31});
        ASCII_MAP.put(';', new int[]{0, 0x33}); ASCII_MAP.put(':', new int[]{MOD_LSHIFT, 0x33});
        ASCII_MAP.put('\'', new int[]{0, 0x34}); ASCII_MAP.put('"', new int[]{MOD_LSHIFT, 0x34});
        ASCII_MAP.put('`', new int[]{0, 0x35}); ASCII_MAP.put('~', new int[]{MOD_LSHIFT, 0x35});
        ASCII_MAP.put(',', new int[]{0, 0x36}); ASCII_MAP.put('<', new int[]{MOD_LSHIFT, 0x36});
        ASCII_MAP.put('.', new int[]{0, 0x37}); ASCII_MAP.put('>', new int[]{MOD_LSHIFT, 0x37});
        ASCII_MAP.put('/', new int[]{0, 0x38}); ASCII_MAP.put('?', new int[]{MOD_LSHIFT, 0x38});

        // Special & Navigation keys
        KEY_NAMES.put("enter", 0x28); KEY_NAMES.put("return", 0x28);
        KEY_NAMES.put("esc", 0x29); KEY_NAMES.put("escape", 0x29);
        KEY_NAMES.put("backspace", 0x2A); KEY_NAMES.put("bksp", 0x2A);
        KEY_NAMES.put("tab", 0x2B);
        KEY_NAMES.put("space", 0x2C);
        KEY_NAMES.put("capslock", 0x39); KEY_NAMES.put("caps", 0x39);
        for (int i = 1; i <= 12; i++) {
            KEY_NAMES.put("f" + i, 0x39 + i); // F1=0x3A .. F12=0x45
        }
        KEY_NAMES.put("printscreen", 0x46); KEY_NAMES.put("prtsc", 0x46); KEY_NAMES.put("prtscr", 0x46);
        KEY_NAMES.put("scrolllock", 0x47);
        KEY_NAMES.put("pause", 0x48);
        KEY_NAMES.put("insert", 0x49); KEY_NAMES.put("ins", 0x49);
        KEY_NAMES.put("home", 0x4A);
        KEY_NAMES.put("pageup", 0x4B); KEY_NAMES.put("pgup", 0x4B);
        KEY_NAMES.put("delete", 0x4C); KEY_NAMES.put("del", 0x4C);
        KEY_NAMES.put("end", 0x4D);
        KEY_NAMES.put("pagedown", 0x4E); KEY_NAMES.put("pgdn", 0x4E);
        KEY_NAMES.put("right", 0x4F);
        KEY_NAMES.put("left", 0x50);
        KEY_NAMES.put("down", 0x51);
        KEY_NAMES.put("up", 0x52);
        KEY_NAMES.put("menu", 0x65); KEY_NAMES.put("apps", 0x65);
    }

    private final Object mIoLock = new Object();
    private FileOutputStream mKbdOut;
    private FileOutputStream mMouseOut;
    private String mKbdDevPath = "";
    private String mMouseDevPath = "";

    public synchronized void ensureKbdFunctionConfigured() throws IOException {
        setupHidFunction(HID_KBD_DIR, 1, 1, 8, KBD_DESC);
    }

    public synchronized void ensureFunctionsConfigured() throws IOException {
        setupHidFunction(HID_KBD_DIR, 1, 1, 8, KBD_DESC);
        setupHidFunction(HID_MOUSE_DIR, 2, 1, 4, MOUSE_DESC);
    }

    private void setupHidFunction(String dirPath, int protocol, int subclass, int reportLen, byte[] desc) throws IOException {
        File dir = new File(dirPath);
        if (!dir.isDirectory()) {
            if (!dir.mkdirs()) {
                throw new IOException("Failed to mkdir " + dirPath);
            }
        }
        // Only write attributes if not yet configured (writing while linked can return EBUSY)
        writeQuiet(dirPath + "/protocol", String.valueOf(protocol));
        writeQuiet(dirPath + "/subclass", String.valueOf(subclass));
        writeQuiet(dirPath + "/report_length", String.valueOf(reportLen));
        if (new File(dirPath + "/no_out_endpoint").exists()) {
            writeQuiet(dirPath + "/no_out_endpoint", "1");
        }
        try (FileOutputStream fos = new FileOutputStream(dirPath + "/report_desc")) {
            fos.write(desc);
        } catch (IOException ignored) {
            // Already written / busy if function was active; acceptable if already initialized
        }
    }

    public String getKbdDevPath() {
        String p = resolveHidgNode(HID_KBD_DIR);
        if (!p.isEmpty()) mKbdDevPath = p;
        return p;
    }

    public String getMouseDevPath() {
        String p = resolveHidgNode(HID_MOUSE_DIR);
        if (!p.isEmpty()) mMouseDevPath = p;
        return p;
    }

    public boolean isKbdReady() {
        return !getKbdDevPath().isEmpty();
    }

    public boolean isReady() {
        return !getKbdDevPath().isEmpty() && !getMouseDevPath().isEmpty();
    }

    public void closeAllStreams() {
        synchronized (mIoLock) {
            if (mKbdOut != null) {
                try { mKbdOut.close(); } catch (Throwable ignored) {}
                mKbdOut = null;
            }
            if (mMouseOut != null) {
                try { mMouseOut.close(); } catch (Throwable ignored) {}
                mMouseOut = null;
            }
            mKbdDevPath = "";
            mMouseDevPath = "";
        }
    }

    /**
     * Send a key or modifier combo (e.g. key="f12", mods=["ctrl","alt"], or combo string "ctrl+alt+del").
     * If holdMs > 0, holds the key/modifiers for holdMs before sending release report.
     */
    public void sendKeyCombo(String keyStr, List<String> modsList, int holdMs) throws IOException {
        int modMask = 0;
        int keyCode = 0;

        if (modsList != null) {
            for (String m : modsList) {
                modMask |= parseModToken(m);
            }
        }

        if (keyStr != null && !keyStr.trim().isEmpty()) {
            String trimmed = keyStr.trim();
            // Support combo syntax like "ctrl+alt+del" or "win+r" or "cmd+space"
            if (trimmed.contains("+") && trimmed.length() > 1) {
                String[] parts = trimmed.split("\\+");
                for (String part : parts) {
                    String tok = part.trim().toLowerCase(Locale.ROOT);
                    int mBit = parseModToken(tok);
                    if (mBit != 0) {
                        modMask |= mBit;
                    } else {
                        keyCode = parseKeyToken(tok);
                    }
                }
            } else {
                String low = trimmed.toLowerCase(Locale.ROOT);
                int mBit = parseModToken(low);
                if (mBit != 0) {
                    modMask |= mBit;
                } else {
                    keyCode = parseKeyToken(trimmed);
                }
            }
        }

        if (modMask == 0 && keyCode == 0) {
            throw new IllegalArgumentException("Unknown key/modifier: " + keyStr);
        }

        int waitMs = Math.max(12, Math.min(holdMs > 0 ? holdMs : 18, 5000));
        byte[] down = new byte[]{(byte) modMask, 0, (byte) keyCode, 0, 0, 0, 0, 0};
        byte[] up = new byte[]{0, 0, 0, 0, 0, 0, 0, 0};
        writeKbdReport(down);
        sleepQuiet(waitMs);
        writeKbdReport(up);
    }

    /**
     * Type an ASCII text string via Boot Keyboard HID reports.
     */
    public int typeText(String text, int delayMs) throws IOException {
        if (text == null || text.isEmpty()) return 0;
        int d = Math.max(4, Math.min(delayMs, 200));
        int sent = 0;
        byte[] up = new byte[]{0, 0, 0, 0, 0, 0, 0, 0};
        for (int i = 0; i < text.length(); i++) {
            char c = text.charAt(i);
            int[] pair = ASCII_MAP.get(c);
            if (pair == null) continue;
            byte[] down = new byte[]{(byte) pair[0], 0, (byte) pair[1], 0, 0, 0, 0, 0};
            writeKbdReport(down);
            sleepQuiet(d);
            writeKbdReport(up);
            sleepQuiet(Math.max(4, d / 2));
            sent++;
        }
        return sent;
    }

    /**
     * Send relative mouse movement, scroll wheel, and/or button click.
     * Automatically chunks large |dx|/|dy| > 127 into multiple smooth HID reports.
     */
    public void sendMouse(int dx, int dy, int wheel, int buttons, String click) throws IOException {
        int remX = dx;
        int remY = dy;
        int remW = wheel;

        // 1. Movement / scroll chunks
        while (remX != 0 || remY != 0 || remW != 0) {
            int stepX = clampByte(remX);
            int stepY = clampByte(remY);
            int stepW = clampByte(remW);
            remX -= stepX;
            remY -= stepY;
            remW -= stepW;
            writeMouseReport(new byte[]{(byte) (buttons & 0x07), (byte) stepX, (byte) stepY, (byte) stepW});
            if (remX != 0 || remY != 0 || remW != 0) {
                sleepQuiet(4);
            }
        }

        // 2. Click action if requested
        if (click != null && !click.isEmpty() && !"none".equalsIgnoreCase(click)) {
            String c = click.trim().toLowerCase(Locale.ROOT);
            int mask = 0;
            int reps = 1;
            if ("left".equals(c) || "l".equals(c)) mask = 0x01;
            else if ("right".equals(c) || "r".equals(c)) mask = 0x02;
            else if ("middle".equals(c) || "m".equals(c)) mask = 0x04;
            else if ("double".equals(c) || "dbl".equals(c)) { mask = 0x01; reps = 2; }
            if (mask != 0) {
                for (int i = 0; i < reps; i++) {
                    writeMouseReport(new byte[]{(byte) mask, 0, 0, 0});
                    sleepQuiet(22);
                    writeMouseReport(new byte[]{0, 0, 0, 0});
                    if (i + 1 < reps) sleepQuiet(45);
                }
            }
        } else if (dx == 0 && dy == 0 && wheel == 0) {
            // Direct button state update (press/release for dragging)
            writeMouseReport(new byte[]{(byte) (buttons & 0x07), 0, 0, 0});
        }
    }

    /**
     * Ultra-low-latency 4-byte raw HID mouse report writer (zero /sys/class/hidg rescanning).
     * Report layout: [buttons & 0x07, dx (-127..127), dy (-127..127), wheel (-127..127)].
     */
    public void writeRawMouse4(byte[] report4) throws IOException {
        if (report4 == null || report4.length < 4) return;
        writeMouseReport(report4);
    }

    private void writeKbdReport(byte[] report) throws IOException {
        synchronized (mIoLock) {
            if (mKbdOut == null) {
                String path = getKbdDevPath();
                if (path.isEmpty()) {
                    throw new IOException("HID keyboard device (/dev/hidg*) not active — enable HID mode first");
                }
                mKbdOut = new FileOutputStream(path);
                mKbdDevPath = path;
            }
            try {
                mKbdOut.write(report);
            } catch (IOException e) {
                try { mKbdOut.close(); } catch (Throwable ignored) {}
                mKbdOut = null;
                String path = getKbdDevPath();
                if (path.isEmpty()) throw e;
                mKbdOut = new FileOutputStream(path);
                mKbdDevPath = path;
                mKbdOut.write(report);
            }
        }
    }

    private void writeMouseReport(byte[] report) throws IOException {
        synchronized (mIoLock) {
            if (mMouseOut == null) {
                String path = getMouseDevPath();
                if (path.isEmpty()) {
                    throw new IOException("HID mouse device (/dev/hidg*) not active — enable HID mode first");
                }
                mMouseOut = new FileOutputStream(path);
                mMouseDevPath = path;
            }
            try {
                mMouseOut.write(report, 0, 4);
            } catch (IOException e) {
                try { mMouseOut.close(); } catch (Throwable ignored) {}
                mMouseOut = null;
                String path = getMouseDevPath();
                if (path.isEmpty()) throw e;
                mMouseOut = new FileOutputStream(path);
                mMouseDevPath = path;
                mMouseOut.write(report, 0, 4);
            }
        }
    }

    private static String resolveHidgNode(String funcDir) {
        String wantDev = readTrim(funcDir + "/dev");
        if (wantDev.isEmpty()) return "";
        File sysHidg = new File("/sys/class/hidg");
        File[] entries = sysHidg.listFiles();
        if (entries != null) {
            for (File e : entries) {
                String d = readTrim(e.getAbsolutePath() + "/dev");
                if (wantDev.equals(d)) {
                    String devPath = "/dev/" + e.getName();
                    if (new File(devPath).exists()) return devPath;
                }
            }
        }
        return "";
    }

    private static int parseModToken(String s) {
        if (s == null) return 0;
        switch (s.trim().toLowerCase(Locale.ROOT)) {
            case "ctrl": case "control": case "lctrl": return MOD_LCTRL;
            case "rctrl": return MOD_RCTRL;
            case "shift": case "lshift": return MOD_LSHIFT;
            case "rshift": return MOD_RSHIFT;
            case "alt": case "opt": case "option": case "lalt": return MOD_LALT;
            case "ralt": case "altgr": return MOD_RALT;
            case "gui": case "win": case "windows": case "super": case "cmd": case "command": case "meta": case "lgui": return MOD_LGUI;
            case "rgui": case "rwin": case "rcmd": return MOD_RGUI;
            default: return 0;
        }
    }

    private static int parseKeyToken(String token) {
        if (token == null || token.isEmpty()) return 0;
        String low = token.trim().toLowerCase(Locale.ROOT);
        Integer named = KEY_NAMES.get(low);
        if (named != null) return named;
        if (token.length() == 1) {
            int[] pair = ASCII_MAP.get(token.charAt(0));
            if (pair != null) return pair[1];
        }
        return 0;
    }

    private static int clampByte(int v) {
        if (v > 127) return 127;
        if (v < -127) return -127;
        return v;
    }

    private static String readTrim(String p) {
        try {
            return new String(Files.readAllBytes(Paths.get(p)), StandardCharsets.UTF_8).trim();
        } catch (Throwable t) {
            return "";
        }
    }

    private static void writeQuiet(String p, String val) {
        try (FileOutputStream fos = new FileOutputStream(p)) {
            fos.write((val + "\n").getBytes(StandardCharsets.UTF_8));
        } catch (Throwable ignored) {
        }
    }

    private static void sleepQuiet(long ms) {
        try { Thread.sleep(ms); } catch (InterruptedException e) { Thread.currentThread().interrupt(); }
    }
}
