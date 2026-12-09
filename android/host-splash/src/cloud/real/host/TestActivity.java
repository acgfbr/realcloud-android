package cloud.real.host;

import android.app.Activity;
import android.content.Context;
import android.graphics.Canvas;
import android.graphics.Color;
import android.graphics.Paint;
import android.graphics.drawable.GradientDrawable;
import android.os.Build;
import android.os.Bundle;
import android.text.Editable;
import android.text.TextWatcher;
import android.view.Gravity;
import android.view.MotionEvent;
import android.view.View;
import android.view.WindowInsets;
import android.view.inputmethod.InputMethodManager;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.TextView;

import java.net.URLEncoder;
import java.nio.charset.StandardCharsets;

/**
 * Tela de teste do smoke test (P0.10). O agente abre esta tela dentro do perfil, na tela virtual,
 * e testa o caminho real do locatário (canal de controle do scrcpy): toque na área de cima, toque
 * no campo (teclado tem de abrir nesta tela, não na física) e texto digitado. O estado sai pelo
 * comando TEST_STATE do ControlReceiver. Não guarda nada além do próprio teste.
 */
public class TestActivity extends Activity {
    // estado lido pelo ControlReceiver (mesmo processo)
    static volatile int taps;
    static volatile float lastX = -1, lastY = -1; // posição do último toque, 0..1 da tela
    static volatile String text = "";
    static volatile boolean imeVisible;
    static volatile int displayId = -1;
    static volatile boolean alive;

    static String state() {
        String t;
        try {
            t = URLEncoder.encode(text, StandardCharsets.UTF_8.name());
        } catch (Exception e) {
            t = "";
        }
        return String.format(java.util.Locale.ROOT, "alive=%d;taps=%d;x=%.3f;y=%.3f;ime=%d;display=%d;text=%s",
                alive ? 1 : 0, taps, lastX, lastY, imeVisible ? 1 : 0, displayId, t);
    }

    private TextView counter;

    /**
     * Modo movimento (--ez motion true [--ei motion_pct N]): blocos coloridos de 32 px em que N% (15) mudam a cada
     * quadro. Movimento parecido com vídeo de verdade, que o encoder consegue comprimir: serve para
     * medir se o bitrate pedido é respeitado (com ruído total ele estoura qualquer limite).
     */
    static final class Noise extends View {
        private final int pct; // % dos blocos que mudam por quadro
        private final Paint p = new Paint();
        private final java.util.Random r = new java.util.Random();
        private android.graphics.Bitmap frame;
        private Canvas fc;

        Noise(Context c, int pct) {
            super(c);
            this.pct = Math.max(1, Math.min(100, pct));
        }

        @Override
        protected void onDraw(Canvas c) {
            int cell = 32;
            if (frame == null || frame.getWidth() != getWidth() || frame.getHeight() != getHeight()) {
                frame = android.graphics.Bitmap.createBitmap(Math.max(1, getWidth()), Math.max(1, getHeight()), android.graphics.Bitmap.Config.ARGB_8888);
                fc = new Canvas(frame);
            }
            int cols = (getWidth() + cell - 1) / cell, rows = (getHeight() + cell - 1) / cell;
            for (int i = 0, n = cols * rows * pct / 100; i < n; i++) {
                int x = r.nextInt(cols) * cell, y = r.nextInt(rows) * cell;
                p.setColor(0xFF000000 | r.nextInt(0x1000000));
                fc.drawRect(x, y, x + cell, y + cell, p);
            }
            c.drawBitmap(frame, 0, 0, null);
            postInvalidateOnAnimation();
        }
    }

    @Override
    protected void onCreate(Bundle b) {
        super.onCreate(b);
        if (getIntent().getBooleanExtra("motion", false)) {
            alive = true;
            setContentView(new Noise(this, getIntent().getIntExtra("motion_pct", 15)));
            return;
        }
        taps = 0;
        lastX = lastY = -1;
        text = "";
        imeVisible = false;

        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setBackgroundColor(Color.parseColor("#FFF8F2"));
        int pad = dp(20);
        root.setPadding(pad, pad * 2, pad, pad);

        TextView title = new TextView(this);
        title.setText("Real Cloud · teste do celular");
        title.setTextSize(20);
        title.setTextColor(Color.parseColor("#251B3D"));
        root.addView(title);

        // área de toque: metade de cima
        counter = new TextView(this);
        counter.setText("toque aqui");
        counter.setTextSize(28);
        counter.setGravity(Gravity.CENTER);
        counter.setTextColor(Color.parseColor("#6C4CFF"));
        GradientDrawable bg = new GradientDrawable();
        bg.setColor(Color.parseColor("#E6DFFF"));
        bg.setCornerRadius(dp(28));
        counter.setBackground(bg);
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f);
        lp.topMargin = dp(16);
        lp.bottomMargin = dp(16);
        root.addView(counter, lp);
        counter.setOnTouchListener((v, e) -> {
            if (e.getActionMasked() == MotionEvent.ACTION_UP) {
                View r = v.getRootView();
                lastX = r.getWidth() > 0 ? e.getRawX() / r.getWidth() : -1;
                lastY = r.getHeight() > 0 ? e.getRawY() / r.getHeight() : -1;
                taps++;
                counter.setText(taps + (taps == 1 ? " toque" : " toques"));
            }
            return true;
        });

        // campo de texto: metade de baixo; o toque nele abre o teclado
        EditText field = new EditText(this);
        field.setHint("digite aqui");
        field.setTextSize(22);
        field.setSingleLine(true);
        field.setTextColor(Color.parseColor("#251B3D"));
        LinearLayout.LayoutParams fp = new LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f);
        root.addView(field, fp);
        field.addTextChangedListener(new TextWatcher() {
            public void beforeTextChanged(CharSequence s, int a, int b, int c) {}
            public void onTextChanged(CharSequence s, int a, int b, int c) {}
            public void afterTextChanged(Editable s) { text = s.toString(); }
        });
        field.setOnFocusChangeListener((v, has) -> {
            if (has) {
                InputMethodManager imm = getSystemService(InputMethodManager.class);
                if (imm != null) imm.showSoftInput(v, InputMethodManager.SHOW_IMPLICIT);
            }
        });

        root.setOnApplyWindowInsetsListener((v, in) -> {
            if (Build.VERSION.SDK_INT >= 30) imeVisible = in.isVisible(WindowInsets.Type.ime());
            return in;
        });
        setContentView(root);
    }

    @Override
    protected void onResume() {
        super.onResume();
        alive = true;
        if (getDisplay() != null) displayId = getDisplay().getDisplayId();
    }

    @Override
    protected void onDestroy() {
        alive = false;
        super.onDestroy();
    }

    private int dp(int v) {
        return Math.round(v * getResources().getDisplayMetrics().density);
    }
}
