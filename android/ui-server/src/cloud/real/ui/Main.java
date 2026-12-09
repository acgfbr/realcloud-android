package cloud.real.ui;

import android.accessibilityservice.AccessibilityServiceInfo;
import android.app.UiAutomation;
import android.graphics.Rect;
import android.os.HandlerThread;
import android.os.Looper;
import android.util.SparseArray;
import android.view.accessibility.AccessibilityNodeInfo;
import android.view.accessibility.AccessibilityWindowInfo;

import java.io.BufferedReader;
import java.io.InputStreamReader;
import java.io.PrintStream;
import java.lang.reflect.Constructor;
import java.lang.reflect.Method;
import java.nio.charset.StandardCharsets;
import java.util.List;

/**
 * Session screen reader for the Real Cloud agent (agent/uiserver.go). Runs as shell via
 * app_process (like scrcpy) and keeps a UiAutomation connected: each reading takes hundreds of
 * milliseconds, instead of the 4–6 s of starting `uiautomator dump` every time.
 *
 * Protocol (stdin/stdout, one line per message):
 *   → "dump <displayId>"   ← {"w":720,"h":1600,"els":[{...}]}  or {"error":"..."}
 *   → "quit"
 * Only the requested display leaves here: the others (such as the physical one, the phone owner's)
 * are not even walked.
 *
 * The agent starts the process when the session opens (the JVM is slow on a busy phone), but
 * accessibility only turns on at the first reading and turns off after 1 min without requests: apps
 * do not keep seeing an accessibility service enabled for nothing. Exits when stdin closes (end of
 * session).
 */
public final class Main {
    private static final long IDLE_MS = 60_000;
    private static volatile long last = System.currentTimeMillis();
    private static volatile UiAutomation ua;

