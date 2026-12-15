package io.ghostport.app;

import android.content.Context;
import android.content.res.AssetManager;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;
import java.util.Locale;
import java.util.concurrent.TimeUnit;

/**
 * Self-contained single-APK daemon bootstrapper for GhostPort v1.0.0.
 *
 * Extracts embedded assets/ghostport-ctl.dex and assets/ghostport-engine into /data/adb/ghostport/,
 * stops any legacy fixdd/usbdeck/ghostport daemons, installs the HyperOS 3 / Android 16 anti-freeze
 * cgroup-escape supervisor, syncs Termux CLI wrappers, and waits for v1.0.0 RPC readiness.
 */
public final class DaemonBootstrapper {
    public static final String EXPECTED_VERSION = "1.3.1";
    private static final Object LOCK = new Object();

    private static final String[] SU_CANDIDATES = new String[]{
            "su",
            "/system/bin/su",
            "/debug_ramdisk/su",
            "/sbin/su",
            "/data/adb/ksu/bin/su"
    };

    public static final class Result {
        public final boolean ok;
        public final boolean needsRoot;
        public final boolean rootDenied;
        public final String message;

        public Result(boolean ok, boolean needsRoot, boolean rootDenied, String message) {
            this.ok = ok;
            this.needsRoot = needsRoot;
            this.rootDenied = rootDenied;
            this.message = message;
        }
    }

    private DaemonBootstrapper() {}

    public static Result ensureRunning(Context context, DaemonClient client, boolean forceRestart) {
        synchronized (LOCK) {
            // Fast path: daemon already running at current version in PID 1 global mount namespace -> zero su calls
            if (!forceRestart) {
                DaemonClient.ApiResult st = client.getStatus();
                if (st.ok && st.json != null
                        && EXPECTED_VERSION.equals(st.json.optString("version", ""))
                        && st.json.optBoolean("in_global_mnt_ns", false)) {
                    return new Result(true, false, false, "");
                }
            }

            Context appCtx = context.getApplicationContext();
            File stageDir = new File(appCtx.getFilesDir(), "stage");
            if (!stageDir.exists() && !stageDir.mkdirs()) {
                return new Result(false, false, false, "stage mkdir failed: " + stageDir.getAbsolutePath());
            }

            File stagedDex = new File(stageDir, "ghostport-ctl.dex");
            File stagedEng = new File(stageDir, "ghostport-engine");
            File stagedSup = new File(stageDir, "supervisor.sh");
            File stagedCli = new File(stageDir, "ghostport");
            try {
                extractAsset(appCtx.getAssets(), "ghostport-ctl.dex", stagedDex);
                extractAsset(appCtx.getAssets(), "ghostport-engine", stagedEng);
                writeTextFile(stagedSup, buildSupervisorScript());
                writeTextFile(stagedCli, buildTermuxCliWrapper());
            } catch (IOException e) {
                cleanupStage(stageDir);
                return new Result(false, false, false, e.getMessage() != null ? e.getMessage() : "asset extract failed");
            }

            String suPath = findWorkingSu();
            if (suPath == null) {
                cleanupStage(stageDir);
                return new Result(false, true, false, safeString(context, R.string.root_prompt_missing));
            }

            String script = buildInstallAndLaunchScript(
                    stagedDex.getAbsolutePath(),
                    stagedEng.getAbsolutePath(),
                    stagedSup.getAbsolutePath(),
                    stagedCli.getAbsolutePath()
            );

            SuOut out = runSuScript(suPath, script, 12000L);
            cleanupStage(stageDir);
            if (!out.ok) {
                String low = out.output.toLowerCase(Locale.ROOT);
                boolean rootDenied = out.code == 13 || out.code == 126 || out.code == 127
                        || low.contains("permission denied")
                        || low.contains("not allowed");
                return new Result(false, rootDenied, rootDenied,
                        rootDenied
                                ? safeString(context, R.string.root_prompt_denied)
                                : ("exit " + out.code + ": " + out.output));
            }

            // Wait up to 6s for daemon startup, token sync, and loopback RPC bind
            long deadline = System.currentTimeMillis() + 6000L;
            DaemonClient.ApiResult last = null;
            while (System.currentTimeMillis() < deadline) {
                last = client.getStatus();
                if (last.ok && last.json != null && EXPECTED_VERSION.equals(last.json.optString("version", ""))) {
                    return new Result(true, false, false, "");
                }
                try {
                    Thread.sleep(200L);
                } catch (InterruptedException ie) {
                    Thread.currentThread().interrupt();
                    break;
                }
            }
            String err = (last != null && last.error != null) ? last.error : "timeout";
            return new Result(false, false, false, err);
        }
    }

