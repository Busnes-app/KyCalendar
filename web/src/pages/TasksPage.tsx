import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import {
  CalendarClock, CalendarDays, CheckCircle2, ChevronDown, Inbox, Layers, ListTodo, Mail, Plus, Repeat, Search,
  SlidersHorizontal, Star, CornerDownLeft, BarChart3, Sun, Bookmark,
} from 'lucide-react';
import { MoreMenu } from '../components/MoreMenu';
import { EmptyState, Modal } from '../components/ui';
import { TaskDialog, estimateText } from '../components/TaskDialog';
import { TaskBoard } from '../components/TaskBoard';
import { FlaggedMailDialog } from '../components/FlaggedMailDialog';
import { GoalsView, HabitsView, InsightsView } from '../components/TaskInsights';
import { calendarColors } from '../calendarColors';
import { ApiError, type CalendarInfo } from '../calendarApi';
import { useTasksData } from '../tasksData';
import {
  type Area, type PriorityName, type SavedView, type Task, type TaskBody, type TaskFilter,
} from '../tasksApi';
import { dateOnly, parseQuick } from '../taskParse';
import { describe, dueLabel, priorityName } from '../taskRepeat';
import { useNarrow } from '../useNarrow';
import { useWithdrawn, withdrawnNote } from '../useWithdrawn';
import '../styles/calendar.css';
import '../styles/tasks.css';
import '../styles/tasks-day.css';
import { PlanView, TodayView, useDay, useModel } from './TaskDay';

export { TASKS_CHANGED } from '../components/CaptureBox';
import { TASKS_CHANGED } from '../components/CaptureBox';
import { names } from '../brand';

type Smart = 'today' | 'upcoming' | 'all' | 'overdue' | 'someday' | 'flagged' | 'completed' | 'habits' | 'goals' | 'insights';
export type TaskView = { kind: 'smart'; id: Smart } | { kind: 'list' | 'area' | 'view'; id: string };
// The sidebar keeps Inbox and these four rows; the other views are tabs on the page of the row they belong to.
const ALL: { id: Smart; label: string }[] = [
  { id: 'all', label: 'Open' }, { id: 'overdue', label: 'Overdue' }, { id: 'someday', label: 'Someday' },
  { id: 'flagged', label: 'Flagged from mail' }, { id: 'completed', label: 'Completed' },
];
// Review views: not task lists, so no quick add, tools or board.
const REVIEW: { id: Smart; label: string }[] = [{ id: 'habits', label: 'Habits' }, { id: 'goals', label: 'Goals' }, { id: 'insights', label: 'Insights' }];
const SMART: { id: Smart; label: string; icon: typeof Sun; tabs?: typeof ALL }[] = [
  { id: 'today', label: 'Today', icon: Sun },
  { id: 'upcoming', label: 'Upcoming', icon: CalendarDays },
  { id: 'all', label: 'All tasks', icon: CheckCircle2, tabs: ALL },
  { id: 'habits', label: 'Progress', icon: BarChart3, tabs: REVIEW },
];
const rowOf = (id: Smart) => SMART.find((s) => s.id === id || s.tabs?.some((t) => t.id === id))!;
const VIEW_KEY = 'kycalendar.tasksView';
const LAYOUT_KEY = 'kycalendar.tasksLayout'; // view key -> 'board', for views shown as a board
const SORTS = [{ v: 'smart', label: 'Smart (overdue, due, priority)' }, { v: 'due', label: 'Due date' }, { v: 'priority', label: 'Priority' }, { v: 'created', label: 'Newest' }, { v: 'title', label: 'Title' }] as const;

const isTasks = (c: CalendarInfo) => c.components.includes('VTODO');
// topLevel are the tasks whose parent is not among them: what a list and a board show as rows.
export const topLevel = (ts: Task[]) => {
  const here = new Set(ts.map((t) => `${t.calendar_id}/${t.uid}`));
  return ts.filter((t) => !t.parent || !here.has(`${t.calendar_id}/${t.parent}`));
};
const isOpen = (t: Task) => t.status !== 'COMPLETED' && t.status !== 'CANCELLED';
const dayOf = (v?: string) => (v ? (v.length === 10 ? v : dateOnly(new Date(v))) : '');

function savedView(): TaskView {
  try {
    const v = JSON.parse(localStorage.getItem(VIEW_KEY) ?? '');
    if (v && typeof v.id === 'string' && ['smart', 'list', 'area', 'view'].includes(v.kind)) return v;
  } catch { /* the default */ }
  return { kind: 'smart', id: 'today' };
}

// inView answers whether an open task belongs to a smart view, by the viewer's local day.
function inView(t: Task, id: Smart, today: string): boolean {
  const due = dayOf(t.due), start = dayOf(t.start);
  const in14 = dateOnly(new Date(Date.now() + 14 * 86400000));
  switch (id) {
    case 'today': return (!!due && due <= today) || start === today;
    case 'upcoming': return (!!due && due > today && due <= in14) || (!due && !!start && start > today && start <= in14);
    case 'overdue': return !!due && (t.due!.length === 10 ? due < today : new Date(t.due!) < new Date());
    case 'someday': return !due;
    default: return true;
  }
}

