/**
 * Admin console controller: auth gate, server list (SSE + drag reorder),
 * add / edit / delete, settings dialog (general, display, privacy, tcping,
 * alerts), event log, hardware inventory and backup downloads, password
 * change.
 */
import { applyI18n, getLang, t, tn } from '../core/i18n';
import { attr, copyText, esc, flashCopied, glueUnits, sepsHtml } from '../core/dom';
import { HttpError, SSEClient, adminToken, apiBase, authed, clearAdminToken, errorText, getJSON, redirectToLogin, sendJSON } from '../core/api';
import { icon } from '../core/icons';
import { bytes, cleanCpuModel, cpuTopology, dateTime } from '../core/format';
import { menuButton } from '../core/menu';
import { Modal } from '../core/modal';
import { toast } from '../core/toast';
import { fillAlerts, openEvents, relabelAlerts, relabelEvents, saveAlerts, setupAlerts, setupEvents } from './alerts';

interface Row {
  el: HTMLElement;
  sig: string;
  raw: any;
}

const rows = new Map<string, Row>();
let list: HTMLElement;
let systems: any[] = [];
let rendered = false;
let orderSaving = false;
let heldSnapshot: any[] | null = null;
// Rows moved from the keyboard wait this long for the next move before the
// order is saved, so a run of presses is one save.
let reorderTimer = 0;
let sse: SSEClient | null = null;
// Settles with the first list (or the first failure to get one).
let firstListDone: () => void = () => {};
const firstList = new Promise<void>((resolve) => (firstListDone = resolve));
// The fleet-wide agent secret for the install commands. Live rows no longer
// carry it (the stream never sends secrets), so it comes from the settings.
let sharedSecret = '';

const modals: Record<string, Modal> = {};
// Set across the reload that applies saved settings (see saveSettings).
const SAVED_KEY = 'pulse-settings-saved';

function fail(err: unknown, key: string): void {
  if (err instanceof HttpError && err.status === 401) {
    redirectToLogin('/admin');
    return;
  }
  toast(t(key, { msg: errorText(err) }), 'err', 5000);
}

/* ------------------------------------------------------------------ */
/* Gate                                                                 */
/* ------------------------------------------------------------------ */
async function gate(): Promise<boolean> {
  const base = apiBase();
  const toLogin = (): boolean => {
    window.location.href = '/login?redirect=' + encodeURIComponent('/admin');
    return false;
  };
  const token = adminToken();
  // Both questions go out at once, one round trip instead of two: is a
  // password set at all, and is this session still good.
  const status = fetch(`${base}/api/auth/status`, { cache: 'no-store' })
    .then((res) => (res.ok ? res.json() : null))
    .catch(() => null);
  const verify = token
    ? fetch(`${base}/api/auth/verify`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ token }),
      }).then(
        async (res) => {
          const data = res.ok ? await res.json().catch(() => null) : null;
          return res.status !== 401 && !(data && data.valid === false);
        },
        () => false,
      )
    : Promise.resolve(false);
  const st = await status;
  if (st && !st.set) return toLogin();
  if (!token) return toLogin();
  if (!(await verify)) {
    redirectToLogin('/admin');
    return false;
  }
  return true;
}

function revealPage(): void {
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
/* List                                                                 */
/* ------------------------------------------------------------------ */
function shellQuote(v: unknown): string {
  return `'${String(v ?? '').replace(/'/g, `'\\''`)}'`;
}
function psQuote(v: unknown): string {
  return `'${String(v ?? '').replace(/'/g, `''`)}'`;
}

// `mask` puts dots where the secret goes: the dialog shows a command without
// putting the secret on screen, and copies the real one.
const MASK = "'••••'";
function linuxCommand(s: any, mask = false): string {
  const secret = s.secret || sharedSecret;
  let cmd = `curl -sSL https://raw.githubusercontent.com/xhhcn/Pulse-DS/main/client/install.sh | sudo bash -s -- --id ${shellQuote(s.id)} --server ${shellQuote(window.location.origin)}`;
  if (secret) cmd += ` --secret ${mask ? MASK : shellQuote(secret)}`;
  return cmd;
}
function windowsCommand(s: any, mask = false): string {
  const secret = s.secret || sharedSecret;
  let cmd = `powershell -ExecutionPolicy Bypass -Command "& { \`$env:AgentId=${psQuote(s.id)}; \`$env:ServerBase=${psQuote(window.location.origin)}`;
  if (secret) cmd += `; \`$env:Secret=${mask ? MASK : psQuote(secret)}`;
  cmd += `; irm https://raw.githubusercontent.com/xhhcn/Pulse-DS/main/client/install.ps1 | iex }"`;
  return cmd;
}

/** Whether a host has ever reported: a host added here and never reached by its agent has no system, address or processor. */
function hasAgentOf(s: any): boolean {
  return !!(s.os || s.ipv4 || s.ipv6 || s.cpu_model || (s.time && !/^0+\s*[a-z]*$/i.test(String(s.time)))); // '0h' is what a host that never reported carries
}

function versionParts(v: unknown): number[] {
  return String(v || '').replace(/^v/i, '').split('.').map((x) => parseInt(x, 10) || 0);
}

function compareVersions(a: unknown, b: unknown): number {
  const x = versionParts(a);
  const y = versionParts(b);
  for (let i = 0; i < Math.max(x.length, y.length); i++) {
    const d = (x[i] || 0) - (y[i] || 0);
    if (d) return d;
  }
  return 0;
}

// The newest agent any reporting host runs: a host behind it is flagged in
// its row (its updater is stuck), as agents update themselves.
let newestAgent = '';

function agentBehind(s: any): boolean {
  return !!newestAgent && hasAgentOf(s) && !!s.agent_version && compareVersions(s.agent_version, newestAgent) < 0;
}

function sigOf(s: any): string {
  return JSON.stringify([
    s.id, s.name, s.virtualization_type, s.os, s.ipv4, s.ipv6, s.total_net_in_bytes, s.total_net_out_bytes, s.cpu_model,
    Array.isArray(s.tags) ? s.tags : [], s.hide_on_home === true, s.hide_tcping === true, s.mute_alerts === true, s.secret, s.alert === true, s.health, s.agent_version,
    agentBehind(s) ? newestAgent : '',
  ]);
}

// An address with its copy button. An address too long for its line (an
// IPv6 one, or an IPv4 one on a narrow phone) breaks only after one of its
// colons or dots, never in the middle of a group.
function ipRow(label: string, ip: string): string {
  if (!ip) return `<div class="a-ip"><span class="a-ip-label">${label}</span><span class="a-ip-val"><span class="t-3">—</span></span></div>`;
  const shown = esc(ip).replace(/([:.])/g, '$1<wbr>');
  const copy = t('admin.copyIp', { v: label });
  return `<div class="a-ip"><span class="a-ip-label">${label}</span><span class="a-ip-val mono">${shown}</span><button type="button" class="icon-btn icon-btn-sm a-copy" data-copy="${attr(ip)}" title="${attr(copy)}" aria-label="${attr(copy)}"><span class="i-copy">${icon('copy', 12)}</span><span class="i-check" hidden>${icon('check', 12)}</span></button></div>`;
}

function trafficRow(dir: 'in' | 'out', hasAgent: boolean, value: number): string {
  const label = t(dir === 'in' ? 'admin.trafficIn' : 'admin.trafficOut');
  return `<div class="a-tr" title="${attr(label)}"><span class="t-3" aria-hidden="true">${icon(dir === 'in' ? 'arrow-down' : 'arrow-up', 11)}</span><span class="sr-only">${esc(label)}</span><span class="${hasAgent ? 't-2' : 't-3'}">${hasAgent ? esc(bytes(value || 0)) : '—'}</span></div>`;
}

