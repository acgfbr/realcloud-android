package cloud.real.host;

import android.content.Context;
import android.graphics.Bitmap;
import android.graphics.Canvas;
import android.graphics.drawable.Drawable;

import java.io.File;
import java.io.FileOutputStream;
import java.util.List;

/** App icons for the renter's picker in the browser (the agent fetches the files over adb). */
final class Icons {
    private static final int SIZE = 144;

    private Icons() {}

    static String write(Context c, List<String> pkgs) {
        File dir = new File(c.getExternalFilesDir(null), "icons");
        dir.mkdirs();
        int ok = 0;
        for (String pkg : pkgs) {
            try {
                Drawable d = c.getPackageManager().getApplicationIcon(pkg);
                Bitmap b = Bitmap.createBitmap(SIZE, SIZE, Bitmap.Config.ARGB_8888);
                d.setBounds(0, 0, SIZE, SIZE);
                d.draw(new Canvas(b));
                try (FileOutputStream f = new FileOutputStream(new File(dir, pkg + ".png"))) {
                    b.compress(Bitmap.CompressFormat.PNG, 100, f);
                }
                ok++;
            } catch (Exception e) {
                // app not installed or without an icon: the panel shows the name's initial
            }
        }
        return "ok " + ok + " " + dir.getAbsolutePath();
    }
}
