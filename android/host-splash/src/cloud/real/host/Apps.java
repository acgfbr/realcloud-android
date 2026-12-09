package cloud.real.host;

import android.content.Context;
import android.content.Intent;
import android.content.pm.ApplicationInfo;
import android.content.pm.PackageManager;
import android.content.pm.ResolveInfo;

import java.io.File;
import java.io.FileOutputStream;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * Apps the host can offer to renters (host dashboard, store style): the apps with an icon on the
 * home screen that the host installed themselves (or updated through the store), with name, Android
 * category and icon. Pure system apps (Settings, store, dialer, Samsung apps) are left out.
 * Writes Android/data/cloud.real.host/files/apps.json and the icons to files/icons (the agent fetches
 * them via adb).
 */
final class Apps {
    private Apps() {}

    static String write(Context c) {
        PackageManager pm = c.getPackageManager();
        Intent main = new Intent(Intent.ACTION_MAIN).addCategory(Intent.CATEGORY_LAUNCHER);
        Map<String, ApplicationInfo> apps = new LinkedHashMap<>();
        for (ResolveInfo ri : pm.queryIntentActivities(main, 0)) {
            ApplicationInfo ai = ri.activityInfo.applicationInfo;
            boolean system = (ai.flags & ApplicationInfo.FLAG_SYSTEM) != 0;
            boolean updated = (ai.flags & ApplicationInfo.FLAG_UPDATED_SYSTEM_APP) != 0;
            if (system && !updated) continue;
            if (ai.packageName.equals(c.getPackageName())) continue;
            apps.put(ai.packageName, ai);
        }
        StringBuilder json = new StringBuilder("[");
        List<String> pkgs = new ArrayList<>();
        for (ApplicationInfo ai : apps.values()) {
            if (pkgs.size() > 0) json.append(',');
            pkgs.add(ai.packageName);
            json.append("{\"p\":").append(q(ai.packageName))
                .append(",\"n\":").append(q(String.valueOf(pm.getApplicationLabel(ai))))
                .append(",\"c\":").append(q(category(ai.category)))
                .append(",\"s\":").append((ai.flags & ApplicationInfo.FLAG_SYSTEM) != 0)
                .append('}');
        }
        json.append(']');
        File dir = c.getExternalFilesDir(null);
        dir.mkdirs();
        try (FileOutputStream f = new FileOutputStream(new File(dir, "apps.json"))) {
            f.write(json.toString().getBytes(StandardCharsets.UTF_8));
        } catch (Exception e) {
            return "error " + e.getMessage();
        }
        Icons.write(c, pkgs);
        return "ok " + pkgs.size() + " " + dir.getAbsolutePath();
    }

    /** Category the app itself declares in the store (ApplicationInfo.category, Android 8+). */
    private static String category(int cat) {
        switch (cat) {
            case ApplicationInfo.CATEGORY_SOCIAL: return "social";
            case ApplicationInfo.CATEGORY_VIDEO: return "video";
            case ApplicationInfo.CATEGORY_IMAGE: return "image";
            case ApplicationInfo.CATEGORY_AUDIO: return "audio";
            case ApplicationInfo.CATEGORY_GAME: return "game";
            case ApplicationInfo.CATEGORY_NEWS: return "news";
            case ApplicationInfo.CATEGORY_MAPS: return "maps";
            case ApplicationInfo.CATEGORY_PRODUCTIVITY: return "productivity";
            default: return "";
        }
    }

    private static String q(String s) {
        StringBuilder b = new StringBuilder("\"");
        for (char ch : s.toCharArray()) {
            if (ch == '"' || ch == '\\') b.append('\\').append(ch);
            else if (ch < 0x20) b.append(String.format("\\u%04x", (int) ch));
            else b.append(ch);
        }
        return b.append('"').toString();
    }
}