/**
 * One server as a table row: name and identity, system, addresses, traffic
 * totals and actions on the first lines, tags underneath. The row is a grid
 * whose areas change with the width (see .admin-row): on a tablet the system
 * line moves under the name, on a phone the row becomes a card.
 */
function renderRowHtml(s: any): string {
  const hasAgent = hasAgentOf(s);
  const online = s.alert !== true && hasAgent;
  // As on the dashboard: a host whose agent never reported is grey, not red.
  const dot = !hasAgent ? 'dot-wait' : online ? 'dot-online' : 'dot-offline';
  const dotLabel = t(!hasAgent ? 'dash.status.pending' : online ? 'common.online' : 'common.offline');
  // The short form the dashboard's totals use: a list row has less room than the dialog.
  const type = s.virtualization_type === 'DS' ? t('admin.type.DS') : s.virtualization_type === 'VPS' ? t('detail.type.VPS') : s.virtualization_type;
  // Identity and settings in words, the one state that needs attention in its colour.
  const meta = sepsHtml([
    `<span class="mono">#${esc(s.id)}</span>`,
    type ? esc(type) : '',
    s.hide_on_home === true ? esc(t('admin.hiddenHome')) : '',
    s.hide_tcping === true ? esc(t('admin.tcpingOff')) : '',
    s.mute_alerts === true ? esc(t('admin.alertsMuted')) : '',
    agentBehind(s) ? `<span class="text-[var(--warn)]" title="${attr(t('admin.agentBehindTitle', { v: newestAgent }))}">${esc(t('admin.agentBehind', { v: s.agent_version }))}</span>` : '',
    hasAgent ? '' : `<span class="text-[var(--warn)]">${esc(t('admin.noAgent'))}</span>`,
  ]);
  const topo = cpuTopology(s.cpu_model || '');
  // Parts as in sepsHtml(): each stays whole and no line starts or ends with
  // a separator. On a wide screen the system name has a line of its own.
  const sysParts = [
    s.os ? `<span class="a-os t-2">${esc(glueUnits(String(s.os)))}</span>` : '',
    s.cpu_model ? `<span>${esc(glueUnits(cleanCpuModel(s.cpu_model, true)))}</span>` : '',
    topo.cores ? `<span>${esc(glueUnits(tn('detail.cores', topo.cores)))}</span>` : '',
    topo.threads ? `<span>${esc(glueUnits(tn('detail.threads', topo.threads)))}</span>` : '',
  ].filter(Boolean);
  const sys = sysParts.length ? `<span class="seps"><span>${sysParts.join('')}</span></span>` : '';
  const tags = Array.isArray(s.tags) && s.tags.length ? `<div class="a-tags">${s.tags.map((x: string) => `<span class="tag" title="${attr(x)}"><span class="tag-text">${esc(x)}</span></span>`).join('')}</div>` : '';
  const edit = t('admin.edit');
  const install = t('admin.install');
  const del = t('common.delete');
  const drag = t('admin.dragHint');
  // The pointer drags the whole row; the handle is also how the keyboard
  // moves it (↑/↓, see wireList). A div, not a button: Firefox starts no
  // drag from a button.
  return `
<div class="admin-row" role="listitem" draggable="true" data-id="${attr(s.id)}">
  <div class="a-grip drag-handle" role="button" tabindex="0" title="${attr(drag)}" aria-label="${attr(t('admin.reorder.label', { name: s.name || '' }))}" aria-describedby="reorder-help">${icon('grip', 16)}</div>
  <div class="a-main">
    <div class="a-title"><span class="dot ${dot}" title="${attr(dotLabel)}"></span><span class="a-name">${esc(s.name || '')}</span></div>
    <div class="a-meta">${meta}</div>
  </div>
  <div class="a-sys${sys ? '' : ' is-empty'}">${sys || '<span class="t-3">—</span>'}</div>
  <div class="a-net">${ipRow('IPv4', s.ipv4 || '')}${ipRow('IPv6', s.ipv6 || '')}</div>
  <div class="a-traffic tnum">${trafficRow('in', hasAgent, s.total_net_in_bytes)}${trafficRow('out', hasAgent, s.total_net_out_bytes)}</div>
  <div class="a-actions">
    <button type="button" class="icon-btn" data-act="install" title="${attr(install)}" aria-label="${attr(install)}">${icon('terminal', 16)}</button>
    <button type="button" class="icon-btn" data-act="edit" title="${attr(edit)}" aria-label="${attr(edit)}">${icon('pencil', 16)}</button>
    <button type="button" class="icon-btn danger" data-act="delete" title="${attr(del)}" aria-label="${attr(del)}">${icon('trash', 16)}</button>
  </div>
  ${tags}
</div>`;
}

function paint(): void {
  rendered = true;
  firstListDone();
  const sub = document.getElementById('admin-subtitle');
  // The drag hint only makes sense with something to reorder and a pointer to drag with.
  const canDrag = systems.length > 1 && !window.matchMedia('(pointer: coarse)').matches;
  // "18 servers · drag rows to reorder" wraps between its two parts only.
  if (sub) sub.innerHTML = sepsHtml(tn(canDrag ? 'admin.subtitle' : 'admin.subtitleTouch', systems.length).split(' · ').map(esc));
  // Column headings only above rows.
  document.getElementById('admin-table')?.classList.toggle('is-empty', !systems.length);
  if (!systems.length) {
    rows.clear();
    list.innerHTML = `<div class="empty-state"><span class="empty-icon">${icon('server', 20)}</span><div class="empty-title">${esc(t('admin.empty.title'))}</div><div class="empty-desc">${esc(t('admin.empty.desc'))}</div></div>`;
    return;
  }
  if (rows.size === 0) list.innerHTML = '';
  newestAgent = systems.reduce((best: string, s: any) => (hasAgentOf(s) && s.agent_version && compareVersions(s.agent_version, best) > 0 ? String(s.agent_version) : best), '');
  const keep = new Set<string>();
  systems.forEach((s) => {
    const id = String(s.id);
    keep.add(id);
    const sig = sigOf(s);
    const entry = rows.get(id);
    if (entry && entry.sig === sig) {
      entry.raw = s;
      return;
    }
    const tpl = document.createElement('template');
    tpl.innerHTML = renderRowHtml(s);
    const el = tpl.content.firstElementChild as HTMLElement;
    wireDrag(el);
    if (entry) {
      // A row is re-created whenever its traffic counters move: the control
      // that had focus in it gets it back in the new row.
      const key = entry.el.contains(document.activeElement) ? focusKey(document.activeElement as HTMLElement) : '';
      entry.el.replaceWith(el);
      if (key) el.querySelector<HTMLElement>(key)?.focus({ preventScroll: true });
    }
    rows.set(id, { el, sig, raw: s });
  });
  rows.forEach((entry, id) => {
    if (!keep.has(id)) {
      entry.el.remove();
      rows.delete(id);
    }
  });
  const desired = systems.map((s) => rows.get(String(s.id))!.el);
  const current = Array.from(list.children);
  let same = current.length === desired.length;
  if (same) for (let i = 0; i < desired.length; i++) if (current[i] !== desired[i]) { same = false; break; }
  if (!same) {
    const active = document.activeElement as HTMLElement | null;
    const frag = document.createDocumentFragment();
    desired.forEach((el) => frag.appendChild(el));
    list.replaceChildren(frag);
    // Moving a row takes focus out of it.
    if (active && list.contains(active) && document.activeElement !== active) active.focus({ preventScroll: true });
  }
}

