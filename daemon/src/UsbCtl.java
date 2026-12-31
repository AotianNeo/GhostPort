import android.app.ActivityThread;
import android.app.KeyguardManager;
import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.hardware.usb.IUsbManager;
import android.hardware.usb.UsbManager;
import android.hardware.usb.gadget.IUsbGadget;
import android.hardware.usb.gadget.IUsbGadgetCallback;
import android.net.TetheringManager;
import android.os.DeadObjectException;
import android.os.FileObserver;
import android.os.Handler;
import android.os.IBinder;
import android.os.Looper;
import android.os.PowerManager;
import android.os.ServiceManager;
import android.os.SystemClock;
import android.os.SystemProperties;
import android.os.UserHandle;
import android.provider.Settings;

import java.io.BufferedInputStream;
import java.io.BufferedOutputStream;
import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.io.RandomAccessFile;
import java.lang.reflect.Field;
import java.lang.reflect.Method;
import java.net.HttpURLConnection;
import java.net.InetAddress;
import java.net.NetworkInterface;
import java.net.ServerSocket;
import java.net.Socket;
import java.net.URL;
import java.nio.channels.FileChannel;
import java.nio.channels.FileLock;
import java.nio.charset.StandardCharsets;
import java.nio.file.DirectoryStream;
import java.nio.file.Files;
import java.nio.file.LinkOption;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.security.MessageDigest;
import java.security.SecureRandom;
import java.text.SimpleDateFormat;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Base64;
import java.util.Collections;
import java.util.Comparator;
import java.util.Date;
import java.util.Enumeration;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;

/**
 * GhostPort v1.0.0 (UsbCtl) — Unified USB Mode, Virtual Drive & 3-Mode Precision HID Controller
 * for Xiaomi 17 Pro Max (Android 16 / HyperOS 3 / Qualcomm msm-dwc3 / AIDL UsbGadget HAL).
 *
 * Key v1.0.0 architecture:
 *  1. Unified Go userspace FunctionFS engine (ghostport-engine) for BOTH virtual drives & precision HID:
 *     - Virtual Storage (`ffs.ghostport` @ `/dev/usb-ffs/ghostport`):
 *       Virtual FAT32 USB-HDD, Hardened DVD-ROM (>2.2 GiB Windows ISO), Hardened USB-HDD.
 *     - Precision HID (`ffs.gphid` @ `/dev/usb-ffs/gphid`, TCP stream port 22293):
 *       Windows Precision Touchpad (5-finger PTP 1000 Hz) & Apple Magic Trackpad 2 (`05AC:0265` 1000 Hz).
 *  2. Universal Boot Keyboard + 4-byte Boot Mouse (`hid.kbd` + `hid.mouse`, TCP stream port 22292).
 *  3. Strict single-interface pure boot mode (Interface 0 ONLY, no HID/MTP/ADB/os_desc) with USB 2.0 default.
 *  4. Never kills vendor.usbgadget-hal (SIGSTOP/SIGCONT preserves system_server AIDL proxy).
 *  5. Direct Binder control for charging / MTP / PTP / RNDIS / NCM.
 */
public final class UsbCtl {
    public static final String VERSION = "1.3.5";

    private static final String RUNTIME_DIR = "/data/adb/ghostport";
    private static final String VENTOY_DIR = RUNTIME_DIR + "/ventoy";
    private static final String VENTOY_FALLBACK_URL = "https://github.com/ventoy/Ventoy/releases/download/v1.1.19/ventoy-1.1.19-linux.tar.gz";
    private static final long VENTOY_EFI_BYTES = 33554432L; // Exact 32 MiB (65536 * 512)
    private static final String LOG_PATH = RUNTIME_DIR + "/ghostport.log";
    private static final String LOG_OLD_PATH = RUNTIME_DIR + "/ghostport.log.1";
    private static final long MAX_LOG_BYTES = 512 * 1024L;

    private static final String LOCK_PATH = RUNTIME_DIR + "/.daemon.lock";
    private static final String SAVED_MODE_PATH = RUNTIME_DIR + "/.saved_mode";
    private static final String SAVED_SERIAL_PATH = RUNTIME_DIR + "/.saved_serial";
    private static final String DIRS_CONFIG_PATH = RUNTIME_DIR + "/.dirs.json";
    private static final String LEGACY_USBDECK_DIRS_CONFIG_PATH = "/data/adb/usbdeck/.dirs.json";
    private static final String LEGACY_DIRS_CONFIG_PATH = "/data/adb/.usbdeck_dirs.json";
    private static final String ROOT_TOKEN_PATH = RUNTIME_DIR + "/.rpc_token";
    private static final String ENGINE_BIN = RUNTIME_DIR + "/ghostport-engine";
    private static final String STORAGE_READY_PATH = RUNTIME_DIR + "/.engine_ready";
    private static final String STORAGE_LOG_PATH = RUNTIME_DIR + "/engine.log";
    private static final String HID_READY_PATH = RUNTIME_DIR + "/.hid_ready";
    private static final String HID_LOG_PATH = RUNTIME_DIR + "/hid-engine.log";
    private static final String NET_READY_PATH = RUNTIME_DIR + "/.net_ready";
    private static final String NET_LOG_PATH = RUNTIME_DIR + "/net-engine.log";
    private static final String NET_STATUS_PATH = RUNTIME_DIR + "/.net_status.json";
    private static final String GESTURE_GUARD_BACKUP_PATH = RUNTIME_DIR + "/.gesture_guard_backup.json";
    private static final long GESTURE_GUARD_LEASE_MS = 10_000L;
    private static final String[] LEGACY_MIUI_THREE_FINGER_KEYS = new String[]{
            "three_gesture_down",
            "three_gesture_long_press",
            "three_gesture_horizontal_ltr",
            "three_gesture_horizontal_rtl",
            "three_gesture_up",
            "three_gesture_screenshot"
    };
    private static final String APP_PKG = "io.ghostport.app";
    private static final String APP_DATA_DIR = "/data/user/0/" + APP_PKG;
    private static final String APP_TOKEN_PATH = APP_DATA_DIR + "/files/.rpc_token";

    private static final int RPC_PORT = 22291;
    private static final int HID_STREAM_PORT = 22292;
    private static final int HID_TOUCH_STREAM_PORT = 22293;
    private static final int MAX_LUNS = 8;
    // Linux kernel f_mass_storage hard-caps cdrom=1 at 256*60*75 - 1 = 1,151,999 blocks (2048B each = 2.197 GiB)
    private static final long KERNEL_CDROM_MAX_BYTES = 1151999L * 2048L;

    private static final String GADGET_DIR = "/config/usb_gadget/g1";
    private static final String CONFIG_DIR = GADGET_DIR + "/configs/b.1";
    private static final String OS_DESC_DIR = GADGET_DIR + "/os_desc";
    private static final String OS_DESC_LINK = OS_DESC_DIR + "/b.1";
    private static final String MSC_FUNC_DIR = GADGET_DIR + "/functions/mass_storage.0";
    private static final String FFS_STORAGE_FUNC_DIR = GADGET_DIR + "/functions/ffs.ghostport";
    private static final String FFS_STORAGE_MNT_DIR = "/dev/usb-ffs/ghostport";
    private static final String FFS_HID_FUNC_DIR = GADGET_DIR + "/functions/ffs.gphid";
    private static final String FFS_HID_MNT_DIR = "/dev/usb-ffs/gphid";
    private static final String FFS_NET_FUNC_DIR = GADGET_DIR + "/functions/ffs.gpnet";
    private static final String FFS_NET_MNT_DIR = "/dev/usb-ffs/gpnet";
    private static final String GP_NCM_FUNC_DIR = GADGET_DIR + "/functions/ncm.gp0";
    private static final String GP_RNDIS_FUNC_DIR = GADGET_DIR + "/functions/rndis.gp0";
    private static final String GP_NET_GATEWAY = "192.168.177.1";
    private static final String GP_NET_CLIENT = "192.168.177.2";
    private static final String LUN0_DIR = MSC_FUNC_DIR + "/lun.0";
    private static final String NCM_FUNC_DIR = GADGET_DIR + "/functions/ncm.gs6";
    private static final String RNDIS_FUNC_DIR = GADGET_DIR + "/functions/gsi.rndis";
    private static final String ADB_FUNC_DIR = GADGET_DIR + "/functions/ffs.adb";
    private static final String MTP_FUNC_DIR = GADGET_DIR + "/functions/ffs.mtp";
    private static final String ALTDUSB_BIN = "/data/adb/modules/altdusb/bin/altdusb";
    private static final String ALTDUSB_CONFIG_PATH = "/data/adb/altdusb/config.json";
    private static final String ALTDUSB_CONTROL_SOCK = "/data/adb/altdusb/control.sock";
    private static final String ALTDUSB_FUNC_DIR = GADGET_DIR + "/functions/ffs.altdusb";
    private static final String ALTDUSB_EARLY_FUNC_DIR = "/config/usb_gadget/g2/functions/ffs.altdusbearly";
    private static final String ALTDUSB_LINK_NAME = "altdusb";
    private static final String ALTDUSB_SUSPEND_REASON_PATH = RUNTIME_DIR + "/.altdusb_suspend_reason";
    private static final long ALTDUSB_TRANSITION_GRACE_MS = 4500L;
    private static final long ALTDUSB_STAGE_JOIN_WAIT_MS = 3400L;
    private static final long ALTDUSB_BOUNCE_WINDOW_MS = 60_000L;
    private static final int ALTDUSB_BOUNCE_LIMIT = 2;

    private static final String MCA_INPUT_SUSPEND = "/sys/devices/platform/soc/soc:mca_charge_interface/input_suspend";
    private static final String MCA_SUSPEND_STATUS = "/sys/devices/platform/soc/soc:mca_charge_interface/suspend_status";
    private static final String MCA_DEBUGFS_MNT = "/data/adb/ghostport/.dbg";
    private static final AtomicLong sMcaBoostGen = new AtomicLong(0);
    private volatile boolean mMcaCurrentBoosted = false;

    private static final String USB_GADGET_AIDL = "android.hardware.usb.gadget.IUsbGadget/default";
    private static final String HAL_PROC_NAME = "android.hardware.usb.gadget-service.qti";

    private static final long FUNC_NONE = 0L;
    private static final long FUNC_ADB = 1L;
    private static final long FUNC_MTP = 4L;
    private static final long FUNC_MIDI = 8L;
    private static final long FUNC_PTP = 16L;
    private static final long FUNC_RNDIS = 32L;
    private static final long FUNC_NCM = 1024L;

    private static final int TETHERING_USB = 1;
    private static final int TETHERING_NCM = 4;

    private static final AtomicInteger sOpId = new AtomicInteger(1000);
    private static final AtomicInteger sHalTxId = new AtomicInteger(5000);

    private static final String[] DEFAULT_IMAGE_DIRS = new String[]{
            "/sdcard/GhostPort",
            "/sdcard/UsbDeck",
            "/sdcard/Documents",
            "/sdcard/Download",
            "/sdcard/SimpleBootISOs",
            "/sdcard/DriveDroid",
            "/sdcard/ISOs"
    };

    private static final String[] IMAGE_EXTS = new String[]{
            ".iso", ".img", ".raw", ".bin", ".vhd"
    };

    private final Object mDirsLock = new Object();
    private List<String> mImageDirs = new ArrayList<>(Arrays.asList(DEFAULT_IMAGE_DIRS));
    private String mDefaultImageDir = "/sdcard/GhostPort";
    private boolean mScanRecursive = true;

    private final Object mUsbLock = new Object();
    private Context mContext;
    private Handler mMainHandler;
    private final ExecutorService mWorker = Executors.newSingleThreadExecutor(r -> {
        Thread t = new Thread(r, "GhostPortWorker");
        t.setDaemon(true);
        return t;
    });
    private final ExecutorService mRpcPool = Executors.newFixedThreadPool(4, r -> {
        Thread t = new Thread(r, "GhostPortRpc");
        t.setDaemon(true);
        return t;
    });

    private FileObserver mLunObserver;
    private FileLock mDaemonLock;
    private FileOutputStream mLockStream;
    private ServerSocket mRpcServer;

    private volatile String mRpcToken = "";
    private volatile int mSyncedAppUid = -1;
    private volatile int mSystemServerPid = -1;
    private static volatile int sCachedHalPid = -1;
    private static volatile int sCachedSysServerPid = -1;

    // Virtual drive & HID state
    private final HidController mHid = new HidController();
    private volatile boolean mVirtualDriveActive = false;
    private volatile boolean mManagedByRpc = false;
    private volatile String mMountStrategy = "pure";
    private volatile String mUsbSpeed = "ss";          // "ss" (USB 3.0 default) or "hs" (USB 2.0 / pure_bios)
    private volatile String mRequestedEngine = "auto"; // "auto", "ghostport_go", "kernel"
    private volatile String mActiveEngine = "none";    // "none", "ghostport_go", "kernel_msc"
    private Process mFfsStorageProc = null;
    private Process mFfsHidProc = null;
    private Process mFfsNetProc = null;
    private volatile boolean mHidActive = false;
    private volatile String mHidMode = "none";         // "none", "mouse", "ptp", "apple"
    private volatile boolean mHidComposite = false;
    private volatile String mNetMode = "none";         // "none", "ncm", "rndis"
    private static volatile String sActiveNetMode = "none";
    private volatile String mNetBackend = "none";      // "none", "kernel_ncm", "kernel_rndis", "ffs_rndis", "ffs_ncm"
    private volatile String mNetFuncDir = "";
    private volatile String mNetIface = "";
    private volatile boolean mNetFollowVpn = true;
    private volatile String mDesiredNetOnReplug = "none"; // user-selected net mode for unplug/replug auto-recovery
    private volatile boolean mNetReplugPending = false;
    private volatile long mLastNetRecoveryAt = 0L;
    private volatile boolean mAdbEnabled = false;
    private volatile boolean mMtpEnabled = false;
    private volatile boolean mStartedAdbdByUs = false;
    private volatile boolean mCompositeCustomActive = false;
    private volatile boolean mTransitioning = false;
    private volatile List<LunSpec> mActiveLuns = new ArrayList<>();

    // USB connection & popup latch state
    private volatile boolean mUsbConnected = false;
    private volatile boolean mUsbConfigured = false;
    private volatile boolean mDialogShownForSession = false;
    private volatile boolean mPendingPopupOnUnlock = false;
    private volatile long mSuppressPopupUntil = 0L;
    private volatile long mLastSelfHealAt = 0L;
    private int mEmptyUdcTicks = 0;
    private int mPhysDisconnectTicks = 0;
    private int mWatchdogCounter = 0;

    // Type-C DRP Host-flip guard & manual role control ("auto" | "device" | "host")
    private static final int MAX_AUTO_HOST_RECOVERY_ATTEMPTS = 3;
    private volatile String mManualTypeCRole = "auto";
    private volatile String mSavedTypeCPreferredRole = null;
    private volatile boolean mTypeCPortTypeLockedSink = false;
    private int mHostFlipTicks = 0;
    private int mHostRecoveryAttempts = 0;
    private int mConsecutiveRecoveries = 0;
    private volatile long mLastHostRecoveryAt = 0L;
    private volatile boolean mHostFlipPendingGadgetRestore = false;
    private volatile boolean mOtgHostYielded = false;
    private volatile boolean mAutoHostRecoveryExhausted = false;
    private volatile long mAltDusbTransitionSinceMs = 0L;
    private volatile long mAltDusbIgnoreBounceUntilMs = 0L;
    private volatile boolean mLastAltDusbPresent = false;
    private volatile int mAltDusbBounceCount = 0;
    private volatile long mAltDusbLastBounceMs = 0L;
    private volatile int mAltDusbCableOffTicks = 0;
    private volatile int mAltDusbOrphanDirTicks = 0;
    private volatile String mAltDusbPausedReason = "";
    private volatile boolean mAltDusbExplicitOff = false;
    private final AtomicBoolean mHostRecoveryRunning = new AtomicBoolean(false);
    private volatile boolean mForceRecreateKernelNet = false;

    // Xiaomi HyperOS / MIUI 3-finger screenshot auto-guard while Touchpad tab is active
    private final Object mGestureGuardLock = new Object();
    private volatile boolean mGestureGuardActive = false;
    private volatile long mGestureGuardLeaseUntilMs = 0L;
    private final AtomicBoolean mGestureGuardRestoring = new AtomicBoolean(false);
    private final Map<String, String> mSavedGestureSettings = new LinkedHashMap<>();
    private volatile Boolean mIsXiaomiMiuiDevice = null;

    private final Runnable mDebouncedLunCheck = () -> mWorker.execute(this::evaluateExternalLunState);
    private final Runnable mReplugNetRecovery = () -> mWorker.execute(this::recoverTetheringAfterReplug);
    private final Runnable mDelayedPopupLaunch = () -> {
        if (!mVirtualDriveActive && !mHidActive && !mCompositeCustomActive && "none".equals(mNetMode)
                && !mTransitioning && mUsbConnected && mUsbConfigured
                && SystemClock.elapsedRealtime() >= mSuppressPopupUntil) {
            if (isScreenUnlocked()) {
                mPendingPopupOnUnlock = false;
                mWorker.execute(this::launchUsbChooserActivity);
            } else {
                mPendingPopupOnUnlock = true;
            }
        }
    };

    public static final class LunSpec {
        public final int lun;
        public final String displayPath;
        public final String kernelPath;
        public final String driveMode; // "fat32", "dir_fat32", "dir_exfat", "ventoy", "dvd", "hdd"
        public final boolean cdrom;
        public final boolean ro;

        public LunSpec(int lun, String displayPath, String kernelPath, String driveMode, boolean ro) {
            this.lun = lun;
            this.displayPath = displayPath;
            this.kernelPath = kernelPath;
            this.driveMode = normalizeDriveMode(driveMode, false);
            this.cdrom = "dvd".equals(this.driveMode);
            this.ro = this.cdrom || ro;
        }

        public LunSpec(int lun, String displayPath, String kernelPath, boolean cdrom, boolean ro) {
            this(lun, displayPath, kernelPath, cdrom ? "dvd" : "hdd", ro);
        }
    }

    private static boolean isDirectoryDriveMode(String mode) {
        return "dir_fat32".equals(mode) || "dir_exfat".equals(mode) || "ventoy".equals(mode);
    }

    private static String normalizeDriveMode(String rawMode, boolean cdromFallback) {
        if (rawMode != null) {
            String m = rawMode.trim().toLowerCase(Locale.ROOT);
            if ("dir_fat32".equals(m) || "dir-fat32".equals(m) || "folder_fat32".equals(m) || "fat32_dir".equals(m)) return "dir_fat32";
            if ("dir_exfat".equals(m) || "dir-exfat".equals(m) || "folder_exfat".equals(m) || "exfat".equals(m) || "vexfat".equals(m)) return "dir_exfat";
            if ("ventoy".equals(m) || "vventoy".equals(m) || "virtual_ventoy".equals(m)) return "ventoy";
            if ("fat32".equals(m) || "vfat".equals(m) || "vfat32".equals(m)) return "fat32";
            if ("dvd".equals(m) || "cdrom".equals(m) || "cd".equals(m)) return "dvd";
            if ("hdd".equals(m) || "disk".equals(m) || "usb".equals(m)) return "hdd";
        }
        return cdromFallback ? "dvd" : "hdd";
    }

    private static String normalizeUsbSpeed(String rawSpeed) {
        if (rawSpeed == null || rawSpeed.trim().isEmpty()) {
            return "ss";
        }
        String s = rawSpeed.trim().toLowerCase(Locale.ROOT);
        if ("hs".equals(s) || "usb2".equals(s) || "high".equals(s) || "high-speed".equals(s)
                || "fs".equals(s) || "full-speed".equals(s)) {
            return "hs";
        }
        return "ss";
    }

    private static String normalizeHidMode(String rawMode) {
        if (rawMode == null || rawMode.trim().isEmpty()) return "ptp";
        String m = rawMode.trim().toLowerCase(Locale.ROOT);
        if ("none".equals(m) || "off".equals(m)) return "none";
        if ("mouse".equals(m) || "universal".equals(m) || "boot".equals(m)) return "mouse";
        if ("apple".equals(m) || "magic".equals(m) || "mac".equals(m) || "trackpad2".equals(m)) return "apple";
        if ("ptp".equals(m) || "precision".equals(m) || "win".equals(m) || "windows".equals(m)) return "ptp";
        return "ptp";
    }

    private static String normalizeNetMode(String rawMode) {
        if (rawMode == null || rawMode.trim().isEmpty()) return "none";
        String m = rawMode.trim().toLowerCase(Locale.ROOT);
        if ("ncm".equals(m) || "eth".equals(m) || "ethernet".equals(m)) return "ncm";
        if ("rndis".equals(m) || "tether".equals(m)) return "rndis";
        return "none";
    }

    public static void main(String[] args) {
        String[] safeArgs = (args == null || args.length == 0) ? new String[]{"status"} : args;
        String cmd = safeArgs[0].trim().toLowerCase(Locale.ROOT);
        UsbCtl ctl = new UsbCtl();
        if ("daemon".equals(cmd)) {
            ctl.runDaemon();
        } else {
            int code = ctl.runCli(safeArgs);
            System.exit(code);
        }
    }

    // ==================== Initialization & Binder Watch ====================

    private void initAndroidContext() {
        if (Looper.getMainLooper() == null) {
            Looper.prepareMainLooper();
        }
        try {
            ActivityThread.initializeMainlineModules();
        } catch (Throwable t) {
            log("initializeMainlineModules note: " + t);
        }
        ActivityThread at = ActivityThread.systemMain();
        mContext = at.getSystemContext();
        mMainHandler = new Handler(Looper.getMainLooper());
    }

    private boolean acquireSingleInstanceLock() {
        try {
            File dir = new File(RUNTIME_DIR);
            if (!dir.exists()) dir.mkdirs();
            File f = new File(LOCK_PATH);
            mLockStream = new FileOutputStream(f, true);
            FileChannel ch = mLockStream.getChannel();
            mDaemonLock = ch.tryLock();
            return mDaemonLock != null;
        } catch (Throwable t) {
            log("Failed to acquire daemon lock: " + t);
            return false;
        }
    }

    private void registerSystemServerDeathWatch() {
        mSystemServerPid = findSinglePidByName("system_server");
        log("Tracking system_server PID=" + mSystemServerPid);
        for (String svc : new String[]{"activity", "usb"}) {
            try {
                IBinder b = ServiceManager.getService(svc);
                if (b != null) {
                    final String svcName = svc;
                    b.linkToDeath(() -> {
                        log("Binder death detected on service '" + svcName + "'; exiting daemon (code 42) for supervisor restart");
                        System.exit(42);
                    }, 0);
                }
            } catch (Throwable t) {
                log("linkToDeath(" + svc + ") note: " + t);
            }
        }
    }

    private void checkDeadSystem(Throwable t) {
        Throwable cur = t;
        while (cur != null) {
            String cn = cur.getClass().getName();
            if (cur instanceof DeadObjectException || cn.contains("DeadSystem") || cn.contains("DeadObject")) {
                log("Fatal stale system_server Binder detected (" + cn + "); exiting daemon (code 42) for clean restart");
                System.exit(42);
            }
            cur = cur.getCause();
        }
    }

    // ==================== Daemon Mode ====================

    private void runDaemon() {
        if (!acquireSingleInstanceLock()) {
            System.err.println("GhostPort daemon already running.");
            System.exit(0);
            return;
        }
        initAndroidContext();
        log("=== GhostPort v" + VERSION + " daemon starting (PID=" + getMyPid() + ") ===");
        registerSystemServerDeathWatch();
        try {
            Runtime.getRuntime().addShutdownHook(new Thread(() -> restoreTouchpadGestureGuard("daemon_shutdown"), "GestureGuardShutdown"));
        } catch (Throwable ignored) {
        }

        initMassStorageNodes();
        ensureNcmFunctionReady();
        loadDirsConfig();
        ensureDefaultImageDir();
        initRpcTokenAndServer();

        String initState = readTrim("/sys/class/android_usb/android0/state");
        String initUdc = readTrim(GADGET_DIR + "/UDC");
        if ("CONFIGURED".equals(initState) && !initUdc.isEmpty() && SystemClock.elapsedRealtime() > 90_000L) {
            mDialogShownForSession = true;
            mUsbConnected = true;
            mUsbConfigured = true;
        }

        mWorker.execute(() -> {
            restoreTouchpadGestureGuard("daemon_startup");
            // Clean any orphaned ffs.altdusb left behind by a prior kernel error so AltDusB never hits EEXIST
            cleanupOrphanAltDusbFuncDirLocked();
            String persistedSuspend = readTrim(ALTDUSB_SUSPEND_REASON_PATH);
            if (!persistedSuspend.isEmpty()) {
                deletePathSilent(ALTDUSB_SUSPEND_REASON_PATH);
                mAltDusbPausedReason = "";
            }
            // Ensure AltDusB (if installed & enabled in boot-only mode) is upgraded to usb=always
            // so AltDusB provides full-lifecycle USB ADB alongside GhostPort, not just during boot.
            if (isAltDusbActiveForAdb() && "boot".equals(getAltDusbUsbMode())) {
                log("Startup detected AltDusB in usb=boot mode"
                        + (persistedSuspend.isEmpty() ? "" : (" (previous pause=" + persistedSuspend + ")"))
                        + "; upgrading to usb=always for full-lifecycle ADB");
                configureAltDusbUsbMode("always");
            }
            // Clean any orphaned ghostport-engine from previous daemon crash if FFS isn't linked
            if (!isFfsStorageLinked()) {
                stopFfsStorageEngine(true, true);
            }
            if (!isFfsHidLinked()) {
                stopFfsHidEngine(true, true);
            }
            destroyUnusedKernelNetFunctionsLocked();
            List<LunSpec> existing = readKernelActiveLuns();
            if (!existing.isEmpty()) {
                log("Startup detected active LUNs: " + existing.size());
                mActiveLuns = existing;
                mVirtualDriveActive = true;
                mActiveEngine = "kernel_msc";
                if (!isStorageFunctionLinked() || readTrim(GADGET_DIR + "/UDC").isEmpty()) {
                    mountLunsInternal(existing, "pure", false, "kernel", "hs", false);
                }
            } else {
                resumeGadgetHal();
                recoverBrokenAndroidGadgetIfNeeded("startup");
            }
        });

        setupLunObserver();
        registerSystemReceivers();
        schedulePeriodicWatchdog();

        Looper.loop();
    }

    private void ensureDefaultImageDir() {
        try {
            File d = new File("/data/media/0/GhostPort");
            if (!d.exists()) {
                d.mkdirs();
                execQuiet("/system/bin/chown", "media_rw:media_rw", d.getAbsolutePath());
                execQuiet("/system/bin/chmod", "0775", d.getAbsolutePath());
            }
        } catch (Throwable ignored) {
        }
    }

    private void initMassStorageNodes() {
        try {
            new File(LUN0_DIR).mkdirs();
            writeSilent(LUN0_DIR + "/removable", "1");
            writeSilent(MSC_FUNC_DIR + "/stall", "0");
            execQuiet("/system/bin/chown", "-R", "root:system", MSC_FUNC_DIR);
            execQuiet("/system/bin/chmod", "0770", MSC_FUNC_DIR);
            execQuiet("/system/bin/chmod", "0775", LUN0_DIR);
            for (String n : new String[]{"file", "cdrom", "ro", "removable", "nofua"}) {
                File f = new File(LUN0_DIR, n);
                if (f.exists()) {
                    execQuiet("/system/bin/chmod", "0660", f.getAbsolutePath());
                }
            }
        } catch (Throwable t) {
            log("initMassStorageNodes error: " + t);
        }
    }

    // ==================== Authenticated Loopback RPC Server ====================

    private void initRpcTokenAndServer() {
        byte[] raw = new byte[32];
        new SecureRandom().nextBytes(raw);
        StringBuilder sb = new StringBuilder(64);
        for (byte b : raw) {
            sb.append(String.format(Locale.ROOT, "%02x", b & 0xff));
        }
        mRpcToken = sb.toString();

        try {
            File f = new File(ROOT_TOKEN_PATH);
            File parent = f.getParentFile();
            if (parent != null && !parent.exists()) parent.mkdirs();
            Files.write(f.toPath(), mRpcToken.getBytes(StandardCharsets.UTF_8));
            execQuiet("/system/bin/chmod", "0600", ROOT_TOKEN_PATH);
        } catch (Throwable t) {
            log("Failed to write root RPC token: " + t);
        }

        syncAppTokenIfNeeded(true);

        Thread serverThread = new Thread(this::runRpcAcceptLoop, "GhostPortRpcAccept");
        serverThread.setDaemon(true);
        serverThread.start();

        Thread hidStreamThread = new Thread(this::runHidStreamAcceptLoop, "GhostPortHidStreamAccept");
        hidStreamThread.setDaemon(true);
        hidStreamThread.start();
    }

    private void runHidStreamAcceptLoop() {
        for (int attempt = 0; attempt < 5; attempt++) {
            try {
                ServerSocket ss = new ServerSocket(HID_STREAM_PORT, 4, InetAddress.getByName("127.0.0.1"));
                ss.setReuseAddress(true);
                log("HID low-latency binary stream listening on 127.0.0.1:" + HID_STREAM_PORT);
                while (!ss.isClosed()) {
                    final Socket client = ss.accept();
                    Thread t = new Thread(() -> handleHidStreamClient(client), "GhostPortHidStream");
                    t.setDaemon(true);
                    t.start();
                }
                return;
            } catch (Throwable t) {
                log("HID stream bind attempt " + attempt + " error: " + t);
                sleepQuiet(800L);
            }
        }
    }

    private void handleHidStreamClient(Socket sock) {
        int lastButtons = 0;
        try (Socket s = sock) {
            s.setTcpNoDelay(true);
            s.setSoTimeout(3000);
            InputStream in = new BufferedInputStream(s.getInputStream(), 256);
            OutputStream out = s.getOutputStream();

            String tokenLine = readHttpLine(in);
            if (tokenLine == null || mRpcToken.isEmpty() || !MessageDigest.isEqual(
                    mRpcToken.getBytes(StandardCharsets.UTF_8),
                    tokenLine.trim().getBytes(StandardCharsets.UTF_8))) {
                out.write("ERR\n".getBytes(StandardCharsets.US_ASCII));
                out.flush();
                return;
            }
            out.write("OK\n".getBytes(StandardCharsets.US_ASCII));
            out.flush();
            s.setSoTimeout(0);

            byte[] pkt = new byte[4];
            while (true) {
                int off = 0;
                while (off < 4) {
                    int n = in.read(pkt, off, 4 - off);
                    if (n < 0) return;
                    off += n;
                }
                pkt[0] = (byte) (pkt[0] & 0x07);
                lastButtons = pkt[0] & 0x07;
                try {
                    mHid.writeRawMouse4(pkt);
                } catch (IOException ignored) {
                    // HID might not be enabled yet; keep socket open
                }
            }
        } catch (Throwable ignored) {
        } finally {
            if (lastButtons != 0) {
                try { mHid.writeRawMouse4(new byte[]{0, 0, 0, 0}); } catch (Throwable ignored) {}
            }
        }
    }

    private void syncAppTokenIfNeeded(boolean force) {
        try {
            File appDir = new File(APP_DATA_DIR);
            if (!appDir.isDirectory()) {
                mSyncedAppUid = -1;
                return;
            }
            int uid = getFileOwnerUid(APP_DATA_DIR);
            if (uid < 10000) return;
            File tokenFile = new File(APP_TOKEN_PATH);
            if (!force && uid == mSyncedAppUid && tokenFile.exists() && mRpcToken.equals(readTrim(APP_TOKEN_PATH))) {
                return;
            }
            File filesDir = new File(APP_DATA_DIR + "/files");
            if (!filesDir.exists()) {
                filesDir.mkdirs();
                execQuiet("/system/bin/chown", uid + ":" + uid, filesDir.getAbsolutePath());
                execQuiet("/system/bin/chmod", "0771", filesDir.getAbsolutePath());
                execQuiet("/system/bin/restorecon", filesDir.getAbsolutePath());
            }
            Files.write(tokenFile.toPath(), mRpcToken.getBytes(StandardCharsets.UTF_8));
            execQuiet("/system/bin/chown", uid + ":" + uid, APP_TOKEN_PATH);
            execQuiet("/system/bin/chmod", "0600", APP_TOKEN_PATH);
            execQuiet("/system/bin/restorecon", APP_TOKEN_PATH);
            mSyncedAppUid = uid;
            log("Synced RPC token to " + APP_PKG + " (uid=" + uid + ")");
        } catch (Throwable t) {
            log("syncAppTokenIfNeeded note: " + t);
        }
    }

    private void runRpcAcceptLoop() {
        for (int attempt = 0; attempt < 5; attempt++) {
            try {
                ServerSocket ss = new ServerSocket(RPC_PORT, 16, InetAddress.getByName("127.0.0.1"));
                ss.setReuseAddress(true);
                mRpcServer = ss;
                log("RPC server listening on 127.0.0.1:" + RPC_PORT);
                while (!ss.isClosed()) {
                    final Socket client = ss.accept();
                    mRpcPool.execute(() -> handleRpcClient(client));
                }
                return;
            } catch (Throwable t) {
                log("RPC server bind attempt " + attempt + " error: " + t);
                sleepQuiet(800L);
            }
        }
    }

    private void handleRpcClient(Socket sock) {
        try (Socket s = sock) {
            s.setSoTimeout(15000);
            InputStream in = new BufferedInputStream(s.getInputStream());
            OutputStream out = new BufferedOutputStream(s.getOutputStream());

            String reqLine = readHttpLine(in);
            if (reqLine == null || reqLine.isEmpty()) return;
            String[] parts = reqLine.split(" ");
            if (parts.length < 2) {
                sendHttpJson(out, 400, errorJson("Malformed request"));
                return;
            }
            String method = parts[0].trim().toUpperCase(Locale.ROOT);
            String fullPath = parts[1].trim();
            int qIdx = fullPath.indexOf('?');
            String path = (qIdx >= 0) ? fullPath.substring(0, qIdx) : fullPath;

            Map<String, String> headers = new LinkedHashMap<>();
            String line;
            while ((line = readHttpLine(in)) != null && !line.isEmpty()) {
                int colon = line.indexOf(':');
                if (colon > 0) {
                    headers.put(line.substring(0, colon).trim().toLowerCase(Locale.ROOT),
                            line.substring(colon + 1).trim());
                }
            }

            String provided = headers.get("x-ghostport-token");
            if (provided == null || provided.isEmpty()) {
                provided = headers.getOrDefault("x-usbdeck-token", "");
            }
            if (mRpcToken.isEmpty() || !MessageDigest.isEqual(
                    mRpcToken.getBytes(StandardCharsets.UTF_8),
                    provided.getBytes(StandardCharsets.UTF_8))) {
                sendHttpJson(out, 403, errorJson("Unauthorized"));
                return;
            }

            int contentLen = 0;
            if (headers.containsKey("content-length")) {
                try { contentLen = Integer.parseInt(headers.get("content-length")); } catch (Exception ignored) {}
            }
            if (contentLen < 0 || contentLen > 1024 * 1024) {
                sendHttpJson(out, 413, errorJson("Payload too large"));
                return;
            }
            String body = "";
            if (contentLen > 0) {
                byte[] buf = new byte[contentLen];
                int off = 0;
                while (off < contentLen) {
                    int n = in.read(buf, off, contentLen - off);
                    if (n < 0) break;
                    off += n;
                }
                body = new String(buf, 0, off, StandardCharsets.UTF_8);
            }

            Map<String, Object> resp = dispatchRpc(method, path, body);
            int code = JsonUtil.bool(resp, "ok", true) ? 200 : JsonUtil.numInt(resp, "http_status", 400);
            resp.remove("http_status");
            sendHttpJson(out, code, JsonUtil.stringify(resp));
        } catch (Throwable t) {
            log("handleRpcClient error: " + t);
        }
    }

    @SuppressWarnings("unchecked")
    private Map<String, Object> dispatchRpc(String method, String path, String body) {
        try {
            if ("GET".equals(method) && "/api/status".equals(path)) {
                Map<String, Object> m = buildStatusMap();
                m.put("ok", true);
                return m;
            }
            if ("GET".equals(method) && "/api/logs".equals(path)) {
                Map<String, Object> m = new LinkedHashMap<>();
                m.put("ok", true);
                m.put("lines", readTailLines(LOG_PATH, 120));
                return m;
            }
            if ("POST".equals(method) && "/api/mode".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                String mode = JsonUtil.str(req, "mode", "").trim().toLowerCase(Locale.ROOT);
                if ("none".equals(mode)) mode = "charging";
                if (!Arrays.asList("charging", "mtp", "ptp", "rndis", "ncm").contains(mode)) {
                    return errorMap("Unsupported mode: " + mode, 400);
                }
                switchAndroidModeDirect(mode);
                Map<String, Object> res = buildStatusMap();
                res.put("ok", true);
                res.put("message", "Switched to " + mode);
                return res;
            }
            if ("POST".equals(method) && "/api/mount".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                String rawStrategy = JsonUtil.str(req, "strategy", "auto").trim().toLowerCase(Locale.ROOT);
                boolean pureBios = JsonUtil.bool(req, "pure_bios", false) || "pure_bios".equals(rawStrategy);
                String defaultSpeed = pureBios ? "hs" : "ss";
                String usbSpeed = normalizeUsbSpeed(JsonUtil.str(req, "usb_speed", defaultSpeed));
                String engine = JsonUtil.str(req, "engine", "auto").trim().toLowerCase(Locale.ROOT);
                if ("dvd".equals(engine) || "ffs_dvd".equals(engine) || "go".equals(engine) || "go_v5".equals(engine) || "ghostport_go".equals(engine)) {
                    engine = "ghostport_go";
                } else if (!"kernel".equals(engine)) {
                    engine = "auto";
                }

                List<LunSpec> specs = new ArrayList<>();
                synchronized (mUsbLock) {
                    Object lunsObj = req.get("luns");
                    if (lunsObj instanceof List) {
                        for (Object item : (List<?>) lunsObj) {
                            if (!(item instanceof Map)) continue;
                            Map<String, Object> lm = (Map<String, Object>) item;
                            int lun = JsonUtil.numInt(lm, "lun", specs.size());
                            String rawPath = JsonUtil.str(lm, "path", "").trim();
                            String dm = resolveRequestedDriveMode(lm, rawPath);
                            boolean ro = JsonUtil.bool(lm, "ro", !"hdd".equals(dm));
                            specs.add(validateLunSpec(lun, rawPath, dm, ro));
                        }
                    } else {
                        String rawPath = JsonUtil.str(req, "path", "").trim();
                        int lun = JsonUtil.numInt(req, "lun", 0);
                        String dm = resolveRequestedDriveMode(req, rawPath);
                        boolean ro = JsonUtil.bool(req, "ro", !"hdd".equals(dm));
                        boolean append = JsonUtil.bool(req, "append", false);
                        LunSpec one = validateLunSpec(lun, rawPath, dm, ro);
                        if (append && mVirtualDriveActive) {
                            for (LunSpec ex : mActiveLuns) {
                                if (ex.lun != one.lun) specs.add(ex);
                            }
                        }
                        specs.add(one);
                    }
                    if (specs.isEmpty()) {
                        return errorMap("No valid LUN images provided", 400);
                    }
                    specs.sort(Comparator.comparingInt(a -> a.lun));

                    if (pureBios) {
                        // Explicit Legacy BIOS Pure-Boot Mode: strict single-interface bNumInterfaces=1 (0525:a4a5, os_desc=0)
                        if ((mVirtualDriveActive || mHidActive || mCompositeCustomActive) && !"none".equals(mNetMode)) {
                            writeFileText(SAVED_MODE_PATH, mNetMode);
                        }
                        applyCompositeGadgetLocked(specs, true, engine, usbSpeed, "none", "none", false, false);
                    } else {
                        // Auto-preserve whatever USB composite layers (NCM/RNDIS/ADB/MTP/HID) are already active
                        boolean explicitExtras = req.containsKey("net") || req.containsKey("adb")
                                || req.containsKey("mtp") || req.containsKey("hid_mode");
                        boolean curMtpActive = mMtpEnabled
                                || (!mCompositeCustomActive && !mVirtualDriveActive && !mHidActive
                                    && (getCurrentFunctionsSafe() & FUNC_MTP) != 0);
                        String wantNet = req.containsKey("net")
                                ? normalizeNetMode(JsonUtil.str(req, "net", "none"))
                                : getEffectiveNetModeLocked();
                        boolean wantAdb = req.containsKey("adb")
                                ? JsonUtil.bool(req, "adb", false)
                                : (mAdbEnabled || isAdbLinkedInConfig() || isAltDusbUsbAlways()
                                    || "exclusive_mode".equals(mAltDusbPausedReason));
                        boolean wantMtp = req.containsKey("mtp")
                                ? JsonUtil.bool(req, "mtp", false)
                                : curMtpActive;
                        String wantHid = req.containsKey("hid_mode")
                                ? normalizeHidMode(JsonUtil.str(req, "hid_mode", "none"))
                                : ((mHidActive && !"apple".equals(mHidMode)) ? mHidMode : "none");
                        if ("apple".equals(wantHid)) wantHid = "none";

                        boolean anyCombo = !"none".equals(wantNet) || wantAdb || wantMtp || !"none".equals(wantHid);
                        if (explicitExtras || anyCombo || mCompositeCustomActive) {
                            applyCompositeGadgetLocked(specs, true, engine, usbSpeed, wantHid, wantNet, wantAdb, wantMtp);
                        } else {
                            mountLunsInternal(specs, "pure", true, engine, usbSpeed, false);
                        }
                    }
                }
                Map<String, Object> res = buildStatusMap();
                res.put("ok", true);
                String modeLabel = describeDriveModeZh(specs.get(0).driveMode);
                String rwLabel = specs.get(0).ro ? "只读" : "读写";
                String spdLabel = "ss".equals(mUsbSpeed) ? "USB 3.0" : "USB 2.0 兼容";
                String engLabel = "ghostport_go".equals(mActiveEngine) ? "GhostPort Go" : "Kernel MSC";
                res.put("message", "已挂载 " + specs.size() + " 个驱动器 [" + modeLabel + " " + rwLabel + " · " + spdLabel + " · " + engLabel + "]");
                return res;
            }
            if ("POST".equals(method) && "/api/composite".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                synchronized (mUsbLock) {
                    List<LunSpec> luns = mVirtualDriveActive ? new ArrayList<>(mActiveLuns) : new ArrayList<>();
                    if (req.containsKey("storage") && !JsonUtil.bool(req, "storage", true)) {
                        luns = new ArrayList<>();
                    }
                    String wantNet = req.containsKey("net")
                            ? normalizeNetMode(JsonUtil.str(req, "net", "none"))
                            : getEffectiveNetModeLocked();
                    boolean wantAdb = req.containsKey("adb")
                            ? JsonUtil.bool(req, "adb", false)
                            : (mAdbEnabled || isAdbLinkedInConfig() || isAltDusbUsbAlways());
                    boolean wantMtp = req.containsKey("mtp")
                            ? JsonUtil.bool(req, "mtp", false)
                            : (mMtpEnabled || (!mCompositeCustomActive && !mVirtualDriveActive && !mHidActive && "mtp".equals(detectCurrentAndroidMode())));
                    String wantHid = req.containsKey("hid_mode")
                            ? normalizeHidMode(JsonUtil.str(req, "hid_mode", "none"))
                            : (mHidActive ? mHidMode : "none");
                    String wantSpeed = req.containsKey("usb_speed")
                            ? normalizeUsbSpeed(JsonUtil.str(req, "usb_speed", mUsbSpeed))
                            : mUsbSpeed;
                    if (luns.isEmpty() && "none".equals(wantHid) && "none".equals(wantNet) && !wantAdb && !wantMtp) {
                        writeFileText(SAVED_MODE_PATH, "charging");
                    }
                    // When AltDusB is providing ADB (stock adbd off), map GhostPort's ADB chip directly to
                    // AltDusB's USB mode ("always" when ON, "boot" when explicitly toggled OFF) and NEVER
                    // flip Settings.Global.ADB_ENABLED or launch stock adbd (which would pause AltDusB!).
                    // Note: turning ON runs before applyCompositeGadgetLocked so AltDusB is ready for Stage::Join;
                    // turning OFF is finalized inside applyCompositeGadgetLocked while UDC is already unbound.
                    if (req.containsKey("adb") && isAltDusbActiveForAdb() && !"apple".equals(wantHid)) {
                        mAltDusbPausedReason = "";
                        deletePathSilent(ALTDUSB_SUSPEND_REASON_PATH);
                        mAltDusbBounceCount = 0;
                        mAltDusbLastBounceMs = 0L;
                        if (wantAdb) {
                            mAltDusbExplicitOff = false;
                            if (!isAltDusbUsbAlways()) {
                                configureAltDusbUsbMode("always");
                            }
                        } else {
                            mAltDusbExplicitOff = true;
                        }
                    }
                    applyCompositeGadgetLocked(luns, mManagedByRpc, mRequestedEngine, wantSpeed, wantHid, wantNet, wantAdb, wantMtp);
                    if (req.containsKey("adb") && !wantAdb && isAltDusbActiveForAdb() && isAltDusbUsbAlways()) {
                        configureAltDusbUsbMode("boot");
                    }
                }
                Map<String, Object> res = buildStatusMap();
                res.put("ok", true);
                res.put("message", "已更新 USB 组合模式");
                return res;
            }
            if ("POST".equals(method) && "/api/unmount".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                int lun = JsonUtil.numInt(req, "lun", -1);
                unmountLunInternal(lun);
                Map<String, Object> res = buildStatusMap();
                res.put("ok", true);
                res.put("message", lun < 0 ? "已弹出所有虚拟驱动器" : ("已弹出 LUN " + lun));
                return res;
            }
            if ("GET".equals(method) && "/api/dirs".equals(path)) {
                Map<String, Object> res = buildDirsConfigMap();
                res.put("ok", true);
                return res;
            }
            if ("POST".equals(method) && "/api/dirs".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                Map<String, Object> res = updateDirsConfig(req);
                res.put("ok", true);
                return res;
            }
            if ("POST".equals(method) && "/api/dirs/browse".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                String browsePath = JsonUtil.str(req, "path", "/sdcard").trim();
                Map<String, Object> res = browseDirectory(browsePath);
                res.put("ok", true);
                return res;
            }
            if (("GET".equals(method) || "POST".equals(method)) && "/api/images/list".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                List<String> extraDirs = new ArrayList<>();
                Object dirsObj = req.get("dirs");
                if (dirsObj instanceof List) {
                    for (Object o : (List<?>) dirsObj) {
                        if (o != null) extraDirs.add(String.valueOf(o));
                    }
                }
                Map<String, Object> res = new LinkedHashMap<>();
                res.put("ok", true);
                res.put("images", scanDiskImages(extraDirs));
                synchronized (mDirsLock) {
                    res.put("dirs", new ArrayList<>(mImageDirs));
                    res.put("default_dir", mDefaultImageDir);
                    res.put("recursive", mScanRecursive);
                }
                return res;
            }
            if ("POST".equals(method) && "/api/images/create".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                String rawPath = JsonUtil.str(req, "path", "").trim();
                long sizeMb = JsonUtil.numLong(req, "size_mb", 64L);
                String fs = JsonUtil.str(req, "fs", "fat32").trim().toLowerCase(Locale.ROOT);
                String label = JsonUtil.str(req, "label", "GHOSTPORT").trim();
                Map<String, Object> created = createDiskImage(rawPath, sizeMb, fs, label);
                created.put("ok", true);
                return created;
            }
            if ("POST".equals(method) && "/api/images/delete".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                String rawPath = JsonUtil.str(req, "path", "").trim();
                deleteDiskImage(rawPath);
                Map<String, Object> res = new LinkedHashMap<>();
                res.put("ok", true);
                res.put("deleted", rawPath);
                return res;
            }
            if ("POST".equals(method) && "/api/ventoy/install".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                String source = JsonUtil.str(req, "source", "auto").trim();
                String ver = installVentoyPayload(source);
                Map<String, Object> res = buildStatusMap();
                res.put("ok", true);
                res.put("ventoy_version", ver);
                res.put("message", "Ventoy " + ver + " 核心安装完成");
                return res;
            }
            if ("POST".equals(method) && "/api/charge".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                boolean suspend = JsonUtil.bool(req, "suspend", false);
                setChargeSuspended(suspend);
                Map<String, Object> res = buildStatusMap();
                res.put("ok", true);
                res.put("message", suspend ? "Charging suspended" : "Charging enabled");
                return res;
            }
            if ("POST".equals(method) && "/api/role".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                String targetPower = JsonUtil.str(req, "power_role", "").trim().toLowerCase(Locale.ROOT);
                String targetRole = JsonUtil.str(req, "role", "").trim().toLowerCase(Locale.ROOT);
                if (targetRole.isEmpty() && targetPower.isEmpty()) {
                    targetRole = "device";
                }
                String msg;
                if (!targetPower.isEmpty()) {
                    boolean ok = setTypeCPowerRole(targetPower, "rpc_power_" + targetPower);
                    msg = ok ? ("Power role switched to " + targetPower) : ("Requested power role " + targetPower);
                } else if ("dual".equals(targetRole) || "auto".equals(targetRole) || "restore".equals(targetRole)) {
                    mManualTypeCRole = "auto";
                    restoreTypeCRoleDefaults();
                    msg = "USB role set to Auto (smart DRP guard)";
                } else if ("host".equals(targetRole) || "otg".equals(targetRole) || "host_source".equals(targetRole)) {
                    boolean wantSource = "host_source".equals(targetRole);
                    boolean ok = forceTypeCToHostRole("rpc_role_host", wantSource);
                    msg = ok ? "Switched to USB Host (Master) role" : "Requested USB Host role; awaiting peer handshake";
                } else if ("power_sink".equals(targetRole) || "power-sink".equals(targetRole)) {
                    boolean ok = setTypeCPowerRole("sink", "rpc_power_sink");
                    msg = ok ? "Power role switched to Sink (charging)" : "Requested Sink power role";
                } else if ("power_source".equals(targetRole) || "power-source".equals(targetRole)) {
                    boolean ok = setTypeCPowerRole("source", "rpc_power_source");
                    msg = ok ? "Power role switched to Source (supplying power)" : "Requested Source power role";
                } else if ("sink".equals(targetRole) || "lock".equals(targetRole)) {
                    mManualTypeCRole = "device";
                    mOtgHostYielded = false;
                    mAutoHostRecoveryExhausted = false;
                    mHostRecoveryAttempts = 0;
                    if (!shouldYieldTypeCHostToPeripheral()) {
                        lockTypeCPortTypeSinkHard("rpc_role_sink");
                    }
                    boolean ok = forceTypeCBackToDeviceRole("rpc_role_sink", true);
                    msg = ok ? "Locked USB role to Guest (Device)"
                            : (mOtgHostYielded ? "Skipped Device lock: passive OTG / USB storage peripheral attached"
                                    : "Locked USB role to Guest (Device); awaiting peer handshake");
                } else {
                    mManualTypeCRole = "device";
                    mOtgHostYielded = false;
                    mAutoHostRecoveryExhausted = false;
                    mHostRecoveryAttempts = 0;
                    boolean ok = forceTypeCBackToDeviceRole("rpc_role_device", true);
                    msg = ok ? "Switched to USB Guest (Device) role"
                            : (mOtgHostYielded ? "Skipped Device switch: passive OTG / USB storage peripheral attached"
                                    : "Requested USB Guest (Device) role; awaiting peer handshake");
                }
                Map<String, Object> res = buildStatusMap();
                res.put("ok", true);
                res.put("message", msg);
                return res;
            }
            if ("POST".equals(method) && "/api/popup".equals(path)) {
                launchUsbChooserActivity();
                Map<String, Object> res = new LinkedHashMap<>();
                res.put("ok", true);
                res.put("message", "Launched HyperOS USB options dialog");
                return res;
            }
            if ("POST".equals(method) && "/api/heal".equals(path)) {
                String action = recoverBrokenAndroidGadgetIfNeeded("rpc_heal");
                Map<String, Object> res = buildStatusMap();
                res.put("ok", true);
                res.put("message", action);
                return res;
            }
            if ("POST".equals(method) && "/api/hid/enable".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                boolean enable = JsonUtil.bool(req, "enable", true);
                String mode = normalizeHidMode(JsonUtil.str(req, "mode", "ptp"));
                boolean composite = JsonUtil.bool(req, "composite", false);
                setHidEnabledInternal(enable, mode, composite);
                Map<String, Object> res = buildStatusMap();
                res.put("ok", true);
                String msg;
                if (!enable) {
                    msg = "USB HID 已关闭";
                } else if ("apple".equals(mode)) {
                    msg = "Apple Magic Trackpad 2 + 键盘已启用";
                } else if ("ptp".equals(mode)) {
                    msg = "Windows 精确触控板 + 键盘已启用";
                } else {
                    msg = "USB 通用键鼠已启用";
                }
                res.put("message", msg);
                return res;
            }
            if ("POST".equals(method) && "/api/hid/key".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                String key = JsonUtil.str(req, "key", "");
                int holdMs = JsonUtil.numInt(req, "hold_ms", 0);
                List<String> mods = new ArrayList<>();
                Object mo = req.get("mods");
                if (mo instanceof List) {
                    for (Object o : (List<?>) mo) {
                        if (o != null) mods.add(String.valueOf(o));
                    }
                }
                mHid.sendKeyCombo(key, mods, holdMs);
                Map<String, Object> res = new LinkedHashMap<>();
                res.put("ok", true);
                res.put("key", key);
                return res;
            }
            if ("POST".equals(method) && "/api/hid/type".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                String text = JsonUtil.str(req, "text", "");
                int delayMs = JsonUtil.numInt(req, "delay_ms", 10);
                int count = mHid.typeText(text, delayMs);
                Map<String, Object> res = new LinkedHashMap<>();
                res.put("ok", true);
                res.put("typed", count);
                return res;
            }
            if ("POST".equals(method) && "/api/hid/mouse".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                int dx = JsonUtil.numInt(req, "dx", 0);
                int dy = JsonUtil.numInt(req, "dy", 0);
                int wheel = JsonUtil.numInt(req, "wheel", 0);
                int buttons = JsonUtil.numInt(req, "buttons", 0);
                String click = JsonUtil.str(req, "click", "none");
                if (mHidActive && ("ptp".equals(mHidMode) || "apple".equals(mHidMode))) {
                    sendMouseViaTouchEngine(dx, dy, wheel, buttons, click);
                } else {
                    mHid.sendMouse(dx, dy, wheel, buttons, click);
                }
                Map<String, Object> res = new LinkedHashMap<>();
                res.put("ok", true);
                return res;
            }
            if ("POST".equals(method) && "/api/hid/gesture_guard".equals(path)) {
                Map<String, Object> req = JsonUtil.parseObject(body);
                boolean block = JsonUtil.bool(req, "block", false);
                boolean guarded = setTouchpadGestureGuard(block);
                Map<String, Object> res = new LinkedHashMap<>();
                res.put("ok", true);
                res.put("guarded", guarded);
                res.put("xiaomi_supported", isXiaomiMiuiDevice());
                return res;
            }
            return errorMap("Unknown endpoint: " + method + " " + path, 404);
        } catch (IllegalArgumentException iae) {
            return errorMap(iae.getMessage(), 400);
        } catch (Throwable t) {
            log("dispatchRpc(" + method + " " + path + ") error: " + t);
            checkDeadSystem(t);
            return errorMap(t.getMessage() != null ? t.getMessage() : t.toString(), 500);
        }
    }

    private static Map<String, Object> errorMap(String msg, int status) {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("ok", false);
        m.put("error", msg);
        m.put("http_status", status);
        return m;
    }

    private static String errorJson(String msg) {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("ok", false);
        m.put("error", msg);
        return JsonUtil.stringify(m);
    }

    private static String readHttpLine(InputStream in) throws IOException {
        ByteArrayOutputStream baos = new ByteArrayOutputStream(128);
        int b;
        boolean any = false;
        while ((b = in.read()) != -1) {
            any = true;
            if (b == '\n') break;
            if (b != '\r') baos.write(b);
            if (baos.size() > 8192) break;
        }
        if (!any) return null;
        return new String(baos.toByteArray(), StandardCharsets.UTF_8);
    }

    private static void sendHttpJson(OutputStream out, int status, String json) throws IOException {
        byte[] body = json.getBytes(StandardCharsets.UTF_8);
        String reason = (status == 200) ? "OK" : (status == 403) ? "Forbidden" : (status == 404) ? "Not Found" : "Error";
        String hdr = "HTTP/1.1 " + status + " " + reason + "\r\n"
                + "Content-Type: application/json; charset=utf-8\r\n"
                + "Content-Length: " + body.length + "\r\n"
                + "Connection: close\r\n\r\n";
        out.write(hdr.getBytes(StandardCharsets.US_ASCII));
        out.write(body);
        out.flush();
    }

    // ==================== Passive FileObserver (Legacy Compat) & Receivers ====================

    private void setupLunObserver() {
        int mask = FileObserver.MODIFY | FileObserver.CLOSE_WRITE | FileObserver.ATTRIB | FileObserver.CREATE;
        mLunObserver = new FileObserver(LUN0_DIR, mask) {
            @Override
            public void onEvent(int event, String path) {
                if (mTransitioning || mManagedByRpc) return;
                if (path == null || "file".equals(path) || "cdrom".equals(path) || "ro".equals(path)) {
                    mMainHandler.removeCallbacks(mDebouncedLunCheck);
                    mMainHandler.postDelayed(mDebouncedLunCheck, 150L);
                }
            }
        };
        mLunObserver.startWatching();
    }

    private void evaluateExternalLunState() {
        synchronized (mUsbLock) {
            if (mTransitioning || mManagedByRpc) return;
            String img = readTrim(LUN0_DIR + "/file");
            if (!img.isEmpty()) {
                boolean cdrom = "1".equals(readTrim(LUN0_DIR + "/cdrom"));
                boolean ro = "1".equals(readTrim(LUN0_DIR + "/ro"));
                if (mVirtualDriveActive && mActiveLuns.size() == 1
                        && img.equals(mActiveLuns.get(0).kernelPath)
                        && cdrom == mActiveLuns.get(0).cdrom
                        && ro == mActiveLuns.get(0).ro
                        && !readTrim(GADGET_DIR + "/UDC").isEmpty()
                        && isMassStorageLinked()) {
                    return;
                }
                List<LunSpec> one = Collections.singletonList(new LunSpec(0, toDisplayPath(img), img, cdrom, ro));
                mountLunsInternal(one, "pure", false, "kernel", "hs", false);
            } else if (mVirtualDriveActive) {
                sleepQuiet(450L);
                String recheck = readTrim(LUN0_DIR + "/file");
                if (!recheck.isEmpty()) {
                    boolean cdrom = "1".equals(readTrim(LUN0_DIR + "/cdrom"));
                    boolean ro = "1".equals(readTrim(LUN0_DIR + "/ro"));
                    mountLunsInternal(Collections.singletonList(new LunSpec(0, toDisplayPath(recheck), recheck, cdrom, ro)), "pure", false, "kernel", "hs", false);
                } else {
                    exitVirtualDrivesInternal();
                }
            }
        }
    }

    private void registerSystemReceivers() {
        BroadcastReceiver receiver = new BroadcastReceiver() {
            @Override
            public void onReceive(Context context, Intent intent) {
                if (intent == null || intent.getAction() == null) return;
                String action = intent.getAction();
                if ("android.hardware.usb.action.USB_STATE".equals(action)) {
                    boolean connected = intent.getBooleanExtra("connected", false);
                    boolean configured = intent.getBooleanExtra("configured", false);
                    boolean prevConnected = mUsbConnected;
                    mUsbConnected = connected;
                    mUsbConfigured = configured;
                    if (!connected && prevConnected && !"none".equals(mDesiredNetOnReplug)) {
                        mNetReplugPending = true;
                    }
                    if (connected && configured) {
                        mPhysDisconnectTicks = 0;
                        if (mNetReplugPending && !"none".equals(mDesiredNetOnReplug) && !mTransitioning) {
                            mNetReplugPending = false;
                            mMainHandler.removeCallbacks(mReplugNetRecovery);
                            mMainHandler.postDelayed(mReplugNetRecovery, 450L);
                        }
                        maybeTriggerUsbPopup("USB_STATE");
                    }
                } else if ("android.intent.action.USER_PRESENT".equals(action)) {
                    if (mPendingPopupOnUnlock && !mVirtualDriveActive && !mHidActive && !mTransitioning
                            && mUsbConnected && mUsbConfigured) {
                        mPendingPopupOnUnlock = false;
                        mMainHandler.removeCallbacks(mDelayedPopupLaunch);
                        mMainHandler.postDelayed(mDelayedPopupLaunch, 250L);
                    }
                } else if ("android.intent.action.ACTION_POWER_DISCONNECTED".equals(action)
                        || "android.hardware.usb.action.USB_PORT_CHANGED".equals(action)) {
                    if (!isPhysicalDeviceCableConnected()) {
                        if (!"none".equals(mDesiredNetOnReplug)) {
                            mNetReplugPending = true;
                        }
                        if (!mVirtualDriveActive && !mHidActive && !mTransitioning) {
                            mPhysDisconnectTicks = Math.max(mPhysDisconnectTicks, 2);
                        }
                    }
                }
            }
        };

        IntentFilter filter = new IntentFilter();
        filter.addAction("android.hardware.usb.action.USB_STATE");
        filter.addAction("android.hardware.usb.action.USB_PORT_CHANGED");
        filter.addAction("android.intent.action.ACTION_POWER_DISCONNECTED");
        filter.addAction("android.intent.action.USER_PRESENT");
        try {
            Object userAll = UserHandle.class.getMethod("of", int.class).invoke(null, -1);
            Method m = Context.class.getMethod("registerReceiverAsUser",
                    BroadcastReceiver.class, UserHandle.class, IntentFilter.class,
                    String.class, Handler.class, int.class);
            m.invoke(mContext, receiver, userAll, filter, null, mMainHandler, Context.RECEIVER_EXPORTED);
        } catch (Throwable t) {
            log("registerReceiverAsUser fallback: " + t);
            mContext.registerReceiver(receiver, filter, Context.RECEIVER_EXPORTED);
        }
    }

    private void maybeTriggerUsbPopup(String reason) {
        if (mVirtualDriveActive || mHidActive || mCompositeCustomActive || !"none".equals(mNetMode) || mTransitioning) return;
        long now = SystemClock.elapsedRealtime();
        if (now < mSuppressPopupUntil) return;
        if (mDialogShownForSession) return;

        String dataRole = readTrim("/sys/class/typec/port0/data_role");
        if (!dataRole.isEmpty() && !dataRole.contains("[device]")) return;

        mDialogShownForSession = true;
        log("New PC USB connection configured (reason=" + reason + "); scheduling USB options dialog");
        mMainHandler.removeCallbacks(mDelayedPopupLaunch);
        if (isScreenUnlocked()) {
            mMainHandler.postDelayed(mDelayedPopupLaunch, 280L);
        } else {
            mPendingPopupOnUnlock = true;
            log("Screen locked/off; will show USB options dialog upon unlock");
        }
    }

    private void schedulePeriodicWatchdog() {
        Runnable tick = new Runnable() {
            @Override
            public void run() {
                try {
                    onWatchdogTick();
                } catch (Throwable t) {
                    log("Watchdog tick error: " + t);
                    checkDeadSystem(t);
                } finally {
                    mMainHandler.postDelayed(this, 350L);
                }
            }
        };
        mMainHandler.postDelayed(tick, 500L);
    }

    private void onWatchdogTick() {
        mWatchdogCounter++;

        // 0. Every ~3.5s verify system_server hasn't soft-restarted & keep App token synced
        if (mWatchdogCounter % 10 == 0) {
            int curSs = findSinglePidByName("system_server");
            if (mSystemServerPid > 0 && curSs > 0 && curSs != mSystemServerPid) {
                log("system_server PID changed (" + mSystemServerPid + " -> " + curSs + "); restarting daemon");
                System.exit(42);
            }
            syncAppTokenIfNeeded(false);
        }

        // 0b. Auto-restore Xiaomi 3-finger screenshot guard if App paused/crashed/killed without releasing
        if (mGestureGuardActive && SystemClock.elapsedRealtime() > mGestureGuardLeaseUntilMs) {
            if (mGestureGuardRestoring.compareAndSet(false, true)) {
                mWorker.execute(() -> {
                    try {
                        if (mGestureGuardActive && SystemClock.elapsedRealtime() > mGestureGuardLeaseUntilMs) {
                            restoreTouchpadGestureGuard("lease_expired");
                        }
                    } finally {
                        mGestureGuardRestoring.set(false);
                    }
                });
            }
        }

        String curUdc = readTrim(GADGET_DIR + "/UDC");

        // 1. Check external DriveDroid transitions or empty UDC self-heal
        if (!mTransitioning) {
            if (!mManagedByRpc) {
                String curImg = readTrim(LUN0_DIR + "/file");
                if (!curImg.isEmpty() && (!mVirtualDriveActive || curUdc.isEmpty() || !isMassStorageLinked())) {
                    mWorker.execute(this::evaluateExternalLunState);
                } else if (curImg.isEmpty() && mVirtualDriveActive) {
                    mWorker.execute(this::evaluateExternalLunState);
                }
            }

            // Reset per-attach OTG yield & retry cap once the USB-C partner physically disconnects
            if (!isTypeCPartnerConnected() && (mOtgHostYielded || mAutoHostRecoveryExhausted || mHostRecoveryAttempts > 0)) {
                mOtgHostYielded = false;
                mAutoHostRecoveryExhausted = false;
                mHostRecoveryAttempts = 0;
                mConsecutiveRecoveries = 0;
                mHostFlipTicks = 0;
            }

            // Track AltDusB Stage::Live 1s settle() window (UDC transiently empty while ffs.altdusb exists)
            boolean altDusbGrace = false;
            if (curUdc.isEmpty() && isAltDusbTransitioning()) {
                long tNow = SystemClock.elapsedRealtime();
                if (mAltDusbTransitionSinceMs == 0L) {
                    mAltDusbTransitionSinceMs = tNow;
                }
                altDusbGrace = (tNow - mAltDusbTransitionSinceMs) < ALTDUSB_TRANSITION_GRACE_MS;
            } else {
                mAltDusbTransitionSinceMs = 0L;
            }

            if ("host".equals(mManualTypeCRole)) {
                // User explicitly chose manual Host/OTG mode: never fight it or touch Gadget HAL!
                mHostFlipTicks = 0;
                mEmptyUdcTicks = 0;
            } else if (isGhostPortDeviceRoleWanted()) {
                // Active GhostPort peripheral mode (NCM / RNDIS / Virtual Drive / HID) OR manual Guest lock:
                // 1) Detect & recover from DRP Host-flip (classic iPadOS USB-C PD DR_Swap issue)
                //    strictly serialized (never piles up mWorker queue or races with /api/mount).
                //    CRITICAL: NEVER send UCSI resets to a passive non-PD OTG peripheral (USB flash drive,
                //    card reader, OTG adapter) or while any USB mass-storage device is attached — resetting
                //    USB-C mid-write corrupts exFAT/FAT32 filesystems!
                long now = SystemClock.elapsedRealtime();
                String kState = readTrim("/sys/class/android_usb/android0/state");
                if ("CONFIGURED".equals(kState) && !curUdc.isEmpty() && !isTypeCFlippedToHost()) {
                    mConsecutiveRecoveries = 0;
                    mHostRecoveryAttempts = 0;
                    mAutoHostRecoveryExhausted = false;
                }
                long cooldownMs = (mConsecutiveRecoveries >= 3) ? 15000L : 4500L;
                if (isTypeCFlippedToHost()) {
                    if (shouldYieldTypeCHostToPeripheral()) {
                        mHostFlipTicks = 0;
                        if (!mOtgHostYielded && mHostRecoveryRunning.compareAndSet(false, true)) {
                            mWorker.execute(() -> {
                                try {
                                    yieldTypeCHostToPeripheral("watchdog_otg_peripheral");
                                } finally {
                                    mHostRecoveryRunning.set(false);
                                }
                            });
                        }
                    } else if (mAutoHostRecoveryExhausted) {
                        mHostFlipTicks = 0;
                    } else {
                        mHostFlipTicks++;
                        if (mHostFlipTicks >= 2 && !mHostRecoveryRunning.get()
                                && (now - mLastHostRecoveryAt) > cooldownMs) {
                            mHostFlipTicks = 0;
                            mLastHostRecoveryAt = now;
                            if (mHostRecoveryRunning.compareAndSet(false, true)) {
                                mWorker.execute(() -> {
                                    try {
                                        forceTypeCBackToDeviceRole("watchdog_ipad_host_flip", false);
                                    } finally {
                                        mLastHostRecoveryAt = SystemClock.elapsedRealtime();
                                        mHostRecoveryRunning.set(false);
                                    }
                                });
                            }
                        }
                    }
                } else {
                    mHostFlipTicks = 0;
                    mOtgHostYielded = false;
                    mAutoHostRecoveryExhausted = false;
                    String dataRole = readTrim("/sys/class/typec/port0/data_role");
                    boolean isDeviceRole = dataRole.isEmpty() || dataRole.contains("[device]");
                    boolean netDead = !"none".equals(mNetMode) && (mFfsNetProc == null || !mFfsNetProc.isAlive());
                    if (altDusbGrace && !mHostFlipPendingGadgetRestore && !netDead) {
                        mEmptyUdcTicks = 0;
                    } else if (isDeviceRole && !mHostRecoveryRunning.get()
                            && (mHostFlipPendingGadgetRestore || curUdc.isEmpty() || netDead)) {
                        mEmptyUdcTicks++;
                        if ((mHostFlipPendingGadgetRestore || mEmptyUdcTicks >= 4)
                                && (now - mLastSelfHealAt) > cooldownMs) {
                            mEmptyUdcTicks = 0;
                            mLastSelfHealAt = now;
                            mHostFlipPendingGadgetRestore = false;
                            if (mHostRecoveryRunning.compareAndSet(false, true)) {
                                mWorker.execute(() -> {
                                    try {
                                        mConsecutiveRecoveries++;
                                        recoverActiveGhostPortAfterRoleRestore();
                                    } finally {
                                        mLastSelfHealAt = SystemClock.elapsedRealtime();
                                        mHostRecoveryRunning.set(false);
                                    }
                                });
                            }
                        }
                    } else {
                        mEmptyUdcTicks = 0;
                    }
                }
            } else if (!mVirtualDriveActive && !mHidActive && !mCompositeCustomActive) {
                if (curUdc.isEmpty() && !altDusbGrace && !isTypeCFlippedToHost() && isUdcPeripheralReadyNow()) {
                    mEmptyUdcTicks++;
                    long now = SystemClock.elapsedRealtime();
                    if (mEmptyUdcTicks >= 4 && (now - mLastSelfHealAt) > 8000L) {
                        mEmptyUdcTicks = 0;
                        mLastSelfHealAt = now;
                        mWorker.execute(() -> recoverBrokenAndroidGadgetIfNeeded("watchdog_empty_udc"));
                    }
                } else {
                    mEmptyUdcTicks = 0;
                }
            }
        }

        // Clear Xiaomi MCA SDP current boost immediately if USB VBUS goes offline (e.g. cable unplugged)
        if (mMcaCurrentBoosted && !"1".equals(readTrim("/sys/class/power_supply/usb/online"))) {
            clearMcaMaxUsbCurrent();
        }

        // 1.5 AltDusB disconnect-storm circuit breaker & cable-unplug auto-resume.
        // AltDusB v0.4.1 tears down UDC after 1s/10s when a connected PC fails/skips ADB auth,
        // and its waiting loop can exit immediately after UDC rebind while state != configured,
        // causing rapid reconnect loops. Pausing AltDusB for the rest of the current cable session
        // after repeated bounces protects GhostPort while auto-restoring usb=always on replug.
        if (!mTransitioning) {
            boolean cablePresent = isPhysicalDeviceCableConnected()
                    || "1".equals(readTrim("/sys/class/power_supply/usb/online"));
            if (!cablePresent && !isTypeCFlippedToHost()) {
                mAltDusbCableOffTicks++;
                if (mAltDusbCableOffTicks == 4) {
                    mAltDusbBounceCount = 0;
                    mAltDusbLastBounceMs = 0L;
                    mLastAltDusbPresent = false;
                    mAltDusbOrphanDirTicks = 0;
                    if ("plug_session_storm".equals(mAltDusbPausedReason)) {
                        mWorker.execute(() -> restoreAltDusbIfPausedByGhostPort("physical_usb_disconnect"));
                    }
                }
            } else {
                mAltDusbCableOffTicks = 0;
                if (!isTypeCFlippedToHost()) {
                    boolean altLinkedNow = isAltDusbLinkedInConfig();
                    boolean altDirExists = new File(ALTDUSB_FUNC_DIR).isDirectory();
                    boolean altPresentNow = altLinkedNow || altDirExists;
                    long nowTick = SystemClock.elapsedRealtime();

                    // Auto-clean orphaned ffs.altdusb dir (not linked & no live usb-session for >6s)
                    if (altDirExists && !altLinkedNow && !curUdc.isEmpty()) {
                        mAltDusbOrphanDirTicks++;
                        if (mAltDusbOrphanDirTicks >= 12) {
                            mAltDusbOrphanDirTicks = 0;
                            mWorker.execute(() -> {
                                synchronized (mUsbLock) {
                                    if (!mTransitioning) {
                                        cleanupOrphanAltDusbFuncDirLocked();
                                    }
                                }
                            });
                        }
                    } else {
                        mAltDusbOrphanDirTicks = 0;
                    }

                    if (mLastAltDusbPresent && !altPresentNow && nowTick >= mAltDusbIgnoreBounceUntilMs) {
                        if (mAltDusbLastBounceMs > 0L && (nowTick - mAltDusbLastBounceMs) > ALTDUSB_BOUNCE_WINDOW_MS) {
                            mAltDusbBounceCount = 0;
                        }
                        mAltDusbBounceCount++;
                        mAltDusbLastBounceMs = nowTick;
                        log("AltDusB USB interface released while cable remained attached (bounce #"
                                + mAltDusbBounceCount + "/" + ALTDUSB_BOUNCE_LIMIT + ")");
                        if (mAltDusbBounceCount >= ALTDUSB_BOUNCE_LIMIT && mAltDusbPausedReason.isEmpty()) {
                            mAltDusbBounceCount = 0;
                            mAltDusbPausedReason = "plug_session_storm";
                            writeFileText(ALTDUSB_SUSPEND_REASON_PATH, "plug_session_storm");
                            mAltDusbIgnoreBounceUntilMs = nowTick + 5000L;
                            log("AltDusB USB bounced " + ALTDUSB_BOUNCE_LIMIT
                                    + "x on same cable (unpaired host or no active adb client); pausing AltDusB USB "
                                    + "for this plug session to stop disconnect storm (auto-resumes on replug or ADB toggle)");
                            mWorker.execute(() -> {
                                if (isAltDusbActiveForAdb() && isAltDusbUsbAlways()) {
                                    configureAltDusbUsbMode("boot");
                                }
                            });
                        }
                    }
                    mLastAltDusbPresent = altPresentNow;
                }
            }
        }

        // 2. Track physical cable disconnect to reset popup latch cleanly
        if (!mVirtualDriveActive && !mHidActive && !mCompositeCustomActive && !mTransitioning && SystemClock.elapsedRealtime() >= mSuppressPopupUntil) {
            if (!isPhysicalDeviceCableConnected()) {
                mPhysDisconnectTicks++;
                if (mPhysDisconnectTicks >= 4 && (mDialogShownForSession || mPendingPopupOnUnlock)) {
                    log("Physical USB cable disconnected; resetting USB dialog session latch");
                    mDialogShownForSession = false;
                    mPendingPopupOnUnlock = false;
                    mUsbConnected = false;
                    mUsbConfigured = false;
                }
            } else {
                mPhysDisconnectTicks = 0;
                if (!mDialogShownForSession) {
                    String kState = readTrim("/sys/class/android_usb/android0/state");
                    if ("CONFIGURED".equals(kState) && !curUdc.isEmpty()) {
                        mUsbConnected = true;
                        mUsbConfigured = true;
                        maybeTriggerUsbPopup("sysfs_configured");
                    }
                }
            }
        }
    }

    // ==================== Multi-LUN Virtual Drive Controller ====================

    private static String describeDriveModeZh(String mode) {
        if ("ventoy".equals(mode)) return "虚拟 Ventoy 启动盘";
        if ("dir_exfat".equals(mode)) return "文件夹虚拟 exFAT";
        if ("dir_fat32".equals(mode)) return "文件夹虚拟 FAT32";
        if ("fat32".equals(mode)) return "虚拟 FAT32 启动盘";
        if ("dvd".equals(mode)) return "DVD-ROM 光驱";
        return "USB 磁盘";
    }

    private String resolveRequestedDriveMode(Map<String, Object> req, String rawPath) {
        String explicit = JsonUtil.str(req, "drive_mode", "").trim().toLowerCase(Locale.ROOT);
        if (!explicit.isEmpty() && !"auto".equals(explicit)) {
            return normalizeDriveMode(explicit, false);
        }
        if (req.containsKey("cdrom")) {
            return JsonUtil.bool(req, "cdrom", false) ? "dvd" : "hdd";
        }
        // Smart auto-detection: directory -> Zero-Copy Virtual exFAT;
        // pure optical ISO (no MBR) -> Zero-Copy Virtual FAT32 USB-HDD;
        // Hybrid ISO (with MBR) or raw disk image -> USB-HDD.
        if (rawPath != null && !rawPath.isEmpty()) {
            File f = new File(toKernelPath(rawPath));
            if (f.isDirectory()) {
                return "dir_exfat";
            }
            if (f.isFile()) {
                boolean[] sig = probeImageSignature(f);
                boolean hasMbr = sig[0];
                boolean isOptical = sig[1];
                if (isOptical && !hasMbr) return "fat32";
                return "hdd";
            }
        }
        return rawPath != null && rawPath.toLowerCase(Locale.ROOT).endsWith(".iso") ? "fat32" : "hdd";
    }

    private LunSpec validateLunSpec(int lun, String rawPath, String driveMode, boolean ro) {
        if (lun < 0 || lun >= MAX_LUNS) {
            throw new IllegalArgumentException("LUN index must be 0.." + (MAX_LUNS - 1));
        }
        if (rawPath == null || rawPath.isEmpty()) {
            throw new IllegalArgumentException("Image or folder path is empty");
        }
        String kernelPath = toKernelPath(rawPath);
        File f = new File(kernelPath);
        String canonical;
        try {
            canonical = f.getCanonicalPath();
        } catch (IOException e) {
            throw new IllegalArgumentException("Invalid path: " + rawPath);
        }
        String normMode = normalizeDriveMode(driveMode, false);
        if (isDirectoryDriveMode(normMode)) {
            if (!isAllowedImageDir(canonical)) {
                throw new IllegalArgumentException("Folder outside allowed storage directories: " + rawPath);
            }
            if (!f.exists() || !f.isDirectory()) {
                throw new IllegalArgumentException("Folder not found: " + rawPath);
            }
            if ("ventoy".equals(normMode) && !isVentoyPayloadReady()) {
                throw new IllegalArgumentException("Ventoy 引导核心未安装，请先下载官方 Ventoy 或导入本地压缩包");
            }
            return new LunSpec(lun, toDisplayPath(canonical), canonical, normMode, ro);
        }
        if (!isAllowedImagePath(canonical)) {
            throw new IllegalArgumentException("Path outside allowed storage directories: " + rawPath);
        }
        if (!f.exists() || !f.isFile()) {
            throw new IllegalArgumentException("Image file not found: " + rawPath);
        }
        if (f.length() < 512L) {
            throw new IllegalArgumentException("Image file too small (< 512 bytes): " + rawPath);
        }
        boolean effRo = "dvd".equals(normMode) || ro;
        return new LunSpec(lun, toDisplayPath(canonical), canonical, normMode, effRo);
    }

    private boolean shouldUseGoEngine(List<LunSpec> specs, String requestedEngine) {
        boolean binReady = new File(ENGINE_BIN).canExecute();
        boolean needsGo = false;
        for (LunSpec sp : specs) {
            if ("fat32".equals(sp.driveMode) || isDirectoryDriveMode(sp.driveMode)) {
                needsGo = true;
                break;
            }
        }
        if ("kernel".equals(requestedEngine)) {
            if (needsGo) {
                throw new IllegalArgumentException("虚拟 FAT32 / exFAT 文件夹与虚拟 Ventoy 模式必须使用 GhostPort Go 引擎，无法降级到内核 mass_storage");
            }
            return false;
        }
        if ("ghostport_go".equals(requestedEngine) || "go_v5".equals(requestedEngine) || "ffs_dvd".equals(requestedEngine) || needsGo) {
            if (!binReady) {
                throw new IllegalStateException("GhostPort Go 引擎二进制缺失或无执行权限: " + ENGINE_BIN);
            }
            return true;
        }
        // Unified Default ("auto"): ALWAYS route ALL virtual drives (fat32, dir_fat32, dir_exfat, ventoy, dvd, hdd)
        // through our Go userspace FunctionFS engine whenever present, guaranteeing ancient BIOS
        // hardening rules and avoiding kernel f_mass_storage bugs.
        return binReady;
    }

    private static String extractConciseEngineError(String rawLog) {
        if (rawLog == null || rawLog.trim().isEmpty()) return "未知错误";
        String[] lines = rawLog.trim().split("\n");
        String last = lines[lines.length - 1].trim();
        for (int i = lines.length - 1; i >= 0; i--) {
            String l = lines[i].trim();
            if (l.contains("FATAL:") || l.contains("ERROR:")) {
                last = l;
                break;
            }
        }
        if (last.contains("4 GiB FAT32 limit") || last.contains("exceeds 4 GiB")) {
            return "包含大于 4 GB 的单个文件（超出 FAT32 上限），请改用「虚拟 exFAT」或「DVD-ROM 光驱」模式";
        }
        if (last.contains("neither UDF") || last.contains("ISO9660")) {
            return "无法解析为 UDF/ISO9660 光盘文件系统，请改选「USB 磁盘」模式挂载";
        }
        if (last.contains("Ventoy")) {
            int fatalIdx = last.indexOf("FATAL:");
            return fatalIdx >= 0 ? last.substring(fatalIdx + 6).trim() : last;
        }
        int fatalIdx = last.indexOf("FATAL:");
        if (fatalIdx >= 0) {
            return last.substring(fatalIdx + 6).trim();
        }
        return last;
    }

    private static boolean isPathMounted(String mountPoint) {
        String mounts = readTrim("/proc/mounts");
        for (String line : mounts.split("\n")) {
            String[] cols = line.split(" ");
            if (cols.length >= 2 && mountPoint.equals(cols[1])) {
                return true;
            }
        }
        return false;
    }

    private static boolean isInGlobalMountNamespace() {
        try {
            Path selfNs = Files.readSymbolicLink(Paths.get("/proc/self/ns/mnt"));
            Path initNs = Files.readSymbolicLink(Paths.get("/proc/1/ns/mnt"));
            return selfNs.equals(initNs);
        } catch (Throwable ignored) {
            return true;
        }
    }

    private void ensureFunctionFsMounted(String fsName, String mntDirPath, String funcDirPath, String engineRole) throws IOException {
        File funcDir = new File(funcDirPath);
        if (!funcDir.isDirectory() && !funcDir.mkdirs()) {
            throw new IOException("Failed to mkdir " + funcDirPath);
        }
        File mntDir = new File(mntDirPath);
        if (!mntDir.isDirectory() && !mntDir.mkdirs()) {
            throw new IOException("Failed to mkdir " + mntDirPath);
        }
        if (isPathMounted(mntDirPath) && new File(mntDirPath, "ep0").exists()) {
            return;
        }
        CmdRes mr = runCmd(5000L, "/system/bin/mount", "-t", "functionfs", fsName, mntDirPath);
        if (mr.code == 0 && new File(mntDirPath, "ep0").exists()) {
            return;
        }
        // Recover cleanly from stale FunctionFS mount or EBUSY across mount namespaces
        log("mount functionfs " + fsName + " failed (" + mr.out + "); attempting recovery (globalNs=" + isInGlobalMountNamespace() + ")");
        for (int pid : findEnginePidsByRole(engineRole)) {
            execQuiet("/system/bin/kill", "-9", String.valueOf(pid));
        }
        execQuiet("/system/bin/umount", mntDirPath);
        execQuiet("/system/bin/umount", "-l", mntDirPath);
        if (!isInGlobalMountNamespace() && new File("/system/bin/nsenter").canExecute()) {
            execQuiet("/system/bin/nsenter", "-t", "1", "-m", "--", "/system/bin/umount", mntDirPath);
            execQuiet("/system/bin/nsenter", "-t", "1", "-m", "--", "/system/bin/umount", "-l", mntDirPath);
        }
        sleepQuiet(80L);
        if (isPathMounted(mntDirPath) && new File(mntDirPath, "ep0").exists()) {
            return;
        }
        CmdRes mr2 = runCmd(5000L, "/system/bin/mount", "-t", "functionfs", fsName, mntDirPath);
        if (mr2.code != 0 || !new File(mntDirPath, "ep0").exists()) {
            throw new IOException("mount functionfs " + fsName + " failed: " + (mr2.out.isEmpty() ? mr.out : mr2.out));
        }
    }

    private void startFfsStorageEngine(List<LunSpec> specs) {
        stopFfsStorageEngine(false);
        try {
            ensureFunctionFsMounted("ghostport", FFS_STORAGE_MNT_DIR, FFS_STORAGE_FUNC_DIR, "storage");
            deletePathSilent(STORAGE_READY_PATH);

            List<String> cmd = new ArrayList<>();
            cmd.add(ENGINE_BIN);
            cmd.add("--ffs");
            cmd.add(FFS_STORAGE_MNT_DIR);
            cmd.add("--ready-file");
            cmd.add(STORAGE_READY_PATH);
            cmd.add("--ventoy-dir");
            cmd.add(VENTOY_DIR);
            for (LunSpec sp : specs) {
                String mode;
                if ("fat32".equals(sp.driveMode)) mode = "fat32";
                else if ("dir_fat32".equals(sp.driveMode)) mode = "dir_fat32";
                else if ("dir_exfat".equals(sp.driveMode)) mode = "dir_exfat";
                else if ("ventoy".equals(sp.driveMode)) mode = "ventoy";
                else if ("dvd".equals(sp.driveMode)) mode = "dvd";
                else mode = "disk";
                String rw = sp.ro ? "ro" : "rw";
                cmd.add("--lun");
                cmd.add(sp.lun + ":" + mode + ":" + rw + ":" + sp.kernelPath);
            }

            File logFile = new File(STORAGE_LOG_PATH);
            ProcessBuilder pb = new ProcessBuilder(cmd);
            // CRITICAL: Disable Go 1.14+ async preemption (SIGURG) as defense-in-depth alongside
            // ghostport-engine's built-in per-syscall rt_sigprocmask SIGURG guard.
            pb.environment().put("GODEBUG", "asyncpreemptoff=1");
            pb.redirectErrorStream(true);
            pb.redirectOutput(logFile);
            mFfsStorageProc = pb.start();

            long deadline = SystemClock.elapsedRealtime() + 15000L;
            while (SystemClock.elapsedRealtime() < deadline) {
                if (new File(STORAGE_READY_PATH).exists()) {
                    log("ghostport-engine storage ready (LUNs=" + specs.size() + ")");
                    return;
                }
                if (!mFfsStorageProc.isAlive()) {
                    String errOut = readTrim(STORAGE_LOG_PATH);
                    throw new IOException(extractConciseEngineError(errOut));
                }
                sleepQuiet(15L);
            }
            String errOut = readTrim(STORAGE_LOG_PATH);
            stopFfsStorageEngine(false);
            throw new IOException("GhostPort 存储引擎启动超时: " + extractConciseEngineError(errOut));
        } catch (IOException e) {
            throw new RuntimeException(e.getMessage(), e);
        }
    }

    private void stopFfsStorageEngine(boolean unmountFs) {
        stopFfsStorageEngine(unmountFs, false);
    }

    private void stopFfsStorageEngine(boolean unmountFs, boolean forceProcScan) {
        try {
            if (!forceProcScan && mFfsStorageProc == null && !mVirtualDriveActive && !isFfsStorageLinked()) {
                if (unmountFs && new File(FFS_STORAGE_MNT_DIR, "ep0").exists()) {
                    execQuiet("/system/bin/umount", FFS_STORAGE_MNT_DIR);
                    if (new File(FFS_STORAGE_MNT_DIR, "ep0").exists()) {
                        execQuiet("/system/bin/umount", "-l", FFS_STORAGE_MNT_DIR);
                    }
                }
                return;
            }
            boolean reapedOwned = false;
            if (mFfsStorageProc != null) {
                mFfsStorageProc.destroy();
                try {
                    // Allow up to 4s for writable Virtual FAT32/exFAT final sync flush before force kill
                    if (!mFfsStorageProc.waitFor(4000L, TimeUnit.MILLISECONDS)) {
                        mFfsStorageProc.destroyForcibly();
                        mFfsStorageProc.waitFor(500L, TimeUnit.MILLISECONDS);
                    }
                    reapedOwned = !mFfsStorageProc.isAlive();
                } catch (InterruptedException ie) {
                    Thread.currentThread().interrupt();
                }
                mFfsStorageProc = null;
            }
            if (forceProcScan || !reapedOwned) {
                List<Integer> pids = findEnginePidsByRole("storage");
                if (!pids.isEmpty()) {
                    for (int pid : pids) {
                        if (!sendPosixSignal(pid, "SIGTERM")) {
                            execQuiet("/system/bin/kill", "-TERM", String.valueOf(pid));
                        }
                    }
                    long dl = SystemClock.elapsedRealtime() + 250L;
                    while (SystemClock.elapsedRealtime() < dl && anyPidAlive(pids)) {
                        sleepQuiet(20L);
                    }
                    if (anyPidAlive(pids)) {
                        for (int pid : findEnginePidsByRole("storage")) {
                            execQuiet("/system/bin/kill", "-9", String.valueOf(pid));
                        }
                    }
                }
            }
            deletePathSilent(STORAGE_READY_PATH);
            if (unmountFs && new File(FFS_STORAGE_MNT_DIR, "ep0").exists()) {
                execQuiet("/system/bin/umount", FFS_STORAGE_MNT_DIR);
                if (new File(FFS_STORAGE_MNT_DIR, "ep0").exists()) {
                    execQuiet("/system/bin/umount", "-l", FFS_STORAGE_MNT_DIR);
                }
            }
        } catch (Throwable t) {
            log("stopFfsStorageEngine note: " + t);
        }
    }

    private void startFfsHidEngine(String hidMode) {
        stopFfsHidEngine(false);
        try {
            if (!new File(ENGINE_BIN).canExecute()) {
                throw new IOException("GhostPort 引擎二进制缺失或无执行权限: " + ENGINE_BIN);
            }
            ensureFunctionFsMounted("gphid", FFS_HID_MNT_DIR, FFS_HID_FUNC_DIR, "hid");
            deletePathSilent(HID_READY_PATH);

            List<String> cmd = new ArrayList<>();
            cmd.add(ENGINE_BIN);
            cmd.add("--hid-mode");
            cmd.add(hidMode);
            cmd.add("--ffs");
            cmd.add(FFS_HID_MNT_DIR);
            cmd.add("--ready-file");
            cmd.add(HID_READY_PATH);
            cmd.add("--stream-port");
            cmd.add(String.valueOf(HID_TOUCH_STREAM_PORT));
            cmd.add("--token-file");
            cmd.add(ROOT_TOKEN_PATH);

            File logFile = new File(HID_LOG_PATH);
            ProcessBuilder pb = new ProcessBuilder(cmd);
            // CRITICAL: Disable Go async preemption (SIGURG) so FunctionFS EP0/EP1 I/O is never aborted mid-packet!
            pb.environment().put("GODEBUG", "asyncpreemptoff=1");
            pb.redirectErrorStream(true);
            pb.redirectOutput(logFile);
            mFfsHidProc = pb.start();

            long deadline = SystemClock.elapsedRealtime() + 3500L;
            while (SystemClock.elapsedRealtime() < deadline) {
                if (new File(HID_READY_PATH).exists()) {
                    log("ghostport-engine HID ready (mode=" + hidMode + ", port=" + HID_TOUCH_STREAM_PORT + ")");
                    return;
                }
                if (!mFfsHidProc.isAlive()) {
                    String errOut = readTrim(HID_LOG_PATH);
                    throw new IOException(extractConciseEngineError(errOut));
                }
                sleepQuiet(15L);
            }
            String errOut = readTrim(HID_LOG_PATH);
            stopFfsHidEngine(false);
            throw new IOException("GhostPort HID 引擎启动超时: " + extractConciseEngineError(errOut));
        } catch (IOException e) {
            throw new RuntimeException(e.getMessage(), e);
        }
    }

    private void stopFfsHidEngine(boolean unmountFs) {
        stopFfsHidEngine(unmountFs, false);
    }

    private void stopFfsHidEngine(boolean unmountFs, boolean forceProcScan) {
        try {
            if (!forceProcScan && mFfsHidProc == null && !mHidActive && !isFfsHidLinked()) {
                if (unmountFs && new File(FFS_HID_MNT_DIR, "ep0").exists()) {
                    execQuiet("/system/bin/umount", FFS_HID_MNT_DIR);
                    if (new File(FFS_HID_MNT_DIR, "ep0").exists()) {
                        execQuiet("/system/bin/umount", "-l", FFS_HID_MNT_DIR);
                    }
                }
                return;
            }
            boolean reapedOwned = false;
            if (mFfsHidProc != null) {
                mFfsHidProc.destroy();
                try {
                    if (!mFfsHidProc.waitFor(700L, TimeUnit.MILLISECONDS)) {
                        mFfsHidProc.destroyForcibly();
                        mFfsHidProc.waitFor(300L, TimeUnit.MILLISECONDS);
                    }
                    reapedOwned = !mFfsHidProc.isAlive();
                } catch (InterruptedException ie) {
                    Thread.currentThread().interrupt();
                }
                mFfsHidProc = null;
            }
            if (forceProcScan || !reapedOwned) {
                List<Integer> pids = findEnginePidsByRole("hid");
                if (!pids.isEmpty()) {
                    for (int pid : pids) {
                        if (!sendPosixSignal(pid, "SIGTERM")) {
                            execQuiet("/system/bin/kill", "-TERM", String.valueOf(pid));
                        }
                    }
                    long dl = SystemClock.elapsedRealtime() + 250L;
                    while (SystemClock.elapsedRealtime() < dl && anyPidAlive(pids)) {
                        sleepQuiet(20L);
                    }
                    if (anyPidAlive(pids)) {
                        for (int pid : findEnginePidsByRole("hid")) {
                            execQuiet("/system/bin/kill", "-9", String.valueOf(pid));
                        }
                    }
                }
            }
            deletePathSilent(HID_READY_PATH);
            if (unmountFs && new File(FFS_HID_MNT_DIR, "ep0").exists()) {
                execQuiet("/system/bin/umount", FFS_HID_MNT_DIR);
                if (new File(FFS_HID_MNT_DIR, "ep0").exists()) {
                    execQuiet("/system/bin/umount", "-l", FFS_HID_MNT_DIR);
                }
            }
        } catch (Throwable t) {
            log("stopFfsHidEngine note: " + t);
        }
    }

    // ==================== Self-Owned High-Performance USB Network Engine (NCM + RNDIS) ====================

    private String[] prepareKernelNcmBackend() {
        try {
            File gpNcm = new File(GP_NCM_FUNC_DIR);
            String funcDir = null;
            if (gpNcm.isDirectory() || gpNcm.mkdir()) {
                funcDir = GP_NCM_FUNC_DIR;
            } else {
                ensureNcmFunctionReady();
                if (new File(NCM_FUNC_DIR).isDirectory()) {
                    funcDir = NCM_FUNC_DIR;
                }
            }
            if (funcDir == null) return null;

            String ifname = readTrim(funcDir + "/ifname");
            if (ifname.contains("%")) {
                if (Files.exists(Paths.get("/sys/class/net/ncm%d")) && !Files.exists(Paths.get("/sys/class/net/ncm0"))) {
                    execQuiet("/system/bin/ip", "link", "set", "dev", "ncm%d", "down");
                    execQuiet("/system/bin/ip", "link", "set", "dev", "ncm%d", "name", "ncm0");
                }
                ifname = Files.exists(Paths.get("/sys/class/net/ncm0")) ? "ncm0" : "ncm%d";
            }
            if (ifname.isEmpty() || ifname.contains("(") || ifname.contains(" ")) ifname = "usb0";
            writeSilent(funcDir + "/os_desc/interface.ncm/compatible_id", "WINNCM");
            writeSilent(funcDir + "/qmult", "16");
            return new String[]{funcDir, ifname};
        } catch (Throwable t) {
            log("prepareKernelNcmBackend note: " + t);
            return null;
        }
    }

    private String[] prepareKernelRndisBackend() {
        try {
            // ONLY probe standard upstream Linux f_rndis (rndis.gp0) — NEVER touch Qualcomm IPA gsi.rndis!
            File gpRndis = new File(GP_RNDIS_FUNC_DIR);
            if (!gpRndis.isDirectory() && !gpRndis.mkdir()) {
                return null;
            }
            String ifname = readTrim(GP_RNDIS_FUNC_DIR + "/ifname");
            if (ifname.isEmpty() || ifname.contains("%") || ifname.contains("(") || ifname.contains(" ")) {
                ifname = "usb0";
            }
            writeSilent(GP_RNDIS_FUNC_DIR + "/os_desc/interface.rndis/compatible_id", "RNDIS");
            writeSilent(GP_RNDIS_FUNC_DIR + "/os_desc/interface.rndis/sub_compatible_id", "5162001");
            writeSilent(GP_RNDIS_FUNC_DIR + "/qmult", "16");
            return new String[]{GP_RNDIS_FUNC_DIR, ifname};
        } catch (Throwable t) {
            log("prepareKernelRndisBackend note: " + t);
            return null;
        }
    }

    private String startSelfNetEngine(String netMode) {
        stopSelfNetEngine(false, false);
        try {
            if (!new File(ENGINE_BIN).canExecute()) {
                throw new IOException("GhostPort 引擎二进制缺失或无执行权限: " + ENGINE_BIN);
            }

            String engineMode;
            String funcDir;
            String ifaceName;

            if ("ncm".equals(netMode)) {
                String[] kernelNcm = prepareKernelNcmBackend();
                if (kernelNcm != null) {
                    engineMode = "kernel";
                    funcDir = kernelNcm[0];
                    ifaceName = kernelNcm[1];
                } else {
                    engineMode = "ffs-ncm";
                    funcDir = FFS_NET_FUNC_DIR;
                    ifaceName = "gpnet0";
                }
            } else {
                String[] kernelRndis = prepareKernelRndisBackend();
                if (kernelRndis != null) {
                    engineMode = "kernel";
                    funcDir = kernelRndis[0];
                    ifaceName = kernelRndis[1];
                } else {
                    engineMode = "ffs-rndis";
                    funcDir = FFS_NET_FUNC_DIR;
                    ifaceName = "gpnet0";
                }
            }

            if (engineMode.startsWith("ffs-")) {
                ensureFunctionFsMounted("gpnet", FFS_NET_MNT_DIR, FFS_NET_FUNC_DIR, "net");
            }

            deletePathSilent(NET_READY_PATH);
            deletePathSilent(NET_STATUS_PATH);

            List<String> cmd = new ArrayList<>();
            cmd.add(ENGINE_BIN);
            cmd.add("--net-mode");
            cmd.add(engineMode);
            cmd.add("--net-proto");
            cmd.add(netMode);
            cmd.add("--ffs");
            cmd.add(FFS_NET_MNT_DIR);
            if ("kernel".equals(engineMode)) {
                cmd.add("--net-func-dir");
                cmd.add(funcDir);
            }
            cmd.add("--net-iface");
            cmd.add(ifaceName);
            cmd.add("--net-gateway");
            cmd.add(GP_NET_GATEWAY);
            cmd.add("--net-client");
            cmd.add(GP_NET_CLIENT);
            cmd.add("--net-follow-vpn=" + mNetFollowVpn);
            cmd.add("--ready-file");
            cmd.add(NET_READY_PATH);
            cmd.add("--net-status-file");
            cmd.add(NET_STATUS_PATH);

            File logFile = new File(NET_LOG_PATH);
            ProcessBuilder pb = new ProcessBuilder(cmd);
            pb.environment().put("GODEBUG", "asyncpreemptoff=1");
            pb.redirectErrorStream(true);
            pb.redirectOutput(logFile);
            mFfsNetProc = pb.start();

            long deadline = SystemClock.elapsedRealtime() + 4500L;
            while (SystemClock.elapsedRealtime() < deadline) {
                if (new File(NET_READY_PATH).exists()) {
                    mNetBackend = engineMode.startsWith("ffs-") ? engineMode.replace('-', '_') : ("kernel_" + netMode);
                    mNetFuncDir = funcDir;
                    sActiveNetMode = netMode;
                    Map<String, Object> st = readNetStatusFile();
                    String liveIf = JsonUtil.str(st, "iface", "");
                    mNetIface = liveIf.isEmpty() ? ifaceName : liveIf;
                    log("ghostport-engine NET ready (proto=" + netMode + ", backend=" + mNetBackend
                            + ", func=" + funcDir + ", iface=" + mNetIface
                            + ", gw=" + GP_NET_GATEWAY + ", vpn=" + JsonUtil.bool(st, "via_vpn", false)
                            + ", upstream=" + JsonUtil.str(st, "upstream", "") + ")");
                    return funcDir;
                }
                if (!mFfsNetProc.isAlive()) {
                    String errOut = readTrim(NET_LOG_PATH);
                    throw new IOException(extractConciseEngineError(errOut));
                }
                sleepQuiet(15L);
            }
            String errOut = readTrim(NET_LOG_PATH);
            stopSelfNetEngine(false, false);
            throw new IOException("GhostPort 网络引擎启动超时: " + extractConciseEngineError(errOut));
        } catch (IOException e) {
            throw new RuntimeException(e.getMessage(), e);
        }
    }

    private void stopSelfNetEngine(boolean unmountFs, boolean forceProcScan) {
        try {
            if (!forceProcScan && mFfsNetProc == null && "none".equals(mNetBackend) && !isFfsNetLinked()) {
                if (unmountFs && new File(FFS_NET_MNT_DIR, "ep0").exists()) {
                    execQuiet("/system/bin/umount", FFS_NET_MNT_DIR);
                    if (new File(FFS_NET_MNT_DIR, "ep0").exists()) {
                        execQuiet("/system/bin/umount", "-l", FFS_NET_MNT_DIR);
                    }
                }
                if (unmountFs) {
                    destroyUnusedKernelNetFunctionsLocked();
                }
                return;
            }
            boolean reapedOwned = false;
            if (mFfsNetProc != null) {
                mFfsNetProc.destroy();
                try {
                    if (!mFfsNetProc.waitFor(1200L, TimeUnit.MILLISECONDS)) {
                        mFfsNetProc.destroyForcibly();
                        mFfsNetProc.waitFor(300L, TimeUnit.MILLISECONDS);
                    }
                    reapedOwned = !mFfsNetProc.isAlive();
                } catch (InterruptedException ie) {
                    Thread.currentThread().interrupt();
                }
                mFfsNetProc = null;
            }
            if (forceProcScan || !reapedOwned) {
                List<Integer> pids = findEnginePidsByRole("net");
                if (!pids.isEmpty()) {
                    for (int pid : pids) {
                        if (!sendPosixSignal(pid, "SIGTERM")) {
                            execQuiet("/system/bin/kill", "-TERM", String.valueOf(pid));
                        }
                    }
                    long dl = SystemClock.elapsedRealtime() + 400L;
                    while (SystemClock.elapsedRealtime() < dl && anyPidAlive(pids)) {
                        sleepQuiet(20L);
                    }
                    if (anyPidAlive(pids)) {
                        for (int pid : findEnginePidsByRole("net")) {
                            execQuiet("/system/bin/kill", "-9", String.valueOf(pid));
                        }
                    }
                }
            }
            deletePathSilent(NET_READY_PATH);
            deletePathSilent(NET_STATUS_PATH);
            mNetBackend = "none";
            mNetFuncDir = "";
            mNetIface = "";
            sActiveNetMode = "none";
            if (unmountFs && new File(FFS_NET_MNT_DIR, "ep0").exists()) {
                execQuiet("/system/bin/umount", FFS_NET_MNT_DIR);
                if (new File(FFS_NET_MNT_DIR, "ep0").exists()) {
                    execQuiet("/system/bin/umount", "-l", FFS_NET_MNT_DIR);
                }
            }
            if (unmountFs) {
                destroyUnusedKernelNetFunctionsLocked();
            }
        } catch (Throwable t) {
            log("stopSelfNetEngine note: " + t);
        }
    }

    /**
     * CRITICAL Linux 6.12 CVE-2026-43421 Mitigation (u_ether / f_ncm / f_rndis):
     * On unpatched GKI 6.12 kernels (lacking gether_detach_gadget), leaving ncm.gp0 or rndis.gp0
     * allocated after unlinking keeps its net_device (usb0) registered with dev.parent pinned to
     * the old usb_gadget->dev. When dwc3-msm later enters Host mode (destroying gadget.0),
     * dev_name(usb0->dev.parent) becomes NULL and the very next netlink RTM_GETLINK
     * (rtnl_fill_ifinfo -> IFLA_PARENT_DEV_NAME -> strlen(NULL)) causes an immediate Kernel Panic!
     * Removing unused ncm.gp0 / rndis.gp0 via rmdir invokes ncm_free_inst -> unregister_netdev()
     * immediately, completely eliminating the dangling net_device.
     */
    private void destroyUnusedKernelNetFunctionsLocked() {
        try {
            List<String> linked = listConfigFunctionTargets();
            destroyKernelNetFuncIfUnlinked(GP_NCM_FUNC_DIR, "ncm.gp0", linked);
            destroyKernelNetFuncIfUnlinked(GP_RNDIS_FUNC_DIR, "rndis.gp0", linked);
        } catch (Throwable t) {
            log("destroyUnusedKernelNetFunctionsLocked note: " + t);
        }
    }

    private void destroyKernelNetFuncIfUnlinked(String funcDirPath, String token, List<String> linked) {
        File dir = new File(funcDirPath);
        if (!dir.isDirectory()) return;
        for (String t : linked) {
            if (t.contains(token)) return;
        }
        String ifname = readTrim(funcDirPath + "/ifname");
        if (!ifname.isEmpty() && !ifname.contains("%") && new File("/sys/class/net/" + ifname).exists()) {
            execQuiet("/system/bin/ip", "link", "set", "dev", ifname, "down");
        }
        boolean deleted = dir.delete();
        if (!deleted && dir.isDirectory()) {
            execQuiet("/system/bin/rmdir", funcDirPath);
            deleted = !dir.isDirectory();
        }
        if (deleted) {
            log("Destroyed unused kernel net function " + token + " (unregistered " + (ifname.isEmpty() ? "netdev" : ifname) + "; CVE-2026-43421 guard)");
        }
    }

    private Map<String, Object> readNetStatusFile() {
        String raw = readTrim(NET_STATUS_PATH);
        if (raw.isEmpty()) return Collections.emptyMap();
        try {
            return JsonUtil.parseObject(raw);
        } catch (Throwable ignored) {
            return Collections.emptyMap();
        }
    }

    private void mountLunsInternal(List<LunSpec> specs, String strategy, boolean managedByRpc,
                                   String requestedEngine, String usbSpeed, boolean preserveHid) {
        synchronized (mUsbLock) {
            mTransitioning = true;
            mSuppressPopupUntil = SystemClock.elapsedRealtime() + 8000L;
            try {
                String ctrl = getUsbController();
                boolean composite = "composite".equals(strategy);
                String normSpeed = normalizeUsbSpeed(usbSpeed);
                boolean useGoEngine = shouldUseGoEngine(specs, requestedEngine);

                // OptiPlex 390 / ancient BIOS Rule #1:
                // Pure boot mode MUST be strict Interface 0 ONLY (bNumInterfaces=1) unless the user
                // explicitly stacks HID via setHidEnabledInternal(preserveHid=true) or uses composite mode.
                // Also Apple Magic Trackpad 2 (05AC:0265) can never coexist with virtual drives.
                boolean keepHid;
                if ((!composite && !preserveHid) || "apple".equals(mHidMode)) {
                    if (mHidActive) {
                        log("Detaching active HID (mode=" + mHidMode + ") for clean virtual drive mount");
                        mHid.closeAllStreams();
                        mHidActive = false;
                        mHidMode = "none";
                        mHidComposite = false;
                    }
                    keepHid = false;
                } else {
                    keepHid = mHidActive;
                }

                String stackedHidMode = keepHid ? normalizeHidMode(mHidMode) : "none";
                if (keepHid) {
                    mHid.closeAllStreams();
                    if ("ptp".equals(stackedHidMode)) {
                        mHid.ensureKbdFunctionConfigured();
                    } else {
                        mHid.ensureFunctionsConfigured();
                    }
                }

                if (!mVirtualDriveActive && !mHidActive && !mCompositeCustomActive) {
                    String prevMode = detectCurrentAndroidMode();
                    writeFileText(SAVED_MODE_PATH, prevMode);
                    saveOriginalSerialIfNeeded();
                    log("Mounting " + specs.size() + " LUN(s) [strategy=" + strategy
                            + ", speed=" + normSpeed
                            + ", engine=" + (useGoEngine ? "ghostport_go" : "kernel_msc")
                            + "]; saved pre-mount mode=" + prevMode);
                    if (!composite) {
                        parkAndroidUsbAtZero(prevMode);
                    }
                    if ("host".equals(mManualTypeCRole)) mManualTypeCRole = "auto";
                    ensureDeviceRoleBeforeUdcBind("mount_luns_pre");
                    freezeGadgetHal();
                } else {
                    if ("host".equals(mManualTypeCRole)) mManualTypeCRole = "auto";
                    ensureDeviceRoleBeforeUdcBind("mount_luns_update");
                    log("Updating virtual drives: " + specs.size() + " LUN(s) [strategy=" + strategy
                            + ", speed=" + normSpeed
                            + ", engine=" + (useGoEngine ? "ghostport_go" : "kernel_msc")
                            + ", keepHid=" + keepHid + ", hidMode=" + stackedHidMode + "]");
                    freezeGadgetHal();
                }

                // 1. Stop any active FunctionFS engines BEFORE writing UDC=none to avoid kernel
                //    functionfs_unbind() deadlock while ep1/ep2 are still held open.
                boolean adbWasBound = composite && !isUdcEmpty() && isNativeAdbLinkedInConfig();
                long adbEp1InoBefore = adbWasBound ? getFileInode("/dev/usb-ffs/adb/ep1") : -1L;
                stopFfsStorageEngine(false);
                stopFfsHidEngine(false);
                if (!composite) {
                    stopSelfNetEngine(false, false);
                }
                unbindUdcAndSettle();
                releaseAltDusbLinkAndWaitLocked();
                if (!composite && isAltDusbActiveForAdb() && isAltDusbUsbAlways()) {
                    pauseAltDusbForReasonLocked("exclusive_mode");
                }

                if (!composite) {
                    // Pure UEFI/BIOS/Windows Bootable Mode (zero os_desc, zero MTP/ADB)
                    writeSilent(OS_DESC_DIR + "/use", "0");
                    deletePathSilent(OS_DESC_LINK);
                    clearConfigFunctionLinks();
                    stopSelfNetEngine(true, false);
                } else {
                    // Composite Coexistence Mode: keep existing MTP/native ADB, remove stale storage & HID links
                    // (AltDusB link was cleanly released above and will re-join automatically after UDC bind)
                    removeStorageLinksOnly();
                    removeHidLinksOnly();
                    if (listConfigFunctionTargets().isEmpty()) {
                        if (new File(GADGET_DIR + "/functions/ffs.mtp").isDirectory()) {
                            Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function0"),
                                    Paths.get(GADGET_DIR + "/functions/ffs.mtp"));
                        }
                        restoreStockDescriptorsOnly();
                    }
                }

                // 2. Clean both storage engines & update HID engine cleanly while UDC=none and unlinked
                stopFfsStorageEngine(!useGoEngine);
                clearAllLuns();
                if (keepHid && "ptp".equals(stackedHidMode)) {
                    startFfsHidEngine("ptp");
                } else {
                    stopFfsHidEngine(true);
                }

                String storageFuncTarget;
                if (useGoEngine) {
                    // Unified GhostPort Go FunctionFS Storage Engine (FAT32 / DVD-ROM / USB-HDD)
                    startFfsStorageEngine(specs);
                    storageFuncTarget = FFS_STORAGE_FUNC_DIR;
                    for (LunSpec sp : specs) {
                        File lf = new File(sp.kernelPath);
                        log("Configured ghostport_go lun." + sp.lun + " -> " + sp.kernelPath
                                + " (mode=" + sp.driveMode + ", ro=" + sp.ro
                                + (lf.isDirectory() ? ", dir)" : (", bytes=" + lf.length() + ")")));
                    }
                } else {
                    // Explicit Kernel f_mass_storage fallback
                    int maxLun = 0;
                    for (LunSpec sp : specs) {
                        if (sp.lun > maxLun) maxLun = sp.lun;
                    }
                    for (int i = 0; i <= maxLun; i++) {
                        File lunDir = new File(MSC_FUNC_DIR, "lun." + i);
                        if (!lunDir.exists()) lunDir.mkdirs();
                    }
                    for (int i = MAX_LUNS - 1; i > maxLun; i--) {
                        deleteDirSilent(new File(MSC_FUNC_DIR, "lun." + i));
                    }

                    writeSilent(MSC_FUNC_DIR + "/stall", "0");
                    for (LunSpec sp : specs) {
                        String ld = MSC_FUNC_DIR + "/lun." + sp.lun;
                        writeSilent(ld + "/removable", "1");
                        writeSilent(ld + "/nofua", "1");
                        writeSilent(ld + "/cdrom", sp.cdrom ? "1" : "0");
                        writeSilent(ld + "/ro", sp.ro ? "1" : "0");
                        writeSilent(ld + "/inquiry_string", String.format(Locale.ROOT, "%-8s%-16s%-4s",
                                "GhostPrt", sp.cdrom ? "GhostPort CD" : "GhostPort USB", "0100"));
                        writeFileStrict(ld + "/file", sp.kernelPath);
                        log("Configured kernel_msc lun." + sp.lun + " -> " + sp.kernelPath
                                + " (mode=" + sp.driveMode + ", ro=" + sp.ro + ")");
                    }
                    storageFuncTarget = MSC_FUNC_DIR;
                }

                if (!composite) {
                    // OptiPlex 390 / ancient BIOS Rule #2:
                    // Default to clean USB 2.0 High-Speed (bcdUSB=0x0200, MaxPower=200mA);
                    // only advertise SuperSpeed when explicitly requested ("ss").
                    boolean superSpeed = "ss".equals(normSpeed);
                    String primaryMode = specs.get(0).driveMode;
                    String productStr = keepHid
                            ? ("ptp".equals(stackedHidMode) ? "GhostPort Boot+PTP" : "GhostPort Boot+HID")
                            : ("ventoy".equals(primaryMode) ? "GhostPort Ventoy"
                            : ("dir_exfat".equals(primaryMode) ? "GhostPort exFAT"
                            : ("dir_fat32".equals(primaryMode) ? "GhostPort FAT32"
                            : ("fat32".equals(primaryMode) ? "GhostPort Boot"
                            : ("dvd".equals(primaryMode) ? "GhostPort DVD-ROM" : "GhostPort Disk")))));
                    String pidStr = keepHid
                            ? ("ptp".equals(stackedHidMode) ? "0xa4ae" : "0xa4ac")
                            : "0xa4a5";
                    String cfgStr = keepHid
                            ? ("ptp".equals(stackedHidMode) ? "msc_ptp" : "msc_hid")
                            : "ghostport";
                    writeSilent(GADGET_DIR + "/max_speed", superSpeed ? "super-speed-plus" : "high-speed");
                    writeSilent(GADGET_DIR + "/bcdUSB", superSpeed ? "0x0210" : "0x0200");
                    writeSilent(GADGET_DIR + "/bcdDevice", "0x0100");
                    writeSilent(GADGET_DIR + "/bDeviceClass", "0x00");
                    writeSilent(GADGET_DIR + "/bDeviceSubClass", "0x00");
                    writeSilent(GADGET_DIR + "/bDeviceProtocol", "0x00");
                    writeSilent(GADGET_DIR + "/idVendor", "0x0525");
                    writeSilent(GADGET_DIR + "/idProduct", pidStr);
                    // Request full USB bus power (900mA for SuperSpeed, 500mA for High-Speed) with Bus-Powered (0x80)
                    // so PC hosts & Qualcomm USB PHY negotiate maximum standard USB current instead of throttling to 100mA.
                    writeSilent(CONFIG_DIR + "/MaxPower", superSpeed ? "900" : "500");
                    writeSilent(CONFIG_DIR + "/bmAttributes", "0x80");
                    lockTypeCDevicePreference();
                    writeSilent(CONFIG_DIR + "/strings/0x409/configuration", cfgStr);
                    writeSilent(GADGET_DIR + "/strings/0x409/manufacturer", "GhostPort");
                    writeSilent(GADGET_DIR + "/strings/0x409/product", productStr);
                    writeSilent(GADGET_DIR + "/strings/0x409/serialnumber", buildBotSerial());
                    Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function0"), Paths.get(storageFuncTarget));
                    if (keepHid) {
                        if ("ptp".equals(stackedHidMode)) {
                            Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function1"), Paths.get(FFS_HID_FUNC_DIR));
                            Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function2"), Paths.get(HidController.HID_KBD_DIR));
                        } else {
                            Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function1"), Paths.get(HidController.HID_KBD_DIR));
                            Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function2"), Paths.get(HidController.HID_MOUSE_DIR));
                        }
                    }
                } else {
                    String slot = findFreeConfigSlot();
                    Files.createSymbolicLink(Paths.get(CONFIG_DIR, slot), Paths.get(storageFuncTarget));
                    if (keepHid) {
                        if ("ptp".equals(stackedHidMode)) {
                            Files.createSymbolicLink(Paths.get(CONFIG_DIR, findFreeConfigSlot()), Paths.get(FFS_HID_FUNC_DIR));
                            Files.createSymbolicLink(Paths.get(CONFIG_DIR, findFreeConfigSlot()), Paths.get(HidController.HID_KBD_DIR));
                        } else {
                            Files.createSymbolicLink(Paths.get(CONFIG_DIR, findFreeConfigSlot()), Paths.get(HidController.HID_KBD_DIR));
                            Files.createSymbolicLink(Paths.get(CONFIG_DIR, findFreeConfigSlot()), Paths.get(HidController.HID_MOUSE_DIR));
                        }
                    }
                }

                if (adbWasBound && isNativeAdbLinkedInConfig()) {
                    waitForAdbFfsCycle(adbEp1InoBefore, 350L);
                }
                if (composite && !isNativeAdbLinkedInConfig() && isAltDusbActiveForAdb() && isAltDusbUsbAlways()
                        && isUdcEmpty() && !listConfigFunctionTargets().isEmpty()) {
                    waitForAltDusbStageJoinLocked(ALTDUSB_STAGE_JOIN_WAIT_MS);
                }
                bindUdcWithRetry(ctrl, 600L);
                mAltDusbIgnoreBounceUntilMs = SystemClock.elapsedRealtime() + 5000L;

                mActiveLuns = new ArrayList<>(specs);
                mMountStrategy = strategy;
                mUsbSpeed = normSpeed;
                mRequestedEngine = requestedEngine;
                mActiveEngine = useGoEngine ? "ghostport_go" : "kernel_msc";
                mManagedByRpc = managedByRpc;
                mVirtualDriveActive = true;
                if (!composite) {
                    mNetMode = "none";
                    sActiveNetMode = "none";
                    mNetBackend = "none";
                    mNetFuncDir = "";
                    mNetIface = "";
                    mDesiredNetOnReplug = "none";
                    mNetReplugPending = false;
                    mCompositeCustomActive = false;
                    mAdbEnabled = false;
                    mMtpEnabled = false;
                }
                log("Virtual drives active on UDC=" + readTrim(GADGET_DIR + "/UDC")
                        + " (strategy=" + strategy + ", speed=" + mUsbSpeed + ", engine=" + mActiveEngine
                        + ", hidMode=" + (keepHid ? stackedHidMode : "none") + ", count=" + specs.size() + ")");
                scheduleMcaMaxUsbCurrent("ss".equals(normSpeed));
            } catch (Throwable t) {
                log("mountLunsInternal error: " + t);
                stopFfsStorageEngine(true);
                if (!mHidActive) {
                    stopFfsHidEngine(true);
                }
                throw new RuntimeException(t.getMessage() != null ? t.getMessage() : "Mount failed: " + t, t);
            } finally {
                mTransitioning = false;
                mSuppressPopupUntil = SystemClock.elapsedRealtime() + 3000L;
            }
        }
    }

    // ==================== Unified Multi-Mode USB Composite Matrix ====================

    private String getEffectiveNetModeLocked() {
        if (mCompositeCustomActive && !"none".equals(mNetMode)) return mNetMode;
        if (isNcmLinkedInConfig()) return "ncm";
        if (isRndisLinkedInConfig()) return "rndis";
        if (!mVirtualDriveActive && !mHidActive && !mCompositeCustomActive) {
            String cur = detectCurrentAndroidMode();
            if ("ncm".equals(cur) || "rndis".equals(cur)) return cur;
        }
        return "none";
    }

    private void ensureAdbReadyLocked() {
        if (isNativeAdbReady()) return;
        // AltDusB compatibility: when AltDusB is installed & enabled, NEVER flip Settings.Global.ADB_ENABLED
        // or start stock adbd (either immediately forces AltDusB into paused_native and kills its ADB!).
        // Instead ensure AltDusB's USB mode is "always" so it joins GhostPort's gadget cleanly via ffs.altdusb.
        if (isAltDusbEnabled()) {
            if (!isAltDusbUsbAlways()) {
                if (configureAltDusbUsbMode("always")) {
                    log("AltDusB active: switched usb mode -> always (skipping native adbd)");
                }
            } else {
                log("AltDusB active (usb=always); skipping native adbd startup");
            }
            return;
        }
        // CRITICAL: Never toggle Settings.Global.ADB_ENABLED while vendor.usbgadget-hal is SIGSTOPped,
        // otherwise UsbDeviceManager queues stalled HAL calls and hits 3.0s timeout rollback!
        resumeGadgetHal();
        waitHalResumed(200L);
        boolean toggledSetting = false;
        try {
            int prev = 0;
            try {
                prev = Settings.Global.getInt(mContext.getContentResolver(), Settings.Global.ADB_ENABLED, 0);
            } catch (Throwable ignored) {
            }
            if (prev == 0) {
                mStartedAdbdByUs = true;
                toggledSetting = true;
                try {
                    Settings.Global.putInt(mContext.getContentResolver(), Settings.Global.ADB_ENABLED, 1);
                } catch (Throwable t) {
                    execQuiet("/system/bin/settings", "put", "global", "adb_enabled", "1");
                }
            }
            execQuiet("/system/bin/start", "adbd");
        } catch (Throwable t) {
            log("ensureAdbReadyLocked note: " + t);
        }
        long deadline = SystemClock.elapsedRealtime() + 2800L;
        while (SystemClock.elapsedRealtime() < deadline) {
            if (isNativeAdbReady()) {
                log("adbd ready (/dev/usb-ffs/adb/ep1 present)");
                if (toggledSetting) {
                    // Wait briefly for unfrozen HAL to finish UsbDeviceManager's ADB_ENABLED=1 transaction
                    long halDl = SystemClock.elapsedRealtime() + 900L;
                    while (SystemClock.elapsedRealtime() < halDl && (!isNativeAdbLinkedInConfig() || isUdcEmpty())) {
                        sleepQuiet(20L);
                    }
                }
                return;
            }
            sleepQuiet(25L);
        }
        throw new IllegalStateException("无法启动 ADB 服务（/dev/usb-ffs/adb/ep1 未就绪），请确认系统允许开启 USB 调试");
    }

    private void restoreAdbSettingIfStartedByUs() {
        if (!mStartedAdbdByUs) return;
        mStartedAdbdByUs = false;
        // Ensure HAL is unfrozen so UsbDeviceManager's ADB_ENABLED=0 update never times out!
        resumeGadgetHal();
        waitHalResumed(200L);
        try {
            Settings.Global.putInt(mContext.getContentResolver(), Settings.Global.ADB_ENABLED, 0);
        } catch (Throwable t) {
            execQuiet("/system/bin/settings", "put", "global", "adb_enabled", "0");
        }
        // Wait briefly for adbd shutdown & UsbDeviceManager callback to settle before HAL rebind
        long deadline = SystemClock.elapsedRealtime() + 800L;
        while (SystemClock.elapsedRealtime() < deadline && (!findPidsByName("adbd").isEmpty() || isNativeAdbLinkedInConfig())) {
            sleepQuiet(25L);
        }
        sleepQuiet(50L);
    }

    private void ensureMtpReadyLocked() {
        if (new File("/dev/usb-ffs/mtp/ep1").exists()) return;
        // Kick stock Android MTP briefly so MtpService opens /dev/usb-ffs/mtp/ep0..ep3
        resumeGadgetHal();
        waitHalResumed(200L);
        applyAndroidFunctionsWithFallback(FUNC_MTP);
        long deadline = SystemClock.elapsedRealtime() + 2000L;
        while (SystemClock.elapsedRealtime() < deadline) {
            if (new File("/dev/usb-ffs/mtp/ep1").exists()) return;
            sleepQuiet(25L);
        }
        if (!new File("/dev/usb-ffs/mtp/ep1").exists()) {
            throw new IllegalStateException("MTP 服务未就绪（/dev/usb-ffs/mtp/ep1 缺失）");
        }
    }

    private void recoverTetheringAfterReplug() {
        synchronized (mUsbLock) {
            String wantNet = mDesiredNetOnReplug;
            if (mTransitioning || "none".equals(wantNet) || !mUsbConnected || !mUsbConfigured) return;
            if (mFfsNetProc != null && mFfsNetProc.isAlive() && wantNet.equals(mNetMode)) {
                return;
            }
            long now = SystemClock.elapsedRealtime();
            if (now - mLastNetRecoveryAt < 4000L) return;
            mLastNetRecoveryAt = now;
            log("USB replug detected with desired net=" + wantNet + " engine inactive; restarting self-owned net engine");
            try {
                applyCompositeGadgetLockedInternal(
                        mVirtualDriveActive ? new ArrayList<>(mActiveLuns) : Collections.emptyList(),
                        mManagedByRpc, mRequestedEngine, mUsbSpeed,
                        mHidActive ? mHidMode : "none", wantNet,
                        mAdbEnabled || isAdbLinkedInConfig(), mMtpEnabled, false);
            } catch (Throwable t) {
                log("recoverTetheringAfterReplug error: " + t);
            }
        }
    }

    /**
     * Unified single-source-of-truth multi-mode USB Gadget composer.
     * Supports arbitrary combinations of:
     *   - Storage (Ventoy RO/RW, Virtual exFAT RO/RW, Virtual FAT32 RO/RW, ISO FAT32/DVD/HDD)
     *   - USB Network (NCM driverless Ethernet or RNDIS USB Tethering)
     *   - ADB Debugging (ffs.adb)
     *   - MTP File Transfer (ffs.mtp)
     *   - Precision HID (Win PTP + Keyboard, Universal Mouse + Keyboard, or standalone Apple Magic Trackpad 2)
     */
    private void applyCompositeGadgetLocked(
            List<LunSpec> rawLuns,
            boolean managedByRpc,
            String requestedEngine,
            String rawUsbSpeed,
            String rawHidMode,
            String rawNetMode,
            boolean adbOn,
            boolean mtpOn
    ) {
        applyCompositeGadgetLockedInternal(rawLuns, managedByRpc, requestedEngine, rawUsbSpeed,
                rawHidMode, rawNetMode, adbOn, mtpOn, true);
    }

    private void applyCompositeGadgetLockedInternal(
            List<LunSpec> rawLuns,
            boolean managedByRpc,
            String requestedEngine,
            String rawUsbSpeed,
            String rawHidMode,
            String rawNetMode,
            boolean adbOn,
            boolean mtpOn,
            boolean allowTetherRecovery
    ) {
        synchronized (mUsbLock) {
            List<LunSpec> specs = (rawLuns != null) ? new ArrayList<>(rawLuns) : new ArrayList<>();
            boolean hasStorage = !specs.isEmpty();
            String hidMode = (rawHidMode == null || rawHidMode.trim().isEmpty() || "none".equalsIgnoreCase(rawHidMode))
                    ? "none" : normalizeHidMode(rawHidMode);
            String netMode = normalizeNetMode(rawNetMode);
            String normSpeed = normalizeUsbSpeed(rawUsbSpeed);

            // Apple Magic Trackpad 2 (05AC:0265) MUST be standalone so macOS AppleMultitouchDevice binds cleanly
            if ("apple".equals(hidMode)) {
                specs.clear();
                hasStorage = false;
                netMode = "none";
                adbOn = false;
                mtpOn = false;
            }

            boolean hasHid = !"none".equals(hidMode);
            boolean hasNet = !"none".equals(netMode);
            if (!hasStorage && !hasHid && !hasNet && !adbOn && !mtpOn) {
                mDesiredNetOnReplug = "none";
                mNetReplugPending = false;
                exitVirtualDrivesInternal();
                return;
            }

            // Native Android fast-paths ONLY for non-network modes (charging+adb, mtp+adb).
            // RNDIS and NCM ALWAYS run through our self-owned engine (kernel ncm.gp0/rndis.gp0 or ffs.gpnet)
            // so we NEVER depend on Android TetheringManager, IpServer, DhcpServer, or Qualcomm gsi.rndis!
            if (!hasStorage && !hasHid && !hasNet) {
                if (mtpOn && (adbOn || !isNativeAdbReady())) {
                    if (adbOn && !isAdbReady()) ensureAdbReadyLocked();
                    mDesiredNetOnReplug = "none";
                    mNetReplugPending = false;
                    switchAndroidModeDirect("mtp");
                    return;
                }
                if (!mtpOn && adbOn) {
                    if (!isAdbReady()) ensureAdbReadyLocked();
                    mDesiredNetOnReplug = "none";
                    mNetReplugPending = false;
                    switchAndroidModeDirect("charging");
                    return;
                }
            }

            boolean useGoEngine = hasStorage && shouldUseGoEngine(specs, requestedEngine);

            mTransitioning = true;
            mSuppressPopupUntil = SystemClock.elapsedRealtime() + 8000L;
            try {
                String ctrl = getUsbController();
                boolean alreadyOwned = mVirtualDriveActive || mHidActive || mCompositeCustomActive;
                if (!alreadyOwned) {
                    String prevMode = detectCurrentAndroidMode();
                    writeFileText(SAVED_MODE_PATH, prevMode);
                    saveOriginalSerialIfNeeded();
                }

                // 1. Only touch Android framework if we need to prep MTP/ADB or cleanly turn off
                //    any previously active stock Android tethering (so gsi.rndis/IpServer won't clash).
                long curUsbFuncs = getCurrentFunctionsSafe();
                boolean selfNetRunning = mFfsNetProc != null && mFfsNetProc.isAlive();
                boolean needStopLegacyTether = !selfNetRunning
                        && ((curUsbFuncs & (FUNC_NCM | FUNC_RNDIS)) != 0 || isStockSystemTetherLinked());
                boolean needMtpPrep = mtpOn && !new File("/dev/usb-ffs/mtp/ep1").exists();
                if (adbOn && isAltDusbActiveForAdb()) {
                    if ("exclusive_mode".equals(mAltDusbPausedReason)
                            || (allowTetherRecovery && "plug_session_storm".equals(mAltDusbPausedReason))) {
                        restoreAltDusbIfPausedByGhostPort("composite_adb_on");
                    }
                }
                boolean useAltDusb = adbOn && isAltDusbActiveForAdb();
                boolean needAdbStart = adbOn && !isNativeAdbReady() && !isAltDusbUsbAlways();
                boolean needAdbRestore = !adbOn && mStartedAdbdByUs;

                if (needStopLegacyTether || needMtpPrep || needAdbStart || needAdbRestore) {
                    mHid.closeAllStreams();
                    stopFfsStorageEngine(false);
                    stopFfsHidEngine(false);
                    stopSelfNetEngine(false, false);
                    if (isStorageFunctionLinked() || isHidLinked() || isFfsNetLinked()) {
                        unbindUdcAndSettle();
                        clearConfigFunctionLinks();
                        deletePathSilent(OS_DESC_LINK);
                    }
                    resumeGadgetHal();
                    waitHalResumed(200L);

                    if (needAdbRestore) {
                        restoreAdbSettingIfStartedByUs();
                    }
                    if (needStopLegacyTether) {
                        stopAllUsbTetheringLocked(true);
                    }
                    if (needMtpPrep) {
                        ensureMtpReadyLocked();
                    }
                    if (needAdbStart) {
                        ensureAdbReadyLocked();
                    }
                }

                // 2. Pre-start Go Storage & Precision HID engines BEFORE UDC=none whenever unlinked
                boolean preStartedStorage = false;
                if (hasStorage && useGoEngine && !isFfsStorageLinked()) {
                    clearAllLuns();
                    startFfsStorageEngine(specs);
                    preStartedStorage = true;
                }
                boolean preStartedHid = false;
                if (hasHid && ("ptp".equals(hidMode) || "apple".equals(hidMode)) && !isFfsHidLinked()) {
                    mHid.ensureKbdFunctionConfigured();
                    startFfsHidEngine(hidMode);
                    preStartedHid = true;
                }

                // Keep running self-owned kernel net engine alive across UDC rebind if same protocol
                // AND NOT recovering from a Host-flip (where gadget.0 was recreated and old usb0->dev.parent
                // would be dangling under Linux 6.12 CVE-2026-43421!).
                boolean forceRecreateNet = mForceRecreateKernelNet;
                mForceRecreateKernelNet = false;
                boolean reuseKernelNet = !forceRecreateNet && hasNet && mFfsNetProc != null && mFfsNetProc.isAlive()
                        && netMode.equals(mNetMode)
                        && mNetBackend.startsWith("kernel_")
                        && !mNetFuncDir.isEmpty() && new File(mNetFuncDir).isDirectory();

                // 3. Stop any ALREADY-linked FunctionFS engines before UDC=none
                mHid.closeAllStreams();
                if (!preStartedStorage) stopFfsStorageEngine(false);
                if (!preStartedHid) stopFfsHidEngine(false);
                if (!reuseKernelNet) stopSelfNetEngine(false, false);

                // 4. Reclaim Device role BEFORE freezing HAL (avoids blocking UsbPort HAL calls!),
                //    then freeze vendor.usbgadget-hal and perform ultra-short atomic ConfigFS re-link.
                if ("host".equals(mManualTypeCRole)) mManualTypeCRole = "auto";
                ensureDeviceRoleBeforeUdcBind("composite_pre_freeze");
                boolean adbWasBound = !isUdcEmpty() && isNativeAdbLinkedInConfig();
                long adbEp1InoBefore = adbWasBound ? getFileInode("/dev/usb-ffs/adb/ep1") : -1L;
                freezeGadgetHal();
                unbindUdcAndSettle();
                releaseAltDusbLinkAndWaitLocked();
                // If entering an ADB-off mode (Pure BIOS 0525:a4a5, Apple Trackpad 05AC:0265, or explicit ADB off)
                // while AltDusB is in usb=always, pause AltDusB NOW while UDC is already unbound so it never
                // hijacks the single-interface gadget 2s later via Stage::Live!
                if (!adbOn && isAltDusbActiveForAdb() && isAltDusbUsbAlways()) {
                    if (mAltDusbExplicitOff) {
                        configureAltDusbUsbMode("boot");
                    } else {
                        pauseAltDusbForReasonLocked("exclusive_mode");
                    }
                }
                clearConfigFunctionLinks();
                deletePathSilent(OS_DESC_LINK);

                // 5. Configure Storage, HID & Self-Owned Net backends while unlinked
                String netFuncTarget = null;
                if (hasNet) {
                    if (reuseKernelNet) {
                        netFuncTarget = mNetFuncDir;
                    } else {
                        destroyUnusedKernelNetFunctionsLocked();
                        netFuncTarget = startSelfNetEngine(netMode);
                    }
                } else {
                    stopSelfNetEngine(true, false);
                }
                String storageFuncTarget = null;
                if (hasStorage) {
                    if (useGoEngine) {
                        if (!preStartedStorage) {
                            clearAllLuns();
                            startFfsStorageEngine(specs);
                        }
                        storageFuncTarget = FFS_STORAGE_FUNC_DIR;
                    } else {
                        stopFfsStorageEngine(true);
                        int maxLun = 0;
                        for (LunSpec sp : specs) if (sp.lun > maxLun) maxLun = sp.lun;
                        for (int i = 0; i <= maxLun; i++) {
                            File lunDir = new File(MSC_FUNC_DIR, "lun." + i);
                            if (!lunDir.exists()) lunDir.mkdirs();
                        }
                        for (int i = MAX_LUNS - 1; i > maxLun; i--) {
                            deleteDirSilent(new File(MSC_FUNC_DIR, "lun." + i));
                        }
                        writeSilent(MSC_FUNC_DIR + "/stall", "0");
                        for (LunSpec sp : specs) {
                            String ld = MSC_FUNC_DIR + "/lun." + sp.lun;
                            writeSilent(ld + "/removable", "1");
                            writeSilent(ld + "/nofua", "1");
                            writeSilent(ld + "/cdrom", sp.cdrom ? "1" : "0");
                            writeSilent(ld + "/ro", sp.ro ? "1" : "0");
                            writeFileStrict(ld + "/file", sp.kernelPath);
                        }
                        storageFuncTarget = MSC_FUNC_DIR;
                    }
                } else {
                    stopFfsStorageEngine(true);
                    clearAllLuns();
                }

                if (hasHid) {
                    if ("ptp".equals(hidMode) || "apple".equals(hidMode)) {
                        if (!preStartedHid) {
                            mHid.ensureKbdFunctionConfigured();
                            startFfsHidEngine(hidMode);
                        }
                    } else {
                        stopFfsHidEngine(true);
                        mHid.ensureFunctionsConfigured();
                    }
                } else {
                    stopFfsHidEngine(true);
                }

                // 6. Write USB descriptors, OS descriptors & deterministic PID per exact function combination
                boolean pureApple = "apple".equals(hidMode);
                boolean hasIad = "ncm".equals(netMode) || "rndis".equals(netMode);
                boolean needOsDesc = hasIad || mtpOn;

                if (pureApple) {
                    writeSilent(OS_DESC_DIR + "/use", "0");
                    writeSilent(GADGET_DIR + "/max_speed", "high-speed");
                    writeSilent(GADGET_DIR + "/bcdUSB", "0x0200");
                    writeSilent(GADGET_DIR + "/bcdDevice", "0x0804");
                    writeSilent(GADGET_DIR + "/bDeviceClass", "0x00");
                    writeSilent(GADGET_DIR + "/bDeviceSubClass", "0x00");
                    writeSilent(GADGET_DIR + "/bDeviceProtocol", "0x00");
                    writeSilent(GADGET_DIR + "/idVendor", "0x05AC");
                    writeSilent(GADGET_DIR + "/idProduct", "0x0265");
                    writeSilent(CONFIG_DIR + "/MaxPower", "100");
                    writeSilent(CONFIG_DIR + "/bmAttributes", "0xC0");
                    lockTypeCDevicePreference();
                    writeSilent(GADGET_DIR + "/strings/0x409/manufacturer", "Apple Inc.");
                    writeSilent(GADGET_DIR + "/strings/0x409/product", "Magic Trackpad 2");
                    writeSilent(CONFIG_DIR + "/strings/0x409/configuration", "Magic Trackpad 2");
                    writeSilent(GADGET_DIR + "/strings/0x409/serialnumber", buildBotSerial());
                    Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function0"), Paths.get(FFS_HID_FUNC_DIR));
                    Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function1"), Paths.get(HidController.HID_KBD_DIR));
                } else {
                    int comboMask = 0;
                    List<String> nameParts = new ArrayList<>();
                    if (hasStorage) {
                        comboMask |= 0x01;
                        String pm = specs.get(0).driveMode;
                        nameParts.add("ventoy".equals(pm) ? "Ventoy"
                                : ("dir_exfat".equals(pm) ? "exFAT"
                                : ("dir_fat32".equals(pm) ? "FAT32"
                                : ("fat32".equals(pm) ? "Boot"
                                : ("dvd".equals(pm) ? "DVD" : "Disk")))));
                    }
                    if ("ncm".equals(netMode)) { comboMask |= 0x02; nameParts.add("NCM"); }
                    if ("rndis".equals(netMode)) { comboMask |= 0x04; nameParts.add("RNDIS"); }
                    if (adbOn) { comboMask |= 0x08; nameParts.add("ADB"); }
                    if (mtpOn) { comboMask |= 0x10; nameParts.add("MTP"); }
                    if ("mouse".equals(hidMode)) { comboMask |= 0x20; nameParts.add("HID"); }
                    if ("ptp".equals(hidMode)) { comboMask |= 0x40; nameParts.add("PTP"); }

                    String pidStr;
                    if (comboMask == 0x01) pidStr = "0xa4a5";
                    else if (comboMask == 0x20) pidStr = "0xa4ac";
                    else if (comboMask == 0x40) pidStr = "0xa4ad";
                    else if (comboMask == (0x01 | 0x20)) pidStr = "0xa4ac";
                    else if (comboMask == (0x01 | 0x40)) pidStr = "0xa4ae";
                    else pidStr = String.format(Locale.ROOT, "0xb0%02x", comboMask);

                    boolean superSpeed = !"hs".equals(normSpeed);
                    writeSilent(GADGET_DIR + "/max_speed", superSpeed ? "super-speed-plus" : "high-speed");
                    writeSilent(GADGET_DIR + "/bcdUSB", superSpeed ? "0x0210" : "0x0200");
                    writeSilent(GADGET_DIR + "/bcdDevice", "0x0120");
                    if (hasIad) {
                        // Required by Windows/macOS/Linux for composite devices containing IAD (NCM / RNDIS)
                        writeSilent(GADGET_DIR + "/bDeviceClass", "0xEF");
                        writeSilent(GADGET_DIR + "/bDeviceSubClass", "0x02");
                        writeSilent(GADGET_DIR + "/bDeviceProtocol", "0x01");
                    } else {
                        writeSilent(GADGET_DIR + "/bDeviceClass", "0x00");
                        writeSilent(GADGET_DIR + "/bDeviceSubClass", "0x00");
                        writeSilent(GADGET_DIR + "/bDeviceProtocol", "0x00");
                    }
                    if (needOsDesc) {
                        writeSilent(OS_DESC_DIR + "/use", "1");
                        writeSilent(OS_DESC_DIR + "/b_vendor_code", "0x1");
                        writeSilent(OS_DESC_DIR + "/qw_sign", "MSFT100");
                        Files.createSymbolicLink(Paths.get(OS_DESC_LINK), Paths.get(CONFIG_DIR));
                    } else {
                        writeSilent(OS_DESC_DIR + "/use", "0");
                    }

                    writeSilent(GADGET_DIR + "/idVendor", "0x0525");
                    writeSilent(GADGET_DIR + "/idProduct", pidStr);
                    // Request full USB bus power (900mA for SuperSpeed, 500mA for High-Speed) with Bus-Powered (0x80)
                    // so PC hosts & Qualcomm USB PHY negotiate maximum standard USB current (pureApple keeps 100mA/0xC0 for iPadOS).
                    writeSilent(CONFIG_DIR + "/MaxPower", superSpeed ? "900" : "500");
                    writeSilent(CONFIG_DIR + "/bmAttributes", "0x80");
                    lockTypeCDevicePreference();
                    String productStr = "GhostPort " + String.join("+", nameParts);
                    writeSilent(GADGET_DIR + "/strings/0x409/manufacturer", "GhostPort");
                    writeSilent(GADGET_DIR + "/strings/0x409/product", productStr);
                    writeSilent(CONFIG_DIR + "/strings/0x409/configuration", String.join("_", nameParts).toLowerCase(Locale.ROOT));
                    writeSilent(GADGET_DIR + "/strings/0x409/serialnumber", buildBotSerial());

                    // Link functions in deterministic order:
                    // CRITICAL: Userspace FunctionFS network (ffs.gpnet) encodes IAD bFirstInterface=0
                    // and Linux f_fs.c does NOT remap IAD.bFirstInterface; placing ffs.gpnet at function0
                    // guarantees IAD(firstIF=0, count=2) matches IF0/IF1 with zero Windows usbccgp Code 10
                    // (0xC000009C) conflict! Pure BIOS (hasNet=false) & kernel ncm.gp0 keep Storage at IF0.
                    int slot = 0;
                    boolean ffsNetFirst = hasNet && FFS_NET_FUNC_DIR.equals(netFuncTarget);
                    if (ffsNetFirst) {
                        Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function" + (slot++)), Paths.get(netFuncTarget));
                    }
                    if (hasStorage && storageFuncTarget != null) {
                        Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function" + (slot++)), Paths.get(storageFuncTarget));
                    }
                    if (hasNet && !ffsNetFirst && netFuncTarget != null) {
                        Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function" + (slot++)), Paths.get(netFuncTarget));
                    }
                    if (mtpOn) {
                        Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function" + (slot++)), Paths.get(MTP_FUNC_DIR));
                    }
                    if (hasHid) {
                        if ("ptp".equals(hidMode)) {
                            Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function" + (slot++)), Paths.get(FFS_HID_FUNC_DIR));
                            Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function" + (slot++)), Paths.get(HidController.HID_KBD_DIR));
                        } else {
                            Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function" + (slot++)), Paths.get(HidController.HID_KBD_DIR));
                            Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function" + (slot++)), Paths.get(HidController.HID_MOUSE_DIR));
                        }
                    }
                    if (adbOn && !useAltDusb && isNativeAdbReady()) {
                        if (adbWasBound) {
                            waitForAdbFfsCycle(adbEp1InoBefore, 350L);
                        }
                        Files.createSymbolicLink(Paths.get(CONFIG_DIR, "function" + (slot++)), Paths.get(ADB_FUNC_DIR));
                    }
                }

                // 7. Hand off to AltDusB Stage::Join BEFORE UDC bind so host enumerates the final
                //    composite layout once (zero Stage::Live disconnect/re-enumeration), then bind UDC.
                boolean useAltDusbJoin = adbOn && !pureApple && isAltDusbActiveForAdb() && isAltDusbUsbAlways();
                if (useAltDusbJoin && isUdcEmpty() && !listConfigFunctionTargets().isEmpty()) {
                    waitForAltDusbStageJoinLocked(ALTDUSB_STAGE_JOIN_WAIT_MS);
                }
                bindUdcWithRetry(ctrl, 600L);
                mAltDusbIgnoreBounceUntilMs = SystemClock.elapsedRealtime() + 5000L;
                if (hasHid) {
                    waitForHidNodes(hidMode);
                }
                if ((hasNet || adbOn) && isUdcEmpty()) {
                    log("Post-bind composite UDC cleared transiently (late ffs reopen); re-binding UDC");
                    bindUdcWithRetry(ctrl, 600L);
                }

                boolean multiLayer = (hasStorage ? 1 : 0) + (hasNet ? 1 : 0) + (adbOn ? 1 : 0) + (mtpOn ? 1 : 0) + (hasHid ? 1 : 0) > 1;
                String effectiveSpeed = pureApple ? "hs" : normSpeed;
                mActiveLuns = specs;
                mVirtualDriveActive = hasStorage;
                mManagedByRpc = hasStorage && managedByRpc;
                mMountStrategy = multiLayer ? "composite" : "pure";
                mUsbSpeed = normSpeed;
                mRequestedEngine = requestedEngine != null ? requestedEngine : "auto";
                mActiveEngine = hasStorage ? (useGoEngine ? "ghostport_go" : "kernel_msc") : "none";
                mHidActive = hasHid;
                mHidMode = hidMode;
                mHidComposite = hasHid && multiLayer;
                mNetMode = netMode;
                sActiveNetMode = netMode;
                mDesiredNetOnReplug = netMode;
                mNetReplugPending = false;
                mAdbEnabled = adbOn;
                mMtpEnabled = mtpOn;
                mCompositeCustomActive = hasNet || adbOn || mtpOn || multiLayer;

                log("Composite gadget active on UDC=" + readTrim(GADGET_DIR + "/UDC")
                        + " [storage=" + specs.size() + ", net=" + netMode
                        + (hasNet ? (" backend=" + mNetBackend + " iface=" + mNetIface + " gw=" + GP_NET_GATEWAY) : "")
                        + ", adb=" + adbOn + ", mtp=" + mtpOn + ", hid=" + hidMode + ", speed=" + effectiveSpeed
                        + ", links=" + listConfigFunctionTargets() + "]");
                if (pureApple) {
                    clearMcaMaxUsbCurrent();
                } else {
                    scheduleMcaMaxUsbCurrent(!"hs".equals(normSpeed));
                }
            } catch (Throwable t) {
                log("applyCompositeGadgetLocked error: " + t);
                stopFfsStorageEngine(true);
                stopFfsHidEngine(true);
                stopSelfNetEngine(true, true);
                // CRITICAL: NEVER leave UDC empty with HAL frozen after an error — immediately recover ADB/MTP!
                try {
                    clearConfigFunctionLinks();
                    deletePathSilent(OS_DESC_LINK);
                    destroyUnusedKernelNetFunctionsLocked();
                    restoreStockDescriptorsOnly();
                    restoreTypeCRoleDefaults();
                    resumeGadgetHal();
                    waitHalResumed(150L);
                    callHalSetFunctions(isNativeAdbReady() ? (FUNC_MTP | FUNC_ADB) : FUNC_MTP);
                } catch (Throwable recoverErr) {
                    log("applyCompositeGadgetLocked rollback note: " + recoverErr);
                }
                throw new RuntimeException(t.getMessage() != null ? t.getMessage() : "Composite mode failed: " + t, t);
            } finally {
                mTransitioning = false;
                mSuppressPopupUntil = SystemClock.elapsedRealtime() + 3000L;
            }
        }
    }

    private void unmountLunInternal(int targetLun) {
        synchronized (mUsbLock) {
            if (!mVirtualDriveActive && readKernelActiveLuns().isEmpty() && !isStorageFunctionLinked()) {
                return;
            }
            List<LunSpec> remaining = new ArrayList<>();
            if (targetLun >= 0 && mVirtualDriveActive) {
                for (LunSpec sp : mActiveLuns) {
                    if (sp.lun != targetLun) remaining.add(sp);
                }
            }
            boolean hasOtherLayers = !"none".equals(mNetMode) || mAdbEnabled || mMtpEnabled || mHidActive;
            if (!remaining.isEmpty() || hasOtherLayers) {
                applyCompositeGadgetLocked(remaining, mManagedByRpc, mRequestedEngine, mUsbSpeed,
                        mHidActive ? mHidMode : "none", mNetMode, mAdbEnabled, mMtpEnabled);
                return;
            }
            exitVirtualDrivesInternal();
        }
    }

    private void exitVirtualDrivesInternal() {
        synchronized (mUsbLock) {
            mTransitioning = true;
            mSuppressPopupUntil = SystemClock.elapsedRealtime() + 6000L;
            try {
                String savedMode = readTrim(SAVED_MODE_PATH);
                if (savedMode.isEmpty()) savedMode = "charging";
                boolean wasComposite = "composite".equals(mMountStrategy) || mHidComposite;
                log("Exiting virtual drives (wasComposite=" + wasComposite + ", engine=" + mActiveEngine + "); restoring mode=" + savedMode);

                mHid.closeAllStreams();
                // Stop FunctionFS engines BEFORE UDC=none so kernel functionfs_unbind() never blocks
                stopFfsStorageEngine(false);
                stopFfsHidEngine(false);
                stopSelfNetEngine(false, false);
                unbindUdcAndSettle();
                releaseAltDusbLinkAndWaitLocked();

                clearConfigFunctionLinks();
                deletePathSilent(OS_DESC_LINK);

                stopFfsStorageEngine(true);
                stopFfsHidEngine(true);
                stopSelfNetEngine(true, true);
                clearAllLuns();
                for (int i = MAX_LUNS - 1; i >= 1; i--) {
                    deleteDirSilent(new File(MSC_FUNC_DIR, "lun." + i));
                }
                writeSilent(MSC_FUNC_DIR + "/stall", "0");

                restoreStockDescriptorsOnly();
                restoreTypeCRoleDefaults();
                setPropSafe("sys.usb.state", "mtp");
                setPropSafe("vendor.usb.state", "mtp");

                // Disable adbd BEFORE resuming HAL/stopping tethering so UsbDeviceManager never links a dead ffs.adb!
                restoreAdbSettingIfStartedByUs();

                resumeGadgetHal();
                waitHalResumed(160L);

                // Cleanly stop ALL TetheringManager RequestTracker sessions before restoring target mode
                // (prevents stale result=18 DUPLICATE_REQUEST when exiting composite NCM/RNDIS to native NCM/RNDIS!)
                long curFuncsNow = getCurrentFunctionsSafe();
                boolean hadNcmTether = "ncm".equals(mNetMode) || (curFuncsNow & FUNC_NCM) != 0 || isNetworkIfaceUp("ncm0") || isNcmLinkedInConfig();
                boolean hadRndisTether = "rndis".equals(mNetMode) || (curFuncsNow & FUNC_RNDIS) != 0 || isNetworkIfaceUp("rndis0") || isRndisLinkedInConfig();
                TetheringManager tm = getTetheringManager();
                if (tm != null) {
                    try { tm.stopTethering(TETHERING_NCM); } catch (Throwable ignored) {}
                    try { tm.stopTethering(TETHERING_USB); } catch (Throwable ignored) {}
                }
                if (hadNcmTether || hadRndisTether) {
                    waitTetherStopped(hadNcmTether, hadRndisTether, 700L);
                }

                deletePathSilent(SAVED_MODE_PATH);
                mVirtualDriveActive = false;
                mManagedByRpc = false;
                mMountStrategy = "pure";
                mUsbSpeed = "ss";
                mRequestedEngine = "auto";
                mActiveEngine = "none";
                mHidActive = false;
                mHidMode = "none";
                mHidComposite = false;
                mNetMode = "none";
                mDesiredNetOnReplug = ("ncm".equals(savedMode) || "rndis".equals(savedMode)) ? savedMode : "none";
                mNetReplugPending = false;
                mAdbEnabled = false;
                mMtpEnabled = false;
                mCompositeCustomActive = false;
                mActiveLuns = new ArrayList<>();

                // If exiting composite mode where UsbDeviceManager stayed at non-zero functions,
                // briefly park at 0L so restoreAndroidUsbMode triggers a fresh HAL rebind immediately.
                if (wasComposite && !"charging".equals(savedMode) && getCurrentFunctionsSafe() != FUNC_NONE) {
                    setCurrentFunctionsSafe(FUNC_NONE);
                    waitFunctionsZero(280L);
                    sleepQuiet(35L);
                }

                if ("exclusive_mode".equals(mAltDusbPausedReason)) {
                    restoreAltDusbIfPausedByGhostPort("exit_exclusive_mode");
                }
                restoreAndroidUsbMode(savedMode);
                mAltDusbIgnoreBounceUntilMs = SystemClock.elapsedRealtime() + 5000L;
                log("Virtual drive exit complete; UDC=" + readTrim(GADGET_DIR + "/UDC")
                        + ", funcs=" + funcsToName(getCurrentFunctionsSafe()));
            } catch (Throwable t) {
                log("exitVirtualDrivesInternal error: " + t);
                checkDeadSystem(t);
                mVirtualDriveActive = false;
                mManagedByRpc = false;
                mActiveEngine = "none";
            } finally {
                mTransitioning = false;
                mSuppressPopupUntil = SystemClock.elapsedRealtime() + 3500L;
            }
        }
    }

    private void restoreStockDescriptorsOnly() {
        String origSerial = readTrim(SAVED_SERIAL_PATH);
        if (!origSerial.isEmpty()) {
            writeSilent(GADGET_DIR + "/strings/0x409/serialnumber", origSerial);
            deletePathSilent(SAVED_SERIAL_PATH);
        }
        writeSilent(GADGET_DIR + "/max_speed", "super-speed-plus");
        writeSilent(GADGET_DIR + "/bcdUSB", "0x0210");
        writeSilent(GADGET_DIR + "/bcdDevice", "0x0612");
        writeSilent(GADGET_DIR + "/strings/0x409/manufacturer", "Xiaomi");
        writeSilent(GADGET_DIR + "/strings/0x409/product", "Xiaomi 17 Pro Max");
        writeSilent(CONFIG_DIR + "/MaxPower", "900");
        writeSilent(CONFIG_DIR + "/bmAttributes", "0x80");
        writeSilent(CONFIG_DIR + "/strings/0x409/configuration", "android");
        clearMcaMaxUsbCurrent();
    }

    private void clearAllLuns() {
        for (int i = 0; i < MAX_LUNS; i++) {
            File lunDir = new File(MSC_FUNC_DIR, "lun." + i);
            if (lunDir.isDirectory()) {
                writeSilent(lunDir.getAbsolutePath() + "/forced_eject", "1");
                writeSilent(lunDir.getAbsolutePath() + "/file", "");
                writeSilent(lunDir.getAbsolutePath() + "/cdrom", "0");
                writeSilent(lunDir.getAbsolutePath() + "/ro", "0");
                writeSilent(lunDir.getAbsolutePath() + "/removable", "1");
            }
        }
    }

    private List<LunSpec> readKernelActiveLuns() {
        List<LunSpec> out = new ArrayList<>();
        for (int i = 0; i < MAX_LUNS; i++) {
            File lunDir = new File(MSC_FUNC_DIR, "lun." + i);
            if (!lunDir.isDirectory()) continue;
            String f = readTrim(lunDir.getAbsolutePath() + "/file");
            if (!f.isEmpty()) {
                boolean cdrom = "1".equals(readTrim(lunDir.getAbsolutePath() + "/cdrom"));
                boolean ro = "1".equals(readTrim(lunDir.getAbsolutePath() + "/ro"));
                out.add(new LunSpec(i, toDisplayPath(f), f, cdrom, ro));
            }
        }
        return out;
    }

    // ==================== 3-Mode USB HID Controller (Mouse / Win PTP / Apple Magic Trackpad 2) ====================

    private void setHidEnabledInternal(boolean enable, String rawMode, boolean composite) {
        if (!enable) {
            restoreTouchpadGestureGuard("hid_disabled");
        }
        synchronized (mUsbLock) {
            if (!enable) {
                if (!mHidActive && !isHidLinked() && mFfsHidProc == null) return;
                boolean hasOtherLayers = (mVirtualDriveActive && !mActiveLuns.isEmpty())
                        || !"none".equals(mNetMode) || mAdbEnabled || mMtpEnabled;
                if (hasOtherLayers) {
                    applyCompositeGadgetLocked(mVirtualDriveActive ? mActiveLuns : Collections.emptyList(),
                            mManagedByRpc, mRequestedEngine, mUsbSpeed, "none", mNetMode, mAdbEnabled, mMtpEnabled);
                    return;
                }
                exitVirtualDrivesInternal();
                return;
            }

            String mode = normalizeHidMode(rawMode);
            if ("none".equals(mode)) {
                setHidEnabledInternal(false, "none", false);
                return;
            }
            if ("apple".equals(mode)) {
                // Apple Magic Trackpad 2 (05AC:0265) strictly standalone
                applyCompositeGadgetLocked(Collections.emptyList(), false, "auto", "hs", "apple", "none", false, false);
                return;
            }

            // Preserve any active Storage / NCM / RNDIS / ADB / MTP layers cleanly when stacking PTP or Mouse!
            String curNet = getEffectiveNetModeLocked();
            boolean keepOthers = composite || mVirtualDriveActive || mCompositeCustomActive
                    || !"none".equals(curNet) || mAdbEnabled || mMtpEnabled;
            List<LunSpec> luns = (keepOthers && mVirtualDriveActive) ? mActiveLuns : Collections.emptyList();
            String net = keepOthers ? curNet : "none";
            boolean adb = keepOthers && (mAdbEnabled || isAdbLinkedInConfig());
            boolean mtp = keepOthers && mMtpEnabled;
            applyCompositeGadgetLocked(luns, mManagedByRpc, mRequestedEngine, mUsbSpeed, mode, net, adb, mtp);
        }
    }

    private boolean isXiaomiMiuiDevice() {
        Boolean cached = mIsXiaomiMiuiDevice;
        if (cached != null) return cached;
        boolean res = false;
        try {
            String miui = SystemProperties.get("ro.miui.ui.version.name", "");
            String mios = SystemProperties.get("ro.mi.os.version.name", "");
            String mfr = SystemProperties.get("ro.product.manufacturer", "").toLowerCase(Locale.ROOT);
            res = !miui.isEmpty() || !mios.isEmpty()
                    || mfr.contains("xiaomi") || mfr.contains("redmi") || mfr.contains("poco");
        } catch (Throwable ignored) {
        }
        mIsXiaomiMiuiDevice = res;
        return res;
    }

    private static boolean isSafeSettingToken(String s) {
        if (s == null || s.isEmpty() || s.length() > 64) return false;
        for (int i = 0; i < s.length(); i++) {
            char c = s.charAt(i);
            boolean ok = (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
                    || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-';
            if (!ok) return false;
        }
        return true;
    }

    /**
     * Temporarily suppresses Xiaomi HyperOS / MIUI 3-finger gestures (screenshot, partial screenshot,
     * split-screen) while the GhostPort touchpad is actively open in foreground.
     *
     * On HyperOS 1/2/3 & modern MIUI (verified in MiuiMultiFingerGestureManager), toggles only the
     * transient master kill-switch `Settings.System.enable_three_gesture` (1 -> 0) in ~35ms without
     * altering user shortcut bindings; falls back to saving/disabling legacy `three_gesture_*` keys
     * on older MIUI builds lacking `enable_three_gesture`.
     */
    private boolean setTouchpadGestureGuard(boolean block) {
        if (!block) {
            restoreTouchpadGestureGuard("rpc_release");
            return false;
        }
        if (!isXiaomiMiuiDevice()) {
            return false;
        }
        synchronized (mGestureGuardLock) {
            mGestureGuardLeaseUntilMs = SystemClock.elapsedRealtime() + GESTURE_GUARD_LEASE_MS;
            if (mGestureGuardActive) {
                return true;
            }
            CmdRes masterRes = runCmd(2500L, "/system/bin/settings", "get", "system", "enable_three_gesture");
            String masterVal = (masterRes.code == 0 && masterRes.out != null) ? masterRes.out.trim() : "";
            if ("1".equals(masterVal)) {
                mSavedGestureSettings.clear();
                mSavedGestureSettings.put("enable_three_gesture", "1");
                persistGestureGuardBackupLocked();
                CmdRes putRes = runCmd(2500L, "/system/bin/settings", "put", "system", "enable_three_gesture", "0");
                if (putRes.code == 0) {
                    mGestureGuardActive = true;
                    log("Touchpad gesture guard ON (Xiaomi enable_three_gesture 1 -> 0)");
                    return true;
                }
                mSavedGestureSettings.clear();
                deletePathSilent(GESTURE_GUARD_BACKUP_PATH);
                log("Touchpad gesture guard failed to set enable_three_gesture=0: " + putRes.out);
                return false;
            }
            if ("0".equals(masterVal)) {
                // Already disabled by user or system; do not interfere.
                return false;
            }

            // Legacy MIUI fallback (no enable_three_gesture master key)
            StringBuilder q = new StringBuilder();
            for (String k : LEGACY_MIUI_THREE_FINGER_KEYS) {
                q.append("echo ").append(k).append("=$(/system/bin/settings get system ").append(k).append("); ");
            }
            CmdRes legacyRes = runCmd(3000L, "/system/bin/sh", "-c", q.toString());
            if (legacyRes.code != 0 || legacyRes.out == null) {
                return false;
            }
            Map<String, String> toSave = new LinkedHashMap<>();
            StringBuilder applyCmd = new StringBuilder();
            for (String line : legacyRes.out.split("\n")) {
                int eq = line.indexOf('=');
                if (eq <= 0) continue;
                String k = line.substring(0, eq).trim();
                String v = line.substring(eq + 1).trim();
                if (!isSafeSettingToken(k) || v.isEmpty() || "null".equals(v) || "none".equals(v) || "0".equals(v)) {
                    continue;
                }
                if (!isSafeSettingToken(v)) continue;
                toSave.put(k, v);
                String disVal = "three_gesture_screenshot".equals(k) ? "0" : "none";
                applyCmd.append("/system/bin/settings put system ").append(k).append(' ').append(disVal).append("; ");
            }
            if (toSave.isEmpty()) {
                return false;
            }
            mSavedGestureSettings.clear();
            mSavedGestureSettings.putAll(toSave);
            persistGestureGuardBackupLocked();
            CmdRes disRes = runCmd(3000L, "/system/bin/sh", "-c", applyCmd.toString());
            if (disRes.code == 0) {
                mGestureGuardActive = true;
                log("Touchpad gesture guard ON (legacy MIUI keys=" + toSave.keySet() + ")");
                return true;
            }
            mSavedGestureSettings.clear();
            deletePathSilent(GESTURE_GUARD_BACKUP_PATH);
            return false;
        }
    }

    private void persistGestureGuardBackupLocked() {
        try {
            Map<String, Object> obj = new LinkedHashMap<>();
            for (Map.Entry<String, String> e : mSavedGestureSettings.entrySet()) {
                obj.put(e.getKey(), e.getValue());
            }
            writeFileText(GESTURE_GUARD_BACKUP_PATH, JsonUtil.stringify(obj));
        } catch (Throwable t) {
            log("persistGestureGuardBackupLocked error: " + t);
        }
    }

    private void restoreTouchpadGestureGuard(String reason) {
        synchronized (mGestureGuardLock) {
            File backup = new File(GESTURE_GUARD_BACKUP_PATH);
            if (!mGestureGuardActive && mSavedGestureSettings.isEmpty() && !backup.exists()) {
                return;
            }
            if (mSavedGestureSettings.isEmpty() && backup.exists()) {
                try {
                    String raw = readTrim(GESTURE_GUARD_BACKUP_PATH);
                    if (!raw.isEmpty()) {
                        Map<String, Object> parsed = JsonUtil.parseObject(raw);
                        for (Map.Entry<String, Object> e : parsed.entrySet()) {
                            if (e.getKey() != null && e.getValue() != null) {
                                String k = e.getKey().trim();
                                String v = String.valueOf(e.getValue()).trim();
                                if (isSafeSettingToken(k) && isSafeSettingToken(v)) {
                                    mSavedGestureSettings.put(k, v);
                                }
                            }
                        }
                    }
                } catch (Throwable t) {
                    log("restoreTouchpadGestureGuard parse backup error: " + t);
                }
            }
            if (!mSavedGestureSettings.isEmpty()) {
                StringBuilder restoreCmd = new StringBuilder();
                for (Map.Entry<String, String> e : mSavedGestureSettings.entrySet()) {
                    if (isSafeSettingToken(e.getKey()) && isSafeSettingToken(e.getValue())) {
                        restoreCmd.append("/system/bin/settings put system ")
                                .append(e.getKey()).append(' ').append(e.getValue()).append("; ");
                    }
                }
                if (restoreCmd.length() > 0) {
                    runCmd(3000L, "/system/bin/sh", "-c", restoreCmd.toString());
                    log("Touchpad gesture guard OFF (" + reason + ", restored=" + mSavedGestureSettings + ")");
                }
            }
            mSavedGestureSettings.clear();
            mGestureGuardActive = false;
            mGestureGuardLeaseUntilMs = 0L;
            deletePathSilent(GESTURE_GUARD_BACKUP_PATH);
        }
    }

    private void waitForHidNodes(String hidMode) {
        long deadline = SystemClock.elapsedRealtime() + 800L;
        while (SystemClock.elapsedRealtime() < deadline) {
            if ("mouse".equals(hidMode) ? mHid.isReady() : mHid.isKbdReady()) return;
            sleepQuiet(20L);
        }
    }

    /**
     * Routes HTTP /api/hid/mouse calls to the Go precision HID engine (port 22293, 36-byte frameType 0x02)
     * when running in Windows PTP or Apple Magic Trackpad 2 mode (where hid.mouse is not linked).
     */
    private void sendMouseViaTouchEngine(int dx, int dy, int wheel, int buttons, String click) throws IOException {
        try (Socket s = new Socket("127.0.0.1", HID_TOUCH_STREAM_PORT)) {
            s.setTcpNoDelay(true);
            s.setSoTimeout(2500);
            InputStream in = new BufferedInputStream(s.getInputStream(), 64);
            OutputStream out = s.getOutputStream();
            out.write((mRpcToken + "\n").getBytes(StandardCharsets.US_ASCII));
            out.flush();
            String resp = readHttpLine(in);
            if (resp == null || !resp.trim().startsWith("OK")) {
                throw new IOException("Touch HID stream auth failed: " + resp);
            }

            byte[] frame = new byte[36];
            int remX = dx, remY = dy, remW = wheel;
            while (remX != 0 || remY != 0 || remW != 0) {
                int stepX = Math.max(-127, Math.min(127, remX));
                int stepY = Math.max(-127, Math.min(127, remY));
                int stepW = Math.max(-127, Math.min(127, remW));
                remX -= stepX;
                remY -= stepY;
                remW -= stepW;
                Arrays.fill(frame, (byte) 0);
                frame[0] = 0x02;
                frame[1] = (byte) (buttons & 0x07);
                frame[2] = (byte) stepX;
                frame[3] = (byte) stepY;
                frame[4] = (byte) stepW;
                out.write(frame);
                out.flush();
                if (remX != 0 || remY != 0 || remW != 0) sleepQuiet(4L);
            }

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
                        Arrays.fill(frame, (byte) 0);
                        frame[0] = 0x02;
                        frame[1] = (byte) mask;
                        out.write(frame);
                        out.flush();
                        sleepQuiet(22L);
                        frame[1] = 0;
                        out.write(frame);
                        out.flush();
                        if (i + 1 < reps) sleepQuiet(45L);
                    }
                }
            } else if (dx == 0 && dy == 0 && wheel == 0) {
                Arrays.fill(frame, (byte) 0);
                frame[0] = 0x02;
                frame[1] = (byte) (buttons & 0x07);
                out.write(frame);
                out.flush();
            }
        }
    }

    // ==================== Android USB Mode Switching (Charging/MTP/PTP/RNDIS/NCM) ====================

    private void switchAndroidModeDirect(String target) {
        synchronized (mUsbLock) {
            if ("rndis".equals(target) || "ncm".equals(target)) {
                // Standalone RNDIS / NCM now run 100% through our self-owned high-performance engine
                // (kernel ncm.gp0 / rndis.gp0 zero-copy first, ffs.gpnet fallback, built-in DHCP & VPN NAT)
                applyCompositeGadgetLocked(Collections.emptyList(), false, "auto", mUsbSpeed,
                        "none", target, isAdbReady(), false);
                return;
            }
            if (mVirtualDriveActive || mHidActive || mCompositeCustomActive
                    || !readKernelActiveLuns().isEmpty() || isStorageFunctionLinked() || isHidLinked() || isFfsNetLinked()) {
                writeFileText(SAVED_MODE_PATH, target);
                exitVirtualDrivesInternal();
                return;
            }

            resumeGadgetHal();
            waitHalResumed(200L);
            long cur = getCurrentFunctionsSafe();
            String curLinks = listConfigFunctionTargets().toString();
            boolean isTetherNow = (cur & (FUNC_RNDIS | FUNC_NCM)) != 0
                    || isNetworkIfaceUp("rndis0") || isNetworkIfaceUp("ncm0")
                    || curLinks.contains("rndis") || curLinks.contains("ncm");

            if (!"rndis".equals(target) && !"ncm".equals(target)) {
                // ALWAYS clear TetheringManager RequestTracker when leaving tether modes (prevents stuck result=18!)
                stopAllUsbTetheringLocked(isTetherNow);
                destroyUnusedKernelNetFunctionsLocked();
            } else if ("rndis".equals(target) && ((cur & FUNC_NCM) != 0 || curLinks.contains("ncm") || isNetworkIfaceUp("ncm0"))) {
                parkAndroidUsbAtZero("ncm");
            } else if ("ncm".equals(target) && ((cur & FUNC_RNDIS) != 0 || curLinks.contains("rndis") || isNetworkIfaceUp("rndis0"))) {
                parkAndroidUsbAtZero("rndis");
            }

            if ("rndis".equals(target)) {
                mDesiredNetOnReplug = "rndis";
                mNetReplugPending = false;
                startUsbTetheringClean(TETHERING_USB, FUNC_RNDIS);
            } else if ("ncm".equals(target)) {
                mDesiredNetOnReplug = "ncm";
                mNetReplugPending = false;
                ensureNcmFunctionReady();
                startUsbTetheringClean(TETHERING_NCM, FUNC_NCM);
            } else if ("mtp".equals(target)) {
                mDesiredNetOnReplug = "none";
                mNetReplugPending = false;
                applyAndroidFunctionsWithFallback(FUNC_MTP);
            } else if ("ptp".equals(target)) {
                mDesiredNetOnReplug = "none";
                mNetReplugPending = false;
                applyAndroidFunctionsWithFallback(FUNC_PTP);
            } else if ("charging".equals(target)) {
                mDesiredNetOnReplug = "none";
                mNetReplugPending = false;
                if (getCurrentFunctionsSafe() != FUNC_NONE) {
                    setCurrentFunctionsSafe(FUNC_NONE);
                    waitFunctionsZero(280L);
                    sleepQuiet(35L);
                }
                long wantHal = isNativeAdbReady() ? FUNC_ADB : FUNC_MTP;
                String wantToken = (wantHal == FUNC_ADB) ? "ffs.adb" : "ffs.mtp";
                if (readTrim(GADGET_DIR + "/UDC").isEmpty() || !listConfigFunctionTargets().toString().contains(wantToken)) {
                    prepareConfigFsForHalIfUdcEmpty();
                    callHalSetFunctions(wantHal);
                }
            }
            mNetMode = "none";
            mMtpEnabled = "mtp".equals(target);
            mAdbEnabled = isAdbLinkedInConfig() || isAltDusbUsbAlways();
            mCompositeCustomActive = false;
        }
    }

    private void ensureNcmFunctionReady() {
        try {
            // Fix Linux 6.6 f_ncm literal "ncm%d" netdev name in-place so Android IpServer ("ncm0") never hits ENODEV (19)
            if (Files.exists(Paths.get("/sys/class/net/ncm%d")) && !Files.exists(Paths.get("/sys/class/net/ncm0"))) {
                execQuiet("/system/bin/ip", "link", "set", "dev", "ncm%d", "down");
                execQuiet("/system/bin/ip", "link", "set", "dev", "ncm%d", "name", "ncm0");
                log("Renamed literal kernel netdev 'ncm%d' -> 'ncm0'");
            }
            File ncmDir = new File(NCM_FUNC_DIR);
            if (!ncmDir.isDirectory()) {
                setPropSafe("vendor.usb.config.ncm", "1");
                long deadline = SystemClock.elapsedRealtime() + 400L;
                while (SystemClock.elapsedRealtime() < deadline && !ncmDir.isDirectory()) {
                    sleepQuiet(25L);
                }
            }
            if (!ncmDir.isDirectory()) {
                ncmDir.mkdirs();
                execQuiet("/system/bin/chown", "-R", "system:usb", NCM_FUNC_DIR);
                execQuiet("/system/bin/chmod", "0770", NCM_FUNC_DIR);
            }
            String curIf = readTrim(NCM_FUNC_DIR + "/ifname");
            if (!Files.exists(Paths.get("/sys/class/net/ncm0"))) {
                if (curIf.isEmpty() || curIf.startsWith("usb")) {
                    // Freshly created ncm.gs6: explicitly name it "ncm0" (never "ncm%d")
                    writeSilent(NCM_FUNC_DIR + "/ifname", "ncm0");
                    String afterIf = readTrim(NCM_FUNC_DIR + "/ifname");
                    if (!afterIf.equals(curIf)) {
                        log("Normalized NCM ifname: '" + curIf + "' -> '" + afterIf + "'");
                    }
                } else if (curIf.contains("%") && !Files.exists(Paths.get("/sys/class/net/ncm%d"))) {
                    // Best-effort pre-bind attempt; Linux 6.6 f_ncm marks ifname write-once (-EBUSY) after init.qcom.usb.rc
                    writeSilent(NCM_FUNC_DIR + "/ifname", "ncm0");
                    String afterIf = readTrim(NCM_FUNC_DIR + "/ifname");
                    if (!afterIf.equals(curIf)) {
                        log("Normalized NCM ifname: '" + curIf + "' -> '" + afterIf + "'");
                    }
                }
            }
            // Advertise Windows inbox UsbNcm driver automatically in both standalone and composite mode!
            File osComp = new File(NCM_FUNC_DIR + "/os_desc/interface.ncm/compatible_id");
            if (osComp.exists() && !"WINNCM".equals(readTrim(osComp.getAbsolutePath()))) {
                writeSilent(osComp.getAbsolutePath(), "WINNCM");
            }
        } catch (Throwable t) {
            log("ensureNcmFunctionReady note: " + t);
        }
    }

    private void stopAllUsbTetheringLocked(boolean waitZero) {
        resumeGadgetHal();
        waitHalResumed(200L);
        TetheringManager tm = getTetheringManager();
        if (tm != null) {
            try { tm.stopTethering(TETHERING_NCM); } catch (Throwable ignored) {}
            try { tm.stopTethering(TETHERING_USB); } catch (Throwable ignored) {}
        }
        if (waitZero) {
            long deadline = SystemClock.elapsedRealtime() + 1200L;
            while (SystemClock.elapsedRealtime() < deadline) {
                long f = getCurrentFunctionsSafe();
                boolean ncmGone = (f & FUNC_NCM) == 0 && !isNetworkIfaceUp("ncm0") && !isNcmLinkedInConfig() && getIfaceIpv4("ncm0").isEmpty();
                boolean rndisGone = (f & FUNC_RNDIS) == 0 && !isNetworkIfaceUp("rndis0") && !isRndisLinkedInConfig() && getIfaceIpv4("rndis0").isEmpty();
                if (ncmGone && rndisGone) {
                    break;
                }
                sleepQuiet(20L);
            }
            if ((getCurrentFunctionsSafe() & (FUNC_RNDIS | FUNC_NCM)) != 0) {
                setCurrentFunctionsSafe(FUNC_NONE);
                waitFunctionsZero(280L);
            }
            sleepQuiet(35L);
        }
    }

    private void parkAndroidUsbAtZero(String curMode) {
        try {
            boolean isNcm = "ncm".equals(curMode) || isNetworkIfaceUp("ncm0") || isNcmLinkedInConfig();
            boolean isRndis = "rndis".equals(curMode) || isNetworkIfaceUp("rndis0") || isRndisLinkedInConfig();
            if (isRndis || isNcm) {
                stopAllUsbTetheringLocked(true);
            } else if (getCurrentFunctionsSafe() != FUNC_NONE) {
                resumeGadgetHal();
                waitHalResumed(200L);
                setCurrentFunctionsSafe(FUNC_NONE);
                waitFunctionsZero(280L);
                sleepQuiet(35L);
            }
        } catch (Throwable t) {
            log("parkAndroidUsbAtZero note: " + t);
            checkDeadSystem(t);
        }
    }

    private void restoreAndroidUsbMode(String mode) {
        switch (mode) {
            case "rndis":
            case "ncm":
                applyCompositeGadgetLocked(Collections.emptyList(), false, "auto", mUsbSpeed,
                        "none", mode, isAdbReady(), false);
                break;
            case "ptp":
                applyAndroidFunctionsWithFallback(FUNC_PTP);
                break;
            case "midi":
                applyAndroidFunctionsWithFallback(FUNC_MIDI);
                break;
            case "charging":
                if (getCurrentFunctionsSafe() != FUNC_NONE) {
                    setCurrentFunctionsSafe(FUNC_NONE);
                    waitFunctionsZero(280L);
                    sleepQuiet(35L);
                }
                long halChargingFunc = isNativeAdbReady() ? FUNC_ADB : FUNC_MTP;
                String wantToken = (halChargingFunc == FUNC_ADB) ? "ffs.adb" : "ffs.mtp";
                if (readTrim(GADGET_DIR + "/UDC").isEmpty() || !listConfigFunctionTargets().toString().contains(wantToken)) {
                    prepareConfigFsForHalIfUdcEmpty();
                    callHalSetFunctions(halChargingFunc);
                }
                break;
            case "mtp":
            default:
                applyAndroidFunctionsWithFallback(FUNC_MTP);
                break;
        }
    }

    private static boolean isExpectedHalFunctionLinked(long targetFunc) {
        String all = listConfigFunctionTargets().toString();
        if ((targetFunc & FUNC_RNDIS) != 0) return all.contains("rndis");
        if ((targetFunc & FUNC_NCM) != 0) return all.contains("ncm");
        if ((targetFunc & FUNC_PTP) != 0) return all.contains("ptp");
        if ((targetFunc & FUNC_MIDI) != 0) return all.contains("midi");
        if ((targetFunc & FUNC_MTP) != 0) return all.contains("mtp");
        return !all.isEmpty() && !all.contains("mass_storage")
                && !all.contains("ffs.ghostport") && !all.contains("ffs.usbdeck")
                && !all.contains("ffs.gphid") && !all.contains("hid.");
    }

    private boolean isTetherGadgetBoundLocked(long wantFunc) {
        return (getCurrentFunctionsSafe() & wantFunc) != 0
                && !isUdcEmpty()
                && isExpectedHalFunctionLinked(wantFunc);
    }

    private boolean waitForTetherGadgetBound(long targetFunc, long timeoutMs) {
        long deadline = SystemClock.elapsedRealtime() + timeoutMs;
        while (SystemClock.elapsedRealtime() < deadline) {
            if (isTetherGadgetBoundLocked(targetFunc)) {
                return true;
            }
            sleepQuiet(20L);
        }
        return isTetherGadgetBoundLocked(targetFunc);
    }

    private boolean isTetherFullyHealthyLocked(String netMode) {
        String iface = "ncm".equals(netMode) ? "ncm0" : "rndis0";
        long wantFunc = "ncm".equals(netMode) ? FUNC_NCM : FUNC_RNDIS;
        return isTetherGadgetBoundLocked(wantFunc)
                && isNetworkIfaceUp(iface)
                && !getIfaceIpv4(iface).isEmpty()
                && hasUdpPort67ForIface(iface);
    }

    private boolean waitForTetherIpReady(String netMode, long targetFunc, long timeoutMs) {
        String iface = "ncm".equals(netMode) ? "ncm0" : "rndis0";
        long deadline = SystemClock.elapsedRealtime() + timeoutMs;
        while (SystemClock.elapsedRealtime() < deadline) {
            if ("ncm".equals(netMode) && Files.exists(Paths.get("/sys/class/net/ncm%d"))
                    && !Files.exists(Paths.get("/sys/class/net/ncm0"))) {
                ensureNcmFunctionReady();
                return false;
            }
            if (isTetherGadgetBoundLocked(targetFunc)
                    && isNetworkIfaceUp(iface)
                    && !getIfaceIpv4(iface).isEmpty()
                    && hasUdpPort67ForIface(iface)) {
                return true;
            }
            sleepQuiet(25L);
        }
        return isTetherFullyHealthyLocked(netMode);
    }

    private int invokeStartTetheringOnce(TetheringManager tm, int tetherType, boolean tryGlobalScope) {
        CountDownLatch latch = new CountDownLatch(1);
        final int[] err = new int[]{-1};
        TetheringManager.StartTetheringCallback cb = new TetheringManager.StartTetheringCallback() {
            @Override
            public void onTetheringStarted() {
                err[0] = 0;
                latch.countDown();
            }

            @Override
            public void onTetheringFailed(int error) {
                err[0] = error;
                latch.countDown();
            }
        };

        boolean invokedWithRequest = false;
        try {
            Class<?> reqCls = Class.forName("android.net.TetheringManager$TetheringRequest");
            Class<?> bldCls = Class.forName("android.net.TetheringManager$TetheringRequest$Builder");
            Object builder = bldCls.getConstructor(int.class).newInstance(tetherType);
            try {
                bldCls.getMethod("setShouldShowEntitlementUi", boolean.class).invoke(builder, false);
            } catch (Throwable ignored) {}
            if (tryGlobalScope) {
                try {
                    // CONNECTIVITY_SCOPE_GLOBAL = 1 (shares phone internet over USB)
                    bldCls.getMethod("setConnectivityScope", int.class).invoke(builder, 1);
                } catch (Throwable scopeErr) {
                    log("TetheringRequest.setConnectivityScope(GLOBAL) unsupported for type=" + tetherType + ": " + scopeErr);
                    return -2;
                }
            }
            Object req = bldCls.getMethod("build").invoke(builder);
            Method startReq = TetheringManager.class.getMethod(
                    "startTethering", reqCls, java.util.concurrent.Executor.class, TetheringManager.StartTetheringCallback.class);
            startReq.invoke(tm, req, (java.util.concurrent.Executor) Runnable::run, cb);
            invokedWithRequest = true;
        } catch (Throwable t) {
            log("TetheringRequest reflection note: " + t);
            checkDeadSystem(t);
        }

        if (!invokedWithRequest) {
            if (tryGlobalScope) return -2;
            try {
                tm.startTethering(tetherType, Runnable::run, cb);
            } catch (Throwable t) {
                log("startTethering exception: " + t);
                checkDeadSystem(t);
                return -1;
            }
        }

        try {
            latch.await(2200L, TimeUnit.MILLISECONDS);
        } catch (InterruptedException ie) {
            Thread.currentThread().interrupt();
        }
        log("startTethering(type=" + tetherType + ", global=" + tryGlobalScope + ") callback result=" + err[0]);
        return err[0];
    }

    private boolean startUsbTetheringClean(int tetherType, long targetFunc) {
        final String netMode = (tetherType == TETHERING_NCM) ? "ncm" : "rndis";
        final String targetIf = (tetherType == TETHERING_NCM) ? "ncm0" : "rndis0";
        final int otherType = (tetherType == TETHERING_NCM) ? TETHERING_USB : TETHERING_NCM;
        final long otherFunc = (tetherType == TETHERING_NCM) ? FUNC_RNDIS : FUNC_NCM;

        resumeGadgetHal();
        waitHalResumed(200L);
        prepareConfigFsForHalIfUdcEmpty();
        if (tetherType == TETHERING_NCM) {
            ensureNcmFunctionReady();
        }

        TetheringManager tm = getTetheringManager();
        if (tm == null) {
            log("startUsbTetheringClean: TetheringManager unavailable");
            return false;
        }

        long curFuncs = getCurrentFunctionsSafe();
        boolean otherActive = (curFuncs & otherFunc) != 0
                || (tetherType == TETHERING_NCM
                        ? (isRndisLinkedInConfig() || isNetworkIfaceUp("rndis0"))
                        : (isNcmLinkedInConfig() || isNetworkIfaceUp("ncm0")));
        if (otherActive) {
            try { tm.stopTethering(otherType); } catch (Throwable ignored) {}
            waitTetherStopped(otherType == TETHERING_NCM, otherType == TETHERING_USB, 1000L);
        }

        boolean cableConnectedNow = isPhysicalDeviceCableConnected();
        if (cableConnectedNow ? isTetherFullyHealthyLocked(netMode) : isTetherGadgetBoundLocked(targetFunc)) {
            log("startUsbTetheringClean(" + netMode + "): already ready (cable=" + cableConnectedNow
                    + ", ip=" + getIfaceIpv4(targetIf) + ")");
            return true;
        }

        boolean wantGlobalScope = true;
        for (int attempt = 0; attempt < 2; attempt++) {
            if (tetherType == TETHERING_NCM) {
                ensureNcmFunctionReady();
            }
            int res = invokeStartTetheringOnce(tm, tetherType, wantGlobalScope);
            if (res == -2 || (tetherType == TETHERING_NCM && wantGlobalScope && res != 0 && res != 18)) {
                wantGlobalScope = false;
                res = invokeStartTetheringOnce(tm, tetherType, false);
            }
            if (res == 18) {
                // TETHER_ERROR_DUPLICATE_REQUEST: scrub stuck RequestTracker entry & retry immediately
                log("startTethering(" + tetherType + ") returned 18 (DUPLICATE_REQUEST); clearing RequestTracker and retrying");
                stopAllUsbTetheringLocked(true);
                continue;
            }
            if (res != 0) {
                log("startTethering(" + tetherType + ") error=" + res + " on attempt " + attempt + "; resetting tether state");
                if (attempt == 0) {
                    stopAllUsbTetheringLocked(true);
                }
                continue;
            }

            // When USB cable is unplugged, Android Tethering arms the gadget immediately and assigns IPv4/DHCP
            // once plugged into a host — NEVER require IPv4 or tear down tethering while unplugged!
            if (!isPhysicalDeviceCableConnected()) {
                boolean bound = waitForTetherGadgetBound(targetFunc, 800L);
                if (bound) {
                    log("startUsbTetheringClean(" + netMode + ") ARMED while unplugged (UDC="
                            + readTrim(GADGET_DIR + "/UDC") + ", links=" + listConfigFunctionTargets() + ")");
                    return true;
                }
                if (attempt == 0) {
                    log("startUsbTetheringClean(" + netMode + ") unplugged gadget not bound on attempt 0; retrying");
                    stopAllUsbTetheringLocked(true);
                }
                continue;
            }

            if (waitForTetherIpReady(netMode, targetFunc, 3200L)) {
                log("startUsbTetheringClean(" + netMode + ") READY (iface=" + targetIf
                        + ", ip=" + getIfaceIpv4(targetIf) + ", dhcp67=" + hasUdpPort67ForIface(targetIf) + ")");
                return true;
            }

            if (tetherType == TETHERING_NCM && Files.exists(Paths.get("/sys/class/net/ncm%d"))) {
                ensureNcmFunctionReady();
            }
            // Note: do NOT downgrade wantGlobalScope on slow host enumeration timeout;
            // only fall back to local scope if invokeStartTetheringOnce() itself returned an error.
            if (attempt == 0) {
                log("startUsbTetheringClean(" + netMode + ") attempt 0 missing IPv4/DHCP (ip='" + getIfaceIpv4(targetIf)
                        + "', up=" + isNetworkIfaceUp(targetIf)
                        + ", dhcp67=" + hasUdpPort67ForIface(targetIf)
                        + ", funcs=" + funcsToName(getCurrentFunctionsSafe())
                        + ", links=" + listConfigFunctionTargets() + "); resetting RequestTracker for retry");
                stopAllUsbTetheringLocked(true);
            } else {
                // Final attempt: NEVER tear down an already-bound gadget (e.g. RNDIS on macOS or slow host enumeration)
                log("startUsbTetheringClean(" + netMode + ") attempt 1 bound without IPv4 yet (ip='" + getIfaceIpv4(targetIf)
                        + "', udc='" + readTrim(GADGET_DIR + "/UDC")
                        + "', links=" + listConfigFunctionTargets() + "); preserving active tether gadget");
            }
        }
        return isPhysicalDeviceCableConnected()
                ? (isTetherFullyHealthyLocked(netMode) || isTetherGadgetBoundLocked(targetFunc))
                : isTetherGadgetBoundLocked(targetFunc);
    }

    private void applyAndroidFunctionsWithFallback(long targetFunc) {
        prepareConfigFsForHalIfUdcEmpty();
        setCurrentFunctionsSafe(targetFunc);
        long deadline = SystemClock.elapsedRealtime() + 1100L;
        while (SystemClock.elapsedRealtime() < deadline) {
            if (!readTrim(GADGET_DIR + "/UDC").isEmpty() && isExpectedHalFunctionLinked(targetFunc)) {
                return;
            }
            sleepQuiet(20L);
        }
        if (readTrim(GADGET_DIR + "/UDC").isEmpty() || !isExpectedHalFunctionLinked(targetFunc)) {
            log("Gadget not yet switched to " + targetFunc + " after setCurrentFunctions; invoking direct HAL fallback");
            prepareConfigFsForHalIfUdcEmpty();
            long halFunc = (targetFunc == FUNC_NONE)
                    ? (isNativeAdbReady() ? FUNC_ADB : FUNC_MTP)
                    : (isNativeAdbReady() ? (targetFunc | FUNC_ADB) : targetFunc);
            callHalSetFunctions(halFunc);
        }
    }

    /**
     * Enhanced self-heal: repairs empty UDC, dangling ffs.adb, stale mass_storage,
     * AND split-brain (e.g. UsbManager=charging(0) while ConfigFS still links gsi.rndis / ncm.gs6).
     */
    private String recoverBrokenAndroidGadgetIfNeeded(String reason) {
        synchronized (mUsbLock) {
            if (mVirtualDriveActive || mHidActive || mCompositeCustomActive || mTransitioning) return "Virtual drive/HID/composite active; skip heal";
            if (!readKernelActiveLuns().isEmpty()) return "LUN file active; skip heal";

            String udc = readTrim(GADGET_DIR + "/UDC");
            if (udc.isEmpty() && isAltDusbTransitioning()) {
                return "AltDusB USB transition in progress; skip heal";
            }
            long curFuncs = getCurrentFunctionsSafe();
            String links = listConfigFunctionTargets().toString();
            boolean brokenAdb = isNativeAdbLinkedInConfig() && !isNativeAdbReady();
            boolean staleMsc = isStorageFunctionLinked() || isHidLinked();
            boolean splitBrainTether = (curFuncs == FUNC_NONE)
                    && ((links.contains("rndis") && !isNetworkIfaceUp("rndis0"))
                    || (links.contains("ncm") && !isNetworkIfaceUp("ncm0")));

            if (!udc.isEmpty() && !brokenAdb && !staleMsc && !splitBrainTether) {
                return "USB gadget healthy (no repair needed)";
            }

            log("Recovering Android USB gadget (reason=" + reason + ", udc='" + udc
                    + "', brokenAdb=" + brokenAdb + ", staleMsc=" + staleMsc
                    + ", splitBrain=" + splitBrainTether + ")");
            resumeGadgetHal();
            if (!udc.isEmpty()) {
                unbindUdcAndSettle();
            }
            releaseAltDusbLinkAndWaitLocked();
            clearConfigFunctionLinks();
            deletePathSilent(OS_DESC_LINK);
            destroyUnusedKernelNetFunctionsLocked();
            if (staleMsc) {
                stopFfsStorageEngine(true, true);
                stopFfsHidEngine(true, true);
            }

            long halFunc;
            if ((curFuncs & FUNC_RNDIS) != 0) {
                halFunc = FUNC_RNDIS;
            } else if ((curFuncs & FUNC_NCM) != 0) {
                ensureNcmFunctionReady();
                halFunc = FUNC_NCM;
            } else if ((curFuncs & FUNC_PTP) != 0) {
                halFunc = FUNC_PTP;
            } else if ((curFuncs & FUNC_MIDI) != 0) {
                halFunc = FUNC_MIDI;
            } else if ((curFuncs & FUNC_MTP) != 0) {
                halFunc = FUNC_MTP;
            } else {
                halFunc = isNativeAdbReady() ? FUNC_ADB : FUNC_MTP;
            }
            if (isNativeAdbReady()) {
                halFunc |= FUNC_ADB;
            }
            callHalSetFunctions(halFunc);
            String msg = "Recovered USB gadget (UDC=" + readTrim(GADGET_DIR + "/UDC") + ")";
            log(msg);
            return msg;
        }
    }

    private void prepareConfigFsForHalIfUdcEmpty() {
        if (readTrim(GADGET_DIR + "/UDC").isEmpty()) {
            deletePathSilent(OS_DESC_LINK);
            if (isStorageFunctionLinked() || isHidLinked() || (isNativeAdbLinkedInConfig() && !isNativeAdbReady())) {
                releaseAltDusbLinkAndWaitLocked();
                clearConfigFunctionLinks();
            }
        }
    }

    // ==================== Configurable Image Directories (DriveDroid-style) ====================

    private void loadDirsConfig() {
        synchronized (mDirsLock) {
            mImageDirs = new ArrayList<>(Arrays.asList(DEFAULT_IMAGE_DIRS));
            mDefaultImageDir = "/sdcard/GhostPort";
            mScanRecursive = true;
            File f = new File(DIRS_CONFIG_PATH);
            boolean migrated = false;
            if (!f.isFile()) {
                File legacyUsbDeck = new File(LEGACY_USBDECK_DIRS_CONFIG_PATH);
                File legacyOld = new File(LEGACY_DIRS_CONFIG_PATH);
                if (legacyUsbDeck.isFile()) {
                    f = legacyUsbDeck;
                    migrated = true;
                } else if (legacyOld.isFile()) {
                    f = legacyOld;
                    migrated = true;
                } else {
                    return;
                }
            }
            try {
                Map<String, Object> cfg = JsonUtil.parseObject(readTrim(f.getAbsolutePath()));
                Object dl = cfg.get("dirs");
                if (dl instanceof List) {
                    List<String> loaded = new ArrayList<>();
                    for (Object o : (List<?>) dl) {
                        if (o == null) continue;
                        String norm = normalizeUserDir(String.valueOf(o));
                        if (norm != null && !loaded.contains(norm)) loaded.add(norm);
                    }
                    if (migrated && !loaded.contains("/sdcard/GhostPort")) {
                        loaded.add(0, "/sdcard/GhostPort");
                    }
                    if (!loaded.isEmpty()) mImageDirs = loaded;
                }
                String def = normalizeUserDir(JsonUtil.str(cfg, "default_dir", ""));
                if (def != null) mDefaultImageDir = def;
                else if (!mImageDirs.isEmpty()) mDefaultImageDir = mImageDirs.get(0);
                mScanRecursive = JsonUtil.bool(cfg, "recursive", true);
                if (migrated) {
                    saveDirsConfigLocked();
                    log("Migrated image dirs config from " + f.getAbsolutePath() + " -> " + DIRS_CONFIG_PATH
                            + " (" + mImageDirs.size() + " dirs, default=" + mDefaultImageDir + ")");
                } else {
                    log("Loaded image dirs config (" + mImageDirs.size() + " dirs, default=" + mDefaultImageDir + ", recursive=" + mScanRecursive + ")");
                }
            } catch (Throwable t) {
                log("loadDirsConfig note: " + t);
            }
        }
    }

    private void saveDirsConfigLocked() {
        Map<String, Object> cfg = new LinkedHashMap<>();
        cfg.put("dirs", new ArrayList<>(mImageDirs));
        cfg.put("default_dir", mDefaultImageDir);
        cfg.put("recursive", mScanRecursive);
        writeFileText(DIRS_CONFIG_PATH, JsonUtil.stringify(cfg));
    }

    private Map<String, Object> buildDirsConfigMap() {
        synchronized (mDirsLock) {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("dirs", new ArrayList<>(mImageDirs));
            m.put("default_dir", mDefaultImageDir);
            m.put("recursive", mScanRecursive);
            return m;
        }
    }

    private String normalizeUserDir(String raw) {
        if (raw == null) return null;
        String s = raw.trim();
        while (s.length() > 1 && s.endsWith("/")) s = s.substring(0, s.length() - 1);
        if (s.isEmpty()) return null;
        String kp = toKernelPath(s);
        try {
            String canon = new File(kp).getCanonicalPath();
            if (!isAllowedImageDir(canon)) return null;
            return toDisplayPath(canon);
        } catch (IOException e) {
            return null;
        }
    }

    private Map<String, Object> updateDirsConfig(Map<String, Object> req) {
        String action = JsonUtil.str(req, "action", "").trim().toLowerCase(Locale.ROOT);
        synchronized (mDirsLock) {
            String msg;
            if ("reset".equals(action)) {
                mImageDirs = new ArrayList<>(Arrays.asList(DEFAULT_IMAGE_DIRS));
                mDefaultImageDir = "/sdcard/GhostPort";
                mScanRecursive = true;
                msg = "已恢复默认镜像目录列表";
            } else if ("add".equals(action)) {
                String raw = JsonUtil.str(req, "path", "");
                String norm = normalizeUserDir(raw);
                if (norm == null) {
                    throw new IllegalArgumentException("目录路径无效或超出允许范围: " + raw);
                }
                File dir = new File(toKernelPath(norm));
                if (!dir.exists()) {
                    dir.mkdirs();
                    if (dir.getAbsolutePath().startsWith("/data/media/0/")) {
                        execQuiet("/system/bin/chown", "media_rw:media_rw", dir.getAbsolutePath());
                        execQuiet("/system/bin/chmod", "0775", dir.getAbsolutePath());
                    }
                }
                if (!dir.isDirectory()) {
                    throw new IllegalArgumentException("路径不是文件夹: " + norm);
                }
                if (!mImageDirs.contains(norm)) {
                    mImageDirs.add(0, norm);
                }
                if (JsonUtil.bool(req, "set_default", false)) {
                    mDefaultImageDir = norm;
                }
                msg = "已添加目录: " + norm;
            } else if ("remove".equals(action)) {
                String raw = JsonUtil.str(req, "path", "");
                String norm = normalizeUserDir(raw);
                if (norm == null) norm = raw.trim();
                mImageDirs.remove(norm);
                if (mImageDirs.isEmpty()) {
                    mImageDirs.add("/sdcard/GhostPort");
                }
                if (norm.equals(mDefaultImageDir)) {
                    mDefaultImageDir = mImageDirs.get(0);
                }
                msg = "已移除目录: " + norm;
            } else if ("set_default".equals(action)) {
                String raw = JsonUtil.str(req, "path", "");
                String norm = normalizeUserDir(raw);
                if (norm == null) {
                    throw new IllegalArgumentException("目录路径无效: " + raw);
                }
                if (!mImageDirs.contains(norm)) {
                    mImageDirs.add(0, norm);
                }
                mDefaultImageDir = norm;
                msg = "已设为默认目录: " + norm;
            } else if ("set_recursive".equals(action)) {
                mScanRecursive = JsonUtil.bool(req, "recursive", true);
                msg = mScanRecursive ? "已开启子目录递归扫描" : "已关闭子目录扫描（仅扫所选目录）";
            } else {
                // Full replace
                Object dirsObj = req.get("dirs");
                if (dirsObj instanceof List) {
                    List<String> next = new ArrayList<>();
                    for (Object o : (List<?>) dirsObj) {
                        if (o == null) continue;
                        String norm = normalizeUserDir(String.valueOf(o));
                        if (norm != null && !next.contains(norm)) next.add(norm);
                    }
                    if (next.isEmpty()) {
                        throw new IllegalArgumentException("至少需要保留一个有效镜像目录");
                    }
                    mImageDirs = next;
                }
                if (req.containsKey("default_dir")) {
                    String norm = normalizeUserDir(JsonUtil.str(req, "default_dir", ""));
                    if (norm != null) {
                        mDefaultImageDir = norm;
                        if (!mImageDirs.contains(norm)) mImageDirs.add(0, norm);
                    }
                }
                if (!mImageDirs.contains(mDefaultImageDir) && !mImageDirs.isEmpty()) {
                    mDefaultImageDir = mImageDirs.get(0);
                }
                if (req.containsKey("recursive")) {
                    mScanRecursive = JsonUtil.bool(req, "recursive", mScanRecursive);
                }
                msg = "已更新镜像目录配置";
            }
            saveDirsConfigLocked();
            log("Updated dirs config: " + msg + " -> " + mImageDirs);
            Map<String, Object> out = buildDirsConfigMap();
            out.put("message", msg);
            return out;
        }
    }

    private Map<String, Object> browseDirectory(String rawPath) {
        String norm = normalizeUserDir(rawPath == null || rawPath.isEmpty() ? "/sdcard" : rawPath);
        if (norm == null) {
            throw new IllegalArgumentException("目录不在允许浏览范围内: " + rawPath);
        }
        String kPath = toKernelPath(norm);
        File dir = new File(kPath);
        if (!dir.isDirectory()) {
            throw new IllegalArgumentException("目录不存在: " + norm);
        }

        List<String> configuredSnapshot;
        synchronized (mDirsLock) {
            configuredSnapshot = new ArrayList<>(mImageDirs);
        }

        List<Map<String, Object>> subdirs = new ArrayList<>();
        int curImgCount = 0;
        File[] children = dir.listFiles();
        if (children != null) {
            Arrays.sort(children, (a, b) -> a.getName().compareToIgnoreCase(b.getName()));
            for (File ch : children) {
                String nm = ch.getName();
                if (nm.startsWith(".")) continue;
                if (ch.isFile()) {
                    if (hasImageExtension(nm)) curImgCount++;
                } else if (ch.isDirectory()) {
                    if ("Android".equals(nm) && "/sdcard".equals(norm)) continue;
                    String chDisp = toDisplayPath(ch.getAbsolutePath());
                    Map<String, Object> dm = new LinkedHashMap<>();
                    dm.put("name", nm);
                    dm.put("path", chDisp);
                    dm.put("image_count", countImmediateImages(ch));
                    dm.put("configured", configuredSnapshot.contains(chDisp));
                    subdirs.add(dm);
                }
            }
        }

        String parentDisp = null;
        if (!"/sdcard".equals(norm) && !"/data/local/tmp".equals(norm)) {
            File p = dir.getParentFile();
            if (p != null) {
                try {
                    String pc = p.getCanonicalPath();
                    if (isAllowedImageDir(pc)) parentDisp = toDisplayPath(pc);
                } catch (IOException ignored) {
                }
            }
        }

        Map<String, Object> res = new LinkedHashMap<>();
        res.put("current", norm);
        res.put("parent", parentDisp);
        res.put("current_image_count", curImgCount);
        res.put("current_configured", configuredSnapshot.contains(norm));
        res.put("subdirs", subdirs);
        return res;
    }

    private static boolean hasImageExtension(String name) {
        String lower = name.toLowerCase(Locale.ROOT);
        for (String ext : IMAGE_EXTS) {
            if (lower.endsWith(ext)) return true;
        }
        return false;
    }

    private static int countImmediateImages(File dir) {
        File[] list = dir.listFiles();
        if (list == null) return 0;
        int cnt = 0;
        for (File f : list) {
            if (f.isFile() && !f.getName().startsWith(".") && hasImageExtension(f.getName())) {
                cnt++;
            }
        }
        return cnt;
    }

    // ==================== Image Scanning, Creation & Formatting ====================

    private List<Map<String, Object>> scanDiskImages(List<String> extraDirs) {
        Map<String, LunSpec> mountedByPath = new LinkedHashMap<>();
        for (LunSpec sp : getEffectiveActiveLuns()) {
            mountedByPath.put(sp.kernelPath, sp);
        }

        List<String> dirs;
        int maxDepth;
        synchronized (mDirsLock) {
            dirs = new ArrayList<>(mImageDirs);
            maxDepth = mScanRecursive ? 2 : 0;
        }
        if (extraDirs != null) dirs.addAll(extraDirs);

        Map<String, Map<String, Object>> dedup = new LinkedHashMap<>();
        for (String d : dirs) {
            String kDir = toKernelPath(d);
            File dir = new File(kDir);
            if (!dir.isDirectory()) continue;
            scanDirRecursive(dir, 0, maxDepth, dedup, mountedByPath);
        }

        // Also include any currently mounted file image even if outside configured dirs (skip mounted folders)
        for (LunSpec sp : mountedByPath.values()) {
            if (!dedup.containsKey(sp.kernelPath)) {
                File f = new File(sp.kernelPath);
                if (f.isFile()) {
                    dedup.put(sp.kernelPath, imageEntryMap(f, sp));
                }
            }
        }

        List<Map<String, Object>> result = new ArrayList<>(dedup.values());
        result.sort((a, b) -> {
            int la = JsonUtil.numInt(a, "mounted_lun", 99);
            int lb = JsonUtil.numInt(b, "mounted_lun", 99);
            if (la != lb) return Integer.compare(la, lb);
            return Long.compare(JsonUtil.numLong(b, "mtime", 0L), JsonUtil.numLong(a, "mtime", 0L));
        });
        return result;
    }

    private void scanDirRecursive(File dir, int depth, int maxDepth,
                                  Map<String, Map<String, Object>> out,
                                  Map<String, LunSpec> mountedByPath) {
        File[] files = dir.listFiles();
        if (files == null) return;
        for (File f : files) {
            String name = f.getName();
            if (name.startsWith(".")) continue;
            if (f.isDirectory()) {
                if (depth < maxDepth && !"Android".equals(name)) {
                    scanDirRecursive(f, depth + 1, maxDepth, out, mountedByPath);
                }
                continue;
            }
            if (!f.isFile() || !hasImageExtension(name)) continue;
            try {
                String canon = f.getCanonicalPath();
                if (!out.containsKey(canon)) {
                    out.put(canon, imageEntryMap(f, mountedByPath.get(canon)));
                }
            } catch (IOException ignored) {
            }
        }
    }

    private static boolean[] probeImageSignature(File f) {
        // returns [hasMbr, isOptical]
        boolean hasMbr = false;
        boolean isOptical = false;
        try (RandomAccessFile raf = new RandomAccessFile(f, "r")) {
            long len = raf.length();
            if (len >= 512) {
                byte[] mbr = new byte[512];
                raf.readFully(mbr);
                hasMbr = ((mbr[510] & 0xFF) == 0x55 && (mbr[511] & 0xFF) == 0xAA);
            }
            if (len >= 34816) {
                // Inspect LBA 16..20 (offset 32768..43008) for ISO9660 CD001 or UDF BEA01/NSR02/NSR03
                int probeLen = (int) Math.min(10240L, len - 32768L);
                byte[] buf = new byte[probeLen];
                raf.seek(32768L);
                raf.readFully(buf);
                for (int off = 0; off + 6 <= probeLen; off += 2048) {
                    String sig = new String(buf, off + 1, 5, StandardCharsets.US_ASCII);
                    if ("CD001".equals(sig) || "BEA01".equals(sig) || "NSR02".equals(sig) || "NSR03".equals(sig)) {
                        isOptical = true;
                        break;
                    }
                }
            }
        } catch (Throwable ignored) {
        }
        return new boolean[]{hasMbr, isOptical};
    }

    private Map<String, Object> imageEntryMap(File f, LunSpec mounted) {
        String canon;
        try { canon = f.getCanonicalPath(); } catch (IOException e) { canon = f.getAbsolutePath(); }
        long size = f.length();
        boolean isIso = f.getName().toLowerCase(Locale.ROOT).endsWith(".iso");
        boolean[] sig = probeImageSignature(f);
        boolean hasMbr = sig[0];
        boolean isOptical = sig[1];
        boolean exceedsCdromCap = size > KERNEL_CDROM_MAX_BYTES;
        String recommendedMode = (isOptical && !hasMbr) ? "fat32" : "hdd";

        File parentFile = f.getParentFile();
        String dirDisp = parentFile != null ? toDisplayPath(parentFile.getAbsolutePath()) : "";

        Map<String, Object> m = new LinkedHashMap<>();
        m.put("name", f.getName());
        m.put("path", toDisplayPath(canon));
        m.put("dir", dirDisp);
        m.put("kernel_path", canon);
        m.put("size", size);
        m.put("mtime", f.lastModified());
        m.put("is_iso", isIso);
        m.put("has_mbr", hasMbr);
        m.put("is_optical", isOptical);
        m.put("exceeds_cdrom_cap", exceedsCdromCap);
        m.put("recommended_mode", recommendedMode);
        m.put("mounted_lun", mounted != null ? mounted.lun : -1);
        m.put("mounted_mode", mounted != null ? mounted.driveMode : "");
        m.put("mounted_cdrom", mounted != null && mounted.cdrom);
        m.put("mounted_ro", mounted != null && mounted.ro);
        return m;
    }

    private Map<String, Object> createDiskImage(String rawPath, long sizeMb, String fs, String label) {
        if (sizeMb < 4 || sizeMb > 32768) {
            throw new IllegalArgumentException("Image size must be between 4 MB and 32768 MB");
        }
        if (rawPath == null || rawPath.trim().isEmpty()) {
            throw new IllegalArgumentException("File name or path is required");
        }
        String p = rawPath.trim();
        if (!p.contains("/")) {
            String defDir;
            synchronized (mDirsLock) { defDir = mDefaultImageDir; }
            p = defDir + "/" + p;
        }
        if (!p.toLowerCase(Locale.ROOT).endsWith(".img") && !p.toLowerCase(Locale.ROOT).endsWith(".raw")) {
            p = p + ".img";
        }
        String kernelPath = toKernelPath(p);
        File target = new File(kernelPath);
        File parent = target.getParentFile();
        if (parent != null && !parent.exists()) {
            parent.mkdirs();
            if (parent.getAbsolutePath().startsWith("/data/media/0")) {
                execQuiet("/system/bin/chown", "media_rw:media_rw", parent.getAbsolutePath());
                execQuiet("/system/bin/chmod", "0775", parent.getAbsolutePath());
            }
        }
        String canon;
        try {
            canon = target.getCanonicalPath();
        } catch (IOException e) {
            throw new IllegalArgumentException("Invalid target path: " + rawPath);
        }
        if (!isAllowedImagePath(canon)) {
            throw new IllegalArgumentException("Target path outside allowed directories");
        }
        if (target.exists()) {
            throw new IllegalArgumentException("File already exists: " + toDisplayPath(canon));
        }

        String safeLabel = (label == null ? "GHOSTPORT" : label).replaceAll("[^A-Za-z0-9_\\-]", "").toUpperCase(Locale.ROOT);
        if (safeLabel.isEmpty()) safeLabel = "GHOSTPORT";
        if (safeLabel.length() > 11) safeLabel = safeLabel.substring(0, 11);

        long bytes = sizeMb * 1024L * 1024L;
        CmdRes tr = runCmd(20_000L, "/system/bin/truncate", "-s", String.valueOf(bytes), canon);
        if (tr.code != 0) {
            target.delete();
            throw new RuntimeException("truncate failed: " + tr.out);
        }

        String actualFs = fs;
        CmdRes fmt = new CmdRes(0, "raw");
        if ("fat32".equals(fs) || "fat16".equals(fs) || "vfat".equals(fs)) {
            String bits = ("fat16".equals(fs) || sizeMb < 34) ? "16" : "32";
            actualFs = "fat" + bits;
            CmdRes lo = runCmd(10_000L, "/system/bin/losetup", "-f", "--show", canon);
            String loopDev = (lo.code == 0) ? lo.out.trim() : "";
            if (!loopDev.startsWith("/dev/block/loop") && !loopDev.startsWith("/dev/loop")) {
                // Fallback for toybox losetup without --show: find free loop manually
                CmdRes lf = runCmd(5_000L, "/system/bin/losetup", "-f");
                if (lf.code == 0 && lf.out.trim().startsWith("/dev/")) {
                    loopDev = lf.out.trim();
                    CmdRes la = runCmd(10_000L, "/system/bin/losetup", loopDev, canon);
                    if (la.code != 0) loopDev = "";
                }
            }
            if (!loopDev.isEmpty()) {
                try {
                    if ("32".equals(bits) && sizeMb < 260) {
                        fmt = runCmd(30_000L, "/system/bin/newfs_msdos", "-F", "32", "-c", "1", "-L", safeLabel, loopDev);
                    } else {
                        fmt = runCmd(30_000L, "/system/bin/newfs_msdos", "-F", bits, "-L", safeLabel, loopDev);
                    }
                } finally {
                    runCmd(5_000L, "/system/bin/losetup", "-d", loopDev);
                }
            } else {
                long sectors = bytes / 512L;
                fmt = runCmd(30_000L, "/system/bin/newfs_msdos", "-F", bits, "-S", "512",
                        "-s", String.valueOf(sectors), "-h", "64", "-u", "32", "-L", safeLabel, canon);
            }
        } else if ("exfat".equals(fs)) {
            fmt = runCmd(30_000L, "/system/bin/mkfs.exfat", "-L", safeLabel, canon);
        } else if ("ext4".equals(fs)) {
            fmt = runCmd(30_000L, "/system/bin/mke2fs", "-t", "ext4", "-F", "-L", safeLabel, canon);
        } else if (!"raw".equals(fs)) {
            target.delete();
            throw new IllegalArgumentException("Unsupported filesystem: " + fs);
        }

        if (fmt.code != 0) {
            target.delete();
            throw new RuntimeException("Format (" + actualFs + ") failed: " + fmt.out);
        }

        if (canon.startsWith("/data/media/0/")) {
            execQuiet("/system/bin/chown", "media_rw:media_rw", canon);
            execQuiet("/system/bin/chmod", "0664", canon);
        }
        log("Created disk image " + canon + " (" + sizeMb + " MB, fs=" + actualFs + ", label=" + safeLabel + ")");

        Map<String, Object> out = new LinkedHashMap<>();
        out.put("path", toDisplayPath(canon));
        out.put("kernel_path", canon);
        out.put("size_mb", sizeMb);
        out.put("fs", actualFs);
        out.put("label", safeLabel);
        return out;
    }

    private void deleteDiskImage(String rawPath) {
        if (rawPath == null || rawPath.isEmpty()) {
            throw new IllegalArgumentException("Path required");
        }
        String kernelPath = toKernelPath(rawPath);
        File target = new File(kernelPath);
        String canon;
        try {
            canon = target.getCanonicalPath();
        } catch (IOException e) {
            throw new IllegalArgumentException("Invalid path");
        }
        if (!isAllowedImagePath(canon)) {
            throw new IllegalArgumentException("Path outside allowed directories");
        }
        for (LunSpec sp : getEffectiveActiveLuns()) {
            if (canon.equals(sp.kernelPath)) {
                throw new IllegalArgumentException("Image is currently mounted on LUN " + sp.lun + "; unmount first");
            }
        }
        if (!target.exists() || !target.isFile()) {
            throw new IllegalArgumentException("File not found");
        }
        if (!target.delete()) {
            throw new RuntimeException("Failed to delete " + canon);
        }
        log("Deleted disk image " + canon);
    }

    // ==================== Official Ventoy Payload Manager ====================

    private static boolean isVentoyPayloadReady() {
        File boot = new File(VENTOY_DIR, "boot.img");
        File core = new File(VENTOY_DIR, "core.img");
        File efi = new File(VENTOY_DIR, "ventoy.disk.img");
        return boot.isFile() && boot.length() >= 446L
                && core.isFile() && core.length() >= 1024L
                && efi.isFile() && efi.length() == VENTOY_EFI_BYTES;
    }

    private static String getVentoyVersion() {
        if (!isVentoyPayloadReady()) return "";
        String v = readTrim(VENTOY_DIR + "/version.txt");
        return v.isEmpty() ? "installed" : v;
    }

    private String resolveLatestVentoyDownloadUrl() {
        HttpURLConnection conn = null;
        try {
            URL u = new URL("https://api.github.com/repos/ventoy/Ventoy/releases/latest");
            conn = (HttpURLConnection) u.openConnection();
            conn.setRequestMethod("GET");
            conn.setConnectTimeout(10_000);
            conn.setReadTimeout(12_000);
            conn.setInstanceFollowRedirects(true);
            conn.setRequestProperty("User-Agent", "GhostPort/" + VERSION);
            conn.setRequestProperty("Accept", "application/vnd.github+json");
            if (conn.getResponseCode() == 200) {
                ByteArrayOutputStream baos = new ByteArrayOutputStream();
                try (InputStream is = conn.getInputStream()) {
                    byte[] buf = new byte[4096];
                    int n;
                    while ((n = is.read(buf)) != -1) baos.write(buf, 0, n);
                }
                Map<String, Object> rel = JsonUtil.parseObject(new String(baos.toByteArray(), StandardCharsets.UTF_8));
                Object assetsObj = rel.get("assets");
                if (assetsObj instanceof List) {
                    for (Object item : (List<?>) assetsObj) {
                        if (!(item instanceof Map)) continue;
                        @SuppressWarnings("unchecked")
                        Map<String, Object> a = (Map<String, Object>) item;
                        String name = JsonUtil.str(a, "name", "");
                        String dl = JsonUtil.str(a, "browser_download_url", "");
                        if (name.endsWith("-linux.tar.gz") && !dl.isEmpty()) {
                            return dl;
                        }
                    }
                }
            }
        } catch (Throwable t) {
            log("resolveLatestVentoyDownloadUrl fallback (" + t + ")");
        } finally {
            if (conn != null) conn.disconnect();
        }
        return VENTOY_FALLBACK_URL;
    }

    private void downloadUrlToFile(String startUrl, File dest) throws IOException {
        String currentUrl = startUrl;
        for (int hop = 0; hop < 6; hop++) {
            HttpURLConnection conn = (HttpURLConnection) new URL(currentUrl).openConnection();
            conn.setRequestMethod("GET");
            conn.setConnectTimeout(15_000);
            conn.setReadTimeout(120_000);
            conn.setInstanceFollowRedirects(false);
            conn.setRequestProperty("User-Agent", "GhostPort/" + VERSION);
            try {
                int code = conn.getResponseCode();
                if (code == 301 || code == 302 || code == 303 || code == 307 || code == 308) {
                    String loc = conn.getHeaderField("Location");
                    if (loc == null || loc.isEmpty()) {
                        throw new IOException("Redirect without Location header");
                    }
                    currentUrl = new URL(new URL(currentUrl), loc).toString();
                    continue;
                }
                if (code != 200) {
                    throw new IOException("HTTP " + code + " from " + currentUrl);
                }
                try (InputStream is = new BufferedInputStream(conn.getInputStream(), 32768);
                     OutputStream os = new BufferedOutputStream(new FileOutputStream(dest), 32768)) {
                    byte[] buf = new byte[32768];
                    int n;
                    while ((n = is.read(buf)) != -1) {
                        os.write(buf, 0, n);
                    }
                }
                return;
            } finally {
                conn.disconnect();
            }
        }
        throw new IOException("Too many HTTP redirects downloading Ventoy");
    }

    private String installVentoyPayload(String rawSource) {
        if (!new File(ENGINE_BIN).canExecute()) {
            throw new IllegalStateException("GhostPort Go 引擎二进制缺失: " + ENGINE_BIN);
        }
        File vdir = new File(VENTOY_DIR);
        if (!vdir.exists() && !vdir.mkdirs()) {
            throw new RuntimeException("无法创建 Ventoy 目录: " + VENTOY_DIR);
        }
        String src = rawSource == null ? "" : rawSource.trim();
        File localArchive;
        boolean deleteAfter = false;

        if (src.isEmpty() || "auto".equalsIgnoreCase(src) || src.startsWith("http://") || src.startsWith("https://")) {
            String url = (src.startsWith("http://") || src.startsWith("https://")) ? src : resolveLatestVentoyDownloadUrl();
            log("Downloading official Ventoy archive: " + url);
            localArchive = new File(VENTOY_DIR, ".ventoy_dl.tmp");
            try {
                downloadUrlToFile(url, localArchive);
            } catch (IOException e) {
                deletePathSilent(localArchive.getAbsolutePath());
                throw new RuntimeException("下载官方 Ventoy 失败: " + e.getMessage(), e);
            }
            deleteAfter = true;
        } else {
            String kPath = toKernelPath(src);
            File f = new File(kPath);
            String canon;
            try {
                canon = f.getCanonicalPath();
            } catch (IOException e) {
                throw new IllegalArgumentException("无效路径: " + src);
            }
            boolean allowed = isAllowedImagePath(canon)
                    || canon.startsWith(APP_DATA_DIR + "/cache/")
                    || canon.startsWith(APP_DATA_DIR + "/files/");
            if (!allowed) {
                throw new IllegalArgumentException("路径不在允许范围内: " + src);
            }
            if (!f.isFile() || f.length() < 1024L) {
                throw new IllegalArgumentException("Ventoy 压缩包不存在或已损坏: " + src);
            }
            localArchive = f;
            deleteAfter = canon.startsWith(APP_DATA_DIR + "/cache/");
        }

        try {
            CmdRes r = runCmd(90_000L, ENGINE_BIN, "--install-ventoy", localArchive.getAbsolutePath(), "--ventoy-dir", VENTOY_DIR);
            if (r.code != 0) {
                throw new RuntimeException("安装 Ventoy 核心失败: " + extractConciseEngineError(r.out));
            }
            if (!isVentoyPayloadReady()) {
                throw new RuntimeException("Ventoy 核心解压校验未通过，请确认压缩包完整");
            }
            String ver = getVentoyVersion();
            log("Installed official Ventoy core v" + ver + " into " + VENTOY_DIR);
            return ver;
        } finally {
            if (deleteAfter) {
                deletePathSilent(localArchive.getAbsolutePath());
            }
        }
    }

    // ==================== Charging Suspend Control ====================

    private void setChargeSuspended(boolean suspend) {
        if (suspend) {
            clearMcaMaxUsbCurrent();
        }
        String val = suspend ? "1" : "0";
        if (new File(MCA_INPUT_SUSPEND).exists()) {
            writeFileStrict(MCA_INPUT_SUSPEND, "ghostport buck " + val);
            if (!suspend && isChargeSuspended()) {
                // Clear any legacy usbdeck voter left over from pre-GhostPort versions
                writeSilent(MCA_INPUT_SUSPEND, "usbdeck buck 0");
            }
            log("Set Xiaomi MCA input_suspend='ghostport buck " + val + "' (suspend_status=" + readTrim(MCA_SUSPEND_STATUS) + ")");
            return;
        }
        for (String cand : new String[]{
                "/sys/class/power_supply/battery/input_suspend",
                "/sys/class/qcom-battery/input_suspend"
        }) {
            if (new File(cand).exists()) {
                writeFileStrict(cand, val);
                log("Set " + cand + "=" + val);
                return;
            }
        }
        throw new IllegalStateException("No supported charging suspend sysfs node found");
    }

    private boolean isChargeSuspended() {
        if (new File(MCA_SUSPEND_STATUS).exists()) {
            return "1".equals(readTrim(MCA_SUSPEND_STATUS));
        }
        for (String cand : new String[]{
                "/sys/class/power_supply/battery/input_suspend",
                "/sys/class/qcom-battery/input_suspend"
        }) {
            if (new File(cand).exists()) {
                return "1".equals(readTrim(cand));
            }
        }
        return false;
    }

    // ==================== Xiaomi MCA SDP Max-Current Boost ====================

    private File resolveMcaVotableDir() {
        File sysDbg = new File("/sys/kernel/debug/business-votable");
        if (sysDbg.isDirectory()) return sysDbg;
        File localDbg = new File(MCA_DEBUGFS_MNT + "/business-votable");
        if (localDbg.isDirectory()) return localDbg;
        try {
            File mnt = new File(MCA_DEBUGFS_MNT);
            if (!mnt.isDirectory()) mnt.mkdirs();
            Process p = new ProcessBuilder("mount", "-t", "debugfs", "none", MCA_DEBUGFS_MNT)
                    .redirectErrorStream(true).start();
            p.waitFor();
        } catch (Throwable ignored) {}
        return localDbg.isDirectory() ? localDbg : null;
    }

    private void scheduleMcaMaxUsbCurrent(final boolean superSpeed) {
        final long gen = sMcaBoostGen.incrementAndGet();
        Thread t = new Thread(() -> {
            try {
                // Wait for USB host enumeration and charger type detection to settle
                Thread.sleep(1500L);
                if (sMcaBoostGen.get() != gen) return;
                if (isChargeSuspended()) return;
                if (!"1".equals(readTrim("/sys/class/power_supply/usb/online"))) return;
                // Only boost ordinary PC SDP ports; never interfere with PD / QC / DCP / Mi-Turbo adapters
                String realType = readTrim("/sys/class/qcom-battery/real_type");
                if (!"SDP".equalsIgnoreCase(realType)) return;

                File votableDir = resolveMcaVotableDir();
                if (votableDir == null) return;
                File buck5vIn = new File(votableDir, "buck_5v_in");
                File buck5vIch = new File(votableDir, "buck_5v_ich");
                if (!buck5vIn.isDirectory() || !buck5vIch.isDirectory()) return;

                int targetInMa = superSpeed ? 1500 : 900;
                int targetIchMa = superSpeed ? 2000 : 1200;
                writeSilent(buck5vIn.getAbsolutePath() + "/force_val", String.valueOf(targetInMa));
                writeSilent(buck5vIn.getAbsolutePath() + "/force_active", "1");
                writeSilent(buck5vIch.getAbsolutePath() + "/force_val", String.valueOf(targetIchMa));
                writeSilent(buck5vIch.getAbsolutePath() + "/force_active", "1");
                mMcaCurrentBoosted = true;

                // VBUS droop safety check: if PC port droops below 4.6V, step back to safe USB 3.0 / 2.0 level
                Thread.sleep(2500L);
                if (sMcaBoostGen.get() != gen) return;
                long vbusUv = parseLongOrZero(readTrim("/sys/class/power_supply/usb/voltage_now"));
                if (vbusUv > 0L && vbusUv < 4600000L) {
                    int safeInMa = superSpeed ? 900 : 500;
                    int safeIchMa = superSpeed ? 1200 : 500;
                    writeSilent(buck5vIn.getAbsolutePath() + "/force_val", String.valueOf(safeInMa));
                    writeSilent(buck5vIn.getAbsolutePath() + "/force_active", "1");
                    writeSilent(buck5vIch.getAbsolutePath() + "/force_val", String.valueOf(safeIchMa));
                    writeSilent(buck5vIch.getAbsolutePath() + "/force_active", "1");
                    log("MCA SDP current boost stepped down due to VBUS droop (" + (vbusUv / 1000L)
                            + "mV): buck_5v_in=" + safeInMa + "mA, buck_5v_ich=" + safeIchMa + "mA");
                } else {
                    long ibusUa = parseLongOrZero(readTrim("/sys/class/power_supply/usb/current_now"));
                    log("MCA SDP current boost active: buck_5v_in=" + targetInMa + "mA, buck_5v_ich=" + targetIchMa
                            + "mA (vbus=" + (vbusUv / 1000L) + "mV, ibus=" + (ibusUa / 1000L) + "mA)");
                }
            } catch (Throwable err) {
                log("scheduleMcaMaxUsbCurrent note: " + err);
            }
        }, "gp-mca-boost");
        t.setDaemon(true);
        t.start();
    }

    private void clearMcaMaxUsbCurrent() {
        sMcaBoostGen.incrementAndGet();
        if (!mMcaCurrentBoosted) return;
        mMcaCurrentBoosted = false;
        for (String base : new String[]{"/sys/kernel/debug/business-votable", MCA_DEBUGFS_MNT + "/business-votable"}) {
            File inAct = new File(base + "/buck_5v_in/force_active");
            File ichAct = new File(base + "/buck_5v_ich/force_active");
            if (inAct.exists()) writeSilent(inAct.getAbsolutePath(), "0");
            if (ichAct.exists()) writeSilent(ichAct.getAbsolutePath(), "0");
        }
    }

    private static long parseLongOrZero(String s) {
        if (s == null || s.isEmpty()) return 0L;
        try {
            return Long.parseLong(s.trim());
        } catch (NumberFormatException ignored) {
            return 0L;
        }
    }

    // ==================== Direct HAL & Framework Binder Helpers ====================

    private boolean callHalSetFunctions(long halFuncs) {
        try {
            IBinder b = ServiceManager.getService(USB_GADGET_AIDL);
            if (b == null) {
                log("callHalSetFunctions: IUsbGadget service not found");
                return false;
            }
            IUsbGadget gadget = IUsbGadget.Stub.asInterface(b);
            CountDownLatch latch = new CountDownLatch(1);
            final int[] cbStatus = new int[]{-99};
            long txId = sHalTxId.incrementAndGet();

            IUsbGadgetCallback cb = new IUsbGadgetCallback.Stub() {
                @Override
                public void setCurrentUsbFunctionsCb(long functions, int status, long transactionId) {
                    cbStatus[0] = status;
                    latch.countDown();
                }

                @Override
                public void getCurrentUsbFunctionsCb(long functions, int status, long transactionId) {}

                @Override
                public void getUsbSpeedCb(int speed, long transactionId) {}

                @Override
                public void resetCb(int status, long transactionId) {}

                @Override
                public int getInterfaceVersion() { return 1; }

                @Override
                public String getInterfaceHash() {
                    return "cb628c69682659911bca5c1d04042adba7f0de4b";
                }
            };

            gadget.setCurrentUsbFunctions(halFuncs, cb, 2500L, txId);
            boolean ok = latch.await(2800L, TimeUnit.MILLISECONDS);
            log("HAL setCurrentUsbFunctions(" + halFuncs + ", tx=" + txId + ") waited=" + ok
                    + " status=" + cbStatus[0] + " UDC=" + readTrim(GADGET_DIR + "/UDC"));
            return ok && cbStatus[0] == 0;
        } catch (Throwable t) {
            log("callHalSetFunctions(" + halFuncs + ") error: " + t);
            return false;
        }
    }

    private IUsbManager getUsbService() {
        IBinder b = ServiceManager.getService("usb");
        return b != null ? IUsbManager.Stub.asInterface(b) : null;
    }

    private TetheringManager getTetheringManager() {
        try {
            return mContext.getSystemService(TetheringManager.class);
        } catch (Throwable t) {
            checkDeadSystem(t);
            return null;
        }
    }

    private long getCurrentFunctionsSafe() {
        try {
            IUsbManager mgr = getUsbService();
            if (mgr != null) return mgr.getCurrentFunctions();
        } catch (Throwable t) {
            log("getCurrentFunctionsSafe error: " + t);
            checkDeadSystem(t);
        }
        return FUNC_NONE;
    }

    private void setCurrentFunctionsSafe(long funcs) {
        try {
            IUsbManager mgr = getUsbService();
            if (mgr != null) {
                int op = sOpId.incrementAndGet();
                mgr.setCurrentFunctions(funcs, op);
                log("IUsbManager.setCurrentFunctions(" + funcs + " [" + funcsToName(funcs) + "], op=" + op + ")");
            }
        } catch (Throwable t) {
            log("setCurrentFunctionsSafe(" + funcs + ") error: " + t);
            checkDeadSystem(t);
        }
    }

    private String detectCurrentAndroidMode() {
        long f = getCurrentFunctionsSafe();
        if ((f & FUNC_RNDIS) != 0 || isNetworkIfaceUp("rndis0")) return "rndis";
        if ((f & FUNC_NCM) != 0 || isNetworkIfaceUp("ncm0")) return "ncm";
        if ((f & FUNC_MTP) != 0) return "mtp";
        if ((f & FUNC_PTP) != 0) return "ptp";
        if ((f & FUNC_MIDI) != 0) return "midi";

        for (String target : listConfigFunctionTargets()) {
            if (target.contains("rndis") && isNetworkIfaceUp("rndis0")) return "rndis";
            if (target.contains("ncm") && isNetworkIfaceUp("ncm0")) return "ncm";
            if (target.contains("ptp")) return "ptp";
            if (target.contains("midi")) return "midi";
        }
        return "charging";
    }

    private static String funcsToName(long f) {
        if (f == 0L) return "charging(0)";
        try {
            Method m = UsbManager.class.getMethod("usbFunctionsToString", long.class);
            Object r = m.invoke(null, f);
            if (r != null) return r + "(" + f + ")";
        } catch (Throwable ignored) {
        }
        List<String> names = new ArrayList<>();
        if ((f & FUNC_MTP) != 0) names.add("mtp");
        if ((f & FUNC_PTP) != 0) names.add("ptp");
        if ((f & FUNC_RNDIS) != 0) names.add("rndis");
        if ((f & FUNC_NCM) != 0) names.add("ncm");
        if ((f & FUNC_MIDI) != 0) names.add("midi");
        if ((f & FUNC_ADB) != 0) names.add("adb");
        return (names.isEmpty() ? "custom" : String.join(",", names)) + "(" + f + ")";
    }

    // ==================== Popup, Screen & Cable Helpers ====================

    private boolean isScreenUnlocked() {
        try {
            PowerManager pm = mContext.getSystemService(PowerManager.class);
            KeyguardManager km = mContext.getSystemService(KeyguardManager.class);
            boolean interactive = (pm == null) || pm.isInteractive();
            boolean locked = (km != null) && km.isKeyguardLocked();
            return interactive && !locked;
        } catch (Throwable t) {
            return true;
        }
    }

    private void launchUsbChooserActivity() {
        try {
            Intent intent = new Intent("android.intent.action.MAIN");
            intent.setClassName("com.android.settings", "com.android.settings.Settings$UsbDetailsActivity");
            intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK | Intent.FLAG_ACTIVITY_CLEAR_TASK);
            Object userCur = UserHandle.class.getMethod("of", int.class).invoke(null, -2);
            Method m = Context.class.getMethod("startActivityAsUser", Intent.class, UserHandle.class);
            m.invoke(mContext, intent, userCur);
            log("Launched HyperOS USB chooser (Settings$UsbDetailsActivity) via startActivityAsUser");
            return;
        } catch (Throwable t) {
            log("startActivityAsUser fallback to cmd activity: " + t);
            checkDeadSystem(t);
        }
        execQuiet("/system/bin/cmd", "activity", "start-activity",
                "--user", "current",
                "-a", "android.intent.action.MAIN",
                "-f", "0x10008000",
                "-n", "com.android.settings/com.android.settings.Settings$UsbDetailsActivity");
        log("Launched HyperOS USB chooser via cmd activity");
    }

    private boolean isPhysicalDeviceCableConnected() {
        String dataRole = readTrim("/sys/class/typec/port0/data_role");
        if (!dataRole.isEmpty() && !dataRole.contains("[device]")) {
            return false;
        }
        String online = readTrim("/sys/class/power_supply/usb/online");
        String present = readTrim("/sys/class/power_supply/usb/present");
        return "1".equals(online) || "1".equals(present) || isAnyUsbPortConnected();
    }

    @SuppressWarnings("unchecked")
    private boolean isAnyUsbPortConnected() {
        try {
            UsbManager um = mContext.getSystemService(UsbManager.class);
            if (um != null) {
                Method getPorts = UsbManager.class.getMethod("getPorts");
                List<Object> ports = (List<Object>) getPorts.invoke(um);
                if (ports != null) {
                    for (Object p : ports) {
                        Object st = p.getClass().getMethod("getStatus").invoke(p);
                        if (st != null) {
                            boolean conn = (Boolean) st.getClass().getMethod("isConnected").invoke(st);
                            int role = (Integer) st.getClass().getMethod("getCurrentDataRole").invoke(st);
                            if (conn && role == 2) return true;
                        }
                    }
                }
            }
        } catch (Throwable ignored) {
        }
        return false;
    }

    // ==================== Type-C DRP Host-Flip Prevention & Auto-Recovery ====================

    private static final String TYPEC_PORT0_DIR = "/sys/class/typec/port0";

    private boolean isGhostPortDeviceRoleWanted() {
        if ("host".equals(mManualTypeCRole)) return false;
        if ("device".equals(mManualTypeCRole)) return true;
        return mVirtualDriveActive || mHidActive || mCompositeCustomActive || !"none".equals(mNetMode);
    }

    private void lockTypeCDevicePreference() {
        try {
            File prefFile = new File(TYPEC_PORT0_DIR + "/preferred_role");
            if (!prefFile.exists()) return;
            String raw = readTrim(prefFile.getAbsolutePath());
            // Qualcomm ucsi-glink exposes an empty read-only preferred_role node; skip silently when empty
            if (raw.isEmpty()) return;
            if (mSavedTypeCPreferredRole == null) {
                String saved = extractActiveBracketToken(raw);
                mSavedTypeCPreferredRole = saved.isEmpty() ? "none" : saved;
            }
            if (!raw.contains("[sink]") && !"sink".equals(raw)) {
                writeSilent(prefFile.getAbsolutePath(), "sink");
                log("Type-C guard: set preferred_role=sink (saved=" + mSavedTypeCPreferredRole + ")");
            }
        } catch (Throwable t) {
            log("lockTypeCDevicePreference note: " + t);
        }
    }

    private void lockTypeCPortTypeSinkHard(String reason) {
        try {
            lockTypeCDevicePreference();
            File pt = new File(TYPEC_PORT0_DIR + "/port_type");
            if (pt.exists() && pt.canWrite()) {
                String cur = readTrim(pt.getAbsolutePath());
                if (!cur.contains("[sink]") && !"sink".equals(cur)) {
                    writeSilent(pt.getAbsolutePath(), "sink");
                    mTypeCPortTypeLockedSink = true;
                    log("Type-C guard (" + reason + "): locked port_type=sink");
                }
            }
            // NOTE: NEVER write directly to Qualcomm a600000.ssusb/mode or a600000.ssusb-role-switch/role!
            // Bypassing ucsi_glink crashes ADSP/PMIC GLINK (~13s SSR) and tears down gadget.0 behind
            // ConfigFS's back. Always negotiate cleanly through standard /sys/class/typec/port0/* UCSI!
        } catch (Throwable t) {
            log("lockTypeCPortTypeSinkHard note: " + t);
        }
    }

    private boolean isUdcPeripheralReadyNow() {
        String[] entries = new File("/sys/class/udc").list();
        if (entries == null || entries.length == 0) return false;
        File ssusbMode = new File("/sys/devices/platform/soc/a600000.ssusb/mode");
        if (ssusbMode.exists()) {
            // Read-only check: wait until dwc3_otg_start_peripheral finishes leaving idle/host state!
            String m = readTrim(ssusbMode.getAbsolutePath());
            if (!m.isEmpty() && !"peripheral".equals(m)) return false;
        }
        return true;
    }

    private boolean waitForUdcNodeReady(long timeoutMs) {
        if (timeoutMs <= 1L) {
            return isUdcPeripheralReadyNow();
        }
        long dl = SystemClock.elapsedRealtime() + timeoutMs;
        while (SystemClock.elapsedRealtime() < dl) {
            if (isUdcPeripheralReadyNow()) {
                sleepQuiet(150L);
                return true;
            }
            sleepQuiet(60L);
        }
        return isUdcPeripheralReadyNow();
    }

    /**
     * Ensures the phone is in USB Device / Peripheral role AND /sys/class/udc/* exists
     * BEFORE freezing Gadget HAL & binding UDC (prevents bindUdcWithRetry failing with
     * ENODEV/UDC='' when an iPad/tablet previously flipped us to Host!).
     * Must ONLY be called BEFORE freezeGadgetHal() and while holding mUsbLock.
     */
    private void ensureDeviceRoleBeforeUdcBind(String reason) {
        boolean udcMissing = !waitForUdcNodeReady(1L);
        if (!isTypeCFlippedToHost() && !udcMissing) {
            return;
        }
        if (shouldYieldTypeCHostToPeripheral()) {
            yieldTypeCHostToPeripheral(reason);
            return;
        }
        log("Pre-bind Type-C guard (" + reason + "): phone is Host or UDC absent; reclaiming Device role via UCSI...");
        if (requestCleanTypeCDeviceRole(reason)) {
            waitForUdcNodeReady(1400L);
            mForceRecreateKernelNet = true;
        }
    }

    private boolean isTypeCPartnerConnected() {
        return new File(TYPEC_PORT0_DIR + "/port0-partner").exists()
                || new File("/sys/class/typec/port0-partner").exists();
    }

    private static String readTypeCPartnerPdSupport() {
        String v = readTrim(TYPEC_PORT0_DIR + "/port0-partner/supports_usb_power_delivery");
        if (v.isEmpty()) {
            v = readTrim("/sys/class/typec/port0-partner/supports_usb_power_delivery");
        }
        return v;
    }

    /**
     * Returns true if any external USB Mass Storage device (usb-storage / uas / USB class 08)
     * is currently attached to the phone's USB Host controller.
     */
    private static boolean hasAttachedUsbHostStorage() {
        for (String drvDir : new String[]{
                "/sys/bus/usb/drivers/usb-storage",
                "/sys/bus/usb/drivers/uas"
        }) {
            File dir = new File(drvDir);
            String[] names = dir.list();
            if (names != null) {
                for (String n : names) {
                    if (n.indexOf(':') > 0) {
                        return true;
                    }
                }
            }
        }
        File usbDevs = new File("/sys/bus/usb/devices");
        File[] children = usbDevs.listFiles();
        if (children != null) {
            for (File c : children) {
                String name = c.getName();
                if (name.indexOf(':') > 0) {
                    String ifaceCls = readTrim(c.getAbsolutePath() + "/bInterfaceClass");
                    if ("08".equals(ifaceCls)) {
                        return true;
                    }
                }
            }
        }
        return false;
    }

    /**
     * Returns true if an external USB Hub (bDeviceClass=09, excluding Linux root hubs usb1/usb2)
     * is enumerated on the phone's USB Host bus (e.g., a USB-C PD dock/hub with downstream devices).
     */
    private static boolean hasAttachedExternalUsbHub() {
        File usbDevs = new File("/sys/bus/usb/devices");
        File[] children = usbDevs.listFiles();
        if (children == null) return false;
        for (File c : children) {
            String name = c.getName();
            if (name.startsWith("usb") || name.indexOf(':') >= 0) continue;
            String vid = readTrim(c.getAbsolutePath() + "/idVendor");
            if (vid.isEmpty() || "1d6b".equalsIgnoreCase(vid)) continue;
            if ("09".equals(readTrim(c.getAbsolutePath() + "/bDeviceClass"))) {
                return true;
            }
        }
        return false;
    }

    /**
     * Returns true when the attached Type-C partner is a passive, non-PD OTG peripheral
     * (e.g., USB flash drive, card reader, USB-A OTG adapter, mouse/keyboard):
     * phone is Host + sourcing VBUS power ([source]) and partner reports no USB PD support.
     * Per USB Type-C Spec, an Rd-only non-PD peripheral can NEVER become a Host or accept
     * UCSI DR_Swap/PR_Swap; sending UCSI resets only cuts VBUS/PHY and corrupts storage writes.
     */
    private boolean isPassiveNonPdOtgPartner() {
        if (!isTypeCPartnerConnected()) return false;
        String dr = readTrim(TYPEC_PORT0_DIR + "/data_role");
        String pr = readTrim(TYPEC_PORT0_DIR + "/power_role");
        if (!dr.contains("[host]") || !pr.contains("[source]")) {
            return false;
        }
        String pd = readTypeCPartnerPdSupport();
        return "no".equalsIgnoreCase(pd) || "0".equals(pd);
    }

    private boolean shouldYieldTypeCHostToPeripheral() {
        return isTypeCFlippedToHost()
                && (isPassiveNonPdOtgPartner() || hasAttachedUsbHostStorage() || hasAttachedExternalUsbHub());
    }

    private void cleanupDanglingKernelNetForHostModeLocked() {
        // CRITICAL CVE-2026-43421 Guard: if kernel f_ncm/f_rndis was bound to the destroyed gadget.0,
        // unregister its netdev (unlink + rmdir ncm.gp0/rndis.gp0) IMMEDIATELY before anything polls
        // RTM_GETLINK on a dangling usb0->dev.parent!
        if (new File(GP_NCM_FUNC_DIR).isDirectory() || new File(GP_RNDIS_FUNC_DIR).isDirectory()) {
            stopSelfNetEngine(false, false);
            unbindUdcAndSettle();
            releaseAltDusbLinkAndWaitLocked();
            clearConfigFunctionLinks();
            destroyUnusedKernelNetFunctionsLocked();
            mForceRecreateKernelNet = true;
        }
    }

    private void yieldTypeCHostToPeripheral(String reason) {
        synchronized (mUsbLock) {
            cleanupDanglingKernelNetForHostModeLocked();
            if (!mOtgHostYielded) {
                mOtgHostYielded = true;
                String dr = readTrim(TYPEC_PORT0_DIR + "/data_role");
                String pr = readTrim(TYPEC_PORT0_DIR + "/power_role");
                String pd = readTypeCPartnerPdSupport();
                boolean stg = hasAttachedUsbHostStorage();
                log("Type-C guard (" + reason + "): passive OTG / USB storage peripheral detected [data="
                        + dr + ", power=" + pr + ", pd=" + (pd.isEmpty() ? "?" : pd)
                        + ", storage=" + stg + "]; yielding USB Host role cleanly (no UCSI reset)");
            }
        }
    }

    /**
     * Serialized, UCSI-safe Type-C Device role negotiation.
     * NEVER calls UsbPort.setRoles() and sysfs data_role concurrently (collides in ucsi_glink!)
     * and NEVER touches Qualcomm a600000.ssusb/mode (crashes ADSP GLINK!).
     */
    private boolean requestCleanTypeCDeviceRole(String reason) {
        if (!isTypeCPartnerConnected()) {
            log("Type-C guard (" + reason + "): no USB-C partner attached; policy saved for next attach");
            return false;
        }
        if (shouldYieldTypeCHostToPeripheral()) {
            yieldTypeCHostToPeripheral(reason);
            return false;
        }
        File drFile = new File(TYPEC_PORT0_DIR + "/data_role");
        File prFile = new File(TYPEC_PORT0_DIR + "/power_role");
        if (drFile.exists()) {
            // If currently power=[source], switch power_role -> sink FIRST and let PD settle (~700ms)
            // before sending DR_Swap (verified clean on Xiaomi 17 Pro Max ucsi_glink + iPadOS!).
            String curPr = readTrim(prFile.getAbsolutePath());
            if (prFile.exists() && curPr.contains("[source]")) {
                writeSilent(prFile.getAbsolutePath(), "sink");
                long prDl = SystemClock.elapsedRealtime() + 900L;
                while (SystemClock.elapsedRealtime() < prDl) {
                    if (readTrim(prFile.getAbsolutePath()).contains("[sink]")) break;
                    sleepQuiet(80L);
                }
                sleepQuiet(200L);
            }
            // Stage 1: Clean UCSI DR_Swap -> device (serialized, single command!)
            if (!readTrim(drFile.getAbsolutePath()).contains("[device]")) {
                writeSilent(drFile.getAbsolutePath(), "device");
            }
            if (waitForTypeCDeviceRole(1400L)) {
                return true;
            }
            // Stage 2: Pure UCSI PR_Swap bounce (sink -> source -> sink -> device)
            // Verified on Xiaomi 17 Pro Max + iPadOS: resets a stalled peer PD state machine
            // cleanly without ever touching Qualcomm ssusb/mode or crashing ADSP GLINK.
            if (prFile.exists() && readTrim(prFile.getAbsolutePath()).contains("[sink]")) {
                writeSilent(prFile.getAbsolutePath(), "source");
                sleepQuiet(900L);
                if (readTrim(drFile.getAbsolutePath()).contains("[device]")) {
                    writeSilent(prFile.getAbsolutePath(), "sink");
                    sleepQuiet(700L);
                    if (waitForTypeCDeviceRole(1000L)) {
                        return true;
                    }
                } else {
                    writeSilent(prFile.getAbsolutePath(), "sink");
                    sleepQuiet(800L);
                }
            }
            writeSilent(drFile.getAbsolutePath(), "device");
            if (waitForTypeCDeviceRole(1400L)) {
                return true;
            }
        } else {
            // Fallback for platforms without writable /sys/class/typec/port0/data_role
            tryUsbPortSetRoles(2 /* POWER_ROLE_SINK */, 2 /* DATA_ROLE_DEVICE */);
            if (waitForTypeCDeviceRole(1400L)) {
                return true;
            }
        }
        return readTrim(TYPEC_PORT0_DIR + "/data_role").contains("[device]");
    }

    private void restoreTypeCRoleDefaults() {
        try {
            if (mTypeCPortTypeLockedSink) {
                writeSilent("/sys/class/typec/port0/port_type", "dual");
                mTypeCPortTypeLockedSink = false;
                log("Type-C guard: restored port_type=dual");
            }
            if (mSavedTypeCPreferredRole != null) {
                writeSilent("/sys/class/typec/port0/preferred_role", mSavedTypeCPreferredRole);
                log("Type-C guard: restored preferred_role=" + mSavedTypeCPreferredRole);
                mSavedTypeCPreferredRole = null;
            }
            mHostFlipTicks = 0;
            mHostRecoveryAttempts = 0;
            mConsecutiveRecoveries = 0;
            mHostFlipPendingGadgetRestore = false;
            mOtgHostYielded = false;
            mAutoHostRecoveryExhausted = false;
        } catch (Throwable t) {
            log("restoreTypeCRoleDefaults note: " + t);
        }
    }

    private static String extractActiveBracketToken(String s) {
        int a = s.indexOf('[');
        int b = s.indexOf(']', a + 1);
        if (a >= 0 && b > a + 1) {
            return s.substring(a + 1, b).trim();
        }
        return s.trim();
    }

    @SuppressWarnings("unchecked")
    private boolean isTypeCFlippedToHost() {
        String dataRole = readTrim("/sys/class/typec/port0/data_role");
        // Authoritative kernel sysfs check: if kernel says [device], NEVER fall through to
        // stale Binder-cached UsbManager.getPorts() (prevents false Host-flip thrashing!).
        if (!dataRole.isEmpty()) {
            if (dataRole.contains("[device]")) {
                return false;
            }
            if (dataRole.contains("[host]")) {
                return new File("/sys/class/typec/port0/port0-partner").exists();
            }
        }
        try {
            UsbManager um = mContext.getSystemService(UsbManager.class);
            if (um != null) {
                Method getPorts = UsbManager.class.getMethod("getPorts");
                List<Object> ports = (List<Object>) getPorts.invoke(um);
                if (ports != null) {
                    for (Object p : ports) {
                        Object st = p.getClass().getMethod("getStatus").invoke(p);
                        if (st != null) {
                            boolean conn = (Boolean) st.getClass().getMethod("isConnected").invoke(st);
                            int role = (Integer) st.getClass().getMethod("getCurrentDataRole").invoke(st);
                            if (conn && role == 1 /* DATA_ROLE_HOST */) {
                                return true;
                            }
                        }
                    }
                }
            }
        } catch (Throwable ignored) {
        }
        return false;
    }

    @SuppressWarnings("unchecked")
    private boolean tryUsbPortSetRoles(int desiredPowerRole, int desiredDataRole) {
        try {
            UsbManager um = mContext.getSystemService(UsbManager.class);
            if (um == null) return false;
            Method getPorts = UsbManager.class.getMethod("getPorts");
            List<Object> ports = (List<Object>) getPorts.invoke(um);
            if (ports == null || ports.isEmpty()) return false;
            for (Object p : ports) {
                Object st = p.getClass().getMethod("getStatus").invoke(p);
                if (st == null) continue;
                int pwr = desiredPowerRole;
                if (pwr <= 0) {
                    pwr = (Integer) st.getClass().getMethod("getCurrentPowerRole").invoke(st);
                    if (pwr <= 0) pwr = 2; // POWER_ROLE_SINK
                }
                Method setRoles = p.getClass().getMethod("setRoles", int.class, int.class);
                setRoles.invoke(p, pwr, desiredDataRole);
                return true;
            }
        } catch (Throwable t) {
            log("tryUsbPortSetRoles(" + desiredPowerRole + "," + desiredDataRole + ") note: " + t);
        }
        return false;
    }

    private boolean waitForTypeCDeviceRole(long timeoutMs) {
        long dl = SystemClock.elapsedRealtime() + timeoutMs;
        while (SystemClock.elapsedRealtime() < dl) {
            String dr = readTrim("/sys/class/typec/port0/data_role");
            if (dr.contains("[device]")) {
                return true;
            }
            sleepQuiet(80L);
        }
        return readTrim("/sys/class/typec/port0/data_role").contains("[device]");
    }

    private boolean forceTypeCBackToDeviceRole(String reason, boolean manual) {
        synchronized (mUsbLock) {
            if (!manual && (!isGhostPortDeviceRoleWanted() || !isTypeCFlippedToHost())) {
                return true;
            }
            cleanupDanglingKernelNetForHostModeLocked();
            if (shouldYieldTypeCHostToPeripheral()) {
                yieldTypeCHostToPeripheral(reason);
                return false;
            }
            if (!manual && mHostRecoveryAttempts >= MAX_AUTO_HOST_RECOVERY_ATTEMPTS) {
                if (!mAutoHostRecoveryExhausted) {
                    mAutoHostRecoveryExhausted = true;
                    log("Type-C guard (" + reason + "): reached max auto-recovery attempts ("
                            + MAX_AUTO_HOST_RECOVERY_ATTEMPTS + ") for current attach; pausing UCSI retries until replug");
                }
                return false;
            }
            mHostRecoveryAttempts++;
            mConsecutiveRecoveries++;
            int attempt = mHostRecoveryAttempts;
            String beforeDr = readTrim("/sys/class/typec/port0/data_role");
            String beforePr = readTrim("/sys/class/typec/port0/power_role");
            log("Type-C guard (" + reason + ", attempt=" + attempt + "): phone is Host [data=" + beforeDr
                    + ", power=" + beforePr + "]; reclaiming Device role cleanly via UCSI...");

            lockTypeCDevicePreference();
            boolean reclaimed = requestCleanTypeCDeviceRole(reason);
            if (!reclaimed && !shouldYieldTypeCHostToPeripheral()
                    && new File(TYPEC_PORT0_DIR + "/port_type").canWrite()) {
                lockTypeCPortTypeSinkHard("stage2_port_type_sink");
                reclaimed = waitForTypeCDeviceRole(1200L);
            }
            if (reclaimed) {
                mHostRecoveryAttempts = 0;
                mAutoHostRecoveryExhausted = false;
                mOtgHostYielded = false;
                boolean udcReady = waitForUdcNodeReady(1400L);
                log("Type-C guard: reclaimed [device] (udcReady=" + udcReady + "); re-binding active gadget...");
                rebindActiveUdcImmediately("ucsi_reclaimed");
                return true;
            }
            if (!manual && mHostRecoveryAttempts >= MAX_AUTO_HOST_RECOVERY_ATTEMPTS) {
                mAutoHostRecoveryExhausted = true;
                log("Type-C guard: reached max auto-recovery attempts (" + MAX_AUTO_HOST_RECOVERY_ATTEMPTS
                        + ") for current attach; pausing UCSI retries until replug (data="
                        + readTrim(TYPEC_PORT0_DIR + "/data_role") + ", power="
                        + readTrim(TYPEC_PORT0_DIR + "/power_role") + ")");
                return false;
            }
            log("Type-C guard: awaiting peer Host enumeration (data="
                    + readTrim(TYPEC_PORT0_DIR + "/data_role") + ", power="
                    + readTrim(TYPEC_PORT0_DIR + "/power_role") + ")");
            return false;
        }
    }

    /**
     * Safely switches the phone into USB Host (Master / OTG) role.
     * CRITICAL: Tears down any active virtual drive / HID / kernel NCM (rmdir ncm.gp0 -> unregister usb0)
     * BEFORE asking UCSI to switch to Host so Qualcomm dwc3-msm gadget.0 teardown can NEVER trigger
     * Linux 6.12 CVE-2026-43421 kernel panic!
     */
    private boolean forceTypeCToHostRole(String reason, boolean powerSource) {
        synchronized (mUsbLock) {
            mTransitioning = true;
            try {
                mManualTypeCRole = "host";
                mHostFlipTicks = 0;
                mConsecutiveRecoveries = 0;
                mHostRecoveryAttempts = 0;
                mHostFlipPendingGadgetRestore = false;
                mOtgHostYielded = false;
                mAutoHostRecoveryExhausted = false;
                log("Type-C manual switch (" + reason + "): switching to Host role (powerSource=" + powerSource + ")...");

                if (mVirtualDriveActive || mHidActive || mCompositeCustomActive || !"none".equals(mNetMode)
                        || new File(GP_NCM_FUNC_DIR).isDirectory() || new File(GP_RNDIS_FUNC_DIR).isDirectory()) {
                    mHid.closeAllStreams();
                    stopFfsStorageEngine(false);
                    stopFfsHidEngine(false);
                    stopSelfNetEngine(false, false);
                    unbindUdcAndSettle();
                    releaseAltDusbLinkAndWaitLocked();
                    clearConfigFunctionLinks();
                    deletePathSilent(OS_DESC_LINK);
                    stopFfsStorageEngine(true);
                    stopFfsHidEngine(true);
                    stopSelfNetEngine(true, true);
                    destroyUnusedKernelNetFunctionsLocked();
                    clearAllLuns();
                    restoreStockDescriptorsOnly();
                    mActiveLuns = new ArrayList<>();
                    mVirtualDriveActive = false;
                    mHidActive = false;
                    mHidMode = "none";
                    mHidComposite = false;
                    mNetMode = "none";
                    sActiveNetMode = "none";
                    mDesiredNetOnReplug = "none";
                    mCompositeCustomActive = false;
                    mMtpEnabled = false;
                    resumeGadgetHal();
                }

                if (mTypeCPortTypeLockedSink) {
                    writeSilent(TYPEC_PORT0_DIR + "/port_type", "dual");
                    mTypeCPortTypeLockedSink = false;
                }
                if (mSavedTypeCPreferredRole != null) {
                    writeSilent(TYPEC_PORT0_DIR + "/preferred_role", mSavedTypeCPreferredRole);
                    mSavedTypeCPreferredRole = null;
                }

                if (!isTypeCPartnerConnected()) {
                    log("Type-C manual switch (" + reason + "): no USB-C partner attached; Host policy armed");
                    return false;
                }
                File drFile = new File(TYPEC_PORT0_DIR + "/data_role");
                File prFile = new File(TYPEC_PORT0_DIR + "/power_role");
                if (drFile.exists()) {
                    if (powerSource && prFile.exists() && !readTrim(prFile.getAbsolutePath()).contains("[source]")) {
                        writeSilent(prFile.getAbsolutePath(), "source");
                        sleepQuiet(700L);
                    }
                    if (!readTrim(drFile.getAbsolutePath()).contains("[host]")) {
                        writeSilent(drFile.getAbsolutePath(), "host");
                    }
                    long dl = SystemClock.elapsedRealtime() + 1400L;
                    while (SystemClock.elapsedRealtime() < dl) {
                        if (readTrim(drFile.getAbsolutePath()).contains("[host]")) {
                            log("Type-C manual switch: now Host [data=" + readTrim(drFile.getAbsolutePath())
                                    + ", power=" + readTrim(prFile.getAbsolutePath()) + "]");
                            return true;
                        }
                        sleepQuiet(80L);
                    }
                    // If peer rejected plain DR_Swap while Sink, bounce power_role -> source -> host
                    if (prFile.exists() && readTrim(prFile.getAbsolutePath()).contains("[sink]")) {
                        writeSilent(prFile.getAbsolutePath(), "source");
                        sleepQuiet(800L);
                        writeSilent(drFile.getAbsolutePath(), "host");
                        long dl2 = SystemClock.elapsedRealtime() + 1200L;
                        while (SystemClock.elapsedRealtime() < dl2) {
                            if (readTrim(drFile.getAbsolutePath()).contains("[host]")) {
                                log("Type-C manual switch: now Host after PR_Swap [data=" + readTrim(drFile.getAbsolutePath())
                                        + ", power=" + readTrim(prFile.getAbsolutePath()) + "]");
                                return true;
                            }
                            sleepQuiet(80L);
                        }
                    }
                } else {
                    tryUsbPortSetRoles(powerSource ? 1 : 0, 1 /* DATA_ROLE_HOST */);
                    sleepQuiet(800L);
                }
                return readTrim(TYPEC_PORT0_DIR + "/data_role").contains("[host]");
            } finally {
                mTransitioning = false;
            }
        }
    }

    private boolean setTypeCPowerRole(String targetPower, String reason) {
        synchronized (mUsbLock) {
            if (!isTypeCPartnerConnected()) {
                log("Type-C power switch (" + reason + "): no USB-C partner attached");
                return false;
            }
            boolean wantSource = "source".equalsIgnoreCase(targetPower);
            String token = wantSource ? "source" : "sink";
            String bracket = "[" + token + "]";
            log("Type-C power switch (" + reason + "): requesting power_role=" + token);
            File prFile = new File(TYPEC_PORT0_DIR + "/power_role");
            if (prFile.exists()) {
                if (!readTrim(prFile.getAbsolutePath()).contains(bracket)) {
                    writeSilent(prFile.getAbsolutePath(), token);
                }
                long dl = SystemClock.elapsedRealtime() + 1300L;
                while (SystemClock.elapsedRealtime() < dl) {
                    if (readTrim(prFile.getAbsolutePath()).contains(bracket)) {
                        log("Type-C power switch: confirmed " + readTrim(prFile.getAbsolutePath()));
                        return true;
                    }
                    sleepQuiet(80L);
                }
                return readTrim(prFile.getAbsolutePath()).contains(bracket);
            }
            boolean ok = tryUsbPortSetRoles(wantSource ? 1 : 2, 0);
            sleepQuiet(600L);
            return ok;
        }
    }

    /**
     * Ultra-fast UDC re-bind right after DR_Swap returns to [device] so iPadOS immediately
     * sees USB D+ pull-up and enumerates our active Gadget. Must be called under mUsbLock.
     */
    private void rebindActiveUdcImmediately(String reason) {
        if (!isGhostPortDeviceRoleWanted()) return;
        try {
            String ctrl = getUsbController();
            boolean needNetRecreate = mForceRecreateKernelNet && !"none".equals(mNetMode);
            if (!needNetRecreate && !ctrl.isEmpty() && isUdcEmpty() && !listConfigFunctionTargets().isEmpty()) {
                bindUdcWithRetry(ctrl, 600L);
                String bound = readTrim(GADGET_DIR + "/UDC");
                log("Type-C fast UDC re-bind (" + reason + "): UDC=" + bound);
                if (!bound.isEmpty()) {
                    boolean netDead = !"none".equals(mNetMode) && (mFfsNetProc == null || !mFfsNetProc.isAlive());
                    boolean stgDead = mVirtualDriveActive && "ghostport_go".equals(mActiveEngine)
                            && (mFfsStorageProc == null || !mFfsStorageProc.isAlive());
                    if (!netDead && !stgDead) {
                        mHostFlipPendingGadgetRestore = false;
                        return;
                    }
                }
            }
        } catch (Throwable t) {
            log("rebindActiveUdcImmediately note: " + t);
        }
        mHostFlipPendingGadgetRestore = true;
        recoverActiveGhostPortAfterRoleRestore();
    }

    private void recoverActiveGhostPortAfterRoleRestore() {
        synchronized (mUsbLock) {
            if (mTransitioning || !isGhostPortDeviceRoleWanted()) return;
            if (isTypeCFlippedToHost()) return;
            mHostFlipPendingGadgetRestore = false;
            if (!waitForUdcNodeReady(1200L)) {
                log("recoverActiveGhostPortAfterRoleRestore: UDC not ready yet; deferring");
                return;
            }
            log("Recovering active GhostPort peripheral after Type-C role/UDC restore [net=" + mNetMode
                    + ", storage=" + mActiveLuns.size() + ", hid=" + mHidMode + "]");
            try {
                if (!mVirtualDriveActive && !mHidActive && !mCompositeCustomActive && "none".equals(mNetMode)) {
                    // Manual Guest lock while idle: recover clean stock USB gadget (ADB/MTP) if UDC is empty
                    if (isUdcEmpty()) {
                        recoverBrokenAndroidGadgetIfNeeded("manual_guest_role_restore");
                    }
                } else if (mVirtualDriveActive && !mCompositeCustomActive && !mAdbEnabled
                        && !"composite".equals(mMountStrategy) && "none".equals(mNetMode) && !mActiveLuns.isEmpty()) {
                    mountLunsInternal(new ArrayList<>(mActiveLuns), mMountStrategy, mManagedByRpc,
                            mRequestedEngine, mUsbSpeed, mHidActive);
                } else {
                    applyCompositeGadgetLockedInternal(
                            mVirtualDriveActive ? new ArrayList<>(mActiveLuns) : Collections.emptyList(),
                            mManagedByRpc, mRequestedEngine, mUsbSpeed,
                            mHidActive ? mHidMode : "none", mNetMode,
                            mAdbEnabled || isAdbLinkedInConfig(), mMtpEnabled, false);
                }
            } catch (Throwable t) {
                log("recoverActiveGhostPortAfterRoleRestore error: " + t);
            }
        }
    }

    private void freezeGadgetHal() { sendSignalToHal(true); }

    private void resumeGadgetHal() {
        if (!"running".equals(SystemProperties.get("init.svc.vendor.usbgadget-hal", ""))) {
            execQuiet("/system/bin/start", "vendor.usbgadget-hal");
            sleepQuiet(200L);
        }
        sendSignalToHal(false);
    }

    private void sendSignalToHal(boolean stop) {
        for (int pid : findPidsByName(HAL_PROC_NAME)) {
            if (!sendPosixSignal(pid, stop ? "SIGSTOP" : "SIGCONT")) {
                execQuiet("/system/bin/kill", stop ? "-STOP" : "-CONT", String.valueOf(pid));
            }
        }
    }

    private static boolean sendPosixSignal(int pid, String sigName) {
        try {
            Class<?> osConst = Class.forName("android.system.OsConstants");
            int sig = osConst.getField(sigName).getInt(null);
            Class<?> os = Class.forName("android.system.Os");
            os.getMethod("kill", int.class, int.class).invoke(null, pid, sig);
            return true;
        } catch (Throwable t) {
            return false;
        }
    }

    private static boolean isUdcEmpty() {
        String u = readTrim(GADGET_DIR + "/UDC");
        return u.isEmpty() || "none".equalsIgnoreCase(u);
    }

    private static void waitUdcEmpty(long timeoutMs) {
        long deadline = SystemClock.elapsedRealtime() + timeoutMs;
        while (SystemClock.elapsedRealtime() < deadline) {
            String kState = readTrim("/sys/class/android_usb/android0/state");
            if (isUdcEmpty() && !"CONFIGURED".equalsIgnoreCase(kState)) {
                return;
            }
            sleepQuiet(20L);
        }
    }

    private static long getFileInode(String path) {
        try {
            Object ino = Files.getAttribute(Paths.get(path), "unix:ino");
            if (ino instanceof Number) return ((Number) ino).longValue();
        } catch (Throwable ignored) {
        }
        return -1L;
    }

    /**
     * After UDC=none while ffs.adb was bound, adbd asynchronously handles FUNCTIONFS_UNBIND
     * (~20-120ms later) by closing ep1/ep2/ep0 and re-writing descriptors (creating fresh
     * FunctionFS ep1/ep2 inodes). Waiting for this cycle before symlinking ffs.adb & binding
     * composite UDC prevents adbd's late close from triggering ffs_data_closed -> unregister_gadget_item
     * on our newly bound composite gadget.
     */
    private static void waitForAdbFfsCycle(long oldEp1Ino, long maxWaitMs) {
        final String ep1Path = "/dev/usb-ffs/adb/ep1";
        boolean sawMissing = false;
        long start = SystemClock.elapsedRealtime();
        long deadline = start + maxWaitMs;
        while (SystemClock.elapsedRealtime() < deadline) {
            long curIno = getFileInode(ep1Path);
            if (curIno < 0) {
                sawMissing = true;
            } else if (sawMissing || (oldEp1Ino > 0 && curIno != oldEp1Ino)) {
                sleepQuiet(25L);
                log("waitForAdbFfsCycle: adbd reopened ep1 (ino " + oldEp1Ino + " -> " + curIno
                        + ", sawMissing=" + sawMissing + ", " + (SystemClock.elapsedRealtime() - start) + "ms)");
                return;
            }
            sleepQuiet(15L);
        }
        if (getFileInode(ep1Path) < 0) {
            long extraDl = SystemClock.elapsedRealtime() + 250L;
            while (SystemClock.elapsedRealtime() < extraDl && getFileInode(ep1Path) < 0) {
                sleepQuiet(15L);
            }
            sleepQuiet(25L);
        }
        log("waitForAdbFfsCycle: settled after " + (SystemClock.elapsedRealtime() - start)
                + "ms (oldIno=" + oldEp1Ino + ", curIno=" + getFileInode(ep1Path) + ")");
    }

    private static void unbindUdcAndSettle() {
        writeSilent(GADGET_DIR + "/UDC", "none");
        waitUdcEmpty(180L);
        sleepQuiet(25L);
    }

    private static boolean bindUdcWithRetry(String ctrl, long timeoutMs) {
        long deadline = SystemClock.elapsedRealtime() + timeoutMs;
        while (SystemClock.elapsedRealtime() < deadline) {
            writeSilent(GADGET_DIR + "/UDC", ctrl);
            String cur = readTrim(GADGET_DIR + "/UDC");
            if (ctrl.equals(cur)) {
                return true;
            }
            sleepQuiet(25L);
        }
        String cur = readTrim(GADGET_DIR + "/UDC");
        if (!ctrl.equals(cur)) {
            log("WARNING: bindUdcWithRetry(" + ctrl + ") ended with UDC='" + cur + "'");
            return false;
        }
        return true;
    }

    private static boolean hasUdpPort67ForIface(String iface) {
        if (iface == null || iface.isEmpty()) return false;
        String ifaceIp = getIfaceIpv4(iface);
        if (new File("/system/bin/ss").canExecute()) {
            CmdRes r = runCmd(800L, "/system/bin/ss", "-uln");
            if (r.code == 0 && !r.out.isEmpty()) {
                String boundSuffix = "%" + iface + ":67";
                String ipPort = ifaceIp.isEmpty() ? "" : (ifaceIp + ":67");
                for (String line : r.out.split("\n")) {
                    String trimmed = line.trim();
                    if (trimmed.isEmpty() || trimmed.startsWith("State") || trimmed.startsWith("Netid")) continue;
                    String[] cols = trimmed.split("\\s+");
                    for (String col : cols) {
                        if (col.endsWith(boundSuffix)) return true;
                        if (!ipPort.isEmpty() && col.equals(ipPort)) return true;
                        if ("0.0.0.0:67".equals(col) || "*:67".equals(col) || "[::]:67".equals(col) || ":::67".equals(col)) {
                            return !ifaceIp.isEmpty();
                        }
                    }
                }
                return false;
            }
        }
        // Fallback if /system/bin/ss is unavailable: only report true when iface has IPv4 and port 67 is open
        if (ifaceIp.isEmpty()) return false;
        for (String procPath : new String[]{"/proc/net/udp", "/proc/net/udp6"}) {
            String content = readTrim(procPath);
            if (content.isEmpty()) continue;
            for (String line : content.split("\n")) {
                String trimmed = line.trim();
                if (trimmed.isEmpty() || trimmed.startsWith("sl")) continue;
                String[] cols = trimmed.split("\\s+");
                if (cols.length >= 2 && cols[1].endsWith(":0043")) {
                    return true;
                }
            }
        }
        return false;
    }

    private void waitFunctionsZero(long timeoutMs) {
        boolean adbReady = isNativeAdbReady();
        long deadline = SystemClock.elapsedRealtime() + timeoutMs;
        while (SystemClock.elapsedRealtime() < deadline) {
            long cur = getCurrentFunctionsSafe();
            if (cur == FUNC_NONE
                    && !isNcmLinkedInConfig()
                    && !isRndisLinkedInConfig()
                    && !isPtpLinkedInConfig()
                    && (!adbReady || !isMtpLinkedInConfig())) {
                return;
            }
            sleepQuiet(20L);
        }
    }

    private static void waitHalResumed(long timeoutMs) {
        long deadline = SystemClock.elapsedRealtime() + timeoutMs;
        while (SystemClock.elapsedRealtime() < deadline) {
            List<Integer> pids = findPidsByName(HAL_PROC_NAME);
            boolean running = !pids.isEmpty();
            for (int pid : pids) {
                String status = readTrim("/proc/" + pid + "/status");
                for (String line : status.split("\n")) {
                    if (line.startsWith("State:") && line.contains("T")) {
                        running = false;
                        break;
                    }
                }
            }
            if (running && ServiceManager.getService(USB_GADGET_AIDL) != null) {
                sleepQuiet(20L);
                return;
            }
            sleepQuiet(20L);
        }
    }

    private void waitTetherStopped(boolean waitNcm, boolean waitRndis, long timeoutMs) {
        long mask = (waitNcm ? FUNC_NCM : 0L) | (waitRndis ? FUNC_RNDIS : 0L);
        if (mask == 0L) return;
        long deadline = SystemClock.elapsedRealtime() + timeoutMs;
        while (SystemClock.elapsedRealtime() < deadline) {
            long f = getCurrentFunctionsSafe();
            boolean ncmGone = !waitNcm || (!isNetworkIfaceUp("ncm0") && !isNcmLinkedInConfig());
            boolean rndisGone = !waitRndis || (!isNetworkIfaceUp("rndis0") && !isRndisLinkedInConfig());
            if ((f & mask) == 0L && ncmGone && rndisGone) {
                sleepQuiet(25L);
                return;
            }
            sleepQuiet(20L);
        }
    }

    private static boolean anyPidAlive(List<Integer> pids) {
        for (int pid : pids) {
            if (pid > 0 && new File("/proc/" + pid).exists()) return true;
        }
        return false;
    }

    private static boolean pidMatchesName(int pid, String procName) {
        if (pid <= 0) return false;
        try {
            byte[] raw = Files.readAllBytes(Paths.get("/proc", String.valueOf(pid), "cmdline"));
            if (raw.length == 0) return false;
            int end = 0;
            while (end < raw.length && raw[end] != 0) end++;
            String arg0 = new String(raw, 0, end, StandardCharsets.UTF_8);
            return arg0.equals(procName) || arg0.endsWith("/" + procName);
        } catch (Throwable ignored) {
            return false;
        }
    }

    private static int findSinglePidByName(String procName) {
        List<Integer> pids = findPidsByName(procName);
        return pids.isEmpty() ? -1 : pids.get(0);
    }

    private static List<Integer> findPidsByName(String procName) {
        if (HAL_PROC_NAME.equals(procName)) {
            int cached = sCachedHalPid;
            if (pidMatchesName(cached, HAL_PROC_NAME)) {
                return Collections.singletonList(cached);
            }
        } else if ("system_server".equals(procName)) {
            int cached = sCachedSysServerPid;
            if (pidMatchesName(cached, "system_server")) {
                return Collections.singletonList(cached);
            }
        }
        List<Integer> result = new ArrayList<>();
        File[] dirs = new File("/proc").listFiles();
        if (dirs == null) return result;
        for (File d : dirs) {
            String name = d.getName();
            if (name.isEmpty() || name.charAt(0) < '0' || name.charAt(0) > '9') continue;
            try {
                byte[] raw = Files.readAllBytes(Paths.get(d.getAbsolutePath(), "cmdline"));
                if (raw.length == 0) continue;
                int end = 0;
                while (end < raw.length && raw[end] != 0) end++;
                String arg0 = new String(raw, 0, end, StandardCharsets.UTF_8);
                if (arg0.equals(procName) || arg0.endsWith("/" + procName)) {
                    result.add(Integer.parseInt(name));
                }
            } catch (Throwable ignored) {
            }
        }
        if (!result.isEmpty()) {
            if (HAL_PROC_NAME.equals(procName)) {
                sCachedHalPid = result.get(0);
            } else if ("system_server".equals(procName)) {
                sCachedSysServerPid = result.get(0);
            }
        }
        return result;
    }

    /**
     * Finds running ghostport-engine PIDs filtered strictly by role:
     * hidMode=true  -> ONLY processes with "--hid-mode" or "/dev/usb-ffs/gphid" in cmdline
     * hidMode=false -> ONLY storage processes (without "--hid-mode", plus legacy usbdeck-dvd)
     */
    private static List<Integer> findEnginePids(boolean hidMode) {
        return findEnginePidsByRole(hidMode ? "hid" : "storage");
    }

    private static List<Integer> findEnginePidsByRole(String wantRole) {
        List<Integer> result = new ArrayList<>();
        File[] dirs = new File("/proc").listFiles();
        if (dirs == null) return result;
        for (File d : dirs) {
            String name = d.getName();
            if (name.isEmpty() || name.charAt(0) < '0' || name.charAt(0) > '9') continue;
            try {
                byte[] raw = Files.readAllBytes(Paths.get(d.getAbsolutePath(), "cmdline"));
                if (raw.length == 0) continue;
                int end = 0;
                while (end < raw.length && raw[end] != 0) end++;
                String arg0 = new String(raw, 0, end, StandardCharsets.UTF_8);
                boolean isGhostEngine = arg0.equals("ghostport-engine") || arg0.endsWith("/ghostport-engine");
                boolean isLegacyStorage = "storage".equals(wantRole) && (arg0.equals("usbdeck-dvd") || arg0.endsWith("/usbdeck-dvd"));
                if (!isGhostEngine && !isLegacyStorage) continue;
                if (isLegacyStorage) {
                    result.add(Integer.parseInt(name));
                    continue;
                }
                String role = "storage";
                int pos = end + 1;
                while (pos < raw.length) {
                    int next = pos;
                    while (next < raw.length && raw[next] != 0) next++;
                    if (next > pos) {
                        String arg = new String(raw, pos, next - pos, StandardCharsets.UTF_8);
                        if ("--hid-mode".equals(arg) || arg.startsWith("--hid-mode=") || FFS_HID_MNT_DIR.equals(arg)) {
                            role = "hid";
                            break;
                        }
                        if ("--net-mode".equals(arg) || arg.startsWith("--net-mode=") || FFS_NET_MNT_DIR.equals(arg)) {
                            role = "net";
                            break;
                        }
                    }
                    pos = next + 1;
                }
                if (wantRole.equals(role)) {
                    result.add(Integer.parseInt(name));
                }
            } catch (Throwable ignored) {
            }
        }
        return result;
    }

    // ==================== AltDusB (LSPosed/AltDusB) Compatibility ====================

    private static boolean isAltDusbInstalled() {
        return new File(ALTDUSB_BIN).canExecute() && new File(ALTDUSB_CONFIG_PATH).isFile();
    }

    private static boolean isAltDusbDaemonRunning() {
        if (!isAltDusbInstalled()) return false;
        return !findPidsByName("altdusb").isEmpty() || new File(ALTDUSB_CONTROL_SOCK).exists();
    }

    private static Map<String, Object> readAltDusbConfig() {
        String raw = readTrim(ALTDUSB_CONFIG_PATH);
        if (raw.isEmpty()) return new LinkedHashMap<>();
        return JsonUtil.parseObject(raw);
    }

    private static boolean isAltDusbEnabled() {
        if (!isAltDusbDaemonRunning()) return false;
        return JsonUtil.bool(readAltDusbConfig(), "enabled", false);
    }

    private static String getAltDusbUsbMode() {
        if (!isAltDusbEnabled()) return "none";
        return JsonUtil.str(readAltDusbConfig(), "usb", "off").trim().toLowerCase(Locale.ROOT);
    }

    private static boolean isAltDusbUsbAlways() {
        return "always".equals(getAltDusbUsbMode());
    }

    private static boolean isAltDusbActiveForAdb() {
        return isAltDusbEnabled() && !isNativeAdbReady();
    }

    private static boolean isAltDusbTransitioning() {
        return new File(ALTDUSB_FUNC_DIR).isDirectory()
                || new File(ALTDUSB_EARLY_FUNC_DIR).isDirectory();
    }

    private static boolean configureAltDusbUsbMode(String targetMode) {
        if (!isAltDusbDaemonRunning()) return false;
        try {
            Map<String, Object> cfg = readAltDusbConfig();
            if (cfg.isEmpty()) return false;
            String cur = JsonUtil.str(cfg, "usb", "off").trim().toLowerCase(Locale.ROOT);
            if (targetMode.equals(cur)) return true;
            cfg.put("usb", targetMode);
            Map<String, Object> req = new LinkedHashMap<>();
            req.put("op", "configure");
            req.put("config", cfg);
            String json = JsonUtil.stringify(req);
            String b64 = Base64.getUrlEncoder().withoutPadding()
                    .encodeToString(json.getBytes(StandardCharsets.UTF_8));
            ProcessBuilder pb = new ProcessBuilder(ALTDUSB_BIN, "ctl", "--request", b64);
            pb.redirectErrorStream(true);
            Process p = pb.start();
            String out;
            try (InputStream in = p.getInputStream()) {
                out = JsonUtil.readAll(in);
            }
            boolean finished = p.waitFor(4, TimeUnit.SECONDS);
            if (!finished) {
                p.destroyForcibly();
                log("configureAltDusbUsbMode(" + targetMode + ") timed out");
                return false;
            }
            boolean ok = p.exitValue() == 0 && out.contains("\"ok\":true");
            log("configureAltDusbUsbMode(" + targetMode + "): ok=" + ok
                    + (ok ? "" : (" out=" + out.trim())));
            return ok;
        } catch (Throwable t) {
            log("configureAltDusbUsbMode(" + targetMode + ") error: " + t);
            return false;
        }
    }

    private static boolean isAltDusbSessionRunning() {
        File procDir = new File("/proc");
        String[] entries = procDir.list();
        if (entries == null) return false;
        for (String name : entries) {
            if (name.isEmpty() || !Character.isDigit(name.charAt(0))) continue;
            try {
                byte[] raw = Files.readAllBytes(Paths.get("/proc", name, "cmdline"));
                if (raw.length == 0) continue;
                String cmd = new String(raw, StandardCharsets.UTF_8);
                if (cmd.contains("altdusb") && cmd.contains("usb-session")) {
                    return true;
                }
            } catch (Throwable ignored) {
            }
        }
        return false;
    }

    private static void cleanupOrphanAltDusbFuncDirLocked() {
        File funcDir = new File(ALTDUSB_FUNC_DIR);
        if (!funcDir.isDirectory()) return;
        if (isAltDusbLinkedInConfig() || isAltDusbSessionRunning()) return;
        try {
            if (Files.deleteIfExists(Paths.get(ALTDUSB_FUNC_DIR))) {
                log("Cleaned orphaned " + ALTDUSB_FUNC_DIR + " directory so AltDusB can re-attach cleanly");
            }
        } catch (Throwable ignored) {
        }
    }

    private void pauseAltDusbForReasonLocked(String reason) {
        if (!isAltDusbActiveForAdb() || !isAltDusbUsbAlways()) return;
        mAltDusbIgnoreBounceUntilMs = SystemClock.elapsedRealtime() + 5000L;
        if (configureAltDusbUsbMode("boot")) {
            mAltDusbPausedReason = reason;
            writeFileText(ALTDUSB_SUSPEND_REASON_PATH, reason);
            log("Paused AltDusB USB -> boot (reason=" + reason + "; will auto-restore usb=always)");
        }
    }

    private void restoreAltDusbIfPausedByGhostPort(String trigger) {
        String reason = mAltDusbPausedReason;
        if (reason == null || reason.isEmpty()) {
            reason = readTrim(ALTDUSB_SUSPEND_REASON_PATH);
        }
        mAltDusbPausedReason = "";
        deletePathSilent(ALTDUSB_SUSPEND_REASON_PATH);
        mAltDusbBounceCount = 0;
        mAltDusbLastBounceMs = 0L;
        if (reason.isEmpty()) return;
        if (isAltDusbActiveForAdb() && "boot".equals(getAltDusbUsbMode())) {
            cleanupOrphanAltDusbFuncDirLocked();
            if (configureAltDusbUsbMode("always")) {
                log("Restored AltDusB usb=always (trigger=" + trigger + ", previous_pause=" + reason + ")");
            }
        }
    }

    /**
     * Cleanly releases AltDusB's ConfigFS link while UDC is unbound and waits briefly for
     * AltDusB's lifecycle monitor (100ms poll) to reap usb-session & rmdir ffs.altdusb
     * so its subsequent Stage::Join/Live re-attach never collides with EEXIST.
     */
    private void releaseAltDusbLinkAndWaitLocked() {
        mAltDusbIgnoreBounceUntilMs = SystemClock.elapsedRealtime() + 5000L;
        boolean linked = isAltDusbLinkedInConfig();
        File funcDir = new File(ALTDUSB_FUNC_DIR);
        if (!linked && !funcDir.isDirectory()) return;
        try {
            Files.deleteIfExists(Paths.get(CONFIG_DIR, ALTDUSB_LINK_NAME));
        } catch (Throwable ignored) {
        }
        long deadline = SystemClock.elapsedRealtime() + 750L;
        while (SystemClock.elapsedRealtime() < deadline && funcDir.isDirectory()) {
            sleepQuiet(25L);
        }
        if (funcDir.isDirectory() && !isAltDusbLinkedInConfig() && !isAltDusbSessionRunning()) {
            cleanupOrphanAltDusbFuncDirLocked();
        }
        mLastAltDusbPresent = isAltDusbLinkedInConfig() || funcDir.isDirectory();
    }

    /**
     * Waits while UDC is unbound and GhostPort functions are already linked so AltDusB can
     * attach its FunctionFS interface via Stage::Join before UDC is bound once atomically,
     * eliminating Stage::Live post-enumeration UDC unbind/rebind disconnect flashes.
     */
    private boolean waitForAltDusbStageJoinLocked(long timeoutMs) {
        cleanupOrphanAltDusbFuncDirLocked();
        long start = SystemClock.elapsedRealtime();
        long deadline = start + timeoutMs;
        while (SystemClock.elapsedRealtime() < deadline) {
            if (isAltDusbLinkedInConfig()) {
                mLastAltDusbPresent = true;
                mAltDusbIgnoreBounceUntilMs = SystemClock.elapsedRealtime() + 5000L;
                log("AltDusB Stage::Join attached in " + (SystemClock.elapsedRealtime() - start)
                        + "ms; binding UDC atomically");
                return true;
            }
            if (!isUdcEmpty() || isNativeAdbReady() || !isAltDusbUsbAlways()) {
                return false;
            }
            sleepQuiet(40L);
        }
        log("AltDusB Stage::Join wait (" + timeoutMs + "ms) elapsed; binding UDC directly");
        return false;
    }

    private static boolean isNativeAdbReady() {
        boolean procAlive = "running".equals(SystemProperties.get("init.svc.adbd", ""))
                || !findPidsByName("adbd").isEmpty();
        return procAlive && new File("/dev/usb-ffs/adb/ep1").exists();
    }

    private static boolean isAdbReady() {
        return isNativeAdbReady() || isAltDusbUsbAlways();
    }

    private static boolean isMtpLinkedInConfig() {
        for (String t : listConfigFunctionTargets()) {
            if (t.contains("ffs.mtp")) return true;
        }
        return false;
    }

    private static boolean isPtpLinkedInConfig() {
        for (String t : listConfigFunctionTargets()) {
            if (t.contains("ptp")) return true;
        }
        return false;
    }

    private static boolean isFfsNetLinked() {
        for (String t : listConfigFunctionTargets()) {
            if (t.contains("ffs.gpnet") || t.contains("ncm.gp0") || t.contains("rndis.gp0")) return true;
        }
        return false;
    }

    private static boolean isStockSystemTetherLinked() {
        for (String t : listConfigFunctionTargets()) {
            if (t.contains("gsi.rndis") || t.contains("ncm.gs6")) return true;
        }
        return false;
    }

    private static boolean isNcmLinkedInConfig() {
        for (String t : listConfigFunctionTargets()) {
            if (t.contains("ncm")) return true;
        }
        return isFfsNetLinked() && "ncm".equals(sActiveNetMode);
    }

    private static boolean isRndisLinkedInConfig() {
        for (String t : listConfigFunctionTargets()) {
            if (t.contains("rndis")) return true;
        }
        return isFfsNetLinked() && "rndis".equals(sActiveNetMode);
    }

    private static boolean isMassStorageLinked() {
        for (String t : listConfigFunctionTargets()) {
            if (t.contains("mass_storage")) return true;
        }
        return false;
    }

    private static boolean isFfsStorageLinked() {
        for (String t : listConfigFunctionTargets()) {
            if (t.contains("ffs.ghostport") || t.contains("ffs.usbdeck")) return true;
        }
        return false;
    }

    private static boolean isStorageFunctionLinked() {
        return isMassStorageLinked() || isFfsStorageLinked();
    }

    private List<LunSpec> getEffectiveActiveLuns() {
        if (mVirtualDriveActive && ("ghostport_go".equals(mActiveEngine) || "go_v5".equals(mActiveEngine) || "ffs_dvd".equals(mActiveEngine)) && !mActiveLuns.isEmpty()) {
            return new ArrayList<>(mActiveLuns);
        }
        return readKernelActiveLuns();
    }

    private static boolean isFfsHidLinked() {
        for (String t : listConfigFunctionTargets()) {
            if (t.contains("ffs.gphid")) return true;
        }
        return false;
    }

    private static boolean isKernelHidLinked() {
        for (String t : listConfigFunctionTargets()) {
            if (t.contains("hid.")) return true;
        }
        return false;
    }

    private static boolean isHidLinked() {
        return isKernelHidLinked() || isFfsHidLinked();
    }

    private static void removeHidLinksOnly() {
        try (DirectoryStream<Path> ds = Files.newDirectoryStream(Paths.get(CONFIG_DIR))) {
            for (Path p : ds) {
                if (Files.isSymbolicLink(p)) {
                    String target = Files.readSymbolicLink(p).toString();
                    if (target.contains("hid.") || target.contains("ffs.gphid")) {
                        Files.deleteIfExists(p);
                    }
                }
            }
        } catch (Throwable ignored) {
        }
    }

    private static boolean isNativeAdbLinkedInConfig() {
        for (String t : listConfigFunctionTargets()) {
            if (t.contains("ffs.adb")) return true;
        }
        return false;
    }

    private static boolean isAltDusbLinkedInConfig() {
        for (String t : listConfigFunctionTargets()) {
            if (t.contains("ffs.altdusb")) return true;
        }
        return false;
    }

    private static boolean isAdbLinkedInConfig() {
        return isNativeAdbLinkedInConfig() || isAltDusbLinkedInConfig();
    }

    private static List<String> listConfigFunctionTargets() {
        List<String> out = new ArrayList<>();
        try (DirectoryStream<Path> ds = Files.newDirectoryStream(Paths.get(CONFIG_DIR))) {
            for (Path p : ds) {
                if (Files.isSymbolicLink(p)) {
                    try { out.add(Files.readSymbolicLink(p).toString()); } catch (Throwable ignored) {}
                }
            }
        } catch (Throwable ignored) {
        }
        return out;
    }

    private static void clearConfigFunctionLinks() {
        try (DirectoryStream<Path> ds = Files.newDirectoryStream(Paths.get(CONFIG_DIR))) {
            for (Path p : ds) {
                String nm = p.getFileName().toString();
                if (Files.isSymbolicLink(p) || nm.startsWith("function") || (nm.startsWith("f") && !nm.equals("strings"))) {
                    if (!Files.isDirectory(p, LinkOption.NOFOLLOW_LINKS)) {
                        Files.deleteIfExists(p);
                    }
                }
            }
        } catch (Throwable t) {
            log("clearConfigFunctionLinks note: " + t);
        }
    }

    private static void removeStorageLinksOnly() {
        try (DirectoryStream<Path> ds = Files.newDirectoryStream(Paths.get(CONFIG_DIR))) {
            for (Path p : ds) {
                if (Files.isSymbolicLink(p)) {
                    String target = Files.readSymbolicLink(p).toString();
                    if (target.contains("mass_storage") || target.contains("ffs.ghostport") || target.contains("ffs.usbdeck")) {
                        Files.deleteIfExists(p);
                    }
                }
            }
        } catch (Throwable ignored) {
        }
    }

    private static String findFreeConfigSlot() {
        for (int i = 0; i < 16; i++) {
            String name = "function" + i;
            if (!Files.exists(Paths.get(CONFIG_DIR, name), LinkOption.NOFOLLOW_LINKS)) {
                return name;
            }
        }
        return "function_gp_" + (SystemClock.elapsedRealtime() % 10000L);
    }

    private static String getUsbController() {
        for (String prop : new String[]{"sys.usb.controller", "vendor.usb.controller", "ro.boot.usbcontroller"}) {
            String v = SystemProperties.get(prop, "").trim();
            if (!v.isEmpty()) return v;
        }
        String[] list = new File("/sys/class/udc").list();
        if (list != null && list.length > 0) return list[0].trim();
        return "a600000.dwc3";
    }

    private static void saveOriginalSerialIfNeeded() {
        String cur = readTrim(GADGET_DIR + "/strings/0x409/serialnumber");
        if (!Files.exists(Paths.get(SAVED_SERIAL_PATH)) && !cur.isEmpty() && cur.length() < 12) {
            writeFileText(SAVED_SERIAL_PATH, cur);
        }
    }

    private static String buildBotSerial() {
        saveOriginalSerialIfNeeded();
        String base = readTrim(SAVED_SERIAL_PATH);
        if (base.isEmpty()) base = readTrim(GADGET_DIR + "/strings/0x409/serialnumber");
        StringBuilder hex = new StringBuilder();
        for (int i = 0; i < base.length(); i++) {
            char c = Character.toUpperCase(base.charAt(i));
            if ((c >= '0' && c <= '9') || (c >= 'A' && c <= 'F')) hex.append(c);
        }
        while (hex.length() < 12) hex.insert(0, '0');
        return hex.length() > 12 ? hex.substring(hex.length() - 12) : hex.toString();
    }

    private static boolean isNetworkIfaceUp(String iface) {
        Path flagsPath = Paths.get("/sys/class/net", iface, "flags");
        if (!Files.exists(flagsPath)) return false;
        String hex = readTrim(flagsPath.toString());
        try {
            if (hex.startsWith("0x") || hex.startsWith("0X")) {
                return (Long.parseLong(hex.substring(2), 16) & 1L) != 0;
            }
        } catch (Throwable ignored) {
        }
        return true;
    }

    private static String getIfaceIpv4(String iface) {
        try {
            NetworkInterface ni = NetworkInterface.getByName(iface);
            if (ni == null) return "";
            Enumeration<InetAddress> addrs = ni.getInetAddresses();
            while (addrs.hasMoreElements()) {
                InetAddress a = addrs.nextElement();
                String host = a.getHostAddress();
                if (host != null && !host.contains(":") && !a.isLoopbackAddress()) {
                    return host;
                }
            }
        } catch (Throwable ignored) {
        }
        return "";
    }

    private static void bringIfaceDownQuiet(String iface) {
        if (Files.exists(Paths.get("/sys/class/net", iface))) {
            execQuiet("/system/bin/ip", "link", "set", iface, "down");
        }
    }

    // ==================== Status Builder ====================

    private Map<String, Object> buildStatusMap() {
        long funcs = getCurrentFunctionsSafe();
        List<Integer> halPids = findPidsByName(HAL_PROC_NAME);
        StringBuilder halStates = new StringBuilder();
        for (int pid : halPids) {
            String st = "";
            for (String line : readTrim("/proc/" + pid + "/status").split("\n")) {
                if (line.startsWith("State:")) { st = line.substring(6).trim(); break; }
            }
            if (halStates.length() > 0) halStates.append(" ");
            halStates.append(pid).append("(").append(st).append(")");
        }

        List<LunSpec> activeLuns = getEffectiveActiveLuns();
        List<Map<String, Object>> lunList = new ArrayList<>();
        for (LunSpec sp : activeLuns) {
            File f = new File(sp.kernelPath);
            Map<String, Object> lm = new LinkedHashMap<>();
            lm.put("lun", sp.lun);
            lm.put("path", sp.displayPath);
            lm.put("kernel_path", sp.kernelPath);
            lm.put("name", f.getName());
            lm.put("is_dir", f.isDirectory());
            lm.put("size", f.isDirectory() ? 0L : f.length());
            lm.put("drive_mode", sp.driveMode);
            lm.put("cdrom", sp.cdrom);
            lm.put("ro", sp.ro);
            lunList.add(lm);
        }

        boolean mscLinked = isStorageFunctionLinked();
        boolean ffsStorageLinked = isFfsStorageLinked();
        boolean hidLinked = isHidLinked();
        boolean nativeAdbLinked = isNativeAdbLinkedInConfig();
        boolean altDusbLinked = isAltDusbLinkedInConfig();
        boolean altDusbEnabled = isAltDusbEnabled();
        String altDusbUsbMode = getAltDusbUsbMode();
        boolean altDusbAlways = "always".equals(altDusbUsbMode);
        boolean mtpLinked = isMtpLinkedInConfig();
        boolean ncmLinked = isNcmLinkedInConfig();
        boolean rndisLinked = isRndisLinkedInConfig();
        String effNetMode = (mCompositeCustomActive && !"none".equals(mNetMode)) ? mNetMode
                : (ncmLinked ? "ncm" : (rndisLinked ? "rndis" : "none"));
        String effectiveHidMode = mHidActive ? mHidMode : "none";
        boolean adbLinked = nativeAdbLinked || altDusbLinked
                || (altDusbAlways && !"apple".equals(effectiveHidMode));
        int hidStreamPort = (mHidActive && ("ptp".equals(mHidMode) || "apple".equals(mHidMode)))
                ? HID_TOUCH_STREAM_PORT : HID_STREAM_PORT;

        List<String> activeFuncs = new ArrayList<>();
        if (mscLinked && !activeLuns.isEmpty()) {
            activeFuncs.add(activeLuns.get(0).driveMode);
        }
        if ("ncm".equals(effNetMode)) activeFuncs.add("ncm");
        else if ("rndis".equals(effNetMode)) activeFuncs.add("rndis");
        if (mtpLinked && (mMtpEnabled || ((funcs & FUNC_MTP) != 0))) activeFuncs.add("mtp");
        if (hidLinked) activeFuncs.add(effectiveHidMode);
        if (adbLinked) activeFuncs.add("adb");

        String modeName;
        if (activeFuncs.size() > 1) {
            modeName = String.join("+", activeFuncs);
        } else if (mscLinked && !activeLuns.isEmpty()) {
            modeName = "composite".equals(mMountStrategy) ? "composite_msc" : "bootable_msc";
        } else if (hidLinked) {
            modeName = mHidComposite ? "composite_hid" : "hid";
        } else if ("ncm".equals(effNetMode) || (funcs & FUNC_NCM) != 0) {
            modeName = "ncm";
        } else if ("rndis".equals(effNetMode) || (funcs & FUNC_RNDIS) != 0) {
            modeName = "rndis";
        } else if ((funcs & FUNC_MTP) != 0) {
            modeName = "mtp";
        } else if ((funcs & FUNC_PTP) != 0) {
            modeName = "ptp";
        } else if (adbLinked) {
            modeName = "adb";
        } else {
            modeName = "charging";
        }

        Map<String, Object> m = new LinkedHashMap<>();
        m.put("version", VERSION);
        m.put("active_mode", modeName);
        m.put("udc", readTrim(GADGET_DIR + "/UDC"));
        m.put("kernel_state", readTrim("/sys/class/android_usb/android0/state"));
        m.put("data_role", readTrim("/sys/class/typec/port0/data_role"));
        m.put("power_role", readTrim("/sys/class/typec/port0/power_role"));
        m.put("typec_port_type", readTrim("/sys/class/typec/port0/port_type"));
        m.put("typec_preferred_role", readTrim("/sys/class/typec/port0/preferred_role"));
        m.put("typec_guard_locked_sink", mTypeCPortTypeLockedSink);
        m.put("typec_manual_role", mManualTypeCRole);
        m.put("typec_partner_connected", isTypeCPartnerConnected());
        m.put("typec_partner_pd", readTypeCPartnerPdSupport());
        m.put("typec_otg_yielded", mOtgHostYielded);
        m.put("usb_host_storage_attached", hasAttachedUsbHostStorage());
        m.put("vbus_online", "1".equals(readTrim("/sys/class/power_supply/usb/online")));
        m.put("vbus_present", "1".equals(readTrim("/sys/class/power_supply/usb/present")));
        m.put("usb_funcs", funcsToName(funcs));
        m.put("usb_funcs_raw", funcs);
        m.put("configfs_links", listConfigFunctionTargets());
        m.put("vid", readTrim(GADGET_DIR + "/idVendor"));
        m.put("pid", readTrim(GADGET_DIR + "/idProduct"));
        m.put("speed", readTrim(GADGET_DIR + "/max_speed"));
        m.put("os_desc_use", readTrim(OS_DESC_DIR + "/use"));
        m.put("os_desc_linked", Files.exists(Paths.get(OS_DESC_LINK), LinkOption.NOFOLLOW_LINKS));
        m.put("mount_active", mscLinked && !activeLuns.isEmpty());
        m.put("mount_strategy", mMountStrategy);
        m.put("usb_speed", mUsbSpeed);
        m.put("storage_engine", ffsStorageLinked ? "ghostport_go" : (isMassStorageLinked() ? "kernel_msc" : "none"));
        boolean storageEngineAlive = mFfsStorageProc != null && mFfsStorageProc.isAlive();
        boolean hidEngineAlive = mFfsHidProc != null && mFfsHidProc.isAlive();
        m.put("engine_alive", storageEngineAlive);
        m.put("dvd_engine_alive", storageEngineAlive);
        m.put("hid_engine_alive", hidEngineAlive);
        m.put("max_luns", MAX_LUNS);
        m.put("luns", lunList);
        boolean ventoyReady = isVentoyPayloadReady();
        m.put("ventoy_ready", ventoyReady);
        m.put("ventoy_version", ventoyReady ? getVentoyVersion() : "");
        m.put("ventoy_dir", VENTOY_DIR);
        synchronized (mDirsLock) {
            m.put("image_dirs", new ArrayList<>(mImageDirs));
            m.put("default_image_dir", mDefaultImageDir);
            m.put("scan_recursive", mScanRecursive);
        }
        m.put("hid_active", hidLinked);
        m.put("hid_mode", effectiveHidMode);
        m.put("hid_composite", mHidComposite);
        m.put("hid_stream_port", hidStreamPort);
        m.put("gesture_guard_active", mGestureGuardActive);
        m.put("hid_kbd_dev", hidLinked ? mHid.getKbdDevPath() : "");
        m.put("hid_mouse_dev", (hidLinked && "mouse".equals(effectiveHidMode)) ? mHid.getMouseDevPath() : "");
        m.put("net_mode", effNetMode);
        m.put("adb_active", adbLinked);
        m.put("mtp_active", mtpLinked && (mMtpEnabled || ((funcs & FUNC_MTP) != 0)));
        m.put("composite_custom", mCompositeCustomActive);
        m.put("active_functions", activeFuncs);
        Map<String, Object> selfNet = readNetStatusFile();
        boolean netEngineAlive = mFfsNetProc != null && mFfsNetProc.isAlive();
        String selfNetIf = JsonUtil.str(selfNet, "iface", mNetIface);
        String selfNetIp = !selfNetIf.isEmpty() ? getIfaceIpv4(selfNetIf) : JsonUtil.str(selfNet, "gateway_ip", "");
        boolean selfNetUp = !selfNetIf.isEmpty() && isNetworkIfaceUp(selfNetIf);
        boolean selfNetIsRndis = netEngineAlive && "rndis".equals(mNetMode);
        boolean selfNetIsNcm = netEngineAlive && "ncm".equals(mNetMode);

        m.put("net_engine_alive", netEngineAlive);
        m.put("net_backend", netEngineAlive ? mNetBackend : "none");
        m.put("net_iface", netEngineAlive ? selfNetIf : "");
        m.put("net_upstream", netEngineAlive ? JsonUtil.str(selfNet, "upstream", "") : "");
        m.put("net_via_vpn", netEngineAlive && JsonUtil.bool(selfNet, "via_vpn", false));
        m.put("net_follow_vpn", mNetFollowVpn);

        m.put("rndis_exists", selfNetIsRndis ? !selfNetIf.isEmpty() : Files.exists(Paths.get("/sys/class/net/rndis0")));
        m.put("rndis_up", selfNetIsRndis ? selfNetUp : isNetworkIfaceUp("rndis0"));
        m.put("rndis_ip", selfNetIsRndis ? selfNetIp : getIfaceIpv4("rndis0"));
        m.put("ncm_exists", selfNetIsNcm ? !selfNetIf.isEmpty() : Files.exists(Paths.get("/sys/class/net/ncm0")));
        m.put("ncm_up", selfNetIsNcm ? selfNetUp : isNetworkIfaceUp("ncm0"));
        m.put("ncm_ip", selfNetIsNcm ? selfNetIp : getIfaceIpv4("ncm0"));
        boolean dhcp67 = netEngineAlive ? JsonUtil.bool(selfNet, "dhcp_port67", false)
                : ("ncm".equals(effNetMode) ? hasUdpPort67ForIface("ncm0")
                : ("rndis".equals(effNetMode) ? hasUdpPort67ForIface("rndis0") : false));
        m.put("dhcp_port67", dhcp67);
        m.put("adb_ready", isAdbReady());
        m.put("adb_provider", isNativeAdbReady() ? "adbd" : (altDusbEnabled ? "altdusb" : "none"));
        m.put("altdusb_enabled", altDusbEnabled);
        m.put("altdusb_usb_mode", altDusbUsbMode);
        m.put("altdusb_linked", altDusbLinked);
        m.put("altdusb_paused_reason", mAltDusbPausedReason);
        m.put("altdusb_bounce_count", mAltDusbBounceCount);
        m.put("adbd_state", SystemProperties.get("init.svc.adbd", ""));
        m.put("hal_state", halStates.length() == 0 ? "NOT RUNNING" : halStates.toString());
        m.put("charge_suspended", isChargeSuspended());
        m.put("battery_status", readTrim("/sys/class/power_supply/battery/status"));
        m.put("battery_pct", readTrim("/sys/class/power_supply/battery/capacity"));
        m.put("daemon_pid", getMyPid());
        m.put("in_global_mnt_ns", isInGlobalMountNamespace());
        m.put("system_server_pid", findSinglePidByName("system_server"));
        m.put("sys_usb_state", SystemProperties.get("sys.usb.state", ""));
        m.put("sys_usb_config", SystemProperties.get("sys.usb.config", ""));
        return m;
    }

    @SuppressWarnings("unchecked")
    private static void printStatusFormatted(Map<String, Object> m) {
        System.out.println("=== GhostPort v" + JsonUtil.str(m, "version", VERSION) + " Unified Controller Status ===");
        System.out.println("Active Mode      : " + JsonUtil.str(m, "active_mode", ""));
        System.out.println("UDC              : [" + JsonUtil.str(m, "udc", "") + "]");
        System.out.println("Kernel USB State : " + JsonUtil.str(m, "kernel_state", ""));
        System.out.println("Type-C Role      : data=" + JsonUtil.str(m, "data_role", "")
                + " | power=" + JsonUtil.str(m, "power_role", "")
                + " | policy=" + JsonUtil.str(m, "typec_manual_role", "auto")
                + (JsonUtil.bool(m, "typec_guard_locked_sink", false) ? " [LOCKED_SINK]" : ""));
        System.out.println("VBUS             : online=" + (JsonUtil.bool(m, "vbus_online", false) ? 1 : 0)
                + " present=" + (JsonUtil.bool(m, "vbus_present", false) ? 1 : 0));
        System.out.println("UsbManager Funcs : " + JsonUtil.str(m, "usb_funcs", ""));
        System.out.println("ConfigFS b.1     : " + m.get("configfs_links"));
        System.out.println("VID:PID / Speed  : " + JsonUtil.str(m, "vid", "") + ":"
                + JsonUtil.str(m, "pid", "") + " (" + JsonUtil.str(m, "speed", "") + ")");
        System.out.println("OS Desc          : use=" + JsonUtil.str(m, "os_desc_use", "")
                + " b.1_linked=" + JsonUtil.bool(m, "os_desc_linked", false));
        List<Object> luns = (m.get("luns") instanceof List) ? (List<Object>) m.get("luns") : Collections.emptyList();
        if (luns.isEmpty()) {
            System.out.println("Virtual Drives   : none (0/" + JsonUtil.numInt(m, "max_luns", MAX_LUNS) + " LUNs)");
        } else {
            System.out.println("Virtual Drives   : " + luns.size() + " mounted [strategy=" + JsonUtil.str(m, "mount_strategy", "pure")
                    + ", speed=" + JsonUtil.str(m, "usb_speed", "hs")
                    + ", engine=" + JsonUtil.str(m, "storage_engine", "ghostport_go") + "]");
            for (Object o : luns) {
                if (o instanceof Map) {
                    Map<String, Object> lm = (Map<String, Object>) o;
                    System.out.println("  - lun." + JsonUtil.numInt(lm, "lun", 0)
                            + ": file=[" + JsonUtil.str(lm, "path", "") + "]"
                            + " mode=" + JsonUtil.str(lm, "drive_mode", JsonUtil.bool(lm, "cdrom", false) ? "dvd" : "hdd")
                            + " ro=" + (JsonUtil.bool(lm, "ro", false) ? 1 : 0));
                }
            }
        }
        System.out.println("Ventoy Core      : " + (JsonUtil.bool(m, "ventoy_ready", false)
                ? ("READY (v" + JsonUtil.str(m, "ventoy_version", "") + ")")
                : "NOT INSTALLED"));
        System.out.println("rndis0           : exists=" + JsonUtil.bool(m, "rndis_exists", false)
                + " up=" + JsonUtil.bool(m, "rndis_up", false)
                + (JsonUtil.str(m, "rndis_ip", "").isEmpty() ? "" : " ip=" + JsonUtil.str(m, "rndis_ip", "")));
        System.out.println("ncm0             : exists=" + JsonUtil.bool(m, "ncm_exists", false)
                + " up=" + JsonUtil.bool(m, "ncm_up", false)
                + (JsonUtil.str(m, "ncm_ip", "").isEmpty() ? "" : " ip=" + JsonUtil.str(m, "ncm_ip", "")));
        String hidModeStr = JsonUtil.str(m, "hid_mode", "none");
        System.out.println("USB HID Input    : active=" + JsonUtil.bool(m, "hid_active", false)
                + " mode=" + hidModeStr
                + (JsonUtil.bool(m, "hid_active", false)
                ? (" port=" + JsonUtil.numInt(m, "hid_stream_port", HID_STREAM_PORT)
                + " kbd=" + JsonUtil.str(m, "hid_kbd_dev", "?")
                + ("mouse".equals(hidModeStr) ? (" mouse=" + JsonUtil.str(m, "hid_mouse_dev", "?")) : "")) : ""));
        System.out.println("Composite Matrix : net=" + JsonUtil.str(m, "net_mode", "none")
                + " adb=" + JsonUtil.bool(m, "adb_active", false)
                + " mtp=" + JsonUtil.bool(m, "mtp_active", false)
                + " funcs=" + m.get("active_functions"));
        System.out.println("Charging         : " + (JsonUtil.bool(m, "charge_suspended", false) ? "SUSPENDED" : "ENABLED")
                + " (battery=" + JsonUtil.str(m, "battery_status", "") + " " + JsonUtil.str(m, "battery_pct", "") + "%)");
        String adbProv = JsonUtil.str(m, "adb_provider", "none");
        String altPaused = JsonUtil.str(m, "altdusb_paused_reason", "");
        System.out.println("ADB Ready        : " + JsonUtil.bool(m, "adb_ready", false)
                + " (provider=" + adbProv
                + ("altdusb".equals(adbProv)
                ? (", usb=" + JsonUtil.str(m, "altdusb_usb_mode", "off")
                + ", linked=" + JsonUtil.bool(m, "altdusb_linked", false)
                + (altPaused.isEmpty() ? "" : (", paused=" + altPaused)))
                : (", adbd=" + JsonUtil.str(m, "adbd_state", ""))) + ")");
        System.out.println("Gadget HAL       : " + JsonUtil.str(m, "hal_state", ""));
        System.out.println("Daemon / SysSrv  : daemon=" + JsonUtil.numInt(m, "daemon_pid", -1)
                + " system_server=" + JsonUtil.numInt(m, "system_server_pid", -1));
        System.out.println("Props            : sys.usb.state=" + JsonUtil.str(m, "sys_usb_state", "")
                + " sys.usb.config=" + JsonUtil.str(m, "sys_usb_config", ""));
    }

    // ==================== CLI Mode (Prefers Live Daemon RPC -> Single Source of Truth) ====================

    private int runCli(String[] args) {
        String cmd = args[0].trim().toLowerCase(Locale.ROOT);
        boolean wantJson = false;
        for (String a : args) {
            if ("--json".equals(a)) wantJson = true;
        }

        if ("help".equals(cmd) || "-h".equals(cmd) || "--help".equals(cmd)) {
            printUsage();
            return 0;
        }

        // Try live daemon RPC first so CLI & Android App share exact state
        String token = readTrim(ROOT_TOKEN_PATH);
        if (!token.isEmpty()) {
            try {
                Integer rpcCode = tryCliViaRpc(args, cmd, wantJson, token);
                if (rpcCode != null) return rpcCode;
            } catch (Throwable t) {
                log("CLI RPC fallback to direct mode: " + t);
            }
        }

        // Offline fallback if daemon is not up yet
        initAndroidContext();
        switch (cmd) {
            case "status": {
                Map<String, Object> m = buildStatusMap();
                if (wantJson) System.out.println(JsonUtil.stringify(m));
                else printStatusFormatted(m);
                return 0;
            }
            case "role": {
                String targetRole = args.length >= 2 ? args[1].trim().toLowerCase(Locale.ROOT) : "device";
                if ("dual".equals(targetRole) || "auto".equals(targetRole) || "restore".equals(targetRole)) {
                    mManualTypeCRole = "auto";
                    restoreTypeCRoleDefaults();
                } else if ("host".equals(targetRole) || "otg".equals(targetRole) || "host_source".equals(targetRole)) {
                    forceTypeCToHostRole("cli_direct_host", "host_source".equals(targetRole));
                } else if ("power-sink".equals(targetRole) || "power_sink".equals(targetRole)) {
                    setTypeCPowerRole("sink", "cli_power_sink");
                } else if ("power-source".equals(targetRole) || "power_source".equals(targetRole)) {
                    setTypeCPowerRole("source", "cli_power_source");
                } else if ("sink".equals(targetRole) || "lock".equals(targetRole)) {
                    mManualTypeCRole = "device";
                    lockTypeCPortTypeSinkHard("cli_direct_sink");
                    forceTypeCBackToDeviceRole("cli_direct_sink", true);
                } else {
                    mManualTypeCRole = "device";
                    forceTypeCBackToDeviceRole("cli_direct_device", true);
                }
                printStatusFormatted(buildStatusMap());
                return 0;
            }
            case "popup":
                launchUsbChooserActivity();
                System.out.println("Launched HyperOS USB options dialog.");
                return 0;
            case "charging":
            case "none":
            case "mtp":
            case "ptp":
            case "rndis":
            case "ncm":
                switchAndroidModeDirect("none".equals(cmd) ? "charging" : cmd);
                printStatusFormatted(buildStatusMap());
                return 0;
            case "heal":
                System.out.println(recoverBrokenAndroidGadgetIfNeeded("cli_heal"));
                printStatusFormatted(buildStatusMap());
                return 0;
            case "charge":
                return handleChargeDirect(args);
            case "mkimg":
                return handleMkimgDirect(args);
            default:
                printUsage();
                return 1;
        }
    }

    private Integer tryCliViaRpc(String[] args, String cmd, boolean wantJson, String token) throws IOException {
        String base = "http://127.0.0.1:" + RPC_PORT;
        JsonUtil.HttpReply reply;
        switch (cmd) {
            case "status":
                reply = JsonUtil.request("GET", base + "/api/status", token, null, 8000);
                break;
            case "charging":
            case "none":
            case "mtp":
            case "ptp":
            case "rndis":
            case "ncm": {
                Map<String, Object> req = new LinkedHashMap<>();
                req.put("mode", "none".equals(cmd) ? "charging" : cmd);
                reply = JsonUtil.request("POST", base + "/api/mode", token, JsonUtil.stringify(req), 12000);
                break;
            }
            case "mount":
            case "mount-dir": {
                if (args.length < 2) { printUsage(); return 1; }
                String path = args[1];
                int lun = 0;
                String driveMode = "mount-dir".equals(cmd) ? "dir_exfat" : "auto";
                Boolean roOverride = null;
                String strategy = "auto";
                String usbSpeed = null;
                String engine = "auto";
                boolean append = false;
                String netMode = null;
                Boolean adbFlag = null;
                Boolean mtpFlag = null;
                String hidFlag = null;
                for (int i = 2; i < args.length; i++) {
                    String a = args[i];
                    if ("--lun".equals(a) && i + 1 < args.length) lun = Integer.parseInt(args[++i]);
                    else if ("--ventoy".equals(a)) { driveMode = "ventoy"; }
                    else if ("--exfat".equals(a) || "--dir-exfat".equals(a)) { driveMode = "dir_exfat"; }
                    else if ("--dir-fat32".equals(a)) { driveMode = "dir_fat32"; }
                    else if ("--fat32".equals(a) || "--vfat".equals(a)) {
                        driveMode = "mount-dir".equals(cmd) ? "dir_fat32" : "fat32";
                    }
                    else if ("--cdrom".equals(a) || "--dvd".equals(a)) { driveMode = "dvd"; roOverride = true; }
                    else if ("--disk".equals(a) || "--hdd".equals(a)) { driveMode = "hdd"; }
                    else if ("--rw".equals(a)) { roOverride = false; if ("auto".equals(driveMode)) driveMode = "hdd"; }
                    else if ("--ro".equals(a)) { roOverride = true; }
                    else if ("--usb2".equals(a) || "--hs".equals(a)) { usbSpeed = "hs"; }
                    else if ("--usb3".equals(a) || "--ss".equals(a)) { usbSpeed = "ss"; }
                    else if ("--kernel".equals(a)) { engine = "kernel"; }
                    else if ("--go".equals(a)) { engine = "ghostport_go"; }
                    else if ("--composite".equals(a)) { strategy = "composite"; }
                    else if ("--pure".equals(a) || "--pure-bios".equals(a)) { strategy = "pure_bios"; }
                    else if ("--append".equals(a)) { append = true; }
                    else if ("--replace".equals(a)) { append = false; }
                    else if ("--ncm".equals(a)) { netMode = "ncm"; strategy = "composite"; }
                    else if ("--rndis".equals(a)) { netMode = "rndis"; strategy = "composite"; }
                    else if ("--adb".equals(a)) { adbFlag = true; strategy = "composite"; }
                    else if ("--mtp".equals(a)) { mtpFlag = true; strategy = "composite"; }
                    else if ("--ptp".equals(a)) { hidFlag = "ptp"; strategy = "composite"; }
                    else if ("--mouse".equals(a)) { hidFlag = "mouse"; strategy = "composite"; }
                }
                if (usbSpeed == null) {
                    usbSpeed = "pure_bios".equals(strategy) ? "hs" : "ss";
                }
                Map<String, Object> req = new LinkedHashMap<>();
                req.put("path", path);
                req.put("lun", lun);
                req.put("drive_mode", driveMode);
                if (roOverride != null) req.put("ro", roOverride);
                req.put("strategy", strategy);
                req.put("usb_speed", usbSpeed);
                req.put("engine", engine);
                req.put("append", append);
                if (netMode != null) req.put("net", netMode);
                if (adbFlag != null) req.put("adb", adbFlag);
                if (mtpFlag != null) req.put("mtp", mtpFlag);
                if (hidFlag != null) req.put("hid_mode", hidFlag);
                reply = JsonUtil.request("POST", base + "/api/mount", token, JsonUtil.stringify(req), 25000);
                break;
            }
            case "ventoy": {
                String sub = args.length >= 2 ? args[1].trim().toLowerCase(Locale.ROOT) : "status";
                if ("install".equals(sub)) {
                    String src = args.length >= 3 ? args[2] : "auto";
                    Map<String, Object> req = new LinkedHashMap<>();
                    req.put("source", src);
                    reply = JsonUtil.request("POST", base + "/api/ventoy/install", token, JsonUtil.stringify(req), 180000);
                } else if ("mount".equals(sub) && args.length >= 3) {
                    String dirPath = args[2];
                    String usbSpeed = null;
                    String strategy = "auto";
                    boolean ro = true;
                    String netMode = null;
                    Boolean adbFlag = null;
                    String hidFlag = null;
                    for (int i = 3; i < args.length; i++) {
                        String a = args[i];
                        if ("--usb3".equals(a) || "--ss".equals(a)) usbSpeed = "ss";
                        else if ("--usb2".equals(a) || "--hs".equals(a)) usbSpeed = "hs";
                        else if ("--composite".equals(a)) strategy = "composite";
                        else if ("--pure".equals(a) || "--pure-bios".equals(a)) strategy = "pure_bios";
                        else if ("--rw".equals(a)) ro = false;
                        else if ("--ro".equals(a)) ro = true;
                        else if ("--ncm".equals(a)) { netMode = "ncm"; strategy = "composite"; }
                        else if ("--rndis".equals(a)) { netMode = "rndis"; strategy = "composite"; }
                        else if ("--adb".equals(a)) { adbFlag = true; strategy = "composite"; }
                        else if ("--ptp".equals(a)) { hidFlag = "ptp"; strategy = "composite"; }
                        else if ("--mouse".equals(a)) { hidFlag = "mouse"; strategy = "composite"; }
                    }
                    if (usbSpeed == null) {
                        usbSpeed = "pure_bios".equals(strategy) ? "hs" : "ss";
                    }
                    Map<String, Object> req = new LinkedHashMap<>();
                    req.put("path", dirPath);
                    req.put("lun", 0);
                    req.put("drive_mode", "ventoy");
                    req.put("ro", ro);
                    req.put("strategy", strategy);
                    req.put("usb_speed", usbSpeed);
                    if (netMode != null) req.put("net", netMode);
                    if (adbFlag != null) req.put("adb", adbFlag);
                    if (hidFlag != null) req.put("hid_mode", hidFlag);
                    reply = JsonUtil.request("POST", base + "/api/mount", token, JsonUtil.stringify(req), 25000);
                } else {
                    reply = JsonUtil.request("GET", base + "/api/status", token, null, 8000);
                }
                break;
            }
            case "composite": {
                Map<String, Object> req = new LinkedHashMap<>();
                for (int i = 1; i < args.length; i++) {
                    String a = args[i].trim().toLowerCase(Locale.ROOT);
                    if ("--ncm".equals(a)) req.put("net", "ncm");
                    else if ("--rndis".equals(a)) req.put("net", "rndis");
                    else if ("--no-net".equals(a)) req.put("net", "none");
                    else if ("--adb".equals(a)) req.put("adb", true);
                    else if ("--no-adb".equals(a)) req.put("adb", false);
                    else if ("--mtp".equals(a)) req.put("mtp", true);
                    else if ("--no-mtp".equals(a)) req.put("mtp", false);
                    else if ("--ptp".equals(a)) req.put("hid_mode", "ptp");
                    else if ("--mouse".equals(a)) req.put("hid_mode", "mouse");
                    else if ("--no-hid".equals(a)) req.put("hid_mode", "none");
                    else if ("--no-storage".equals(a)) req.put("storage", false);
                    else if ("--usb3".equals(a) || "--ss".equals(a)) req.put("usb_speed", "ss");
                    else if ("--usb2".equals(a) || "--hs".equals(a)) req.put("usb_speed", "hs");
                }
                reply = JsonUtil.request("POST", base + "/api/composite", token, JsonUtil.stringify(req), 20000);
                break;
            }
            case "adb": {
                boolean enable = args.length < 2 || (!"off".equalsIgnoreCase(args[1]) && !"0".equals(args[1]) && !"disable".equalsIgnoreCase(args[1]));
                Map<String, Object> req = new LinkedHashMap<>();
                req.put("adb", enable);
                reply = JsonUtil.request("POST", base + "/api/composite", token, JsonUtil.stringify(req), 15000);
                break;
            }
            case "dirs": {
                if (args.length < 2 || "list".equalsIgnoreCase(args[1])) {
                    reply = JsonUtil.request("GET", base + "/api/dirs", token, null, 8000);
                } else {
                    String sub = args[1].trim().toLowerCase(Locale.ROOT);
                    Map<String, Object> req = new LinkedHashMap<>();
                    if ("add".equals(sub) && args.length >= 3) {
                        req.put("action", "add");
                        req.put("path", args[2]);
                    } else if (("rm".equals(sub) || "remove".equals(sub)) && args.length >= 3) {
                        req.put("action", "remove");
                        req.put("path", args[2]);
                    } else if ("default".equals(sub) && args.length >= 3) {
                        req.put("action", "set_default");
                        req.put("path", args[2]);
                    } else if ("reset".equals(sub)) {
                        req.put("action", "reset");
                    } else {
                        System.out.println("Usage: ghostport dirs [list|add <path>|rm <path>|default <path>|reset]");
                        return 1;
                    }
                    reply = JsonUtil.request("POST", base + "/api/dirs", token, JsonUtil.stringify(req), 8000);
                }
                System.out.println(reply.body);
                return reply.code == 200 ? 0 : 1;
            }
            case "unmount":
            case "eject": {
                int lun = -1;
                if (args.length >= 2 && !"all".equalsIgnoreCase(args[1]) && !"--json".equals(args[1])) {
                    lun = Integer.parseInt(args[1]);
                }
                Map<String, Object> req = new LinkedHashMap<>();
                req.put("lun", lun);
                reply = JsonUtil.request("POST", base + "/api/unmount", token, JsonUtil.stringify(req), 15000);
                break;
            }
            case "luns": {
                reply = JsonUtil.request("GET", base + "/api/status", token, null, 8000);
                break;
            }
            case "images": {
                reply = JsonUtil.request("POST", base + "/api/images/list", token, "{}", 8000);
                if (reply.code == 200) {
                    System.out.println(reply.body);
                    return 0;
                }
                System.err.println(reply.body);
                return 1;
            }
            case "mkimg": {
                if (args.length < 3) {
                    System.out.println("Usage: ghostport mkimg <name_or_path> <size_mb> [fat32|fat16|exfat|ext4|raw] [label]");
                    return 1;
                }
                Map<String, Object> req = new LinkedHashMap<>();
                req.put("path", args[1]);
                req.put("size_mb", Long.parseLong(args[2]));
                req.put("fs", args.length >= 4 ? args[3] : "fat32");
                req.put("label", args.length >= 5 ? args[4] : "GHOSTPORT");
                reply = JsonUtil.request("POST", base + "/api/images/create", token, JsonUtil.stringify(req), 60000);
                System.out.println(reply.body);
                return reply.code == 200 ? 0 : 1;
            }
            case "charge": {
                if (args.length < 2 || "status".equalsIgnoreCase(args[1])) {
                    reply = JsonUtil.request("GET", base + "/api/status", token, null, 8000);
                } else {
                    boolean suspend = "off".equalsIgnoreCase(args[1]) || "suspend".equalsIgnoreCase(args[1]) || "0".equals(args[1]);
                    Map<String, Object> req = new LinkedHashMap<>();
                    req.put("suspend", suspend);
                    reply = JsonUtil.request("POST", base + "/api/charge", token, JsonUtil.stringify(req), 8000);
                }
                break;
            }
            case "role": {
                String targetRole = args.length >= 2 ? args[1].trim().toLowerCase(Locale.ROOT) : "device";
                Map<String, Object> req = new LinkedHashMap<>();
                if ("power-sink".equals(targetRole) || "power_sink".equals(targetRole)) {
                    req.put("power_role", "sink");
                } else if ("power-source".equals(targetRole) || "power_source".equals(targetRole)) {
                    req.put("power_role", "source");
                } else {
                    req.put("role", targetRole);
                }
                reply = JsonUtil.request("POST", base + "/api/role", token, JsonUtil.stringify(req), 14000);
                break;
            }
            case "popup":
                reply = JsonUtil.request("POST", base + "/api/popup", token, "{}", 8000);
                if (reply.code == 200) {
                    System.out.println("Launched HyperOS USB options dialog.");
                    return 0;
                }
                System.err.println(reply.body);
                return 1;
            case "heal":
                reply = JsonUtil.request("POST", base + "/api/heal", token, "{}", 12000);
                break;
            case "hid":
                return tryHidCliViaRpc(args, base, token, wantJson);
            default:
                printUsage();
                return 1;
        }

        if (reply.code != 200) {
            System.err.println("Error (" + reply.code + "): " + reply.body);
            return 1;
        }
        if (wantJson) {
            System.out.println(reply.body);
        } else {
            Map<String, Object> map = JsonUtil.parseObject(reply.body);
            if (map.containsKey("message")) {
                System.out.println(JsonUtil.str(map, "message", ""));
            }
            printStatusFormatted(map);
        }
        return 0;
    }

    private int handleChargeDirect(String[] args) {
        if (args.length >= 2 && !"status".equalsIgnoreCase(args[1])) {
            boolean suspend = "off".equalsIgnoreCase(args[1]) || "suspend".equalsIgnoreCase(args[1]) || "0".equals(args[1]);
            setChargeSuspended(suspend);
        }
        printStatusFormatted(buildStatusMap());
        return 0;
    }

    private int handleMkimgDirect(String[] args) {
        if (args.length < 3) {
            System.out.println("Usage: ghostport mkimg <name_or_path> <size_mb> [fat32|fat16|exfat|ext4|raw] [label]");
            return 1;
        }
        Map<String, Object> res = createDiskImage(args[1], Long.parseLong(args[2]),
                args.length >= 4 ? args[3] : "fat32", args.length >= 5 ? args[4] : "GHOSTPORT");
        System.out.println(JsonUtil.stringify(res));
        return 0;
    }

    private Integer tryHidCliViaRpc(String[] args, String base, String token, boolean wantJson) throws IOException {
        if (args.length < 2) {
            printUsage();
            return 1;
        }
        String sub = args[1].trim().toLowerCase(Locale.ROOT);
        JsonUtil.HttpReply reply;
        if ("on".equals(sub) || "enable".equals(sub) || "off".equals(sub) || "disable".equals(sub)) {
            boolean enable = "on".equals(sub) || "enable".equals(sub);
            boolean composite = false;
            String mode = "ptp";
            for (int i = 2; i < args.length; i++) {
                String a = args[i].trim().toLowerCase(Locale.ROOT);
                if ("--composite".equals(a)) composite = true;
                else if ("--ptp".equals(a) || "ptp".equals(a)) mode = "ptp";
                else if ("--apple".equals(a) || "apple".equals(a)) mode = "apple";
                else if ("--mouse".equals(a) || "mouse".equals(a)) mode = "mouse";
                else if ("--mode".equals(a) && i + 1 < args.length) mode = normalizeHidMode(args[++i]);
            }
            Map<String, Object> req = new LinkedHashMap<>();
            req.put("enable", enable);
            req.put("mode", mode);
            req.put("composite", composite);
            reply = JsonUtil.request("POST", base + "/api/hid/enable", token, JsonUtil.stringify(req), 12000);
            if (reply.code != 200) { System.err.println(reply.body); return 1; }
            if (wantJson) System.out.println(reply.body);
            else printStatusFormatted(JsonUtil.parseObject(reply.body));
            return 0;
        } else if ("key".equals(sub)) {
            if (args.length < 3) { System.out.println("Usage: ghostport hid key <combo> [--hold <ms>]"); return 1; }
            int holdMs = 0;
            for (int i = 3; i < args.length; i++) {
                if ("--hold".equals(args[i]) && i + 1 < args.length) holdMs = Integer.parseInt(args[++i]);
            }
            Map<String, Object> req = new LinkedHashMap<>();
            req.put("key", args[2]);
            req.put("hold_ms", holdMs);
            reply = JsonUtil.request("POST", base + "/api/hid/key", token, JsonUtil.stringify(req), 10000);
            System.out.println(reply.body);
            return reply.code == 200 ? 0 : 1;
        } else if ("type".equals(sub)) {
            if (args.length < 3) { System.out.println("Usage: ghostport hid type <text>"); return 1; }
            String text = args[2].replace("\\n", "\n").replace("\\t", "\t");
            Map<String, Object> req = new LinkedHashMap<>();
            req.put("text", text);
            req.put("delay_ms", 10);
            reply = JsonUtil.request("POST", base + "/api/hid/type", token, JsonUtil.stringify(req), 30000);
            System.out.println(reply.body);
            return reply.code == 200 ? 0 : 1;
        } else if ("mouse".equals(sub)) {
            if (args.length < 3) { System.out.println("Usage: ghostport hid mouse <move dx dy|click left|right|middle|double|scroll delta>"); return 1; }
            String act = args[2].trim().toLowerCase(Locale.ROOT);
            Map<String, Object> req = new LinkedHashMap<>();
            if ("move".equals(act) && args.length >= 5) {
                req.put("dx", Integer.parseInt(args[3]));
                req.put("dy", Integer.parseInt(args[4]));
            } else if ("click".equals(act) && args.length >= 4) {
                req.put("click", args[3]);
            } else if ("scroll".equals(act) && args.length >= 4) {
                req.put("wheel", Integer.parseInt(args[3]));
            } else {
                System.out.println("Usage: ghostport hid mouse <move dx dy|click left|right|middle|double|scroll delta>");
                return 1;
            }
            reply = JsonUtil.request("POST", base + "/api/hid/mouse", token, JsonUtil.stringify(req), 8000);
            System.out.println(reply.body);
            return reply.code == 200 ? 0 : 1;
        }
        printUsage();
        return 1;
    }

    private static void printUsage() {
        System.out.println("GhostPort v" + VERSION + " — Unified USB, Virtual Drive & Precision Input Controller");
        System.out.println("Usage:");
        System.out.println("  ghostport [status [--json]|charging|mtp|ptp|rndis|ncm|popup|heal]");
        System.out.println("  ghostport mount <img_or_iso> [--lun 0..7] [--fat32|--dvd|--hdd] [--ro|--rw] [--ncm|--rndis] [--adb] [--ptp|--mouse] [--usb2|--usb3] [--pure|--composite] [--append|--kernel]");
        System.out.println("  ghostport mount-dir <folder> [--exfat|--fat32|--ventoy] [--rw|--ro] [--ncm|--rndis] [--adb] [--ptp|--mouse] [--lun 0..7] [--usb2|--usb3] [--pure|--composite] [--append]");
        System.out.println("  ghostport ventoy [status|install [auto|<archive>]|mount <iso_folder> [--rw|--ro] [--ncm|--rndis] [--adb] [--ptp|--mouse] [--usb3]]");
        System.out.println("  ghostport composite [--ncm|--rndis|--no-net] [--adb|--no-adb] [--mtp|--no-mtp] [--ptp|--mouse|--no-hid] [--no-storage] [--usb2|--usb3]");
        System.out.println("  ghostport adb [on|off]");
        System.out.println("  ghostport unmount [lun|all]   (alias: eject)");
        System.out.println("  ghostport dirs [list|add <path>|rm <path>|default <path>|reset]");
        System.out.println("  ghostport mkimg <name_or_path> <size_mb> [fat32|fat16|exfat|ext4|raw] [label]");
        System.out.println("  ghostport charge [on|off|status]");
        System.out.println("  ghostport hid on [--ptp|--apple|--mouse] [--composite] | off | key <combo> [--hold ms] | type <text> | mouse <move|click|scroll>");
        System.out.println("  ghostport images");
    }

    // ==================== Path Normalization & Low-level Utilities ====================

    private static String toKernelPath(String p) {
        if (p == null) return "";
        if (p.equals("/sdcard")) return "/data/media/0";
        if (p.startsWith("/sdcard/")) return "/data/media/0/" + p.substring("/sdcard/".length());
        if (p.equals("/storage/emulated/0")) return "/data/media/0";
        if (p.startsWith("/storage/emulated/0/")) return "/data/media/0/" + p.substring("/storage/emulated/0/".length());
        return p;
    }

    private static String toDisplayPath(String p) {
        if (p == null) return "";
        if (p.equals("/data/media/0") || p.equals("/storage/emulated/0")) return "/sdcard";
        if (p.startsWith("/data/media/0/")) return "/sdcard/" + p.substring("/data/media/0/".length());
        if (p.startsWith("/storage/emulated/0/")) return "/sdcard/" + p.substring("/storage/emulated/0/".length());
        return p;
    }

    private static boolean isAllowedImagePath(String canonical) {
        return canonical.startsWith("/data/media/0/")
                || canonical.startsWith("/storage/emulated/0/")
                || canonical.startsWith("/data/local/tmp/")
                || canonical.startsWith("/mnt/media_rw/");
    }

    private static boolean isAllowedImageDir(String canonical) {
        return canonical.equals("/data/media/0")
                || canonical.startsWith("/data/media/0/")
                || canonical.equals("/storage/emulated/0")
                || canonical.startsWith("/storage/emulated/0/")
                || canonical.equals("/data/local/tmp")
                || canonical.startsWith("/data/local/tmp/")
                || canonical.equals("/mnt/media_rw")
                || canonical.startsWith("/mnt/media_rw/");
    }

    private static int getFileOwnerUid(String path) {
        try {
            Object uid = Files.getAttribute(Paths.get(path), "unix:uid");
            if (uid instanceof Number) return ((Number) uid).intValue();
        } catch (Throwable ignored) {
        }
        return -1;
    }

    private static String readTrim(String path) {
        try {
            return new String(Files.readAllBytes(Paths.get(path)), StandardCharsets.UTF_8).trim();
        } catch (Throwable t) {
            return "";
        }
    }

    private static List<String> readTailLines(String path, int maxLines) {
        try {
            List<String> all = Files.readAllLines(Paths.get(path), StandardCharsets.UTF_8);
            int from = Math.max(0, all.size() - maxLines);
            return new ArrayList<>(all.subList(from, all.size()));
        } catch (Throwable t) {
            return Collections.emptyList();
        }
    }

    private static void writeSilent(String path, String val) {
        try (FileOutputStream fos = new FileOutputStream(path)) {
            fos.write((val + "\n").getBytes(StandardCharsets.UTF_8));
        } catch (Throwable ignored) {
        }
    }

    private static void writeFileStrict(String path, String val) {
        try (FileOutputStream fos = new FileOutputStream(path)) {
            fos.write((val + "\n").getBytes(StandardCharsets.UTF_8));
        } catch (IOException e) {
            throw new RuntimeException("Failed writing " + path + ": " + e.getMessage(), e);
        }
    }

    private static void writeFileText(String path, String val) {
        try {
            Files.write(Paths.get(path), (val + "\n").getBytes(StandardCharsets.UTF_8));
        } catch (Throwable t) {
            log("writeFileText(" + path + ") error: " + t);
        }
    }

    private static void deletePathSilent(String path) {
        try { Files.deleteIfExists(Paths.get(path)); } catch (Throwable ignored) {}
    }

    private static void deleteDirSilent(File dir) {
        try {
            if (dir.isDirectory()) dir.delete();
        } catch (Throwable ignored) {
        }
    }

    private static void setPropSafe(String key, String val) {
        try {
            SystemProperties.set(key, val);
        } catch (Throwable t) {
            execQuiet("/system/bin/setprop", key, val);
        }
    }

    private static final class CmdRes {
        final int code;
        final String out;
        CmdRes(int code, String out) { this.code = code; this.out = out; }
    }

    private static CmdRes runCmd(long timeoutMs, String... cmd) {
        try {
            Process p = new ProcessBuilder(cmd).redirectErrorStream(true).start();
            String out = JsonUtil.readAll(p.getInputStream());
            boolean done = p.waitFor(timeoutMs, TimeUnit.MILLISECONDS);
            if (!done) {
                p.destroyForcibly();
                return new CmdRes(-1, "Timed out: " + String.join(" ", cmd));
            }
            return new CmdRes(p.exitValue(), out.trim());
        } catch (Throwable t) {
            return new CmdRes(-1, t.toString());
        }
    }

    private static void execQuiet(String... cmd) {
        try {
            Process p = new ProcessBuilder(cmd).redirectErrorStream(true).start();
            p.waitFor(3, TimeUnit.SECONDS);
        } catch (Throwable ignored) {
        }
    }

    private static void sleepQuiet(long ms) {
        try { Thread.sleep(ms); } catch (InterruptedException e) { Thread.currentThread().interrupt(); }
    }

    private static int getMyPid() {
        try {
            return Integer.parseInt(Files.readSymbolicLink(Paths.get("/proc/self")).toString());
        } catch (Throwable t) {
            return -1;
        }
    }

    private static synchronized void log(String msg) {
        String ts = new SimpleDateFormat("yyyy-MM-dd HH:mm:ss.SSS", Locale.ROOT).format(new Date());
        String line = ts + " [GhostPort] " + msg + "\n";
        try {
            File dir = new File(RUNTIME_DIR);
            if (!dir.exists()) dir.mkdirs();
            File f = new File(LOG_PATH);
            if (f.exists() && f.length() > MAX_LOG_BYTES) {
                File old = new File(LOG_OLD_PATH);
                if (old.exists()) old.delete();
                f.renameTo(old);
            }
            try (FileOutputStream fos = new FileOutputStream(f, true)) {
                fos.write(line.getBytes(StandardCharsets.UTF_8));
            }
        } catch (Throwable ignored) {
        }
    }
}
