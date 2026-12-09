package cloud.real.host;

import android.content.Context;
import android.graphics.Bitmap;
import android.graphics.Canvas;
import android.graphics.drawable.Drawable;

import java.io.File;
import java.io.FileOutputStream;
import java.util.List;

/** Ícones dos apps para o seletor do locatário no navegador (o agente busca os arquivos pelo adb). */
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
                // app não instalado ou sem ícone: o painel mostra a inicial do nome
            }
        }
        return "ok " + ok + " " + dir.getAbsolutePath();
    }
}
