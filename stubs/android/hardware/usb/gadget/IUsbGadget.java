package android.hardware.usb.gadget;

import android.os.IBinder;
import android.os.IInterface;
import android.os.RemoteException;

public interface IUsbGadget extends IInterface {
    void setCurrentUsbFunctions(long functions, IUsbGadgetCallback callback, long timeout, long transactionId) throws RemoteException;

    abstract class Stub extends android.os.Binder implements IUsbGadget {
        public static IUsbGadget asInterface(IBinder obj) { return null; }
    }
}
