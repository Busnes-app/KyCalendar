import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { TasksPage } from './TasksPage';
import { CalendarDataContext, type CalendarData } from '../calendarData';
import { TasksDataContext, type TasksData } from '../tasksData';
import type { CalendarInfo } from '../calendarApi';
import type { Task } from '../tasksApi';

afterEach(() => { cleanup(); localStorage.clear(); document.body.innerHTML = ''; });

const list: CalendarInfo = { id: 'l1', name: 'Errands', color: '', description: '', kind: 'personal', role: 'owner', components: ['VTODO'] };
const task: Task = { calendar_id: 'l1', uid: 'u1', etag: 'e1', title: 'Water plants', status: 'NEEDS-ACTION', editable: true };

// A source like the hosted one: lists and tasks only.
function sealedLike(): TasksData {
  return {
    listLists: vi.fn(async () => [list]), listTasks: vi.fn(async (f) => (f.status?.includes('completed') ? [] : [task])),
    createTask: vi.fn(async () => 'u2'), patchTask: vi.fn(async () => {}), deleteTask: vi.fn(async () => {}),
    createList: vi.fn(async () => list), renameList: vi.fn(async () => {}), flagged: false, review: false, extras: false,
  };
}
const calendar = { listCalendars: vi.fn(async () => [list]), listEvents: vi.fn(async () => []), listTasks: vi.fn(async () => []), tasksPage: true, holds: ['tasks'], rooms: false } as unknown as CalendarData;

function renderWith(data: TasksData) {
  const slot = document.body.appendChild(document.createElement('div'));
  return render(
    <CalendarDataContext.Provider value={calendar}>
      <TasksDataContext.Provider value={data}><TasksPage sidebarSlot={slot} /></TasksDataContext.Provider>
    </CalendarDataContext.Provider>,
  );
}

it('offers only what the source can do', async () => {
  localStorage.setItem('kycalendar.tasksView', JSON.stringify({ kind: 'smart', id: 'insights' })); // saved by the other build
  const data = sealedLike();
  renderWith(data);
  // A view the source cannot show opens Today.
  expect(await screen.findByRole('heading', { name: /^Today/ })).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Add a list or area' }));
  expect(screen.getAllByRole('menuitem').map((m) => m.textContent?.trim())).toEqual(['New list']);
  expect(screen.queryByRole('button', { name: 'Progress' })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: /^All tasks/ }));
  const tabs = await screen.findByRole('navigation', { name: 'All tasks views' });
  expect(within(tabs).getAllByRole('button').map((b) => b.textContent)).toEqual(['Open', 'Overdue', 'Someday', 'Completed']);
  expect(screen.queryByRole('button', { name: /Save view/ })).toBeNull();
  // The list's menu renames and never deletes; the form has no subtasks or habit.
  fireEvent.click(screen.getByRole('button', { name: /^Errands/ }));
  fireEvent.click(await screen.findByRole('button', { name: 'Errands options' }));
  expect(screen.getByRole('menuitem', { name: 'Rename list' })).toBeTruthy();
  expect(screen.queryByRole('menuitem', { name: 'Delete list' })).toBeNull();
  fireEvent.click(await screen.findByRole('button', { name: /Water plants/ }));
  const dialog = await screen.findByRole('dialog');
  expect(within(dialog).queryByText(/Subtasks/)).toBeNull();
  expect(within(dialog).queryByText(/Track as a habit/)).toBeNull();
  expect(data.listTasks).toHaveBeenCalled();
});

it('shows what arrives from others after the user\'s own', async () => {
  let tell!: (what: 'calendars' | 'items') => void;
  localStorage.setItem('kycalendar.tasksView', JSON.stringify({ kind: 'smart', id: 'all' }));
  const lists = [list], tasks = [task];
  const data: TasksData = { ...sealedLike(), listLists: vi.fn(async () => [...lists]), listTasks: vi.fn(async () => [...tasks]),
    SharedNote: () => <p>3 more</p>, onLate: (f) => { tell = f; return () => {}; } };
  renderWith(data);
  await screen.findByRole('button', { name: /Water plants/ });
  expect(screen.getByText('3 more')).toBeTruthy();
  lists.push({ ...list, id: 'l2', name: 'Garden', role: 'editor', shared_by: 'ann@example.test' });
  tell('calendars');
  await screen.findByRole('button', { name: /^Garden/ });
  tasks.push({ ...task, calendar_id: 'l2', uid: 'u2', title: 'Plant beans' });
  tell('items');
  await screen.findByRole('button', { name: /Plant beans/ });
  expect(data.listLists).toHaveBeenCalledTimes(2);
});