export function TasksPage({ sidebarSlot = null, drive = '' }: { sidebarSlot?: HTMLElement | null; drive?: string }) {
  const data = useTasksData();
  const isNarrow = useNarrow();
  const [calendars, setCalendars] = useState<CalendarInfo[]>([]);
  const [inboxId, setInboxId] = useState('');
  const [areas, setAreas] = useState<Area[]>([]);
  const [views, setViews] = useState<SavedView[]>([]);
  // A view this source cannot show (saved by the other build) opens Today instead.
  const [view, setView] = useState<TaskView>(() => {
    const v = savedView();
    const shows = v.kind === 'area' ? !!data.areas : v.kind === 'view' ? !!data.views
      : v.kind === 'smart' && REVIEW.some((r) => r.id === v.id) ? data.review : v.id !== 'flagged' || data.flagged;
    return shows ? v : { kind: 'smart', id: 'today' };
  });
  const [open, setOpen] = useState<Task[]>([]); // every open task, for counts and smart views
  const [shown, setShown] = useState<Task[] | null>(null); // a server-filtered result, when filtering
  const [q, setQ] = useState('');
  const [filter, setFilter] = useState<TaskFilter>({});
  const [filtersOpen, setFiltersOpen] = useState(false);
  const [sort, setSort] = useState<TaskFilter['sort']>('smart');
  const [selected, setSelected] = useState(0);
  const [dialog, setDialog] = useState<{ task: Task | null; initial?: TaskBody } | null>(null);
  const [error, setError] = useState('');
  // Why a task or list on the screen closed by itself, until another view or task opens.
  const [notice, setNotice] = useState('');
  const [picker, setPicker] = useState(false);
  const [managing, setManaging] = useState(false);
  const [naming, setNaming] = useState<'list' | 'view' | null>(null);
  const [keysOpen, setKeysOpen] = useState(false);
  const [newGoal, setNewGoal] = useState(false);
  const [planning, setPlanning] = useState(false);
  const [boards, setBoards] = useState<Record<string, boolean>>(() => { try { return JSON.parse(localStorage.getItem(LAYOUT_KEY) ?? '{}') ?? {}; } catch { return {}; } });
  const viewKey = `${view.kind}:${view.id}`;
  const board = !!boards[viewKey] && !(view.kind === 'smart' && view.id === 'today');
  const [dayKey, setDayKey] = useState(0);
  const [prefsOpen, setPrefsOpen] = useState(false);
  const search = useRef<HTMLInputElement>(null);
  const listEl = useRef<HTMLUListElement>(null);

  const lists = useMemo(() => calendars.filter(isTasks), [calendars]);
  const colors = useMemo(() => calendarColors(calendars), [calendars]);
  const listName = (id: string) => (id === inboxId ? 'Inbox' : lists.find((c) => c.id === id)?.name ?? '');

  const loadMeta = useCallback(async () => {
    try {
      const [cals, box, as, vs] = await Promise.all([data.listLists(), data.inbox?.() ?? '', data.areas?.list() ?? [], data.views?.list() ?? []]);
      setCalendars(!box || cals.some((c) => c.id === box) ? cals : await data.listLists());
      setInboxId(box);
      setAreas(as);
      setViews(vs);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Tasks could not be loaded.');
    }
  }, [data]);

  // The server filter this view and the filter bar ask for; null when the open list answers it.
  const serverFilter = useMemo((): TaskFilter | null => {
    const base: TaskFilter = { ...filter, q: q.trim() || undefined, sort, ...(board && !filter.status?.length ? { status: ['needs-action', 'in-process', 'completed'] } : {}) };
    if (view.kind === 'view') {
      const v = views.find((x) => x.id === view.id);
      return v ? { ...v.query, ...base, q: base.q ?? v.query.q } : base;
    }
    if (view.kind === 'smart' && view.id === 'completed') return { ...base, status: ['completed'], sort: sort === 'smart' ? undefined : sort };
    if (view.kind === 'smart' && view.id === 'flagged') return { ...base, source: 'kypost' };
    if (view.kind === 'area') return { ...base, area: view.id };
    if (view.kind === 'list') return { ...base, lists: [view.id] };
    const active = board || base.q || filter.tags?.length || filter.priority?.length || filter.due_from || filter.due_to || filter.status?.length || filter.lists?.length || sort !== 'smart';
    return active ? base : null;
  }, [view, views, filter, q, sort, board]);

  // Every load reads the current view's filter and only the newest one lands: a load started
  // for the view before (a completion's reload, say) never replaces the list of the one shown.
  const filterRef = useRef(serverFilter);
  filterRef.current = serverFilter;
  const loads = useRef(0);
  const load = useCallback(async () => {
    const n = ++loads.current;
    setError('');
    try {
      const all = await data.listTasks({});
      const filter = filterRef.current;
      const some = filter ? await data.listTasks(filter) : null;
      if (n !== loads.current) return;
      setOpen(all);
      setShown(some);
      setDayKey((k) => k + 1);
    } catch (e) {
      if (n !== loads.current) return;
      setError(e instanceof ApiError && e.code === 'rate_limited' ? 'Too many searches; wait a minute.' : e instanceof Error ? e.message : 'Tasks could not be loaded.');
    }
  }, [data]);

  // Load again on every close: after a conflict the list still has the version that was refused.
  const closeDialog = () => { setDialog(null); void load(); };

  useEffect(() => { void loadMeta(); }, [loadMeta]);
  useEffect(() => {
    const t = setTimeout(() => void load(), q ? 300 : 0);
    return () => clearTimeout(t);
  }, [load, q, serverFilter]);
  useEffect(() => {
    const changed = () => { void load(); void loadMeta(); };
    window.addEventListener(TASKS_CHANGED, changed);
    return () => window.removeEventListener(TASKS_CHANGED, changed);
  }, [load, loadMeta]);
  useEffect(() => data.onLate?.((what) => { if (what === 'calendars') void loadMeta(); void load(); }), [data, load, loadMeta]);
  useEffect(() => { localStorage.setItem(VIEW_KEY, JSON.stringify(view)); setSelected(0); }, [view]);
  useWithdrawn(calendars, (gone) => {
    const task = gone.find((c) => c.id === dialog?.task?.calendar_id);
    const list = gone.find((c) => view.kind === 'list' && c.id === view.id);
    if (task) setDialog(null);
    if (list) go({ kind: 'smart', id: 'today' });
    if (task || list) setNotice(withdrawnNote((task ?? list)!));
  });
  useEffect(() => { if (dialog) setNotice(''); }, [dialog]);
  // The chosen view's row stays in sight in the sidebar, without moving it when it already fits.
  useEffect(() => { document.querySelector('.tk-sidebar .tk-nav[aria-current="page"]')?.scrollIntoView({ block: 'nearest' }); }, [view]);

  const isToday = view.kind === 'smart' && view.id === 'today' && !serverFilter;
  const review = view.kind === 'smart' && REVIEW.some((r) => r.id === view.id) ? view.id : '';
  const day = useDay(dayKey);
  const model = useModel(isToday ? day.data : null, day.now);
  const today = dateOnly(new Date());
  const rows = useMemo(() => {
    const base = shown ?? open;
    return view.kind === 'smart' && !['all', 'completed', 'flagged', 'habits', 'goals', 'insights'].includes(view.id) ? base.filter((t) => inView(t, view.id as Smart, today)) : base;
  }, [shown, open, view, today]);
  // Subtasks list under their parent when it is shown; the rest are top level.
  const ordered = useMemo(() => {
    const key = (t: Task) => `${t.calendar_id}/${t.uid}`;
    const byParent = new Map<string, Task[]>();
    const here = new Set(rows.map(key));
    for (const t of rows) {
      const p = t.parent ? `${t.calendar_id}/${t.parent}` : '';
      if (p && here.has(p)) byParent.set(p, [...(byParent.get(p) ?? []), t]);
    }
    const out: { task: Task; depth: number }[] = [];
    const walk = (t: Task, depth: number) => {
      out.push({ task: t, depth });
      if (depth < 2) for (const c of byParent.get(key(t)) ?? []) walk(c, depth + 1);
    };
    for (const t of rows) if (!(t.parent && here.has(`${t.calendar_id}/${t.parent}`))) walk(t, 0);
    return out;
  }, [rows]);

  const groups = useMemo(() => {
    if (!(view.kind === 'smart' && view.id === 'upcoming')) return [{ label: '', items: ordered }];
    const m = new Map<string, typeof ordered>();
    for (const r of ordered) {
      const d = dayOf(r.task.due ?? r.task.start);
      m.set(d, [...(m.get(d) ?? []), r]);
    }
    return [...m.entries()].sort(([a], [b]) => a.localeCompare(b)).map(([d, items]) => ({
      label: new Date(`${d}T12:00`).toLocaleDateString(undefined, { weekday: 'long', day: 'numeric', month: 'long' }), items,
    }));
  }, [ordered, view]);
  const flat = groups.flatMap((g) => g.items);

  const row = view.kind === 'smart' ? rowOf(view.id) : undefined;
  const smart = SMART.filter((s) => s.id !== 'habits' || data.review);
  const title = row ? row.label
    : view.kind === 'list' ? listName(view.id) : view.kind === 'area' ? areas.find((a) => a.id === view.id)?.name ?? 'Area'
      : views.find((v) => v.id === view.id)?.name ?? 'View';
  const writable = lists.filter((c) => c.role !== 'reader' && !c.subscription);
  const targetList = view.kind === 'list' && writable.some((c) => c.id === view.id) ? view.id : inboxId || writable.find((c) => c.shared_by === undefined)?.id || '';
  const currentList = view.kind === 'list' ? lists.find((c) => c.id === view.id) : undefined;

  async function toggle(t: Task) {
    try {
      await data.patchTask(t, { status: t.status === 'COMPLETED' ? 'NEEDS-ACTION' : 'COMPLETED' });
      await load();
    } catch (e) {
      setError(e instanceof Error ? e.message : 'The task could not be saved.');
    }
  }

  // Keyboard: n new, x complete, e edit, / search, j and k move. Each has a visible control.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const el = e.target as HTMLElement;
      if (e.metaKey || e.ctrlKey || e.altKey || el.closest('input, textarea, select, dialog, [contenteditable]')) return;
      const cur = flat[selected]?.task;
      if (e.key === '?') { e.preventDefault(); setKeysOpen(true); }
      else if (e.key === '/') { e.preventDefault(); search.current?.focus(); }
      else if (e.key === 'j' || e.key === 'k') {
        e.preventDefault();
        const next = Math.max(0, Math.min(flat.length - 1, selected + (e.key === 'j' ? 1 : -1)));
        setSelected(next);
        listEl.current?.querySelectorAll<HTMLElement>('.tk-open')[next]?.focus();
      } else if (e.key === 'x' && cur?.editable) { e.preventDefault(); void toggle(cur); }
      else if (e.key === 'e' && cur) { e.preventDefault(); setDialog({ task: cur }); }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  });

  const counts = useMemo(() => {
    // One count rule everywhere: open top-level tasks, as the page head and the board count.
    const c: Record<string, number> = {};
    const top = topLevel(open);
    for (const s of ['today', 'overdue'] as Smart[]) c[s] = top.filter((t) => inView(t, s, today)).length;
    for (const t of top) c[t.calendar_id] = (c[t.calendar_id] ?? 0) + 1;
    for (const t of top) if (inView(t, 'overdue', today)) c[`overdue:${t.calendar_id}`] = (c[`overdue:${t.calendar_id}`] ?? 0) + 1;
    c.flagged = top.filter((t) => t.source === 'kypost').length;
    return c;
  }, [open, today]);
  // The chosen tab is centred in its row, which scrolls sideways on phones.
  useEffect(() => {
    const t = document.querySelector<HTMLElement>('.tk-tabs [aria-current="page"]');
    const n = t?.parentElement;
    if (t && n) n.scrollLeft += t.getBoundingClientRect().left - n.getBoundingClientRect().left - (n.clientWidth - t.offsetWidth) / 2;
  }, [view, counts]); // counts widen the tabs once they load
  const named = lists.map((c) => (c.id === inboxId ? { ...c, name: 'Inbox' } : c));

  const go = (v: TaskView) => { setView(v); setNotice(''); setQ(''); setFilter({}); setPicker(false); setPlanning(false); };
  const navItem = (v: TaskView, label: string, Icon: typeof Sun, count?: number, extra?: string) => {
    const current = v.kind === view.kind && (v.id === view.id || (v.kind === 'smart' && row?.id === v.id));
    return (
      <li key={`${v.kind}:${v.id}`}>
        <button type="button" className="ky-nav-item tk-nav" aria-current={current ? 'page' : undefined} onClick={() => go(v)}>
          <Icon aria-hidden="true" />
          <span>{label}</span>
          {extra && <span className="tk-nav-note">{extra}</span>}
          {!!count && <span className="tk-count" aria-label={`${count} open`}>{count}</span>}
        </button>
      </li>
    );
  };
  // A group's list, or one another person shares.
  const isShared = (c: CalendarInfo) => c.kind === 'group' || c.shared_by !== undefined;
  const personal = lists.filter((c) => !isShared(c) && c.id !== inboxId);
  const inArea = new Set(areas.flatMap((a) => a.lists));
  const sidebarBody = (
    <nav className="kc-sidebar tk-sidebar" aria-label="Task lists">
      <div className="kc-sidebar-head">
        <h2>Tasks</h2>
        {(data.createList || data.areas || data.flagged) && <MoreMenu label="Add a list or area" icon={Plus}>
          {(close) => (
            <>
              {data.createList && <button type="button" role="menuitem" className="app-menu-item" onClick={() => { close(); setNaming('list'); }}><ListTodo size={16} aria-hidden="true" /> New list</button>}
              {data.areas && <button type="button" role="menuitem" className="app-menu-item" onClick={() => { close(); setManaging(true); }}><Layers size={16} aria-hidden="true" /> Areas…</button>}
              {data.flagged && <button type="button" role="menuitem" className="app-menu-item" onClick={() => { close(); setPrefsOpen(true); }}><Mail size={16} aria-hidden="true" /> Flagged from mail…</button>}
            </>
          )}
        </MoreMenu>}
      </div>
      <ul className="tk-navlist">
        {inboxId && navItem({ kind: 'list', id: inboxId }, 'Inbox', Inbox, counts[inboxId])}
        {smart.map((s) => navItem({ kind: 'smart', id: s.id }, s.label, s.icon, s.id === 'today' ? counts.today : undefined))}
      </ul>
      {areas.map((a) => (
        <div key={a.id} className="tk-group">
          <h3><button type="button" className="tk-group-link" aria-current={view.kind === 'area' && view.id === a.id ? 'page' : undefined} onClick={() => go({ kind: 'area', id: a.id })}>{a.name}</button></h3>
          <ul className="tk-navlist">{a.lists.map((id) => lists.find((c) => c.id === id)).filter((c): c is CalendarInfo => !!c && c.id !== inboxId).map((c) => navItem({ kind: 'list', id: c.id }, c.name, ListTodo, counts[c.id], c.kind === 'group' ? 'Shared' : undefined))}</ul>
        </div>
      ))}
      {personal.some((c) => !inArea.has(c.id)) && (
        <div className="tk-group">
          <h3>Lists</h3>
          <ul className="tk-navlist">{personal.filter((c) => !inArea.has(c.id)).map((c) => navItem({ kind: 'list', id: c.id }, c.name, ListTodo, counts[c.id]))}</ul>
        </div>
      )}
      {lists.some((c) => isShared(c) && !inArea.has(c.id)) && (
        <div className="tk-group">
          <h3>Shared</h3>
          <ul className="tk-navlist">{lists.filter((c) => isShared(c) && !inArea.has(c.id)).map((c) => navItem({ kind: 'list', id: c.id }, c.name, ListTodo, counts[c.id], c.role === 'reader' ? 'Read-only' : undefined))}</ul>
        </div>
      )}
      {data.SharedNote && <data.SharedNote />}
      {views.length > 0 && (
        <div className="tk-group">
          <h3>Saved views</h3>
          <ul className="tk-navlist">{views.map((v) => navItem({ kind: 'view', id: v.id }, v.name, Bookmark))}</ul>
        </div>
      )}
    </nav>
  );
  const sidebar = (
    <details className="kc-picker" open={!isNarrow || picker}>
      <summary onClick={(e) => { e.preventDefault(); setPicker(!picker); }}>Lists <ChevronDown size={16} aria-hidden="true" /></summary>
      <div className="kc-picker-panel">{sidebarBody}</div>
    </details>
  );

  // Quick add: what the field parses into, previewed before saving.
  const [text, setText] = useState('');
  const parsed = useMemo(() => parseQuick(text, writable.map((c) => ({ id: c.id, name: c.id === inboxId ? 'Inbox' : c.name }))), [text, writable, inboxId]);
  async function quickAdd(e: React.FormEvent) {
    e.preventDefault();
    if (!text.trim() || !targetList) return;
    const due = parsed.due ?? (view.kind === 'smart' && view.id === 'today' ? today : undefined);
    try {
      await data.createTask(parsed.list?.id ?? targetList, { title: parsed.title, due, priority: parsed.priority, tags: parsed.tags.length ? parsed.tags : undefined, rrule: parsed.rrule });
      setText('');
      await load();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'The task could not be added.');
    }
  }

  const filtering = !!(q || filter.tags?.length || filter.priority?.length || filter.due_from || filter.due_to || filter.status?.length || filter.lists?.length);
  const subtasksOf = (t: Task) => open.concat(shown ?? []).filter((s, i, all) => s.parent === t.uid && s.calendar_id === t.calendar_id && all.findIndex((x) => x.uid === s.uid && x.calendar_id === s.calendar_id) === i);

  return (
    <section className="tk-layout" aria-labelledby="tk-title">
      <header className="tk-head">
        <div>
          <h1 id="tk-title" className="ky-page-title">{isToday && planning ? `Plan ${new Date().toLocaleDateString(undefined, { weekday: 'long', day: 'numeric', month: 'long' })}` : title}
            {isToday && !planning && <span className="tk-date"> {new Date().toLocaleDateString(undefined, { weekday: 'long', day: 'numeric', month: 'long' })}</span>}</h1>
          {!isToday && !review && (
            <p className="tk-meta">
              {(() => { const n = topLevel(board ? shown ?? [] : rows).filter((t) => view.kind === 'smart' && view.id === 'completed' ? true : isOpen(t)).length; const word = view.kind === 'smart' && view.id === 'completed' ? 'done' : 'open'; return `${n} ${word} task${n === 1 ? '' : 's'}`; })()}
              {currentList && isShared(currentList) && ` · shared list${currentList.role === 'reader' ? ', read-only' : ''}`}
            </p>
          )}
        </div>
        <div className="tk-head-actions">
          {((view.kind === 'view' && data.views) || (currentList && currentList.kind === 'personal' && currentList.id !== inboxId && currentList.role === 'owner' && (data.renameList || data.deleteList))) && (
            <MoreMenu label={`${title} options`}>
              {(close) => view.kind === 'view' ? (
                <button type="button" role="menuitem" className="app-menu-item" onClick={() => { close(); if (window.confirm(`Delete the view “${title}”?`)) void data.views!.remove(view.id).then(() => { go({ kind: 'smart', id: 'today' }); void loadMeta(); }); }}>Delete view</button>
              ) : (
                <>
                  {data.renameList && <button type="button" role="menuitem" className="app-menu-item" onClick={() => { close(); const n = window.prompt('Rename list', title); if (n?.trim()) void data.renameList!(currentList!.id, n.trim()).then(loadMeta, (e) => setError(e instanceof Error ? e.message : 'The list could not be renamed.')); }}>Rename list</button>}
                  {data.deleteList && <button type="button" role="menuitem" className="app-menu-item" onClick={() => { close(); if (window.confirm(`Delete ${title} and every task in it?`)) void data.deleteList!(currentList!.id).then(() => { go({ kind: 'smart', id: 'today' }); void loadMeta(); }); }}>Delete list</button>}
                </>
              )}
            </MoreMenu>
          )}
        </div>
      </header>
      {row?.tabs && (<div className="tk-tabrow">
        <nav className="ky-settings-tabs tk-tabs" aria-label={`${row.label} views`}>
          {row.tabs.filter((t) => t.id !== 'flagged' || data.flagged).map((t) => (
            <button key={t.id} type="button" className="ky-nav-item" aria-current={view.kind === 'smart' && view.id === t.id ? 'page' : undefined} onClick={() => go({ kind: 'smart', id: t.id })}>
              {t.label}{t.id === 'overdue' && !!counts.overdue && <span className="tk-count" aria-label={`${counts.overdue} overdue`}>{counts.overdue}</span>}
              {t.id === 'flagged' && !!counts.flagged && <span className="tk-count" aria-label={`${counts.flagged} open`}>{counts.flagged}</span>}
            </button>
          ))}
        </nav>
        {review === 'goals' && <button type="button" className="btn-secondary btn-sm tk-new-goal" aria-label="New goal" title="New goal" onClick={() => setNewGoal(true)}><Plus size={14} aria-hidden="true" /> <span>New goal</span></button>}
      </div>)}

      {!(isToday && planning) && !review && !(view.kind === 'smart' && (view.id === 'flagged' || view.id === 'completed')) && <form className="tk-quick" onSubmit={quickAdd}>
        <Plus aria-hidden="true" />
        <input id="tk-quick" aria-label="Quick add a task" aria-describedby="tk-quick-preview" placeholder={isNarrow ? 'Add a task' : 'Add a task: “Call Ana tomorrow 3pm !high #home”'}
          value={text} maxLength={1000} onChange={(e) => setText(e.target.value)} disabled={!targetList} />
        <button type="submit" className="btn-ghost kc-icon tk-quick-go" aria-label="Add task" title="Add (Enter)" disabled={!text.trim() || !targetList}><CornerDownLeft size={16} aria-hidden="true" /></button>
        <div id="tk-quick-preview" className="tk-chips" aria-live="polite">
          {text.trim() && (
            <>
              {[...parsed.chips, ...(parsed.list ? [] : [`In ${listName(targetList)}`])].join(' · ')}
            </>
          )}
        </div>
      </form>}

      {!(view.kind === 'smart' && view.id === 'today') && !review && <div className="tk-tools">
        <label className="tk-search">
          <Search aria-hidden="true" />
          <input ref={search} type="search" aria-label="Search tasks" placeholder="Search title, notes and tags" value={q} maxLength={200} onChange={(e) => setQ(e.target.value)} />
        </label>
        <button type="button" className="btn-secondary btn-sm" aria-expanded={filtersOpen} aria-controls="tk-filters" onClick={() => setFiltersOpen(!filtersOpen)}>
          <SlidersHorizontal size={14} aria-hidden="true" /> Filters{(Object.values(filter).some((v) => (Array.isArray(v) ? v.length : v)) || sort !== 'smart') ? ' (on)' : ''}
        </button>
        <fieldset className="tk-segmented tk-layout-switch">
          <legend className="sr-only">Layout</legend>
          {([['list', 'List'], ['board', 'Board']] as const).map(([v, label]) => (
            <label key={v} data-checked={(v === 'board') === board || undefined}>
              <input type="radio" name="tk-layout" checked={(v === 'board') === board}
                onChange={() => { const next = { ...boards, [viewKey]: v === 'board' }; setBoards(next); localStorage.setItem(LAYOUT_KEY, JSON.stringify(next)); }} />
              {label}
            </label>
          ))}
        </fieldset>
        {filtering && view.kind !== 'view' && data.views && <button type="button" className="btn-ghost btn-sm" onClick={() => setNaming('view')}><Star size={14} aria-hidden="true" /> Save view</button>}
      </div>}
      {filtersOpen && (
        <div id="tk-filters" className="tk-filters" role="group" aria-label="Filters">
          <label>Sort
            <select value={sort} onChange={(e) => setSort(e.target.value as TaskFilter['sort'])}>
              {SORTS.map((s) => <option key={s.v} value={s.v}>{s.label}</option>)}
            </select>
          </label>
          <label>Priority
            <select value={filter.priority?.[0] ?? ''} onChange={(e) => setFilter({ ...filter, priority: e.target.value ? [e.target.value as PriorityName] : undefined })}>
              <option value="">Any</option><option value="high">High</option><option value="medium">Medium</option><option value="low">Low</option><option value="none">None</option>
            </select>
          </label>
          <label>Tag<input value={filter.tags?.[0] ?? ''} maxLength={64} onChange={(e) => setFilter({ ...filter, tags: e.target.value.trim() ? [e.target.value.trim()] : undefined })} /></label>
          {view.kind === 'smart' && (
            <label>List
              <select value={filter.lists?.[0] ?? ''} onChange={(e) => setFilter({ ...filter, lists: e.target.value ? [e.target.value] : undefined })}>
                <option value="">All lists</option>
                {lists.map((c) => <option key={c.id} value={c.id}>{listName(c.id)}</option>)}
              </select>
            </label>
          )}
          <label>Due from<input type="date" value={filter.due_from ?? ''} onChange={(e) => setFilter({ ...filter, due_from: e.target.value || undefined })} /></label>
          <label>Due to<input type="date" value={filter.due_to ?? ''} onChange={(e) => setFilter({ ...filter, due_to: e.target.value || undefined })} /></label>
          <label>Status
            <select value={filter.status?.[0] ?? ''} onChange={(e) => setFilter({ ...filter, status: e.target.value ? [e.target.value as 'needs-action'] : undefined })}>
              <option value="">Open</option><option value="needs-action">Not started</option><option value="in-process">In progress</option><option value="completed">Done</option><option value="cancelled">Cancelled</option>
            </select>
          </label>
          <button type="button" className="btn-ghost btn-sm" onClick={() => { setFilter({}); setSort('smart'); }}>Clear</button>
        </div>
      )}

      {error && <p role="alert">{error}</p>}
      {notice && <p role="alert">{notice}</p>}
      {isToday && day.error && <p role="alert">{day.error}</p>}
      {isToday && model && day.data && (planning
        ? <PlanView m={model} now={day.now} listName={listName} isNarrow={isNarrow} onOpen={(t) => setDialog({ task: t })} onDone={() => setPlanning(false)} reload={() => void load()} />
        : <TodayView m={model} now={day.now} listName={listName} onOpen={(t) => setDialog({ task: t })} onPlan={() => setPlanning(true)} reload={() => void load()} />)}
      {review === 'insights' && <InsightsView lists={named} colors={colors} open={(id) => counts[id] ?? 0} overdue={(id) => counts[`overdue:${id}`] ?? 0} />}
      {review === 'goals' && <GoalsView lists={named} colors={colors} areas={areas} open={(id) => counts[id] ?? 0} creating={newGoal} onCreated={() => setNewGoal(false)} />}
      {review === 'habits' && <HabitsView tasks={open} colors={colors} onOpen={(t) => setDialog({ task: t })} />}
      {!isToday && !review && flat.length === 0 && !error && (
        <EmptyState title={q ? 'No tasks match' : view.kind === 'smart' && view.id === 'completed' ? 'Nothing completed yet' : view.kind === 'smart' && view.id === 'flagged' ? 'No flagged mail' : 'Nothing here'}>
          {q ? 'Try fewer words or another view.' : view.kind === 'smart' && view.id === 'flagged' ? `Tasks you flag in ${names.mail} appear here.` : view.kind === 'smart' && view.id === 'completed' ? 'Tasks you complete appear here.' : 'Add one above, or press n anywhere.'}
        </EmptyState>
      )}
      {board && !review && <TaskBoard tasks={topLevel(shown ?? [])} listName={view.kind === 'list' ? () => '' : listName} onOpen={(t) => setDialog({ task: t })} onMove={(t, st) => void data.patchTask(t, { status: st }).then(() => load(), (e) => setError(e instanceof Error ? e.message : 'The task could not be saved.'))} />}
      {!isToday && !board && !review && flat.length > 0 && <ul className="tk-list" ref={listEl} aria-label={`${title} tasks`}>
        {groups.map((g) => (
          <li key={g.label || 'all'} className="tk-day">
            {g.label && <h2 className="tk-day-head">{g.label}</h2>}
            <ul>
              {g.items.map(({ task: t, depth }) => {
                const i = flat.findIndex((r) => r.task === t);
                const due = dueLabel(t.due);
                const prio = priorityName(t.priority);
                const late = due?.overdue && t.status !== 'COMPLETED';
                const repeat = describe(t.rrule, t.due ? new Date(t.due.length === 10 ? `${t.due}T12:00` : t.due) : new Date());
                return (
                  <li key={`${t.calendar_id}/${t.uid}`} className="tk-row" data-priority={prio.toLowerCase() || undefined} data-depth={depth || undefined}
                    data-done={t.status === 'COMPLETED' || undefined} aria-selected={i === selected}>
                    <input type="checkbox" className="tk-check" checked={t.status === 'COMPLETED'} disabled={!t.editable}
                      aria-label={`${t.status === 'COMPLETED' ? 'Reopen' : 'Complete'} ${t.title}`} onChange={() => void toggle(t)} />
                    <button type="button" className="tk-open" onClick={() => { setSelected(i); setDialog({ task: t }); }} onFocus={() => setSelected(i)}>
                      <span className="tk-title">{t.title}</span>
                      <span className="tk-row-meta">
                        {due && !g.label && <span className={late ? 'tk-due tk-late' : due.today ? 'tk-due tk-today' : 'tk-due'}><CalendarClock size={13} aria-hidden="true" />{late && 'Overdue · '}{due.text}</span>}
                        {prio === 'High' && <span className="tk-prio">High</span>}
                        {t.status === 'IN-PROCESS' && <span className="tk-state">In progress</span>}
                        {!!t.subtasks && (
                          <span className="tk-subs">{t.subtasks_done ?? 0} of {t.subtasks} done
                          </span>
                        )}
                        {repeat && <span className="tk-repeat" title={repeat}><Repeat size={13} aria-label={repeat} /></span>}
                        {!!t.estimate_min && <span className="tk-est">{estimateText(t.estimate_min)}</span>}
                        {t.source === 'kypost' && <span className="tk-mail"><Mail size={13} aria-hidden="true" /> From mail</span>}
                        {view.kind !== 'list' && <span className="tk-list-name">{listName(t.calendar_id)}</span>}
                        {t.tags?.map((tag) => <span key={tag} className="tk-tag">#{tag}</span>)}
                      </span>
                    </button>
                  </li>
                );
              })}
            </ul>
          </li>
        ))}
      </ul>}
      {keysOpen && (
        <Modal title="Keyboard shortcuts" onClose={() => setKeysOpen(false)}>
          <dl className="tk-keys">
            <dt><kbd>n</kbd></dt><dd>Add a task, Inbox item or list</dd>
            <dt><kbd>x</kbd></dt><dd>Complete the selected task</dd>
            <dt><kbd>e</kbd></dt><dd>Open the selected task</dd>
            <dt><kbd>/</kbd></dt><dd>Search</dd>
            <dt><kbd>j</kbd> <kbd>k</kbd></dt><dd>Move down and up the list</dd>
            <dt><kbd>?</kbd></dt><dd>This list</dd>
          </dl>
          <div className="modal-actions"><button type="button" onClick={() => setKeysOpen(false)}>Done</button></div>
        </Modal>
      )}

      {dialog && (
        <TaskDialog key={dialog.task ? dialog.task.etag : 'new'} task={dialog.task} lists={lists.map((c) => (c.id === inboxId ? { ...c, name: 'Inbox' } : c))} defaultList={targetList} color={dialog.task ? colors.get(dialog.task.calendar_id) : undefined}
          subtasks={dialog.task ? subtasksOf(dialog.task) : []} drive={drive} initial={dialog.initial}
          onClose={closeDialog} onChanged={() => void load()} />
      )}
      {naming && (
        <NameDialog title={naming === 'list' ? 'New list' : 'Save view'} label={naming === 'list' ? 'List name' : 'View name'} onClose={() => setNaming(null)}
          onSave={async (name) => {
            if (naming === 'list') {
              const c = await data.createList!(name);
              await loadMeta();
              go({ kind: 'list', id: c.id });
            } else {
              const v = await data.views!.create(name, { ...filter, q: q.trim() || undefined, sort, lists: view.kind === 'list' ? [view.id] : filter.lists, area: view.kind === 'area' ? view.id : undefined });
              await loadMeta();
              go({ kind: 'view', id: v.id });
            }
          }} />
      )}
      {prefsOpen && <FlaggedMailDialog onClose={() => setPrefsOpen(false)} />}
      {managing && <AreasDialog areas={areas} lists={lists.filter((c) => c.id !== inboxId)} onClose={() => setManaging(false)} onSaved={(a) => { setAreas(a); setManaging(false); }} />}
      {sidebarSlot && createPortal(sidebar, sidebarSlot)}
    </section>
  );
}

function NameDialog({ title, label, onSave, onClose }: { title: string; label: string; onSave: (name: string) => Promise<void>; onClose: () => void }) {
  const [name, setName] = useState('');
  const [error, setError] = useState('');
  return (
    <Modal title={title} onClose={onClose}>
      <form className="kc-form" onSubmit={(e) => { e.preventDefault(); void onSave(name.trim()).then(onClose, (err) => setError(err instanceof Error ? err.message : 'Could not save')); }}>
        <label htmlFor="tk-name">{label}</label>
        <input id="tk-name" value={name} maxLength={100} required autoFocus onChange={(e) => setName(e.target.value)} />
        {error && <p role="alert">{error}</p>}
        <div className="modal-actions">
          <button type="button" className="btn-secondary" onClick={onClose}>Cancel</button>
          <button type="submit" disabled={!name.trim()}>Save</button>
        </div>
      </form>
    </Modal>
  );
}

// AreasDialog groups lists into areas (KyCalendar-only; apps see plain lists).
function AreasDialog({ areas, lists, onSaved, onClose }: { areas: Area[]; lists: CalendarInfo[]; onSaved: (a: Area[]) => void; onClose: () => void }) {
  const data = useTasksData();
  const [draft, setDraft] = useState<Area[]>(areas);
  const [name, setName] = useState('');
  const [error, setError] = useState('');
  const areaOf = (id: string) => draft.find((a) => a.lists.includes(id))?.id ?? '';
  const assign = (list: string, area: string) => setDraft(draft.map((a) => ({ ...a, lists: a.id === area ? [...a.lists.filter((x) => x !== list), list] : a.lists.filter((x) => x !== list) })));
  return (
    <Modal title="Areas" description={`Areas group your lists, such as Work, Personal, Health or Learning. Only ${names.calendar} shows them.`} onClose={onClose}>
      <form className="kc-form" onSubmit={(e) => { e.preventDefault(); void data.areas!.save(draft).then(onSaved, (err) => setError(err instanceof Error ? err.message : 'Could not save')); }}>
        <ul className="tk-areas">
          {draft.map((a) => (
            <li key={a.id} className="tk-line">
              <input aria-label="Area name" value={a.name} maxLength={100} onChange={(e) => setDraft(draft.map((x) => (x.id === a.id ? { ...x, name: e.target.value } : x)))} />
              <button type="button" className="btn-ghost btn-sm" onClick={() => setDraft(draft.filter((x) => x.id !== a.id))}>Remove</button>
            </li>
          ))}
        </ul>
        <div className="tk-line">
          <input aria-label="New area" placeholder="New area" value={name} maxLength={100} onChange={(e) => setName(e.target.value)} />
          <button type="button" className="btn-secondary btn-sm" disabled={!name.trim() || draft.length >= 20}
            onClick={() => { setDraft([...draft, { id: `area_${Math.random().toString(36).slice(2, 10)}`, name: name.trim(), lists: [] }]); setName(''); }}>Add</button>
        </div>
        {draft.length > 0 && lists.length > 0 && (
          <fieldset className="tk-assign">
            <legend>Lists</legend>
            {lists.map((c) => (
              <label key={c.id} className="tk-line">
                <span>{c.name}</span>
                <select value={areaOf(c.id)} onChange={(e) => assign(c.id, e.target.value)}>
                  <option value="">No area</option>
                  {draft.map((a) => <option key={a.id} value={a.id}>{a.name || 'Untitled'}</option>)}
                </select>
              </label>
            ))}
          </fieldset>
        )}
        {error && <p role="alert">{error}</p>}
        <div className="modal-actions">
          <button type="button" className="btn-secondary" onClick={onClose}>Cancel</button>
          <button type="submit">Save</button>
        </div>
      </form>
    </Modal>
  );
}
