package cloud.real.host;

import android.app.AlarmManager;
import android.app.PendingIntent;
import android.app.admin.DevicePolicyManager;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.content.pm.PackageManager;
import android.os.UserManager;
import android.content.SharedPreferences;
import android.text.TextUtils;
import android.util.Log;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;

/**
 * Estado da sessão no aparelho e o interruptor de segurança.
 *
 * O agente (no computador do host) abre a sessão dizendo quais apps são do locatário e quais apps
 * do host ficam pausados, e depois manda PING a cada poucos segundos. Se o PING parar por mais que
 * o prazo (desplugou, computador desligou) ou o aparelho reiniciar com sessão aberta, este app
 * apaga os dados dos apps do locatário (logins inclusos) e reativa os apps do host. Funciona sem
 * internet e sem o agente: o estado fica no armazenamento protegido do aparelho, legível antes do
 * primeiro desbloqueio.
 */
final class Session {
    static final String TAG = "RealCloudHost";
    static final String ACTION_DEADLINE = "cloud.real.host.DEADLINE";

    private Session() {}

    static SharedPreferences prefs(Context c) {
        return c.createDeviceProtectedStorageContext().getSharedPreferences("session", Context.MODE_PRIVATE);
    }

    static boolean active(Context c) {
        return prefs(c).getBoolean("active", false);
    }

    static long since(Context c) {
        return prefs(c).getLong("since", 0);
    }

    static long wipedAt(Context c) {
        return prefs(c).getLong("wipedAt", 0);
    }

    static ComponentName admin(Context c) {
        return new ComponentName(c, AdminReceiver.class);
    }

    static DevicePolicyManager dpm(Context c) {
        return c.getSystemService(DevicePolicyManager.class);
    }

    /** Administrador do aparelho (modelo antigo) ou dono do perfil de trabalho (modelo novo). */
    static boolean isOwner(Context c) {
        DevicePolicyManager d = dpm(c);
        return d.isDeviceOwnerApp(c.getPackageName()) || d.isProfileOwnerApp(c.getPackageName());
    }

    static boolean isDeviceOwner(Context c) {
        return dpm(c).isDeviceOwnerApp(c.getPackageName());
    }

    /** Esta instância do app é dona de um perfil de trabalho (o espaço do locatário). */
    static boolean isProfile(Context c) {
        return dpm(c).isProfileOwnerApp(c.getPackageName()) && c.getSystemService(UserManager.class).isManagedProfile();
    }

    static List<String> list(String csv) {
        List<String> out = new ArrayList<>();
        if (csv == null) return out;
        for (String s : csv.split(",")) if (!s.trim().isEmpty()) out.add(s.trim());
        return out;
    }

    /** Abre a sessão; devolve os apps que o Android não deixou pausar (o vigia do agente cuida). */
    static String start(Context c, String session, List<String> renter, List<String> suspend, long timeoutMs, long since) {
        List<String> failed = new ArrayList<>();
        if (isOwner(c) && !suspend.isEmpty()) {
            failed.addAll(Arrays.asList(dpm(c).setPackagesSuspended(admin(c), suspend.toArray(new String[0]), true)));
        }
        List<String> suspended = new ArrayList<>(suspend);
        suspended.removeAll(failed);
        prefs(c).edit()
                .putBoolean("active", true)
                .putString("session", session)
                .putString("renter", TextUtils.join(",", renter))
                .putString("suspended", TextUtils.join(",", suspended))
                .putLong("timeout", timeoutMs)
                .putLong("since", since)
                .putInt("bootCount", bootCount(c))
                .commit();
        Intent usb = c.getApplicationContext().registerReceiver(null, new IntentFilter(USB_STATE), Context.RECEIVER_EXPORTED);
        if (usb != null && usb.getBooleanExtra("connected", false)) prefs(c).edit().putBoolean("usbArmed", true).commit();
        setHome(c, true);
        if (isProfile(c)) lockDownProfile(c);
        ping(c);
        if (isProfile(c)) SessionService.start(c);
        Log.i(TAG, "sessão " + session + " aberta: " + renter.size() + " apps do locatário, " + suspended.size() + " pausados, prazo " + timeoutMs / 1000 + " s");
        return TextUtils.join(",", failed);
    }

