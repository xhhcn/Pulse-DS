/**
 * Public dashboard controller: auth gate, SSE stream, list reconciliation,
 * the summary, filter, view menu and sortable headings, and the detail
 * dialog.
 */
import { applyI18n, getLang, t, tn } from '../core/i18n';
import { copyText, debounce, esc, flashCopied, sepsText } from '../core/dom';
import { HttpError, SSEClient, adminToken, apiBase, errorText, getJSON, navbarConfig, redirectToLogin, shareToken } from '../core/api';
import { icon } from '../core/icons';
import { menuButton } from '../core/menu';
import { beat } from '../core/nav';
import { OPTIONAL_COLS, type OptionalCol } from './columns';
import { DetailDialog, idFromHash, serverMissing } from './detail';
import { osRelease, renderRow, patchRow } from './row';
import { SORT_FIELDS, firstDir, matchesFilter, matchesQuery, normalize, rememberHardware, sortServers, type FilterKey, type Server, type SortField } from './state';
import { getTCPingConfig, invalidateTCPingConfig } from './tcping';

// What the view menu sets, kept for the next visit (the status filter is not:
// a page that opens on "offline only" looks broken).
const SORT_KEY = 'pulse.sort';
const LAYOUT_KEY = 'pulse.layout';
const COLUMNS_KEY = 'pulse.columns';

interface RowEntry {
  el: HTMLElement;
  s: Server;
}

const state = {
  all: [] as Server[],
  byId: new Map<string, Server>(),
  view: [] as Server[],
  filter: 'all' as FilterKey,
  query: '',
  sort: 'default' as SortField,
  dir: 'asc' as 'asc' | 'desc',
  layout: 'table' as 'table' | 'cards',
  hidden: new Set<OptionalCol>(),
  showTags: true,
  showCards: true,
  showTraffic: false,
  rendered: false,
  paintedFreshness: 0,
  paintedIds: '',
};

const rows = new Map<string, RowEntry>();
let body: HTMLElement;
let detail: DetailDialog;
let sse: SSEClient;
let pendingHashId: string | null = null;
let revealed = false;
// Settles with the first snapshot (or the first failure to get one).
let firstSnapshotDone: () => void = () => {};
const firstSnapshot = new Promise<void>((resolve) => (firstSnapshotDone = resolve));

/* ------------------------------------------------------------------ */
/* Auth gate (privacy mode)                                             */
/* ------------------------------------------------------------------ */
async function gate(): Promise<boolean> {
  const base = apiBase();
  try {
    const res = await fetch(`${base}/api/privacy/config`, { cache: 'no-store' });
    if (!res.ok) return true; // fail open, like before
    const cfg = await res.json();
    if (!cfg.enabled) return true;
    const st = shareToken();
    if (st) {
      const v = await fetch(`${base}/api/privacy/verify-token`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ token: st }),
      });
      if (!v.ok && v.status !== 401) return true;
      if (v.ok) {
        const d = await v.json().catch(() => null);
        if (d && d.valid) return true;
      }
    }
    const at = adminToken();
    if (at) {
      try {
        const v = await fetch(`${base}/api/auth/verify`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ token: at }),
        });
        if (!v.ok && v.status !== 401) return true;
        if (v.ok) {
          const d = await v.json().catch(() => null);
          if (d && d.valid) return true;
        }
      } catch {
        /* fall through */
      }
    }
    window.location.href = '/login?redirect=' + encodeURIComponent('/');
    return false;
  } catch {
    return true;
  }
}

function revealPage(): void {
  revealed = true;
  const gateEl = document.getElementById('gate');
  const page = document.getElementById('page');
  if (page) page.hidden = false;
  if (gateEl) {
    gateEl.style.pointerEvents = 'none';
    gateEl.style.opacity = '0';
    window.setTimeout(() => (gateEl.hidden = true), 220);
  }
}

/* ------------------------------------------------------------------ */
/* Rendering                                                            */
/* ------------------------------------------------------------------ */
function computeView(): void {
  const q = state.query.trim().toLowerCase();
  const filtered = state.all.filter((s) => matchesFilter(s, state.filter) && matchesQuery(s, q));
  state.view = sortServers(filtered, state.sort, state.dir);
}

