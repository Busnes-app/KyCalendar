// Compiled in CI against the AAR's classes.jar: it fails when the Java-visible API drifts from
// what KyCalendar-for-Android calls. Never run.
import org.kysecurity.calendar.gocore.mobile.GeneratedKey;
import org.kysecurity.calendar.gocore.mobile.KeyHandle;
import org.kysecurity.calendar.gocore.mobile.Mobile;
import org.kysecurity.calendar.gocore.mobile.Split;

final class Consumer {
    static void use() throws Exception {
        GeneratedKey g = Mobile.generateKey();
        byte[] pub = g.publicKey();
        byte[] seed = g.takeSeed();
        g.close();
        KeyHandle h = Mobile.newKeyHandle(seed);
        byte[] samePub = h.publicKey();
        byte[] plain = h.openHandoff(new byte[0], new byte[0], new byte[0]);
        h.close();
        Split s = Mobile.splitObject(new byte[0]);
        byte[] skeleton = s.skeleton();
        byte[] base = s.base();
        s.close();
        String number = Mobile.identitySafetyNumber("org", "account", 1L, pub);
        Split created = Mobile.newEvent(new byte[0], 0L);
        Split edited = Mobile.editEvent(new byte[0], new byte[0], 0L);
        Split less = Mobile.deleteOccurrence(new byte[0], "rid", 0L);
        byte[] occurrences = Mobile.expandSkeleton(skeleton, 0L, 1L, "Europe/London");
        Split created = Mobile.newEvent(new byte[0], 0L);
        Split edited = Mobile.editEvent(new byte[0], new byte[0], 0L);
        Split less = Mobile.deleteOccurrence(new byte[0], "rid", 0L);
    }
}
