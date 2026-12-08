package android.hardware.usb;

import android.os.IBinder;
import android.os.IInterface;
import android.os.RemoteException;

public interface IUsbManager extends IInterface {
    long getCurrentFunctions() throws RemoteException;
    void setCurrentFunctions(long functions, int operationId) throws RemoteException;

    abstract class Stub extends android.os.Binder implements IUsbManager {
        public static IUsbManager asInterface(IBinder obj) { return null; }
    }
}