/**
 * DS's overview tiles above the list: the fleet (dedicated, VPS, waiting for
 * an agent), online, offline and hardware alerts, from the same list as the
 * rows. Each tile filters the list; the status choices in the view menu
 * carry the same counts.
 */
function renderStats(): void {
  const total = state.all.length;
  const online = state.all.filter((s) => matchesFilter(s, 'online')).length;
  const offline = state.all.filter((s) => matchesFilter(s, 'offline')).length;
  const crit = state.all.filter((s) => s.health === 'critical').length;
  const warn = state.all.filter((s) => s.health === 'warn').length;
  const counts: Record<string, number> = { all: total, online, offline, attention: crit + warn };
  document.querySelectorAll<HTMLElement>('[data-count]').forEach((c) => {
    const v = String(counts[c.dataset.count || ''] ?? '');
    if (c.textContent !== v) c.textContent = v;
  });
  const strip = document.getElementById('stats');
  if (!strip) return;
  // Until the first snapshot the tiles keep their dashes (and their height);
  // with no hosts at all the strip gives way to the empty state below.
  strip.hidden = !state.showCards || (state.rendered && total === 0);
  if (!state.rendered) return;
  const set = (k: string, v: string) => {
    const e = strip.querySelector<HTMLElement>(`[data-stat="${k}"]`);
    if (!e || e.textContent === v) return;
    e.textContent = v;
    if (k.endsWith('-sub')) e.title = v;
  };
  // "独服 14 台 · VPS 3 台 · 等待接入 1 台" may wrap on a narrow tile, but only
  // between parts and with no separator left at a line end (see .seps).
  const setParts = (k: string, parts: string[]) => {
    const e = strip.querySelector<HTMLElement>(`[data-stat="${k}"]`);
    const text = parts.filter(Boolean).join(' · ');
    if (!e || e.getAttribute('data-text') === text) return;
    e.setAttribute('data-text', text);
    e.innerHTML = sepsText(parts);
    e.title = text;
  };
  // The parts add up to the total: a host still waiting for its agent has no
  // type yet, and an agent may report a type that is neither DS nor VPS.
  const pending = state.all.filter((s) => !s.reported).length;
  const ds = state.all.filter((s) => s.reported && s.type === 'DS').length;
  const vps = state.all.filter((s) => s.reported && s.type === 'VPS').length;
  const other = total - ds - vps - pending;
  set('total', String(total));
  setParts('total-sub', [
    ds ? t('dash.stat.dsCount', { n: ds }) : '',
    vps ? t('dash.stat.vpsCount', { n: vps }) : '',
    other > 0 ? t('dash.stat.otherCount', { n: other }) : '',
    pending ? t('dash.stat.pendingCount', { n: pending }) : '',
  ]);
  set('online', String(online));
  set('online-sub', total ? `${Math.round((online / total) * 100)}%` : '');
  set('offline', String(offline));
  const offNames = state.all.filter((s) => matchesFilter(s, 'offline')).map((s) => s.name);
  const sep = getLang() === 'zh' ? '、' : ', ';
  set('offline-sub', offNames.length ? (offNames.length <= 2 ? offNames.join(sep) : `${offNames[0]} +${offNames.length - 1}`) : '');
  set('attention', String(crit + warn));
  const withHw = state.all.filter((s) => s.hasHw).length;
  setParts('attention-sub', (crit + warn ? tn('dash.stat.attentionSub', warn, { crit, warn }) : withHw ? t('dash.stat.allGood') : t('dash.stat.noHardware')).split(' · '));
  strip.querySelector('[data-stat="offline"]')?.classList.toggle('is-nonzero', offline > 0);
  strip.querySelector('[data-stat="attention"]')?.classList.toggle('is-nonzero', crit + warn > 0);
  const att = strip.querySelector<HTMLElement>('[data-filter="attention"]');
  if (att) {
    att.classList.toggle('tone-crit', crit > 0);
    att.classList.toggle('tone-warn', crit === 0);
  }
  strip.querySelectorAll<HTMLElement>('[data-filter]').forEach((b) => b.setAttribute('aria-pressed', String(b.dataset.filter === state.filter)));
}

