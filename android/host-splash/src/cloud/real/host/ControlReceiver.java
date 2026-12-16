package cloud.real.host;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;

/**
 * Commands from the agent via adb (am broadcast -n cloud.real.host/.ControlReceiver -a ...).
 * The response comes back in the broadcast's "data", which am prints.
 *   SESSION_START --es session ID --es renter a,b --es suspend x,y --el timeout ms → apps that did not pause
 *   PING → active | inactive
 *   SESSION_END → ok
 *   UNENROLL → ok | busy (session open) | not-owner
 *   ICONS --es pkgs a,b → writes a 144 px PNG of each icon to Android/data/cloud.real.host/files/icons
 *   APPS → writes files/apps.json (apps the host can allow: name, category) and their icons
 *   TEST_STATE → state of the smoke test screen (taps, text, keyboard, display)
 *   CLIP_SET --es b64 TEXT → writes the profile's clipboard (paste from the renter)
 *   CLIP_GET → text that ClipActivity read (copy from the phone to the renter) | none
 *   FILE_NEW / FILES_LIST / FILE_INFO → session files in the profile's MediaStore (Files.java)
 *   FILE_PUT / FILE_GET → file bytes over a local socket, directly with the agent (FileSocket.java)
 *   LOCK_APP --es pkg P --es perms a,b → denies the permissions to the renter's APK (POLICY_FIXED)
 *   PROXY_SET --es url socks5://user:pass@host:port → the profile's traffic goes through it (ProxyVpn.java)
 *   PROXY_STATE → up | down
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
                case "cloud.real.host.PROXY_SET":
                    out = ProxyVpn.set(c, i.getStringExtra("url"));
                    break;
                case "cloud.real.host.PROXY_STATE":
                    out = ProxyVpn.state(c);
                    break;
                default:
                    out = "unknown";
            }
            r.setResultData(out + (Session.isOwner(c) ? " owner" : " not-owner"));
            r.finish();
        }).start();
    }
}
