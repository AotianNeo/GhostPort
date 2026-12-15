package io.ghostport.app;

import android.app.Activity;
import android.app.AlertDialog;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.Context;
import android.content.Intent;
import android.content.SharedPreferences;
import android.content.res.Configuration;
import android.graphics.Rect;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.net.Uri;
import android.os.Bundle;
import android.os.Handler;
import android.os.LocaleList;
import android.os.Looper;
import android.os.SystemClock;
import android.text.InputType;
import android.text.TextUtils;
import android.util.TypedValue;
import android.view.Display;
import android.view.Gravity;
import android.view.HapticFeedbackConstants;
import android.view.InputDevice;
import android.view.MotionEvent;
import android.view.View;
import android.view.ViewGroup;
import android.view.WindowInsets;
import android.view.WindowInsetsController;
import android.view.WindowManager;
import android.widget.EditText;
import android.widget.FrameLayout;
import android.widget.HorizontalScrollView;
import android.widget.LinearLayout;
import android.widget.RadioButton;
import android.widget.RadioGroup;
import android.widget.ScrollView;
import android.widget.Switch;
import android.widget.TextView;
import android.widget.Toast;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.File;
import java.io.FileOutputStream;
import java.io.InputStream;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Locale;
import java.util.Objects;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;

/**
 * GhostPort v1.0.0 — Avant-Garde Light-Mode USB Virtual Drive, 1000Hz 5-Finger Precision/Apple
 * Trackpad, Full F1-F12 + Sticky-Modifier Keyboard, and USB Mode Controller.
 */
public final class MainActivity extends Activity {
    private static final int REQ_PICK_IMAGE = 1001;
    private static final int REQ_PICK_DIR = 1002;
    private static final int REQ_PICK_VENTOY_ARCHIVE = 1003;

    private static final String PREFS_NAME = "ghostport_prefs";
    private static final String PREF_LANG = "lang";
    private static final String STATE_TAB = "gp_tab";
    private static final String STATE_KBD_SEC = "gp_kbd_sec";

    // Transient override used exclusively by opt-in demo_mode (--es demo_lang <tag>)
    private static volatile String sDemoLangOverride = null;

    // Apple / Teenage Engineering / Linear Light Mode Palette
    private static final int C_BG = 0xFFF8FAFC;
    private static final int C_SURFACE = 0xFFFFFFFF;
    private static final int C_SURFACE_ALT = 0xFFF1F5F9;
    private static final int C_BORDER = 0xFFE2E8F0;
    private static final int C_BORDER_STRONG = 0xFFCBD5E1;
    private static final int C_TEXT = 0xFF0F172A;
    private static final int C_MUTED = 0xFF64748B;
    private static final int C_LOG_TEXT = 0xFF334155;
    private static final int C_WHITE = 0xFFFFFFFF;

    private static final int C_CYAN = 0xFF0284C7;
    private static final int C_CYAN_BG = 0xFFE0F2FE;
    private static final int C_CYAN_BORDER = 0xFF7DD3FC;

    private static final int C_GREEN = 0xFF15803D;
    private static final int C_GREEN_GLOW = 0xFF16A34A;
    private static final int C_GREEN_BG = 0xFFDCFCE7;
    private static final int C_GREEN_BORDER = 0xFF86EFAC;

    private static final int C_AMBER = 0xFFD97706;
    private static final int C_AMBER_BG = 0xFFFEF3C7;
    private static final int C_AMBER_BORDER = 0xFFFCD34D;

    private static final int C_RED = 0xFFDC2626;
    private static final int C_RED_BG = 0xFFFEE2E2;
    private static final int C_RED_BORDER = 0xFFFCA5A5;

    private static final int C_INDIGO = 0xFF4F46E5;
    private static final int C_INDIGO_BG = 0xFFE0E7FF;

    private static final String[] MOD_KEYS = new String[]{"ctrl", "alt", "shift", "win"};
    private static final String[] MOD_LABELS = new String[]{"Ctrl", "Alt", "Shift", "Win/⌘"};
    private static final long MODE_DEBOUNCE_MS = 150L;

    private static final class PendingUsbTarget {
        final String exclusiveAndroidMode; // "charging" | "ptp" | null (composite matrix)
        final String netMode;              // "none" | "ncm" | "rndis"
        final boolean adbOn;
        final boolean mtpOn;
        final String hidMode;              // "none" | "ptp" | "apple" | "mouse"
        final boolean clearStorage;

        PendingUsbTarget(String exclusiveAndroidMode, String netMode, boolean adbOn,
                         boolean mtpOn, String hidMode, boolean clearStorage) {
            this.exclusiveAndroidMode = exclusiveAndroidMode;
            this.netMode = netMode;
            this.adbOn = adbOn;
            this.mtpOn = mtpOn;
            this.hidMode = hidMode;
            this.clearStorage = clearStorage;
        }
    }

    private final ExecutorService mExec = Executors.newFixedThreadPool(2);
    private final ExecutorService mModeExec = Executors.newSingleThreadExecutor();
    private final ExecutorService mHidExec = Executors.newSingleThreadExecutor();
    private final Handler mUi = new Handler(Looper.getMainLooper());
    private DaemonClient mClient;
    private HidTouchStream mTouchStream;
    private Toast mActiveToast;

    private final Object mModeLock = new Object();
    private PendingUsbTarget mPendingUsbTarget = null;
    private boolean mModeInFlight = false;
    private boolean mPendingReadyToFlush = false;
    private boolean mStorageClearedOptimistically = false;
    private long mModeMutationSeq = 0L;
    private final Runnable mDispatchModeTarget = this::flushPendingUsbModeFromUi;

    private boolean mDemoMode = false;
    private int mCurrentTab = 0;       // 0=Boot, 1=Input, 2=System
    private int mKbdSection = 0;       // 0=F1-F12 (default), 1=Nav & Shortcuts
    private boolean mDiagExpanded = false;
    private String mSelectedHidMode = "ptp"; // "ptp" | "apple" | "mouse"
    private final boolean[] mStickyMods = new boolean[4];
    private final TextView[] mStickyModViews = new TextView[4];

    private JSONObject mLastStatus = new JSONObject();
    private JSONArray mLastImages = new JSONArray();
    private JSONArray mImageDirs = new JSONArray();
    private String mDefaultImageDir = "/sdcard/GhostPort";
    private boolean mScanRecursive = true;
    private String mLastLogs = "";

    private boolean mBusy = false;
    private boolean mBootstrapping = false;
    private boolean mBootAttempted = false;
    private boolean mResumed = false;
    private boolean mLastRenderedHidState = false;
    private String mLastRenderedHidMode = "";
    private int mHeldMouseButtons = 0;
    private int mActiveFingers = 0;
    private volatile boolean mGestureGuardEngaged = false;
    private Runnable mCancelActivePadInteraction = null;

    // Header & persistent views
    private TextView mStatusPill;
    private LinearLayout mOfflineCard;
    private TextView mOfflineMsg;
    private TextView mOfflineBtn;
    private final TextView[] mTabBtns = new TextView[3];
    private LinearLayout mContentHost;
    private TextView mHzBadge;

    private final Runnable mAutoRefresh = new Runnable() {
        @Override
        public void run() {
            if (!mResumed || mDemoMode) return;
            if (!mBusy && !mBootstrapping && !isUsbModeTransitionPending()) {
                refreshAll(false);
            }
            mUi.postDelayed(this, 2800L);
        }
    };

    private final Runnable mTelemetryTick = new Runnable() {
        @Override
        public void run() {
            if (!mResumed || mCurrentTab != 1 || mHzBadge == null) return;
            updateTelemetryBadge();
            mUi.postDelayed(this, 100L);
        }
    };

    private final Runnable mGestureGuardLeaseTick = new Runnable() {
        @Override
        public void run() {
            if (!shouldEngageTouchpadGestureGuard()) {
                syncTouchpadGestureGuard();
                return;
            }
            sendGestureGuardRpc(true);
            mUi.postDelayed(this, 4000L);
        }
    };

    // ==================== Locale & Lifecycle ====================

    static Context wrapLocaleContext(Context base, String langOverride) {
        String tag = langOverride;
        if (tag == null) {
            SharedPreferences sp = base.getSharedPreferences(PREFS_NAME, MODE_PRIVATE);
            tag = sp.getString(PREF_LANG, "");
        }
        if (tag == null || tag.isEmpty()) {
            return base;
        }
        Locale locale = Locale.forLanguageTag(tag);
        Locale.setDefault(locale);
        Configuration config = new Configuration(base.getResources().getConfiguration());
        config.setLocale(locale);
        config.setLocales(new LocaleList(locale));
        return base.createConfigurationContext(config);
    }