/** An empty list, a filter that leaves nothing, a failed load: an icon, a line, what to do next. */
function emptyHtml(kind: 'none' | 'filtered' | 'error', msg = ''): string {
  if (kind === 'error') {
    return `<div class="empty-state"><span class="empty-icon is-crit">${icon('alert-circle', 20)}</span><div class="empty-title">${esc(t('dash.error.title'))}</div><div class="empty-desc">${esc(msg)}</div><button type="button" class="btn btn-lg" data-retry>${icon('refresh', 16)}${esc(t('dash.error.retry'))}</button></div>`;
  }
  if (kind === 'filtered') {
    return `<div class="empty-state"><span class="empty-icon">${icon('filter', 20)}</span><div class="empty-title">${esc(t('dash.empty.filtered'))}</div><button type="button" class="btn btn-lg" data-clear-filters>${esc(t('dash.empty.clear'))}</button></div>`;
  }
  // A fresh install shows this first: point the operator at the next step.
  return `<div class="empty-state"><span class="empty-icon">${icon('server', 20)}</span><div class="empty-title">${esc(t('dash.empty.title'))}</div><div class="empty-desc">${esc(t('dash.empty.desc'))}</div><a class="btn btn-lg" href="/admin">${icon('plus', 16)}<span>${esc(t('dash.empty.add'))}</span></a></div>`;
}

function clearRows(): void {
  rows.clear();
  body.innerHTML = '';
  body.removeAttribute('role');
}

/** "9 / 25" beside the title while a filter or a status leaves hosts out of the list. */
function renderCount(): void {
  const el = document.getElementById('list-count');
  if (!el) return;
  const n = state.view.length;
  const total = state.all.length;
  const show = total > 0 && n !== total;
  const key = show ? `${getLang()}|${n}|${total}` : '';
  if (el.dataset.k === key) return;
  el.dataset.k = key;
  el.innerHTML = show ? `<span aria-hidden="true">${n} / ${total}</span><span class="sr-only">${esc(t('dash.listCount', { n, total }))}</span>` : '';
  el.hidden = !show;
}

function paint(): void {
  computeView();
  renderStats();
  renderCount();
  syncFilterMenu();
  // No release to show (the public view never carries one, nor do agents
  // before 1.1.2): the system column keeps to its mark. The whole list
  // decides, so a filter never moves the columns.
  document.getElementById('monitor-root')?.classList.toggle('no-os-rel', !state.all.some((s) => osRelease(s.os)));
  const opts = { showTags: state.showTags };

  if (state.all.length === 0) {
    clearRows();
    body.innerHTML = emptyHtml('none');
    return;
  }
  if (state.view.length === 0) {
    clearRows();
    body.innerHTML = emptyHtml('filtered');
    return;
  }
  if (rows.size === 0) {
    body.innerHTML = '';
    body.setAttribute('role', 'list');
  }
  // Moving or rebuilding a row takes focus from the button in it: a keyboard
  // user's place survives a live re-sort.
  const active = document.activeElement as HTMLElement | null;
  let focused = active && body.contains(active) ? active : null;

  const keep = new Set<string>();
  const first = rows.size === 0;
  state.view.forEach((s, i) => {
    keep.add(s.id);
    const entry = rows.get(s.id);
    if (entry && entry.s.reported === s.reported) {
      patchRow(entry.el, s, entry.s, opts);
      entry.s = s;
    } else {
      // New row, or a host whose agent has just reported for the first time:
      // its placeholders become readings, so build the row afresh.
      const tpl = document.createElement('template');
      tpl.innerHTML = renderRow(s, opts);
      const el = tpl.content.firstElementChild as HTMLElement;
      if (first) {
        el.classList.add('rise-in');
        el.style.animationDelay = `${Math.min(i, 12) * 35}ms`;
        // Once: a row that a re-sort moves is put back into the page, which
        // would play the animation again (a flicker on every live re-order).
        el.addEventListener(
          'animationend',
          () => {
            el.classList.remove('rise-in');
            el.style.animationDelay = '';
          },
          { once: true },
        );
      }
      if (entry) {
        const had = focused && entry.el.contains(focused);
        entry.el.replaceWith(el);
        if (had) {
          focused = el.querySelector<HTMLElement>('.srv-open');
          focused?.focus({ preventScroll: true });
        }
      }
      rows.set(s.id, { el, s });
    }
  });
  rows.forEach((entry, id) => {
    if (!keep.has(id)) {
      entry.el.remove();
      rows.delete(id);
    }
  });
  // Reorder only if needed.
  const desired = state.view.map((s) => rows.get(s.id)!.el);
  const current = Array.from(body.children);
  let same = current.length === desired.length;
  if (same) for (let i = 0; i < desired.length; i++) if (current[i] !== desired[i]) { same = false; break; }
  if (!same) {
    const frag = document.createDocumentFragment();
    desired.forEach((el) => frag.appendChild(el));
    body.replaceChildren(frag);
    if (focused && focused.isConnected && document.activeElement !== focused) focused.focus({ preventScroll: true });
  }
}