/** How to find a row's focused control again in a new copy of the row. */
function focusKey(el: HTMLElement): string {
  if (el.classList.contains('a-grip')) return '.a-grip';
  const act = el.getAttribute('data-act');
  if (act) return `[data-act="${act}"]`;
  const copy = el.getAttribute('data-copy');
  if (copy) return `[data-copy="${CSS.escape(copy)}"]`;
  return '';
}

function ingest(data: any[]): void {
  if (!Array.isArray(data)) return;
  // A repaint re-creates every row whose signature changed, and the live
  // traffic counters are part of that signature, so on a busy list rows are
  // replaced every few seconds. Doing that mid-drag swaps the very elements
  // the drag is holding on to, so hold the snapshot until the pointer is up
  // (dragend applies it) exactly as a pending order save does.
  if (orderSaving || dragging || reorderTimer) {
    heldSnapshot = data;
    return;
  }
  systems = data;
  paint();
}

async function loadOnce(): Promise<void> {
  try {
    const data = await getJSON<any[]>(`/api/metrics?t=${Date.now()}`);
    ingest(data);
  } catch (err) {
    if (err instanceof HttpError && err.status === 401) {
      redirectToLogin('/admin');
      return;
    }
    if (!rendered) {
      list.innerHTML = `<div class="empty-state"><span class="empty-icon is-crit">${icon('alert-circle', 20)}</span><div class="empty-title">${esc(t('admin.loadFailed'))}</div><div class="empty-desc">${esc(errorText(err))}</div></div>`;
      firstListDone();
    }
  }
}

/* ------------------------------------------------------------------ */
/* Drag & drop reorder                                                  */
/* ------------------------------------------------------------------ */
let dragging: HTMLElement | null = null;
let dropTarget: { el: HTMLElement; before: boolean } | null = null;
let dragWatchdog = 0;

/**
 * End the drag and let the held snapshots through. Repaints are suspended for
 * as long as a row is being dragged, so this has to run even when the browser
 * never delivers dragend (the pointer released outside the window, the tab
 * lost focus mid-drag): without the watchdog the list would sit frozen on
 * stale data until the admin reloaded the page.
 */
function endDrag(): void {
  window.clearTimeout(dragWatchdog);
  dragWatchdog = 0;
  dragging?.classList.remove('dragging');
  dragging = null;
  dropTarget = null;
  clearDropMarks();
  // A reorder that is still saving keeps its own hold; saveOrder reloads when
  // it finishes.
  if (!orderSaving && !reorderTimer && heldSnapshot) {
    systems = heldSnapshot;
    heldSnapshot = null;
    paint();
  }
}

function clearDropMarks(): void {
  list.querySelectorAll('.drop-before, .drop-after').forEach((el) => el.classList.remove('drop-before', 'drop-after'));
}

function wireDrag(el: HTMLElement): void {
  el.querySelectorAll('button, input, a').forEach((b) => {
    b.addEventListener('mousedown', (e) => e.stopPropagation());
    b.addEventListener('dragstart', (e) => {
      e.stopPropagation();
      e.preventDefault();
    });
  });
  el.addEventListener('dragstart', (e) => {
    if ((e.target as HTMLElement).closest('button, input, a')) {
      e.preventDefault();
      return;
    }
    dragging = el;
    el.classList.add('dragging');
    e.dataTransfer?.setData('text/plain', el.dataset.id || '');
    if (e.dataTransfer) e.dataTransfer.effectAllowed = 'move';
    window.clearTimeout(dragWatchdog);
    dragWatchdog = window.setTimeout(endDrag, 30000);
  });
  el.addEventListener('dragend', endDrag);
  el.addEventListener('dragover', (e) => {
    if (!dragging || dragging === el) return;
    e.preventDefault();
    if (e.dataTransfer) e.dataTransfer.dropEffect = 'move';
    const r = el.getBoundingClientRect();
    const before = e.clientY < r.top + r.height / 2;
    clearDropMarks();
    el.classList.add(before ? 'drop-before' : 'drop-after');
    dropTarget = { el, before };
    autoScroll(e.clientY);
  });
  el.addEventListener('drop', (e) => {
    e.preventDefault();
    if (!dragging || !dropTarget || dragging === el) return;
    const target = dropTarget;
    clearDropMarks();
    // Both rows must still be in the list. If either was replaced or removed
    // (a delete landing mid-drag, say), inserting the detached node would put
    // a second copy of that server on screen and send a duplicated id to the
    // order endpoint.
    if (dragging.parentNode !== list || target.el.parentNode !== list) return;
    list.insertBefore(dragging, target.before ? target.el : target.el.nextSibling);
    const order = Array.from(list.children).map((c) => (c as HTMLElement).dataset.id || '').filter(Boolean);
    saveOrder(order);
  });
}

function autoScroll(y: number): void {
  const margin = 80;
  const speed = 14;
  if (y < margin) window.scrollBy({ top: -speed });
  else if (y > window.innerHeight - margin) window.scrollBy({ top: speed });
}

async function saveOrder(order: string[]): Promise<void> {
  orderSaving = true;
  try {
    await sendJSON('PUT', '/api/metrics/order', { order });
    toast(t('admin.orderSaved'), 'ok', 1800);
  } catch (err) {
    fail(err, 'admin.orderSaveFailed');
  } finally {
    orderSaving = false;
    heldSnapshot = null;
    await loadOnce();
  }
}

/* ------------------------------------------------------------------ */
/* Row actions                                                          */
/* ------------------------------------------------------------------ */
function rowRaw(target: HTMLElement): any | null {
  const row = target.closest<HTMLElement>('.admin-row');
  if (!row || !row.dataset.id) return null;
  return rows.get(row.dataset.id)?.raw || null;
}

/**
 * ↑/↓ on a row's handle move the row one place (Home/End to either end), the
 * handle keeping focus; the order is saved once the presses stop.
 */
function moveFromKeyboard(grip: HTMLElement, key: string): void {
  const row = grip.closest<HTMLElement>('.admin-row');
  if (!row || row.parentNode !== list || orderSaving || dragging) return;
  const all = Array.from(list.children) as HTMLElement[];
  const from = all.indexOf(row);
  const to = key === 'ArrowUp' ? from - 1 : key === 'ArrowDown' ? from + 1 : key === 'Home' ? 0 : all.length - 1;
  if (to < 0 || to >= all.length || to === from) return;
  list.insertBefore(row, to < from ? all[to] : all[to].nextSibling);
  grip.focus({ preventScroll: true });
  grip.scrollIntoView({ block: 'nearest' });
  const status = document.getElementById('reorder-status');
  if (status) status.textContent = t('admin.reorder.moved', { name: rows.get(row.dataset.id || '')?.raw?.name || '', i: to + 1, n: all.length });
  window.clearTimeout(reorderTimer);
  reorderTimer = window.setTimeout(() => {
    reorderTimer = 0;
    const order = Array.from(list.children).map((c) => (c as HTMLElement).dataset.id || '').filter(Boolean);
    saveOrder(order);
  }, 700);
}

