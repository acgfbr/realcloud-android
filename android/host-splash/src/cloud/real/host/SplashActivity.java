package cloud.real.host;

import android.app.Activity;
import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.graphics.Canvas;
import android.graphics.Color;
import android.graphics.Paint;
import android.graphics.Path;
import android.graphics.RadialGradient;
import android.graphics.RectF;
import android.graphics.Shader;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.os.Build;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.os.SystemClock;
import android.text.TextUtils;
import android.view.Gravity;
import android.view.View;
import android.view.WindowInsets;
import android.view.WindowInsetsController;
import android.view.WindowManager;
import android.widget.FrameLayout;
import android.widget.LinearLayout;
import android.widget.TextView;

/**
 * Screen the host sees while the device is rented. The renter uses a virtual display, so
 * this screen shows nothing of what they do.
 *
 * Made to be read from a distance, with the phone on a shelf: a running stopwatch (proof that
 * it has not frozen), a "live" pulse and three rules with icons. Portuguese prominent, English below.
 *
 * Extras: "since" (epoch ms, session start) and "brightness" (0..1, default 0.4). Brightness and
 * keep-screen-on apply only to this window: when it closes, Android goes back to what the host had.
 * Keeping the screen on is also necessary because, with the device asleep, the virtual display almost
 * stops producing frames (tested on the A06). The content drifts slowly to avoid burn-in.
 */
public class SplashActivity extends Activity {
    static final String ACTION_FINISH = "cloud.real.host.FINISH_SPLASH";

    private static final int BG = Color.rgb(8, 11, 15);
    private static final int GREEN = Color.rgb(52, 211, 153);
    private static final int TEXT = Color.rgb(236, 240, 244);
    private static final int MUTED = Color.rgb(132, 142, 156);
    private static final int FAINT = Color.rgb(92, 101, 114);
    private static final int RED = Color.rgb(248, 113, 113);
    /** Current accent color: green with the cable in, red with the cable unplugged. */
    static volatile int accent = GREEN;

    private final Handler handler = new Handler(Looper.getMainLooper());
    private final BroadcastReceiver finisher = new BroadcastReceiver() {
        @Override
        public void onReceive(Context c, Intent i) {
            finish();
        }
    };
    private final BroadcastReceiver profileGone = new BroadcastReceiver() {
        @Override
        public void onReceive(Context c, Intent i) {
            finish();
        }
    };
    /** Data cable state (protected system broadcast; another app cannot fake it). */
    private final BroadcastReceiver usb = new BroadcastReceiver() {
        @Override
        public void onReceive(Context c, Intent i) {
            boolean connected = i.getBooleanExtra("connected", false);
            if (usbGuard) {
                // work profile model: the profile app does the wiping; here only the visual warning
                if (!connected && !unplugged) localDeadline = System.currentTimeMillis() + Session.USB_GRACE_MS;
                setUnplugged(!connected);
                return;
            }
            new Thread(() -> {
                boolean alarm = Session.usbChanged(getApplicationContext(), connected);
                runOnUiThread(() -> setUnplugged(alarm));
            }).start();
        }
    };
    private LinearLayout content;
    private TextView timer, pillText, title, titleEn, sub;
    private GradientDrawable pillBg;
    private boolean unplugged;
    /** Work profile session that started with the cable plugged in (extra "usbGuard"). */
    private boolean usbGuard;
    private long localDeadline;
    private final Runnable ticker = this::tick;
    private long since;
    private long shownAt;
    private float dp;

    @Override
    protected void onCreate(Bundle state) {
        super.onCreate(state);
        // opened by the agent (extra) or as the home screen after a reboot (saved state)
        long saved = Session.since(this);
        since = getIntent().getLongExtra("since", saved > 0 ? saved : System.currentTimeMillis());
        shownAt = System.currentTimeMillis();
        usbGuard = getIntent().getBooleanExtra("usbGuard", false);
        accent = GREEN;
        dp = getResources().getDisplayMetrics().density;

        WindowManager.LayoutParams lp = getWindow().getAttributes();
        lp.screenBrightness = Math.max(0.05f, Math.min(1f, getIntent().getFloatExtra("brightness", 0.4f)));
        getWindow().setAttributes(lp);
        getWindow().addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON);

