import { createContext, useContext } from 'react';
import * as calendarApi from './calendarApi';
import type { CalendarInfo } from './calendarApi';
import type { CalendarData } from './calendarData';
import * as api from './tasksApi';
import type { Area, SavedView, Task, TaskBody, TaskFilter } from './tasksApi';

/** What the Tasks page reads and writes. Self-hosted reads the tasks routes; the hosted build
 * reads sealed task lists through the browser's keys (`sealedCalendarData.tsx`). A feature left
 * out hides its control, so a source offers only what it can do. */
export interface TasksData {
  /** Every calendar; the page shows those holding tasks. */
  listLists(): Promise<CalendarInfo[]>;
  /** The Inbox list's ID, made on first use. */
  inbox?(): Promise<string>;
  listTasks(f: TaskFilter): Promise<Task[]>;
  createTask(calendarId: string, b: TaskBody): Promise<unknown>;
  patchTask(t: Pick<Task, 'calendar_id' | 'uid' | 'etag'>, b: TaskBody): Promise<unknown>;
  deleteTask(t: Pick<Task, 'calendar_id' | 'uid' | 'etag'>): Promise<unknown>;
  createList?(name: string): Promise<CalendarInfo>;
  renameList?(id: string, name: string): Promise<unknown>;
  deleteList?(id: string): Promise<unknown>;
  areas?: { list(): Promise<Area[]>; save(a: Area[]): Promise<Area[]> };
  views?: { list(): Promise<SavedView[]>; create(name: string, q: TaskFilter): Promise<SavedView>; remove(id: string): Promise<unknown> };
  /** As the calendar's: a note on the lists of others, and what arrives after the user's own. */
  SharedNote?: CalendarData['SharedNote'];
  onLate?: CalendarData['onLate'];
  /** Flagged from mail (KyPost) and its settings. */
  flagged: boolean;
  /** Progress: habits, goals and insights, which the server computes. */
  review: boolean;
  /** Subtasks, habits, images and file links in the task form. */
  extras: boolean;
}

export const apiTasksData: TasksData = {
  listLists: calendarApi.listCalendars,
  inbox: api.inbox,
  listTasks: api.listTasks,
  createTask: api.createTask,
  patchTask: api.patchTask,
  deleteTask: api.deleteTask,
  createList: (name) => calendarApi.createCalendar({ name, components: ['VTODO'] }),
  renameList: (id, name) => calendarApi.patchCalendar(id, { name }),
  deleteList: calendarApi.deleteCalendar,
  areas: { list: api.listAreas, save: api.saveAreas },
  views: { list: api.listViews, create: api.createView, remove: api.deleteView },
  flagged: true,
  review: true,
  extras: true,
};

export const TasksDataContext = createContext<TasksData>(apiTasksData);
export const useTasksData = () => useContext(TasksDataContext);