function rerenderAll(): void {
  clearRows();
  applyI18n(document);
  paint();
  syncSortUi();
  setKbdHint();
}

/* ------------------------------------------------------------------ */
/* Data intake                                                          */
/* ------------------------------------------------------------------ */
function isStale(list: any[]): boolean {
  let max = 0;
  for (const s of list) {
    const ts = s && s.updated_at ? Date.parse(s.updated_at) : 0;
    if (ts > max) max = ts;
  }
  const ids = list
    .map((s) => (s && s.id) || '')
    .sort()
    .join('\n');
  if (ids === state.paintedIds && max && state.paintedFreshness && max < state.paintedFreshness) return true;
  state.paintedIds = ids;
  state.paintedFreshness = max || state.paintedFreshness;
  return false;
}

function ingest(list: any[]): void {
  if (!Array.isArray(list)) return;
  if (isStale(list)) return;
  const items = list.filter((x) => x && x.hide_on_home !== true).map(normalize);
  state.all = items;
  state.byId = new Map(items.map((s) => [s.id, s]));
  state.rendered = true;
  paint();
  beat();
  firstSnapshotDone();
  prefetchHardware();
  const openId = detail.openId;
  if (openId) detail.update(state.byId.get(openId) || null);
  openPendingHash();
}

function openPendingHash(): void {
  if (!pendingHashId || !revealed || !state.rendered) return;
  const id = pendingHashId;
  pendingHashId = null;
  // A shared #server/… link opens while the page is still loading: nobody is
  // waiting on a click, so the dialog can wait longer for its inventory.
  if (state.byId.has(id)) detail.open(id, false, 2000);
  else serverMissing();
}

async function loadOnce(): Promise<void> {
  try {
    const data = await getJSON<any[]>('/api/metrics');
    ingest(Array.isArray(data) ? data : []);
  } catch (err) {
    if (err instanceof HttpError && err.status === 401) {
      redirectToLogin('/');
      return;
    }
    if (!state.rendered) {
      body.innerHTML = emptyHtml('error', errorText(err));
      // No tiles of dashes over the error.
      const strip = document.getElementById('stats');
      if (strip) strip.hidden = true;
      firstSnapshotDone();
    }
  }
}

/* ------------------------------------------------------------------ */
/* Hardware on demand                                                   */
/* ------------------------------------------------------------------ */
// The stream carries no hardware inventories (see state.ts). Every inventory
// is fetched once, right after the first snapshot, so a dialog opens complete;
// after that only the open dialog's host is refreshed when the agent announces
// a new collection. A row also requests its host on pointer-down, in case the
// host only started reporting hardware after the page loaded.
const hwLoading = new Map<string, Promise<void>>();
const hwFailedAt = new Map<string, number>();
// The collection each request was made for. A fetch can return a newer
// collection than the last frame announced; it is not refetched just because
// the two differ until the frame catches up.
const hwRequestedFor = new Map<string, string>();
let hwPrefetch: Promise<void> | null = null;
let hwPrefetching = false;