        FrameLayout root = new FrameLayout(this);
        root.setBackgroundColor(BG);
        root.addView(new GlowView(this));

        content = new LinearLayout(this);
        content.setOrientation(LinearLayout.VERTICAL);
        content.setGravity(Gravity.CENTER_HORIZONTAL);
        content.setPadding(px(24), px(28), px(24), px(28));
        root.addView(content, new FrameLayout.LayoutParams(-1, -1));

        // top: brand and "live" badge
        LinearLayout top = new LinearLayout(this);
        top.setGravity(Gravity.CENTER_VERTICAL);
        TextView brand = text("REAL CLOUD", 12, TEXT, "sans-serif-medium");
        brand.setLetterSpacing(0.28f);
        top.addView(brand, new LinearLayout.LayoutParams(0, -2, 1));
        top.addView(livePill());
        content.addView(top, new LinearLayout.LayoutParams(-1, -2));

        content.addView(space(), new LinearLayout.LayoutParams(1, 0, 1));

        // center: pulse, stopwatch and status
        content.addView(new PulseView(this), new LinearLayout.LayoutParams(px(132), px(132)));
        timer = text("00:00:00", 54, TEXT, "sans-serif-light");
        timer.setFontFeatureSettings("tnum");
        timer.setPadding(0, px(18), 0, 0);
        content.addView(timer);
        TextView timerLabel = text("TEMPO DE SESSÃO  ·  SESSION TIME", 11, FAINT, "sans-serif-medium");
        timerLabel.setLetterSpacing(0.16f);
        content.addView(timerLabel);

        title = text("Celular em uso", 32, TEXT, "sans-serif-medium");
        title.setPadding(0, px(36), 0, 0);
        content.addView(title);
        titleEn = text("Phone in use", 19, MUTED, "sans-serif");
        content.addView(titleEn);
        sub = text(SUB_OK, 14, MUTED, "sans-serif");
        sub.setLineSpacing(px(3), 1f);
        sub.setPadding(0, px(14), 0, 0);
        content.addView(sub);

        content.addView(space(), new LinearLayout.LayoutParams(1, 0, 1));

        // rules: what the host needs to do
        LinearLayout rules = new LinearLayout(this);
        rules.addView(rule(Icon.POWER, "Não desligue", "Keep it on"), ruleLp(0));
        rules.addView(rule(Icon.PLUG, "Na tomada", "Keep charging"), ruleLp(px(10)));
        rules.addView(rule(Icon.WIFI, "Na internet", "Stay online"), ruleLp(px(10)));
        content.addView(rules, new LinearLayout.LayoutParams(-1, -2));

        TextView foot = text("Nada a fazer, é só deixar assim.\nNothing to do, just leave it as is.", 12, FAINT, "sans-serif");
        foot.setLineSpacing(px(3), 1f);
        foot.setPadding(0, px(18), 0, 0);
        content.addView(foot);

