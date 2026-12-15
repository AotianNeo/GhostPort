package io.ghostport.app;

import android.content.Context;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileInputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.HttpURLConnection;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import java.util.List;

/**
 * Authenticated loopback HTTP/JSON-RPC client to GhostPort v1.0.0 daemon (127.0.0.1:22291).
 */
public final class DaemonClient {
    private static final String BASE_URL = "http://127.0.0.1:22291";
    private final File tokenFile;

    public static final class ApiResult {
        public final boolean ok;
        public final int httpCode;
        public final JSONObject json;
        public final String error;

        public ApiResult(boolean ok, int httpCode, JSONObject json, String error) {
            this.ok = ok;
            this.httpCode = httpCode;
            this.json = json;
            this.error = error;
        }
    }

    public DaemonClient(Context context) {
        this.tokenFile = new File(context.getFilesDir(), ".rpc_token");
    }

    String readToken() {
        if (!tokenFile.exists()) return "";
        try (FileInputStream fis = new FileInputStream(tokenFile)) {
            ByteArrayOutputStream baos = new ByteArrayOutputStream();
            byte[] buf = new byte[256];
            int n;
            while ((n = fis.read(buf)) != -1) baos.write(buf, 0, n);
            return new String(baos.toByteArray(), StandardCharsets.UTF_8).trim();
        } catch (IOException e) {
            return "";
        }
    }

    public ApiResult call(String method, String path, JSONObject body, int timeoutMs) {
        String token = readToken();
        if (token.isEmpty()) {
            return new ApiResult(false, 0, null, "RPC token unavailable");
        }
        HttpURLConnection conn = null;
        try {
            conn = (HttpURLConnection) new URL(BASE_URL + path).openConnection();
            conn.setRequestMethod(method);
            conn.setConnectTimeout(2500);
            conn.setReadTimeout(timeoutMs);
            conn.setUseCaches(false);
            conn.setRequestProperty("X-GhostPort-Token", token);

            if (body != null) {
                byte[] payload = body.toString().getBytes(StandardCharsets.UTF_8);
                conn.setDoOutput(true);
                conn.setRequestProperty("Content-Type", "application/json; charset=utf-8");
                conn.setFixedLengthStreamingMode(payload.length);
                try (OutputStream os = conn.getOutputStream()) {
                    os.write(payload);
                }
            }

            int code = conn.getResponseCode();
            InputStream is = (code >= 200 && code < 400) ? conn.getInputStream() : conn.getErrorStream();
            String raw = is != null ? readAll(is) : "";
            JSONObject obj = raw.isEmpty() ? new JSONObject() : new JSONObject(raw);
            boolean ok = code == 200 && obj.optBoolean("ok", true);
            String err = ok ? null : obj.optString("error", "HTTP " + code + ": " + raw);
            return new ApiResult(ok, code, obj, err);
        } catch (Exception e) {
            String msg = e.getMessage() != null ? e.getMessage() : e.getClass().getSimpleName();
            return new ApiResult(false, 0, null, msg);
        } finally {
            if (conn != null) conn.disconnect();
        }
    }

    private static String readAll(InputStream is) throws IOException {
        ByteArrayOutputStream baos = new ByteArrayOutputStream();
        byte[] buf = new byte[4096];
        int n;
        while ((n = is.read(buf)) != -1) baos.write(buf, 0, n);
        return new String(baos.toByteArray(), StandardCharsets.UTF_8);
    }

    public ApiResult getStatus() {
        return call("GET", "/api/status", null, 6000);
    }

