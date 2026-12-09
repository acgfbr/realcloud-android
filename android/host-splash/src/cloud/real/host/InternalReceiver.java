package cloud.real.host;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;

/** Prazo do PING estourado e boot do aparelho com sessão aberta. */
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
                    if (!Session.rebootedSinceStart(c)) break; // perfil recém-iniciado, não reinício
                    if (a.equals(Intent.ACTION_BOOT_COMPLETED)) {
                        Session.lockRenterApps(c, "boot");
                        Session.wipe(c, "aparelho reiniciou com sessão aberta");
                        break;
                    }
                    if (Session.isProfile(c)) {
                        // perfil com senha própria fica travado depois do reboot e não recebe o
                        // BOOT_COMPLETED: apaga já aqui
                        Session.wipe(c, "aparelho reiniciou com sessão aberta");
                        break;
                    }
                    // antes do primeiro desbloqueio: tranca os apps do locatário na hora
                    Session.lockRenterApps(c, "boot (antes do desbloqueio)");
                    break;
            }
            r.finish();
        }).start();
    }
}
