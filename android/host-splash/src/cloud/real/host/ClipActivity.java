package cloud.real.host;

import android.app.Activity;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.os.Bundle;

/**
 * Phone → computer: reads the session profile's clipboard. Since Android 10 only the focused app
 * (or the keyboard) can read it; not even the adb shell can when the profile has its own password
 * (the session's). The agent opens this screen, transparent and without animation, on the virtual
 * display: it reads on gaining focus, stores the text and closes, and focus returns to the renter's
 * app. The text leaves through ControlReceiver's CLIP_GET (same process) and is erased after being
 * read.
 */
public class ClipActivity extends Activity {
    static volatile String last; // null = not read yet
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

    /** CLIP_GET → ok b64(text) | none (the screen has not read yet); the text is erased after delivery. */
    static String take() {
        String t = last;
        if (t == null) return "none";
        last = null;
        return "ok " + android.util.Base64.encodeToString(t.getBytes(java.nio.charset.StandardCharsets.UTF_8), android.util.Base64.NO_WRAP);
    }
}