function prefetchHardware(): void {
  if (hwPrefetch) return;
  hwPrefetching = true;
  hwPrefetch = getJSON<any[]>('/api/metrics?view=hardware')
    .then((list) => {
      if (!Array.isArray(list)) return;
      for (const x of list) if (x && x.id) rememberHardware(String(x.id), x.hardware);
    })
    .catch(() => {})
    .finally(() => {
      hwPrefetching = false;
      if (state.rendered) refreshAll();
    });
}

function hardwareStatus(id: string): 'loading' | 'failed' | 'idle' {
  if (hwLoading.has(id) || hwPrefetching) return 'loading';
  return hwFailedAt.has(id) ? 'failed' : 'idle';
}

function loadHardware(id: string): void {
  const s = state.byId.get(id);
  // While the prefetch is out it brings every inventory; ask again after.
  if (!s || !s.hasHw || (s.hardware && !s.hwStale) || hwLoading.has(id) || hwPrefetching) return;
  const failedAt = hwFailedAt.get(id);
  if (failedAt ? Date.now() - failedAt < 10_000 : hwRequestedFor.get(id) === s.hwAt) return;
  hwRequestedFor.set(id, s.hwAt);
  const p = getJSON<any[]>(`/api/metrics?id=${encodeURIComponent(id)}`)
    .then((list) => {
      const raw = Array.isArray(list) ? list.find((x) => x && x.id === id) : null;
      if (raw?.hardware) rememberHardware(id, raw.hardware);
      hwFailedAt.delete(id);
    })
    .catch(() => {
      hwFailedAt.set(id, Date.now());
    })
    .finally(() => {
      hwLoading.delete(id);
      refreshHost(id);
    });
  hwLoading.set(id, p);
}

/**
 * Resolves once the host's inventory is here, every request that could bring
 * it has settled, or `ms` has passed — whichever comes first.
 */
function hardwareReady(id: string, ms: number): Promise<void> {
  const pending = [hwPrefetch, hwLoading.get(id)].filter((p): p is Promise<void> => !!p);
  if (!pending.length || state.byId.get(id)?.hardware) return Promise.resolve();
  return new Promise((resolve) => {
    const timer = window.setTimeout(resolve, ms);
    const done = () => {
      window.clearTimeout(timer);
      resolve();
    };
    pending.forEach((p) => p.then(() => state.byId.get(id)?.hardware && done()));
    Promise.allSettled(pending).then(done);
  });
}

/** Rebuild every view model (the inventories arrived) and update the open dialog. */
function refreshAll(): void {
  state.all = state.all.map((x) => normalize(x.raw));
  state.byId = new Map(state.all.map((x) => [x.id, x]));
  paint();
  const openId = detail.openId;
  if (openId) detail.update(state.byId.get(openId) || null);
}

/** Rebuild one host's view model (its hardware arrived) and update the open dialog. */
function refreshHost(id: string): void {
  const cur = state.byId.get(id);
  if (!cur) return;
  const s = normalize(cur.raw);
  state.byId.set(id, s);
  state.all = state.all.map((x) => (x.id === id ? s : x));
  state.view = state.view.map((x) => (x.id === id ? s : x));
  if (detail.openId === id) detail.update(s);
}

/**
 * DS's live indicator in the top bar: connecting, live, reconnecting, or
 * disconnected once the stream has failed a few times in a row (see
 * SSEClient). Only the loss is announced, not every reconnect.
 */
function setLive(stateName: string): void {
  // The stream's state (connecting, live, reconnecting, offline), for automated checks.
  document.getElementById('monitor-root')?.setAttribute('data-live', stateName);
  const el = document.getElementById('live-indicator');
  const txt = document.getElementById('live-text');
  if (el) el.setAttribute('data-state', stateName);
  if (txt) {
    const key = stateName === 'live' ? 'live.live' : stateName === 'offline' ? 'live.offline' : stateName === 'connecting' ? 'live.connecting' : 'live.reconnecting';
    // The key, not only the text: a change of language keeps the state.
    txt.setAttribute('data-i18n', key);
    txt.textContent = t(key);
  }
  const sr = document.getElementById('live-sr');
  if (sr) {
    const msg = stateName === 'offline' ? t('live.lost') : '';
    if (sr.textContent !== msg) sr.textContent = msg;
  }
}