    @Override
    protected void attachBaseContext(Context newBase) {
        super.attachBaseContext(wrapLocaleContext(newBase, sDemoLangOverride));
    }

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);

        Intent intent = getIntent();
        mDemoMode = intent != null && intent.getBooleanExtra("demo_mode", false);

        // Apply opt-in demo_lang override cleanly (never persists to user prefs)
        if (mDemoMode) {
            String reqLang = intent.getStringExtra("demo_lang");
            if (reqLang != null && reqLang.trim().isEmpty()) reqLang = null;
            if (!Objects.equals(reqLang, sDemoLangOverride)) {
                sDemoLangOverride = reqLang;
                recreate();
                return;
            }
        } else if (sDemoLangOverride != null) {
            sDemoLangOverride = null;
            recreate();
            return;
        }

        if (savedInstanceState != null) {
            mCurrentTab = savedInstanceState.getInt(STATE_TAB, 0);
            mKbdSection = savedInstanceState.getInt(STATE_KBD_SEC, 0);
        }
        if (mDemoMode && intent.hasExtra("demo_tab")) {
            int dt = intent.getIntExtra("demo_tab", 0);
            if (dt >= 0 && dt <= 2) mCurrentTab = dt;
        }

        requestMaxRefreshRate();
        applyLightSystemBars();

        mClient = new DaemonClient(getApplicationContext());
        mTouchStream = new HidTouchStream(mClient);

        if (mDemoMode) {
            populateDemoData();
        }

        buildRootUi();

        if (mDemoMode) {
            updateStatusPill();
            renderCurrentTab();
        } else {
            bootstrapDaemon(false);
        }
    }

    @Override
    protected void onNewIntent(Intent intent) {
        super.onNewIntent(intent);
        setIntent(intent);
        if (intent == null) return;
        boolean newDemo = intent.getBooleanExtra("demo_mode", false);
        if (newDemo) {
            String reqLang = intent.getStringExtra("demo_lang");
            if (reqLang != null && reqLang.trim().isEmpty()) reqLang = null;
            if (!mDemoMode || !Objects.equals(reqLang, sDemoLangOverride)) {
                sDemoLangOverride = reqLang;
                recreate();
                return;
            }
            if (intent.hasExtra("demo_tab")) {
                int dt = intent.getIntExtra("demo_tab", mCurrentTab);
                if (dt >= 0 && dt <= 2) {
                    mCurrentTab = dt;
                    updateTabBarStyles();
                    renderCurrentTab();
                }
            }
        } else if (mDemoMode || sDemoLangOverride != null) {
            sDemoLangOverride = null;
            recreate();
        }
    }

    @Override
    protected void onSaveInstanceState(Bundle outState) {
        super.onSaveInstanceState(outState);
        outState.putInt(STATE_TAB, mCurrentTab);
        outState.putInt(STATE_KBD_SEC, mKbdSection);
    }

    @Override
    protected void onResume() {
        super.onResume();
        mResumed = true;
        if (!mDemoMode) {
            if (!mBootstrapping) {
                refreshAll(false);
            }
            mUi.removeCallbacks(mAutoRefresh);
            mUi.postDelayed(mAutoRefresh, 2800L);
        }
        restartTelemetryLoopIfNeeded();
        syncTouchpadGestureGuard();
    }

    @Override
    protected void onPause() {
        super.onPause();
        mResumed = false;
        mUi.removeCallbacks(mAutoRefresh);
        mUi.removeCallbacks(mTelemetryTick);
        cancelActivePadInteraction();
        syncTouchpadGestureGuard();
        if (mHeldMouseButtons != 0 || mActiveFingers > 0) {
            mHeldMouseButtons = 0;
            mActiveFingers = 0;
            if (!mDemoMode && mTouchStream != null) {
                mTouchStream.releaseAll();
            }
        }
    }

    @Override
    protected void onStop() {
        super.onStop();
        mResumed = false;
        syncTouchpadGestureGuard();
    }

    @Override
    protected void onDestroy() {
        super.onDestroy();
        mResumed = false;
        cancelActivePadInteraction();
        mUi.removeCallbacks(mAutoRefresh);
        mUi.removeCallbacks(mTelemetryTick);
        mUi.removeCallbacks(mDispatchModeTarget);
        mUi.removeCallbacks(mGestureGuardLeaseTick);
        if (mGestureGuardEngaged && !mDemoMode) {
            mGestureGuardEngaged = false;
            final DaemonClient client = mClient;
            if (client != null) {
                Thread t = new Thread(() -> client.setTouchpadGestureGuard(false), "GestureGuardRelease");
                t.setDaemon(true);
                t.start();
            }
        }
        if (mActiveToast != null) {
            try { mActiveToast.cancel(); } catch (Throwable ignored) {}
            mActiveToast = null;
        }
        if (mTouchStream != null) mTouchStream.close();
        mExec.shutdownNow();
        mModeExec.shutdownNow();
        mHidExec.shutdownNow();
    }

    private boolean shouldEngageTouchpadGestureGuard() {
        return !mDemoMode && mResumed && mCurrentTab == 1 && mLastStatus.optBoolean("hid_active", false);
    }

    private void syncTouchpadGestureGuard() {
        boolean want = shouldEngageTouchpadGestureGuard();
        if (want) {
            if (!mGestureGuardEngaged) {
                mGestureGuardEngaged = true;
                sendGestureGuardRpc(true);
            }
            mUi.removeCallbacks(mGestureGuardLeaseTick);
            mUi.postDelayed(mGestureGuardLeaseTick, 4000L);
        } else {
            mUi.removeCallbacks(mGestureGuardLeaseTick);
            if (mGestureGuardEngaged) {
                mGestureGuardEngaged = false;
                sendGestureGuardRpc(false);
            }
        }
    }

    private void sendGestureGuardRpc(boolean block) {
        if (mDemoMode || mClient == null) return;
        try {
            if (!mHidExec.isShutdown()) {
                mHidExec.execute(() -> mClient.setTouchpadGestureGuard(block));
                return;
            }
        } catch (Throwable ignored) {
        }
        Thread t = new Thread(() -> mClient.setTouchpadGestureGuard(block), "GestureGuardFallback");
        t.setDaemon(true);
        t.start();
    }

    private void cancelActivePadInteraction() {
        Runnable r = mCancelActivePadInteraction;
        if (r != null) {
            try { r.run(); } catch (Throwable ignored) {}
        }
    }

    private void requestMaxRefreshRate() {
        try {
            Display display = getDisplay();
            if (display == null) return;
            Display.Mode current = display.getMode();
            Display.Mode[] modes = display.getSupportedModes();
            if (modes == null || modes.length == 0) return;
            Display.Mode best = current;
            for (Display.Mode m : modes) {
                boolean sameRes = current == null
                        || (m.getPhysicalWidth() == current.getPhysicalWidth()
                        && m.getPhysicalHeight() == current.getPhysicalHeight());
                if (sameRes && (best == null || m.getRefreshRate() > best.getRefreshRate())) {
                    best = m;
                }
            }
            if (best == null) {
                for (Display.Mode m : modes) {
                    if (best == null || m.getRefreshRate() > best.getRefreshRate()) {
                        best = m;
                    }
                }
            }
            if (best != null) {
                WindowManager.LayoutParams lp = getWindow().getAttributes();
                lp.preferredDisplayModeId = best.getModeId();
                getWindow().setAttributes(lp);
            }
        } catch (Throwable ignored) {
        }
    }

    private void applyLightSystemBars() {
        try {
            getWindow().setStatusBarColor(C_BG);
            getWindow().setNavigationBarColor(C_BG);
            View decor = getWindow().getDecorView();
            Runnable applyCtrl = () -> {
                try {
                    WindowInsetsController ctrl = decor.getWindowInsetsController();
                    if (ctrl != null) {
                        int mask = WindowInsetsController.APPEARANCE_LIGHT_STATUS_BARS
                                | WindowInsetsController.APPEARANCE_LIGHT_NAVIGATION_BARS;
                        ctrl.setSystemBarsAppearance(mask, mask);
                    }
                } catch (Throwable ignored) {
                }
            };
            applyCtrl.run();
            decor.post(applyCtrl);
        } catch (Throwable ignored) {
        }
    }

    // ==================== Opt-In Demo Data ====================

    private void populateDemoData() {
        try {
            JSONArray luns = new JSONArray();
            JSONObject lun0 = new JSONObject();
            lun0.put("lun", 0);
            lun0.put("name", "Win11_24H2_x64.iso");
            lun0.put("path", "/sdcard/GhostPort/Win11_24H2_x64.iso");
            lun0.put("size", 5821431808L);
            lun0.put("drive_mode", "fat32");
            lun0.put("ro", true);
            lun0.put("cdrom", false);
            luns.put(lun0);

            JSONArray dirs = new JSONArray();
            dirs.put("/sdcard/GhostPort");
            dirs.put("/sdcard/Download");

            JSONArray links = new JSONArray();
            links.put("ffs.ghostport");
            links.put("ffs.gphid");
            links.put("hid.kbd");

            JSONObject st = new JSONObject();
            st.put("version", DaemonBootstrapper.EXPECTED_VERSION);
            st.put("active_mode", "bootable_msc");
            st.put("hid_active", true);
            st.put("hid_mode", "ptp");
            st.put("hid_composite", true);
            st.put("hid_stream_port", HidTouchStream.PORT_PRECISION);
            st.put("mount_active", true);
            st.put("mount_strategy", "pure");
            st.put("usb_speed", "hs");
            st.put("storage_engine", "ghostport-engine (vFAT32)");
            st.put("luns", luns);
            st.put("ventoy_ready", true);
            st.put("ventoy_version", "1.1.19");
            st.put("net_mode", "ncm");
            st.put("adb_active", true);
            st.put("mtp_active", false);
            st.put("image_dirs", dirs);
            st.put("default_image_dir", "/sdcard/GhostPort");
            st.put("scan_recursive", true);
            st.put("rndis_ip", "");
            st.put("ncm_ip", "192.168.42.129");
            st.put("charge_suspended", false);
            st.put("battery_pct", "92");
            st.put("battery_status", "USB");
            st.put("udc", "a600000.dwc3");
            st.put("kernel_state", "configured");
            st.put("vid", "0x1d6b");
            st.put("pid", "0x0104");
            st.put("speed", "high-speed");
            st.put("configfs_links", links);
            st.put("os_desc_use", "1");
            st.put("os_desc_linked", true);
            st.put("hal_state", "running");
            st.put("data_role", "host [device]");
            st.put("power_role", "source [sink]");
            st.put("typec_manual_role", "auto");
            st.put("typec_partner_connected", true);
            st.put("daemon_pid", 4812);
            st.put("system_server_pid", 1940);
            mLastStatus = st;

            JSONArray imgs = new JSONArray();
            imgs.put(makeDemoImage("Win11_24H2_x64.iso", "/sdcard/GhostPort", 5821431808L, true, false, true, "fat32", 0));
            imgs.put(makeDemoImage("WinServer2022_x64.iso", "/sdcard/GhostPort", 5142814720L, true, false, true, "fat32", -1));
            imgs.put(makeDemoImage("ArchLinux_2026.iso", "/sdcard/Download", 1216348160L, true, true, true, "hdd", -1));
            mLastImages = imgs;
            mImageDirs = dirs;
            mDefaultImageDir = "/sdcard/GhostPort";
            mScanRecursive = true;
            mSelectedHidMode = "ptp";
            mLastLogs = "[GhostPort v1.1.0] ffs.ghostport ready (vFAT32/exFAT/Ventoy zero-copy, USB 2.0 HS)\n"
                    + "[GhostPort v1.1.0] ffs.gphid ready (Win Precision 5F, 1000Hz)\n"
                    + "[GhostPort v1.1.0] LUN0 mounted: Win11_24H2_x64.iso (5.42 GB)";
        } catch (Exception ignored) {
        }
    }

    private static JSONObject makeDemoImage(String name, String dir, long size, boolean isIso,
                                            boolean hasMbr, boolean isOptical, String recMode, int mountedLun) throws Exception {
        JSONObject o = new JSONObject();
        o.put("name", name);
        o.put("path", dir + "/" + name);
        o.put("dir", dir);
        o.put("size", size);
        o.put("is_iso", isIso);
        o.put("has_mbr", hasMbr);
        o.put("is_optical", isOptical);
        o.put("recommended_mode", recMode);
        o.put("mounted_lun", mountedLun);
        return o;
    }

    // ==================== Root Layout ====================

    private void buildRootUi() {
        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setBackgroundColor(C_BG);
        root.setOnApplyWindowInsetsListener((v, insets) -> {
            android.graphics.Insets sys = insets.getInsets(WindowInsets.Type.systemBars());
            v.setPadding(sys.left, sys.top, sys.right, sys.bottom);
            return insets;
        });

        // 1. Crisp minimal Light-Mode Header: GHOSTPORT wordmark + live status pill + refresh
        LinearLayout header = new LinearLayout(this);
        header.setOrientation(LinearLayout.HORIZONTAL);
        header.setGravity(Gravity.CENTER_VERTICAL);
        header.setPadding(dp(18), dp(14), dp(16), dp(10));

        TextView title = new TextView(this);
        title.setText(getString(R.string.app_name).toUpperCase(Locale.ROOT));
        title.setTextColor(C_TEXT);
        title.setTextSize(TypedValue.COMPLEX_UNIT_SP, 18);
        title.setTypeface(Typeface.create("sans-serif-black", Typeface.NORMAL));
        title.setLetterSpacing(0.12f);
        header.addView(title);

        mStatusPill = new TextView(this);
        mStatusPill.setText(getString(R.string.status_connecting));
        mStatusPill.setTextColor(C_WHITE);
        mStatusPill.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11);
        mStatusPill.setTypeface(Typeface.DEFAULT_BOLD);
        mStatusPill.setSingleLine(true);
        mStatusPill.setEllipsize(TextUtils.TruncateAt.END);
        mStatusPill.setPadding(dp(9), dp(4), dp(9), dp(4));
        mStatusPill.setMaxWidth(dp(190));
        mStatusPill.setBackground(makeRounded(C_AMBER, dp(14), 0, 0));
        LinearLayout.LayoutParams plp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        plp.leftMargin = dp(10);
        mStatusPill.setLayoutParams(plp);
        mStatusPill.setOnClickListener(v -> switchToTab(2));
        header.addView(mStatusPill);

        View spacer = new View(this);
        spacer.setLayoutParams(new LinearLayout.LayoutParams(0, 1, 1f));
        header.addView(spacer);

        TextView btnRefresh = makePillBordered(getString(R.string.action_refresh), C_SURFACE, C_MUTED, C_BORDER);
        btnRefresh.setOnClickListener(v -> {
            if (mDemoMode) {
                toast(getString(R.string.toast_done));
            } else {
                refreshAll(true);
            }
        });
        header.addView(btnRefresh);
        root.addView(header);

        // Self-bootstrap / Root prompt banner (hidden when online)
        mOfflineCard = new LinearLayout(this);
        mOfflineCard.setOrientation(LinearLayout.HORIZONTAL);
        mOfflineCard.setGravity(Gravity.CENTER_VERTICAL);
        mOfflineCard.setBackground(makeRounded(C_RED_BG, dp(12), dp(1), C_RED_BORDER));
        mOfflineCard.setPadding(dp(12), dp(10), dp(12), dp(10));
        LinearLayout.LayoutParams elp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        elp.setMargins(dp(16), 0, dp(16), dp(8));
        mOfflineCard.setLayoutParams(elp);

        mOfflineMsg = new TextView(this);
        mOfflineMsg.setTextColor(C_TEXT);
        mOfflineMsg.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
        mOfflineMsg.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
        mOfflineCard.addView(mOfflineMsg);

        mOfflineBtn = makePill(getString(R.string.action_start_service), C_CYAN, C_WHITE);
        LinearLayout.LayoutParams oblp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        oblp.leftMargin = dp(10);
        mOfflineBtn.setLayoutParams(oblp);
        mOfflineBtn.setOnClickListener(v -> bootstrapDaemon(true));
        mOfflineCard.addView(mOfflineBtn);

        mOfflineCard.setVisibility(View.GONE);
        root.addView(mOfflineCard);

        // 2. Clean 3-tab segmented switcher (pure white pill rail with crisp border)
        LinearLayout tabBar = new LinearLayout(this);
        tabBar.setOrientation(LinearLayout.HORIZONTAL);
        tabBar.setBackground(makeRounded(C_SURFACE, dp(12), dp(1), C_BORDER));
        tabBar.setPadding(dp(4), dp(4), dp(4), dp(4));
        LinearLayout.LayoutParams tblp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        tblp.setMargins(dp(16), 0, dp(16), dp(10));
        tabBar.setLayoutParams(tblp);

        int[] tabStrIds = new int[]{R.string.tab_boot, R.string.tab_input, R.string.tab_system};
        for (int i = 0; i < 3; i++) {
            final int idx = i;
            TextView tv = new TextView(this);
            tv.setText(getString(tabStrIds[i]));
            tv.setGravity(Gravity.CENTER);
            tv.setPadding(0, dp(9), 0, dp(9));
            tv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13.5f);
            tv.setTypeface(Typeface.DEFAULT_BOLD);
            tv.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
            tv.setOnClickListener(v -> switchToTab(idx));
            mTabBtns[i] = tv;
            tabBar.addView(tv);
        }
        updateTabBarStyles();
        root.addView(tabBar);

        // 3. Scrollable content area
        ScrollView scroll = new ScrollView(this);
        scroll.setLayoutParams(new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, 0, 1f));
        scroll.setFillViewport(true);

        mContentHost = new LinearLayout(this);
        mContentHost.setOrientation(LinearLayout.VERTICAL);
        mContentHost.setPadding(dp(16), dp(2), dp(16), dp(28));
        scroll.addView(mContentHost);
        root.addView(scroll);

        setContentView(root);
        renderCurrentTab();
    }

    private void switchToTab(int idx) {
        if (idx < 0 || idx > 2) return;
        if (mCurrentTab == idx) return;
        mCurrentTab = idx;
        updateTabBarStyles();
        if (idx == 2 && mDiagExpanded && !mDemoMode) fetchLogsAsync();
        renderCurrentTab();
        restartTelemetryLoopIfNeeded();
    }

    private void updateTabBarStyles() {
        for (int i = 0; i < mTabBtns.length; i++) {
            boolean sel = (i == mCurrentTab);
            mTabBtns[i].setTextColor(sel ? C_WHITE : C_MUTED);
            mTabBtns[i].setBackground(sel ? makeRounded(C_CYAN, dp(9), 0, 0) : null);
        }
    }

    // ==================== Standalone Self-Bootstrap & Data Refresh ====================

    private void bootstrapDaemon(boolean forceRestart) {
        if (mDemoMode || mBootstrapping) return;
        mBootstrapping = true;
        mBootAttempted = true;
        mStatusPill.setText(getString(R.string.status_starting));
        mStatusPill.setTextColor(C_WHITE);
        mStatusPill.setBackground(makeRounded(C_AMBER, dp(14), 0, 0));
        if (forceRestart) {
            mOfflineCard.setVisibility(View.GONE);
            toast(getString(R.string.toast_restarting));
        }
        mExec.execute(() -> {
            DaemonBootstrapper.Result res = DaemonBootstrapper.ensureRunning(this, mClient, forceRestart);
            mUi.post(() -> {
                mBootstrapping = false;
                if (res.ok) {
                    mOfflineCard.setVisibility(View.GONE);
                    if (forceRestart) toast(getString(R.string.toast_done));
                    refreshAll(false);
                } else {
                    mStatusPill.setText(getString(res.needsRoot ? R.string.status_needs_root : R.string.status_offline));
                    mStatusPill.setTextColor(C_WHITE);
                    mStatusPill.setBackground(makeRounded(res.needsRoot ? C_AMBER : C_RED, dp(14), 0, 0));
                    String bannerMsg = res.needsRoot
                            ? getString(res.rootDenied ? R.string.root_prompt_denied : R.string.root_prompt_missing)
                            : (res.message != null && !res.message.isEmpty()
                            ? getString(R.string.toast_failed, res.message)
                            : getString(R.string.status_offline));
                    mOfflineMsg.setText(bannerMsg);
                    mOfflineBtn.setText(getString(res.needsRoot ? R.string.action_retry_after_root : R.string.action_start_service));
                    mOfflineCard.setBackground(makeRounded(
                            res.needsRoot ? C_AMBER_BG : C_RED_BG, dp(12), dp(1),
                            res.needsRoot ? C_AMBER_BORDER : C_RED_BORDER));
                    mOfflineCard.setVisibility(View.VISIBLE);
                    if (forceRestart) toast(bannerMsg);
                }
            });
        });
    }

    private void refreshAll(boolean showToastOnErr) {
        if (mDemoMode || mBootstrapping) return;
        final long seqAtStart;
        synchronized (mModeLock) {
            if (!showToastOnErr && (mModeInFlight || mPendingUsbTarget != null)) {
                return;
            }
            seqAtStart = mModeMutationSeq;
        }
        mExec.execute(() -> {
            DaemonClient.ApiResult st = mClient.getStatus();
            DaemonClient.ApiResult imgs = (st.ok && mCurrentTab == 0) ? mClient.listImages() : null;
            DaemonClient.ApiResult logs = (st.ok && mCurrentTab == 2 && mDiagExpanded) ? mClient.getLogs() : null;

            mUi.post(() -> {
                synchronized (mModeLock) {
                    if (mModeInFlight || mPendingUsbTarget != null || mModeMutationSeq != seqAtStart) {
                        return;
                    }
                    mStorageClearedOptimistically = false;
                }
                if (!st.ok) {
                    if (!mBootAttempted) {
                        bootstrapDaemon(false);
                        return;
                    }
                    mStatusPill.setText(getString(R.string.status_offline));
                    mStatusPill.setTextColor(C_WHITE);
                    mStatusPill.setBackground(makeRounded(C_RED, dp(14), 0, 0));
                    if (mOfflineCard.getVisibility() != View.VISIBLE) {
                        mOfflineMsg.setText(st.error != null
                                ? getString(R.string.toast_failed, st.error)
                                : getString(R.string.status_offline));
                        mOfflineBtn.setText(getString(R.string.action_start_service));
                        mOfflineCard.setBackground(makeRounded(C_RED_BG, dp(12), dp(1), C_RED_BORDER));
                        mOfflineCard.setVisibility(View.VISIBLE);
                    }
                    if (showToastOnErr && st.error != null) {
                        toast(getString(R.string.toast_failed, st.error));
                    }
                    return;
                }
                mOfflineCard.setVisibility(View.GONE);
                mLastStatus = st.json != null ? st.json : new JSONObject();

                JSONArray stDirs = mLastStatus.optJSONArray("image_dirs");
                if (stDirs != null) mImageDirs = stDirs;
                String stDefDir = mLastStatus.optString("default_image_dir", "");
                if (!stDefDir.isEmpty()) mDefaultImageDir = stDefDir;
                if (mLastStatus.has("scan_recursive")) {
                    mScanRecursive = mLastStatus.optBoolean("scan_recursive", true);
                }

                // Sync HID stream port and selected mode with live daemon state
                boolean hidNow = mLastStatus.optBoolean("hid_active", false);
                String hidModeNow = mLastStatus.optString("hid_mode", "none");
                if (hidNow && ("ptp".equals(hidModeNow) || "apple".equals(hidModeNow) || "mouse".equals(hidModeNow))) {
                    mSelectedHidMode = hidModeNow;
                }
                int streamPort = mLastStatus.optInt("hid_stream_port",
                        "mouse".equals(mSelectedHidMode) ? HidTouchStream.PORT_MOUSE : HidTouchStream.PORT_PRECISION);
                if (mTouchStream != null) {
                    mTouchStream.setTargetPort(streamPort);
                }

                if (imgs != null && imgs.ok && imgs.json != null) {
                    JSONArray arr = imgs.json.optJSONArray("images");
                    if (arr != null) mLastImages = arr;
                    JSONArray dArr = imgs.json.optJSONArray("dirs");
                    if (dArr != null) mImageDirs = dArr;
                    String dd = imgs.json.optString("default_dir", "");
                    if (!dd.isEmpty()) mDefaultImageDir = dd;
                    if (imgs.json.has("recursive")) {
                        mScanRecursive = imgs.json.optBoolean("recursive", true);
                    }
                }
                if (logs != null && logs.ok && logs.json != null) {
                    mLastLogs = joinJsonArray(logs.json.optJSONArray("lines"));
                }

                updateStatusPill();
                if (mCurrentTab != 1
                        || hidNow != mLastRenderedHidState
                        || !Objects.equals(hidModeNow, mLastRenderedHidMode)
                        || showToastOnErr) {
                    renderCurrentTab();
                } else {
                    syncTouchpadGestureGuard();
                }
            });
        });
    }

    private void fetchLogsAsync() {
        if (mDemoMode) return;
        mExec.execute(() -> {
            DaemonClient.ApiResult r = mClient.getLogs();
            if (r.ok && r.json != null) {
                String txt = joinJsonArray(r.json.optJSONArray("lines"));
                mUi.post(() -> {
                    mLastLogs = txt;
                    if (mCurrentTab == 2 && mDiagExpanded) renderCurrentTab();
                });
            }
        });
    }

    private void updateStatusPill() {
        String mode = mLastStatus.optString("active_mode", "charging");
        String usbSpeed = mLastStatus.optString("usb_speed", "hs");
        boolean chgSusp = mLastStatus.optBoolean("charge_suspended", false);
        JSONArray luns = mLastStatus.optJSONArray("luns");
        int lunCount = luns != null ? luns.length() : 0;
        boolean hidActive = mLastStatus.optBoolean("hid_active", false);
        String hidMode = mLastStatus.optString("hid_mode", "mouse");
        String netMode = mLastStatus.optString("net_mode", "none");
        boolean adbActive = mLastStatus.optBoolean("adb_active", false);
        boolean mtpActive = mLastStatus.optBoolean("mtp_active", false);

        String txt;
        int col;
        List<String> comboParts = new ArrayList<>();
        if (lunCount > 0) {
            JSONObject first = luns.optJSONObject(0);
            String dm = first != null
                    ? first.optString("drive_mode", first.optBoolean("cdrom", false) ? "dvd" : "hdd")
                    : "hdd";
            String dmShort = "ventoy".equals(dm) ? "Ventoy"
                    : ("dir_exfat".equals(dm) ? "exFAT"
                    : ("dir_fat32".equals(dm) || "fat32".equals(dm) ? "FAT32"
                    : ("dvd".equals(dm) ? "DVD" : getString(R.string.boot_type_disk))));
            comboParts.add(lunCount > 1 ? getString(R.string.status_mounted_n, lunCount) : dmShort);
        }
        if ("ncm".equals(netMode)) comboParts.add("NCM");
        else if ("rndis".equals(netMode)) comboParts.add("RNDIS");
        if (mtpActive) comboParts.add("MTP");
        else if ("ptp".equals(mode)) comboParts.add("PTP");
        if (hidActive) comboParts.add("HID");
        if (adbActive && !"charging".equals(mode)) comboParts.add("ADB");

        if (comboParts.size() > 1) {
            StringBuilder sb = new StringBuilder();
            for (int i = 0; i < comboParts.size(); i++) {
                if (i > 0) sb.append(" + ");
                sb.append(comboParts.get(i));
            }
            txt = sb.toString();
            col = C_GREEN;
        } else if (lunCount > 0) {
            String spd = "ss".equals(usbSpeed) ? "USB 3.0" : "USB 2.0";
            txt = comboParts.get(0) + " · " + spd;
            col = C_GREEN;
        } else if (hidActive) {
            txt = getHidStatusText(hidMode);
            col = C_GREEN;
        } else if ("rndis".equals(mode) || "rndis".equals(netMode)) {
            txt = getString(R.string.status_rndis);
            col = C_CYAN;
        } else if ("ncm".equals(mode) || "ncm".equals(netMode)) {
            txt = getString(R.string.status_ncm);
            col = C_CYAN;
        } else if ("mtp".equals(mode) || mtpActive) {
            txt = getString(R.string.status_mtp);
            col = C_INDIGO;
        } else if ("ptp".equals(mode)) {
            txt = getString(R.string.status_ptp);
            col = C_INDIGO;
        } else if (adbActive && !"charging".equals(mode)) {
            txt = getString(R.string.status_adb);
            col = C_INDIGO;
        } else {
            txt = getString(chgSusp ? R.string.status_charge_paused : R.string.status_charging);
            col = C_AMBER;
        }
        mStatusPill.setText("● " + txt);
        mStatusPill.setTextColor(C_WHITE);
        mStatusPill.setBackground(makeRounded(col, dp(14), 0, 0));
    }

    private String getHidStatusText(String hidMode) {
        if ("ptp".equals(hidMode)) return getString(R.string.status_hid_ptp);
        if ("apple".equals(hidMode)) return getString(R.string.status_hid_apple);
        return getString(R.string.status_hid_mouse);
    }

    private String getHidModeName(String hidMode) {
        if ("ptp".equals(hidMode)) return getString(R.string.input_mode_ptp);
        if ("apple".equals(hidMode)) return getString(R.string.input_mode_apple);
        return getString(R.string.input_mode_mouse);
    }

    // ==================== Tab Rendering ====================

    private void renderCurrentTab() {
        cancelActivePadInteraction();
        mCancelActivePadInteraction = null;
        mHzBadge = null;
        mContentHost.removeAllViews();
        if (mCurrentTab == 0) {
            renderBootTab();
        } else if (mCurrentTab == 1) {
            renderInputTab();
        } else {
            renderSystemTab();
        }
        restartTelemetryLoopIfNeeded();
        syncTouchpadGestureGuard();
    }

    private void restartTelemetryLoopIfNeeded() {
        mUi.removeCallbacks(mTelemetryTick);
        if (mResumed && mCurrentTab == 1 && mHzBadge != null) {
            updateTelemetryBadge();
            if (!mDemoMode) {
                mUi.postDelayed(mTelemetryTick, 100L);
            }
        }
    }

    // ---------- Tab 0: Boot Drives ----------

    private void renderBootTab() {
        JSONArray activeLuns = mLastStatus.optJSONArray("luns");
        int activeCount = activeLuns != null ? activeLuns.length() : 0;

        // 1. Active Mount Card (soft mint tint card)
        if (activeCount > 0) {
            String usbSpeed = mLastStatus.optString("usb_speed", "hs");
            String strategy = mLastStatus.optString("mount_strategy", "pure");
            String spdText = getString("ss".equals(usbSpeed) ? R.string.speed_usb3_fast : R.string.speed_usb2_compat);
            String stratText = "composite".equals(strategy) ? (" · " + getString(R.string.strategy_composite_tag)) : "";

            LinearLayout activeCard = new LinearLayout(this);
            activeCard.setOrientation(LinearLayout.VERTICAL);
            activeCard.setBackground(makeRounded(C_GREEN_BG, dp(14), dp(1), C_GREEN_BORDER));
            activeCard.setPadding(dp(14), dp(12), dp(14), dp(12));
            LinearLayout.LayoutParams aclp = new LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
            aclp.bottomMargin = dp(12);
            activeCard.setLayoutParams(aclp);

            if (activeCount == 1) {
                JSONObject lm = activeLuns.optJSONObject(0);
                String name = lm != null ? lm.optString("name", "") : "";
                String pathStr = lm != null ? lm.optString("path", "") : "";
                long size = lm != null ? lm.optLong("size", 0) : 0;
                boolean isDir = lm != null && lm.optBoolean("is_dir", false);
                String dm = lm != null
                        ? lm.optString("drive_mode", lm.optBoolean("cdrom", false) ? "dvd" : "hdd")
                        : "hdd";
                boolean ro = lm == null || lm.optBoolean("ro", true);
                boolean isDirMode = isDir || "ventoy".equals(dm) || "dir_exfat".equals(dm) || "dir_fat32".equals(dm);

                LinearLayout row = new LinearLayout(this);
                row.setOrientation(LinearLayout.HORIZONTAL);
                row.setGravity(Gravity.CENTER_VERTICAL);

                LinearLayout col = new LinearLayout(this);
                col.setOrientation(LinearLayout.VERTICAL);
                col.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));

                TextView t1 = new TextView(this);
                t1.setText(isDirMode && !pathStr.isEmpty() ? pathStr : name);
                t1.setTextColor(C_TEXT);
                t1.setTextSize(TypedValue.COMPLEX_UNIT_SP, 14.5f);
                t1.setTypeface(Typeface.DEFAULT_BOLD);
                t1.setSingleLine(true);
                t1.setEllipsize(TextUtils.TruncateAt.MIDDLE);
                col.addView(t1);

                TextView t2 = new TextView(this);
                t2.setText(formatDriveModeLabel(dm, ro) + " · " + spdText + stratText
                        + (isDirMode ? "" : (" · " + formatSize(size))));
                t2.setTextColor(C_GREEN);
                t2.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
                t2.setPadding(0, dp(3), 0, 0);
                col.addView(t2);
                row.addView(col);

                TextView btnEj = makePill(getString(R.string.action_eject), C_RED_BG, C_RED);
                LinearLayout.LayoutParams ejLp = new LinearLayout.LayoutParams(
                        ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
                ejLp.leftMargin = dp(10);
                btnEj.setLayoutParams(ejLp);
                btnEj.setOnClickListener(v -> runAction(getString(R.string.toast_unmounting), () -> mClient.unmount(-1)));
                row.addView(btnEj);
                activeCard.addView(row);
            } else {
                LinearLayout hdr = new LinearLayout(this);
                hdr.setOrientation(LinearLayout.HORIZONTAL);
                hdr.setGravity(Gravity.CENTER_VERTICAL);
                TextView ht = new TextView(this);
                ht.setText(getString(R.string.boot_active_multi, activeCount) + " · " + spdText + stratText);
                ht.setTextColor(C_GREEN);
                ht.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13);
                ht.setTypeface(Typeface.DEFAULT_BOLD);
                ht.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
                hdr.addView(ht);

                TextView btnAll = makePill(getString(R.string.action_eject_all), C_RED_BG, C_RED);
                btnAll.setOnClickListener(v -> runAction(getString(R.string.toast_unmounting), () -> mClient.unmount(-1)));
                hdr.addView(btnAll);
                activeCard.addView(hdr);

                for (int i = 0; i < activeCount; i++) {
                    JSONObject lm = activeLuns.optJSONObject(i);
                    if (lm == null) continue;
                    final int lun = lm.optInt("lun", i);
                    String name = lm.optString("name", "");
                    String pathStr = lm.optString("path", "");
                    boolean isDir = lm.optBoolean("is_dir", false);
                    String dm = lm.optString("drive_mode", lm.optBoolean("cdrom", false) ? "dvd" : "hdd");
                    boolean ro = lm.optBoolean("ro", true);
                    boolean isDirMode = isDir || "ventoy".equals(dm) || "dir_exfat".equals(dm) || "dir_fat32".equals(dm);

                    LinearLayout r = new LinearLayout(this);
                    r.setOrientation(LinearLayout.HORIZONTAL);
                    r.setGravity(Gravity.CENTER_VERTICAL);
                    r.setPadding(0, dp(8), 0, 0);

                    LinearLayout c = new LinearLayout(this);
                    c.setOrientation(LinearLayout.VERTICAL);
                    c.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));

                    TextView t1 = new TextView(this);
                    t1.setText("LUN " + lun + " · " + (isDirMode && !pathStr.isEmpty() ? pathStr : name));
                    t1.setTextColor(C_TEXT);
                    t1.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13);
                    t1.setTypeface(Typeface.DEFAULT_BOLD);
                    t1.setSingleLine(true);
                    t1.setEllipsize(TextUtils.TruncateAt.MIDDLE);
                    c.addView(t1);

                    TextView t2 = new TextView(this);
                    t2.setText(formatDriveModeLabel(dm, ro)
                            + (isDirMode ? "" : (" · " + formatSize(lm.optLong("size", 0)))));
                    t2.setTextColor(C_MUTED);
                    t2.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11);
                    c.addView(t2);
                    r.addView(c);

                    TextView b = makePill(getString(R.string.action_eject), C_RED_BG, C_RED);
                    b.setOnClickListener(v -> runAction(getString(R.string.toast_unmounting), () -> mClient.unmount(lun)));
                    r.addView(b);
                    activeCard.addView(r);
                }
            }
            mContentHost.addView(activeCard);
        }

        // 1.5 Quick Zero-Copy Cards: Virtual Ventoy & Map Any Folder (exFAT / FAT32)
        boolean ventoyReady = mLastStatus.optBoolean("ventoy_ready", false);
        String ventoyVer = mLastStatus.optString("ventoy_version", "");

        LinearLayout featureRow = new LinearLayout(this);
        featureRow.setOrientation(LinearLayout.HORIZONTAL);
        LinearLayout.LayoutParams frlp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        frlp.bottomMargin = dp(12);
        featureRow.setLayoutParams(frlp);

        // Card A: Virtual Ventoy
        LinearLayout ventoyCard = new LinearLayout(this);
        ventoyCard.setOrientation(LinearLayout.VERTICAL);
        ventoyCard.setBackground(makeRounded(C_SURFACE, dp(14), dp(1), ventoyReady ? C_CYAN_BORDER : C_BORDER));
        ventoyCard.setPadding(dp(13), dp(12), dp(13), dp(12));
        LinearLayout.LayoutParams vclp = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.MATCH_PARENT, 1f);
        vclp.rightMargin = dp(8);
        ventoyCard.setLayoutParams(vclp);

        TextView vBadge = new TextView(this);
        vBadge.setText(ventoyReady
                ? getString(R.string.ventoy_badge_ready, ventoyVer.isEmpty() ? "1.1" : ventoyVer)
                : getString(R.string.ventoy_badge_setup));
        vBadge.setTextColor(ventoyReady ? C_GREEN : C_AMBER);
        vBadge.setTextSize(TypedValue.COMPLEX_UNIT_SP, 10.5f);
        vBadge.setTypeface(Typeface.DEFAULT_BOLD);
        vBadge.setPadding(dp(7), dp(2), dp(7), dp(2));
        vBadge.setBackground(makeRounded(ventoyReady ? C_GREEN_BG : C_AMBER_BG, dp(10), 0, 0));
        vBadge.setLayoutParams(new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT));
        ventoyCard.addView(vBadge);

        TextView vTitle = new TextView(this);
        vTitle.setText(getString(R.string.card_ventoy_title));
        vTitle.setTextColor(C_TEXT);
        vTitle.setTextSize(TypedValue.COMPLEX_UNIT_SP, 14);
        vTitle.setTypeface(Typeface.DEFAULT_BOLD);
        vTitle.setPadding(0, dp(7), 0, dp(2));
        ventoyCard.addView(vTitle);

        TextView vSub = new TextView(this);
        vSub.setText(getString(R.string.card_ventoy_sub));
        vSub.setTextColor(C_MUTED);
        vSub.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11);
        ventoyCard.addView(vSub);

        ventoyCard.setOnClickListener(v -> showVentoyDialog(null));
        featureRow.addView(ventoyCard);

        // Card B: Map Any Folder as Virtual exFAT / FAT32
        LinearLayout folderCard = new LinearLayout(this);
        folderCard.setOrientation(LinearLayout.VERTICAL);
        folderCard.setBackground(makeRounded(C_SURFACE, dp(14), dp(1), C_BORDER));
        folderCard.setPadding(dp(13), dp(12), dp(13), dp(12));
        folderCard.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.MATCH_PARENT, 1f));

        TextView fBadge = new TextView(this);
        fBadge.setText("exFAT · FAT32");
        fBadge.setTextColor(C_CYAN);
        fBadge.setTextSize(TypedValue.COMPLEX_UNIT_SP, 10.5f);
        fBadge.setTypeface(Typeface.DEFAULT_BOLD);
        fBadge.setPadding(dp(7), dp(2), dp(7), dp(2));
        fBadge.setBackground(makeRounded(C_CYAN_BG, dp(10), 0, 0));
        fBadge.setLayoutParams(new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT));
        folderCard.addView(fBadge);

        TextView fTitle = new TextView(this);
        fTitle.setText(getString(R.string.card_folder_title));
        fTitle.setTextColor(C_TEXT);
        fTitle.setTextSize(TypedValue.COMPLEX_UNIT_SP, 14);
        fTitle.setTypeface(Typeface.DEFAULT_BOLD);
        fTitle.setPadding(0, dp(7), 0, dp(2));
        folderCard.addView(fTitle);

        TextView fSub = new TextView(this);
        fSub.setText(getString(R.string.card_folder_sub));
        fSub.setTextColor(C_MUTED);
        fSub.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11);
        folderCard.addView(fSub);

        folderCard.setOnClickListener(v -> showMapFolderDialog(null));
        featureRow.addView(folderCard);

        mContentHost.addView(featureRow);

        // 2. Local Images Header (Title + Dirs + Add)
        LinearLayout listHdr = new LinearLayout(this);
        listHdr.setOrientation(LinearLayout.HORIZONTAL);
        listHdr.setGravity(Gravity.CENTER_VERTICAL);
        listHdr.setPadding(dp(2), dp(2), dp(2), dp(4));

        TextView libTitle = new TextView(this);
        libTitle.setText(getString(R.string.boot_local_images, mLastImages.length()));
        libTitle.setTextColor(C_TEXT);
        libTitle.setTextSize(TypedValue.COMPLEX_UNIT_SP, 15);
        libTitle.setTypeface(Typeface.DEFAULT_BOLD);
        libTitle.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
        listHdr.addView(libTitle);

        TextView btnDirs = makePillBordered(getString(R.string.action_dirs), C_SURFACE, C_MUTED, C_BORDER);
        LinearLayout.LayoutParams dlp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        dlp.rightMargin = dp(8);
        btnDirs.setLayoutParams(dlp);
        btnDirs.setOnClickListener(v -> showDirsManagerDialog());
        listHdr.addView(btnDirs);

        TextView btnAdd = makePill(getString(R.string.action_add), C_CYAN_BG, C_CYAN);
        btnAdd.setOnClickListener(v -> showAddActionChooser());
        listHdr.addView(btnAdd);
        mContentHost.addView(listHdr);

        // Clickable scan path summary
        TextView dirHint = new TextView(this);
        dirHint.setText(getString(R.string.boot_scan_prefix, formatDirsSummary()));
        dirHint.setTextColor(C_MUTED);
        dirHint.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
        dirHint.setSingleLine(true);
        dirHint.setEllipsize(TextUtils.TruncateAt.END);
        dirHint.setPadding(dp(2), 0, dp(2), dp(10));
        dirHint.setOnClickListener(v -> showDirsManagerDialog());
        mContentHost.addView(dirHint);

        // 3. Clean Image List
        if (mLastImages.length() == 0) {
            LinearLayout emptyCard = makeCard(dp(16), dp(24));
            TextView em = new TextView(this);
            em.setText(getString(R.string.boot_empty_hint));
            em.setTextColor(C_MUTED);
            em.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13);
            em.setGravity(Gravity.CENTER);
            emptyCard.addView(em);
            mContentHost.addView(emptyCard);
        } else {
            for (int i = 0; i < mLastImages.length(); i++) {
                final JSONObject img = mLastImages.optJSONObject(i);
                if (img == null) continue;
                final String name = img.optString("name", "");
                final String path = img.optString("path", "");
                final String dir = img.optString("dir", "");
                final long size = img.optLong("size", 0);
                final boolean isIso = img.optBoolean("is_iso", false);
                final boolean hasMbr = img.optBoolean("has_mbr", false);
                final boolean isOptical = img.optBoolean("is_optical", false);
                final int mountedLun = img.optInt("mounted_lun", -1);

                LinearLayout row = new LinearLayout(this);
                row.setOrientation(LinearLayout.HORIZONTAL);
                row.setGravity(Gravity.CENTER_VERTICAL);
                row.setBackground(makeRounded(C_SURFACE, dp(13), dp(1), mountedLun >= 0 ? C_GREEN_GLOW : C_BORDER));
                row.setPadding(dp(14), dp(12), dp(12), dp(12));
                LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(
                        ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
                rlp.bottomMargin = dp(8);
                row.setLayoutParams(rlp);

                LinearLayout info = new LinearLayout(this);
                info.setOrientation(LinearLayout.VERTICAL);
                info.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));

                TextView t1 = new TextView(this);
                t1.setText(name);
                t1.setTextColor(C_TEXT);
                t1.setTextSize(TypedValue.COMPLEX_UNIT_SP, 14);
                t1.setTypeface(Typeface.DEFAULT_BOLD);
                t1.setSingleLine(true);
                t1.setEllipsize(TextUtils.TruncateAt.MIDDLE);
                info.addView(t1);

                String typeTag;
                if (isOptical && !hasMbr) typeTag = getString(R.string.boot_type_optical);
                else if (isIso && hasMbr) typeTag = getString(R.string.boot_type_hybrid);
                else if (isIso) typeTag = getString(R.string.boot_type_iso);
                else typeTag = getString(R.string.boot_type_disk);

                String shortDir = dir.startsWith("/sdcard/") ? dir.substring("/sdcard/".length()) : dir;
                TextView t2 = new TextView(this);
                t2.setText(formatSize(size) + " · " + typeTag + (shortDir.isEmpty() ? "" : (" · " + shortDir)));
                t2.setTextColor(C_MUTED);
                t2.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
                t2.setPadding(0, dp(3), 0, 0);
                t2.setSingleLine(true);
                t2.setEllipsize(TextUtils.TruncateAt.END);
                info.addView(t2);
                row.addView(info);

                if (mountedLun >= 0) {
                    TextView b = makePill(getString(R.string.action_mounted_badge), C_GREEN_BG, C_GREEN);
                    LinearLayout.LayoutParams blp = new LinearLayout.LayoutParams(
                            ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
                    blp.leftMargin = dp(10);
                    b.setLayoutParams(blp);
                    b.setOnClickListener(v -> runAction(getString(R.string.toast_unmounting), () -> mClient.unmount(mountedLun)));
                    row.addView(b);
                } else {
                    TextView b = makePill(getString(R.string.action_mount), C_CYAN_BG, C_CYAN);
                    LinearLayout.LayoutParams blp = new LinearLayout.LayoutParams(
                            ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
                    blp.leftMargin = dp(10);
                    b.setLayoutParams(blp);
                    b.setOnClickListener(v -> showMountDialog(img, path, isIso));
                    row.addView(b);
                }

                row.setOnClickListener(v -> showMountDialog(img, path, isIso));
                mContentHost.addView(row);
            }
        }
    }

    private void showAddActionChooser() {
        String[] items = new String[]{
                getString(R.string.add_import_file),
                getString(R.string.add_create_blank)
        };
        new AlertDialog.Builder(this)
                .setTitle(getString(R.string.add_dialog_title))
                .setItems(items, (d, which) -> {
                    if (which == 0) openFilePicker();
                    else showCreateImageDialog();
                })
                .show();
    }

    // ---------- Tab 1: Input (Precision/Apple 5-Finger Trackpad + Full F1-F12 Keyboard) ----------

    private void renderInputTab() {
        final boolean hidActive = mLastStatus.optBoolean("hid_active", false);
        final String liveHidMode = mLastStatus.optString("hid_mode", "none");
        if (hidActive && ("ptp".equals(liveHidMode) || "apple".equals(liveHidMode) || "mouse".equals(liveHidMode))) {
            mSelectedHidMode = liveHidMode;
        }
        final String activeMode = hidActive ? mSelectedHidMode : mSelectedHidMode;
        mLastRenderedHidState = hidActive;
        mLastRenderedHidMode = liveHidMode;

        JSONArray luns = mLastStatus.optJSONArray("luns");
        final boolean hasActiveDrive = luns != null && luns.length() > 0;

        // 1. Trackpad Mode Selector Card + Single Enable/Close Toggle
        LinearLayout topCard = makeCard(dp(14), dp(12));

        LinearLayout hdrRow = new LinearLayout(this);
        hdrRow.setOrientation(LinearLayout.HORIZONTAL);
        hdrRow.setGravity(Gravity.CENTER_VERTICAL);

        TextView hdrTitle = new TextView(this);
        hdrTitle.setText(hidActive
                ? getString(R.string.input_header_active, getHidModeName(activeMode))
                : getString(R.string.input_header_idle));
        hdrTitle.setTextColor(hidActive ? C_GREEN : C_TEXT);
        hdrTitle.setTextSize(TypedValue.COMPLEX_UNIT_SP, 14.5f);
        hdrTitle.setTypeface(Typeface.DEFAULT_BOLD);
        hdrTitle.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
        hdrRow.addView(hdrTitle);

        TextView toggleBtn = makePill(
                getString(hidActive ? R.string.action_close : R.string.action_enable),
                hidActive ? C_RED_BG : C_CYAN,
                hidActive ? C_RED : C_WHITE);
        toggleBtn.setOnClickListener(v -> onHidToggleTapped(!hidActive, mSelectedHidMode));
        hdrRow.addView(toggleBtn);
        topCard.addView(hdrRow);

        // 3 sleek compact mode pills: Win Precision · Apple Trackpad · Universal Mouse
        LinearLayout modeRow = new LinearLayout(this);
        modeRow.setOrientation(LinearLayout.HORIZONTAL);
        LinearLayout.LayoutParams mrlp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        mrlp.topMargin = dp(10);
        modeRow.setLayoutParams(mrlp);

        String[] modeKeys = new String[]{"ptp", "apple", "mouse"};
        int[] modeResIds = new int[]{
                R.string.input_mode_ptp,
                R.string.input_mode_apple,
                R.string.input_mode_mouse
        };
        for (int i = 0; i < 3; i++) {
            final String mKey = modeKeys[i];
            boolean sel = mKey.equals(mSelectedHidMode);
            TextView pill = new TextView(this);
            pill.setText(getString(modeResIds[i]));
            pill.setGravity(Gravity.CENTER);
            pill.setSingleLine(true);
            pill.setEllipsize(TextUtils.TruncateAt.END);
            pill.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
            pill.setTypeface(Typeface.DEFAULT_BOLD);
            pill.setPadding(dp(6), dp(8), dp(6), dp(8));
            pill.setTextColor(sel ? C_WHITE : C_MUTED);
            pill.setBackground(makeRounded(
                    sel ? C_CYAN : C_SURFACE_ALT, dp(9), dp(1), sel ? C_CYAN : C_BORDER));
            LinearLayout.LayoutParams plp = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
            if (i < 2) plp.rightMargin = dp(6);
            pill.setLayoutParams(plp);
            pill.setOnClickListener(v -> {
                if (mKey.equals(mSelectedHidMode) && hidActive) return;
                mSelectedHidMode = mKey;
                if (mTouchStream != null) {
                    mTouchStream.setTargetPort("mouse".equals(mKey)
                            ? HidTouchStream.PORT_MOUSE : HidTouchStream.PORT_PRECISION);
                }
                if (hidActive || mDemoMode) {
                    onHidToggleTapped(true, mKey);
                } else {
                    renderCurrentTab();
                }
            });
            modeRow.addView(pill);
        }
        topCard.addView(modeRow);
        mContentHost.addView(topCard);

        // 2. Precision / Apple / Mouse Trackpad Card + Live Telemetry Badge + 4 Mouse Buttons
        LinearLayout padCard = makeCard(dp(12), dp(12));
        padCard.setMotionEventSplittingEnabled(true);

        final FrameLayout pad = new FrameLayout(this);
        final int padIdleBorder = hidActive ? C_CYAN : C_BORDER_STRONG;
        final int padIdleStroke = hidActive ? dp(2) : dp(1);
        pad.setBackground(makeRounded(C_SURFACE_ALT, dp(14), padIdleStroke, padIdleBorder));
        pad.setLayoutParams(new LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, dp(236)));

        // Enable unbuffered raw touchscreen dispatch (240Hz-1000Hz gaming phones)
        try {
            pad.requestUnbufferedDispatch(InputDevice.SOURCE_TOUCHSCREEN);
        } catch (Throwable ignored) {
        }

        // Prevent Android/HyperOS edge back-swipe from hijacking touchpad edge gestures
        pad.addOnLayoutChangeListener((v, l, t, r, b, ol, ot, or, ob) -> {
            int w = r - l;
            int h = b - t;
            if (w > 0 && h > 0) {
                try {
                    v.setSystemGestureExclusionRects(Collections.singletonList(new Rect(0, 0, w, h)));
                } catch (Throwable ignored) {
                }
            }
        });

        final TextView padHint = new TextView(this);
        final String idlePadText;
        if (!hidActive) {
            idlePadText = getString(R.string.input_hint_disabled);
        } else if ("ptp".equals(activeMode)) {
            idlePadText = getString(R.string.input_hint_ptp);
        } else if ("apple".equals(activeMode)) {
            idlePadText = getString(R.string.input_hint_apple);
        } else {
            idlePadText = getString(R.string.input_hint_mouse);
        }
        padHint.setText(idlePadText);
        padHint.setTextColor(C_MUTED);
        padHint.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
        padHint.setGravity(Gravity.CENTER);
        padHint.setPadding(dp(18), dp(24), dp(18), dp(12));
        pad.addView(padHint, new FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT));

        // Top-right Live Sampling Rate Telemetry Badge (e.g. "240 Hz · 2F")
        final TextView hzBadge = new TextView(this);
        hzBadge.setTypeface(Typeface.MONOSPACE, Typeface.BOLD);
        hzBadge.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11);
        hzBadge.setPadding(dp(9), dp(4), dp(9), dp(4));
        FrameLayout.LayoutParams badgeLp = new FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT,
                Gravity.TOP | Gravity.END);
        badgeLp.setMargins(dp(10), dp(10), dp(10), dp(10));
        hzBadge.setLayoutParams(badgeLp);
        hzBadge.setVisibility(hidActive || mDemoMode ? View.VISIBLE : View.GONE);
        pad.addView(hzBadge);
        mHzBadge = hzBadge;
        updateTelemetryBadge();

        final boolean isPrecisionMode = "ptp".equals(activeMode) || "apple".equals(activeMode);
        if (mTouchStream != null) {
            mTouchStream.setTargetPort(isPrecisionMode ? HidTouchStream.PORT_PRECISION : HidTouchStream.PORT_MOUSE);
        }

        // Pre-allocated zero-GC arrays for 5-finger precision frames + out-of-bounds isotropic anchor
        final int[] cIds = new int[5];
        final boolean[] cTips = new boolean[5];
        final boolean[] cConfs = new boolean[5];
        final int[] cPress = new int[5];
        final int[] cXs = new int[5];
        final int[] cYs = new int[5];
        final android.util.DisplayMetrics dm = getResources().getDisplayMetrics();
        final float pxPerMmX = (dm.xdpi >= 100f && dm.xdpi <= 1000f) ? (dm.xdpi / 25.4f) : (dm.density * 160f / 25.4f);
        final float pxPerMmY = (dm.ydpi >= 100f && dm.ydpi <= 1000f) ? (dm.ydpi / 25.4f) : (dm.density * 160f / 25.4f);
        final boolean isAppleMode = "apple".equals(activeMode);
        // Virtual physical surface (mm): Apple MT2 = 156.0 x 110.4 mm, Windows PTP = 100.0 x 64.0 mm
        final float surfWmm = isAppleMode ? 156.0f : 100.0f;
        final float surfHmm = isAppleMode ? 110.4f : 64.0f;
        final float padGain = isAppleMode ? 1.15f : 1.05f;
        final float unitsPerPxX = (padGain * 4095f) / (surfWmm * pxPerMmX);
        final float unitsPerPxY = (padGain * 4095f) / (surfHmm * pxPerMmY);
        final float[] precAnchor = new float[]{0f, 0f};

        // Shared ergonomic tap-to-click & double-tap-drag tuning (all 3 HID modes)
        final float density = getResources().getDisplayMetrics().density;
        final long TAP_MAX_DUR_MS = 260L;
        final long MULTI_TAP_MAX_DUR_MS = 290L;
        final long TAP_DRAG_WINDOW_MS = 155L;
        final long TAP_DEADZONE_MS = 75L;
        final float tapSlop1f = dp(16);
        final float tapSlop2f = dp(22);
        final float tapDeadzone1f = Math.max(2f, density * 3.5f);

        final boolean[] padDragging = new boolean[1];
        final Runnable restorePadIdleVisual = () -> {
            if (!padDragging[0]) {
                pad.setBackground(makeRounded(C_SURFACE_ALT, dp(14), padIdleStroke, padIdleBorder));
            }
        };
        final Runnable flashLeftClick = () -> {
            try { pad.performHapticFeedback(HapticFeedbackConstants.CLOCK_TICK); } catch (Throwable ignored) {}
            if (!padDragging[0]) {
                pad.setBackground(makeRounded(C_CYAN_BG, dp(14), dp(2), C_CYAN));
                mUi.removeCallbacks(restorePadIdleVisual);
                mUi.postDelayed(restorePadIdleVisual, 90L);
            }
        };
        final Runnable flashSecondaryClick = () -> {
            try { pad.performHapticFeedback(HapticFeedbackConstants.CLOCK_TICK); } catch (Throwable ignored) {}
            if (!padDragging[0]) {
                pad.setBackground(makeRounded(C_INDIGO_BG, dp(14), dp(2), C_INDIGO));
                mUi.removeCallbacks(restorePadIdleVisual);
                mUi.postDelayed(restorePadIdleVisual, 95L);
            }
        };

        // Precision (PTP / Apple) tap-to-click + double-tap-drag state (zero-GC primitive arrays)
        final int[] precTapIds = new int[]{-1, -1};
        final float[] precDownX = new float[2];
        final float[] precDownY = new float[2];
        final float[] precMaxDisp = new float[2];
        final int[] precLastX = new int[]{2048, 2048};
        final int[] precLastY = new int[]{2048, 2048};
        final long[] precDownTime = new long[1];
        final long[] precDragStartedAt = new long[1];
        final int[] precMaxPointers = new int[1];
        final boolean[] precDeadzoneBroken = new boolean[1];
        final boolean[] precPendingTap = new boolean[1];
        final int[] precHeldId = new int[]{0};

        final Runnable pendingPrecSingleClick = () -> {
            if (!precPendingTap[0]) return;
            precPendingTap[0] = false;
            if (!mDemoMode && hidActive && mTouchStream != null && mHeldMouseButtons == 0) {
                long nowMs = SystemClock.uptimeMillis();
                cIds[0] = precHeldId[0] & 0x0F;
                cTips[0] = true;
                cConfs[0] = true;
                cPress[0] = 220;
                cXs[0] = precLastX[0];
                cYs[0] = precLastY[0];
                mTouchStream.sendTouchFrameDelayed(0x01, 1,
                        cIds, cTips, cConfs, cPress, cXs, cYs, nowMs, true, 0);
                cTips[0] = false;
                cPress[0] = 0;
                mTouchStream.sendTouchFrameDelayed(0x00, 1,
                        cIds, cTips, cConfs, cPress, cXs, cYs, nowMs + 22L, true, 22);
            }
            if (hidActive || mDemoMode) {
                flashLeftClick.run();
            }
        };

        // State for Universal Mouse mode (zero-GC primitive arrays)
        final float[] lastXY = new float[2];
        final float[] accumXY = new float[2];
        final float[] accumScroll = new float[1];
        final long[] downTime = new long[1];
        final long[] lastMoveTime = new long[1];
        final long[] mouseDragStartedAt = new long[1];
        final int[] mouseTapIds = new int[]{-1, -1, -1};
        final float[] mouseDownX = new float[3];
        final float[] mouseDownY = new float[3];
        final float[] mouseMaxDisp = new float[3];
        final boolean[] mouseDeadzoneBroken = new boolean[1];
        final int[] maxPointers = new int[1];
        final boolean[] mousePendingTap = new boolean[1];
        final Runnable pendingSingleClick = () -> {
            if (!mousePendingTap[0]) return;
            mousePendingTap[0] = false;
            if (!padDragging[0] && mHeldMouseButtons == 0 && !mDemoMode && hidActive && mTouchStream != null) {
                mTouchStream.click(0x01);
            }
            if (!padDragging[0] && mHeldMouseButtons == 0 && (hidActive || mDemoMode)) {
                flashLeftClick.run();
            }
        };

        mCancelActivePadInteraction = () -> {
            mUi.removeCallbacks(pendingPrecSingleClick);
            mUi.removeCallbacks(pendingSingleClick);
            mUi.removeCallbacks(restorePadIdleVisual);
            boolean hadDeferredPrecision = precPendingTap[0] || (isPrecisionMode && padDragging[0]);
            precPendingTap[0] = false;
            mousePendingTap[0] = false;
            if (padDragging[0]) {
                padDragging[0] = false;
                pad.setBackground(makeRounded(C_SURFACE_ALT, dp(14), padIdleStroke, padIdleBorder));
                padHint.setText(idlePadText);
                padHint.setTextColor(C_MUTED);
                if (!mDemoMode && hidActive && mTouchStream != null && !isPrecisionMode) {
                    mTouchStream.setButtons(mHeldMouseButtons);
                }
            }
            if (hadDeferredPrecision && !mDemoMode && hidActive && mTouchStream != null) {
                mTouchStream.releaseAll();
            }
        };

        pad.setOnTouchListener((v, ev) -> {
            v.getParent().requestDisallowInterceptTouchEvent(true);
            int act = ev.getActionMasked();

            if (act == MotionEvent.ACTION_DOWN) {
                try {
                    v.requestUnbufferedDispatch(ev);
                } catch (Throwable ignored) {
                }
            }

            if (isPrecisionMode) {
                // ===== 5-Finger Precision (Windows PTP / Apple Magic Trackpad) Unbuffered Path =====
                // Supports 1000Hz multi-touch, 1-finger clickpad tap, 2-finger instant right-click,
                // and double-tap-and-drag across native PTP/Apple MT2 and BIOS/iPadOS fallback hosts.
                int pc = ev.getPointerCount();
                int count = Math.min(5, pc);

                if (act == MotionEvent.ACTION_DOWN) {
                    long now = ev.getEventTime();
                    precAnchor[0] = ev.getX(0);
                    precAnchor[1] = ev.getY(0);
                    precDownTime[0] = now;
                    precMaxPointers[0] = 1;
                    precDeadzoneBroken[0] = false;
                    precTapIds[0] = ev.getPointerId(0);
                    precTapIds[1] = -1;
                    precDownX[0] = ev.getX(0);
                    precDownY[0] = ev.getY(0);
                    precMaxDisp[0] = 0f;
                    precMaxDisp[1] = 0f;
                    precLastX[0] = 2048;
                    precLastY[0] = 2048;
                    mActiveFingers = 1;

                    if (precPendingTap[0] && mHeldMouseButtons == 0) {
                        // 2nd touch within TAP_DRAG_WINDOW_MS -> Double-Tap-and-Drag (or Double-Click)
                        mUi.removeCallbacks(pendingPrecSingleClick);
                        precPendingTap[0] = false;
                        padDragging[0] = true;
                        precDragStartedAt[0] = now;
                        try { pad.performHapticFeedback(HapticFeedbackConstants.CLOCK_TICK); } catch (Throwable ignored) {}
                        pad.setBackground(makeRounded(C_GREEN_BG, dp(14), dp(2), C_GREEN_GLOW));
                        padHint.setText(getString(R.string.input_dragging_hint));
                        padHint.setTextColor(C_GREEN);
                    } else {
                        precHeldId[0] = ev.getPointerId(0) & 0x0F;
                    }

                    int effBtns = mHeldMouseButtons | (padDragging[0] ? 0x01 : 0);
                    cIds[0] = precHeldId[0] & 0x0F;
                    cTips[0] = true;
                    cConfs[0] = true;
                    cPress[0] = padDragging[0] ? 220 : mapPressure(ev.getPressure(0), true);
                    cXs[0] = 2048;
                    cYs[0] = 2048;
                    if (!mDemoMode && hidActive && mTouchStream != null) {
                        mTouchStream.sendTouchFrame(effBtns, 1,
                                cIds, cTips, cConfs, cPress, cXs, cYs, now, true);
                    }
                    updateTelemetryBadge();
                    return true;
                } else if (act == MotionEvent.ACTION_POINTER_DOWN) {
                    long now = ev.getEventTime();
                    precMaxPointers[0] = Math.max(precMaxPointers[0], pc);
                    precDeadzoneBroken[0] = true;

                    // If user tapped a window then immediately placed 2 fingers to scroll, cancel accidental drag
                    if (padDragging[0] && (now - precDragStartedAt[0]) < 80L && precMaxDisp[0] < dp(8)) {
                        padDragging[0] = false;
                        pad.setBackground(makeRounded(C_SURFACE_ALT, dp(14), padIdleStroke, padIdleBorder));
                        padHint.setText(idlePadText);
                        padHint.setTextColor(C_MUTED);
                    }

                    if (pc == 2 && precTapIds[1] == -1) {
                        int idx = ev.getActionIndex();
                        if (idx >= 0 && idx < pc) {
                            precTapIds[1] = ev.getPointerId(idx);
                            precDownX[1] = ev.getX(idx);
                            precDownY[1] = ev.getY(idx);
                            precMaxDisp[1] = 0f;
                            precLastX[1] = mapAnchoredCoord(ev.getX(idx), precAnchor[0], unitsPerPxX);
                            precLastY[1] = mapAnchoredCoord(ev.getY(idx), precAnchor[1], unitsPerPxY);
                        }
                    }

                    mActiveFingers = count;
                    int effBtns = mHeldMouseButtons | (padDragging[0] ? 0x01 : 0);
                    for (int p = 0; p < count; p++) {
                        int pid = ev.getPointerId(p);
                        cIds[p] = (padDragging[0] && pid == precTapIds[0]) ? (precHeldId[0] & 0x0F) : (pid & 0x0F);
                        cTips[p] = true;
                        cConfs[p] = true;
                        cPress[p] = padDragging[0] ? 220 : mapPressure(ev.getPressure(p), true);
                        cXs[p] = mapAnchoredCoord(ev.getX(p), precAnchor[0], unitsPerPxX);
                        cYs[p] = mapAnchoredCoord(ev.getY(p), precAnchor[1], unitsPerPxY);
                    }
                    if (!mDemoMode && hidActive && mTouchStream != null) {
                        mTouchStream.sendTouchFrame(effBtns, count,
                                cIds, cTips, cConfs, cPress, cXs, cYs, now, true);
                    }
                    updateTelemetryBadge();
                    return true;
                } else if (act == MotionEvent.ACTION_MOVE) {
                    mActiveFingers = count;
                    long now = ev.getEventTime();
                    for (int p = 0; p < pc; p++) {
                        int pid = ev.getPointerId(p);
                        int slot = (pid == precTapIds[0]) ? 0 : ((pid == precTapIds[1]) ? 1 : -1);
                        if (slot >= 0) {
                            float disp = (float) Math.hypot(ev.getX(p) - precDownX[slot], ev.getY(p) - precDownY[slot]);
                            if (disp > precMaxDisp[slot]) precMaxDisp[slot] = disp;
                            precLastX[slot] = mapAnchoredCoord(ev.getX(p), precAnchor[0], unitsPerPxX);
                            precLastY[slot] = mapAnchoredCoord(ev.getY(p), precAnchor[1], unitsPerPxY);
                        }
                    }

                    // Suppress tiny landing micro-jitter during initial 75ms of a 1-finger tap for accurate clicking
                    if (count == 1 && !padDragging[0] && !precDeadzoneBroken[0] && mHeldMouseButtons == 0) {
                        if ((now - precDownTime[0]) < TAP_DEADZONE_MS && precMaxDisp[0] < tapDeadzone1f) {
                            return true;
                        }
                        precDeadzoneBroken[0] = true;
                    }

                    int effBtns = mHeldMouseButtons | (padDragging[0] ? 0x01 : 0);
                    if (!mDemoMode && hidActive && mTouchStream != null) {
                        int hist = ev.getHistorySize();
                        // Emit EVERY historical unbuffered sample first
                        for (int hi = 0; hi < hist; hi++) {
                            long tMs = ev.getHistoricalEventTime(hi);
                            for (int p = 0; p < count; p++) {
                                int pid = ev.getPointerId(p);
                                cIds[p] = (padDragging[0] && pid == precTapIds[0]) ? (precHeldId[0] & 0x0F) : (pid & 0x0F);
                                cTips[p] = true;
                                cConfs[p] = true;
                                cPress[p] = padDragging[0] ? 220 : mapPressure(ev.getHistoricalPressure(p, hi), true);
                                cXs[p] = mapAnchoredCoord(ev.getHistoricalX(p, hi), precAnchor[0], unitsPerPxX);
                                cYs[p] = mapAnchoredCoord(ev.getHistoricalY(p, hi), precAnchor[1], unitsPerPxY);
                            }
                            mTouchStream.sendTouchFrame(effBtns, count,
                                    cIds, cTips, cConfs, cPress, cXs, cYs, tMs, false);
                        }
                        // Emit current sample
                        for (int p = 0; p < count; p++) {
                            int pid = ev.getPointerId(p);
                            cIds[p] = (padDragging[0] && pid == precTapIds[0]) ? (precHeldId[0] & 0x0F) : (pid & 0x0F);
                            cTips[p] = true;
                            cConfs[p] = true;
                            cPress[p] = padDragging[0] ? 220 : mapPressure(ev.getPressure(p), true);
                            cXs[p] = mapAnchoredCoord(ev.getX(p), precAnchor[0], unitsPerPxX);
                            cYs[p] = mapAnchoredCoord(ev.getY(p), precAnchor[1], unitsPerPxY);
                        }
                        mTouchStream.sendTouchFrame(effBtns, count,
                                cIds, cTips, cConfs, cPress, cXs, cYs, now, false);
                    }
                    return true;
                } else if (act == MotionEvent.ACTION_POINTER_UP) {
                    int upIdx = ev.getActionIndex();
                    for (int p = 0; p < pc; p++) {
                        int pid = ev.getPointerId(p);
                        int slot = (pid == precTapIds[0]) ? 0 : ((pid == precTapIds[1]) ? 1 : -1);
                        if (slot >= 0) {
                            float disp = (float) Math.hypot(ev.getX(p) - precDownX[slot], ev.getY(p) - precDownY[slot]);
                            if (disp > precMaxDisp[slot]) precMaxDisp[slot] = disp;
                            precLastX[slot] = mapAnchoredCoord(ev.getX(p), precAnchor[0], unitsPerPxX);
                            precLastY[slot] = mapAnchoredCoord(ev.getY(p), precAnchor[1], unitsPerPxY);
                        }
                    }
                    int outCount = 0;
                    int effBtns = mHeldMouseButtons | (padDragging[0] ? 0x01 : 0);
                    for (int p = 0; p < pc && outCount < 5; p++) {
                        boolean lifting = (p == upIdx);
                        int pid = ev.getPointerId(p);
                        cIds[outCount] = (padDragging[0] && pid == precTapIds[0]) ? (precHeldId[0] & 0x0F) : (pid & 0x0F);
                        cTips[outCount] = !lifting;
                        cConfs[outCount] = true;
                        cPress[outCount] = lifting ? 0 : (padDragging[0] ? 220 : mapPressure(ev.getPressure(p), true));
                        cXs[outCount] = mapAnchoredCoord(ev.getX(p), precAnchor[0], unitsPerPxX);
                        cYs[outCount] = mapAnchoredCoord(ev.getY(p), precAnchor[1], unitsPerPxY);
                        outCount++;
                    }
                    if (!mDemoMode && hidActive && mTouchStream != null) {
                        mTouchStream.sendTouchFrame(effBtns, outCount,
                                cIds, cTips, cConfs, cPress, cXs, cYs, ev.getEventTime(), true);
                    }
                    mActiveFingers = Math.max(0, Math.min(5, pc - 1));
                    updateTelemetryBadge();
                    return true;
                } else if (act == MotionEvent.ACTION_UP) {
                    long now = ev.getEventTime();
                    long dur = now - precDownTime[0];
                    int pid0 = ev.getPointerId(0);
                    int slot0 = (pid0 == precTapIds[0]) ? 0 : ((pid0 == precTapIds[1]) ? 1 : 0);
                    float disp0 = (float) Math.hypot(ev.getX(0) - precDownX[slot0], ev.getY(0) - precDownY[slot0]);
                    if (disp0 > precMaxDisp[slot0]) precMaxDisp[slot0] = disp0;
                    int finalX = mapAnchoredCoord(ev.getX(0), precAnchor[0], unitsPerPxX);
                    int finalY = mapAnchoredCoord(ev.getY(0), precAnchor[1], unitsPerPxY);
                    precLastX[slot0] = finalX;
                    precLastY[slot0] = finalY;

                    if (padDragging[0]) {
                        padDragging[0] = false;
                        pad.setBackground(makeRounded(C_SURFACE_ALT, dp(14), padIdleStroke, padIdleBorder));
                        padHint.setText(idlePadText);
                        padHint.setTextColor(C_MUTED);
                        boolean quickDoubleTap = (precMaxPointers[0] == 1
                                && dur < TAP_MAX_DUR_MS
                                && precMaxDisp[0] < tapSlop1f
                                && mHeldMouseButtons == 0);
                        if (quickDoubleTap) {
                            // Tap 2 pressed Click #1 on ACTION_DOWN; cleanly finish Click #1 then emit Click #2 + lift
                            if (!mDemoMode && hidActive && mTouchStream != null) {
                                cIds[0] = precHeldId[0] & 0x0F;
                                cConfs[0] = true;
                                cXs[0] = finalX;
                                cYs[0] = finalY;
                                cTips[0] = true;
                                cPress[0] = 64;
                                mTouchStream.sendTouchFrameDelayed(0x00, 1,
                                        cIds, cTips, cConfs, cPress, cXs, cYs, now, true, 0);
                                cPress[0] = 220;
                                mTouchStream.sendTouchFrameDelayed(0x01, 1,
                                        cIds, cTips, cConfs, cPress, cXs, cYs, now + 26L, true, 26);
                                cTips[0] = false;
                                cPress[0] = 0;
                                mTouchStream.sendTouchFrameDelayed(0x00, 1,
                                        cIds, cTips, cConfs, cPress, cXs, cYs, now + 48L, true, 22);
                            }
                            if (hidActive || mDemoMode) flashLeftClick.run();
                        } else if (!mDemoMode && hidActive && mTouchStream != null) {
                            cIds[0] = precHeldId[0] & 0x0F;
                            cTips[0] = false;
                            cConfs[0] = true;
                            cPress[0] = 0;
                            cXs[0] = finalX;
                            cYs[0] = finalY;
                            mTouchStream.sendTouchFrame(mHeldMouseButtons, 1,
                                    cIds, cTips, cConfs, cPress, cXs, cYs, now, true);
                        }
                    } else if (precMaxPointers[0] == 1 && dur < TAP_MAX_DUR_MS
                            && precMaxDisp[0] < tapSlop1f && mHeldMouseButtons == 0) {
                        // Defer finger lift for TAP_DRAG_WINDOW_MS: commits 1-finger Clickpad Left Click
                        // before lifting (suppressing OS duplicate tap-to-click) or upgrades seamlessly to Drag!
                        precPendingTap[0] = true;
                        mUi.removeCallbacks(pendingPrecSingleClick);
                        mUi.postDelayed(pendingPrecSingleClick, TAP_DRAG_WINDOW_MS);
                    } else if (precMaxPointers[0] == 2 && dur < MULTI_TAP_MAX_DUR_MS
                            && precMaxDisp[0] < tapSlop2f && precMaxDisp[1] < tapSlop2f
                            && mHeldMouseButtons == 0) {
                        // Instant 2-finger Right Click (0ms delay):
                        // - Apple MT2: native 2-finger Clickpad press (btn=1) + 3-packet lift
                        // - Win PTP: Confidence=false cancels duplicate native 2F tap + Mouse TLC Right Click
                        if (!mDemoMode && hidActive && mTouchStream != null) {
                            int id0 = (precTapIds[0] >= 0 ? precTapIds[0] : pid0) & 0x0F;
                            int id1 = (precTapIds[1] >= 0 ? precTapIds[1] : ((id0 + 1) & 0x0F)) & 0x0F;
                            if (id1 == id0) id1 = (id0 + 1) & 0x0F;
                            cIds[0] = id0;
                            cIds[1] = id1;
                            cConfs[0] = isAppleMode;
                            cConfs[1] = isAppleMode;
                            cXs[0] = precLastX[0];
                            cYs[0] = precLastY[0];
                            cXs[1] = precLastX[1];
                            cYs[1] = precLastY[1];
                            cTips[0] = true;
                            cTips[1] = true;
                            cPress[0] = 220;
                            cPress[1] = 220;
                            mTouchStream.sendTouchFrameDelayed(0x02, 2,
                                    cIds, cTips, cConfs, cPress, cXs, cYs, now, true, 0);
                            cTips[0] = false;
                            cTips[1] = false;
                            cPress[0] = 0;
                            cPress[1] = 0;
                            mTouchStream.sendTouchFrameDelayed(0x00, 2,
                                    cIds, cTips, cConfs, cPress, cXs, cYs, now + 24L, true, 24);
                        }
                        if (hidActive || mDemoMode) flashSecondaryClick.run();
                    } else {
                        cIds[0] = pid0 & 0x0F;
                        cTips[0] = false;
                        cConfs[0] = true;
                        cPress[0] = 0;
                        cXs[0] = finalX;
                        cYs[0] = finalY;
                        if (!mDemoMode && hidActive && mTouchStream != null) {
                            mTouchStream.sendTouchFrame(mHeldMouseButtons, 1,
                                    cIds, cTips, cConfs, cPress, cXs, cYs, now, true);
                        }
                    }
                    mActiveFingers = 0;
                    updateTelemetryBadge();
                    return true;
                } else if (act == MotionEvent.ACTION_CANCEL) {
                    mUi.removeCallbacks(pendingPrecSingleClick);
                    precPendingTap[0] = false;
                    if (padDragging[0]) {
                        padDragging[0] = false;
                        pad.setBackground(makeRounded(C_SURFACE_ALT, dp(14), padIdleStroke, padIdleBorder));
                        padHint.setText(idlePadText);
                        padHint.setTextColor(C_MUTED);
                    }
                    mActiveFingers = 0;
                    if (!mDemoMode && hidActive && mTouchStream != null) {
                        mTouchStream.releaseAll();
                    }
                    updateTelemetryBadge();
                    return true;
                }
                return true;
            }

            // ===== Universal Mouse Unbuffered Path (port 22292) =====
            if (act == MotionEvent.ACTION_DOWN) {
                mActiveFingers = 1;
                lastXY[0] = ev.getX(0);
                lastXY[1] = ev.getY(0);
                accumXY[0] = 0f;
                accumXY[1] = 0f;
                accumScroll[0] = 0f;
                long now = ev.getEventTime();
                downTime[0] = now;
                lastMoveTime[0] = now;
                maxPointers[0] = 1;
                mouseDeadzoneBroken[0] = false;
                mouseTapIds[0] = ev.getPointerId(0);
                mouseTapIds[1] = -1;
                mouseTapIds[2] = -1;
                mouseDownX[0] = ev.getX(0);
                mouseDownY[0] = ev.getY(0);
                mouseMaxDisp[0] = 0f;
                mouseMaxDisp[1] = 0f;
                mouseMaxDisp[2] = 0f;

                // Tap-and-hold drag gesture (2nd touch while single tap is still pending)
                if (mousePendingTap[0] && mHeldMouseButtons == 0) {
                    mUi.removeCallbacks(pendingSingleClick);
                    mousePendingTap[0] = false;
                    padDragging[0] = true;
                    mouseDragStartedAt[0] = now;
                    try { pad.performHapticFeedback(HapticFeedbackConstants.CLOCK_TICK); } catch (Throwable ignored) {}
                    pad.setBackground(makeRounded(C_GREEN_BG, dp(14), dp(2), C_GREEN_GLOW));
                    padHint.setText(getString(R.string.input_dragging_hint));
                    padHint.setTextColor(C_GREEN);
                    if (!mDemoMode && hidActive && mTouchStream != null) {
                        mTouchStream.setButtons(mHeldMouseButtons | 0x01);
                    }
                }
                updateTelemetryBadge();
                return true;
            } else if (act == MotionEvent.ACTION_POINTER_DOWN) {
                long now = ev.getEventTime();
                int pc = ev.getPointerCount();
                mActiveFingers = Math.min(5, pc);
                maxPointers[0] = Math.max(maxPointers[0], pc);
                mouseDeadzoneBroken[0] = true;

                // Rescue accidental drag if user immediately drops 2nd finger to scroll
                if (padDragging[0] && (now - mouseDragStartedAt[0]) < 80L && mouseMaxDisp[0] < dp(8)) {
                    padDragging[0] = false;
                    pad.setBackground(makeRounded(C_SURFACE_ALT, dp(14), padIdleStroke, padIdleBorder));
                    padHint.setText(idlePadText);
                    padHint.setTextColor(C_MUTED);
                    if (!mDemoMode && hidActive && mTouchStream != null) {
                        mTouchStream.setButtons(mHeldMouseButtons);
                    }
                }

                int idx = ev.getActionIndex();
                if (idx >= 0 && idx < pc) {
                    int pid = ev.getPointerId(idx);
                    for (int s = 1; s < 3; s++) {
                        if (mouseTapIds[s] == -1) {
                            mouseTapIds[s] = pid;
                            mouseDownX[s] = ev.getX(idx);
                            mouseDownY[s] = ev.getY(idx);
                            mouseMaxDisp[s] = 0f;
                            break;
                        }
                    }
                }
                if (pc >= 2) {
                    lastXY[0] = (ev.getX(0) + ev.getX(1)) * 0.5f;
                    lastXY[1] = (ev.getY(0) + ev.getY(1)) * 0.5f;
                    lastMoveTime[0] = now;
                }
                updateTelemetryBadge();
                return true;
            } else if (act == MotionEvent.ACTION_POINTER_UP) {
                int pc = ev.getPointerCount();
                for (int p = 0; p < pc; p++) {
                    int pid = ev.getPointerId(p);
                    for (int s = 0; s < 3; s++) {
                        if (mouseTapIds[s] == pid) {
                            float d = (float) Math.hypot(ev.getX(p) - mouseDownX[s], ev.getY(p) - mouseDownY[s]);
                            if (d > mouseMaxDisp[s]) mouseMaxDisp[s] = d;
                            break;
                        }
                    }
                }
                mActiveFingers = Math.max(0, Math.min(5, pc - 1));
                int remainIdx = (ev.getActionIndex() == 0) ? 1 : 0;
                if (pc > remainIdx) {
                    lastXY[0] = ev.getX(remainIdx);
                    lastXY[1] = ev.getY(remainIdx);
                    lastMoveTime[0] = ev.getEventTime();
                }
                updateTelemetryBadge();
                return true;
            } else if (act == MotionEvent.ACTION_MOVE) {
                int pc = ev.getPointerCount();
                mActiveFingers = Math.min(5, pc);
                for (int p = 0; p < pc; p++) {
                    int pid = ev.getPointerId(p);
                    for (int s = 0; s < 3; s++) {
                        if (mouseTapIds[s] == pid) {
                            float d = (float) Math.hypot(ev.getX(p) - mouseDownX[s], ev.getY(p) - mouseDownY[s]);
                            if (d > mouseMaxDisp[s]) mouseMaxDisp[s] = d;
                            break;
                        }
                    }
                }

                if (pc >= 2 && !padDragging[0]) {
                    float midX = (ev.getX(0) + ev.getX(1)) * 0.5f;
                    float midY = (ev.getY(0) + ev.getY(1)) * 0.5f;
                    float dy = midY - lastXY[1];
                    lastXY[0] = midX;
                    lastXY[1] = midY;
                    lastMoveTime[0] = ev.getEventTime();
                    accumScroll[0] += dy / (density * 11f);
                    int steps = (int) accumScroll[0];
                    if (steps != 0) {
                        accumScroll[0] -= steps;
                        if (!mDemoMode && hidActive && mTouchStream != null) {
                            mTouchStream.addWheel(steps, mHeldMouseButtons);
                        }
                    }
                    return true;
                }

                // Suppress tiny landing jitter during initial 75ms of a 1-finger tap
                if (pc == 1 && !padDragging[0] && !mouseDeadzoneBroken[0] && mHeldMouseButtons == 0) {
                    if ((ev.getEventTime() - downTime[0]) < TAP_DEADZONE_MS && mouseMaxDisp[0] < tapDeadzone1f) {
                        lastXY[0] = ev.getX(0);
                        lastXY[1] = ev.getY(0);
                        lastMoveTime[0] = ev.getEventTime();
                        return true;
                    }
                    mouseDeadzoneBroken[0] = true;
                }

                // Process EVERY historical sample + current sample with MacBook nonlinear acceleration
                int hist = ev.getHistorySize();
                for (int hi = 0; hi <= hist; hi++) {
                    float sx = (hi < hist) ? ev.getHistoricalX(hi) : ev.getX();
                    float sy = (hi < hist) ? ev.getHistoricalY(hi) : ev.getY();
                    long tMs = (hi < hist) ? ev.getHistoricalEventTime(hi) : ev.getEventTime();

                    float rawDx = sx - lastXY[0];
                    float rawDy = sy - lastXY[1];
                    lastXY[0] = sx;
                    lastXY[1] = sy;
                    long dt = tMs - lastMoveTime[0];
                    lastMoveTime[0] = tMs;
                    if (dt < 2L) dt = 2L;
                    if (dt > 40L) dt = 40L;

                    float dxDp = rawDx / density;
                    float dyDp = rawDy / density;
                    float distDp = (float) Math.hypot(dxDp, dyDp);

                    float speedDpPerMs = distDp / (float) dt;
                    float gain = 1.45f + Math.min(3.0f, 1.25f * (float) Math.pow(speedDpPerMs, 0.85));
                    accumXY[0] += dxDp * gain;
                    accumXY[1] += dyDp * gain;

                    int ix = (int) accumXY[0];
                    int iy = (int) accumXY[1];
                    if (ix != 0 || iy != 0) {
                        accumXY[0] -= ix;
                        accumXY[1] -= iy;
                        int btnMask = mHeldMouseButtons | (padDragging[0] ? 0x01 : 0);
                        if (!mDemoMode && hidActive && mTouchStream != null) {
                            mTouchStream.addMove(ix, iy, btnMask);
                        }
                    }
                }
                return true;
            } else if (act == MotionEvent.ACTION_UP || act == MotionEvent.ACTION_CANCEL) {
                mActiveFingers = 0;
                int ix = Math.round(accumXY[0]);
                int iy = Math.round(accumXY[1]);
                long now = ev.getEventTime();
                long dur = now - downTime[0];
                int pid0 = ev.getPointerId(0);
                for (int s = 0; s < 3; s++) {
                    if (mouseTapIds[s] == pid0) {
                        float d = (float) Math.hypot(ev.getX(0) - mouseDownX[s], ev.getY(0) - mouseDownY[s]);
                        if (d > mouseMaxDisp[s]) mouseMaxDisp[s] = d;
                        break;
                    }
                }
                float maxMultiDisp = Math.max(mouseMaxDisp[0], Math.max(mouseMaxDisp[1], mouseMaxDisp[2]));

                if (padDragging[0]) {
                    padDragging[0] = false;
                    pad.setBackground(makeRounded(C_SURFACE_ALT, dp(14), padIdleStroke, padIdleBorder));
                    padHint.setText(idlePadText);
                    padHint.setTextColor(C_MUTED);
                    boolean quickDoubleTap = (act == MotionEvent.ACTION_UP
                            && maxPointers[0] == 1 && dur < TAP_MAX_DUR_MS
                            && mouseMaxDisp[0] < tapSlop1f && mHeldMouseButtons == 0);
                    if (!mDemoMode && hidActive && mTouchStream != null) {
                        if (ix != 0 || iy != 0) {
                            mTouchStream.addMove(ix, iy, mHeldMouseButtons | 0x01);
                        }
                        mTouchStream.setButtons(mHeldMouseButtons);
                        if (quickDoubleTap) {
                            mTouchStream.click(0x01);
                        }
                    }
                    if (quickDoubleTap && (hidActive || mDemoMode)) {
                        flashLeftClick.run();
                    }
                } else if (act == MotionEvent.ACTION_UP && mHeldMouseButtons == 0
                        && maxPointers[0] == 1 && dur < TAP_MAX_DUR_MS && mouseMaxDisp[0] < tapSlop1f) {
                    mousePendingTap[0] = true;
                    mUi.removeCallbacks(pendingSingleClick);
                    mUi.postDelayed(pendingSingleClick, TAP_DRAG_WINDOW_MS);
                } else if (act == MotionEvent.ACTION_UP && mHeldMouseButtons == 0
                        && maxPointers[0] == 2 && dur < MULTI_TAP_MAX_DUR_MS && maxMultiDisp < tapSlop2f) {
                    if (!mDemoMode && hidActive && mTouchStream != null) {
                        mTouchStream.click(0x02);
                    }
                    if (hidActive || mDemoMode) flashSecondaryClick.run();
                } else if (act == MotionEvent.ACTION_UP && mHeldMouseButtons == 0
                        && maxPointers[0] >= 3 && dur < MULTI_TAP_MAX_DUR_MS && maxMultiDisp < tapSlop2f) {
                    if (!mDemoMode && hidActive && mTouchStream != null) {
                        mTouchStream.click(0x04);
                    }
                    if (hidActive || mDemoMode) flashSecondaryClick.run();
                } else if (act == MotionEvent.ACTION_CANCEL) {
                    mUi.removeCallbacks(pendingSingleClick);
                    mousePendingTap[0] = false;
                } else if ((ix != 0 || iy != 0) && !mDemoMode && hidActive && mTouchStream != null) {
                    mTouchStream.addMove(ix, iy, mHeldMouseButtons);
                }
                updateTelemetryBadge();
                return true;
            }
            return true;
        });
        padCard.addView(pad);

        // Holdable Left / Right / Scroll Up / Scroll Down buttons
        LinearLayout mRow = new LinearLayout(this);
        mRow.setOrientation(LinearLayout.HORIZONTAL);
        mRow.setMotionEventSplittingEnabled(true);
        LinearLayout.LayoutParams mlp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        mlp.topMargin = dp(8);
        mRow.setLayoutParams(mlp);

        TextView btnLeft = makeKeyBtn(getString(R.string.input_btn_left));
        LinearLayout.LayoutParams lLp = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1.25f);
        lLp.rightMargin = dp(6);
        btnLeft.setLayoutParams(lLp);
        attachHoldMouseButton(btnLeft, 0x01);
        mRow.addView(btnLeft);

        TextView btnRight = makeKeyBtn(getString(R.string.input_btn_right));
        LinearLayout.LayoutParams rLp = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
        rLp.rightMargin = dp(6);
        btnRight.setLayoutParams(rLp);
        attachHoldMouseButton(btnRight, 0x02);
        mRow.addView(btnRight);

        TextView btnWUp = makeKeyBtn(getString(R.string.input_btn_wup));
        LinearLayout.LayoutParams uLp = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 0.9f);
        uLp.rightMargin = dp(6);
        btnWUp.setLayoutParams(uLp);
        btnWUp.setOnClickListener(v -> {
            if (!mDemoMode && mTouchStream != null) mTouchStream.addWheel(3, mHeldMouseButtons);
        });
        mRow.addView(btnWUp);

        TextView btnWDn = makeKeyBtn(getString(R.string.input_btn_wdn));
        btnWDn.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 0.9f));
        btnWDn.setOnClickListener(v -> {
            if (!mDemoMode && mTouchStream != null) mTouchStream.addWheel(-3, mHeldMouseButtons);
        });
        mRow.addView(btnWDn);

        padCard.addView(mRow);
        mContentHost.addView(padCard);

        // 3. Complete Keyboard Card: 2-tab strip (F1-F12 default / Nav & Shortcuts) + Sticky Modifiers + Input
        LinearLayout kbdCard = makeCard(dp(12), dp(12));

        // Keyboard section 2-tab toggle
        LinearLayout secBar = new LinearLayout(this);
        secBar.setOrientation(LinearLayout.HORIZONTAL);
        secBar.setBackground(makeRounded(C_SURFACE_ALT, dp(10), dp(1), C_BORDER));
        secBar.setPadding(dp(3), dp(3), dp(3), dp(3));

        final TextView secFn = new TextView(this);
        secFn.setText(getString(R.string.input_kbd_section_fn));
        secFn.setGravity(Gravity.CENTER);
        secFn.setPadding(0, dp(7), 0, dp(7));
        secFn.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12.5f);
        secFn.setTypeface(Typeface.DEFAULT_BOLD);
        secFn.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));

        final TextView secNav = new TextView(this);
        secNav.setText(getString(R.string.input_kbd_section_nav));
        secNav.setGravity(Gravity.CENTER);
        secNav.setPadding(0, dp(7), 0, dp(7));
        secNav.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12.5f);
        secNav.setTypeface(Typeface.DEFAULT_BOLD);
        secNav.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));

        secBar.addView(secFn);
        secBar.addView(secNav);
        kbdCard.addView(secBar);

        // Sticky Modifier Bar: Ctrl · Alt · Shift · Win/⌘
        LinearLayout modRow = new LinearLayout(this);
        modRow.setOrientation(LinearLayout.HORIZONTAL);
        LinearLayout.LayoutParams modLp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        modLp.topMargin = dp(8);
        modRow.setLayoutParams(modLp);

        for (int i = 0; i < MOD_KEYS.length; i++) {
            final int idx = i;
            TextView mv = new TextView(this);
            mv.setText(MOD_LABELS[i]);
            mv.setGravity(Gravity.CENTER);
            mv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
            mv.setTypeface(Typeface.DEFAULT_BOLD);
            mv.setPadding(dp(4), dp(8), dp(4), dp(8));
            LinearLayout.LayoutParams mlpBtn = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
            if (i + 1 < MOD_KEYS.length) mlpBtn.rightMargin = dp(6);
            mv.setLayoutParams(mlpBtn);
            mv.setOnClickListener(v -> {
                mStickyMods[idx] = !mStickyMods[idx];
                refreshStickyModStyles();
            });
            mv.setOnLongClickListener(v -> {
                // Long-press sends bare modifier key (e.g. Win/⌘ alone) without arming sticky state
                mStickyMods[idx] = false;
                refreshStickyModStyles();
                sendKeyQuiet(MOD_KEYS[idx], null);
                return true;
            });
            mStickyModViews[i] = mv;
            modRow.addView(mv);
        }
        refreshStickyModStyles();
        kbdCard.addView(modRow);

        // Dynamic Key Grid Container (F1-F12 vs Nav & Shortcuts)
        final LinearLayout keyGridHost = new LinearLayout(this);
        keyGridHost.setOrientation(LinearLayout.VERTICAL);
        LinearLayout.LayoutParams kglp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        kglp.topMargin = dp(8);
        keyGridHost.setLayoutParams(kglp);
        kbdCard.addView(keyGridHost);

        final Runnable refreshKbdSection = () -> {
            boolean fnSel = (mKbdSection == 0);
            secFn.setTextColor(fnSel ? C_WHITE : C_MUTED);
            secFn.setBackground(fnSel ? makeRounded(C_CYAN, dp(8), 0, 0) : null);
            secNav.setTextColor(!fnSel ? C_WHITE : C_MUTED);
            secNav.setBackground(!fnSel ? makeRounded(C_CYAN, dp(8), 0, 0) : null);

            keyGridHost.removeAllViews();
            if (fnSel) {
                // Default view: Huge, crisp 2x6 grid of ALL 12 function keys F1..F12
                String[][][] fnRows = new String[][][]{
                        {{"F1", "f1"}, {"F2", "f2"}, {"F3", "f3"}, {"F4", "f4"}, {"F5", "f5"}, {"F6", "f6"}},
                        {{"F7", "f7"}, {"F8", "f8"}, {"F9", "f9"}, {"F10", "f10"}, {"F11", "f11"}, {"F12", "f12"}}
                };
                addKeyRows(keyGridHost, fnRows, dp(12), 13f);
            } else {
                // Nav & Shortcuts: Esc Tab Del Ins Home End / PgUp PgDn PrtSc Bksp Enter / ← ↑ ↓ → CAD
                String[][][] navRows = new String[][][]{
                        {{"Esc", "esc"}, {"Tab", "tab"}, {"Del", "del"}, {"Ins", "ins"}, {"Home", "home"}, {"End", "end"}},
                        {{"PgUp", "pgup"}, {"PgDn", "pgdn"}, {"PrtSc", "prtsc"}, {"Bksp", "bksp"}, {"Enter", "enter"}},
                        {{"←", "left"}, {"↑", "up"}, {"↓", "down"}, {"→", "right"}, {"CAD", "ctrl+alt+del"}}
                };
                addKeyRows(keyGridHost, navRows, dp(10), 12f);
            }
        };

        secFn.setOnClickListener(v -> {
            mKbdSection = 0;
            refreshKbdSection.run();
        });
        secNav.setOnClickListener(v -> {
            mKbdSection = 1;
            refreshKbdSection.run();
        });
        refreshKbdSection.run();

        // 1-row text input + Send button
        LinearLayout inputRow = new LinearLayout(this);
        inputRow.setOrientation(LinearLayout.HORIZONTAL);
        inputRow.setGravity(Gravity.CENTER_VERTICAL);
        LinearLayout.LayoutParams irlp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        irlp.topMargin = dp(10);
        inputRow.setLayoutParams(irlp);

        EditText textIn = new EditText(this);
        textIn.setHint(getString(R.string.input_text_hint));
        textIn.setHintTextColor(C_MUTED);
        textIn.setTextColor(C_TEXT);
        textIn.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13);
        textIn.setSingleLine(true);
        textIn.setBackground(makeRounded(C_BG, dp(9), dp(1), C_BORDER_STRONG));
        textIn.setPadding(dp(11), dp(9), dp(11), dp(9));
        LinearLayout.LayoutParams tilp = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
        tilp.rightMargin = dp(8);
        textIn.setLayoutParams(tilp);
        inputRow.addView(textIn);

        TextView btnSend = makeActionBtn(getString(R.string.action_send), C_CYAN, C_WHITE, C_CYAN);
        btnSend.setPadding(dp(14), dp(9), dp(14), dp(9));
        btnSend.setOnClickListener(v -> {
            String s = textIn.getText().toString();
            sendTypeQuiet(s + "\n");
            textIn.setText("");
        });
        btnSend.setOnLongClickListener(v -> {
            String s = textIn.getText().toString();
            if (!s.isEmpty()) sendTypeQuiet(s);
            return true;
        });
        inputRow.addView(btnSend);
        kbdCard.addView(inputRow);

        mContentHost.addView(kbdCard);
    }

    private void updateTelemetryBadge() {
        if (mHzBadge == null) return;
        int hz;
        int fingers;
        boolean glowing;
        if (mDemoMode) {
            hz = 240;
            fingers = 2;
            glowing = true;
        } else {
            hz = mTouchStream != null ? mTouchStream.getMeasuredHz() : 0;
            fingers = mActiveFingers;
            glowing = fingers > 0 || hz > 0;
        }
        mHzBadge.setText((glowing ? "● " : "") + getString(R.string.input_hz_badge, hz, fingers));
        if (glowing) {
            mHzBadge.setTextColor(C_GREEN);
            mHzBadge.setBackground(makeRounded(C_SURFACE, dp(12), dp(1), C_GREEN_GLOW));
        } else {
            mHzBadge.setTextColor(C_MUTED);
            mHzBadge.setBackground(makeRounded(C_SURFACE, dp(12), dp(1), C_BORDER_STRONG));
        }
    }

    private void addKeyRows(LinearLayout host, String[][][] rows, int padV, float textSp) {
        for (int rIdx = 0; rIdx < rows.length; rIdx++) {
            String[][] rowDef = rows[rIdx];
            LinearLayout kr = new LinearLayout(this);
            kr.setOrientation(LinearLayout.HORIZONTAL);
            if (rIdx > 0) {
                LinearLayout.LayoutParams klp = new LinearLayout.LayoutParams(
                        ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
                klp.topMargin = dp(6);
                kr.setLayoutParams(klp);
            }
            for (int i = 0; i < rowDef.length; i++) {
                final String label = rowDef[i][0];
                final String kCode = rowDef[i][1];
                boolean isCad = "ctrl+alt+del".equals(kCode);
                TextView kb = new TextView(this);
                kb.setText(label);
                kb.setGravity(Gravity.CENTER);
                kb.setTextColor(isCad ? C_RED : C_TEXT);
                kb.setTextSize(TypedValue.COMPLEX_UNIT_SP, textSp);
                kb.setTypeface(Typeface.DEFAULT_BOLD);
                kb.setPadding(dp(2), padV, dp(2), padV);
                kb.setBackground(makeRounded(
                        isCad ? C_RED_BG : C_SURFACE_ALT, dp(9), dp(1),
                        isCad ? C_RED_BORDER : C_BORDER_STRONG));
                LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
                if (i + 1 < rowDef.length) lp.rightMargin = dp(5);
                kb.setLayoutParams(lp);
                kb.setOnClickListener(v -> onKeyboardKeyPressed(kCode));
                kr.addView(kb);
            }
            host.addView(kr);
        }
    }

    private void refreshStickyModStyles() {
        for (int i = 0; i < mStickyModViews.length; i++) {
            TextView tv = mStickyModViews[i];
            if (tv == null) continue;
            boolean on = mStickyMods[i];
            tv.setTextColor(on ? C_WHITE : C_MUTED);
            tv.setBackground(makeRounded(
                    on ? C_CYAN : C_SURFACE_ALT, dp(9), dp(1),
                    on ? C_CYAN : C_BORDER_STRONG));
        }
    }

    private void onKeyboardKeyPressed(String keyCode) {
        List<String> activeMods = null;
        for (int i = 0; i < mStickyMods.length; i++) {
            if (mStickyMods[i]) {
                if (activeMods == null) activeMods = new ArrayList<>();
                activeMods.add(MOD_KEYS[i]);
                mStickyMods[i] = false;
            }
        }
        if (activeMods != null) {
            refreshStickyModStyles();
        }
        sendKeyQuiet(keyCode, activeMods);
    }

    private void attachHoldMouseButton(TextView btn, int mask) {
        btn.setOnTouchListener((v, ev) -> {
            int act = ev.getActionMasked();
            if (act == MotionEvent.ACTION_DOWN) {
                v.getParent().requestDisallowInterceptTouchEvent(true);
                cancelActivePadInteraction();
                try { btn.performHapticFeedback(HapticFeedbackConstants.CLOCK_TICK); } catch (Throwable ignored) {}
                mHeldMouseButtons |= mask;
                btn.setBackground(makeRounded(C_CYAN, dp(9), dp(1), C_CYAN));
                btn.setTextColor(C_WHITE);
                if (!mDemoMode && mTouchStream != null) {
                    mTouchStream.setButtons(mHeldMouseButtons);
                }
                return true;
            } else if (act == MotionEvent.ACTION_UP || act == MotionEvent.ACTION_CANCEL) {
                mHeldMouseButtons &= ~mask;
                btn.setBackground(makeRounded(C_SURFACE_ALT, dp(9), dp(1), C_BORDER_STRONG));
                btn.setTextColor(C_TEXT);
                if (!mDemoMode && mTouchStream != null) {
                    mTouchStream.setButtons(mHeldMouseButtons);
                }
                return true;
            }
            return true;
        });
    }

    private void sendKeyQuiet(String keyCombo, List<String> mods) {
        if (mDemoMode) return;
        mHidExec.execute(() -> {
            DaemonClient.ApiResult r = mClient.sendHidKey(keyCombo, mods, 0);
            if (!r.ok && r.error != null) {
                mUi.post(() -> toast(getString(R.string.toast_failed, r.error)));
            }
        });
    }

    private void sendTypeQuiet(String text) {
        if (mDemoMode) {
            toast(getString(R.string.toast_sent));
            return;
        }
        mHidExec.execute(() -> {
            DaemonClient.ApiResult r = mClient.sendHidType(text);
            mUi.post(() -> {
                if (!r.ok && r.error != null) toast(getString(R.string.toast_failed, r.error));
                else toast(getString(R.string.toast_sent));
            });
        });
    }

    private static int mapAnchoredCoord(float val, float anchor, float unitsPerPx) {
        int n = 2048 + Math.round((val - anchor) * unitsPerPx);
        if (n < 0) return 0;
        if (n > 4095) return 4095;
        return n;
    }

    private static int mapPressure(float pressure, boolean tipDown) {
        if (!tipDown) return 0;
        float p = (pressure > 0.01f) ? pressure : 0.5f;
        int v = Math.round(p * 255f);
        if (v < 32) return 32;
        if (v > 255) return 255;
        return v;
    }

    // ---------- Tab 2: System (USB Modes + Battery + Language Switcher + Collapsible Diagnostics) ----------

    private void renderSystemTab() {
        String activeMode = mLastStatus.optString("active_mode", "charging");
        String netMode = mLastStatus.optString("net_mode", "none");
        boolean adbActive = mLastStatus.optBoolean("adb_active", false);
        boolean mtpActive = mLastStatus.optBoolean("mtp_active", false);
        String rndisIp = mLastStatus.optString("rndis_ip", "");
        String ncmIp = mLastStatus.optString("ncm_ip", "");

        // 1. Multi-Mode USB Combiner Card (NCM / RNDIS / ADB / MTP stack freely on top of Ventoy & Virtual Drives!)
        LinearLayout modeCard = makeCard(dp(14), dp(12));
        modeCard.addView(makeSectionTitle(getString(R.string.sys_usb_modes)));

        TextView comboSub = new TextView(this);
        comboSub.setText(getString(R.string.sys_combo_desc));
        comboSub.setTextColor(C_MUTED);
        comboSub.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
        comboSub.setPadding(0, dp(3), 0, dp(2));
        modeCard.addView(comboSub);

        LinearLayout row1 = new LinearLayout(this);
        row1.setOrientation(LinearLayout.HORIZONTAL);
        LinearLayout.LayoutParams r1lp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        r1lp.topMargin = dp(8);
        row1.setLayoutParams(r1lp);
        addCompositeToggleChip(row1, getString(R.string.sys_mode_ncm), "ncm".equals(netMode), C_GREEN, true,
                () -> onNetModeChipTapped("ncm"));
        addCompositeToggleChip(row1, getString(R.string.sys_mode_rndis), "rndis".equals(netMode), C_CYAN, true,
                () -> onNetModeChipTapped("rndis"));
        addCompositeToggleChip(row1, getString(R.string.sys_mode_adb), adbActive, C_INDIGO, false,
                this::onAdbChipTapped);
        modeCard.addView(row1);

        LinearLayout row2 = new LinearLayout(this);
        row2.setOrientation(LinearLayout.HORIZONTAL);
        LinearLayout.LayoutParams r2lp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        r2lp.topMargin = dp(8);
        row2.setLayoutParams(r2lp);
        addCompositeToggleChip(row2, getString(R.string.sys_mode_mtp), mtpActive, C_INDIGO, true,
                this::onMtpChipTapped);
        addModeChip(row2, "ptp", getString(R.string.sys_mode_ptp), "ptp".equals(activeMode), C_INDIGO, true);
        addModeChip(row2, "charging", getString(R.string.sys_mode_charging), "charging".equals(activeMode), C_AMBER, false);
        modeCard.addView(row2);

        if ("rndis".equals(netMode) && !rndisIp.isEmpty()) {
            TextView ipTv = new TextView(this);
            ipTv.setText("rndis0: " + rndisIp);
            ipTv.setTextColor(C_CYAN);
            ipTv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
            ipTv.setTypeface(Typeface.MONOSPACE, Typeface.BOLD);
            ipTv.setPadding(0, dp(8), 0, 0);
            modeCard.addView(ipTv);
        } else if ("ncm".equals(netMode) && !ncmIp.isEmpty()) {
            TextView ipTv = new TextView(this);
            ipTv.setText("ncm0: " + ncmIp);
            ipTv.setTextColor(C_GREEN);
            ipTv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
            ipTv.setTypeface(Typeface.MONOSPACE, Typeface.BOLD);
            ipTv.setPadding(0, dp(8), 0, 0);
            modeCard.addView(ipTv);
        }
        mContentHost.addView(modeCard);

        // 1b. Manual USB-C Role Switcher Card (Auto / Guest / Host + Power Sink / Source)
        String rawDataRole = mLastStatus.optString("data_role", "");
        String rawPowerRole = mLastStatus.optString("power_role", "");
        String manualRole = mLastStatus.optString("typec_manual_role", "auto");
        boolean partnerConn = mLastStatus.optBoolean("typec_partner_connected", false)
                || mLastStatus.optBoolean("vbus_online", false)
                || "CONFIGURED".equalsIgnoreCase(mLastStatus.optString("kernel_state", ""));
        boolean liveIsHost = partnerConn && (rawDataRole.contains("[host]") || "host".equals(rawDataRole));
        boolean liveIsGuest = partnerConn && (rawDataRole.contains("[device]") || "device".equals(rawDataRole));
        boolean liveIsSource = partnerConn && (rawPowerRole.contains("[source]") || "source".equals(rawPowerRole));
        boolean liveIsSink = partnerConn && (rawPowerRole.contains("[sink]") || "sink".equals(rawPowerRole));

        LinearLayout roleCard = makeCard(dp(14), dp(12));
        LinearLayout roleHdr = new LinearLayout(this);
        roleHdr.setOrientation(LinearLayout.HORIZONTAL);
        roleHdr.setGravity(Gravity.CENTER_VERTICAL);

        TextView roleTitle = makeSectionTitle(getString(R.string.sys_role_title));
        roleTitle.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
        roleHdr.addView(roleTitle);

        String roleLiveTxt = liveIsHost ? getString(R.string.sys_role_live_host)
                : (liveIsGuest ? getString(R.string.sys_role_live_guest) : getString(R.string.sys_role_live_unknown));
        String pwrLiveTxt = liveIsSource ? getString(R.string.sys_power_live_source)
                : (liveIsSink ? getString(R.string.sys_power_live_sink) : "");
        String liveBadgeStr = pwrLiveTxt.isEmpty() ? roleLiveTxt : (roleLiveTxt + " · " + pwrLiveTxt);
        int liveBadgeCol = liveIsHost ? C_AMBER : (liveIsGuest ? C_GREEN : C_MUTED);
        int liveBadgeBg = liveIsHost ? C_AMBER_BG : (liveIsGuest ? C_GREEN_BG : C_SURFACE_ALT);
        int liveBadgeBdr = liveIsHost ? C_AMBER_BORDER : (liveIsGuest ? C_GREEN_BORDER : C_BORDER);

        TextView roleBadge = new TextView(this);
        roleBadge.setText("● " + liveBadgeStr);
        roleBadge.setTextColor(liveBadgeCol);
        roleBadge.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11f);
        roleBadge.setTypeface(Typeface.DEFAULT_BOLD);
        roleBadge.setPadding(dp(8), dp(3), dp(8), dp(3));
        roleBadge.setBackground(makeRounded(liveBadgeBg, dp(99), dp(1), liveBadgeBdr));
        roleHdr.addView(roleBadge);
        roleCard.addView(roleHdr);

        TextView roleSub = new TextView(this);
        roleSub.setText(getString(R.string.sys_role_desc));
        roleSub.setTextColor(C_MUTED);
        roleSub.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
        roleSub.setPadding(0, dp(3), 0, dp(2));
        roleCard.addView(roleSub);

        LinearLayout roleRow1 = new LinearLayout(this);
        roleRow1.setOrientation(LinearLayout.HORIZONTAL);
        LinearLayout.LayoutParams rr1lp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        rr1lp.topMargin = dp(8);
        roleRow1.setLayoutParams(rr1lp);
        addCompositeToggleChip(roleRow1, getString(R.string.sys_role_auto), "auto".equals(manualRole), C_INDIGO, true,
                () -> onUsbRoleChipTapped("auto"));
        addCompositeToggleChip(roleRow1, getString(R.string.sys_role_guest), "device".equals(manualRole), C_GREEN, true,
                () -> onUsbRoleChipTapped("device"));
        addCompositeToggleChip(roleRow1, getString(R.string.sys_role_host), "host".equals(manualRole), C_AMBER, false,
                () -> onUsbRoleChipTapped("host"));
        roleCard.addView(roleRow1);

        LinearLayout roleRow2 = new LinearLayout(this);
        roleRow2.setOrientation(LinearLayout.HORIZONTAL);
        LinearLayout.LayoutParams rr2lp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        rr2lp.topMargin = dp(8);
        roleRow2.setLayoutParams(rr2lp);
        addCompositeToggleChip(roleRow2, getString(R.string.sys_power_sink), liveIsSink, C_CYAN, true,
                () -> onUsbPowerRoleChipTapped("sink"));
        addCompositeToggleChip(roleRow2, getString(R.string.sys_power_source), liveIsSource, C_AMBER, false,
                () -> onUsbPowerRoleChipTapped("source"));
        roleCard.addView(roleRow2);

        mContentHost.addView(roleCard);

        // 2. Battery Protection Switch
        boolean chgSusp = mLastStatus.optBoolean("charge_suspended", false);
        String batPct = mLastStatus.optString("battery_pct", "--");
        String batSt = mLastStatus.optString("battery_status", "");

        LinearLayout pwrCard = makeCard(dp(14), dp(12));
        LinearLayout swRow = new LinearLayout(this);
        swRow.setOrientation(LinearLayout.HORIZONTAL);
        swRow.setGravity(Gravity.CENTER_VERTICAL);

        LinearLayout swCol = new LinearLayout(this);
        swCol.setOrientation(LinearLayout.VERTICAL);
        swCol.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));

        TextView swT1 = new TextView(this);
        swT1.setText(getString(R.string.sys_charge_title));
        swT1.setTextColor(C_TEXT);
        swT1.setTextSize(TypedValue.COMPLEX_UNIT_SP, 14);
        swT1.setTypeface(Typeface.DEFAULT_BOLD);
        swCol.addView(swT1);

        TextView swT2 = new TextView(this);
        swT2.setText(getString(R.string.sys_charge_desc, batPct, batSt));
        swT2.setTextColor(C_MUTED);
        swT2.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
        swT2.setPadding(0, dp(2), 0, 0);
        swCol.addView(swT2);
        swRow.addView(swCol);

        Switch sw = new Switch(this);
        sw.setChecked(chgSusp);
        sw.setOnCheckedChangeListener((buttonView, isChecked) -> {
            if (!buttonView.isPressed()) return;
            if (mDemoMode) {
                try {
                    mLastStatus.put("charge_suspended", isChecked);
                    updateStatusPill();
                } catch (Exception ignored) {}
                return;
            }
            runAction(getString(R.string.toast_switching), () -> mClient.setChargeSuspended(isChecked));
        });
        swRow.addView(sw);
        pwrCard.addView(swRow);
        mContentHost.addView(pwrCard);

        // 3. In-App Language Switcher Card
        LinearLayout langCard = makeCard(dp(14), dp(12));
        langCard.addView(makeSectionTitle(getString(R.string.sys_language_title)));

        TextView langDesc = new TextView(this);
        langDesc.setText(getString(R.string.sys_language_desc));
        langDesc.setTextColor(C_MUTED);
        langDesc.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
        langDesc.setPadding(0, dp(2), 0, dp(10));
        langCard.addView(langDesc);

        String savedLang = mDemoMode && sDemoLangOverride != null
                ? sDemoLangOverride
                : getSharedPreferences(PREFS_NAME, MODE_PRIVATE).getString(PREF_LANG, "");

        String[][] langRow1 = new String[][]{
                {"", getString(R.string.lang_system)},
                {"en", "English"},
                {"zh-CN", "简体中文"}
        };
        String[][] langRow2 = new String[][]{
                {"zh-TW", "繁體中文"},
                {"ja", "日本語"},
                {"ko", "한국어"}
        };

        addLangRow(langCard, langRow1, savedLang, false);
        addLangRow(langCard, langRow2, savedLang, true);
        mContentHost.addView(langCard);

        // 4. Collapsible Hardware Diagnostics & Logs Accordion (collapsed by default)
        LinearLayout diagCard = makeCard(dp(14), dp(12));
        LinearLayout dHdr = new LinearLayout(this);
        dHdr.setOrientation(LinearLayout.HORIZONTAL);
        dHdr.setGravity(Gravity.CENTER_VERTICAL);

        TextView dTitle = makeSectionTitle(getString(R.string.sys_diag_title));
        dTitle.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
        dHdr.addView(dTitle);

        TextView dArrow = new TextView(this);
        dArrow.setText(getString(mDiagExpanded ? R.string.action_collapse : R.string.action_expand));
        dArrow.setTextColor(C_MUTED);
        dArrow.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
        dHdr.addView(dArrow);

        dHdr.setOnClickListener(v -> {
            mDiagExpanded = !mDiagExpanded;
            if (mDiagExpanded && mLastLogs.isEmpty() && !mDemoMode) fetchLogsAsync();
            renderCurrentTab();
        });
        diagCard.addView(dHdr);

        if (mDiagExpanded) {
            View div = new View(this);
            div.setBackgroundColor(C_BORDER);
            LinearLayout.LayoutParams dlp = new LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, dp(1));
            dlp.setMargins(0, dp(10), 0, dp(8));
            div.setLayoutParams(dlp);
            diagCard.addView(div);

            String ver = mLastStatus.optString("version", DaemonBootstrapper.EXPECTED_VERSION);
            String[][] rows = new String[][]{
                    {getString(R.string.diag_runtime), getString(R.string.diag_standalone_mode, ver)},
                    {getString(R.string.diag_engine), mLastStatus.optString("storage_engine", "none")},
                    {getString(R.string.diag_udc), mLastStatus.optString("udc", "-") + " · " + mLastStatus.optString("kernel_state", "")},
                    {getString(R.string.diag_vid_pid), mLastStatus.optString("vid", "") + ":" + mLastStatus.optString("pid", "") + " (" + mLastStatus.optString("speed", "") + ")"},
                    {getString(R.string.diag_configfs), String.valueOf(mLastStatus.optJSONArray("configfs_links"))},
                    {getString(R.string.diag_os_desc), "use=" + mLastStatus.optString("os_desc_use", "") + " b.1=" + mLastStatus.optBoolean("os_desc_linked", false)},
                    {getString(R.string.diag_hal), mLastStatus.optString("hal_state", "")},
                    {getString(R.string.diag_typec), mLastStatus.optString("data_role", "") + " / " + mLastStatus.optString("power_role", "")},
                    {getString(R.string.diag_pids), "daemon=" + mLastStatus.optInt("daemon_pid", -1) + " · sys=" + mLastStatus.optInt("system_server_pid", -1)},
            };
            for (String[] kv : rows) {
                LinearLayout r = new LinearLayout(this);
                r.setOrientation(LinearLayout.HORIZONTAL);
                r.setPadding(0, dp(3), 0, dp(3));
                TextView k = new TextView(this);
                k.setText(kv[0]);
                k.setTextColor(C_MUTED);
                k.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
                k.setLayoutParams(new LinearLayout.LayoutParams(dp(96), ViewGroup.LayoutParams.WRAP_CONTENT));
                r.addView(k);
                TextView v = new TextView(this);
                v.setText(kv[1]);
                v.setTextColor(C_TEXT);
                v.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
                v.setTypeface(Typeface.MONOSPACE);
                v.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
                r.addView(v);
                diagCard.addView(r);
            }

            // Utility actions: Heal · Popup · Restart · Copy
            LinearLayout utilRow = new LinearLayout(this);
            utilRow.setOrientation(LinearLayout.HORIZONTAL);
            LinearLayout.LayoutParams ulp = new LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
            ulp.topMargin = dp(10);
            utilRow.setLayoutParams(ulp);

            TextView bHeal = makeActionBtn(getString(R.string.action_heal), C_GREEN_BG, C_GREEN, C_GREEN_BORDER);
            bHeal.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
            LinearLayout.LayoutParams u1 = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
            u1.rightMargin = dp(5);
            bHeal.setLayoutParams(u1);
            bHeal.setOnClickListener(v -> runAction(getString(R.string.toast_switching), () -> mClient.heal()));
            utilRow.addView(bHeal);

            TextView bPop = makeActionBtn(getString(R.string.action_sys_popup), C_SURFACE_ALT, C_TEXT, C_BORDER_STRONG);
            bPop.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
            LinearLayout.LayoutParams u2 = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
            u2.rightMargin = dp(5);
            bPop.setLayoutParams(u2);
            bPop.setOnClickListener(v -> runAction(getString(R.string.toast_switching), () -> mClient.popup()));
            utilRow.addView(bPop);

            TextView bRestart = makeActionBtn(getString(R.string.action_restart_service), C_AMBER_BG, C_AMBER, C_AMBER_BORDER);
            bRestart.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
            LinearLayout.LayoutParams u3 = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
            u3.rightMargin = dp(5);
            bRestart.setLayoutParams(u3);
            bRestart.setOnClickListener(v -> bootstrapDaemon(true));
            utilRow.addView(bRestart);

            TextView bCopy = makeActionBtn(getString(R.string.action_copy_diag), C_CYAN_BG, C_CYAN, C_CYAN_BORDER);
            bCopy.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
            bCopy.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
            bCopy.setOnClickListener(v -> {
                ClipboardManager cm = (ClipboardManager) getSystemService(Context.CLIPBOARD_SERVICE);
                if (cm != null) {
                    cm.setPrimaryClip(ClipData.newPlainText(
                            getString(R.string.app_name), mLastStatus.toString() + "\n\n" + mLastLogs));
                    toast(getString(R.string.toast_copied));
                }
            });
            utilRow.addView(bCopy);
            diagCard.addView(utilRow);

            // Light slate monospace log viewer
            HorizontalScrollView hsv = new HorizontalScrollView(this);
            hsv.setBackground(makeRounded(C_SURFACE_ALT, dp(9), dp(1), C_BORDER));
            hsv.setPadding(dp(10), dp(8), dp(10), dp(8));
            LinearLayout.LayoutParams hlp = new LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.MATCH_PARENT, dp(180));
            hlp.topMargin = dp(10);
            hsv.setLayoutParams(hlp);

            TextView logTv = new TextView(this);
            logTv.setText(mLastLogs.isEmpty() ? getString(R.string.status_connecting) : mLastLogs);
            logTv.setTextColor(C_LOG_TEXT);
            logTv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 10.5f);
            logTv.setTypeface(Typeface.MONOSPACE);
            logTv.setTextIsSelectable(true);
            hsv.addView(logTv);
            diagCard.addView(hsv);
        }
        mContentHost.addView(diagCard);
    }

    private void addLangRow(LinearLayout parent, String[][] items, String currentLang, boolean topMargin) {
        LinearLayout row = new LinearLayout(this);
        row.setOrientation(LinearLayout.HORIZONTAL);
        if (topMargin) {
            LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
            lp.topMargin = dp(7);
            row.setLayoutParams(lp);
        }
        for (int i = 0; i < items.length; i++) {
            final String tag = items[i][0];
            final String label = items[i][1];
            boolean sel = tag.equals(currentLang);

            TextView chip = new TextView(this);
            chip.setText(label);
            chip.setGravity(Gravity.CENTER);
            chip.setSingleLine(true);
            chip.setEllipsize(TextUtils.TruncateAt.END);
            chip.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
            chip.setTypeface(Typeface.DEFAULT_BOLD);
            chip.setPadding(dp(6), dp(9), dp(6), dp(9));
            chip.setTextColor(sel ? C_WHITE : C_TEXT);
            chip.setBackground(makeRounded(
                    sel ? C_CYAN : C_SURFACE_ALT, dp(9), dp(1), sel ? C_CYAN : C_BORDER));
            LinearLayout.LayoutParams clp = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
            if (i + 1 < items.length) clp.rightMargin = dp(7);
            chip.setLayoutParams(clp);
            chip.setOnClickListener(v -> {
                if (tag.equals(currentLang)) return;
                if (mDemoMode) {
                    sDemoLangOverride = tag.isEmpty() ? null : tag;
                    Intent in = getIntent();
                    if (in != null) in.putExtra("demo_lang", tag);
                } else {
                    getSharedPreferences(PREFS_NAME, MODE_PRIVATE)
                            .edit()
                            .putString(PREF_LANG, tag)
                            .apply();
                }
                recreate();
            });
            row.addView(chip);
        }
        parent.addView(row);
    }

    // ==================== Optimistic Coalescing USB Mode Controller ====================

    private boolean isUsbModeTransitionPending() {
        synchronized (mModeLock) {
            return mModeInFlight || mPendingUsbTarget != null;
        }
    }

    private boolean getPendingClearStorageFlag() {
        synchronized (mModeLock) {
            return mStorageClearedOptimistically
                    || (mPendingUsbTarget != null && mPendingUsbTarget.clearStorage);
        }
    }

    private void onNetModeChipTapped(String tappedNet) {
        String curNet = mLastStatus.optString("net_mode", "none");
        boolean curAdb = mLastStatus.optBoolean("adb_active", false);
        boolean curMtp = mLastStatus.optBoolean("mtp_active", false);
        boolean curHidOn = mLastStatus.optBoolean("hid_active", false);
        String curHid = curHidOn ? mLastStatus.optString("hid_mode", "none") : "none";
        String nextNet = tappedNet.equals(curNet) ? "none" : tappedNet;
        String nextHid = "apple".equals(curHid) ? "none" : curHid;
        enqueueOptimisticUsbTarget(new PendingUsbTarget(
                null, nextNet, curAdb, curMtp, nextHid, getPendingClearStorageFlag()));
    }

    private void onAdbChipTapped() {
        String curNet = mLastStatus.optString("net_mode", "none");
        boolean curAdb = mLastStatus.optBoolean("adb_active", false);
        boolean curMtp = mLastStatus.optBoolean("mtp_active", false);
        boolean curHidOn = mLastStatus.optBoolean("hid_active", false);
        String curHid = curHidOn ? mLastStatus.optString("hid_mode", "none") : "none";
        boolean nextAdb = !curAdb;
        String nextHid = (nextAdb && "apple".equals(curHid)) ? "none" : curHid;
        enqueueOptimisticUsbTarget(new PendingUsbTarget(
                null, curNet, nextAdb, curMtp, nextHid, getPendingClearStorageFlag()));
    }

    private void onMtpChipTapped() {
        String curNet = mLastStatus.optString("net_mode", "none");
        boolean curAdb = mLastStatus.optBoolean("adb_active", false);
        boolean curMtp = mLastStatus.optBoolean("mtp_active", false);
        boolean curHidOn = mLastStatus.optBoolean("hid_active", false);
        String curHid = curHidOn ? mLastStatus.optString("hid_mode", "none") : "none";
        boolean nextMtp = !curMtp;
        String nextHid = (nextMtp && "apple".equals(curHid)) ? "none" : curHid;
        enqueueOptimisticUsbTarget(new PendingUsbTarget(
                null, curNet, curAdb, nextMtp, nextHid, getPendingClearStorageFlag()));
    }

    private void onExclusiveModeChipTapped(String modeKey) {
        boolean curAdb = mLastStatus.optBoolean("adb_active", false);
        enqueueOptimisticUsbTarget(new PendingUsbTarget(
                modeKey, "none", curAdb, false, "none", true));
    }

    private void onHidToggleTapped(boolean enable, String modeKey) {
        String curNet = mLastStatus.optString("net_mode", "none");
        boolean curAdb = mLastStatus.optBoolean("adb_active", false);
        boolean curMtp = mLastStatus.optBoolean("mtp_active", false);
        if (!enable) {
            enqueueOptimisticUsbTarget(new PendingUsbTarget(
                    null, curNet, curAdb, curMtp, "none", getPendingClearStorageFlag()));
            return;
        }
        String wantMode = (modeKey != null && !modeKey.isEmpty()) ? modeKey : "ptp";
        if ("apple".equals(wantMode)) {
            // Apple Magic Trackpad 2 (05AC:0265) is strictly standalone
            enqueueOptimisticUsbTarget(new PendingUsbTarget(
                    null, "none", false, false, "apple", true));
        } else {
            enqueueOptimisticUsbTarget(new PendingUsbTarget(
                    null, curNet, curAdb, curMtp, wantMode, getPendingClearStorageFlag()));
        }
    }

    private void clearMountedLunBadgesInMemory() {
        if (mLastImages == null) return;
        for (int i = 0; i < mLastImages.length(); i++) {
            JSONObject img = mLastImages.optJSONObject(i);
            if (img != null && img.optInt("mounted_lun", -1) >= 0) {
                try { img.put("mounted_lun", -1); } catch (Exception ignored) {}
            }
        }
    }

    private void applyOptimisticTargetToStatus(PendingUsbTarget t) {
        try {
            if (t.clearStorage) {
                mLastStatus.put("luns", new JSONArray());
                mLastStatus.put("mount_active", false);
                clearMountedLunBadgesInMemory();
            }
            mLastStatus.put("net_mode", t.netMode);
            if (!"ncm".equals(t.netMode)) mLastStatus.put("ncm_ip", "");
            if (!"rndis".equals(t.netMode)) mLastStatus.put("rndis_ip", "");
            mLastStatus.put("adb_active", t.adbOn);
            mLastStatus.put("mtp_active", t.mtpOn);
            boolean hidOn = !"none".equals(t.hidMode);
            mLastStatus.put("hid_active", hidOn);
            mLastStatus.put("hid_mode", t.hidMode);
            if (hidOn) {
                mSelectedHidMode = t.hidMode;
                int port = "mouse".equals(t.hidMode) ? HidTouchStream.PORT_MOUSE : HidTouchStream.PORT_PRECISION;
                mLastStatus.put("hid_stream_port", port);
                if (mTouchStream != null) mTouchStream.setTargetPort(port);
            }

            if ("charging".equals(t.exclusiveAndroidMode)) {
                mLastStatus.put("active_mode", "charging");
            } else if ("ptp".equals(t.exclusiveAndroidMode)) {
                mLastStatus.put("active_mode", "ptp");
            } else {
                JSONArray luns = mLastStatus.optJSONArray("luns");
                int lunCount = luns != null ? luns.length() : 0;
                List<String> parts = new ArrayList<>();
                if (lunCount > 0) {
                    JSONObject first = luns.optJSONObject(0);
                    parts.add(first != null ? first.optString("drive_mode", "hdd") : "hdd");
                }
                if (!"none".equals(t.netMode)) parts.add(t.netMode);
                if (t.mtpOn) parts.add("mtp");
                if (hidOn) parts.add(t.hidMode);
                if (t.adbOn) parts.add("adb");

                String modeName;
                if (parts.size() > 1) {
                    modeName = TextUtils.join("+", parts);
                } else if (lunCount > 0) {
                    modeName = "bootable_msc";
                } else if (hidOn) {
                    modeName = "hid";
                } else if (!"none".equals(t.netMode)) {
                    modeName = t.netMode;
                } else if (t.mtpOn) {
                    modeName = "mtp";
                } else if (t.adbOn) {
                    modeName = "adb";
                } else {
                    modeName = "charging";
                }
                mLastStatus.put("active_mode", modeName);
            }
        } catch (Exception ignored) {
        }
    }

    private void enqueueOptimisticUsbTarget(PendingUsbTarget next) {
        applyOptimisticTargetToStatus(next);
        updateStatusPill();
        renderCurrentTab();
        if (mDemoMode) {
            return;
        }
        synchronized (mModeLock) {
            mModeMutationSeq++;
            if (next.clearStorage) {
                mStorageClearedOptimistically = true;
            }
            mPendingUsbTarget = next;
            mPendingReadyToFlush = false;
        }
        mUi.removeCallbacks(mDispatchModeTarget);
        mUi.postDelayed(mDispatchModeTarget, MODE_DEBOUNCE_MS);
    }

    private void flushPendingUsbModeFromUi() {
        final PendingUsbTarget toRun;
        synchronized (mModeLock) {
            if (mPendingUsbTarget == null) return;
            if (mModeInFlight) {
                mPendingReadyToFlush = true;
                return;
            }
            toRun = mPendingUsbTarget;
            mPendingUsbTarget = null;
            mPendingReadyToFlush = false;
            mModeInFlight = true;
        }
        mModeExec.execute(() -> executeUsbTargetWorker(toRun));
    }

    private void executeUsbTargetWorker(PendingUsbTarget initial) {
        PendingUsbTarget current = initial;
        while (current != null) {
            DaemonClient.ApiResult res = performUsbTargetRpc(current);
            if (!res.ok) {
                final String err = res.error != null ? res.error : "error";
                mUi.post(() -> toast(getString(R.string.toast_failed, err)));
            } else if (current.clearStorage || current.exclusiveAndroidMode != null) {
                synchronized (mModeLock) {
                    if (mPendingUsbTarget == null || !mPendingUsbTarget.clearStorage) {
                        mStorageClearedOptimistically = false;
                    }
                }
            }
            synchronized (mModeLock) {
                if (mPendingUsbTarget != null && mPendingReadyToFlush) {
                    current = mPendingUsbTarget;
                    mPendingUsbTarget = null;
                    mPendingReadyToFlush = false;
                } else if (mPendingUsbTarget != null) {
                    mModeInFlight = false;
                    current = null;
                } else {
                    mModeInFlight = false;
                    current = null;
                    mUi.post(() -> refreshAll(false));
                }
            }
        }
    }

    private DaemonClient.ApiResult performUsbTargetRpc(PendingUsbTarget target) {
        if (target.exclusiveAndroidMode != null) {
            return mClient.setMode(target.exclusiveAndroidMode);
        }
        try {
            JSONObject patch = new JSONObject();
            patch.put("net", target.netMode);
            patch.put("adb", target.adbOn);
            patch.put("mtp", target.mtpOn);
            patch.put("hid_mode", target.hidMode);
            if (target.clearStorage) {
                patch.put("storage", false);
            }
            return mClient.updateComposite(patch);
        } catch (Exception e) {
            return new DaemonClient.ApiResult(false, 0, null, e.getMessage());
        }
    }

    private void onUsbRoleChipTapped(String targetRole) {
        if (mDemoMode) {
            try {
                mLastStatus.put("typec_manual_role", targetRole);
                if ("host".equals(targetRole)) {
                    mLastStatus.put("data_role", "[host] device");
                } else if ("device".equals(targetRole)) {
                    mLastStatus.put("data_role", "host [device]");
                }
                updateStatusPill();
                renderCurrentTab();
            } catch (Exception ignored) {}
            return;
        }
        runAction(getString(R.string.toast_switching_role), () -> mClient.setUsbRole(targetRole));
    }

    private void onUsbPowerRoleChipTapped(String targetPower) {
        if (mDemoMode) {
            try {
                mLastStatus.put("power_role", "source".equals(targetPower) ? "[source] sink" : "source [sink]");
                renderCurrentTab();
            } catch (Exception ignored) {}
            return;
        }
        runAction(getString(R.string.toast_switching_role), () -> mClient.setUsbPowerRole(targetPower));
    }

    private void addCompositeToggleChip(LinearLayout parent, String label, boolean active, int accent,
                                        boolean addRightMargin, Runnable onTap) {
        TextView chip = new TextView(this);
        chip.setText(active ? ("✓ " + label) : label);
        chip.setGravity(Gravity.CENTER);
        chip.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.8f);
        chip.setTypeface(Typeface.DEFAULT_BOLD);
        chip.setTextColor(active ? C_WHITE : C_TEXT);
        chip.setMinHeight(dp(44));
        chip.setPadding(dp(6), dp(9), dp(6), dp(9));
        chip.setBackground(makeRounded(active ? accent : C_SURFACE_ALT, dp(10), dp(1), active ? accent : C_BORDER));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.MATCH_PARENT, 1f);
        if (addRightMargin) lp.rightMargin = dp(8);
        chip.setLayoutParams(lp);
        chip.setOnClickListener(v -> onTap.run());
        parent.addView(chip);
    }

    private void addModeChip(LinearLayout parent, String modeKey, String label, boolean active, int accent, boolean addRightMargin) {
        TextView chip = new TextView(this);
        chip.setText(label);
        chip.setGravity(Gravity.CENTER);
        chip.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12f);
        chip.setTypeface(Typeface.DEFAULT_BOLD);
        chip.setTextColor(active ? C_WHITE : C_TEXT);
        chip.setMinHeight(dp(44));
        chip.setPadding(dp(8), dp(10), dp(8), dp(10));
        chip.setBackground(makeRounded(active ? accent : C_SURFACE_ALT, dp(10), dp(1), active ? accent : C_BORDER));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.MATCH_PARENT, 1f);
        if (addRightMargin) lp.rightMargin = dp(8);
        chip.setLayoutParams(lp);
        chip.setOnClickListener(v -> onExclusiveModeChipTapped(modeKey));
        parent.addView(chip);
    }

    // ==================== Minimal Smart Mount Dialog ====================

    private void showMountDialog(JSONObject imgObj, String path, boolean defaultIso) {
        final String name = imgObj != null
                ? imgObj.optString("name", path.substring(path.lastIndexOf('/') + 1))
                : path.substring(path.lastIndexOf('/') + 1);
        final long size = imgObj != null ? imgObj.optLong("size", 0) : 0;
        final boolean hasMbr = imgObj != null && imgObj.optBoolean("has_mbr", false);
        final boolean isOptical = imgObj != null ? imgObj.optBoolean("is_optical", defaultIso) : defaultIso;
        final String recMode = imgObj != null
                ? imgObj.optString("recommended_mode", (isOptical && !hasMbr) ? "fat32" : "hdd")
                : (defaultIso ? "fat32" : "hdd");

        ScrollView sv = new ScrollView(this);
        LinearLayout box = new LinearLayout(this);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(dp(18), dp(10), dp(18), dp(6));
        sv.addView(box);

        if (size > 0) {
            TextView sub = new TextView(this);
            sub.setText(formatSize(size) + " · " + path);
            sub.setTextColor(C_MUTED);
            sub.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
            sub.setSingleLine(true);
            sub.setEllipsize(TextUtils.TruncateAt.MIDDLE);
            sub.setPadding(0, 0, 0, dp(10));
            box.addView(sub);
        }

        final String[] selectedMode = new String[]{recMode};
        final boolean[] rwEnabled = new boolean[]{!"fat32".equals(recMode) && !"dvd".equals(recMode) && !defaultIso};
        final boolean[] usb3Enabled = new boolean[]{true};
        final boolean[] appendEnabled = new boolean[]{false};
        final boolean[] pureBiosEnabled = new boolean[]{false};

        final LinearLayout[] modeCards = new LinearLayout[3];
        final TextView[] modeChecks = new TextView[3];
        final String[] modeKeys = new String[]{"fat32", "dvd", "hdd"};
        final String recTag = "  " + getString(R.string.mode_recommended_tag);
        final String[] modeTitles = new String[]{
                getString(R.string.mode_fat32_title) + ("fat32".equals(recMode) ? recTag : ""),
                getString(R.string.mode_dvd_title),
                getString(R.string.mode_hdd_title) + ("hdd".equals(recMode) ? recTag : "")
        };
        final String[] modeDescs = new String[]{
                getString(R.string.mode_fat32_desc),
                getString(R.string.mode_dvd_desc),
                getString(R.string.mode_hdd_desc)
        };

        final Switch[] rwSwRef = new Switch[1];
        final Runnable refreshModeCards = () -> {
            for (int i = 0; i < 3; i++) {
                if (modeCards[i] == null) continue;
                boolean sel = modeKeys[i].equals(selectedMode[0]);
                modeCards[i].setBackground(makeRounded(
                        sel ? C_CYAN_BG : C_SURFACE_ALT, dp(10), dp(1), sel ? C_CYAN : C_BORDER));
                modeChecks[i].setText(sel ? "●" : "○");
                modeChecks[i].setTextColor(sel ? C_CYAN : C_MUTED);
            }
            if (rwSwRef[0] != null) {
                boolean allowRw = "hdd".equals(selectedMode[0]) || "fat32".equals(selectedMode[0]);
                rwSwRef[0].setEnabled(allowRw);
                if (!allowRw) {
                    rwEnabled[0] = false;
                    rwSwRef[0].setChecked(false);
                }
            }
        };

        for (int i = 0; i < 3; i++) {
            if (i == 0 && !isOptical && !defaultIso) continue;
            final int idx = i;
            LinearLayout card = new LinearLayout(this);
            card.setOrientation(LinearLayout.HORIZONTAL);
            card.setGravity(Gravity.CENTER_VERTICAL);
            card.setPadding(dp(12), dp(11), dp(12), dp(11));
            LinearLayout.LayoutParams clp = new LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
            clp.bottomMargin = dp(8);
            card.setLayoutParams(clp);

            TextView chk = new TextView(this);
            chk.setTextSize(TypedValue.COMPLEX_UNIT_SP, 15);
            chk.setPadding(0, 0, dp(10), 0);
            card.addView(chk);

            LinearLayout col = new LinearLayout(this);
            col.setOrientation(LinearLayout.VERTICAL);
            col.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));

            TextView t1 = new TextView(this);
            t1.setText(modeTitles[i]);
            t1.setTextColor(C_TEXT);
            t1.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13.5f);
            t1.setTypeface(Typeface.DEFAULT_BOLD);
            col.addView(t1);

            TextView t2 = new TextView(this);
            t2.setText(modeDescs[i]);
            t2.setTextColor(C_MUTED);
            t2.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11);
            t2.setPadding(0, dp(2), 0, 0);
            col.addView(t2);
            card.addView(col);

            card.setOnClickListener(v -> {
                selectedMode[0] = modeKeys[idx];
                refreshModeCards.run();
            });
            modeCards[i] = card;
            modeChecks[i] = chk;
            box.addView(card);
        }

        // Collapsible Advanced Options Drawer (collapsed by default)
        final TextView advToggle = new TextView(this);
        advToggle.setText(getString(R.string.adv_options_closed));
        advToggle.setTextColor(C_MUTED);
        advToggle.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12.5f);
        advToggle.setTypeface(Typeface.DEFAULT_BOLD);
        advToggle.setPadding(dp(2), dp(6), dp(2), dp(6));
        box.addView(advToggle);

        final LinearLayout advBox = new LinearLayout(this);
        advBox.setOrientation(LinearLayout.VERTICAL);
        advBox.setVisibility(View.GONE);
        advBox.setBackground(makeRounded(C_SURFACE_ALT, dp(10), dp(1), C_BORDER));
        advBox.setPadding(dp(12), dp(8), dp(12), dp(8));

        rwSwRef[0] = addDialogSwitch(advBox,
                getString(R.string.adv_rw_title), getString(R.string.adv_rw_desc),
                rwEnabled[0], v -> rwEnabled[0] = v);
        final Switch usb3Sw = addDialogSwitch(advBox,
                getString(R.string.adv_usb3_title), getString(R.string.adv_usb3_desc),
                usb3Enabled[0], v -> usb3Enabled[0] = v);
        addDialogSwitch(advBox,
                getString(R.string.adv_append_title), getString(R.string.adv_append_desc),
                appendEnabled[0], v -> appendEnabled[0] = v);
        addDialogSwitch(advBox,
                getString(R.string.adv_pure_bios_title), getString(R.string.adv_pure_bios_desc),
                pureBiosEnabled[0], v -> {
                    pureBiosEnabled[0] = v;
                    if (v && usb3Enabled[0]) {
                        usb3Enabled[0] = false;
                        usb3Sw.setChecked(false);
                    }
                });

        final AlertDialog[] dlgRef = new AlertDialog[1];
        TextView delLink = new TextView(this);
        delLink.setText(getString(R.string.adv_delete_image));
        delLink.setTextColor(C_RED);
        delLink.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12.5f);
        delLink.setTypeface(Typeface.DEFAULT_BOLD);
        delLink.setPadding(0, dp(10), 0, dp(4));
        delLink.setOnClickListener(v -> {
            if (dlgRef[0] != null) dlgRef[0].dismiss();
            confirmDeleteImage(path);
        });
        advBox.addView(delLink);
        box.addView(advBox);

        advToggle.setOnClickListener(v -> {
            boolean show = advBox.getVisibility() != View.VISIBLE;
            advBox.setVisibility(show ? View.VISIBLE : View.GONE);
            advToggle.setText(getString(show ? R.string.adv_options_open : R.string.adv_options_closed));
        });

        refreshModeCards.run();

        dlgRef[0] = new AlertDialog.Builder(this)
                .setTitle(name)
                .setView(sv)
                .setPositiveButton(getString(R.string.action_mount_now), (d, w) -> {
                    String dm = selectedMode[0];
                    boolean ro = "dvd".equals(dm) || !rwEnabled[0];
                    String strategy = pureBiosEnabled[0] ? "pure_bios" : "auto";
                    String usbSpeed = usb3Enabled[0] ? "ss" : "hs";
                    boolean append = appendEnabled[0];
                    int targetLun = append ? findFirstFreeLun() : 0;
                    runAction(getString(R.string.toast_mounting),
                            () -> mClient.mount(path, targetLun, dm, ro, strategy, usbSpeed, append));
                })
                .setNegativeButton(getString(R.string.action_cancel), null)
                .show();
    }

    private interface BoolConsumer {
        void accept(boolean value);
    }

    private Switch addDialogSwitch(LinearLayout parent, String title, String desc, boolean init, BoolConsumer onChange) {
        LinearLayout row = new LinearLayout(this);
        row.setOrientation(LinearLayout.HORIZONTAL);
        row.setGravity(Gravity.CENTER_VERTICAL);
        row.setPadding(0, dp(5), 0, dp(5));

        LinearLayout col = new LinearLayout(this);
        col.setOrientation(LinearLayout.VERTICAL);
        col.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));

        TextView t1 = new TextView(this);
        t1.setText(title);
        t1.setTextColor(C_TEXT);
        t1.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12.5f);
        col.addView(t1);

        TextView t2 = new TextView(this);
        t2.setText(desc);
        t2.setTextColor(C_MUTED);
        t2.setTextSize(TypedValue.COMPLEX_UNIT_SP, 10.5f);
        col.addView(t2);
        row.addView(col);

        Switch sw = new Switch(this);
        sw.setChecked(init);
        sw.setOnCheckedChangeListener((bv, checked) -> onChange.accept(checked));
        row.addView(sw);
        parent.addView(row);
        return sw;
    }

    private interface FolderPickCallback {
        void onPicked(String dirPath);
    }

    private String pickSmartDefaultIsoFolder() {
        // Prefer first directory that already holds a scanned ISO/IMG file; otherwise mDefaultImageDir
        if (mLastImages != null && mLastImages.length() > 0) {
            for (int i = 0; i < mLastImages.length(); i++) {
                JSONObject img = mLastImages.optJSONObject(i);
                if (img != null) {
                    String d = img.optString("dir", "");
                    if (!d.isEmpty()) return d;
                }
            }
        }
        return (mDefaultImageDir != null && !mDefaultImageDir.isEmpty()) ? mDefaultImageDir : "/sdcard/GhostPort";
    }

    private void showVentoyDialog(final String overrideFolder) {
        final boolean ventoyReady = mLastStatus.optBoolean("ventoy_ready", false);
        final String ventoyVer = mLastStatus.optString("ventoy_version", "");
        final String[] selectedDir = new String[]{
                (overrideFolder != null && !overrideFolder.isEmpty()) ? overrideFolder : pickSmartDefaultIsoFolder()
        };
        final boolean[] rwEnabled = new boolean[]{false};
        final boolean[] usb3Enabled = new boolean[]{true};
        final boolean[] pureBiosEnabled = new boolean[]{false};

        ScrollView sv = new ScrollView(this);
        LinearLayout box = new LinearLayout(this);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(dp(18), dp(10), dp(18), dp(6));
        sv.addView(box);

        final AlertDialog[] dlgRef = new AlertDialog[1];

        // 1. Official Ventoy Core Status Banner + Download / Import Controls
        LinearLayout coreBox = new LinearLayout(this);
        coreBox.setOrientation(LinearLayout.VERTICAL);
        coreBox.setBackground(makeRounded(
                ventoyReady ? C_GREEN_BG : C_AMBER_BG, dp(11), dp(1),
                ventoyReady ? C_GREEN_BORDER : C_AMBER_BORDER));
        coreBox.setPadding(dp(12), dp(10), dp(12), dp(10));
        LinearLayout.LayoutParams cblp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        cblp.bottomMargin = dp(12);
        coreBox.setLayoutParams(cblp);

        TextView coreStatus = new TextView(this);
        coreStatus.setText(ventoyReady
                ? getString(R.string.ventoy_core_ready, ventoyVer.isEmpty() ? "1.1" : ventoyVer)
                : getString(R.string.ventoy_core_missing));
        coreStatus.setTextColor(ventoyReady ? C_GREEN : C_TEXT);
        coreStatus.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12.5f);
        coreStatus.setTypeface(Typeface.DEFAULT_BOLD);
        coreBox.addView(coreStatus);

        LinearLayout coreBtns = new LinearLayout(this);
        coreBtns.setOrientation(LinearLayout.HORIZONTAL);
        LinearLayout.LayoutParams btnRowLp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        btnRowLp.topMargin = dp(8);
        coreBtns.setLayoutParams(btnRowLp);

        TextView btnDl = makeActionBtn(
                getString(ventoyReady ? R.string.ventoy_btn_update : R.string.ventoy_btn_download),
                ventoyReady ? C_SURFACE : C_CYAN,
                ventoyReady ? C_CYAN : C_WHITE,
                ventoyReady ? C_CYAN_BORDER : C_CYAN);
        LinearLayout.LayoutParams dlLp = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
        dlLp.rightMargin = dp(6);
        btnDl.setLayoutParams(dlLp);
        btnDl.setOnClickListener(v -> {
            if (dlgRef[0] != null) dlgRef[0].dismiss();
            runAction(getString(R.string.toast_ventoy_installing), () -> mClient.installVentoy("auto"));
        });
        coreBtns.addView(btnDl);

        TextView btnImp = makeActionBtn(getString(R.string.ventoy_btn_import), C_SURFACE, C_TEXT, C_BORDER_STRONG);
        btnImp.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
        btnImp.setOnClickListener(v -> {
            if (dlgRef[0] != null) dlgRef[0].dismiss();
            openVentoyArchivePicker();
        });
        coreBtns.addView(btnImp);
        coreBox.addView(coreBtns);
        box.addView(coreBox);

        // 2. Target ISO Folder Selector
        TextView dirLbl = new TextView(this);
        dirLbl.setText(getString(R.string.ventoy_iso_folder));
        dirLbl.setTextColor(C_MUTED);
        dirLbl.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
        dirLbl.setTypeface(Typeface.DEFAULT_BOLD);
        dirLbl.setPadding(0, 0, 0, dp(6));
        box.addView(dirLbl);

        LinearLayout dirBox = new LinearLayout(this);
        dirBox.setOrientation(LinearLayout.HORIZONTAL);
        dirBox.setGravity(Gravity.CENTER_VERTICAL);
        dirBox.setBackground(makeRounded(C_SURFACE_ALT, dp(10), dp(1), C_BORDER_STRONG));
        dirBox.setPadding(dp(12), dp(9), dp(8), dp(9));

        final TextView dirPathTv = new TextView(this);
        dirPathTv.setText(selectedDir[0]);
        dirPathTv.setTextColor(C_TEXT);
        dirPathTv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13);
        dirPathTv.setTypeface(Typeface.MONOSPACE, Typeface.BOLD);
        dirPathTv.setSingleLine(true);
        dirPathTv.setEllipsize(TextUtils.TruncateAt.MIDDLE);
        dirPathTv.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
        dirBox.addView(dirPathTv);

        TextView btnChoose = makePill(getString(R.string.action_choose_folder), C_CYAN_BG, C_CYAN);
        btnChoose.setOnClickListener(v -> {
            if (dlgRef[0] != null) dlgRef[0].dismiss();
            showRootFolderBrowserDialog(selectedDir[0], picked -> showVentoyDialog(picked));
        });
        dirBox.addView(btnChoose);
        box.addView(dirBox);

        addQuickFolderChips(box, selectedDir, dirPathTv);

        // 2.5 Optional Writable Ventoy Partition 1 Toggle (MBR + VTOYEFI stay protected!)
        LinearLayout vRwBox = new LinearLayout(this);
        vRwBox.setOrientation(LinearLayout.VERTICAL);
        vRwBox.setBackground(makeRounded(C_GREEN_BG, dp(10), dp(1), C_GREEN_BORDER));
        vRwBox.setPadding(dp(12), dp(6), dp(12), dp(6));
        LinearLayout.LayoutParams vrwlp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        vrwlp.topMargin = dp(10);
        vRwBox.setLayoutParams(vrwlp);
        addDialogSwitch(vRwBox,
                getString(R.string.ventoy_rw_title), getString(R.string.ventoy_rw_desc),
                rwEnabled[0], v -> rwEnabled[0] = v);
        box.addView(vRwBox);

        // 3. Collapsible Advanced Options Drawer (collapsed by default)
        final TextView advToggle = new TextView(this);
        advToggle.setText(getString(R.string.adv_options_closed));
        advToggle.setTextColor(C_MUTED);
        advToggle.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12.5f);
        advToggle.setTypeface(Typeface.DEFAULT_BOLD);
        advToggle.setPadding(dp(2), dp(10), dp(2), dp(6));
        box.addView(advToggle);

        final LinearLayout advBox = new LinearLayout(this);
        advBox.setOrientation(LinearLayout.VERTICAL);
        advBox.setVisibility(View.GONE);
        advBox.setBackground(makeRounded(C_SURFACE_ALT, dp(10), dp(1), C_BORDER));
        advBox.setPadding(dp(12), dp(8), dp(12), dp(8));

        final Switch ventoyUsb3Sw = addDialogSwitch(advBox,
                getString(R.string.adv_usb3_title), getString(R.string.adv_usb3_desc),
                usb3Enabled[0], v -> usb3Enabled[0] = v);
        addDialogSwitch(advBox,
                getString(R.string.adv_pure_bios_title), getString(R.string.adv_pure_bios_desc),
                pureBiosEnabled[0], v -> {
                    pureBiosEnabled[0] = v;
                    if (v && usb3Enabled[0]) {
                        usb3Enabled[0] = false;
                        ventoyUsb3Sw.setChecked(false);
                    }
                });
        box.addView(advBox);

        advToggle.setOnClickListener(v -> {
            boolean show = advBox.getVisibility() != View.VISIBLE;
            advBox.setVisibility(show ? View.VISIBLE : View.GONE);
            advToggle.setText(getString(show ? R.string.adv_options_open : R.string.adv_options_closed));
        });

        AlertDialog.Builder builder = new AlertDialog.Builder(this)
                .setTitle(getString(R.string.card_ventoy_title))
                .setView(sv)
                .setPositiveButton(getString(R.string.ventoy_launch_btn), (d, w) -> {
                    if (!ventoyReady && !mDemoMode) {
                        toast(getString(R.string.ventoy_install_first));
                        return;
                    }
                    String strategy = pureBiosEnabled[0] ? "pure_bios" : "auto";
                    String usbSpeed = usb3Enabled[0] ? "ss" : "hs";
                    boolean ro = !rwEnabled[0];
                    runAction(getString(R.string.toast_mounting),
                            () -> mClient.mount(selectedDir[0], 0, "ventoy", ro, strategy, usbSpeed, false));
                })
                .setNegativeButton(getString(R.string.action_cancel), null);
        dlgRef[0] = builder.show();
    }

    private void showMapFolderDialog(final String overrideFolder) {
        final String[] selectedDir = new String[]{
                (overrideFolder != null && !overrideFolder.isEmpty()) ? overrideFolder : pickSmartDefaultIsoFolder()
        };
        final String[] selectedFs = new String[]{"dir_exfat"};
        final boolean[] rwEnabled = new boolean[]{true};
        final boolean[] usb3Enabled = new boolean[]{true};
        final boolean[] appendEnabled = new boolean[]{false};
        final boolean[] pureBiosEnabled = new boolean[]{false};

        ScrollView sv = new ScrollView(this);
        LinearLayout box = new LinearLayout(this);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(dp(18), dp(10), dp(18), dp(6));
        sv.addView(box);

        final AlertDialog[] dlgRef = new AlertDialog[1];

        // 1. Folder Picker Row
        TextView dirLbl = new TextView(this);
        dirLbl.setText(getString(R.string.folder_target_label));
        dirLbl.setTextColor(C_MUTED);
        dirLbl.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
        dirLbl.setTypeface(Typeface.DEFAULT_BOLD);
        dirLbl.setPadding(0, 0, 0, dp(6));
        box.addView(dirLbl);

        LinearLayout dirBox = new LinearLayout(this);
        dirBox.setOrientation(LinearLayout.HORIZONTAL);
        dirBox.setGravity(Gravity.CENTER_VERTICAL);
        dirBox.setBackground(makeRounded(C_SURFACE_ALT, dp(10), dp(1), C_BORDER_STRONG));
        dirBox.setPadding(dp(12), dp(9), dp(8), dp(9));

        final TextView dirPathTv = new TextView(this);
        dirPathTv.setText(selectedDir[0]);
        dirPathTv.setTextColor(C_TEXT);
        dirPathTv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13);
        dirPathTv.setTypeface(Typeface.MONOSPACE, Typeface.BOLD);
        dirPathTv.setSingleLine(true);
        dirPathTv.setEllipsize(TextUtils.TruncateAt.MIDDLE);
        dirPathTv.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
        dirBox.addView(dirPathTv);

        TextView btnChoose = makePill(getString(R.string.action_choose_folder), C_CYAN_BG, C_CYAN);
        btnChoose.setOnClickListener(v -> {
            if (dlgRef[0] != null) dlgRef[0].dismiss();
            showRootFolderBrowserDialog(selectedDir[0], picked -> showMapFolderDialog(picked));
        });
        dirBox.addView(btnChoose);
        box.addView(dirBox);

        addQuickFolderChips(box, selectedDir, dirPathTv);

        // 2. Filesystem Mode Cards: Virtual exFAT (Recommended) vs Virtual FAT32
        final LinearLayout[] fsCards = new LinearLayout[2];
        final TextView[] fsChecks = new TextView[2];
        final String[] fsKeys = new String[]{"dir_exfat", "dir_fat32"};
        final String[] fsTitles = new String[]{
                getString(R.string.mode_dir_exfat_title) + "  " + getString(R.string.mode_recommended_tag),
                getString(R.string.mode_dir_fat32_title)
        };
        final String[] fsDescs = new String[]{
                getString(R.string.mode_dir_exfat_desc),
                getString(R.string.mode_dir_fat32_desc)
        };

        final Runnable refreshFsCards = () -> {
            for (int i = 0; i < 2; i++) {
                boolean sel = fsKeys[i].equals(selectedFs[0]);
                fsCards[i].setBackground(makeRounded(
                        sel ? C_CYAN_BG : C_SURFACE_ALT, dp(10), dp(1), sel ? C_CYAN : C_BORDER));
                fsChecks[i].setText(sel ? "●" : "○");
                fsChecks[i].setTextColor(sel ? C_CYAN : C_MUTED);
            }
        };

        for (int i = 0; i < 2; i++) {
            final int idx = i;
            LinearLayout card = new LinearLayout(this);
            card.setOrientation(LinearLayout.HORIZONTAL);
            card.setGravity(Gravity.CENTER_VERTICAL);
            card.setPadding(dp(12), dp(11), dp(12), dp(11));
            LinearLayout.LayoutParams clp = new LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
            clp.topMargin = (i == 0) ? dp(10) : dp(8);
            card.setLayoutParams(clp);

            TextView chk = new TextView(this);
            chk.setTextSize(TypedValue.COMPLEX_UNIT_SP, 15);
            chk.setPadding(0, 0, dp(10), 0);
            card.addView(chk);

            LinearLayout col = new LinearLayout(this);
            col.setOrientation(LinearLayout.VERTICAL);
            col.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));

            TextView t1 = new TextView(this);
            t1.setText(fsTitles[i]);
            t1.setTextColor(C_TEXT);
            t1.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13.5f);
            t1.setTypeface(Typeface.DEFAULT_BOLD);
            col.addView(t1);

            TextView t2 = new TextView(this);
            t2.setText(fsDescs[i]);
            t2.setTextColor(C_MUTED);
            t2.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11);
            t2.setPadding(0, dp(2), 0, 0);
            col.addView(t2);
            card.addView(col);

            card.setOnClickListener(v -> {
                selectedFs[0] = fsKeys[idx];
                refreshFsCards.run();
            });
            fsCards[i] = card;
            fsChecks[i] = chk;
            box.addView(card);
        }
        refreshFsCards.run();

        // 2.5 Prominent Read-Write Host Folder Sync Switch (default ON!)
        LinearLayout rwBox = new LinearLayout(this);
        rwBox.setOrientation(LinearLayout.VERTICAL);
        rwBox.setBackground(makeRounded(C_GREEN_BG, dp(10), dp(1), C_GREEN_BORDER));
        rwBox.setPadding(dp(12), dp(6), dp(12), dp(6));
        LinearLayout.LayoutParams rwlp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        rwlp.topMargin = dp(10);
        rwBox.setLayoutParams(rwlp);
        addDialogSwitch(rwBox,
                getString(R.string.folder_rw_title), getString(R.string.folder_rw_desc),
                rwEnabled[0], v -> rwEnabled[0] = v);
        box.addView(rwBox);

        // 3. Collapsible Advanced Options
        final TextView advToggle = new TextView(this);
        advToggle.setText(getString(R.string.adv_options_closed));
        advToggle.setTextColor(C_MUTED);
        advToggle.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12.5f);
        advToggle.setTypeface(Typeface.DEFAULT_BOLD);
        advToggle.setPadding(dp(2), dp(10), dp(2), dp(6));
        box.addView(advToggle);

        final LinearLayout advBox = new LinearLayout(this);
        advBox.setOrientation(LinearLayout.VERTICAL);
        advBox.setVisibility(View.GONE);
        advBox.setBackground(makeRounded(C_SURFACE_ALT, dp(10), dp(1), C_BORDER));
        advBox.setPadding(dp(12), dp(8), dp(12), dp(8));

        final Switch folderUsb3Sw = addDialogSwitch(advBox,
                getString(R.string.adv_usb3_title), getString(R.string.adv_usb3_desc),
                usb3Enabled[0], v -> usb3Enabled[0] = v);
        addDialogSwitch(advBox,
                getString(R.string.adv_append_title), getString(R.string.adv_append_desc),
                appendEnabled[0], v -> appendEnabled[0] = v);
        addDialogSwitch(advBox,
                getString(R.string.adv_pure_bios_title), getString(R.string.adv_pure_bios_desc),
                pureBiosEnabled[0], v -> {
                    pureBiosEnabled[0] = v;
                    if (v && usb3Enabled[0]) {
                        usb3Enabled[0] = false;
                        folderUsb3Sw.setChecked(false);
                    }
                });
        box.addView(advBox);

        advToggle.setOnClickListener(v -> {
            boolean show = advBox.getVisibility() != View.VISIBLE;
            advBox.setVisibility(show ? View.VISIBLE : View.GONE);
            advToggle.setText(getString(show ? R.string.adv_options_open : R.string.adv_options_closed));
        });

        dlgRef[0] = new AlertDialog.Builder(this)
                .setTitle(getString(R.string.folder_dialog_title))
                .setView(sv)
                .setPositiveButton(getString(R.string.action_mount_folder), (d, w) -> {
                    String strategy = pureBiosEnabled[0] ? "pure_bios" : "auto";
                    String usbSpeed = usb3Enabled[0] ? "ss" : "hs";
                    boolean append = appendEnabled[0];
                    int targetLun = append ? findFirstFreeLun() : 0;
                    boolean ro = !rwEnabled[0];
                    runAction(getString(R.string.toast_mounting),
                            () -> mClient.mount(selectedDir[0], targetLun, selectedFs[0], ro, strategy, usbSpeed, append));
                })
                .setNegativeButton(getString(R.string.action_cancel), null)
                .show();
    }

    private void addQuickFolderChips(LinearLayout parent, final String[] selectedDir, final TextView dirPathTv) {
        List<String> presets = new ArrayList<>();
        if (mImageDirs != null) {
            for (int i = 0; i < mImageDirs.length(); i++) {
                String d = mImageDirs.optString(i, "");
                if (!d.isEmpty() && !presets.contains(d)) presets.add(d);
            }
        }
        if (!presets.contains("/sdcard/Download")) presets.add("/sdcard/Download");
        if (presets.isEmpty()) return;

        HorizontalScrollView hsv = new HorizontalScrollView(this);
        hsv.setHorizontalScrollBarEnabled(false);
        LinearLayout.LayoutParams hlp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        hlp.topMargin = dp(8);
        hsv.setLayoutParams(hlp);

        LinearLayout chipRow = new LinearLayout(this);
        chipRow.setOrientation(LinearLayout.HORIZONTAL);
        for (final String dirPath : presets) {
            String label = dirPath.startsWith("/sdcard/") ? dirPath.substring("/sdcard/".length()) : dirPath;
            TextView chip = makePillBordered(label, C_SURFACE, C_MUTED, C_BORDER);
            LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
            lp.rightMargin = dp(6);
            chip.setLayoutParams(lp);
            chip.setOnClickListener(v -> {
                selectedDir[0] = dirPath;
                dirPathTv.setText(dirPath);
            });
            chipRow.addView(chip);
        }
        hsv.addView(chipRow);
        parent.addView(hsv);
    }

    private void openVentoyArchivePicker() {
        Intent intent = new Intent(Intent.ACTION_OPEN_DOCUMENT);
        intent.addCategory(Intent.CATEGORY_OPENABLE);
        intent.setType("*/*");
        try {
            startActivityForResult(intent, REQ_PICK_VENTOY_ARCHIVE);
        } catch (Exception e) {
            toast(getString(R.string.toast_failed, e.getMessage() != null ? e.getMessage() : "SAF"));
        }
    }

    private void confirmDeleteImage(String path) {
        new AlertDialog.Builder(this)
                .setTitle(getString(R.string.delete_confirm_title))
                .setMessage(getString(R.string.delete_confirm_msg, path))
                .setPositiveButton(getString(R.string.action_delete),
                        (d, w) -> runAction(getString(R.string.toast_switching), () -> mClient.deleteImage(path)))
                .setNegativeButton(getString(R.string.action_cancel), null)
                .show();
    }

    // ==================== Folder Manager & File Pickers ====================

    private void openFilePicker() {
        Intent intent = new Intent(Intent.ACTION_OPEN_DOCUMENT);
        intent.addCategory(Intent.CATEGORY_OPENABLE);
        intent.setType("*/*");
        try {
            startActivityForResult(intent, REQ_PICK_IMAGE);
        } catch (Exception e) {
            toast(getString(R.string.toast_failed, e.getMessage() != null ? e.getMessage() : "SAF"));
        }
    }

    private void openSystemDirPicker() {
        Intent intent = new Intent(Intent.ACTION_OPEN_DOCUMENT_TREE);
        try {
            startActivityForResult(intent, REQ_PICK_DIR);
        } catch (Exception e) {
            toast(getString(R.string.toast_failed, e.getMessage() != null ? e.getMessage() : "SAF"));
        }
    }

    @Override
    protected void onActivityResult(int requestCode, int resultCode, Intent data) {
        super.onActivityResult(requestCode, resultCode, data);
        if (resultCode != RESULT_OK || data == null) return;
        Uri uri = data.getData();
        if (requestCode == REQ_PICK_IMAGE) {
            String path = ImagePickerHelper.resolveToRealPath(this, uri);
            if (path == null || path.isEmpty()) {
                toast(getString(R.string.toast_failed, "URI"));
                return;
            }
            boolean isIso = path.toLowerCase(Locale.ROOT).endsWith(".iso");
            showMountDialog(null, path, isIso);
        } else if (requestCode == REQ_PICK_DIR) {
            String dirPath = ImagePickerHelper.resolveTreeToRealPath(this, uri);
            if (dirPath == null || dirPath.isEmpty()) {
                toast(getString(R.string.toast_failed, "URI"));
                return;
            }
            addImageDirAction(dirPath, false);
        } else if (requestCode == REQ_PICK_VENTOY_ARCHIVE && uri != null) {
            String directPath = ImagePickerHelper.resolveToRealPath(this, uri);
            if (directPath != null && !directPath.isEmpty()) {
                runAction(getString(R.string.toast_ventoy_installing), () -> mClient.installVentoy(directPath));
                return;
            }
            // Fallback for Android 16 Scoped Storage URIs: stage into app private cache readable by root daemon
            runAction(getString(R.string.toast_ventoy_installing), () -> {
                File tmp = new File(getCacheDir(), "ventoy_import.tmp");
                try (InputStream is = getContentResolver().openInputStream(uri);
                     FileOutputStream fos = new FileOutputStream(tmp)) {
                    if (is == null) {
                        return new DaemonClient.ApiResult(false, 0, null, "Unable to read selected archive");
                    }
                    byte[] buf = new byte[32768];
                    int n;
                    while ((n = is.read(buf)) != -1) fos.write(buf, 0, n);
                } catch (Exception e) {
                    tmp.delete();
                    return new DaemonClient.ApiResult(false, 0, null, e.getMessage());
                }
                return mClient.installVentoy(tmp.getAbsolutePath());
            });
        }
    }

    private String formatDirsSummary() {
        if (mImageDirs == null || mImageDirs.length() == 0) return mDefaultImageDir;
        StringBuilder sb = new StringBuilder();
        for (int i = 0; i < mImageDirs.length(); i++) {
            String d = mImageDirs.optString(i, "");
            if (d.isEmpty()) continue;
            if (sb.length() > 0) sb.append(" · ");
            String shortName = d.startsWith("/sdcard/") ? d.substring("/sdcard/".length()) : d;
            sb.append(d.equals(mDefaultImageDir) ? ("★" + shortName) : shortName);
        }
        return sb.toString();
    }

    private void addImageDirAction(String path, boolean setDefault) {
        runAction(getString(R.string.toast_switching), () -> {
            try {
                JSONObject o = new JSONObject();
                o.put("action", "add");
                o.put("path", path);
                o.put("set_default", setDefault);
                return mClient.updateDirs(o);
            } catch (Exception e) {
                return new DaemonClient.ApiResult(false, 0, null, e.getMessage());
            }
        });
    }

    private void showDirsManagerDialog() {
        ScrollView sv = new ScrollView(this);
        LinearLayout box = new LinearLayout(this);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(dp(18), dp(10), dp(18), dp(6));
        sv.addView(box);

        final AlertDialog[] dlgRef = new AlertDialog[1];

        addDialogSwitch(box,
                getString(R.string.dirs_recursive_title),
                getString(R.string.dirs_recursive_desc),
                mScanRecursive,
                checked -> {
                    if (checked == mScanRecursive) return;
                    if (dlgRef[0] != null) dlgRef[0].dismiss();
                    runAction(getString(R.string.toast_switching), () -> {
                        try {
                            JSONObject o = new JSONObject();
                            o.put("action", "set_recursive");
                            o.put("recursive", checked);
                            return mClient.updateDirs(o);
                        } catch (Exception e) {
                            return new DaemonClient.ApiResult(false, 0, null, e.getMessage());
                        }
                    });
                });

        for (int i = 0; i < mImageDirs.length(); i++) {
            final String dirPath = mImageDirs.optString(i, "");
            if (dirPath.isEmpty()) continue;
            final boolean isDef = dirPath.equals(mDefaultImageDir);

            LinearLayout row = new LinearLayout(this);
            row.setOrientation(LinearLayout.HORIZONTAL);
            row.setGravity(Gravity.CENTER_VERTICAL);
            row.setBackground(makeRounded(C_SURFACE_ALT, dp(9), dp(1), isDef ? C_CYAN : C_BORDER));
            row.setPadding(dp(10), dp(8), dp(10), dp(8));
            LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
            rlp.topMargin = dp(6);
            row.setLayoutParams(rlp);

            TextView tv = new TextView(this);
            tv.setText((isDef ? "★ " : "") + dirPath);
            tv.setTextColor(isDef ? C_CYAN : C_TEXT);
            tv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12.5f);
            tv.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
            row.addView(tv);

            if (!isDef) {
                TextView btnDef = makePill(getString(R.string.action_set_default), C_CYAN_BG, C_CYAN);
                LinearLayout.LayoutParams dlp = new LinearLayout.LayoutParams(
                        ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
                dlp.rightMargin = dp(6);
                btnDef.setLayoutParams(dlp);
                btnDef.setOnClickListener(v -> {
                    if (dlgRef[0] != null) dlgRef[0].dismiss();
                    runAction(getString(R.string.toast_switching), () -> {
                        try {
                            JSONObject o = new JSONObject();
                            o.put("action", "set_default");
                            o.put("path", dirPath);
                            return mClient.updateDirs(o);
                        } catch (Exception e) {
                            return new DaemonClient.ApiResult(false, 0, null, e.getMessage());
                        }
                    });
                });
                row.addView(btnDef);
            }

            TextView btnRm = makePill(getString(R.string.action_remove), C_RED_BG, C_RED);
            btnRm.setOnClickListener(v -> {
                if (dlgRef[0] != null) dlgRef[0].dismiss();
                runAction(getString(R.string.toast_switching), () -> {
                    try {
                        JSONObject o = new JSONObject();
                        o.put("action", "remove");
                        o.put("path", dirPath);
                        return mClient.updateDirs(o);
                    } catch (Exception e) {
                        return new DaemonClient.ApiResult(false, 0, null, e.getMessage());
                    }
                });
            });
            row.addView(btnRm);
            box.addView(row);
        }

        LinearLayout addRow = new LinearLayout(this);
        addRow.setOrientation(LinearLayout.HORIZONTAL);
        LinearLayout.LayoutParams arlp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        arlp.topMargin = dp(12);
        addRow.setLayoutParams(arlp);

        TextView bBrowse = makeActionBtn(getString(R.string.action_browse_dir), C_CYAN_BG, C_CYAN, C_CYAN_BORDER);
        LinearLayout.LayoutParams lp1 = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
        lp1.rightMargin = dp(6);
        bBrowse.setLayoutParams(lp1);
        bBrowse.setOnClickListener(v -> {
            if (dlgRef[0] != null) dlgRef[0].dismiss();
            showRootFolderBrowserDialog("/sdcard", null);
        });
        addRow.addView(bBrowse);

        TextView bManual = makeActionBtn(getString(R.string.action_manual_input), C_SURFACE_ALT, C_TEXT, C_BORDER_STRONG);
        LinearLayout.LayoutParams lp2 = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
        lp2.rightMargin = dp(6);
        bManual.setLayoutParams(lp2);
        bManual.setOnClickListener(v -> {
            if (dlgRef[0] != null) dlgRef[0].dismiss();
            showManualAddDirDialog();
        });
        addRow.addView(bManual);

        TextView bSaf = makeActionBtn(getString(R.string.action_sys_picker), C_SURFACE_ALT, C_MUTED, C_BORDER);
        bSaf.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
        bSaf.setOnClickListener(v -> {
            if (dlgRef[0] != null) dlgRef[0].dismiss();
            openSystemDirPicker();
        });
        addRow.addView(bSaf);
        box.addView(addRow);

        dlgRef[0] = new AlertDialog.Builder(this)
                .setTitle(getString(R.string.dirs_dialog_title))
                .setView(sv)
                .setPositiveButton(getString(R.string.action_done), null)
                .setNeutralButton(getString(R.string.action_reset_default),
                        (d, w) -> runAction(getString(R.string.toast_switching), () -> {
                            try {
                                JSONObject o = new JSONObject();
                                o.put("action", "reset");
                                return mClient.updateDirs(o);
                            } catch (Exception e) {
                                return new DaemonClient.ApiResult(false, 0, null, e.getMessage());
                            }
                        }))
                .show();
    }

    private void showRootFolderBrowserDialog(final String startPath, final FolderPickCallback onPick) {
        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setPadding(dp(16), dp(10), dp(16), dp(6));

        final TextView curPathTv = new TextView(this);
        curPathTv.setText(startPath);
        curPathTv.setTextColor(C_CYAN);
        curPathTv.setTypeface(Typeface.DEFAULT_BOLD);
        curPathTv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13);
        root.addView(curPathTv);

        final TextView curInfoTv = new TextView(this);
        curInfoTv.setText(getString(R.string.status_connecting));
        curInfoTv.setTextColor(C_MUTED);
        curInfoTv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f);
        curInfoTv.setPadding(0, dp(3), 0, dp(8));
        root.addView(curInfoTv);

        ScrollView sv = new ScrollView(this);
        sv.setLayoutParams(new LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, dp(320)));
        final LinearLayout listBox = new LinearLayout(this);
        listBox.setOrientation(LinearLayout.VERTICAL);
        sv.addView(listBox);
        root.addView(sv);

        final String[] activePath = new String[]{startPath};
        final AlertDialog[] dlgRef = new AlertDialog[1];

        final Runnable[] loader = new Runnable[1];
        loader[0] = () -> {
            final String target = activePath[0];
            curPathTv.setText(target);
            curInfoTv.setText(getString(R.string.status_connecting));
            listBox.removeAllViews();
            mExec.execute(() -> {
                DaemonClient.ApiResult res = mClient.browseDir(target);
                mUi.post(() -> {
                    if (!res.ok || res.json == null) {
                        curInfoTv.setText(getString(R.string.toast_failed, res.error != null ? res.error : "I/O"));
                        return;
                    }
                    String cur = res.json.optString("current", target);
                    activePath[0] = cur;
                    String parent = res.json.isNull("parent") ? null : res.json.optString("parent", "");
                    int curCount = res.json.optInt("current_image_count", 0);
                    boolean curCfg = res.json.optBoolean("current_configured", false);
                    curPathTv.setText(cur);
                    curInfoTv.setText(getString(R.string.dirs_images_count, curCount)
                            + (curCfg ? (" · " + getString(R.string.dirs_added)) : ""));

                    listBox.removeAllViews();
                    if (parent != null && !parent.isEmpty()) {
                        TextView upBtn = makeActionBtn(getString(R.string.action_up_dir), C_AMBER_BG, C_AMBER, C_AMBER_BORDER);
                        LinearLayout.LayoutParams ulp = new LinearLayout.LayoutParams(
                                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
                        ulp.bottomMargin = dp(6);
                        upBtn.setLayoutParams(ulp);
                        upBtn.setOnClickListener(v -> {
                            activePath[0] = parent;
                            loader[0].run();
                        });
                        listBox.addView(upBtn);
                    }

                    JSONArray subdirs = res.json.optJSONArray("subdirs");
                    if (subdirs == null || subdirs.length() == 0) {
                        TextView none = new TextView(this);
                        none.setText(getString(R.string.dirs_no_subdirs));
                        none.setTextColor(C_MUTED);
                        none.setPadding(dp(4), dp(12), dp(4), dp(12));
                        listBox.addView(none);
                        return;
                    }
                    for (int i = 0; i < subdirs.length(); i++) {
                        JSONObject sd = subdirs.optJSONObject(i);
                        if (sd == null) continue;
                        final String nm = sd.optString("name", "");
                        final String sp = sd.optString("path", "");
                        int cnt = sd.optInt("image_count", 0);
                        boolean cfg = sd.optBoolean("configured", false);

                        LinearLayout row = new LinearLayout(this);
                        row.setOrientation(LinearLayout.HORIZONTAL);
                        row.setGravity(Gravity.CENTER_VERTICAL);
                        row.setBackground(makeRounded(C_SURFACE_ALT, dp(9), dp(1), cfg ? C_GREEN_GLOW : C_BORDER));
                        row.setPadding(dp(10), dp(9), dp(10), dp(9));
                        LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(
                                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
                        rlp.bottomMargin = dp(5);
                        row.setLayoutParams(rlp);

                        LinearLayout info = new LinearLayout(this);
                        info.setOrientation(LinearLayout.VERTICAL);
                        info.setLayoutParams(new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));

                        TextView t1 = new TextView(this);
                        t1.setText(nm);
                        t1.setTextColor(C_TEXT);
                        t1.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13);
                        t1.setTypeface(Typeface.DEFAULT_BOLD);
                        info.addView(t1);

                        TextView t2 = new TextView(this);
                        t2.setText((cnt > 0
                                ? getString(R.string.dirs_images_count, cnt)
                                : getString(R.string.dirs_empty))
                                + (cfg ? (" · " + getString(R.string.dirs_added)) : ""));
                        t2.setTextColor(cnt > 0 ? C_CYAN : C_MUTED);
                        t2.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11);
                        info.addView(t2);
                        row.addView(info);

                        TextView addBtn = makePill(
                                onPick != null
                                        ? getString(R.string.action_select_this_dir)
                                        : getString(cfg ? R.string.dirs_added : R.string.action_add),
                                (onPick == null && cfg) ? C_GREEN_BG : C_CYAN_BG,
                                (onPick == null && cfg) ? C_GREEN : C_CYAN);
                        addBtn.setOnClickListener(v -> {
                            if (dlgRef[0] != null) dlgRef[0].dismiss();
                            if (onPick != null) onPick.onPicked(sp);
                            else addImageDirAction(sp, false);
                        });
                        row.addView(addBtn);

                        row.setOnClickListener(v -> {
                            activePath[0] = sp;
                            loader[0].run();
                        });
                        listBox.addView(row);
                    }
                });
            });
        };

        AlertDialog.Builder dlgBuilder = new AlertDialog.Builder(this)
                .setTitle(getString(R.string.dirs_browse_title))
                .setView(root)
                .setNegativeButton(getString(R.string.action_cancel), null);
        if (onPick != null) {
            dlgBuilder.setPositiveButton(getString(R.string.action_select_this_dir),
                    (d, w) -> onPick.onPicked(activePath[0]));
        } else {
            dlgBuilder.setPositiveButton(getString(R.string.action_add_current_dir),
                    (d, w) -> addImageDirAction(activePath[0], false));
            dlgBuilder.setNeutralButton(getString(R.string.action_set_default),
                    (d, w) -> addImageDirAction(activePath[0], true));
        }
        dlgRef[0] = dlgBuilder.show();
        loader[0].run();
    }

    private void showManualAddDirDialog() {
        LinearLayout box = new LinearLayout(this);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(dp(20), dp(12), dp(20), dp(4));

        EditText ed = new EditText(this);
        ed.setHint("/sdcard/Documents");
        ed.setText("/sdcard/");
        ed.setTextColor(C_TEXT);
        ed.setHintTextColor(C_MUTED);
        ed.setBackground(makeRounded(C_BG, dp(9), dp(1), C_BORDER_STRONG));
        ed.setPadding(dp(10), dp(9), dp(10), dp(9));
        box.addView(ed);

        new AlertDialog.Builder(this)
                .setTitle(getString(R.string.dirs_manual_title))
                .setView(box)
                .setPositiveButton(getString(R.string.action_add), (d, w) -> {
                    String p = ed.getText().toString().trim();
                    if (!p.isEmpty()) addImageDirAction(p, false);
                })
                .setNegativeButton(getString(R.string.action_cancel), null)
                .show();
    }

    private void showCreateImageDialog() {
        LinearLayout box = new LinearLayout(this);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(dp(20), dp(10), dp(20), dp(4));

        TextView l1 = new TextView(this);
        l1.setText(getString(R.string.create_img_filename, mDefaultImageDir));
        l1.setTextColor(C_MUTED);
        l1.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
        box.addView(l1);

        EditText nameEd = new EditText(this);
        nameEd.setText("ghostport_data.img");
        nameEd.setTextColor(C_TEXT);
        box.addView(nameEd);

        TextView l2 = new TextView(this);
        l2.setText("\n" + getString(R.string.create_img_size));
        l2.setTextColor(C_MUTED);
        l2.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
        box.addView(l2);

        EditText sizeEd = new EditText(this);
        sizeEd.setInputType(InputType.TYPE_CLASS_NUMBER);
        sizeEd.setText("256");
        sizeEd.setTextColor(C_TEXT);
        box.addView(sizeEd);

        LinearLayout presetRow = new LinearLayout(this);
        presetRow.setOrientation(LinearLayout.HORIZONTAL);
        for (int mb : new int[]{64, 256, 1024, 4096}) {
            TextView p = makePill(mb >= 1024 ? (mb / 1024) + "GB" : mb + "MB", C_CYAN_BG, C_CYAN);
            LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
            lp.rightMargin = dp(6);
            p.setLayoutParams(lp);
            p.setOnClickListener(v -> sizeEd.setText(String.valueOf(mb)));
            presetRow.addView(p);
        }
        box.addView(presetRow);

        TextView l3 = new TextView(this);
        l3.setText("\n" + getString(R.string.create_img_fs));
        l3.setTextColor(C_MUTED);
        l3.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
        box.addView(l3);

        RadioGroup rgFs = new RadioGroup(this);
        String[][] fss = new String[][]{
                {"fat32", getString(R.string.create_fs_fat32)},
                {"exfat", getString(R.string.create_fs_exfat)},
                {"ext4", getString(R.string.create_fs_ext4)},
                {"raw", getString(R.string.create_fs_raw)}
        };
        for (int i = 0; i < fss.length; i++) {
            RadioButton rb = new RadioButton(this);
            rb.setId(10 + i);
            rb.setText(fss[i][1]);
            rb.setTextColor(C_TEXT);
            rgFs.addView(rb);
        }
        rgFs.check(10);
        box.addView(rgFs);

        new AlertDialog.Builder(this)
                .setTitle(getString(R.string.create_img_title))
                .setView(box)
                .setPositiveButton(getString(R.string.action_create), (d, w) -> {
                    String fn = nameEd.getText().toString().trim();
                    long mb = 256;
                    try { mb = Long.parseLong(sizeEd.getText().toString().trim()); } catch (Exception ignored) {}
                    int selIdx = Math.max(0, Math.min(fss.length - 1, rgFs.getCheckedRadioButtonId() - 10));
                    String fs = fss[selIdx][0];
                    final long finalMb = mb;
                    runAction(getString(R.string.toast_starting),
                            () -> mClient.createImage(fn, finalMb, fs, "GHOSTPORT"));
                })
                .setNegativeButton(getString(R.string.action_cancel), null)
                .show();
    }

    private int findFirstFreeLun() {
        JSONArray active = mLastStatus.optJSONArray("luns");
        boolean[] used = new boolean[8];
        if (active != null) {
            for (int i = 0; i < active.length(); i++) {
                JSONObject o = active.optJSONObject(i);
                if (o != null) {
                    int l = o.optInt("lun", -1);
                    if (l >= 0 && l < 8) used[l] = true;
                }
            }
        }
        for (int i = 0; i < 8; i++) {
            if (!used[i]) return i;
        }
        return 0;
    }

    // ==================== Async Action Helper ====================

    private interface ActionCall {
        DaemonClient.ApiResult run();
    }

    private void runAction(String progressMsg, ActionCall call) {
        if (mDemoMode) {
            toast(getString(R.string.toast_done));
            return;
        }
        if (mBusy) {
            toast(getString(R.string.toast_busy));
            return;
        }
        mBusy = true;
        toast(progressMsg);
        mExec.execute(() -> {
            DaemonClient.ApiResult res = call.run();
            mUi.post(() -> {
                mBusy = false;
                if (res.ok) {
                    toast(getString(R.string.toast_done));
                    refreshAll(false);
                } else {
                    toast(getString(R.string.toast_failed, res.error != null ? res.error : "error"));
                    refreshAll(false);
                }
            });
        });
    }

    // ==================== Light-Mode UI Helpers ====================

    private String formatDriveModeLabel(String dm, boolean ro) {
        if ("ventoy".equals(dm)) {
            return getString(R.string.mode_ventoy_title) + " · "
                    + getString(ro ? R.string.mode_ro_disk : R.string.mode_rw_disk);
        }
        if ("dir_exfat".equals(dm)) {
            return getString(R.string.mode_dir_exfat_title) + " · "
                    + getString(ro ? R.string.mode_ro_disk : R.string.mode_rw_disk);
        }
        if ("dir_fat32".equals(dm)) {
            return getString(R.string.mode_dir_fat32_title) + " · "
                    + getString(ro ? R.string.mode_ro_disk : R.string.mode_rw_disk);
        }
        if ("fat32".equals(dm)) {
            return ro ? getString(R.string.mode_fat32_title)
                    : (getString(R.string.mode_fat32_title) + " · " + getString(R.string.mode_rw_disk));
        }
        if ("dvd".equals(dm)) return getString(R.string.mode_dvd_title);
        return getString(ro ? R.string.mode_ro_disk : R.string.mode_rw_disk);
    }

    private LinearLayout makeCard(int padH, int padV) {
        LinearLayout card = new LinearLayout(this);
        card.setOrientation(LinearLayout.VERTICAL);
        card.setBackground(makeRounded(C_SURFACE, dp(14), dp(1), C_BORDER));
        card.setPadding(padH, padV, padH, padV);
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        lp.bottomMargin = dp(10);
        card.setLayoutParams(lp);
        return card;
    }

    private TextView makeSectionTitle(String text) {
        TextView tv = new TextView(this);
        tv.setText(text);
        tv.setTextColor(C_TEXT);
        tv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 14);
        tv.setTypeface(Typeface.DEFAULT_BOLD);
        return tv;
    }

    private TextView makePill(String text, int bg, int fg) {
        TextView tv = new TextView(this);
        tv.setText(text);
        tv.setTextColor(fg);
        tv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
        tv.setTypeface(Typeface.DEFAULT_BOLD);
        tv.setPadding(dp(12), dp(6), dp(12), dp(6));
        tv.setBackground(makeRounded(bg, dp(16), 0, 0));
        return tv;
    }

    private TextView makePillBordered(String text, int bg, int fg, int stroke) {
        TextView tv = new TextView(this);
        tv.setText(text);
        tv.setTextColor(fg);
        tv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
        tv.setTypeface(Typeface.DEFAULT_BOLD);
        tv.setPadding(dp(11), dp(6), dp(11), dp(6));
        tv.setBackground(makeRounded(bg, dp(16), dp(1), stroke));
        return tv;
    }

    private TextView makeActionBtn(String text, int bg, int fg, int border) {
        TextView tv = new TextView(this);
        tv.setText(text);
        tv.setGravity(Gravity.CENTER);
        tv.setTextColor(fg);
        tv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12.5f);
        tv.setTypeface(Typeface.DEFAULT_BOLD);
        tv.setPadding(dp(8), dp(10), dp(8), dp(10));
        tv.setBackground(makeRounded(bg, dp(10), dp(1), border));
        return tv;
    }

    private TextView makeKeyBtn(String text) {
        TextView tv = new TextView(this);
        tv.setText(text);
        tv.setGravity(Gravity.CENTER);
        tv.setTextColor(C_TEXT);
        tv.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
        tv.setTypeface(Typeface.DEFAULT_BOLD);
        tv.setPadding(dp(4), dp(10), dp(4), dp(10));
        tv.setBackground(makeRounded(C_SURFACE_ALT, dp(9), dp(1), C_BORDER_STRONG));
        return tv;
    }

    private GradientDrawable makeRounded(int fill, int radiusPx, int strokeWidth, int strokeColor) {
        GradientDrawable d = new GradientDrawable();
        d.setColor(fill);
        d.setCornerRadius(radiusPx);
        if (strokeWidth > 0) d.setStroke(strokeWidth, strokeColor);
        return d;
    }

    private int dp(int v) {
        return Math.round(TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, v, getResources().getDisplayMetrics()));
    }

    private void toast(String msg) {
        if (msg == null || msg.isEmpty()) return;
        if (Looper.myLooper() != Looper.getMainLooper()) {
            mUi.post(() -> showToastOnUi(msg));
        } else {
            showToastOnUi(msg);
        }
    }

    private void showToastOnUi(String msg) {
        try {
            if (mActiveToast != null) {
                mActiveToast.cancel();
            }
            mActiveToast = Toast.makeText(this, msg, Toast.LENGTH_SHORT);
            mActiveToast.show();
        } catch (Throwable ignored) {
        }
    }

    private static String formatSize(long bytes) {
        if (bytes >= 1024L * 1024L * 1024L) {
            return String.format(Locale.ROOT, "%.2f GB", bytes / (1024.0 * 1024.0 * 1024.0));
        }
        if (bytes >= 1024L * 1024L) {
            return String.format(Locale.ROOT, "%.1f MB", bytes / (1024.0 * 1024.0));
        }
        if (bytes >= 1024L) {
            return String.format(Locale.ROOT, "%.1f KB", bytes / 1024.0);
        }
        return bytes + " B";
    }

    private static String joinJsonArray(JSONArray arr) {
        if (arr == null) return "";
        StringBuilder sb = new StringBuilder();
        for (int i = 0; i < arr.length(); i++) {
            if (i > 0) sb.append('\n');
            sb.append(arr.optString(i, ""));
        }
        return sb.toString();
    }
}
