import type { CalendarInfo } from '../calendarApi';

/** The calendars of a picker. Another person's are grouped under their address, so a calendar's name
 * can't pass for one of the user's own or for somebody else's. */
export function CalendarOptions({ calendars }: { calendars: CalendarInfo[] }) {
  const owners = [...new Set(calendars.flatMap((c) => (c.shared_by === undefined ? [] : [c.shared_by])))];
  const option = (c: CalendarInfo) => <option key={c.id} value={c.id}>{c.name}</option>;
  return <>
    {calendars.filter((c) => c.shared_by === undefined).map(option)}
    {owners.map((owner) => <optgroup key={'by ' + owner} label={owner ? `Shared by ${owner}` : 'Shared with you'}>
      {calendars.filter((c) => c.shared_by === owner).map(option)}
    </optgroup>)}
  </>;
}