let debouncedIngest: ((list: any[]) => void) | null = null;

function startStream(): void {
  sse = new SSEClient({
    onState: setLive,
    onUpdate: (u) => {
      if (!u || typeof u !== 'object') return;
      if (u.type === 'metric_updated') {
        if (Array.isArray(u.systems)) debouncedIngest!(u.systems);
        else loadOnce();
      } else if (u.type === 'order_updated' || u.type === 'metric_deleted') {
        loadOnce();
      } else if (u.type === 'tcping_config_updated') {
        invalidateTCPingConfig();
        getTCPingConfig(true).then(() => detail.tcpingConfigChanged());
      }
    },
  });
  sse.connect();
  window.setTimeout(() => {
    if (!state.rendered) loadOnce();
  }, 2500);
}

/* ------------------------------------------------------------------ */
/* Controls                                                             */
/* ------------------------------------------------------------------ */
function save(key: string, value: unknown): void {
  try {
    localStorage.setItem(key, JSON.stringify(value));
  } catch {}
}

function load(key: string): any {
  try {
    return JSON.parse(localStorage.getItem(key) || 'null');
  } catch {
    return null;
  }
}

/**
 * The sort, everywhere it shows: the column heading it is on (an arrow after
 * its name, which the other headings show on hover; a screen reader hears
 * the direction), and the view menu's choice.
 */
function syncSortUi(): void {
  document.querySelectorAll<HTMLElement>('.sort-h').forEach((h) => {
    const on = h.dataset.sort === state.sort;
    h.dataset.active = String(on);
    const arrow = h.querySelector<HTMLElement>('.sort-arrow');
    if (arrow) arrow.innerHTML = icon(on ? (state.dir === 'asc' ? 'arrow-up' : 'arrow-down') : 'arrow-down-up', 14);
    const sr = h.querySelector<HTMLElement>('.sort-state');
    if (sr) sr.textContent = on ? `, ${t(state.dir === 'asc' ? 'dash.sort.ascShort' : 'dash.sort.descShort')}` : '';
  });
  // The chosen sort carries its direction; the default order is a dot.
  document.querySelectorAll<HTMLElement>('#view-menu [data-sort]').forEach((b) => {
    const on = b.dataset.sort === state.sort;
    b.setAttribute('aria-checked', String(on));
    const mark = b.querySelector<HTMLElement>('.mark');
    if (mark) mark.innerHTML = on ? (state.sort === 'default' ? '<span class="mark-dot"></span>' : icon(state.dir === 'asc' ? 'arrow-up' : 'arrow-down', 14)) : '';
  });
}

function setSort(f: SortField, toggle: boolean): void {
  if (toggle && f === state.sort && f !== 'default') state.dir = state.dir === 'asc' ? 'desc' : 'asc';
  else {
    state.sort = f;
    state.dir = firstDir(f);
  }
  save(SORT_KEY, { sort: state.sort, dir: state.dir });
  syncSortUi();
  paint();
}

function syncFilterMenu(): void {
  document.querySelectorAll<HTMLElement>('#view-menu [data-filter]').forEach((b) => b.setAttribute('aria-checked', String(b.dataset.filter === state.filter)));
}

function setFilter(f: FilterKey): void {
  state.filter = f;
  paint();
}

/** Table or cards: the class on the content card, and the menu's choice. */
function applyLayout(): void {
  document.getElementById('monitor-root')?.classList.toggle('layout-cards', state.layout === 'cards');
  document.querySelectorAll<HTMLElement>('#view-menu [data-layout]').forEach((b) => b.setAttribute('aria-checked', String(b.dataset.layout === state.layout)));
}

