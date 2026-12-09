package cloud.real.host;

import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.Context;
import android.os.Handler;
import android.os.Looper;
import android.util.Base64;

import java.nio.charset.StandardCharsets;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;

/**
 * Clipboard of the session's profile. scrcpy writes the main user's (0), which the
 * profile's apps do not read; this app runs inside the profile and writes its own. Writing does not need
 * focus (only reading does, since Android 10).
 */
final class Clip {
    private Clip() {}

    /** CLIP_SET --es b64 <text in base64 UTF-8> → ok | error */
    static String set(Context c, String b64) {
        if (b64 == null) return "missing";
        final String text;
        try {
            text = new String(Base64.decode(b64, Base64.DEFAULT), StandardCharsets.UTF_8);
        } catch (IllegalArgumentException e) {
            return "bad-base64";
        }
        ClipboardManager cm = c.getSystemService(ClipboardManager.class);
        if (cm == null) return "no-clipboard";
        CountDownLatch done = new CountDownLatch(1);
        String[] out = {"timeout"};
        new Handler(Looper.getMainLooper()).post(() -> {
            try {
                cm.setPrimaryClip(ClipData.newPlainText("Real Cloud", text));
                out[0] = "ok";
            } catch (RuntimeException e) {
                out[0] = "error:" + e.getClass().getSimpleName();
            }
            done.countDown();
        });
        try {
            done.await(8, TimeUnit.SECONDS);
        } catch (InterruptedException ignored) {
        }
        return out[0];
    }
}
