import android.os.SystemClock;
import android.view.InputDevice;
import android.view.InputEvent;
import android.view.MotionEvent;
import java.lang.reflect.Method;
import java.util.LinkedHashMap;
import java.util.Map;

/**
 * Injects multi-touch gestures into the emulator the way scrcpy does
 * (shell user, InputManager.injectInputEvent), for testing two-finger
 * handling. Run with app_process; the argument is a script of commands
 * separated by ';':
 *   d ID X Y              a finger goes down
 *   u ID                  it lifts
 *   w MS                  wait
 *   m MS ID X Y [ID X Y]  those fingers move in a straight line to (X, Y)
 *                         over MS milliseconds, a move event every 8 ms
 */
public class Inject {
    static Object im;
    static Method inj;
    static long downTime;
    static final LinkedHashMap<Integer, float[]> ptrs = new LinkedHashMap<>();

    public static void main(String[] a) throws Exception {
        Class<?> c;
        try {
            c = Class.forName("android.hardware.input.InputManagerGlobal");
        } catch (ClassNotFoundException e) {
            c = Class.forName("android.hardware.input.InputManager");
        }
        im = c.getDeclaredMethod("getInstance").invoke(null);
        inj = im.getClass().getMethod("injectInputEvent", InputEvent.class, int.class);
        for (String cmd : String.join(" ", a).split(";")) {
            String[] t = cmd.trim().split("\\s+");
            if (t.length == 0 || t[0].isEmpty()) continue;
            switch (t[0]) {
                case "d": down(Integer.parseInt(t[1]), f(t[2]), f(t[3])); break;
                case "u": up(Integer.parseInt(t[1])); break;
                case "w": Thread.sleep(Long.parseLong(t[1])); break;
                case "m": move(t); break;
                default: throw new IllegalArgumentException("unknown command " + t[0]);
            }
        }
    }

    static float f(String s) {
        return Float.parseFloat(s);
    }

    static int indexOf(int id) {
        int i = 0;
        for (int k : ptrs.keySet()) {
            if (k == id) return i;
            i++;
        }
        return -1;
    }

    static void send(int action) throws Exception {
        int n = ptrs.size();
        MotionEvent.PointerProperties[] pp = new MotionEvent.PointerProperties[n];
        MotionEvent.PointerCoords[] pc = new MotionEvent.PointerCoords[n];
        int i = 0;
        for (Map.Entry<Integer, float[]> en : ptrs.entrySet()) {
            pp[i] = new MotionEvent.PointerProperties();
            pp[i].id = en.getKey();
            pp[i].toolType = MotionEvent.TOOL_TYPE_FINGER;
            pc[i] = new MotionEvent.PointerCoords();
            pc[i].x = en.getValue()[0];
            pc[i].y = en.getValue()[1];
            pc[i].pressure = 1f;
            pc[i].size = 0.1f;
            i++;
        }
        MotionEvent e = MotionEvent.obtain(downTime, SystemClock.uptimeMillis(), action, n, pp, pc, 0, 0, 1f, 1f, 0, 0, InputDevice.SOURCE_TOUCHSCREEN, 0);
        inj.invoke(im, e, 0);
        e.recycle();
    }

    static void down(int id, float x, float y) throws Exception {
        if (ptrs.isEmpty()) {
            downTime = SystemClock.uptimeMillis();
            ptrs.put(id, new float[] {x, y});
            send(MotionEvent.ACTION_DOWN);
        } else {
            ptrs.put(id, new float[] {x, y});
            send(MotionEvent.ACTION_POINTER_DOWN | (indexOf(id) << MotionEvent.ACTION_POINTER_INDEX_SHIFT));
        }
    }

    static void up(int id) throws Exception {
        if (ptrs.size() == 1) {
            send(MotionEvent.ACTION_UP);
            ptrs.clear();
        } else {
            send(MotionEvent.ACTION_POINTER_UP | (indexOf(id) << MotionEvent.ACTION_POINTER_INDEX_SHIFT));
            ptrs.remove(id);
        }
    }

    static void move(String[] t) throws Exception {
        long ms = Long.parseLong(t[1]);
        int k = (t.length - 2) / 3;
        int[] ids = new int[k];
        float[][] from = new float[k][];
        float[][] to = new float[k][];
        for (int j = 0; j < k; j++) {
            ids[j] = Integer.parseInt(t[2 + 3 * j]);
            from[j] = ptrs.get(ids[j]).clone();
            to[j] = new float[] {f(t[3 + 3 * j]), f(t[4 + 3 * j])};
        }
        int steps = (int) Math.max(1, ms / 8);
        long t0 = SystemClock.uptimeMillis();
        for (int s = 1; s <= steps; s++) {
            float q = s / (float) steps;
            for (int j = 0; j < k; j++) {
                float[] p = ptrs.get(ids[j]);
                p[0] = from[j][0] + (to[j][0] - from[j][0]) * q;
                p[1] = from[j][1] + (to[j][1] - from[j][1]) * q;
            }
            long target = t0 + s * 8L;
            long now = SystemClock.uptimeMillis();
            if (target > now) Thread.sleep(target - now);
            send(MotionEvent.ACTION_MOVE);
        }
    }
}
