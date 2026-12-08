package io.ghostport.app;

import android.app.PendingIntent;
import android.content.Context;
import android.content.Intent;
import android.os.Build;
import android.service.quicksettings.Tile;
import android.service.quicksettings.TileService;

import org.json.JSONArray;
import org.json.JSONObject;

import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;

/**
 * Quick Settings Tile showing live GhostPort USB mode, Precision HID state, and mounted LUN count.
 * 100% localized via R.string.* with in-app language preference support.
 */
public final class GhostPortTileService extends TileService {
    private final ExecutorService exec = Executors.newSingleThreadExecutor();

    @Override
    protected void attachBaseContext(Context newBase) {
        super.attachBaseContext(MainActivity.wrapLocaleContext(newBase, null));
    }

    @Override
    public void onStartListening() {
        super.onStartListening();
        refreshTile();
    }

    @Override
    public void onDestroy() {
        super.onDestroy();
        exec.shutdownNow();
    }

    @Override
    public void onClick() {
        super.onClick();
        Intent intent = new Intent(this, MainActivity.class);
        intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK | Intent.FLAG_ACTIVITY_SINGLE_TOP);
        if (Build.VERSION.SDK_INT >= 34) {
            PendingIntent pi = PendingIntent.getActivity(
                    this, 0, intent, PendingIntent.FLAG_UPDATE_CURRENT | PendingIntent.FLAG_IMMUTABLE);
            startActivityAndCollapse(pi);
        } else {
            @SuppressWarnings("deprecation")
            Runnable r = () -> startActivityAndCollapse(intent);
            r.run();
        }
    }

    private void refreshTile() {
        exec.execute(() -> {
            DaemonClient client = new DaemonClient(getApplicationContext());
            DaemonClient.ApiResult res = client.getStatus();
            Tile tile = getQsTile();
            if (tile == null) return;
            tile.setLabel(getString(R.string.tile_label));
            if (!res.ok || res.json == null) {
                tile.setState(Tile.STATE_INACTIVE);
                tile.setSubtitle(getString(R.string.status_offline));
            } else {
                JSONObject j = res.json;
                String mode = j.optString("active_mode", "charging");
                JSONArray luns = j.optJSONArray("luns");
                int lunCount = luns != null ? luns.length() : 0;
                boolean hid = j.optBoolean("hid_active", false);
                String hidMode = j.optString("hid_mode", "mouse");

                if (lunCount > 0 && hid) {
                    tile.setState(Tile.STATE_ACTIVE);
                    tile.setSubtitle(getString(R.string.status_mounted_n, lunCount) + " · " + hidStatusLabel(hidMode));
                } else if (lunCount > 0) {
                    tile.setState(Tile.STATE_ACTIVE);
                    tile.setSubtitle(getString(R.string.status_mounted_n, lunCount));
                } else if (hid) {
                    tile.setState(Tile.STATE_ACTIVE);
                    tile.setSubtitle(hidStatusLabel(hidMode));
                } else if ("rndis".equals(mode)) {
                    tile.setState(Tile.STATE_ACTIVE);
                    String ip = j.optString("rndis_ip", "");
                    tile.setSubtitle(ip.isEmpty()
                            ? getString(R.string.status_rndis)
                            : getString(R.string.status_rndis) + " " + ip);
                } else if ("ncm".equals(mode)) {
                    tile.setState(Tile.STATE_ACTIVE);
                    String ip = j.optString("ncm_ip", "");
                    tile.setSubtitle(ip.isEmpty()
                            ? getString(R.string.status_ncm)
                            : getString(R.string.status_ncm) + " " + ip);
                } else if ("mtp".equals(mode)) {
                    tile.setState(Tile.STATE_ACTIVE);
                    tile.setSubtitle(getString(R.string.status_mtp));
                } else if ("ptp".equals(mode)) {
                    tile.setState(Tile.STATE_ACTIVE);
                    tile.setSubtitle(getString(R.string.status_ptp));
                } else {
                    tile.setState(Tile.STATE_INACTIVE);
                    tile.setSubtitle(j.optBoolean("charge_suspended", false)
                            ? getString(R.string.status_charge_paused)
                            : getString(R.string.status_charging));
                }
            }
            tile.updateTile();
        });
    }

    private String hidStatusLabel(String hidMode) {
        if ("ptp".equals(hidMode)) return getString(R.string.status_hid_ptp);
        if ("apple".equals(hidMode)) return getString(R.string.status_hid_apple);
        return getString(R.string.status_hid_mouse);
    }
}