/** The fields the view menu hides: a class per column on the content card. */
function applyColumns(): void {
  const root = document.getElementById('monitor-root');
  OPTIONAL_COLS.forEach((c) => root?.classList.toggle(`hide-col-${c}`, state.hidden.has(c)));
  document.querySelectorAll<HTMLElement>('#view-menu [data-col]').forEach((b) => b.setAttribute('aria-checked', String(!state.hidden.has(b.dataset.col as OptionalCol))));
}

const IS_MAC = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent);

/** The shortcut shown in the empty filter: ⌘ K on a Mac, Ctrl K elsewhere. */
function setKbdHint(): void {
  const mod = document.querySelector<HTMLElement>('[data-kbd-mod]');
  if (mod) mod.textContent = IS_MAC ? '⌘' : 'Ctrl';
}

function setupControls(): void {
  const input = document.getElementById('system-filter-input') as HTMLInputElement | null;
  const clear = document.getElementById('system-filter-clear');
  const syncClear = () => {
    if (clear && input) clear.hidden = !input.value;
  };
  const resetQuery = () => {
    if (!input) return;
    input.value = '';
    state.query = '';
    syncClear();
    paint();
  };
  if (input) {
    const apply = debounce(() => {
      state.query = input.value;
      paint();
    }, 120);
    input.addEventListener('input', () => {
      syncClear();
      apply();
    });
    input.addEventListener('keydown', (e) => {
      if (e.key === 'Escape' && input.value) {
        e.preventDefault();
        resetQuery();
      }
    });
  }
  clear?.addEventListener('click', () => {
    resetQuery();
    input?.focus();
  });
  // Ctrl K, ⌘ K or / (outside a field) go to the filter, as in Pulse.
  document.addEventListener('keydown', (e) => {
    if (!input || e.defaultPrevented || e.altKey) return;
    const target = e.target as HTMLElement | null;
    const typing = !!target && (target.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(target.tagName));
    const combo = (e.key === 'k' || e.key === 'K') && (IS_MAC ? e.metaKey : e.ctrlKey) && !e.shiftKey;
    const slash = e.key === '/' && !e.ctrlKey && !e.metaKey && !typing;
    if (!combo && !slash) return;
    // Not while a dialog is open: the filter is behind it.
    if (document.querySelector('.modal-root:not([hidden])')) return;
    e.preventDefault();
    input.focus();
    input.select();
  });
  setKbdHint();

  // Each overview tile filters the list; again (or "total") shows all.
  document.getElementById('stats')?.addEventListener('click', (e) => {
    const b = (e.target as HTMLElement).closest<HTMLElement>('[data-filter]');
    if (!b) return;
    const f = b.dataset.filter as FilterKey;
    setFilter(state.filter === f ? 'all' : f);
  });

  // Each column heading sorts by its column; again turns the order round.
  document.querySelector('.srv-head')?.addEventListener('click', (e) => {
    const h = (e.target as HTMLElement).closest<HTMLElement>('.sort-h');
    if (h && h.dataset.sort) setSort(h.dataset.sort as SortField, true);
  });

  const viewBtn = document.getElementById('view-btn');
  const viewMenu = document.getElementById('view-menu');
  if (viewBtn && viewMenu) {
    menuButton(
      viewBtn,
      viewMenu,
      (b) => {
        if (b.dataset.layout) {
          state.layout = b.dataset.layout === 'cards' ? 'cards' : 'table';
          save(LAYOUT_KEY, state.layout);
          applyLayout();
        } else if (b.dataset.filter) {
          setFilter(b.dataset.filter as FilterKey);
        } else if (b.dataset.sort) {
          setSort(b.dataset.sort as SortField, true);
        } else if (b.dataset.col) {
          const c = b.dataset.col as OptionalCol;
          if (state.hidden.has(c)) state.hidden.delete(c);
          else state.hidden.add(c);
          save(COLUMNS_KEY, [...state.hidden]);
          applyColumns();
        }
      },
      { keepOpen: true },
    );
  }

  const savedSort = load(SORT_KEY);
  if (savedSort && SORT_FIELDS.includes(savedSort.sort)) {
    state.sort = savedSort.sort;
    state.dir = savedSort.dir === 'desc' ? 'desc' : 'asc';
  }
  state.layout = load(LAYOUT_KEY) === 'cards' ? 'cards' : 'table';
  const savedCols = load(COLUMNS_KEY);
  if (Array.isArray(savedCols)) savedCols.forEach((c) => OPTIONAL_COLS.includes(c) && state.hidden.add(c));
  syncSortUi();
  applyLayout();
  applyColumns();

  body.addEventListener('click', async (e) => {
    const target = e.target as HTMLElement;
    const copy = target.closest<HTMLElement>('[data-copy-name]');
    if (copy) {
      e.stopPropagation();
      const ok = await copyText(copy.getAttribute('data-copy-name') || '');
      flashCopied(copy, ok, t('common.copied'), t('common.copyFailed'));
      return;
    }
    if (target.closest('[data-retry]')) {
      body.innerHTML = '';
      loadOnce();
      return;
    }
    if (target.closest('[data-clear-filters]')) {
      state.filter = 'all';
      resetQuery();
      return;
    }
    const row = target.closest<HTMLElement>('.srv-row');
    if (row && row.dataset.id) detail.open(row.dataset.id);
  });
  body.addEventListener('pointerdown', (e) => {
    const row = (e.target as HTMLElement).closest<HTMLElement>('.srv-row');
    if (row && row.dataset.id) loadHardware(row.dataset.id);
  });
}