    /**
     * Perfil do locatário: nada passa entre o perfil e o lado do host (área de transferência,
     * compartilhar, contatos, links). Contas (login com Google) ficam liberadas dentro do perfil.
     *
     * Restrições do perfil inteiro (0.23), conferidas pelo agente antes e depois de instalar um APK
     * de quem aluga (agent/apklockdown.go). Todas podem ser postas pelo dono de um perfil de trabalho
     * comum (UserRestrictionsUtils.canProfileOwnerChange, Android 12 a 16):
     *  - DISALLOW_INSTALL_UNKNOWN_SOURCES: nenhum app do perfil instala outro ("Unknown sources
     *    exclude adb": o pm install do agente continua funcionando);
     *  - DISALLOW_CONFIG_VPN: nada de VPN no perfil (também impede VPN de subir);
     *  - DISALLOW_CONFIG_CREDENTIALS: nada de certificado instalado pelo usuário;
     *  - DISALLOW_OUTGOING_CALLS: o Telecom ignora num perfil de trabalho, mas o AppOpsService aplica
     *    a restrição às app ops de registro de chamadas do perfil.
     * Não dá: DISALLOW_SMS (só dono do aparelho / perfil do usuário principal) e
     * DISALLOW_DEBUGGING_FEATURES (tiraria o adb do agente deste perfil).
     * Cada uma em try: uma recusa do Android não pode impedir a sessão de abrir (o agente confere e,
     * faltando alguma, só recusa o APK próprio).
     */
    private static void lockDownProfile(Context c) {
        DevicePolicyManager d = dpm(c);
        ComponentName a = admin(c);
        d.clearCrossProfileIntentFilters(a);
        d.addUserRestriction(a, UserManager.DISALLOW_CROSS_PROFILE_COPY_PASTE);
        d.addUserRestriction(a, UserManager.DISALLOW_SHARE_INTO_MANAGED_PROFILE);
        for (String r : new String[] {UserManager.DISALLOW_INSTALL_UNKNOWN_SOURCES, UserManager.DISALLOW_CONFIG_VPN,
                UserManager.DISALLOW_CONFIG_CREDENTIALS, UserManager.DISALLOW_OUTGOING_CALLS}) {
            try {
                d.addUserRestriction(a, r);
            } catch (RuntimeException e) {
                Log.w(TAG, "restrição " + r + ": " + e);
            }
        }
        try {
            // lista vazia: só os serviços de acessibilidade do sistema podem ser ligados no perfil
            d.setPermittedAccessibilityServices(a, new ArrayList<>());
        } catch (RuntimeException e) {
            Log.w(TAG, "acessibilidade: " + e);
        }
        d.setCrossProfileCallerIdDisabled(a, true);
        d.setCrossProfileContactsSearchDisabled(a, true);
        d.setBluetoothContactSharingDisabled(a, true);
        d.setPermissionGrantState(a, c.getPackageName(), "android.permission.POST_NOTIFICATIONS",
                DevicePolicyManager.PERMISSION_GRANT_STATE_GRANTED);
    }

    /**
     * APK de quem aluga (0.23): nega pelo dono do perfil as permissões que o agente pede. Fica
     * POLICY_FIXED (nem a tela de permissão nem Configurações liberam). Só no perfil de trabalho.
     * Devolve "locked=a,b;failed=c".
     */
    static String lockApp(Context c, String pkg, List<String> perms) {
        if (!isProfile(c) || pkg == null || pkg.isEmpty() || pkg.equals(c.getPackageName())) return "not-profile";
        List<String> ok = new ArrayList<>();
        List<String> bad = new ArrayList<>();
        for (String p : perms) {
            boolean r;
            try {
                r = dpm(c).setPermissionGrantState(admin(c), pkg, p, DevicePolicyManager.PERMISSION_GRANT_STATE_DENIED);
            } catch (RuntimeException e) {
                Log.w(TAG, "negar " + p + " para " + pkg + ": " + e);
                r = false;
            }
            (r ? ok : bad).add(p);
        }
        Log.i(TAG, "APK " + pkg + ": negadas " + ok + (bad.isEmpty() ? "" : ", falharam " + bad));
        return "locked=" + TextUtils.join(",", ok) + ";failed=" + TextUtils.join(",", bad);
    }