function wireList(): void {
  list.addEventListener('keydown', (e) => {
    const grip = (e.target as HTMLElement).closest<HTMLElement>('.a-grip');
    if (!grip || e.altKey || e.ctrlKey || e.metaKey || e.shiftKey) return;
    if (e.key !== 'ArrowUp' && e.key !== 'ArrowDown' && e.key !== 'Home' && e.key !== 'End') return;
    e.preventDefault();
    moveFromKeyboard(grip, e.key);
  });
  list.addEventListener('click', async (e) => {
    const target = e.target as HTMLElement;
    const copyBtn = target.closest<HTMLElement>('[data-copy]');
    if (copyBtn) {
      const ok = await copyText(copyBtn.getAttribute('data-copy') || '');
      flashCopied(copyBtn, ok, t('common.copied'), t('common.copyFailed'));
      return;
    }
    const act = target.closest<HTMLElement>('[data-act]');
    if (!act) return;
    const s = rowRaw(act);
    if (!s) return;
    switch (act.dataset.act) {
      case 'install':
        openInstall(s);
        break;
      case 'edit':
        openEdit(s);
        break;
      case 'delete':
        openDelete(s);
        break;
    }
  });
}

/* ------------------------------------------------------------------ */
/* Install commands                                                     */
/* ------------------------------------------------------------------ */
// The server the install dialog is showing.
let installFor: any = null;
const copyTimers = new WeakMap<HTMLElement, number>();

/**
 * Whether agents would reach this server over plain HTTP across a public
 * network: the commands carry this page's address. Loopback, private,
 * link-local and shared (CGNAT, as Tailscale uses) addresses and private
 * names (a name without a dot, .local, .lan, .internal, .home.arpa) are left
 * alone; behind a VPN the note says it can be ignored.
 */
function cleartextPublic(): boolean {
  if (window.location.protocol !== 'http:') return false;
  const h = window.location.hostname.toLowerCase().replace(/^\[|\]$/g, '');
  if (!h.includes('.') && !h.includes(':')) return false;
  if (/(^|\.)(localhost|local|lan|internal|home\.arpa)$/.test(h)) return false;
  const v4 = h.match(/^(\d+)\.(\d+)\.\d+\.\d+$/);
  if (v4) {
    const a = Number(v4[1]);
    const b = Number(v4[2]);
    return !(a === 10 || a === 127 || (a === 172 && b >= 16 && b <= 31) || (a === 192 && b === 168) || (a === 100 && b >= 64 && b <= 127) || (a === 169 && b === 254));
  }
  if (h.includes(':')) return !(h === '::1' || /^f[cd]/.test(h) || /^fe[89ab]/.test(h));
  return true;
}

/** Both commands with the secret masked, or one of them in full (`reveal`). */
function renderInstall(reveal: '' | 'linux' | 'windows' = ''): void {
  const s = installFor;
  if (!s) return;
  const hasSecret = !!(s.secret || sharedSecret);
  (document.getElementById('install-linux') as HTMLElement).textContent = linuxCommand(s, reveal !== 'linux');
  (document.getElementById('install-windows') as HTMLElement).textContent = windowsCommand(s, reveal !== 'windows');
  (document.getElementById('install-secret') as HTMLElement).hidden = !hasSecret;
  (document.getElementById('install-nosecret') as HTMLElement).hidden = hasSecret;
  (document.getElementById('install-cleartext') as HTMLElement).hidden = !cleartextPublic();
}

function openInstall(s: any): void {
  installFor = s;
  const sub = document.getElementById('install-sub');
  if (sub) sub.textContent = `${s.name || s.id} · ID ${s.id}`;
  showError('install-error', '');
  renderInstall();
  modals.install.open();
}

/** "Copy" turns into a green "Copied" with a check for a moment. */
function markCopied(btn: HTMLElement): void {
  const parts = ['.i-copy', '.i-check', '.cmd-copy-text'].map((q) => btn.querySelector<HTMLElement>(q));
  const [copyIcon, checkIcon, label] = parts;
  if (copyIcon) copyIcon.hidden = true;
  if (checkIcon) checkIcon.hidden = false;
  if (label) label.textContent = t('common.copied');
  btn.classList.add('is-copied');
  window.clearTimeout(copyTimers.get(btn));
  copyTimers.set(
    btn,
    window.setTimeout(() => {
      if (copyIcon) copyIcon.hidden = false;
      if (checkIcon) checkIcon.hidden = true;
      if (label) label.textContent = t('common.copy');
      btn.classList.remove('is-copied');
    }, 1600),
  );
}

function setupInstall(): void {
  const root = document.getElementById('install-modal') as HTMLElement;
  root.querySelectorAll<HTMLButtonElement>('.cmd-copy').forEach((btn) => {
    btn.addEventListener('click', async () => {
      const s = installFor;
      if (!s) return;
      const os = btn.dataset.act === 'windows' ? 'windows' : 'linux';
      const ok = await copyText(os === 'windows' ? windowsCommand(s) : linuxCommand(s));
      if (ok) {
        renderInstall();
        showError('install-error', '');
        markCopied(btn);
        return;
      }
      // No clipboard (a plain-HTTP address, a refused permission): show this
      // command in full and select it, so it can be copied by hand.
      renderInstall(os);
      const range = document.createRange();
      range.selectNodeContents(document.getElementById(`install-${os}`) as HTMLElement);
      const sel = window.getSelection();
      sel?.removeAllRanges();
      sel?.addRange(range);
      showError('install-error', t('admin.install.copyFailed'));
    });
  });
}

/* ------------------------------------------------------------------ */
/* Add / edit / delete                                                  */
/* ------------------------------------------------------------------ */
function showError(id: string, msg: string): void {
  const el = document.getElementById(id);
  if (!el) return;
  el.textContent = msg;
  el.hidden = !msg;
}

/**
 * A field the form cannot go without: its border turns red and the message
 * sits right under it, until it is edited. '' clears it.
 */
function fieldError(input: HTMLInputElement, msgId: string, msg: string): void {
  const el = document.getElementById(msgId);
  if (el) {
    el.textContent = msg;
    el.hidden = !msg;
  }
  if (msg) {
    input.setAttribute('aria-invalid', 'true');
    input.focus();
  } else input.removeAttribute('aria-invalid');
}

/** Marks `input` as the one a form-level message is about, until it is edited. */
function markInvalid(input: HTMLInputElement | null): void {
  if (!input) return;
  input.setAttribute('aria-invalid', 'true');
  input.focus();
}

function clearInvalid(form: HTMLFormElement): void {
  form.querySelectorAll('[aria-invalid]').forEach((el) => el.removeAttribute('aria-invalid'));
}

function busy(form: HTMLFormElement, on: boolean): void {
  form.querySelectorAll<HTMLButtonElement>('button[type=submit]').forEach((b) => (b.disabled = on));
}