    private static String safeString(Context ctx, int resId) {
        try {
            return ctx.getString(resId);
        } catch (Throwable ignored) {
            return "";
        }
    }

    private static String buildSupervisorScript() {
        return "#!/system/bin/sh\n"
                + "# GhostPort v" + EXPECTED_VERSION + " Standalone Supervisor (Global Mount NS + HyperOS 3 Cgroup Escape)\n"
                + "if [ -x /system/bin/nsenter ] && [ -e /proc/1/ns/mnt ] && [ -e /proc/self/ns/mnt ]; then\n"
                + "  SELF_MNT=\"$(readlink /proc/self/ns/mnt 2>/dev/null || true)\"\n"
                + "  INIT_MNT=\"$(readlink /proc/1/ns/mnt 2>/dev/null || true)\"\n"
                + "  if [ -n \"$SELF_MNT\" ] && [ -n \"$INIT_MNT\" ] && [ \"$SELF_MNT\" != \"$INIT_MNT\" ]; then\n"
                + "    if /system/bin/nsenter -t 1 -m -- true 2>/dev/null; then\n"
                + "      exec /system/bin/nsenter -t 1 -m -- /system/bin/sh \"$0\" \"$@\"\n"
                + "    fi\n"
                + "  fi\n"
                + "fi\n"
                + "\n"
                + "BASE=\"/data/adb/ghostport\"\n"
                + "DEX=\"$BASE/ghostport-ctl.dex\"\n"
                + "LOG=\"$BASE/ghostport.log\"\n"
                + "mkdir -p \"$BASE\"\n"
                + "\n"
                + "# Escape HyperOS 3 / Android 16 app freezer, background & mimd cgroups (all 5 hierarchies)\n"
                + "echo $$ > /sys/fs/cgroup/cgroup.procs 2>/dev/null || true\n"
                + "echo $$ > /dev/blkio/cgroup.procs 2>/dev/null || true\n"
                + "echo $$ > /dev/cpuctl/top-app/cgroup.procs 2>/dev/null || true\n"
                + "echo $$ > /dev/cpuset/top-app/cgroup.procs 2>/dev/null || true\n"
                + "echo $$ > /dev/memcg/apps/cgroup.procs 2>/dev/null || true\n"
                + "echo -1000 > /proc/$$/oom_score_adj 2>/dev/null || true\n"
                + "\n"
                + "while [ \"$(getprop sys.boot_completed | tr -d '\\r')\" != \"1\" ]; do\n"
                + "  sleep 1\n"
                + "done\n"
                + "\n"
                + "if [ \"$(getprop init.svc.vendor.usbgadget-hal)\" != \"running\" ]; then\n"
                + "  start vendor.usbgadget-hal 2>/dev/null || true\n"
                + "fi\n"
                + "HAL_PID=\"$(pidof android.hardware.usb.gadget-service.qti 2>/dev/null)\"\n"
                + "[ -n \"$HAL_PID\" ] && kill -CONT $HAL_PID 2>/dev/null || true\n"
                + "\n"
                + "while true; do\n"
                + "  CLASSPATH=\"$DEX\" /system/bin/app_process /system/bin --nice-name=ghostport_ctl UsbCtl daemon >>\"$LOG\" 2>&1\n"
                + "  EXIT_CODE=$?\n"
                + "  if [ \"$EXIT_CODE\" -eq 0 ]; then\n"
                + "    exit 0\n"
                + "  fi\n"
                + "  sleep 1.5\n"
                + "done\n";
    }

