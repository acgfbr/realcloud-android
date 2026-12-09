package cloud.real.host;

import android.app.Activity;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.os.Bundle;

/**
 * Celular → computador: lê a área de transferência do perfil da sessão. Desde o Android 10 só o
 * app em foco (ou o teclado) lê; nem o shell do adb consegue quando o perfil tem senha própria
 * (a da sessão). O agente abre esta tela, transparente e sem animação, na tela virtual: ela lê ao
 * ganhar o foco, guarda o texto e fecha, e o foco volta ao app de quem aluga. O texto sai pelo
 * CLIP_GET do ControlReceiver (mesmo processo) e é apagado depois de lido.
 */
public class ClipActivity extends Activity {
    static volatile String last; // null = ainda não leu
    static volatile long readAt;

    @Override
    protected void onCreate(Bundle b) {
        super.onCreate(b);
        overridePendingTransition(0, 0);
    }

    @Override
    public void onWindowFocusChanged(boolean hasFocus) {
        super.onWindowFocusChanged(hasFocus);
        if (!hasFocus) return;
        String text = "";
        try {
            ClipboardManager cm = getSystemService(ClipboardManager.class);
            ClipData clip = cm == null ? null : cm.getPrimaryClip();
            if (clip != null && clip.getItemCount() > 0) {
                CharSequence t = clip.getItemAt(0).coerceToText(this);
                text = t == null ? "" : t.toString();
            }
        } catch (RuntimeException ignored) {
        }
        last = text;
        readAt = System.currentTimeMillis();
        finish();
        overridePendingTransition(0, 0);
    }

    /** CLIP_GET → ok b64(texto) | none (a tela ainda não leu); o texto é apagado depois de entregue. */
    static String take() {
        String t = last;
        if (t == null) return "none";
        last = null;
        return "ok " + android.util.Base64.encodeToString(t.getBytes(java.nio.charset.StandardCharsets.UTF_8), android.util.Base64.NO_WRAP);
    }
}