function setupAdd(): void {
  const form = document.getElementById('add-form') as HTMLFormElement;
  const nameInput = form.elements.namedItem('name') as HTMLInputElement;
  const m = modals.add;
  document.getElementById('add-btn')?.addEventListener('click', () => {
    form.reset();
    showError('add-error', '');
    fieldError(nameInput, 'add-name-error', '');
    m.open();
  });
  nameInput.addEventListener('input', () => fieldError(nameInput, 'add-name-error', ''));
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    showError('add-error', '');
    const name = nameInput.value.trim();
    if (!name) {
      fieldError(nameInput, 'add-name-error', t('admin.form.nameRequired'));
      return;
    }
    busy(form, true);
    try {
      let existing: any[] = systems;
      try {
        existing = await getJSON<any[]>('/api/metrics');
      } catch {}
      let max = 0;
      (Array.isArray(existing) ? existing : []).forEach((s) => {
        const m2 = String(s.id || '').match(/\d+/);
        if (m2) max = Math.max(max, parseInt(m2[0], 10));
      });
      const id = String(max + 1);
      await sendJSON('POST', '/api/metrics', {
        id,
        name,
        cpu: 0,
        memory: 0,
        disk: 0,
        net_in_mb_s: 0,
        net_out_mb_s: 0,
        agent_version: '1.0.0',
        alert: false,
      });
      m.close();
      toast(t('admin.added'), 'ok');
      // The next step is installing its agent: offer the commands as soon as
      // the add dialog has finished closing (it hands focus back as it goes).
      await Promise.all([loadOnce(), new Promise((resolve) => window.setTimeout(resolve, 200))]);
      openInstall(rows.get(id)?.raw || { id, name });
    } catch (err) {
      if (err instanceof HttpError && err.status === 401) return redirectToLogin('/admin');
      showError('add-error', t('admin.form.addFailed', { msg: errorText(err) }));
    } finally {
      busy(form, false);
    }
  });
}

function openEdit(s: any): void {
  const form = document.getElementById('edit-form') as HTMLFormElement;
  (form.elements.namedItem('id') as HTMLInputElement).value = String(s.id);
  (form.elements.namedItem('name') as HTMLInputElement).value = s.name || '';
  (form.elements.namedItem('tags') as HTMLInputElement).value = Array.isArray(s.tags) ? s.tags.join(getLang() === 'zh' ? '，' : ', ') : '';
  (form.elements.namedItem('show_on_home') as HTMLInputElement).checked = s.hide_on_home !== true;
  (form.elements.namedItem('show_tcping') as HTMLInputElement).checked = s.hide_tcping !== true;
  (form.elements.namedItem('send_alerts') as HTMLInputElement).checked = s.mute_alerts !== true;
  const idLabel = document.getElementById('edit-id-label');
  if (idLabel) idLabel.textContent = `ID ${s.id}`;
  showError('edit-error', '');
  fieldError(form.elements.namedItem('name') as HTMLInputElement, 'edit-name-error', '');
  modals.edit.open();
}

function setupEdit(): void {
  const form = document.getElementById('edit-form') as HTMLFormElement;
  const nameInput = form.elements.namedItem('name') as HTMLInputElement;
  nameInput.addEventListener('input', () => fieldError(nameInput, 'edit-name-error', ''));
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    showError('edit-error', '');
    const id = (form.elements.namedItem('id') as HTMLInputElement).value.trim();
    const name = nameInput.value.trim();
    const tagsRaw = (form.elements.namedItem('tags') as HTMLInputElement).value;
    if (!id) return;
    if (!name) {
      fieldError(nameInput, 'edit-name-error', t('admin.form.nameRequired'));
      return;
    }
    // Commas as either keyboard types them, and 、: a Chinese input method
    // gives 「，」, which would otherwise make 「生产，数据库」 one tag.
    const tags = tagsRaw.split(/[,，、]/).map((x) => x.trim()).filter(Boolean);
    busy(form, true);
    try {
      await sendJSON('POST', '/api/metrics', {
        id,
        name,
        cpu: 0,
        memory: 0,
        disk: 0,
        net_in_mb_s: 0,
        net_out_mb_s: 0,
        agent_version: '1.0.0',
        alert: false,
        tags,
        hide_on_home: !(form.elements.namedItem('show_on_home') as HTMLInputElement).checked,
        hide_tcping: !(form.elements.namedItem('show_tcping') as HTMLInputElement).checked,
        mute_alerts: !(form.elements.namedItem('send_alerts') as HTMLInputElement).checked,
      });
      modals.edit.close();
      toast(t('admin.updated'), 'ok');
      await loadOnce();
    } catch (err) {
      if (err instanceof HttpError && err.status === 401) return redirectToLogin('/admin');
      showError('edit-error', t('admin.form.updateFailed', { msg: errorText(err) }));
    } finally {
      busy(form, false);
    }
  });
}

let pendingDelete: any = null;
function openDelete(s: any): void {
  pendingDelete = s;
  const txt = document.getElementById('delete-text');
  if (txt) txt.textContent = t('admin.deleteModal.desc', { name: s.name || s.id });
  modals.delete.open();
}

function setupDelete(): void {
  const btn = document.getElementById('delete-confirm') as HTMLButtonElement;
  btn.addEventListener('click', async () => {
    if (!pendingDelete) return;
    const id = String(pendingDelete.id);
    btn.disabled = true;
    const label = btn.textContent;
    btn.textContent = t('common.deleting');
    try {
      await sendJSON('DELETE', `/api/metrics/${encodeURIComponent(id)}`);
      modals.delete.close();
      toast(t('admin.deleted'), 'ok');
      pendingDelete = null;
      await loadOnce();
    } catch (err) {
      fail(err, 'admin.deleteFailed');
    } finally {
      btn.disabled = false;
      btn.textContent = label;
    }
  });
}

/* ------------------------------------------------------------------ */
/* Settings                                                             */
/* ------------------------------------------------------------------ */
type STab = 'general' | 'display' | 'privacy' | 'tcping' | 'alerts';
let stab: STab = 'general';
let navbarCfg: any = {};
let privacyCfg: any = {};
let pendingShareToken = '';
let pendingShareSeconds = 0;
let secretPending = false;
// The shared secret in the general tab: the field shows dots until its eye is
// pressed (as the install dialog does), so a screen shared or watched does
// not give it away; copying and saving take this value, never the field's.
let secretValue = '';
let secretShown = false;

function showSecret(show: boolean): void {
  const shown = (secretShown = show && !!secretValue);
  $('s-secret').value = shown ? secretValue : secretValue ? '••••' : '';
  const eye = document.getElementById('s-secret-show') as HTMLButtonElement;
  (eye.querySelector('.i-show') as HTMLElement).hidden = shown;
  (eye.querySelector('.i-hide') as HTMLElement).hidden = !shown;
  eye.disabled = !secretValue;
  eye.setAttribute('data-i18n-title', shown ? 'settings.secretHide' : 'settings.secretShow');
  applyI18n(eye.parentElement as HTMLElement);
}

function $(id: string): HTMLInputElement {
  return document.getElementById(id) as HTMLInputElement;
}

function showSTab(tab: STab): void {
  stab = tab;
  document.querySelectorAll<HTMLElement>('[data-stab]').forEach((b) => b.setAttribute('aria-selected', String(b.dataset.stab === tab)));
  document.querySelectorAll<HTMLElement>('[data-spanel]').forEach((p) => (p.hidden = p.dataset.spanel !== tab));
  showError('settings-error', '');
  document.querySelectorAll('#settings-modal [aria-invalid]').forEach((el) => el.removeAttribute('aria-invalid'));
  document.querySelectorAll('#settings-modal .field-hint.is-error').forEach((el) => el.classList.remove('is-error'));
}

function randomToken(len: number, chars: string): string {
  const bytesArr = new Uint8Array(len);
  crypto.getRandomValues(bytesArr);
  let out = '';
  for (let i = 0; i < len; i++) out += chars[bytesArr[i] % chars.length];
  return out;
}

/** Mirrors maxTCPingTargets on the server and the agent's cap. */
const MAX_TCPING_TARGETS = 64;