    private static String buildTermuxCliWrapper() {
        return "#!/data/data/com.termux/files/usr/bin/sh\n"
                + "if [ \"$#\" -eq 0 ]; then\n"
                + "  exec su -c 'CLASSPATH=/data/adb/ghostport/ghostport-ctl.dex /system/bin/app_process /system/bin UsbCtl status'\n"
                + "fi\n"
                + "ARGS=\"\"\n"
                + "for a in \"$@\"; do\n"
                + "  esc=$(printf '%s' \"$a\" | sed \"s/'/'\\\\\\\\''/g\")\n"
                + "  ARGS=\"$ARGS '$esc'\"\n"
                + "done\n"
                + "exec su -c \"CLASSPATH=/data/adb/ghostport/ghostport-ctl.dex /system/bin/app_process /system/bin UsbCtl$ARGS\"\n";
    }

    private static String buildInstallAndLaunchScript(String dexSrc, String engSrc, String supSrc, String cliSrc) {
        return "set -e\n"
                + "BASE=/data/adb/ghostport\n"
                + "mkdir -p \"$BASE\"\n"
                + "chmod 755 \"$BASE\"\n"
                + "\n"
                + "# Stop any previous fixdd, usbdeck, or ghostport supervisors and daemons cleanly\n"
                + "for p in $(ps -ef | grep -E 'fixdd/service.sh|usbdeck/supervisor.sh|ghostport/supervisor.sh' | grep -v grep | awk '{print $2}'); do\n"
                + "  kill -9 \"$p\" 2>/dev/null || true\n"
                + "done\n"
                + "for p in $(pidof ghostport-engine 2>/dev/null); do\n"
                + "  kill -TERM \"$p\" 2>/dev/null || true\n"
                + "done\n"
                + "sleep 0.30\n"
                + "for p in $(pidof fixdd_usbctl usbdeck_ctl usbdeck-dvd ghostport_ctl ghostport-engine 2>/dev/null); do\n"
                + "  kill -9 \"$p\" 2>/dev/null || true\n"
                + "done\n"
                + "for p in $(ps -ef | grep -E 'UsbCtl daemon' | grep -v grep | awk '{print $2}'); do\n"
                + "  kill -9 \"$p\" 2>/dev/null || true\n"
                + "done\n"
                + "sleep 0.35\n"
                + "\n"
                + "# Install bundled GhostPort v" + EXPECTED_VERSION + " runtime binaries\n"
                + "cp " + shellQuote(dexSrc) + " \"$BASE/ghostport-ctl.dex\"\n"
                + "cp " + shellQuote(engSrc) + " \"$BASE/ghostport-engine\"\n"
                + "cp " + shellQuote(supSrc) + " \"$BASE/supervisor.sh\"\n"
                + "chmod 644 \"$BASE/ghostport-ctl.dex\"\n"
                + "chmod 755 \"$BASE/ghostport-engine\" \"$BASE/supervisor.sh\"\n"
                + "\n"
                + "# Sync Termux ghostport CLI (and legacy usb-mode alias) if Termux is installed\n"
                + "if [ -d /data/data/com.termux/files/usr/bin ]; then\n"
                + "  cp " + shellQuote(cliSrc) + " /data/data/com.termux/files/usr/bin/ghostport 2>/dev/null || true\n"
                + "  chmod 755 /data/data/com.termux/files/usr/bin/ghostport 2>/dev/null || true\n"
                + "  cp " + shellQuote(cliSrc) + " /data/data/com.termux/files/usr/bin/usb-mode 2>/dev/null || true\n"
                + "  chmod 755 /data/data/com.termux/files/usr/bin/usb-mode 2>/dev/null || true\n"
                + "fi\n"
                + "\n"
                + "# Launch supervisor in PID 1 global mount namespace, detached from App process group & cgroup\n"
                + "if [ -x /system/bin/nsenter ] && /system/bin/nsenter -t 1 -m -- true 2>/dev/null; then\n"
                + "  nohup setsid /system/bin/nsenter -t 1 -m -- /system/bin/sh \"$BASE/supervisor.sh\" >/dev/null 2>&1 </dev/null &\n"
                + "else\n"
                + "  nohup setsid /system/bin/sh \"$BASE/supervisor.sh\" >/dev/null 2>&1 </dev/null &\n"
                + "fi\n"
                + "exit 0\n";
    }

