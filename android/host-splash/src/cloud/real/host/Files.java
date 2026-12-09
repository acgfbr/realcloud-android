package cloud.real.host;

import android.content.ContentResolver;
import android.content.ContentValues;
import android.content.Context;
import android.database.Cursor;
import android.net.Uri;
import android.provider.MediaStore;
import android.util.Base64;

import org.json.JSONArray;
import org.json.JSONObject;

import java.nio.charset.StandardCharsets;

/**
 * Session files through the profile's own MediaStore (fast: no crossing users nor starting the
 * shell's `content`). The bytes go over a local socket (FileSocket.java); the agent's `content
 * write/read` stays as a fallback for the old app.
 * See the all-files access (appops MANAGE_EXTERNAL_STORAGE), granted by the agent when creating
 * the profile: without it, the list would only have what this app created.
 *
 *   FILE_NEW --es coll images|video|downloads --es name N --es mime M --es folder F → b64(JSON)
 *   FILES_LIST → b64(JSON array, newest first)
 *   FILE_INFO --es coll C --el id N → b64(JSON) | missing
 */
final class Files {
    private Files() {}

    private static final String[] PROJECTION = {
            MediaStore.MediaColumns._ID, MediaStore.MediaColumns.DISPLAY_NAME,
            MediaStore.MediaColumns.RELATIVE_PATH, MediaStore.MediaColumns.SIZE,
            MediaStore.MediaColumns.MIME_TYPE, MediaStore.MediaColumns.DATE_MODIFIED,
    };

    static Uri collection(String coll) {
        switch (coll == null ? "" : coll) {
            case "images": return MediaStore.Images.Media.getContentUri(MediaStore.VOLUME_EXTERNAL_PRIMARY);
            case "video": return MediaStore.Video.Media.getContentUri(MediaStore.VOLUME_EXTERNAL_PRIMARY);
            case "downloads": return MediaStore.Downloads.getContentUri(MediaStore.VOLUME_EXTERNAL_PRIMARY);
            default: return null;
        }
    }

    private static String b64(String s) {
        return Base64.encodeToString(s.getBytes(StandardCharsets.UTF_8), Base64.NO_WRAP);
    }

    static String create(Context c, String coll, String name, String mime, String folder) {
        Uri base = collection(coll);
        if (base == null || name == null || folder == null) return "bad-args";
        ContentValues v = new ContentValues();
        v.put(MediaStore.MediaColumns.DISPLAY_NAME, name);
        v.put(MediaStore.MediaColumns.RELATIVE_PATH, folder);
        if (mime != null) v.put(MediaStore.MediaColumns.MIME_TYPE, mime);
        try {
            Uri uri = c.getContentResolver().insert(base, v);
            if (uri == null) return "insert-null";
            JSONObject o = one(c.getContentResolver(), uri, coll);
            return o == null ? "insert-missing" : "ok " + b64(o.toString());
        } catch (Exception e) {
            return "error:" + e.getClass().getSimpleName() + ":" + String.valueOf(e.getMessage()).replace('"', '\'');
        }
    }

    static String info(Context c, String coll, long id) {
        Uri base = collection(coll);
        if (base == null || id <= 0) return "bad-args";
        try {
            JSONObject o = one(c.getContentResolver(), Uri.withAppendedPath(base, String.valueOf(id)), coll);
            return o == null ? "missing" : "ok " + b64(o.toString());
        } catch (Exception e) {
            return "error:" + e.getClass().getSimpleName();
        }
    }

    static String list(Context c, int limit) {
        JSONArray all = new JSONArray();
        try {
            for (String coll : new String[]{"images", "video", "downloads"}) {
                try (Cursor cur = c.getContentResolver().query(collection(coll), PROJECTION, null, null,
                        MediaStore.MediaColumns.DATE_MODIFIED + " DESC")) {
                    while (cur != null && cur.moveToNext() && all.length() < limit * 3) {
                        JSONObject o = row(cur, coll);
                        if (o.optLong("size") > 0 || !o.optString("mime").isEmpty()) all.put(o);
                    }
                }
            }
            return "ok " + b64(all.toString());
        } catch (Exception e) {
            return "error:" + e.getClass().getSimpleName();
        }
    }

    /** "ok b64(JSON)" of the file at uri (used after the upload over the socket). */
    static String describe(ContentResolver r, Uri uri, String coll) throws Exception {
        JSONObject o = one(r, uri, coll);
        return o == null ? "insert-missing" : "ok " + b64(o.toString());
    }

    private static JSONObject one(ContentResolver r, Uri uri, String coll) throws Exception {
        try (Cursor cur = r.query(uri, PROJECTION, null, null, null)) {
            return cur != null && cur.moveToFirst() ? row(cur, coll) : null;
        }
    }

    private static JSONObject row(Cursor cur, String coll) throws Exception {
        JSONObject o = new JSONObject();
        o.put("id", cur.getLong(0));
        o.put("collection", coll);
        o.put("name", str(cur, 1));
        o.put("path", str(cur, 2));
        o.put("size", cur.isNull(3) ? 0 : cur.getLong(3));
        o.put("mime", str(cur, 4));
        o.put("modified", cur.isNull(5) ? 0 : cur.getLong(5) * 1000);
        return o;
    }

    private static String str(Cursor cur, int i) {
        return cur.isNull(i) ? "" : cur.getString(i);
    }
}