    public static void main(String[] args) throws Exception {
        PrintStream out = new PrintStream(System.out, true, "UTF-8");
        Thread idle = new Thread(() -> {
            while (true) {
                try {
                    Thread.sleep(5_000);
                } catch (InterruptedException e) {
                    return;
                }
                synchronized (Main.class) {
                    if (ua != null && System.currentTimeMillis() - last > IDLE_MS) {
                        disconnect(ua);
                        ua = null;
                    }
                }
            }
        });
        idle.setDaemon(true);
        idle.start();
        out.println("{\"ready\":true}");
        BufferedReader in = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.UTF_8));
        String line;
        while ((line = in.readLine()) != null) {
            last = System.currentTimeMillis();
            line = line.trim();
            if (line.equals("quit")) break;
            if (line.equals("connect")) {
                try {
                    synchronized (Main.class) {
                        if (ua == null) ua = connect();
                    }
                    out.println("{\"connected\":true}");
                } catch (Throwable t) {
                    out.println("{\"error\":" + q("não conectou o UiAutomation: " + t) + "}");
                }
                continue;
            }
            if (!line.startsWith("dump ")) {
                out.println("{\"error\":\"comando desconhecido\"}");
                continue;
            }
            try {
                UiAutomation u;
                synchronized (Main.class) {
                    if (ua == null) ua = connect();
                    u = ua;
                }
                out.println(dump(u, Integer.parseInt(line.substring(5).trim())));
            } catch (Throwable t) {
                out.println("{\"error\":" + q(String.valueOf(t)) + "}");
            }
        }
        System.exit(0);
    }

    /** Connects UiAutomation like Android's `uiautomator`, without turning off the owner's accessibility. */
    private static UiAutomation connect() throws Exception {
        HandlerThread ht = new HandlerThread("rcui");
        ht.start();
        Class<?> connCls = Class.forName("android.app.UiAutomationConnection");
        Constructor<?> cc = connCls.getDeclaredConstructor();
        cc.setAccessible(true);
        Object conn = cc.newInstance();
        Class<?> iconn = Class.forName("android.app.IUiAutomationConnection");
        Constructor<UiAutomation> c = UiAutomation.class.getDeclaredConstructor(Looper.class, iconn);
        c.setAccessible(true);
        UiAutomation ua = c.newInstance(ht.getLooper(), conn);
        Method connect = UiAutomation.class.getDeclaredMethod("connect", int.class);
        connect.setAccessible(true);
        connect.invoke(ua, UiAutomation.FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES);
        AccessibilityServiceInfo info = ua.getServiceInfo();
        info.flags |= AccessibilityServiceInfo.FLAG_RETRIEVE_INTERACTIVE_WINDOWS
                | AccessibilityServiceInfo.FLAG_INCLUDE_NOT_IMPORTANT_VIEWS
                | AccessibilityServiceInfo.FLAG_REPORT_VIEW_IDS;
        ua.setServiceInfo(info);
        // like `uiautomator dump`: wait for the screen to settle once; apps only start delivering the
        // elements after learning that accessibility is on (subsequent readings are immediate)
        try {
            ua.waitForIdle(300, 4_000);
        } catch (Exception e) {
            // screen that never settles (video playing): carry on anyway
        }
        return ua;
    }

    /** Reads the screen; right after connecting the tree may come back empty: retries for up to 3 s. */
    private static void disconnect(UiAutomation u) {
        try {
            Method m = UiAutomation.class.getDeclaredMethod("disconnect");
            m.setAccessible(true);
            m.invoke(u);
        } catch (Throwable t) {
            System.exit(0); // could not disconnect, so exit: the agent starts it again when needed
        }
    }

    private static String dump(UiAutomation ua, int display) throws InterruptedException {
        long until = System.currentTimeMillis() + 3_000;
        String out;
        while (true) {
            out = dumpOnce(ua, display);
            if (!out.endsWith("\"els\":[]}") || System.currentTimeMillis() > until) return out;
            Thread.sleep(150);
        }
    }

    private static String dumpOnce(UiAutomation ua, int display) throws InterruptedException {
        // the first reading after connecting may come without the display: Android only starts tracking it now
        List<AccessibilityWindowInfo> wins = null;
        for (int i = 0; i < 20; i++) {
            SparseArray<List<AccessibilityWindowInfo>> all = ua.getWindowsOnAllDisplays();
            wins = all.get(display);
            if (wins != null && !wins.isEmpty()) break;
            Thread.sleep(100);
        }
        if (wins == null || wins.isEmpty()) return "{\"error\":\"a tela da sessão não apareceu\"}";
        int w = 0, h = 0;
        StringBuilder els = new StringBuilder();
        Rect r = new Rect();
        // bottom to top, like uiautomator (the top window last)
        for (int i = wins.size() - 1; i >= 0; i--) {
            AccessibilityWindowInfo win = wins.get(i);
            win.getBoundsInScreen(r);
            w = Math.max(w, r.right);
            h = Math.max(h, r.bottom);
            AccessibilityNodeInfo root = win.getRoot();
            if (System.getenv("RCUI_DEBUG") != null) System.err.println("janela " + win.getTitle() + " tipo " + win.getType() + " raiz " + (root != null) + (root != null ? " filhos " + root.getChildCount() + " visível " + root.isVisibleToUser() : ""));
            if (root != null) walk(root, els, r, 0);
        }
        return "{\"w\":" + w + ",\"h\":" + h + ",\"els\":[" + els + "]}";
    }

    private static void walk(AccessibilityNodeInfo n, StringBuilder els, Rect r, int depth) {
        if (n == null || depth > 80) return;
        if (n.isVisibleToUser()) {
            n.getBoundsInScreen(r);
            String text = s(n.getText()), desc = s(n.getContentDescription()), hint = s(n.getHintText());
            String id = n.getViewIdResourceName() == null ? "" : n.getViewIdResourceName();
            boolean click = n.isClickable() || n.isLongClickable();
            if (r.width() > 0 && r.height() > 0
                    && (!text.isEmpty() || !desc.isEmpty() || !hint.isEmpty() || !id.isEmpty() || click || n.isScrollable() || n.isCheckable() || n.isEditable())) {
                if (els.length() > 0) els.append(',');
                els.append("{\"text\":").append(q(text)).append(",\"desc\":").append(q(desc)).append(",\"hint\":").append(q(hint))
                    .append(",\"id\":").append(q(id)).append(",\"class\":").append(q(s(n.getClassName())))
                    .append(",\"package\":").append(q(s(n.getPackageName())))
                    .append(",\"x\":").append(r.left).append(",\"y\":").append(r.top)
                    .append(",\"w\":").append(r.width()).append(",\"h\":").append(r.height())
                    .append(",\"clickable\":").append(click).append(",\"scrollable\":").append(n.isScrollable())
                    .append(",\"checkable\":").append(n.isCheckable()).append(",\"checked\":").append(n.isChecked())
                    .append(",\"selected\":").append(n.isSelected()).append(",\"focused\":").append(n.isFocused())
                    .append(",\"editable\":").append(n.isEditable()).append(",\"enabled\":").append(n.isEnabled())
                    .append('}');
            }
        }
        for (int i = 0; i < n.getChildCount(); i++) walk(n.getChild(i), els, r, depth + 1);
    }

    private static String s(CharSequence c) {
        return c == null ? "" : c.toString();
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