        setContentView(root);
        registerReceiver(finisher, new IntentFilter(ACTION_FINISH), RECEIVER_NOT_EXPORTED);
        // renter's profile deleted (by the kill switch or by the agent): the session is over
        registerReceiver(profileGone, new IntentFilter(Intent.ACTION_MANAGED_PROFILE_REMOVED), RECEIVER_EXPORTED);
        registerReceiver(usb, new IntentFilter("android.hardware.usb.action.USB_STATE"), RECEIVER_EXPORTED);
        hideBars();
        handler.post(ticker);
    }

    private static final String SUB_OK = "Alugado agora e funcionando normalmente.\nRented right now and working normally.";

    /** Cable unplugged: everything red, with a countdown to the wipe. Cable back: green again. */
    private void setUnplugged(boolean on) {
        if (on == unplugged) return;
        unplugged = on;
        accent = on ? RED : GREEN;
        int r = Color.red(accent), g = Color.green(accent), b = Color.blue(accent);
        pillBg.setColor(Color.argb(28, r, g, b));
        pillBg.setStroke(px(1), Color.argb(70, r, g, b));
        pillText.setTextColor(accent);
        pillText.setText(on ? "DESCONECTADO · UNPLUGGED" : "AO VIVO · LIVE");
        title.setText(on ? "Cabo desconectado" : "Celular em uso");
        title.setTextColor(on ? RED : TEXT);
        titleEn.setText(on ? "Cable unplugged" : "Phone in use");
        if (!on) sub.setText(SUB_OK);
        invalidateAll(getWindow().getDecorView());
        tick();
    }

    private static void invalidateAll(View v) {
        v.invalidate();
        if (v instanceof android.view.ViewGroup) {
            android.view.ViewGroup g = (android.view.ViewGroup) v;
            for (int i = 0; i < g.getChildCount(); i++) invalidateAll(g.getChildAt(i));
        }
    }

    /* ---------- parts ---------- */

    private View livePill() {
        LinearLayout pill = new LinearLayout(this);
        pill.setGravity(Gravity.CENTER_VERTICAL);
        pill.setPadding(px(10), px(5), px(12), px(5));
        GradientDrawable bg = new GradientDrawable();
        bg.setCornerRadius(px(99));
        bg.setColor(Color.argb(28, 52, 211, 153));
        bg.setStroke(px(1), Color.argb(70, 52, 211, 153));
        pill.setBackground(bg);
        pillBg = bg;
        View dot = new View(this) {
            @Override
            protected void onDraw(Canvas c) {
                float a = (float) (0.55 + 0.45 * Math.sin(SystemClock.uptimeMillis() / 300.0));
                Paint p = new Paint(Paint.ANTI_ALIAS_FLAG);
                p.setColor(accent);
                p.setAlpha((int) (255 * a));
                c.drawCircle(getWidth() / 2f, getHeight() / 2f, getWidth() / 2f, p);
                postInvalidateDelayed(50);
            }
        };
        pill.addView(dot, new LinearLayout.LayoutParams(px(7), px(7)));
        TextView t = text("AO VIVO · LIVE", 11, GREEN, "sans-serif-medium");
        pillText = t;
        t.setLetterSpacing(0.12f);
        t.setPadding(px(7), 0, 0, 0);
        pill.addView(t);
        return pill;
    }

    private View rule(int icon, String pt, String en) {
        LinearLayout card = new LinearLayout(this);
        card.setOrientation(LinearLayout.VERTICAL);
        card.setGravity(Gravity.CENTER_HORIZONTAL);
        card.setPadding(px(8), px(16), px(8), px(14));
        GradientDrawable bg = new GradientDrawable();
        bg.setCornerRadius(px(18));
        bg.setColor(Color.argb(10, 255, 255, 255));
        bg.setStroke(px(1), Color.argb(22, 255, 255, 255));
        card.setBackground(bg);
        card.addView(new Icon(this, icon), new LinearLayout.LayoutParams(px(28), px(28)));
        TextView a = text(pt, 13, TEXT, "sans-serif-medium");
        a.setPadding(0, px(10), 0, 0);
        a.setMaxLines(1);
        a.setEllipsize(TextUtils.TruncateAt.END);
        card.addView(a);
        card.addView(text(en, 11, MUTED, "sans-serif"));
        return card;
    }

    private LinearLayout.LayoutParams ruleLp(int left) {
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(0, -2, 1);
        lp.leftMargin = left;
        return lp;
    }

    private TextView text(String s, float sp, int color, String family) {
        TextView t = new TextView(this);
        t.setText(s);
        t.setTextSize(sp);
        t.setTextColor(color);
        t.setGravity(Gravity.CENTER);
        t.setTypeface(Typeface.create(family, Typeface.NORMAL));
        t.setIncludeFontPadding(false);
        return t;
    }

    private View space() {
        return new View(this);
    }

    private int px(float v) {
        return Math.round(v * dp);
    }

    /* ---------- clock ---------- */

    private void tick() {
        if (Session.wipedAt(this) > shownAt) {
            finish(); // the safety kill switch ended the session
            return;
        }
        long s = Math.max(0, (System.currentTimeMillis() - since) / 1000);
        long days = s / 86400;
        String hms = String.format("%02d:%02d:%02d", (s / 3600) % 24, (s / 60) % 60, s % 60);
        timer.setText(days > 0 ? days + "d " + hms : hms);
        if (unplugged) {
            long deadline = usbGuard ? localDeadline : Session.prefs(this).getLong("deadline", 0);
            long left = Math.max(0, (deadline - System.currentTimeMillis() + 999) / 1000);
            sub.setText(left > 0
                    ? "Reconecte em " + left + " s ou a sessão será apagada.\nPlug it back in within " + left + " s or the session will be wiped."
                    : "Apagando a sessão do locatário…\nWiping the renter's session…");
        }
        // slow drift (±10 dp) against screen burn-in
        double a = SystemClock.uptimeMillis() / 60000.0;
        content.setTranslationX((float) (Math.sin(a) * px(10)));
        content.setTranslationY((float) (Math.cos(a * 0.7) * px(10)));
        handler.removeCallbacks(ticker);
        handler.postDelayed(ticker, 1000 - System.currentTimeMillis() % 1000);
    }

    @SuppressWarnings("deprecation")
    private void hideBars() {
        if (Build.VERSION.SDK_INT < 30) { // WindowInsetsController exists from Android 11 on
            getWindow().getDecorView().setSystemUiVisibility(View.SYSTEM_UI_FLAG_IMMERSIVE_STICKY
                    | View.SYSTEM_UI_FLAG_HIDE_NAVIGATION | View.SYSTEM_UI_FLAG_FULLSCREEN
                    | View.SYSTEM_UI_FLAG_LAYOUT_STABLE | View.SYSTEM_UI_FLAG_LAYOUT_HIDE_NAVIGATION
                    | View.SYSTEM_UI_FLAG_LAYOUT_FULLSCREEN);
            return;
        }
        WindowInsetsController c = getWindow().getInsetsController();
        if (c != null) {
            c.hide(WindowInsets.Type.systemBars());
            c.setSystemBarsBehavior(WindowInsetsController.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE);
        }
    }

    @Override
    protected void onNewIntent(Intent intent) {
        super.onNewIntent(intent);
        since = intent.getLongExtra("since", since);
        usbGuard = intent.getBooleanExtra("usbGuard", usbGuard);
    }

    @Override
    protected void onDestroy() {
        handler.removeCallbacksAndMessages(null);
        unregisterReceiver(finisher);
        unregisterReceiver(profileGone);
        unregisterReceiver(usb);
        super.onDestroy();
    }

    /* ---------- drawings ---------- */

    /** Soft green glow in the background, breathing slowly. */
    static final class GlowView extends View {
        private final Paint p = new Paint(Paint.ANTI_ALIAS_FLAG);

        GlowView(Context c) {
            super(c);
        }

        @Override
        protected void onDraw(Canvas c) {
            float w = getWidth(), h = getHeight();
            float k = (float) (0.75 + 0.25 * Math.sin(SystemClock.uptimeMillis() / 2400.0));
            float r = Math.max(w, h) * 0.55f;
            p.setShader(new RadialGradient(w / 2f, h * 0.38f, r,
                    new int[]{Color.argb((int) (46 * k), Color.red(accent), Color.green(accent), Color.blue(accent)), Color.TRANSPARENT},
                    null, Shader.TileMode.CLAMP));
            c.drawRect(0, 0, w, h, p);
            postInvalidateDelayed(80);
        }
    }

    /** Waves coming out of a central point: "transmitting now". */
    static final class PulseView extends View {
        private final Paint ring = new Paint(Paint.ANTI_ALIAS_FLAG);
        private final Paint core = new Paint(Paint.ANTI_ALIAS_FLAG);

        PulseView(Context c) {
            super(c);
            ring.setStyle(Paint.Style.STROKE);
            ring.setColor(GREEN);
            core.setColor(GREEN);
        }

        @Override
        protected void onDraw(Canvas c) {
            ring.setColor(accent);
            core.setColor(accent);
            float cx = getWidth() / 2f, cy = getHeight() / 2f, max = getWidth() / 2f;
            float density = getResources().getDisplayMetrics().density;
            long t = SystemClock.uptimeMillis();
            for (int i = 0; i < 3; i++) {
                float f = ((t + i * 900) % 2700) / 2700f; // 0..1
                ring.setStrokeWidth(2 * density * (1 - f) + 0.5f);
                ring.setAlpha((int) (200 * (1 - f)));
                c.drawCircle(cx, cy, max * (0.22f + 0.78f * f), ring);
            }
            core.setAlpha(255);
            c.drawCircle(cx, cy, max * 0.17f, core);
            core.setColor(BG);
            c.drawCircle(cx, cy, max * 0.07f, core);
            postInvalidateDelayed(16);
        }
    }

    /** Hand-drawn stroke icons (no resources): power, plug, Wi-Fi. */
    static final class Icon extends View {
        static final int POWER = 0, PLUG = 1, WIFI = 2;
        private final int kind;
        private final Paint p = new Paint(Paint.ANTI_ALIAS_FLAG);

        Icon(Context c, int kind) {
            super(c);
            this.kind = kind;
            p.setStyle(Paint.Style.STROKE);
            p.setStrokeCap(Paint.Cap.ROUND);
            p.setStrokeJoin(Paint.Join.ROUND);
            p.setColor(GREEN);
        }

        @Override
        protected void onDraw(Canvas c) {
            float s = Math.min(getWidth(), getHeight());
            p.setColor(accent);
            p.setStrokeWidth(s * 0.085f);
            float m = s * 0.12f;
            RectF box = new RectF(m, m, s - m, s - m);
            Path path = new Path();
            switch (kind) {
                case POWER:
                    c.drawArc(new RectF(s * 0.18f, s * 0.2f, s * 0.82f, s * 0.84f), -55, 290, false, p);
                    c.drawLine(s / 2f, s * 0.1f, s / 2f, s * 0.48f, p);
                    break;
                case PLUG:
                    c.drawLine(s * 0.38f, s * 0.08f, s * 0.38f, s * 0.28f, p);
                    c.drawLine(s * 0.62f, s * 0.08f, s * 0.62f, s * 0.28f, p);
                    path.moveTo(s * 0.24f, s * 0.28f);
                    path.lineTo(s * 0.76f, s * 0.28f);
                    path.lineTo(s * 0.76f, s * 0.48f);
                    path.quadTo(s * 0.76f, s * 0.68f, s * 0.5f, s * 0.68f);
                    path.quadTo(s * 0.24f, s * 0.68f, s * 0.24f, s * 0.48f);
                    path.close();
                    c.drawPath(path, p);
                    c.drawLine(s / 2f, s * 0.68f, s / 2f, s * 0.92f, p);
                    break;
                case WIFI:
                    float cx = s / 2f, cy = s * 0.84f;
                    for (int i = 1; i <= 3; i++) {
                        float r = s * 0.22f * i;
                        c.drawArc(new RectF(cx - r, cy - r, cx + r, cy + r), -135, 90, false, p);
                    }
                    Paint dot = new Paint(Paint.ANTI_ALIAS_FLAG);
                    dot.setColor(GREEN);
                    c.drawCircle(cx, cy, s * 0.07f, dot);
                    break;
            }
        }
    }
}
