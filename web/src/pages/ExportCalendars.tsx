import { useEffect, useRef, useState } from 'react';
import { names } from '../brand';
import { exportFiles, exportTime, wipe, type CalendarExport } from '../calendarExport';
import type { CalendarSession } from '../calendarSession';
import { sealedCalendarDataFor } from '../sealedCalendarData';
import { zip, type ZipEntry } from '../zip';

/** Hands the browser a file to save. */
function save(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = name;
  a.click();
  // Some browsers read the file only after the click returns.
  setTimeout(() => URL.revokeObjectURL(url), 60_000);
}

function missing({ calendars, leftOut }: CalendarExport) {
  const items = calendars.reduce((n, c) => n + c.unreadable.length, 0);
  const closed = calendars.filter((c) => c.closed).length + leftOut.own;
  const shared = leftOut.shared + (leftOut.named?.length ?? 0);
  const count = (n: number, one: string) => `${n} ${one}${n === 1 ? '' : 's'}`;
  return [
    closed && `${count(closed, 'calendar')} of yours`,
    items && `${count(items, 'item')} this browser couldn't open`,
    shared && `${count(shared, 'calendar')} shared with you (ask the owner for a copy)`,
  ].filter(Boolean).join(', ');
}

/** The oldest moment any calendar in the file is current to. */
function contentsAsOf({ calendars }: CalendarExport) {
  const times = calendars.flatMap((c) => (c.asOf ? [c.asOf.getTime()] : []));
  return times.length ? ` Contents as of ${exportTime(new Date(Math.min(...times)))}; later changes may be missing.` : '';
}

/** A hosted member's export: every calendar and task list they own, opened and packed in this
 * browser. The server only answers the same reads as for showing them. */
export function ExportCalendars({ session }: { session: CalendarSession }) {
  const [progress, setProgress] = useState('');
  const [error, setError] = useState('');
  const [done, setDone] = useState<{ file: string; asOf: string; missing: string }>();
  const page = useRef<AbortController>(undefined);
  useEffect(() => {
    const open = (page.current = new AbortController());
    return () => open.abort();
  }, []);

  async function run() {
    const signal = page.current!.signal;
    setError('');
    setDone(undefined);
    setProgress('Reading your calendars…');
    let data: CalendarExport | undefined, files: ZipEntry[] = [];
    try {
      data = await sealedCalendarDataFor(session).exportAll(signal, (name) => setProgress(`Reading “${name}”…`));
      const now = new Date();
      const date = [now.getFullYear(), now.getMonth() + 1, now.getDate()].map((n) => String(n).padStart(2, '0')).join('-');
      const file = `${names.calendar} ${date}.zip`;
      files = exportFiles(data, names.calendar, now);
      const packed = zip(files, now);
      // Someone who left the page or signed out, here or in another tab, gets no unencrypted file afterwards.
      await session.guard(true);
      signal.throwIfAborted();
      session.lifetime.signal.throwIfAborted();
      save(packed, file);
      setDone({ file, asOf: contentsAsOf(data), missing: missing(data) });
    } catch (e) {
      if (signal.aborted || session.lifetime.signal.aborted) return;
      setError(e instanceof Error && e.message === 'An export is already running.' ? e.message
        : 'The export stopped before it finished, and no file was saved. Check your connection and try again.');
    } finally {
      // The zip has its own copy. Nothing else needs these bytes, saved or not.
      for (const { data: bytes } of files) bytes.fill(0);
      if (data) wipe(data.calendars);
      if (!signal.aborted) setProgress('');
    }
  }

  return (
    <div className="card">
      <h2 className="section-title">Export your calendars and tasks</h2>
      <p>You get one zip file: an .ics file for each calendar and task list you own, which other calendar apps can import, and a page you can read in any browser.</p>
      <p><strong>The file is not encrypted.</strong> Anyone who gets it can read your calendars.</p>
      <div className="form-actions">
        <button type="button" disabled={!!progress} onClick={() => void run()}>{progress ? 'Exporting…' : 'Export'}</button>
      </div>
      <p role="status">{progress || (done && `Your browser is now saving ${done.file}. Check that it’s in your downloads before you delete anything.${done.asOf}`)}</p>
      {done?.missing && <p role="alert">Not in the export: {done.missing}. The page in the zip file says more.</p>}
      {error && <p role="alert">{error}</p>}
    </div>
  );
}