/* ------------------------------------------------------------------ */
/* Boot                                                                 */
/* ------------------------------------------------------------------ */
async function boot(): Promise<void> {
  body = document.getElementById('systems-body') as HTMLElement;
  applyI18n(document);

  const cfg = navbarConfig() || {};
  state.showTraffic = cfg.show_traffic === true;
  state.showTags = cfg.hide_tags !== true;
  state.showCards = cfg.hide_cards !== true;
  // Known before the page shows: the strip is there (or not) from the start.
  const strip = document.getElementById('stats');
  if (strip) strip.hidden = !state.showCards;

  detail = new DetailDialog({
    get: (id) => state.byId.get(id) || null,
    listed: () => state.rendered,
    neighbors: (id) => {
      const i = state.view.findIndex((s) => s.id === id);
      return { prev: i > 0 ? state.view[i - 1].id : null, next: i >= 0 && i < state.view.length - 1 ? state.view[i + 1].id : null };
    },
    showTraffic: () => state.showTraffic,
    showTags: () => state.showTags,
    loadHardware,
    hardwareStatus,
    hardwareReady,
  });
  pendingHashId = idFromHash();

  let pending: any[] | null = null;
  let timer: number | null = null;
  debouncedIngest = (list) => {
    pending = list;
    if (timer) return;
    timer = window.setTimeout(() => {
      timer = null;
      const l = pending;
      pending = null;
      if (l) ingest(l);
    }, 80);
  };

  setupControls();
  // The data sets out together with the access check rather than after it:
  // the server only ever sends what this visitor may see (anonymous requests
  // in privacy mode are refused), and the first snapshot is then usually in
  // by the time the check returns. The inventories come in parallel too.
  getTCPingConfig();
  startStream();
  prefetchHardware();

  window.addEventListener('pulse:lang', () => {
    // Issue text is language-dependent: rebuild the view models from raw.
    state.all = state.all.map((s) => normalize(s.raw));
    state.byId = new Map(state.all.map((s) => [s.id, s]));
    rerenderAll();
    const openId = detail.openId;
    if (openId) detail.update(state.byId.get(openId) || null);
  });
  // A hidden tab pauses the stream and a visible one resumes it (SSEClient);
  // the snapshot sent on reconnect brings the page up to date.
  window.addEventListener('beforeunload', () => sse?.close());

  const allowed = await gate();
  if (!allowed) {
    sse.close();
    return;
  }
  // Appear complete: give the first snapshot a moment rather than show four
  // skeleton rows that the list then replaces, pushing the footer down.
  await Promise.race([firstSnapshot, new Promise((resolve) => window.setTimeout(resolve, 1000))]);
  revealPage();
  openPendingHash();
}

if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', boot);
else boot();