    /** Quantas vezes o celular ligou desde o reset de fábrica (-1 se o Android não informar). */
    static int bootCount(Context c) {
        try {
            return android.provider.Settings.Global.getInt(c.getContentResolver(), android.provider.Settings.Global.BOOT_COUNT);
        } catch (Exception e) {
            return -1;
        }
    }

    /**
     * O aviso de boot também chega quando um perfil de trabalho novo inicia (o celular não
     * reiniciou). Só conta como reinício se a contagem de boots mudou desde a abertura da sessão.
     */
    static boolean rebootedSinceStart(Context c) {
        int saved = prefs(c).getInt("bootCount", -1);
        int now = bootCount(c);
        return saved < 0 || now < 0 || now != saved;
    }

    /** Renova o prazo. Devolve "active" ou "inactive" (sessão já foi apagada aqui). */
    static String ping(Context c) {
        SharedPreferences p = prefs(c);
        if (!p.getBoolean("active", false)) return "inactive";
        long deadline = System.currentTimeMillis() + p.getLong("timeout", 300_000);
        p.edit().putLong("deadline", deadline).apply();
        schedule(c, deadline);
        return "active";
    }

    private static void schedule(Context c, long deadline) {
        AlarmManager am = c.getSystemService(AlarmManager.class);
        PendingIntent pi = deadlineIntent(c);
        if (am.canScheduleExactAlarms()) {
            am.setExactAndAllowWhileIdle(AlarmManager.RTC_WAKEUP, deadline, pi);
        } else {
            am.setAndAllowWhileIdle(AlarmManager.RTC_WAKEUP, deadline, pi);
        }
    }

    static final long USB_GRACE_MS = 20_000;
    static final String USB_STATE = "android.hardware.usb.action.USB_STATE";

    /**
     * Cabo de dados solto com sessão aberta: encurta o prazo para 20 s. Se o cabo voltar e o agente
     * mandar PING antes disso, o prazo volta ao normal; senão apaga como no prazo comum. Só vale se
     * a sessão começou com o cabo ligado (agente por Wi-Fi não depende de cabo).
     */
    /** Devolve true se o cabo está solto numa sessão que depende dele (a splash fica vermelha). */
    static boolean usbChanged(Context c, boolean connected) {
        SharedPreferences p = prefs(c);
        if (!p.getBoolean("active", false)) return false;
        if (connected) {
            if (!p.getBoolean("usbArmed", false)) p.edit().putBoolean("usbArmed", true).commit();
            return false;
        }
        if (!p.getBoolean("usbArmed", false)) return false;
        long deadline = System.currentTimeMillis() + USB_GRACE_MS;
        if (deadline < p.getLong("deadline", Long.MAX_VALUE)) {
            p.edit().putLong("deadline", deadline).commit();
            schedule(c, deadline);
            Log.w(TAG, "cabo USB desconectado: apaga em " + USB_GRACE_MS / 1000 + " s se o agente não voltar");
        }
        return true;
    }

    /** Fim normal: reativa os apps do host e esquece a sessão. Os dados o agente limpa. */
    static void end(Context c) {
        SessionService.stop(c);
        unsuspend(c);
        clear(c);
        Log.i(TAG, "sessão encerrada pelo agente");
    }