    public ApiResult setMode(String mode) {
        try {
            JSONObject o = new JSONObject();
            o.put("mode", mode);
            return call("POST", "/api/mode", o, 12000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }

    public ApiResult mount(String path, int lun, String driveMode, boolean ro,
                           String strategy, String usbSpeed, boolean append) {
        return mountWithExtras(path, lun, driveMode, ro, strategy, usbSpeed, append, null, null, null, null);
    }

    public ApiResult mountWithExtras(String path, int lun, String driveMode, boolean ro,
                                     String strategy, String usbSpeed, boolean append,
                                     String netMode, Boolean adbOn, Boolean mtpOn, String hidMode) {
        try {
            JSONObject o = new JSONObject();
            o.put("path", path);
            o.put("lun", lun);
            o.put("drive_mode", driveMode != null ? driveMode : "auto");
            o.put("cdrom", "dvd".equals(driveMode));
            o.put("ro", ro);
            String effStrategy = (strategy != null && !strategy.isEmpty()) ? strategy : "auto";
            o.put("strategy", effStrategy);
            if ("pure_bios".equals(effStrategy)) {
                o.put("pure_bios", true);
            }
            String effSpeed = (usbSpeed != null && !usbSpeed.isEmpty())
                    ? usbSpeed
                    : ("pure_bios".equals(effStrategy) ? "hs" : "ss");
            o.put("usb_speed", effSpeed);
            o.put("engine", "auto");
            o.put("append", append);
            if (netMode != null) o.put("net", netMode);
            if (adbOn != null) o.put("adb", adbOn);
            if (mtpOn != null) o.put("mtp", mtpOn);
            if (hidMode != null) o.put("hid_mode", hidMode);
            return call("POST", "/api/mount", o, 25000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }

    public ApiResult updateComposite(JSONObject patch) {
        return call("POST", "/api/composite", patch != null ? patch : new JSONObject(), 22000);
    }

    public ApiResult unmount(int lun) {
        try {
            JSONObject o = new JSONObject();
            o.put("lun", lun);
            return call("POST", "/api/unmount", o, 15000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }

    public ApiResult listImages() {
        return call("POST", "/api/images/list", new JSONObject(), 8000);
    }

    public ApiResult getDirs() {
        return call("GET", "/api/dirs", null, 6000);
    }

    public ApiResult updateDirs(JSONObject body) {
        return call("POST", "/api/dirs", body != null ? body : new JSONObject(), 8000);
    }

    public ApiResult browseDir(String path) {
        try {
            JSONObject o = new JSONObject();
            o.put("path", path != null ? path : "/sdcard");
            return call("POST", "/api/dirs/browse", o, 8000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }

    public ApiResult createImage(String nameOrPath, long sizeMb, String fs, String label) {
        try {
            JSONObject o = new JSONObject();
            o.put("path", nameOrPath);
            o.put("size_mb", sizeMb);
            o.put("fs", fs);
            o.put("label", label);
            return call("POST", "/api/images/create", o, 60000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }

    public ApiResult deleteImage(String path) {
        try {
            JSONObject o = new JSONObject();
            o.put("path", path);
            return call("POST", "/api/images/delete", o, 8000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }

    public ApiResult installVentoy(String source) {
        try {
            JSONObject o = new JSONObject();
            o.put("source", source != null && !source.isEmpty() ? source : "auto");
            return call("POST", "/api/ventoy/install", o, 180000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }

    public ApiResult setChargeSuspended(boolean suspend) {
        try {
            JSONObject o = new JSONObject();
            o.put("suspend", suspend);
            return call("POST", "/api/charge", o, 6000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }

    public ApiResult setUsbRole(String role) {
        try {
            JSONObject o = new JSONObject();
            o.put("role", role != null ? role : "auto");
            return call("POST", "/api/role", o, 14000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }

    public ApiResult setUsbPowerRole(String powerRole) {
        try {
            JSONObject o = new JSONObject();
            o.put("power_role", powerRole != null ? powerRole : "sink");
            return call("POST", "/api/role", o, 10000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }

    public ApiResult popup() {
        return call("POST", "/api/popup", new JSONObject(), 6000);
    }

    public ApiResult heal() {
        return call("POST", "/api/heal", new JSONObject(), 12000);
    }

    public ApiResult getLogs() {
        return call("GET", "/api/logs", null, 6000);
    }

    public ApiResult setHidEnabled(boolean enable, String mode, boolean composite) {
        try {
            JSONObject o = new JSONObject();
            o.put("enable", enable);
            o.put("mode", mode != null && !mode.isEmpty() ? mode : "ptp");
            o.put("composite", composite);
            return call("POST", "/api/hid/enable", o, 14000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }

    public ApiResult sendHidKey(String key, List<String> mods, int holdMs) {
        try {
            JSONObject o = new JSONObject();
            o.put("key", key);
            if (mods != null && !mods.isEmpty()) {
                JSONArray arr = new JSONArray();
                for (String m : mods) {
                    if (m != null && !m.isEmpty()) arr.put(m);
                }
                if (arr.length() > 0) {
                    o.put("mods", arr);
                }
            }
            if (holdMs > 0) {
                o.put("hold_ms", holdMs);
            }
            return call("POST", "/api/hid/key", o, 8000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }

    public ApiResult sendHidKey(String key, int holdMs) {
        return sendHidKey(key, null, holdMs);
    }

    public ApiResult sendHidType(String text) {
        try {
            JSONObject o = new JSONObject();
            o.put("text", text);
            o.put("delay_ms", 8);
            return call("POST", "/api/hid/type", o, 30000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }

    public ApiResult sendHidMouse(int dx, int dy, int wheel, int buttons, String click) {
        try {
            JSONObject o = new JSONObject();
            if (dx != 0) o.put("dx", dx);
            if (dy != 0) o.put("dy", dy);
            if (wheel != 0) o.put("wheel", wheel);
            if (buttons != 0) o.put("buttons", buttons);
            if (click != null && !click.isEmpty()) o.put("click", click);
            return call("POST", "/api/hid/mouse", o, 3000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }

    public ApiResult setTouchpadGestureGuard(boolean block) {
        try {
            JSONObject o = new JSONObject();
            o.put("block", block);
            return call("POST", "/api/hid/gesture_guard", o, 3000);
        } catch (Exception e) {
            return new ApiResult(false, 0, null, e.getMessage());
        }
    }
}
