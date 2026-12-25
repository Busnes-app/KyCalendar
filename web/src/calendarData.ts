import { createContext, useContext, type ComponentType } from 'react';
import * as api from './calendarApi';
import type { CalendarInfo, EventInfo } from './calendarApi';
import type { GuestParts } from './components/Guests';
import { listTasks, type Task } from './tasksApi';

/** What the calendar views read and write. Self-hosted reads the calendar routes; the hosted build
 * reads sealed collections through the browser's keys (`sealedCalendarData.ts`). An operation left
 * out hides its control, so a source offers only what it can do. */
export type Late = 'calendars' | 'items';
export interface CalendarData {
  listCalendars(): Promise<CalendarInfo[]>;
  /** Instances over [start, end) in the viewer's zone, for the given calendars. */
  listEvents(start: Date, end: Date, tz: string, ids: string[]): Promise<EventInfo[]>;
  /** Whether what listEvents gave leaves out invitations, for want of room. */
  cutShort?: (events: EventInfo[]) => boolean;
  /** Tasks with a time, shown on the calendar as "Task: …" items. */
  listTasks(lists: string[]): Promise<Task[]>;
  /** The Tasks page reads this source too, so a task list links to it. */
  tasksPage: boolean;
  /** What a new calendar may hold. */
  holds: readonly api.Holds[];
  /** Events take rooms and equipment (the server must read the event to book them). */
  rooms: boolean;
  createCalendar?: typeof api.createCalendar;
  patchCalendar?: typeof api.patchCalendar;
  deleteCalendar?: typeof api.deleteCalendar;
  subscribeCalendar?: typeof api.subscribeCalendar;
  updateSubscriptionLink?: typeof api.updateSubscriptionLink;
  refreshSubscription?: typeof api.refreshSubscription;
  /** Removes a subscribed calendar where `deleteCalendar` is not offered. */
  unsubscribeCalendar?: (id: string) => Promise<void>;
  importCSV?: typeof api.importCSV;
  /** Reads an import file before a new calendar is made for it (a source that cannot delete a
   * calendar again checks first). */
  checkImport?: (file: Blob, zone: string, order: api.DateOrder) => Promise<void>;
  /** What the subscribe form says about who can read an outside calendar. */
  subscriptionHint?: string;
  /** Imports .ics files as well as CSV. */
  importsICS?: boolean;
  createEvent?: typeof api.createEvent;
  updateEvent?: typeof api.updateEvent;
  deleteEvent?: typeof api.deleteEvent;
  /** Extra controls on a calendar's row, and a line under it (hosted sharing and key changes). */
  RowActions?: ComponentType<{ calendar: CalendarInfo; onChanged: () => void }>;
  RowNote?: ComponentType<{ calendar: CalendarInfo; onChanged: () => void }>;
  /** What holds for the calendars of others as a whole, under their list. */
  SharedNote?: ComponentType;
  /** Guests of an event whose text the server can't read: the browser invites, answers and sends. */
  guests?: GuestParts;
  /** Tells when calendars of others, or what they hold, arrived after a listing had answered without
   * them. Returns what ends it. */
  onLate?: (tell: (what: Late) => void) => () => void;
}

export const apiCalendarData: CalendarData = {
  listCalendars: api.listCalendars,
  listEvents: api.listEvents,
  listTasks: (lists) => listTasks({ lists }),
  tasksPage: true,
  holds: ['events', 'tasks', 'both'],
  rooms: true,
  createCalendar: api.createCalendar,
  patchCalendar: api.patchCalendar,
  deleteCalendar: api.deleteCalendar,
  subscribeCalendar: api.subscribeCalendar,
  updateSubscriptionLink: api.updateSubscriptionLink,
  refreshSubscription: api.refreshSubscription,
  importCSV: api.importCSV,
  createEvent: api.createEvent,
  updateEvent: api.updateEvent,
  deleteEvent: api.deleteEvent,
};

export const CalendarDataContext = createContext<CalendarData>(apiCalendarData);
export const useCalendarData = () => useContext(CalendarDataContext);