    /** Prazo estourou ou reiniciou com sessão aberta: apaga os apps do locatário. */
    static void wipe(Context c, String reason) {
        SharedPreferences p = prefs(c);
        if (!p.getBoolean("active", false)) return;
        List<String> renter = list(p.getString("renter", ""));
        if (isProfile(c)) {
            // perfil de trabalho: apaga o perfil inteiro (apps, logins, contas, arquivos) de uma vez
            Log.w(TAG, "interruptor de segurança (" + reason + "): apagando o perfil do locatário");
            p.edit().putLong("wipedAt", System.currentTimeMillis()).putString("wipeReason", reason).commit();
            dpm(c).wipeData(0);
            return;
        }
        Log.w(TAG, "interruptor de segurança (" + reason + "): apagando " + renter);
        if (isDeviceOwner(c)) {
            DevicePolicyManager dpm = dpm(c);
            CountDownLatch done = new CountDownLatch(renter.size());
            for (String pkg : renter) {
                try {
                    dpm.clearApplicationUserData(admin(c), pkg, Executors.newSingleThreadExecutor(), (packageName, ok) -> {
                        Log.w(TAG, "dados de " + packageName + (ok ? " apagados" : ": falhou"));
                        done.countDown();
                    });
                } catch (RuntimeException e) {
                    Log.e(TAG, "apagar " + pkg + ": " + e);
                    done.countDown();
                }
            }
            try {
                done.await(20, TimeUnit.SECONDS);
            } catch (InterruptedException ignored) {
            }
        }
        unsuspend(c);
        clear(c);
        p.edit().putLong("wipedAt", System.currentTimeMillis()).putString("wipeReason", reason).commit();
        c.sendBroadcast(new Intent(SplashActivity.ACTION_FINISH).setPackage(c.getPackageName()));
    }

    /** No boot: pausa os apps do locatário na hora, até conseguir apagar. */
    static void lockRenterApps(Context c, String when) {
        if (!active(c) || !isOwner(c)) return;
        List<String> renter = list(prefs(c).getString("renter", ""));
        String[] failed = dpm(c).setPackagesSuspended(admin(c), renter.toArray(new String[0]), true);
        prefs(c).edit().putString("renterLocked", TextUtils.join(",", renter)).commit();
        Log.w(TAG, when + ": apps do locatário pausados até o apagão " + renter + (failed.length > 0 ? " (falhou: " + Arrays.toString(failed) + ")" : ""));
    }

    /** Splash como tela inicial durante a sessão (preferência fixa do administrador). */
    static void setHome(Context c, boolean on) {
        if (!isDeviceOwner(c)) return; // no modelo de perfil, a tela inicial do host não é nossa
        ComponentName alias = new ComponentName(c, c.getPackageName() + ".HomeAlias");
        c.getPackageManager().setComponentEnabledSetting(alias,
                on ? PackageManager.COMPONENT_ENABLED_STATE_ENABLED : PackageManager.COMPONENT_ENABLED_STATE_DISABLED,
                PackageManager.DONT_KILL_APP);
        if (on) {
            IntentFilter f = new IntentFilter(Intent.ACTION_MAIN);
            f.addCategory(Intent.CATEGORY_HOME);
            f.addCategory(Intent.CATEGORY_DEFAULT);
            dpm(c).addPersistentPreferredActivity(admin(c), f, alias);
        } else {
            dpm(c).clearPackagePersistentPreferredActivities(admin(c), c.getPackageName());
        }
    }

    /** Sai do programa: o host volta a ter o aparelho sem administrador. Só sem sessão aberta. */
    static String unenroll(Context c) {
        if (active(c)) return "busy";
        if (!isOwner(c)) return "not-owner";
        setHome(c, false);
        dpm(c).clearDeviceOwnerApp(c.getPackageName());
        dpm(c).removeActiveAdmin(admin(c)); // senão o Android ainda bloqueia a desinstalação
        Log.i(TAG, "administrador removido (descadastro do host)");
        return "ok";
    }

    private static void unsuspend(Context c) {
        SharedPreferences p = prefs(c);
        List<String> all = list(p.getString("suspended", ""));
        all.addAll(list(p.getString("renterLocked", "")));
        if (isOwner(c) && !all.isEmpty()) {
            dpm(c).setPackagesSuspended(admin(c), all.toArray(new String[0]), false);
        }
    }

    private static void clear(Context c) {
        setHome(c, false);
        c.getSystemService(AlarmManager.class).cancel(deadlineIntent(c));
        prefs(c).edit().remove("active").remove("session").remove("renter").remove("suspended")
                .remove("renterLocked").remove("deadline").remove("since").remove("usbArmed").commit();
    }

    private static PendingIntent deadlineIntent(Context c) {
        Intent i = new Intent(c, InternalReceiver.class).setAction(ACTION_DEADLINE);
        return PendingIntent.getBroadcast(c, 0, i, PendingIntent.FLAG_IMMUTABLE | PendingIntent.FLAG_UPDATE_CURRENT);
    }
}