function targetRow(target: { name: string; address: string } = { name: '', address: '' }): HTMLElement {
  const div = document.createElement('div');
  div.className = 'target-row';
  div.innerHTML = `
    <input class="input input-sm t-name" data-i18n-placeholder="tcping.targetName" value="${attr(target.name)}" />
    <input class="input input-sm t-addr mono" placeholder="8.8.8.8:53" value="${attr(target.address)}" />
    <button type="button" class="btn btn-sm t-remove" title="${attr(t('tcping.remove'))}" aria-label="${attr(t('tcping.remove'))}">${icon('x', 13)}</button>`;
  div.querySelector('.t-remove')?.addEventListener('click', () => div.remove());
  applyI18n(div);
  return div;
}

/** Share links only matter in privacy mode: off, no new link can be made and the
 *  panel says why. A link that exists can still be copied or revoked. */
function syncShareEnabled(): void {
  const on = $('s-privacy').checked;
  (document.getElementById('s-share-new') as HTMLFieldSetElement).disabled = !on;
  (document.getElementById('s-share-off') as HTMLElement).hidden = on;
  // A resting field is not wrong: drop its mark and the message that came with it.
  if (!on && $('s-share-hours').hasAttribute('aria-invalid')) {
    $('s-share-hours').removeAttribute('aria-invalid');
    showError('settings-error', '');
  }
}

function renderShareState(cfg: any): void {
  const wrap = document.getElementById('s-share-current') as HTMLElement;
  const link = $('s-share-link');
  const exp = document.getElementById('s-share-expires') as HTMLElement;
  const token = cfg.share_token || '';
  // Nothing to revoke until there is a link.
  (document.getElementById('s-share-revoke') as HTMLElement).hidden = !token;
  if (!token) {
    wrap.hidden = true;
    link.value = '';
    exp.textContent = '';
    return;
  }
  wrap.hidden = false;
  link.value = `${window.location.origin}/?token=${token}`;
  if (cfg.token_expires) {
    const expires = new Date(cfg.token_expires);
    const serverNow = cfg.server_time ? new Date(cfg.server_time) : new Date();
    const expired = cfg.token_expired === true || expires.getTime() - serverNow.getTime() <= 1000;
    exp.textContent = expired ? t('privacy.expired') : t('privacy.expires', { when: dateTime(expires) });
    exp.className = `field-hint ${expired ? 'text-[var(--crit)]' : ''}`;
  } else {
    exp.textContent = '';
  }
}

type SettingsData = [any, any, any, any];
// The settings as last fetched: fetched once when the page loads, so the
// dialog opens with its values in place instead of filling in a moment later.
let settingsCache: SettingsData | null = null;
// Whether the admin has changed anything since the dialog opened; a fresh
// copy arriving after that must not overwrite what they typed.
let settingsEdited = false;
// Which parts (site, privacy, TCPing, alerts) the form holds as the server
// has them. A part never read cannot be saved: its form shows defaults, and
// saving those would wipe what is stored (alert channels and their
// credentials above all).
let settingsLoaded = [false, false, false, false];
const SETTINGS_URLS = ['/api/navbar/config', '/api/privacy/config', '/api/tcping/config', '/api/admin/alerts'];

async function fetchSettings(): Promise<SettingsData> {
  const prev = settingsCache;
  // A part that fails to load keeps the copy read before, if any.
  const data = (await Promise.all(
    SETTINGS_URLS.map((url, i) =>
      getJSON(url).catch((err) => {
        if (err instanceof HttpError && err.status === 401) throw err;
        return prev ? prev[i] : null;
      }),
    ),
  )) as SettingsData;
  settingsCache = data;
  if (data[0] && data[0].shared_secret) sharedSecret = data[0].shared_secret;
  return data;
}

function fillSettings([nav, priv, tcp, alerts]: SettingsData): void {
  settingsLoaded = [nav, priv, tcp, alerts].map((x) => x != null);
  if (nav) {
    navbarCfg = nav;
    secretPending = false;
    $('s-text').value = navbarCfg.text || 'Pulse-DS';
    $('s-logo').value = navbarCfg.logo || '';
    secretValue = navbarCfg.shared_secret || '';
    showSecret(false);
    $('s-secret').classList.remove('border-[var(--warn)]');
    (document.getElementById('s-secret-note') as HTMLElement).hidden = true;
    $('s-show-cards').checked = navbarCfg.hide_cards !== true;
    $('s-show-tags').checked = navbarCfg.hide_tags !== true;
    $('s-show-traffic').checked = navbarCfg.show_traffic === true;
  }

  if (priv) {
    privacyCfg = priv;
    pendingShareToken = privacyCfg.share_token || '';
    pendingShareSeconds = 0;
    $('s-privacy').checked = privacyCfg.enabled === true;
    syncShareEnabled();
    $('s-share-hours').value = String(Math.max(1, Math.round((Number(privacyCfg.expires_in_seconds) || 3600) / 3600)));
    renderShareState(privacyCfg);
  }

  if (tcp) {
    $('s-tcp-interval').value = String(Number(tcp.interval_secs) || 60);
    const container = document.getElementById('s-tcp-targets') as HTMLElement;
    container.innerHTML = '';
    let targets: any[] = Array.isArray(tcp.targets) ? tcp.targets : [];
    if (targets.length && typeof targets[0] === 'string') targets = targets.map((a) => ({ name: a, address: a }));
    if (!targets.length) container.appendChild(targetRow());
    targets.forEach((x) => container.appendChild(targetRow(x)));
  }

  if (alerts) fillAlerts(alerts);
}

function collectNavbar(): any {
  return {
    text: $('s-text').value.trim() || 'Pulse-DS',
    logo: $('s-logo').value.trim(),
    shared_secret: secretValue,
    show_traffic: $('s-show-traffic').checked,
    hide_tags: !$('s-show-tags').checked,
    hide_cards: !$('s-show-cards').checked,
  };
}

