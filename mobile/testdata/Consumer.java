// Compiled in CI against the AAR's classes.jar: it fails when the Java-visible API drifts from
// what KyCalendar-for-Android calls. Never run.
import org.kysecurity.calendar.gocore.mobile.Account;
import org.kysecurity.calendar.gocore.mobile.Calendar;
import org.kysecurity.calendar.gocore.mobile.GeneratedKey;
import org.kysecurity.calendar.gocore.mobile.KeptAccount;
import org.kysecurity.calendar.gocore.mobile.KeptRecords;
import org.kysecurity.calendar.gocore.mobile.KeyHandle;
import org.kysecurity.calendar.gocore.mobile.Mobile;
import org.kysecurity.calendar.gocore.mobile.SealedEntry;
import org.kysecurity.calendar.gocore.mobile.Split;
import org.kysecurity.calendar.gocore.mobile.ToSign;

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
        Split task = Mobile.newTask(new byte[0], 0L);
        Split doneTask = Mobile.editTask(new byte[0], new byte[0], "UTC", 0L);
        byte[] occurrences = Mobile.expandSkeleton(skeleton, 0L, 1L, "Europe/London", "");
        Account account = Mobile.unlockAccount(new byte[0], new byte[0]);
        String safety = account.safetyNumber();
        String defaultCalendar = account.defaultCalendarID();
        String self = account.address();
        byte[] own = Mobile.expandSkeleton(skeleton, 0L, 1L, "Europe/London", self);
        Calendar calendar = account.openCalendar(new byte[0]);
        String name = calendar.name();
        byte[] object = calendar.openObject(new byte[0]);
        account.follows(new byte[0]);
        KeptRecords records = account.keep(new byte[0]);
        byte[] keys = records.takeKeys();
        byte[] floor = records.floor();
        byte[] leftOut = records.leftOut();
        records.close();
        calendar.close();
        account.close();
        KeptAccount kept = Mobile.openKept(new byte[0], floor, keys);
        Calendar again = kept.openCalendar(new byte[0]);
        byte[] nextFloor = kept.floor();
        String refusal = again.writeRefusal();
        String uid = Mobile.newUID();
        byte[] late = Mobile.lateParts(new byte[0]);
        SealedEntry event = again.sealNewEvent(uid, new byte[0], 0L);
        event = again.sealEditEvent(new byte[0], new byte[0], 0L);
        event = again.sealDeleteOccurrence(new byte[0], "rid", 0L);
        SealedEntry todo = again.sealNewTask(uid, new byte[0], 0L);
        todo = again.sealEditTask(new byte[0], new byte[0], "UTC", 0L);
        byte[] readable = todo.skeleton();
        byte[] sealed = todo.sealed();
        kept.close();
        Account writing = Mobile.unlockAccountForWriting(new byte[0], new byte[0], "binding", new byte[0], 0L);
        ToSign registration = writing.writerRegistration();
        byte[] body = registration.signed(registration.message());
        ToSign write = Mobile.writeToSign(new byte[0], new byte[0], 0L);
        byte[] header = write.signed(write.message());
    }
}
