package cloud.real.host;

import android.app.admin.DevicePolicyManager;
import android.content.Context;
import android.content.Intent;
import android.net.LocalSocket;
import android.net.LocalSocketAddress;
import android.net.VpnService;
import android.os.ParcelFileDescriptor;
import android.util.Log;

import java.io.FileDescriptor;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;

/**
 * The renter's network: every connection of the work profile goes out through the renter's proxy,
 * never through the host's internet (Wi-Fi or mobile data at the host's home).
 *
 * The agent sends PROXY_SET with the proxy URL; this app (owner of the profile) stores it and makes
 * itself the profile's always-on VPN with lockdown (DevicePolicyManager.setAlwaysOnVpnPackage). With
 * lockdown, if the VPN is down the profile has no network at all, so nothing leaks to the host's IP.
 * DISALLOW_CONFIG_VPN stays on: it does not stop an always-on VPN set by the profile owner.
 *
 * The packets are handled by librealtun.so (android/realtun, Go): this service hands it the TUN fd over
 * an abstract unix socket and it sends each TCP connection through the proxy (DNS as DNS-over-TCP).
 * The app's own uid is left out of the VPN, so realtun's connections to the proxy use the phone's
 * network (the VPN app is exempt from lockdown).
 */
public class ProxyVpn extends VpnService {
    private static final String TAG = Session.TAG;
    private static ParcelFileDescriptor tun;
    private static Process proc;
    private static LocalSocket ctl;
    private static String running = "";

    /** PROXY_SET: socks5://user:pass@host:port or http://... ; empty clears it. */
    static String set(Context c, String url) {
        if (!Session.isProfile(c)) return "not-profile";
        url = url == null ? "" : url.trim();
        if (!url.isEmpty() && !url.matches("^(socks5|http)://[^\\s]+:\\d+$")) return "bad-url";
        Session.prefs(c).edit().putString("proxy", url).commit();
        DevicePolicyManager d = Session.dpm(c);
        try {
            if (url.isEmpty()) {
                d.setAlwaysOnVpnPackage(Session.admin(c), null, false);
                stopTunnel();
                return "cleared";
            }
            d.setAlwaysOnVpnPackage(Session.admin(c), c.getPackageName(), true);
        } catch (Exception e) {
            Log.w(TAG, "always-on VPN", e);
            return "vpn-refused " + e.getClass().getSimpleName();
        }
        // Already running with another proxy: restart with the new one.
        c.startService(new Intent(c, ProxyVpn.class).setAction("restart"));
        return "ok";
    }

    static String state(Context c) {
        return tun != null && proc != null && proc.isAlive() ? "up" : "down";
    }

    @Override
    public int onStartCommand(Intent intent, int flags, int startId) {
        new Thread(this::startTunnel).start();
        return START_STICKY;
    }

    @Override
    public void onRevoke() {
        stopTunnel();
        super.onRevoke();
    }

    @Override
    public void onDestroy() {
        stopTunnel();
        super.onDestroy();
    }

    private synchronized void startTunnel() {
        String url = Session.prefs(this).getString("proxy", "");
        if (url.isEmpty()) {
            stopSelf();
            return;
        }
        if (url.equals(running) && tun != null && proc != null && proc.isAlive()) return;
        stopTunnel();
        try {
            Builder b = new Builder()
                    .setSession("Real Cloud")
                    .setMtu(1500)
                    .addAddress("10.233.0.2", 32)
                    .addRoute("0.0.0.0", 0)
                    .addDnsServer("1.1.1.1")
                    .addDnsServer("8.8.8.8")
                    .addDisallowedApplication(getPackageName());
            // No IPv6 address: apps only see IPv4 (the proxies are IPv4) and lockdown blocks IPv6.
            tun = b.establish();
            if (tun == null) {
                Log.w(TAG, "VPN not prepared");
                return;
            }
            String name = "realtun-" + android.os.Process.myPid();
            proc = new ProcessBuilder(getApplicationInfo().nativeLibraryDir + "/librealtun.so", "-sock", name)
                    .redirectErrorStream(true).start();
            OutputStream in = proc.getOutputStream();
            in.write((url + "\n").getBytes(StandardCharsets.UTF_8));
            in.flush();
            pipeLog(proc);
            ctl = connect(name);
            ctl.setFileDescriptorsForSend(new FileDescriptor[] {tun.getFileDescriptor()});
            ctl.getOutputStream().write(1);
            ctl.getOutputStream().flush();
            running = url;
            Log.i(TAG, "VPN do perfil no ar via proxy");
            watch(proc);
        } catch (Exception e) {
            Log.w(TAG, "VPN", e);
            stopTunnel();
        }
    }

    private static LocalSocket connect(String name) throws Exception {
        Exception last = null;
        for (int i = 0; i < 50; i++) {
            LocalSocket s = new LocalSocket();
            try {
                s.connect(new LocalSocketAddress(name, LocalSocketAddress.Namespace.ABSTRACT));
                return s;
            } catch (Exception e) {
                last = e;
                s.close();
                Thread.sleep(100);
            }
        }
        throw last;
    }

    private static void pipeLog(Process p) {
        new Thread(() -> {
            try (java.io.BufferedReader r = new java.io.BufferedReader(new java.io.InputStreamReader(p.getInputStream()))) {
                String l;
                while ((l = r.readLine()) != null) Log.i(TAG, l);
            } catch (Exception ignored) {
            }
        }).start();
    }

    /** realtun died: bring it back (with lockdown the profile stays offline meanwhile, never on the host's IP). */
    private void watch(Process p) {
        new Thread(() -> {
            try {
                p.waitFor();
            } catch (InterruptedException e) {
                return;
            }
            if (p == proc) {
                Log.w(TAG, "realtun saiu (" + p.exitValue() + "), reiniciando");
                running = "";
                try {
                    Thread.sleep(1000);
                } catch (InterruptedException ignored) {
                }
                startTunnel();
            }
        }).start();
    }

    private static synchronized void stopTunnel() {
        running = "";
        Process p = proc;
        proc = null;
        if (p != null) p.destroy();
        try {
            if (ctl != null) ctl.close();
        } catch (Exception ignored) {
        }
        ctl = null;
        try {
            if (tun != null) tun.close();
        } catch (Exception ignored) {
        }
        tun = null;
    }
}
