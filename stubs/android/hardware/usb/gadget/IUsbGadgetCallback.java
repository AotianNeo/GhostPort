package android.hardware.usb.gadget;

import android.os.Binder;
import android.os.IInterface;
import android.os.RemoteException;

public interface IUsbGadgetCallback extends IInterface {
    void setCurrentUsbFunctionsCb(long functions, int status, long transactionId) throws RemoteException;
    void getCurrentUsbFunctionsCb(long functions, int status, long transactionId) throws RemoteException;
    void getUsbSpeedCb(int speed, long transactionId) throws RemoteException;
    void resetCb(int status, long transactionId) throws RemoteException;
    int getInterfaceVersion() throws RemoteException;
    String getInterfaceHash() throws RemoteException;

    abstract class Stub extends Binder implements IUsbGadgetCallback {
        @Override
        public android.os.IBinder asBinder() { return this; }
    }
}
