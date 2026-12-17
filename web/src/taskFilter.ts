import type { PriorityName, Status, StatusName, Task, TaskFilter } from './tasksApi';

// The Tasks API's list rules (internal/api/tasks.go listTasks), run in the browser on sealed
// tasks the server cannot read: the same statuses, filters and orders.

const STATUS: Record<StatusName, Status> = { 'needs-action': 'NEEDS-ACTION', 'in-process': 'IN-PROCESS', completed: 'COMPLETED', cancelled: 'CANCELLED' };

export function priorityOf(p = 0): PriorityName {
  return p === 0 ? 'none' : p <= 4 ? 'high' : p === 5 ? 'medium' : 'low';
}

// Case and accents fold away, as the server's search does.
const fold = (s: string) => s.normalize('NFD').replace(/\p{M}/gu, '').toLowerCase();

/** Every word appears in the title, notes or tags. */
export function matches(t: Task, q: string): boolean {
  const body = fold([t.title, t.notes ?? '', ...(t.tags ?? [])].join('\n'));
  return q.trim().split(/\s+/).filter(Boolean).every((w) => body.includes(fold(w)));
}

// A date-only due is its UTC midnight, as the server's list reads it (internal/tasks moment). The
// smart sort's overdue block cannot reorder anything: an overdue due is earlier than any other.
const dueMs = (t: Task) => (t.due ? new Date(t.due.length === 10 ? `${t.due}T00:00:00Z` : t.due).getTime() : NaN);
// The local day of a due date: a date as written, a time in this browser's zone.
const dueDay = (t: Task) => {
  if (!t.due) return '';
  if (t.due.length === 10) return t.due;
  const d = new Date(t.due);
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
};

export function filterTasks(all: Task[], f: TaskFilter, now = Date.now()): Task[] {
  // Subtask counts come from every task, whatever the filter shows.
  const subs = new Map<string, [number, number]>();
  for (const t of all) {
    if (!t.parent) continue;
    const k = `${t.calendar_id}/${t.parent}`;
    const n = subs.get(k) ?? [0, 0];
    subs.set(k, [n[0] + 1, n[1] + (t.status === 'COMPLETED' ? 1 : 0)]);
  }
  const statuses = f.status?.length ? f.status.map((s) => STATUS[s]) : ['NEEDS-ACTION', 'IN-PROCESS'];
  const picked = all.filter((t) => {
    if (f.lists?.length && !f.lists.includes(t.calendar_id)) return false;
    if (!statuses.includes(t.status) || (f.source && t.source !== f.source)) return false;
    if (f.q && !matches(t, f.q)) return false;
    if (f.priority?.length && !f.priority.includes(priorityOf(t.priority))) return false;
    if (f.tags?.length && !f.tags.some((tag) => (t.tags ?? []).some((have) => have.toLowerCase() === tag.toLowerCase()))) return false;
    const day = dueDay(t);
    if ((f.due_from && (!day || day < f.due_from)) || (f.due_to && (!day || day > f.due_to))) return false;
    return true;
  }).map((t) => {
    const n = subs.get(`${t.calendar_id}/${t.uid}`);
    return n ? { ...t, subtasks: n[0], subtasks_done: n[1] } : t;
  });
  const cmp = (a: string | number, b: string | number) => (a < b ? -1 : a > b ? 1 : 0);
  const tie = (a: Task, b: Task) => cmp(a.title.toLowerCase(), b.title.toLowerCase()) || cmp(a.calendar_id, b.calendar_id) || cmp(a.uid, b.uid);
  const byDue = (a: Task, b: Task) => {
    const x = dueMs(a), y = dueMs(b);
    return isNaN(x) && isNaN(y) ? 0 : isNaN(x) ? 1 : isNaN(y) ? -1 : cmp(x, y);
  };
  const prio = (t: Task) => (t.priority ? t.priority : 10);
  const time = (v?: string) => (v ? new Date(v).getTime() : 0);
  const overdue = (t: Task) => !isNaN(dueMs(t)) && dueMs(t) < now;
  return picked.sort((a, b) => {
    switch (f.sort) {
      case 'due': return byDue(a, b) || tie(a, b);
      case 'priority': return cmp(prio(a), prio(b)) || byDue(a, b) || tie(a, b);
      case 'created': return cmp(time(b.created), time(a.created)) || tie(a, b);
      case 'title': return tie(a, b);
    }
    if (statuses.length === 1 && statuses[0] === 'COMPLETED') return cmp(time(b.completed_at), time(a.completed_at)) || tie(a, b);
    if (overdue(a) !== overdue(b)) return overdue(a) ? -1 : 1;
    return byDue(a, b) || cmp(prio(a), prio(b)) || tie(a, b);
  });
}
