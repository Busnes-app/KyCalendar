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