async function saveSettings(): Promise<void> {
  const btn = document.getElementById('settings-save') as HTMLButtonElement;
  btn.disabled = true;
  const label = btn.textContent;
  btn.textContent = t('common.saving');
  showError('settings-error', '');
  try {
    const part = stab === 'privacy' ? 1 : stab === 'tcping' ? 2 : stab === 'alerts' ? 3 : 0;
    if (!settingsLoaded[part]) {
      showError('settings-error', t('settings.notLoaded'));
      return;
    }
    if (stab === 'general' || stab === 'display') {
      await sendJSON('POST', '/api/navbar/config', collectNavbar());
      modals.settings.close();
      // The page reloads to take on the new name and icon, and says "saved"
      // once it is back: a toast shown now would last 0.3 s.
      try {
        sessionStorage.setItem(SAVED_KEY, '1');
      } catch {
        toast(t('settings.saved'), 'ok');
      }
      window.setTimeout(() => window.location.reload(), 300);
      return;
    }
    if (stab === 'privacy') {
      const payload: any = {
        enabled: $('s-privacy').checked,
        share_token: pendingShareToken,
        expires_in_seconds: pendingShareSeconds,
      };
      if (!(pendingShareSeconds > 0) && privacyCfg.token_expires) payload.token_expires = privacyCfg.token_expires;
      const res = await sendJSON('POST', '/api/privacy/config', payload);
      if (res && res.config) {
        privacyCfg = res.config;
        pendingShareSeconds = 0;
        renderShareState(privacyCfg);
      }
      toast(t('settings.saved'), 'ok');
      modals.settings.close();
      fetchSettings().catch(() => {});
      return;
    }
    if (stab === 'tcping') {
      // The server takes 5–86400 s and at most 64 targets (agents probe no
      // more): say so here rather than with its English error text.
      const raw = $('s-tcp-interval').value.trim();
      const interval = raw === '' ? 60 : Number(raw);
      if (!Number.isInteger(interval) || interval < 5 || interval > 86400) {
        showError('settings-error', t('tcping.intervalRange'));
        $('s-tcp-interval').focus();
        return;
      }
      const targets: Array<{ name: string; address: string }> = [];
      document.querySelectorAll<HTMLElement>('#s-tcp-targets .target-row').forEach((r) => {
        const name = (r.querySelector('.t-name') as HTMLInputElement).value.trim();
        const address = (r.querySelector('.t-addr') as HTMLInputElement).value.trim();
        if (address) targets.push({ name: name || address, address });
      });
      if (targets.length > MAX_TCPING_TARGETS) {
        showError('settings-error', t('tcping.tooManyTargets', { n: MAX_TCPING_TARGETS }));
        return;
      }
      await sendJSON('POST', '/api/tcping/config', { targets, interval_secs: interval });
      toast(t('settings.saved'), 'ok');
      modals.settings.close();
      fetchSettings().catch(() => {});
      return;
    }
    if (stab === 'alerts') {
      // A wrong field is marked in place; nothing else to say then.
      if (!(await saveAlerts())) return;
      toast(t('settings.saved'), 'ok');
      modals.settings.close();
      fetchSettings().catch(() => {});
    }
  } catch (err) {
    if (err instanceof HttpError && err.status === 401) return redirectToLogin('/admin');
    showError('settings-error', t('settings.saveFailed', { msg: errorText(err) }));
  } finally {
    btn.disabled = false;
    btn.textContent = label;
  }
}

/** The settings dialog, at the part the menu named. */
async function openSettings(tab: STab): Promise<void> {
  showSTab(tab);
  const cached = settingsCache;
  if (cached) fillSettings(cached);
  settingsEdited = false;
  modals.settings.open();
  try {
    const fresh = await fetchSettings();
    if (modals.settings.isOpen && (!cached || !settingsEdited)) fillSettings(fresh);
  } catch (err) {
    fail(err, 'settings.saveFailed');
  }
}

function setupSettings(): void {
  // Typing, toggling, adding or removing a target, regenerating: anything but
  // switching tabs or closing counts as editing.
  const settingsRoot = document.getElementById('settings-modal') as HTMLElement;
  const edited = () => (settingsEdited = true);
  settingsRoot.addEventListener('input', edited);
  settingsRoot.addEventListener('change', edited);
  settingsRoot.addEventListener('click', (e) => {
    if (!(e.target as HTMLElement).closest('[data-stab], [data-modal-close], #settings-save, #s-secret-show, #s-secret-copy')) edited();
  });
  document.querySelectorAll<HTMLElement>('[data-stab]').forEach((b) => b.addEventListener('click', () => showSTab(b.dataset.stab as STab)));
  document.getElementById('settings-save')?.addEventListener('click', saveSettings);

  document.getElementById('s-secret-show')?.addEventListener('click', () => showSecret(!secretShown));
  document.getElementById('s-secret-copy')?.addEventListener('click', async (e) => {
    const btn = e.currentTarget as HTMLElement;
    const ok = await copyText(secretValue);
    flashCopied(btn, ok, t('common.copied'), t('common.copyFailed'));
    // No clipboard (a plain-HTTP address, a refused permission): show the
    // secret and select it, so it can be copied by hand.
    if (!ok && secretValue) {
      showSecret(true);
      $('s-secret').focus();
      $('s-secret').select();
    }
  });
  document.getElementById('s-secret-regen')?.addEventListener('click', () => modals.regen.open());
  document.getElementById('regen-confirm')?.addEventListener('click', () => {
    settingsEdited = true;
    modals.regen.close();
    secretValue = randomToken(12, 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_');
    showSecret(secretShown);
    $('s-secret').classList.add('border-[var(--warn)]');
    secretPending = true;
    const note = document.getElementById('s-secret-note') as HTMLElement;
    note.textContent = t('settings.regenerated');
    note.hidden = false;
  });

  $('s-privacy').addEventListener('change', syncShareEnabled);
  $('s-share-hours').addEventListener('input', () => $('s-share-hours').removeAttribute('aria-invalid'));
  document.getElementById('s-share-generate')?.addEventListener('click', () => {
    const hours = parseInt($('s-share-hours').value || '1', 10);
    if (!(hours >= 1 && hours <= 720)) {
      showError('settings-error', t('privacy.invalidHours'));
      markInvalid($('s-share-hours'));
      return;
    }
    $('s-share-hours').removeAttribute('aria-invalid');
    showError('settings-error', '');
    pendingShareToken = randomToken(32, 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789');
    pendingShareSeconds = hours * 3600;
    const est = new Date(Date.now() + pendingShareSeconds * 1000);
    renderShareState({ share_token: pendingShareToken, token_expires: est.toISOString(), server_time: new Date().toISOString() });
    const exp = document.getElementById('s-share-expires') as HTMLElement;
    exp.textContent = t('privacy.expiresPending', { when: dateTime(est) });
  });
  document.getElementById('s-share-revoke')?.addEventListener('click', () => {
    pendingShareToken = '';
    pendingShareSeconds = 0;
    renderShareState({});
  });
  document.getElementById('s-share-copy')?.addEventListener('click', async (e) => {
    const ok = await copyText($('s-share-link').value);
    flashCopied(e.currentTarget as HTMLElement, ok, t('common.copied'), t('common.copyFailed'));
  });
  document.getElementById('s-tcp-add')?.addEventListener('click', () => {
    const c = document.getElementById('s-tcp-targets') as HTMLElement;
    const row = targetRow();
    c.appendChild(row);
    (row.querySelector('.t-name') as HTMLInputElement)?.focus();
  });
  setupAlerts();
}

/* ------------------------------------------------------------------ */
/* Password / backup / logout / refresh                                 */
/* ------------------------------------------------------------------ */
let openPassword: () => void = () => {};

function setupPassword(): void {
  const form = document.getElementById('password-form') as HTMLFormElement;
  const field = (name: string) => form.elements.namedItem(name) as HTMLInputElement;
  // The length rule is already written under the field: when it is broken,
  // that line turns red instead of being repeated under the form.
  const hint = document.getElementById('pw-new-hint') as HTMLElement;
  openPassword = () => {
    form.reset();
    clearInvalid(form);
    hint.classList.remove('is-error');
    showError('password-error', '');
    modals.password.open();
  };
  form.addEventListener('input', (e) => {
    (e.target as HTMLElement).removeAttribute('aria-invalid');
    if (e.target === field('new')) hint.classList.remove('is-error');
  });
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    clearInvalid(form);
    hint.classList.remove('is-error');
    showError('password-error', '');
    const cur = field('current').value.trim();
    const nw = field('new').value.trim();
    const cf = field('confirm').value.trim();
    const empty = ['current', 'new', 'confirm'].find((n) => !field(n).value.trim());
    if (empty) {
      markInvalid(field(empty));
      return showError('password-error', t('password.fill'));
    }
    if (nw.length < 6) {
      hint.classList.add('is-error');
      return markInvalid(field('new'));
    }
    if (new TextEncoder().encode(nw).length > 128) {
      markInvalid(field('new'));
      return showError('password-error', t('password.tooLong'));
    }
    if (nw !== cf) {
      markInvalid(field('confirm'));
      return showError('password-error', t('password.mismatch'));
    }
    busy(form, true);
    try {
      const res = await sendJSON('POST', '/api/auth/change-password', { currentPassword: cur, newPassword: nw });
      if (!res || res.success !== true) throw new Error(t('common.error'));
      modals.password.close();
      toast(t('password.changed'), 'ok');
    } catch (err) {
      // The endpoint answers a wrong current password with 401 too; an expired
      // session is told apart by its own message.
      if (err instanceof HttpError && err.status === 401 && /current password/i.test(err.body)) {
        markInvalid(field('current'));
        showError('password-error', t('password.wrongCurrent'));
      } else if (err instanceof HttpError && err.status === 401) {
        redirectToLogin('/admin');
      } else {
        showError('password-error', t('password.failed', { msg: errorText(err) }));
      }
    } finally {
      busy(form, false);
    }
  });
}