    private static String findWorkingSu() {
        for (String cand : SU_CANDIDATES) {
            SuOut mm = runSuScript(new String[]{cand, "-mm"}, "id -u\n", 3000L);
            if (mm.ok && "0".equals(mm.output.trim())) {
                return cand + " -mm";
            }
            SuOut r = runSuScript(new String[]{cand}, "id -u\n", 3000L);
            if (r.ok && "0".equals(r.output.trim())) {
                return cand;
            }
        }
        return null;
    }

    private static final class SuOut {
        final boolean ok;
        final int code;
        final String output;
        SuOut(boolean ok, int code, String output) {
            this.ok = ok;
            this.code = code;
            this.output = output;
        }
    }

    private static SuOut runSuScript(String suSpec, String script, long timeoutMs) {
        String[] cmd = suSpec.endsWith(" -mm")
                ? new String[]{suSpec.substring(0, suSpec.length() - 4), "-mm"}
                : new String[]{suSpec};
        return runSuScript(cmd, script, timeoutMs);
    }

    private static SuOut runSuScript(String[] suCmd, String script, long timeoutMs) {
        Process p = null;
        try {
            ProcessBuilder pb = new ProcessBuilder(suCmd);
            pb.redirectErrorStream(true);
            p = pb.start();
            try (OutputStream os = p.getOutputStream()) {
                os.write(script.getBytes(StandardCharsets.UTF_8));
                os.write("\nexit\n".getBytes(StandardCharsets.UTF_8));
                os.flush();
            }
            ByteArrayOutputStream baos = new ByteArrayOutputStream();
            InputStream is = p.getInputStream();
            byte[] buf = new byte[1024];
            int n;
            while ((n = is.read(buf)) != -1) {
                baos.write(buf, 0, n);
            }
            boolean done = p.waitFor(timeoutMs, TimeUnit.MILLISECONDS);
            if (!done) {
                p.destroyForcibly();
                return new SuOut(false, -1, "su command timed out");
            }
            int code = p.exitValue();
            return new SuOut(code == 0, code, new String(baos.toByteArray(), StandardCharsets.UTF_8).trim());
        } catch (Throwable t) {
            return new SuOut(false, 127, t.getMessage() != null ? t.getMessage() : t.toString());
        } finally {
            if (p != null) {
                try { p.destroy(); } catch (Throwable ignored) {}
            }
        }
    }

    private static void extractAsset(AssetManager am, String assetName, File dst) throws IOException {
        try (InputStream in = am.open(assetName); FileOutputStream out = new FileOutputStream(dst)) {
            byte[] buf = new byte[32 * 1024];
            int n;
            while ((n = in.read(buf)) != -1) {
                out.write(buf, 0, n);
            }
            out.flush();
        }
    }

    private static void writeTextFile(File dst, String text) throws IOException {
        try (FileOutputStream out = new FileOutputStream(dst)) {
            out.write(text.getBytes(StandardCharsets.UTF_8));
            out.flush();
        }
    }

    private static void cleanupStage(File stageDir) {
        File[] list = stageDir.listFiles();
        if (list != null) {
            for (File f : list) {
                //noinspection ResultOfMethodCallIgnored
                f.delete();
            }
        }
        //noinspection ResultOfMethodCallIgnored
        stageDir.delete();
    }

    private static String shellQuote(String s) {
        return "'" + s.replace("'", "'\\''") + "'";
    }
}
