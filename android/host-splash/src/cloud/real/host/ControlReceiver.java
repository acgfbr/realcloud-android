package cloud.real.host;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;

/**
 * Comandos do agente pelo adb (am broadcast -n cloud.real.host/.ControlReceiver -a ...).
 * A resposta volta no "data" do broadcast, que o am imprime.
 *   SESSION_START --es session ID --es renter a,b --es suspend x,y --el timeout ms → apps que não pausaram
 *   PING → active | inactive
 *   SESSION_END → ok
 *   UNENROLL → ok | busy (sessão aberta) | not-owner
 *   ICONS --es pkgs a,b → grava PNG 144 px de cada ícone em Android/data/cloud.real.host/files/icons
 *   APPS → grava files/apps.json (apps que o host pode liberar: nome, categoria) e os ícones deles
 *   TEST_STATE → estado da tela de teste do smoke (toques, texto, teclado, tela)
 *   CLIP_SET --es b64 TEXTO → grava a área de transferência do perfil (colar de quem aluga)
 *   CLIP_GET → texto que a ClipActivity leu (copiar do celular para quem aluga) | none
 *   FILE_NEW / FILES_LIST / FILE_INFO → arquivos da sessão na MediaStore do perfil (Files.java)
 *   FILE_PUT / FILE_GET → bytes do arquivo por socket local, direto com o agente (FileSocket.java)
 *   LOCK_APP --es pkg P --es perms a,b → nega as permissões ao APK de quem aluga (POLICY_FIXED)
 */
public class ControlReceiver extends BroadcastReceiver {
    @Override
    public void onReceive(Context c, Intent i) {
        String a = i.getAction() == null ? "" : i.getAction();
        PendingResult r = goAsync();
        new Thread(() -> {
            String out;
            switch (a) {
                case "cloud.real.host.SESSION_START":
                    out = "failed=" + Session.start(c, i.getStringExtra("session"),
                            Session.list(i.getStringExtra("renter")), Session.list(i.getStringExtra("suspend")),
                            i.getLongExtra("timeout", 300_000), i.getLongExtra("since", System.currentTimeMillis()));
                    break;
                case "cloud.real.host.PING":
                    out = Session.ping(c);
                    break;
                case "cloud.real.host.SESSION_END":
                    Session.end(c);
                    out = "ok";
                    break;
                case "cloud.real.host.UNENROLL":
                    out = Session.unenroll(c);
                    break;
                case "cloud.real.host.ICONS":
                    out = Icons.write(c, Session.list(i.getStringExtra("pkgs")));
                    break;
                case "cloud.real.host.APPS":
                    out = Apps.write(c);
                    break;
                case "cloud.real.host.TEST_STATE":
                    out = TestActivity.state();
                    break;
                case "cloud.real.host.CLIP_SET":
                    out = Clip.set(c, i.getStringExtra("b64"));
                    break;
                case "cloud.real.host.CLIP_GET":
                    out = ClipActivity.take();
                    break;
                case "cloud.real.host.FILE_NEW":
                    out = Files.create(c, i.getStringExtra("coll"), i.getStringExtra("name"),
                            i.getStringExtra("mime"), i.getStringExtra("folder"));
                    break;
                case "cloud.real.host.FILES_LIST":
                    out = Files.list(c, 200);
                    break;
                case "cloud.real.host.FILE_PUT":
                    out = FileSocket.put(c, i.getStringExtra("coll"), i.getLongExtra("id", 0), i.getStringExtra("name"),
                            i.getStringExtra("mime"), i.getStringExtra("folder"), i.getStringExtra("sock"), i.getBooleanExtra("last", false));
                    break;
                case "cloud.real.host.FILE_GET":
                    out = FileSocket.get(c, i.getStringExtra("coll"), i.getLongExtra("id", 0), i.getLongExtra("offset", 0),
                            i.getLongExtra("len", 0), i.getStringExtra("sock"));
                    break;
                case "cloud.real.host.LOCK_APP":
                    out = Session.lockApp(c, i.getStringExtra("pkg"), Session.list(i.getStringExtra("perms")));
                    break;
                case "cloud.real.host.FILE_INFO":
                    out = Files.info(c, i.getStringExtra("coll"), i.getLongExtra("id", 0));
                    break;
                default:
                    out = "unknown";
            }
            r.setResultData(out + (Session.isOwner(c) ? " owner" : " not-owner"));
            r.finish();
        }).start();
    }
}
