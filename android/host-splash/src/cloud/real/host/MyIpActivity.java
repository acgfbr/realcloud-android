package cloud.real.host;

import android.app.Activity;
import android.graphics.Bitmap;
import android.graphics.BitmapFactory;
import android.graphics.Canvas;
import android.graphics.Color;
import android.graphics.Paint;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.net.Uri;
import android.os.Bundle;
import android.util.Base64;
import android.util.Log;
import android.view.Gravity;
import android.view.View;
import android.view.ViewGroup;
import android.widget.FrameLayout;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.TextView;

import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.util.Locale;

import javax.net.ssl.HttpsURLConnection;
import javax.net.ssl.SSLSocket;
import javax.net.ssl.SSLSocketFactory;

/**
 * "Meu IP" (My IP): shows the renter the session's exit IP and its approximate place on a map.
 * Only IP, city, region and country (no provider, no exact coordinates).
 *
 * This app is left out of the profile's VPN (ProxyVpn), so its own requests would leave through the
 * host's internet. To show what the renter's apps really see, every request here goes through the
 * same proxy the VPN uses (SOCKS5 or HTTP CONNECT, then TLS). With no proxy set for the session, the
 * renter's apps use the phone's internet, and so does this screen.
 */
public class MyIpActivity extends Activity {
    private static final String TAG = Session.TAG;
    private static final String GEO_URL = "https://real.cloud/api/myip";
    private static final int ZOOM = 11;
    private static final int TILE = 256;

    private boolean pt;
    private TextView ip, place, note;
    private ImageView map;
    private volatile boolean loading;