const downloading = new Set<string>();

/**
 * Download a file only an admin may have (the header carries the token, so
 * a plain link cannot): saved under the name the server gives it, or under
 * `fallback`.
 */
async function download(path: string, fallback: string, failKey: string): Promise<void> {
  const token = adminToken();
  if (!token) return redirectToLogin('/admin');
  if (downloading.has(path)) return;
  downloading.add(path);
  try {
    const res = await fetch(apiBase() + path, { headers: { Authorization: 'Bearer ' + token } });
    if (res.status === 401) return redirectToLogin('/admin');
    if (!res.ok) throw new HttpError(res.status, '');
    const disp = res.headers.get('Content-Disposition') || '';
    const m = disp.match(/filename=([^;]+)/);
    const filename = m && m[1] ? m[1].replace(/^"|"$/g, '').trim() : fallback;
    const blob = await res.blob();
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = filename;
    document.body.appendChild(a);
    a.click();
    a.remove();
    window.setTimeout(() => URL.revokeObjectURL(url), 30000);
  } catch (err) {
    toast(t(failKey, { msg: errorText(err) }), 'err', 5000);
  } finally {
    downloading.delete(path);
  }
}

function stamp(): string {
  const pad = (n: number) => (n < 10 ? '0' + n : String(n));
  const d = new Date();
  return `${d.getUTCFullYear()}${pad(d.getUTCMonth() + 1)}${pad(d.getUTCDate())}T${pad(d.getUTCHours())}${pad(d.getUTCMinutes())}${pad(d.getUTCSeconds())}Z`;
}

/** The database, as the server names it. */
function runBackup(): Promise<void> {
  return download('/api/admin/backup', `pulse-backup-${stamp()}.db`, 'admin.backupFailed');
}

/** Every server's hardware as a spreadsheet (CSV), in the page's language. */
function runInventory(): Promise<void> {
  return download(`/api/admin/inventory?lang=${getLang()}`, `pulse-ds-inventory-${stamp().slice(0, 8)}.csv`, 'admin.inventoryFailed');
}

async function logout(): Promise<void> {
  // End the session on the server too, so its token stops working at once;
  // sign out here even when the server cannot be reached.
  const { url, init } = authed('/api/auth/logout', { method: 'POST', keepalive: true, signal: AbortSignal.timeout(3000) });
  await fetch(url, init).catch(() => {});
  clearAdminToken();
  window.location.href = '/login?redirect=' + encodeURIComponent('/admin');
}

/** The console's menu: each part of the settings, the event log, the downloads, the password, signing out. */
function setupMenu(): void {
  const btn = document.getElementById('settings-btn');
  const menu = document.getElementById('admin-menu');
  if (!btn || !menu) return;
  menuButton(btn, menu, (item) => {
    const what = item.dataset.menu || '';
    if (what === 'general' || what === 'display' || what === 'privacy' || what === 'tcping' || what === 'alerts') openSettings(what);
    else if (what === 'events') openEvents();
    else if (what === 'inventory') runInventory();
    else if (what === 'backup') runBackup();
    else if (what === 'password') openPassword();
    else if (what === 'logout') logout();
  });
}

function setupMisc(): void {
  const refresh = document.getElementById('refresh-btn') as HTMLButtonElement;
  refresh?.addEventListener('click', async () => {
    if (refresh.disabled) return;
    refresh.disabled = true;
    refresh.querySelector('svg')?.classList.add('animate-spin-smooth');
    try {
      await loadOnce();
    } finally {
      window.setTimeout(() => {
        refresh.disabled = false;
        refresh.querySelector('svg')?.classList.remove('animate-spin-smooth');
      }, 500);
    }
  });
}

/* ------------------------------------------------------------------ */
/* SSE                                                                  */
/* ------------------------------------------------------------------ */
let sessionLostHandled = false;
async function sessionLost(): Promise<void> {
  if (sessionLostHandled) return;
  sessionLostHandled = true;
  try {
    const token = adminToken() || '';
    const res = await fetch(apiBase() + '/api/auth/verify', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ token }),
    });
    const d = res.ok ? await res.json() : { valid: false };
    if (d && d.valid) {
      sessionLostHandled = false;
      sse?.connect();
      return;
    }
  } catch {}
  redirectToLogin('/admin');
}

function startStream(): void {
  let pending: any[] | null = null;
  let timer: number | null = null;
  sse = new SSEClient({
    onUpdate: (u) => {
      if (!u || typeof u !== 'object') return;
      if (u.type === 'metric_updated') {
        if (u.view === 'public') {
          sessionLost();
          return;
        }
        if (Array.isArray(u.systems)) {
          pending = u.systems;
          if (timer) return;
          timer = window.setTimeout(() => {
            timer = null;
            const l = pending;
            pending = null;
            if (l) ingest(l);
          }, 80);
        } else loadOnce();
      } else if (u.type === 'metric_deleted') {
        loadOnce();
      }
    },
  });
  sse.connect();
  window.setTimeout(() => {
    if (!rendered) loadOnce();
  }, 2500);
}

/* ------------------------------------------------------------------ */
/* Boot                                                                 */
/* ------------------------------------------------------------------ */
async function boot(): Promise<void> {
  list = document.getElementById('admin-list') as HTMLElement;
  applyI18n(document);
  const ok = await gate();
  if (!ok) return;

  ['add', 'edit', 'delete', 'install', 'settings', 'regen', 'password', 'events'].forEach((k) => {
    modals[k] = new Modal(document.getElementById(`${k}-modal`) as HTMLElement);
  });
  wireList();
  // Also brings the agent secret for the install commands.
  fetchSettings().catch(() => {});
  setupAdd();
  setupEdit();
  setupDelete();
  setupInstall();
  setupSettings();
  setupPassword();
  setupEvents(modals.events);
  setupMenu();
  setupMisc();
  startStream();

  window.addEventListener('pulse:lang', () => {
    rows.clear();
    list.innerHTML = '';
    paint();
    applyI18n(document);
    relabelAlerts();
    relabelEvents();
  });
  window.addEventListener('beforeunload', () => sse?.close());

  // Appear complete: give the first list a moment rather than show a
  // "Loading…" line that the rows then replace.
  await Promise.race([firstList, new Promise((resolve) => window.setTimeout(resolve, 1000))]);
  revealPage();
  let saved = false;
  try {
    saved = sessionStorage.getItem(SAVED_KEY) === '1';
    sessionStorage.removeItem(SAVED_KEY);
  } catch {}
  if (saved) toast(t('settings.saved'), 'ok');
}

if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', boot);
else boot();
