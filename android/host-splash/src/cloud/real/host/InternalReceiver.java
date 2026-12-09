package cloud.real.host;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;

/** PING deadline expired and device boot with a session open. */
public class InternalReceiver extends BroadcastReceiver {
    @Override
    public void onReceive(Context c, Intent i) {
        String a = i.getAction() == null ? "" : i.getAction();
        PendingResult r = goAsync();
        new Thread(() -> {
            switch (a) {
                case Session.ACTION_DEADLINE:
                    long deadline = Session.prefs(c).getLong("deadline", 0);
                    if (Session.active(c) && System.currentTimeMillis() >= deadline - 1000) {
                        Session.wipe(c, "sem sinal do agente");
                    }
                    break;
                case Intent.ACTION_LOCKED_BOOT_COMPLETED:
                case Intent.ACTION_BOOT_COMPLETED:
                    if (!Session.rebootedSinceStart(c)) break; // profile just started, not a reboot
                    if (a.equals(Intent.ACTION_BOOT_COMPLETED)) {
                        Session.lockRenterApps(c, "boot");
                        Session.wipe(c, "aparelho reiniciou com sessão aberta");
                        break;
                    }
                    if (Session.isProfile(c)) {
                        // a profile with its own password stays locked after the reboot and does not receive
                        // BOOT_COMPLETED: deletes it right here
                        Session.wipe(c, "aparelho reiniciou com sessão aberta");
                        break;
                    }
                    // before the first unlock: locks the renter's apps right away
                    Session.lockRenterApps(c, "boot (antes do desbloqueio)");
                    break;
            }
            r.finish();
        }).start();
    }
}
