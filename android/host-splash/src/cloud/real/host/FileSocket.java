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
 * Bytes dos arquivos da sessão direto entre o agente e a MediaStore do perfil, sem o `content`
 * do shell (que leva ~3 s só para subir, por arquivo). Mesmo esquema da depuração remota do
 * Chrome: o app abre um socket local (namespace abstrato) com nome aleatório, o agente chega por
 * `adb forward tcp:0 localabstract:NOME` e o app só aceita quem conecta como o shell do adb
 * (uid 2000; root nos de teste). Um socket por arquivo, que fecha ao terminar ou em 15 s sem
 * conexão.
 *
 * Protocolo: ao aceitar, o app manda 1 byte 'R' (pronto). FILE_PUT: o agente manda o bloco e
 * fecha a escrita; FILE_GET: o app manda o trecho e fecha. O resultado volta no broadcast.
 *
 *   FILE_PUT --es coll [--el id N | --es name --es mime --es folder] --es sock NOME [--ez last true]
 *            → ok b64(JSON do arquivo, com o tamanho até aqui)
 *   FILE_GET --es coll --el id N --el offset O --el len L --es sock NOME → ok BYTES | missing
 */
final class FileSocket {
    private FileSocket() {}

    private static final long ACCEPT_TIMEOUT_MS = 15_000;
    private static final int SHELL_UID = 2000;

    /** Espera a conexão do agente (só o shell do adb) e devolve o socket, ou null. */
    private static LocalSocket accept(String name) throws Exception {
        LocalServerSocket server = new LocalServerSocket(name);
        final boolean[] done = {false};
        // LocalServerSocket.close() não destrava o accept(): no tempo limite, conecta em si mesmo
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
                    if (done[0] && !trusted(s)) { // tempo esgotado (a conexão é a do próprio vigia)
                        s.close();
                        return null;
                    }
                    if (trusted(s)) {
                        done[0] = true;
                        return s;
                    }
                }
                s.close(); // outro app tentando o socket: recusa e segue esperando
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
     * Um bloco do arquivo (o agente manda em blocos de até 16 MB: um broadcast não pode passar de
     * 60 s, e o arquivo vem na velocidade da internet de quem aluga). id 0 cria o arquivo
     * (pendente: nenhum app o vê pela metade); os blocos seguintes anexam; last publica.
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

    /** Um trecho do arquivo (offset, até len bytes), pelo mesmo motivo dos blocos do put. */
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