it('leaves a list and closes a task that are no longer shared, and says why', async () => {
  let tell!: (what: 'calendars' | 'items') => void;
  localStorage.setItem('kycalendar.tasksView', JSON.stringify({ kind: 'list', id: 'l2' }));
  const lists = [list, { ...list, id: 'l2', name: 'Garden', role: 'editor' as const, shared_by: 'ann@example.test' }], tasks = [task, { ...task, calendar_id: 'l2', uid: 'u2', title: 'Plant beans' }];
  const data: TasksData = { ...sealedLike(), listLists: vi.fn(async () => [...lists]),
    listTasks: vi.fn(async (f) => tasks.filter((t) => !f.lists?.length || f.lists.includes(t.calendar_id))), onLate: (f) => { tell = f; return () => {}; } };
  renderWith(data);
  fireEvent.click(await screen.findByRole('button', { name: /Plant beans/ }));
  await screen.findByRole('dialog');
  lists.pop();
  tasks.pop();
  tell('calendars');
  await screen.findByText('“Garden” is no longer shared with you.');
  expect(screen.queryByRole('dialog')).toBeNull();
  expect(screen.queryByText('Plant beans')).toBeNull();
  await waitFor(() => expect(JSON.parse(localStorage.getItem('kycalendar.tasksView')!)).toEqual({ kind: 'smart', id: 'today' }));
  fireEvent.click(screen.getByRole('button', { name: /^All tasks/ }));
  expect(screen.queryByText(/no longer shared/)).toBeNull();
});

it('completes and adds through the source', async () => {
  const data = sealedLike();
  renderWith(data);
  fireEvent.click(await screen.findByRole('button', { name: /^All tasks/ }));
  fireEvent.click(await screen.findByRole('checkbox', { name: 'Complete Water plants' }));
  await waitFor(() => expect(data.patchTask).toHaveBeenCalledWith(task, { status: 'COMPLETED' }));
  fireEvent.change(screen.getByLabelText('Quick add a task'), { target: { value: 'Buy milk' } });
  fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(data.createTask).toHaveBeenCalledWith('l1', expect.objectContaining({ title: 'Buy milk' })));
});

it('loads a task again when its form closes after a conflict', async () => {
  localStorage.setItem('kycalendar.tasksView', JSON.stringify({ kind: 'smart', id: 'all' }));
  const data = sealedLike();
  let current: Task = task;
  vi.mocked(data.listTasks).mockImplementation(async () => [current]);
  vi.mocked(data.patchTask).mockRejectedValueOnce(new Error('This task changed elsewhere.'));
  renderWith(data);
  fireEvent.click(await screen.findByRole('button', { name: /^Water plants/ }));
  fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'Mine' } });
  current = { ...task, etag: 'e2', title: 'Theirs' };
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  expect((await screen.findByRole('alert')).textContent).toContain('changed elsewhere');
  fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
  fireEvent.click(await screen.findByRole('button', { name: /^Theirs/ }));
  expect((screen.getByLabelText('Title') as HTMLInputElement).value).toBe('Theirs');
});

it('shows the view chosen last, even when a reload for the one before finishes after it', async () => {
  const done = { ...task, status: 'COMPLETED' as const };
  let current: Task = done;
  let release = () => {};
  const data = sealedLike();
  // The listing answers from the store as it is when asked.
  data.listTasks = vi.fn(async (f) => (f.status?.includes('completed') ? [current].filter((t) => t.status === 'COMPLETED') : [current].filter((t) => t.status !== 'COMPLETED')));
  data.patchTask = vi.fn(() => new Promise<void>((resolve) => { release = () => { current = task; resolve(); }; }));
  renderWith(data);
  fireEvent.click(await screen.findByRole('button', { name: /^All tasks/ }));
  fireEvent.click(await screen.findByRole('button', { name: 'Completed' }));
  // Reopen in Completed, and switch to Open before the save answers.
  fireEvent.click(await screen.findByRole('checkbox', { name: /Water plants/ }));
  fireEvent.click(screen.getByRole('button', { name: 'Open' }));
  await waitFor(() => expect(data.listTasks).toHaveBeenCalledWith(expect.not.objectContaining({ status: ['completed'] })));
  release();
  expect(await screen.findByRole('button', { name: /Water plants/ })).toBeTruthy();
  await new Promise((r) => setTimeout(r, 50));
  expect(screen.getByRole('button', { name: /Water plants/ })).toBeTruthy();
});

it('drops a listing that answers after a newer one', async () => {
  let current: Task = { ...task, status: 'COMPLETED' };
  let hold = false;
  const held: (() => void)[] = [];
  let release = () => {};
  const data = sealedLike();
  // Each listing answers the store as it was when asked; while held, it answers only later.
  data.listTasks = vi.fn((f) => {
    const answer = (f.status?.includes('completed') ? [current].filter((t) => t.status === 'COMPLETED') : [current].filter((t) => t.status !== 'COMPLETED'));
    return hold ? new Promise<Task[]>((resolve) => held.push(() => resolve(answer))) : Promise.resolve(answer);
  });
  data.patchTask = vi.fn(() => new Promise<void>((resolve) => { release = () => { current = task; resolve(); }; }));
  renderWith(data);
  fireEvent.click(await screen.findByRole('button', { name: /^All tasks/ }));
  fireEvent.click(await screen.findByRole('button', { name: 'Completed' }));
  fireEvent.click(await screen.findByRole('checkbox', { name: /Water plants/ }));
  hold = true;
  fireEvent.click(screen.getByRole('button', { name: 'Open' }));
  await waitFor(() => expect(held.length).toBeGreaterThan(0));
  hold = false;
  release();
  expect(await screen.findByRole('button', { name: /Water plants/ })).toBeTruthy();
  // The listing asked before the save now answers: it must not empty the list.
  while (held.length) {
    held.shift()!();
    await new Promise((r) => setTimeout(r, 0));
  }
  await new Promise((r) => setTimeout(r, 50));
  expect(screen.getByRole('button', { name: /Water plants/ })).toBeTruthy();
});
