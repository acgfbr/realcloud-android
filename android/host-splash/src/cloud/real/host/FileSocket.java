package cloud.real.host;

import android.content.ContentResolver;
import android.content.ContentValues;
import android.content.Context;
import android.net.Credentials;
import android.net.LocalServerSocket;
import android.net.LocalSocket;
import android.net.LocalSocketAddress;
import android.net.Uri;
import android.provider.MediaStore;

import java.io.InputStream;
import java.io.OutputStream;

/**
 * Session file bytes go directly between the agent and the profile's MediaStore, without the shell's
 * `content` (which takes ~3 s just to start, per file). Same scheme as Chrome remote debugging: the
 * app opens a local socket (abstract namespace) with a random name, the agent reaches it via
 * `adb forward tcp:0 localabstract:NAME` and the app only accepts whoever connects as the adb shell
 * (uid 2000; root on test devices). One socket per file, which closes when done or after 15 s
 * without a connection.
 *
 * Protocol: on accept, the app sends 1 byte 'R' (ready). FILE_PUT: the agent sends the block and
 * closes its write side; FILE_GET: the app sends the chunk and closes. The result comes back in the
 * broadcast.
 *
 *   FILE_PUT --es coll [--el id N | --es name --es mime --es folder] --es sock NAME [--ez last true]
 *            → ok b64(file JSON, with the size so far)
 *   FILE_GET --es coll --el id N --el offset O --el len L --es sock NAME → ok BYTES | missing
 */
final class FileSocket {
    private FileSocket() {}

    private static final long ACCEPT_TIMEOUT_MS = 15_000;
    private static final int SHELL_UID = 2000;

    /** Waits for the agent's connection (adb shell only) and returns the socket, or null. */
    private static LocalSocket accept(String name) throws Exception {
        LocalServerSocket server = new LocalServerSocket(name);
        final boolean[] done = {false};
        // LocalServerSocket.close() does not unblock accept(): on timeout, connect to itself
        Thread watchdog = new Thread(() -> {
            try {
                Thread.sleep(ACCEPT_TIMEOUT_MS);
                synchronized (done) {
                    if (done[0]) return;
                    done[0] = true;
                }
                LocalSocket poke = new LocalSocket();
                poke.connect(new LocalSocketAddress(name));
                poke.close();
            } catch (Exception ignored) {
            }
        });
        watchdog.setDaemon(true);
        watchdog.start();
        try {
            while (true) {
                LocalSocket s = server.accept();
                synchronized (done) {
                    if (done[0] && !trusted(s)) { // timed out (the connection is the watchdog's own)
                        s.close();
                        return null;
                    }
                    if (trusted(s)) {
                        done[0] = true;
                        return s;
                    }
                }
                s.close(); // another app trying the socket: refuse and keep waiting
            }
        } finally {
            server.close();
        }
    }

    private static boolean trusted(LocalSocket s) {
        try {
            Credentials cr = s.getPeerCredentials();
            return cr.getUid() == SHELL_UID || cr.getUid() == 0;
        } catch (Exception e) {
            return false;
        }
    }

    /**
     * One block of the file (the agent sends blocks of up to 16 MB: a broadcast cannot exceed 60 s,
     * and the file arrives at the speed of the renter's internet). id 0 creates the file (pending:
     * no app sees it half-written); the following blocks append; last publishes it.
     */
    static String put(Context c, String coll, long id, String name, String mime, String folder, String sock, boolean last) {
        Uri base = Files.collection(coll);
        if (base == null || sock == null || (id == 0 && (name == null || folder == null))) return "bad-args";
        ContentResolver r = c.getContentResolver();
        Uri uri = null;
        try {
            if (id == 0) {
                ContentValues v = new ContentValues();
                v.put(MediaStore.MediaColumns.DISPLAY_NAME, name);
                v.put(MediaStore.MediaColumns.RELATIVE_PATH, folder);
                v.put(MediaStore.MediaColumns.IS_PENDING, 1);
                if (mime != null) v.put(MediaStore.MediaColumns.MIME_TYPE, mime);
                uri = r.insert(base, v);
                if (uri == null) return "insert-null";
            } else {
                uri = Uri.withAppendedPath(base, String.valueOf(id));
            }
            LocalSocket s = accept(sock);
            if (s == null) return "timeout";
            try (LocalSocket sk = s; OutputStream out = r.openOutputStream(uri, id == 0 ? "w" : "wa")) {
                sk.getOutputStream().write('R');
                sk.getOutputStream().flush();
                InputStream in = sk.getInputStream();
                byte[] buf = new byte[256 * 1024];
                for (int k; (k = in.read(buf)) > 0; ) out.write(buf, 0, k);
            }
            if (last) {
                ContentValues done = new ContentValues();
                done.put(MediaStore.MediaColumns.IS_PENDING, 0);
                r.update(uri, done, null, null);
            }
            return Files.describe(r, uri, coll);
        } catch (Exception e) {
            return "error:" + e.getClass().getSimpleName() + ":" + String.valueOf(e.getMessage()).replace('"', '\'');
        }
    }

    /** One chunk of the file (offset, up to len bytes), for the same reason as put's blocks. */
    static String get(Context c, String coll, long id, long offset, long len, String sock) {
        Uri base = Files.collection(coll);
        if (base == null || id <= 0 || offset < 0 || len <= 0 || sock == null) return "bad-args";
        Uri uri = Uri.withAppendedPath(base, String.valueOf(id));
        try (InputStream in = c.getContentResolver().openInputStream(uri)) {
            if (in == null) return "missing";
            for (long skip = offset; skip > 0; ) {
                long k = in.skip(skip);
                if (k <= 0) break;
                skip -= k;
            }
            LocalSocket s = accept(sock);
            if (s == null) return "timeout";
            long n = 0;
            try (LocalSocket sk = s) {
                OutputStream out = sk.getOutputStream();
                out.write('R');
                byte[] buf = new byte[256 * 1024];
                for (int k; n < len && (k = in.read(buf, 0, (int) Math.min(buf.length, len - n))) > 0; n += k) out.write(buf, 0, k);
                out.flush();
                sk.shutdownOutput();
            }
            return "ok " + n;
        } catch (java.io.FileNotFoundException e) {
            return "missing";
        } catch (Exception e) {
            return "error:" + e.getClass().getSimpleName() + ":" + String.valueOf(e.getMessage()).replace('"', '\'');
        }
    }
}
