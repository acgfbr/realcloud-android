package cloud.real.host;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.Service;
import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.content.pm.ServiceInfo;
import android.os.IBinder;
import android.util.Log;

/**
 * Runs in the work profile during the session. Keeps the profile's app alive for the safety kill
 * switch and listens to the USB cable: an unplugged cable shortens the deadline to 20 s (Session.usbChanged).
 * The host sees a notification with the work briefcase ("Real Cloud session in progress", text below).
 */
public class SessionService extends Service {
    private static final String CHANNEL = "session";

    private final BroadcastReceiver usb = new BroadcastReceiver() {
        @Override
        public void onReceive(Context c, Intent i) {
            boolean connected = i.getBooleanExtra("connected", false);
            new Thread(() -> Session.usbChanged(getApplicationContext(), connected)).start();
        }
    };

    static void start(Context c) {
        try {
            c.startForegroundService(new Intent(c, SessionService.class));
        } catch (RuntimeException e) {
            Log.e(Session.TAG, "serviço da sessão: " + e);
        }
    }

    static void stop(Context c) {
        c.stopService(new Intent(c, SessionService.class));
    }

    @Override
    public void onCreate() {
        super.onCreate();
        NotificationManager nm = getSystemService(NotificationManager.class);
        nm.createNotificationChannel(new NotificationChannel(CHANNEL, "Sessão", NotificationManager.IMPORTANCE_LOW));
        Notification n = new Notification.Builder(this, CHANNEL)
                .setSmallIcon(android.R.drawable.presence_online)
                .setContentTitle("Sessão Real Cloud em andamento")
                .setContentText("Celular alugado. Session in progress.")
                .setOngoing(true)
                .build();
        startForeground(1, n, ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE);
        registerReceiver(usb, new IntentFilter(Session.USB_STATE), RECEIVER_EXPORTED);
        Log.i(Session.TAG, "serviço da sessão no perfil iniciado");
    }

    @Override
    public int onStartCommand(Intent intent, int flags, int startId) {
        return START_STICKY;
    }

    @Override
    public void onDestroy() {
        unregisterReceiver(usb);
        super.onDestroy();
    }

    @Override
    public IBinder onBind(Intent intent) {
        return null;
    }
}