    @Override
    protected void onCreate(Bundle b) {
        super.onCreate(b);
        pt = Locale.getDefault().getLanguage().equals("pt");
        float dp = getResources().getDisplayMetrics().density;

        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setBackgroundColor(0xFF0B0F14);
        int pad = (int) (24 * dp);
        root.setPadding(pad, (int) (40 * dp), pad, pad);

        TextView title = text(pt ? "Meu IP" : "My IP", 15, 0xFF8B95A5, false);
        title.setLetterSpacing(0.08f);
        root.addView(title);

        ip = text("…", 34, Color.WHITE, true);
        ip.setTypeface(Typeface.MONOSPACE, Typeface.BOLD);
        ip.setPadding(0, (int) (6 * dp), 0, 0);
        root.addView(ip);

        place = text("", 18, 0xFFD6DCE4, false);
        place.setPadding(0, (int) (4 * dp), 0, (int) (20 * dp));
        root.addView(place);

        FrameLayout frame = new FrameLayout(this);
        GradientDrawable bg = new GradientDrawable();
        bg.setColor(0xFF161C24);
        bg.setCornerRadius(18 * dp);
        frame.setBackground(bg);
        frame.setClipToOutline(true);
        map = new ImageView(this);
        map.setScaleType(ImageView.ScaleType.CENTER_CROP);
        frame.addView(map, new FrameLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT));
        TextView osm = text("© OpenStreetMap", 11, 0xFF333333, false);
        osm.setBackgroundColor(0xB3FFFFFF);
        osm.setPadding((int) (6 * dp), (int) (2 * dp), (int) (6 * dp), (int) (2 * dp));
        frame.addView(osm, new FrameLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT, Gravity.BOTTOM | Gravity.END));
        root.addView(frame, new LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, 0, 1f));

        note = text(pt ? "Localização aproximada pelo IP. Toque para atualizar." : "Approximate location from the IP. Tap to refresh.", 13, 0xFF8B95A5, false);
        note.setPadding(0, (int) (14 * dp), 0, 0);
        root.addView(note);

        root.setOnClickListener(v -> load());
        setContentView(root);
    }

    @Override
    protected void onResume() {
        super.onResume();
        load();
    }

    private TextView text(String s, int sp, int color, boolean bold) {
        TextView t = new TextView(this);
        t.setText(s);
        t.setTextSize(sp);
        t.setTextColor(color);
        if (bold) t.setTypeface(Typeface.DEFAULT_BOLD);
        return t;
    }

    private void load() {
        if (loading) return;
        loading = true;
        ip.setText("…");
        new Thread(() -> {
            try {
                JSONObject j = new JSONObject(new String(get(GEO_URL), StandardCharsets.UTF_8));
                String addr = j.optString("ip", "");
                String where = join(j.optString("city", ""), j.optString("region", ""), country(j.optString("country", "")));
                runOnUiThread(() -> {
                    ip.setText(addr.isEmpty() ? "—" : addr);
                    place.setText(where);
                });
                if (!j.isNull("lat") && !j.isNull("lon")) {
                    Bitmap m = drawMap(j.getDouble("lat"), j.getDouble("lon"));
                    runOnUiThread(() -> map.setImageBitmap(m));
                }
            } catch (Exception e) {
                Log.w(TAG, "my ip", e);
                runOnUiThread(() -> {
                    ip.setText("—");
                    place.setText(pt ? "Sem internet agora. Toque para tentar de novo." : "No internet right now. Tap to try again.");
                });
            } finally {
                loading = false;
            }
        }).start();
    }

    private static String join(String... parts) {
        StringBuilder b = new StringBuilder();
        for (String p : parts) {
            if (p == null || p.isEmpty() || p.equals("null")) continue;
            if (b.indexOf(p) >= 0) continue; // city == region (e.g. "Rio de Janeiro, Rio de Janeiro")
            if (b.length() > 0) b.append(", ");
            b.append(p);
        }
        return b.toString();
    }

    private String country(String code) {
        if (code == null || code.length() != 2) return "";
        return new Locale("", code).getDisplayCountry(pt ? new Locale("pt", "BR") : Locale.ENGLISH);
    }

    /** City-level map: OpenStreetMap tiles around the point and a soft circle (not a precise pin). */
    private Bitmap drawMap(double lat, double lon) throws Exception {
        int size = 3 * TILE;
        double n = Math.pow(2, ZOOM);
        double gx = (lon + 180) / 360 * n * TILE;
        double latR = Math.toRadians(lat);
        double gy = (1 - Math.log(Math.tan(latR) + 1 / Math.cos(latR)) / Math.PI) / 2 * n * TILE;
        double left = gx - size / 2.0, top = gy - size / 2.0;
        Bitmap out = Bitmap.createBitmap(size, size, Bitmap.Config.ARGB_8888);
        Canvas c = new Canvas(out);
        c.drawColor(0xFF161C24);
        int tx0 = (int) Math.floor(left / TILE), ty0 = (int) Math.floor(top / TILE);
        for (int tx = tx0; tx <= tx0 + 3; tx++) {
            for (int ty = ty0; ty <= ty0 + 3; ty++) {
                if (ty < 0 || ty >= n) continue;
                int wx = (int) (((tx % (int) n) + (int) n) % (int) n);
                byte[] png;
                try {
                    png = get("https://tile.openstreetmap.org/" + ZOOM + "/" + wx + "/" + ty + ".png");
                } catch (Exception e) {
                    continue; // a missing tile leaves a gap, the rest of the map still shows
                }
                Bitmap t = BitmapFactory.decodeByteArray(png, 0, png.length);
                if (t != null) c.drawBitmap(t, (float) (tx * TILE - left), (float) (ty * TILE - top), null);
            }
        }
        Paint p = new Paint(Paint.ANTI_ALIAS_FLAG);
        p.setColor(0x403B82F6);
        c.drawCircle(size / 2f, size / 2f, 90, p);
        p.setStyle(Paint.Style.STROKE);
        p.setStrokeWidth(4);
        p.setColor(0xCC3B82F6);
        c.drawCircle(size / 2f, size / 2f, 90, p);
        p.setStyle(Paint.Style.FILL);
        p.setColor(0xFF3B82F6);
        c.drawCircle(size / 2f, size / 2f, 10, p);
        return out;
    }

    /* ---------- HTTPS through the session's proxy ---------- */

    private byte[] get(String url) throws Exception {
        Uri u = Uri.parse(url);
        String host = u.getHost();
        String path = u.getEncodedPath() + (u.getEncodedQuery() != null ? "?" + u.getEncodedQuery() : "");
        String proxy = Session.isProfile(this) ? Session.prefs(this).getString("proxy", "") : "";
        Socket raw = proxy.isEmpty() ? direct(host) : tunnel(Uri.parse(proxy), host, 443);
        try {
            SSLSocket s = (SSLSocket) ((SSLSocketFactory) SSLSocketFactory.getDefault()).createSocket(raw, host, 443, true);
            s.startHandshake();
            if (!HttpsURLConnection.getDefaultHostnameVerifier().verify(host, s.getSession())) throw new Exception("certificate does not match " + host);
            OutputStream o = s.getOutputStream();
            o.write(("GET " + path + " HTTP/1.0\r\nHost: " + host + "\r\nUser-Agent: RealCloud-MyIP/1.0 (+https://real.cloud)\r\nAccept: */*\r\nConnection: close\r\n\r\n").getBytes(StandardCharsets.US_ASCII));
            o.flush();
            byte[] all = readAll(s.getInputStream());
            int i = indexOf(all, "\r\n\r\n".getBytes(StandardCharsets.US_ASCII));
            if (i < 0) throw new Exception("bad response");
            String head = new String(all, 0, i, StandardCharsets.US_ASCII);
            if (!head.startsWith("HTTP/1.") || !head.substring(9, 12).equals("200")) throw new Exception("http " + head.split("\r\n")[0]);
            byte[] body = new byte[all.length - i - 4];
            System.arraycopy(all, i + 4, body, 0, body.length);
            return body;
        } finally {
            raw.close();
        }
    }

    private static Socket direct(String host) throws Exception {
        Socket s = new Socket();
        s.connect(new InetSocketAddress(host, 443), 10_000);
        s.setSoTimeout(15_000);
        return s;
    }

    /** Opens host:port through the proxy (socks5://[user:pass@]h:p or http://[user:pass@]h:p). */
    private static Socket tunnel(Uri proxy, String host, int port) throws Exception {
        Socket s = new Socket();
        s.connect(new InetSocketAddress(proxy.getHost(), proxy.getPort()), 10_000);
        s.setSoTimeout(15_000);
        String user = null, pass = null;
        String info = proxy.getUserInfo(); // decoded
        if (info != null) {
            int c = info.indexOf(':');
            user = c < 0 ? info : info.substring(0, c);
            pass = c < 0 ? "" : info.substring(c + 1);
        }
        InputStream in = s.getInputStream();
        OutputStream out = s.getOutputStream();
        try {
            if ("socks5".equals(proxy.getScheme())) {
                out.write(user != null ? new byte[] {5, 2, 0, 2} : new byte[] {5, 1, 0});
                out.flush();
                byte[] r = readN(in, 2);
                if (r[0] != 5) throw new Exception("not socks5");
                if (r[1] == 2) {
                    if (user == null) throw new Exception("proxy wants a password");
                    byte[] ub = user.getBytes(StandardCharsets.UTF_8), pb = pass.getBytes(StandardCharsets.UTF_8);
                    ByteArrayOutputStream a = new ByteArrayOutputStream();
                    a.write(1);
                    a.write(ub.length);
                    a.write(ub);
                    a.write(pb.length);
                    a.write(pb);
                    out.write(a.toByteArray());
                    out.flush();
                    if (readN(in, 2)[1] != 0) throw new Exception("proxy refused the password");
                } else if (r[1] != 0) throw new Exception("proxy auth method " + r[1]);
                byte[] hb = host.getBytes(StandardCharsets.US_ASCII);
                ByteArrayOutputStream q = new ByteArrayOutputStream();
                q.write(new byte[] {5, 1, 0, 3, (byte) hb.length});
                q.write(hb);
                q.write(port >> 8);
                q.write(port & 0xff);
                out.write(q.toByteArray());
                out.flush();
                byte[] h = readN(in, 4);
                if (h[1] != 0) throw new Exception("proxy connect failed " + h[1]);
                int skip = h[3] == 1 ? 4 : h[3] == 4 ? 16 : (readN(in, 1)[0] & 0xff);
                readN(in, skip + 2);
            } else {
                StringBuilder req = new StringBuilder("CONNECT " + host + ":" + port + " HTTP/1.1\r\nHost: " + host + ":" + port + "\r\n");
                if (user != null) {
                    req.append("Proxy-Authorization: Basic ")
                            .append(Base64.encodeToString((user + ":" + pass).getBytes(StandardCharsets.UTF_8), Base64.NO_WRAP))
                            .append("\r\n");
                }
                out.write(req.append("\r\n").toString().getBytes(StandardCharsets.UTF_8));
                out.flush();
                ByteArrayOutputStream head = new ByteArrayOutputStream();
                while (true) {
                    int b = in.read();
                    if (b < 0) throw new Exception("proxy closed");
                    head.write(b);
                    byte[] sofar = head.toByteArray();
                    int L = sofar.length;
                    if (L >= 4 && sofar[L - 4] == '\r' && sofar[L - 3] == '\n' && sofar[L - 2] == '\r' && sofar[L - 1] == '\n') break;
                    if (L > 16384) throw new Exception("proxy header too long");
                }
                String line = head.toString("US-ASCII").split("\r\n")[0];
                if (!line.matches("^HTTP/1\\.[01] 200.*")) throw new Exception("proxy: " + line);
            }
        } catch (Exception e) {
            s.close();
            throw e;
        }
        return s;
    }

    private static byte[] readN(InputStream in, int n) throws Exception {
        byte[] b = new byte[n];
        for (int off = 0; off < n; ) {
            int r = in.read(b, off, n - off);
            if (r < 0) throw new Exception("connection closed");
            off += r;
        }
        return b;
    }

    private static byte[] readAll(InputStream in) throws Exception {
        ByteArrayOutputStream o = new ByteArrayOutputStream();
        byte[] buf = new byte[16384];
        for (int r; (r = in.read(buf)) > 0; ) {
            o.write(buf, 0, r);
            if (o.size() > 4 << 20) throw new Exception("response too big");
        }
        return o.toByteArray();
    }

    private static int indexOf(byte[] a, byte[] p) {
        outer:
        for (int i = 0; i + p.length <= a.length; i++) {
            for (int j = 0; j < p.length; j++) if (a[i + j] != p[j]) continue outer;
            return i;
        }
        return -1;
    }
}
