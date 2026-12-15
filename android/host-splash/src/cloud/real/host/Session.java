package cloud.real.host;

import android.app.AlarmManager;
import android.app.PendingIntent;
import android.app.admin.DevicePolicyManager;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.content.pm.PackageManager;
import android.os.Build;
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
 * Session state on the device and the safety switch.
 *
 * The agent (on the host's computer) opens the session saying which apps belong to the renter and which
 * of the host's apps stay paused, and then sends a PING every few seconds. If the PING stops for longer
 * than the deadline (unplugged, computer turned off) or the device reboots with a session open, this app
 * wipes the data of the renter's apps (logins included) and re-enables the host's apps. It works without
 * internet and without the agent: the state lives in the device's protected storage, readable before the
 * first unlock.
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

    /** Device administrator (old model) or work profile owner (new model). */
    static boolean isOwner(Context c) {
        DevicePolicyManager d = dpm(c);
        return d.isDeviceOwnerApp(c.getPackageName()) || d.isProfileOwnerApp(c.getPackageName());
    }

    static boolean isDeviceOwner(Context c) {
        return dpm(c).isDeviceOwnerApp(c.getPackageName());
    }

    /** This instance of the app owns a work profile (the renter's space). */
    static boolean isProfile(Context c) {
        return dpm(c).isProfileOwnerApp(c.getPackageName()) && c.getSystemService(UserManager.class).isManagedProfile();
    }

    static List<String> list(String csv) {
        List<String> out = new ArrayList<>();
        if (csv == null) return out;
        for (String s : csv.split(",")) if (!s.trim().isEmpty()) out.add(s.trim());
        return out;
    }

    /** Opens the session; returns the apps Android wouldn't let us pause (the agent's watcher handles them). */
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
     * Renter profile: nothing crosses between the profile and the host's side (clipboard,
     * sharing, contacts, links). Accounts (Google sign-in) are allowed inside the profile.
     *
     * Restrictions on the whole profile (0.23), checked by the agent before and after installing a renter's
     * APK (agent/apklockdown.go). All of them can be set by the owner of a regular work profile
     * (UserRestrictionsUtils.canProfileOwnerChange, Android 12 to 16):
     *  - DISALLOW_INSTALL_UNKNOWN_SOURCES: no app in the profile installs another ("Unknown sources
     *    exclude adb": the agent's pm install keeps working);
     *  - DISALLOW_CONFIG_VPN: no VPN in the profile (also prevents a VPN from coming up);
     *  - DISALLOW_CONFIG_CREDENTIALS: no user-installed certificates;
     *  - DISALLOW_OUTGOING_CALLS: Telecom ignores it in a work profile, but AppOpsService applies
     *    the restriction to the profile's call-log app ops.
     * Not possible: DISALLOW_SMS (device owner / main user's profile only) and
     * DISALLOW_DEBUGGING_FEATURES (would take adb away from the agent for this profile).
     * Each one in a try: a refusal from Android must not stop the session from opening (the agent checks and,
     * if any is missing, only rejects the renter's own APK).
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
            // empty list: only the system's accessibility services can be enabled in the profile
            d.setPermittedAccessibilityServices(a, new ArrayList<>());
        } catch (RuntimeException e) {
            Log.w(TAG, "acessibilidade: " + e);
        }
        d.setCrossProfileCallerIdDisabled(a, true);
        d.setCrossProfileContactsSearchDisabled(a, true);
        d.setBluetoothContactSharingDisabled(a, true);
        // POST_NOTIFICATIONS exists from Android 13 on. On Android 10 (Galaxy S9+, 15/12/2026),
        // granting a permission the system does not know never answers: setPermissionGrantState
        // waits forever, the broadcast times out (ANR) and the session cannot open.
        if (Build.VERSION.SDK_INT >= 33) {
            d.setPermissionGrantState(a, c.getPackageName(), "android.permission.POST_NOTIFICATIONS",
                    DevicePolicyManager.PERMISSION_GRANT_STATE_GRANTED);
        }
    }

    /**
     * Renter's APK (0.23): the profile owner denies the permissions the agent asks for. They stay
     * POLICY_FIXED (neither the permission screen nor Settings can grant them). Work profile only.
     * Returns "locked=a,b;failed=c".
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

    /** How many times the phone has booted since the factory reset (-1 if Android doesn't report it). */
    static int bootCount(Context c) {
        try {
            return android.provider.Settings.Global.getInt(c.getContentResolver(), android.provider.Settings.Global.BOOT_COUNT);
        } catch (Exception e) {
            return -1;
        }
    }

    /**
     * The boot notice also arrives when a new work profile starts (the phone didn't
     * reboot). It only counts as a reboot if the boot count changed since the session was opened.
     */
    static boolean rebootedSinceStart(Context c) {
        int saved = prefs(c).getInt("bootCount", -1);
        int now = bootCount(c);
        return saved < 0 || now < 0 || now != saved;
    }

    /** Renews the deadline. Returns "active" or "inactive" (the session was already wiped here). */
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
        // canScheduleExactAlarms exists from Android 12 on; before it, exact alarms need no grant
        if (Build.VERSION.SDK_INT < 31 || am.canScheduleExactAlarms()) {
            am.setExactAndAllowWhileIdle(AlarmManager.RTC_WAKEUP, deadline, pi);
        } else {
            am.setAndAllowWhileIdle(AlarmManager.RTC_WAKEUP, deadline, pi);
        }
    }

    static final long USB_GRACE_MS = 20_000;
    static final String USB_STATE = "android.hardware.usb.action.USB_STATE";

    /**
     * Data cable pulled with a session open: shortens the deadline to 20 s. If the cable comes back and the agent
     * sends a PING before then, the deadline returns to normal; otherwise it wipes as with the regular deadline. Only
     * applies if the session started with the cable plugged in (an agent over Wi-Fi doesn't depend on the cable).
     */
    /** Returns true if the cable is pulled in a session that depends on it (the splash turns red). */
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

    /** Normal end: re-enables the host's apps and forgets the session. The agent cleans the data. */
    static void end(Context c) {
        SessionService.stop(c);
        unsuspend(c);
        clear(c);
        Log.i(TAG, "sessão encerrada pelo agente");
    }

    /** Deadline expired or rebooted with a session open: wipes the renter's apps. */
    static void wipe(Context c, String reason) {
        SharedPreferences p = prefs(c);
        if (!p.getBoolean("active", false)) return;
        List<String> renter = list(p.getString("renter", ""));
        if (isProfile(c)) {
            // work profile: deletes the whole profile (apps, logins, accounts, files) at once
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

    /** On boot: pauses the renter's apps right away, until they can be wiped. */
    static void lockRenterApps(Context c, String when) {
        if (!active(c) || !isOwner(c)) return;
        List<String> renter = list(prefs(c).getString("renter", ""));
        String[] failed = dpm(c).setPackagesSuspended(admin(c), renter.toArray(new String[0]), true);
        prefs(c).edit().putString("renterLocked", TextUtils.join(",", renter)).commit();
        Log.w(TAG, when + ": apps do locatário pausados até o apagão " + renter + (failed.length > 0 ? " (falhou: " + Arrays.toString(failed) + ")" : ""));
    }

    /** Splash as the home screen during the session (the administrator's fixed preference). */
    static void setHome(Context c, boolean on) {
        if (!isDeviceOwner(c)) return; // in the profile model, the host's home screen isn't ours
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

    /** Leaves the program: the host gets the device back without an administrator. Only with no session open. */
    static String unenroll(Context c) {
        if (active(c)) return "busy";
        if (!isOwner(c)) return "not-owner";
        setHome(c, false);
        dpm(c).clearDeviceOwnerApp(c.getPackageName());
        dpm(c).removeActiveAdmin(admin(c)); // otherwise Android still blocks the uninstall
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
