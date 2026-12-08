package android.net;

import java.util.concurrent.Executor;

public class TetheringManager {
    public static final int TETHERING_WIFI = 0;
    public static final int TETHERING_USB = 1;
    public static final int TETHERING_NCM = 4;

    public interface StartTetheringCallback {
        default void onTetheringStarted() {}
        default void onTetheringFailed(int error) {}
    }

    public void startTethering(int type, Executor executor, StartTetheringCallback callback) {}
    public void stopTethering(int type) {}
}
