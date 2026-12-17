import { expect, it } from 'vitest';
import { filterTasks, matches, priorityOf } from './taskFilter';
import type { Task } from './tasksApi';

const task = (uid: string, extra: Partial<Task> = {}): Task => ({ calendar_id: 'l', uid, etag: '', title: uid, status: 'NEEDS-ACTION', editable: true, ...extra });
const now = Date.UTC(2026, 11, 16, 12);

it('shows open tasks by default and the asked statuses otherwise', () => {
  const all = [task('a'), task('b', { status: 'IN-PROCESS' }), task('c', { status: 'COMPLETED', completed_at: '2026-12-15T10:00:00Z' }),
    task('d', { status: 'COMPLETED', completed_at: '2026-12-16T10:00:00Z' }), task('e', { status: 'CANCELLED' })];
  expect(filterTasks(all, {}, now).map((t) => t.uid)).toEqual(['a', 'b']);
  // Completed alone: newest completion first.
  expect(filterTasks(all, { status: ['completed'] }, now).map((t) => t.uid)).toEqual(['d', 'c']);
});

it('filters like the server: lists, words, priority, tags and due range', () => {
  const all = [
    task('a', { title: 'Résumé update', priority: 1, tags: ['Work'], due: '2026-12-20' }),
    task('b', { title: 'Groceries', notes: 'milk and eggs', priority: 5, calendar_id: 'm' }),
    task('c', { title: 'Taxes', priority: 9, due: '2026-12-31T09:00:00Z' }),
  ];
  expect(filterTasks(all, { lists: ['m'] }, now).map((t) => t.uid)).toEqual(['b']);
  expect(filterTasks(all, { q: 'resume' }, now).map((t) => t.uid)).toEqual(['a']);
  expect(filterTasks(all, { q: 'MILK eggs' }, now).map((t) => t.uid)).toEqual(['b']);
  expect(filterTasks(all, { q: 'work' }, now).map((t) => t.uid)).toEqual(['a']); // tags are searched
  expect(filterTasks(all, { priority: ['medium'] }, now).map((t) => t.uid)).toEqual(['b']);
  expect(filterTasks(all, { tags: ['work'] }, now).map((t) => t.uid)).toEqual(['a']);
  expect(filterTasks(all, { due_from: '2026-12-21' }, now).map((t) => t.uid)).toEqual(['c']);
  expect(filterTasks(all, { due_to: '2026-12-20' }, now).map((t) => t.uid)).toEqual(['a']);
  expect([priorityOf(0), priorityOf(4), priorityOf(5), priorityOf(6)]).toEqual(['none', 'high', 'medium', 'low']);
  expect(matches(task('x', { title: 'e-mail Bob' }), 'mail bob')).toBe(true);
});

it('orders overdue first, then by due date and priority; other sorts as asked', () => {
  const all = [
    task('later', { due: '2026-12-30' }), task('none', { priority: 1 }), task('late', { due: '2026-12-01' }),
    task('soon-low', { due: '2026-12-20', priority: 9 }), task('soon-high', { due: '2026-12-20', priority: 1 }),
  ];
  expect(filterTasks(all, {}, now).map((t) => t.uid)).toEqual(['late', 'soon-high', 'soon-low', 'later', 'none']);
  expect(filterTasks(all, { sort: 'title' }, now).map((t) => t.uid)).toEqual(['late', 'later', 'none', 'soon-high', 'soon-low']);
  expect(filterTasks(all, { sort: 'priority' }, now).map((t) => t.uid)).toEqual(['soon-high', 'none', 'soon-low', 'late', 'later']);
});

// A date-only task due today sorts before a timed one later today, as the server's smart sort
// (internal/api/tasks.go, a date as UTC midnight) orders them.
it('sorts a date-only task due today as the server does', () => {
  const all = [task('tomorrow', { due: '2026-12-17' }), task('today', { due: '2026-12-16' }), task('timed', { due: '2026-12-16T15:00:00Z' })];
  expect(filterTasks(all, {}, now).map((t) => t.uid)).toEqual(['today', 'timed', 'tomorrow']);
});

it('counts subtasks from every task, whatever is shown', () => {
  const all = [task('p'), task('s1', { parent: 'p' }), task('s2', { parent: 'p', status: 'COMPLETED' })];
  const [p] = filterTasks(all, { q: 'p' }, now).filter((t) => t.uid === 'p');
  expect([p.subtasks, p.subtasks_done]).toEqual([2, 1]);
});
