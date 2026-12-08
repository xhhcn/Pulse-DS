/** One server row (a table row, a card or a phone row): render and patch in place. */
import { esc, attr } from '../core/dom';
import { clampPct, fullStamp, pct, sinceShort, speedMiB, uptimeLong, uptimeShort } from '../core/format';
import { countryCode, flagHtml, icon, locationName, locationTitle, osMarkHtml } from '../core/icons';
import { getLang, t } from '../core/i18n';
import type { HealthKey, Server } from './state';

/** Beszel's four steps: under 70 %, 70–80 %, 80–90 %, 90 % and over. */
export function fillClass(v: number, online: boolean): string {
  if (!online) return 'fill-off';
  if (v >= 90) return 'fill-crit';
  if (v >= 80) return 'fill-high';
  if (v >= 70) return 'fill-mid';
  return 'fill-ok';
}

export function healthPill(s: Server, _size: 'sm' | 'md' = 'sm'): string {
  const k: HealthKey = s.health;
  if (!k) return `<span class="health-text health-unknown" title="${attr(t('dash.stat.noHardware'))}">—</span>`;
  const cls = k === 'ok' ? 'health-ok' : k === 'warn' ? 'health-warn' : k === 'critical' ? 'health-crit' : 'health-unknown';
  const n = s.issues.length;
  const label = k === 'ok' ? t('health.ok') : k === 'unknown' ? t('health.unknown') : n === 1 ? t('health.issue') : t('health.issues', { n });
  const title = [k === 'warn' ? t('health.warn') : k === 'critical' ? t('health.critical') : '', ...s.issues].filter(Boolean).join('\n');
  return `<span class="health-text ${cls}" title="${attr(title)}">${esc(label)}</span>`;
}

/**
 * A reading's name inside its cell (.m-label): out of sight in the table
 * (its heading names it), shown on a card and a phone. `short`, when it
 * differs, is what a phone row under 390 px shows instead (.m-short: "Mem"
 * beside an "88.8%" fits a third of that row, "Memory" does not); the full
 * name stays there for screen readers.
 */
function label(text: string, short = ''): string {
  if (!short || short === text) return `<span class="m-label"><span>${esc(text)}</span></span>`;
  return `<span class="m-label"><span class="m-full">${esc(text)}</span><span class="m-short" aria-hidden="true">${esc(short)}</span></span>`;
}

/** The bar's width: whole percents, as in Beszel (see patchRow for its easing). */
function barWidth(v: number): number {
  return Math.max(0, Math.min(100, Math.round(v)));
}

/**
 * A fill that shows at all (a figure of "0.5%" or more, as pct() writes it,
 * so two rows that read the same look the same) is drawn at least as wide
 * as its bar is tall (.meter-fill.is-nonzero): a dot, not a sliver cut by
 * the track's round end. Every bar with a reading uses it: the list, a
 * card, a phone row, the dialog, the hardware tab.
 */
export function fillShows(v: number): boolean {
  return Number(clampPct(v).toFixed(1)) >= 0.5;
}

// A host that has never reported has no readings, only zero-filled defaults:
// show a dash and an empty track rather than "0.0%" that looks measured.
function meter(field: string, name: string, v: number, s: Server, short = ''): string {
  const shown = s.reported ? pct(v) : '—';
  const width = s.reported ? barWidth(v) : 0;
  return `${label(name, short)}<div class="meter"><span class="meter-val" data-f="${field}-val">${shown}</span><div class="meter-track"><div class="meter-fill ${fillClass(v, s.online)}${s.reported && fillShows(v) ? ' is-nonzero' : ''}" data-f="${field}-fill" style="width:${width}%"></div></div></div>`;
}

function netHtml(s: Server): string {
  if (!s.reported) return '<span class="t-3">—</span>';
  return `<span class="net-dir"><span aria-hidden="true">↓</span><span class="sr-only">${esc(t('detail.download'))}</span><span data-f="net-in">${esc(speedMiB(s.netIn))}</span></span><span class="net-dir"><span aria-hidden="true">↑</span><span class="sr-only">${esc(t('detail.upload'))}</span><span data-f="net-out">${esc(speedMiB(s.netOut))}</span></span>`;
}

// What the uptime slot says: the uptime while online; for a host that went
// offline, how long ago it last reported ("离线 3 小时") — its last uptime no
// longer describes anything running; nothing for a host that never reported.
function uptimeState(s: Server, zh: boolean): { text: string; title: string } {
  if (!s.reported) return { text: '', title: '' };
  if (s.online) return { text: uptimeShort(s.uptime, zh), title: uptimeLong(s.uptime, zh) };
  const since = sinceShort(s.updatedAt, zh);
  const at = Date.parse(s.updatedAt);
  return {
    text: since ? t('dash.offlineFor', { t: since }) : t('common.offline'),
    title: Number.isFinite(at) && at > 0 ? t('dash.lastReport', { t: fullStamp(new Date(at)) }) : '',
  };
}

/**
 * The location: its flag and the country's name in the page's language
 * (「德国」, "Germany"), whether the agent reported a code ("DE") or a name
 * ("Germany"); a location that names no country stays as given. A row (the
 * table, a phone row) shows the flag with the country's ISO code, so
 * look-alike flags (NL and LU, ID and MC, RO and TD) and a reader who cannot
 * tell their colours apart still get it right; a card shows the flag alone;
 * the dialog's head shows the name. The name stays for screen readers and
 * the tooltip gives both ("德国 (DE)").
 */
export function locationHtml(s: Server): string {
  if (!s.location) return '<span class="t-3">—</span>';
  const lang = getLang() === 'zh' ? 'zh-CN' : 'en';
  const flag = flagHtml(s.location);
  const code = flag ? countryCode(s.location) : null;
  return `<span class="loc${flag ? ' has-flag' : ''}" title="${attr(locationTitle(s.location, lang))}">${flag}<span class="loc-text">${esc(locationName(s.location, lang))}</span>${code ? `<span class="loc-code" aria-hidden="true">${esc(code)}</span>` : ''}</span>`;
}

/**
 * The release in a system's name, as short as a row needs it: "12" for
 * "Debian 12", "24.04" for "Ubuntu 24.04.1 LTS", "15.7" for "macOS Sequoia
 * 15.7.4", "2022" for "Windows Server 2022 Datacenter", "3.20" for "Alpine
 * Linux v3.20". "" when the name has none (an agent before 1.1.2 sends
 * "Debian" alone; a rolling distribution has none) or only a snapshot date.
 */
export function osRelease(os: string): string {
  const m = /(?:^|[\s(])v?(\d{1,4}(?:\.\d+){0,3})(?=$|[\s),-])/i.exec(os);
  return m ? m[1].split('.').slice(0, 2).join('.') : '';
}

/**
 * The system: its mark (a plain monitor when it is not a known one) and its
 * name. A row shows the mark with the release, the part of the name a list
 * of hosts is read for (which of them are past their support); the mark
 * says the rest. The tooltip and the dialog's head give the whole name.
 */
export function osHtml(s: Server): string {
  if (!s.osIcon && !s.os) return '<span class="t-3">—</span>';
  const rel = osRelease(s.os);
  return `<span class="os" title="${attr(s.os)}">${osMarkHtml(s.os, s.osIcon)}<span class="os-text">${esc(s.os || '—')}</span>${rel ? `<span class="os-rel" aria-hidden="true">${esc(rel)}</span>` : ''}</span>`;
}

// Everything the phone row's meta line depends on, so a patch rewrites it
// only when something it shows has changed (the offline duration included).
function metaKey(s: Server): string {
  const zh = getLang() === 'zh';
  return [s.os, s.osIcon, s.location, s.reported, s.online, s.online ? s.uptime : uptimeState(s, zh).text].join('|');
}

function metaHtml(s: Server): string {
  // The phone row's meta line: only the facts the host has reported, so a
  // system that never connected does not show a row of dashes.
  const zh = getLang() === 'zh';
  const when = !s.reported ? '' : s.online ? uptimeLong(s.uptime, zh) : uptimeState(s, zh).text;
  // One line on every row, in the table's order: the flag with the
  // country's code, the system's mark with its release, then the uptime.
  const parts = [
    s.location ? `<span class="meta-loc">${locationHtml(s)}</span>` : '',
    s.os || s.osIcon ? `<span class="meta-os">${osHtml(s)}</span>` : '',
    when ? `<span class="meta-up">${esc(when)}</span>` : '',
  ];
  return parts.filter(Boolean).join('');
}

/** A host's state: online, offline, or never reached by its agent. */
export function statusOf(s: Server): { dot: string; label: string } {
  if (!s.reported) return { dot: 'dot-wait', label: t('dash.status.pending') };
  return s.online ? { dot: 'dot-online', label: t('common.online') } : { dot: 'dot-offline', label: t('common.offline') };
}

/** What the row's button says: the name and the host's state. */
function openLabel(s: Server): string {
  return `${s.name} · ${statusOf(s).label}`;
}

/**
 * One host as a list item. A pointer opens the dialog anywhere on the row
 * (main.ts); the keyboard and screen readers have the name, which is a
 * button, and each reading keeps its label (out of sight in the table,
 * whose column headings no screen reader ties to the cells).
 */
export function renderRow(s: Server, _opts: { showTags: boolean }): string {
  const zh = getLang() === 'zh';
  const st = statusOf(s);
  const up = uptimeState(s, zh);
  return `
<div class="srv-row${s.online ? '' : ' is-offline'}" role="listitem" data-id="${attr(s.id)}">
  <div class="c-name">
    <span class="dot ${st.dot}" data-f="dot" title="${attr(st.label)}"></span>
    <button type="button" class="srv-open" data-f="open" aria-label="${attr(openLabel(s))}"><span class="srv-name" data-f="name" title="${attr(s.name)}">${esc(s.name)}</span></button>
    <button type="button" class="copy-btn icon-btn icon-btn-sm shrink-0" data-copy-name="${attr(s.name)}" title="${attr(t('dash.copyName'))}" aria-label="${attr(t('dash.copyName'))}">
      <span class="i-copy">${icon('copy', 12)}</span><span class="i-check" hidden>${icon('check', 12)}</span>
    </button>
  </div>
  <div class="c-loc" data-f="loc">${locationHtml(s)}</div>
  <div class="c-os" data-f="os">${osHtml(s)}</div>
  <div class="c-health">${label(t('dash.col.health'))}<span data-f="health">${healthPill(s)}</span></div>
  <div class="c-cpu">${meter('cpu', t('dash.col.cpu'), s.cpu, s)}</div>
  <div class="c-mem">${meter('mem', t('dash.col.memory'), s.memory, s, t('dash.col.memory.short'))}</div>
  <div class="c-disk">${meter('disk', t('dash.col.disk'), s.disk, s)}</div>
  <div class="c-net">${label(t('dash.col.net'))}<div class="net cell-num" data-f="net">${netHtml(s)}</div></div>
  <div class="c-uptime">${label(t('dash.col.uptime'))}<span class="cell-num" data-f="uptime"${up.title ? ` title="${attr(up.title)}"` : ''}>${up.text ? esc(up.text) : '<span class="t-3">—</span>'}</span></div>
  <div class="c-meta" data-f="meta" data-k="${attr(metaKey(s))}">${metaHtml(s)}</div>
</div>`;
}

/**
 * Patch a rendered row in place. `prev` is the previously rendered model (or
 * null). A change of `reported` is not patched here: the caller re-renders
 * the row, since a never-reported row has no readings to update.
 */
export function patchRow(el: HTMLElement, s: Server, prev: Server | null, _opts: { showTags: boolean }): void {
  const q = (f: string) => el.querySelector<HTMLElement>(`[data-f="${f}"]`);
  const changed = (k: keyof Server) => !prev || prev[k] !== s[k];

  if (changed('online')) {
    el.classList.toggle('is-offline', !s.online);
    const dot = q('dot');
    if (dot) {
      const st = statusOf(s);
      dot.className = `dot ${st.dot}`;
      dot.title = st.label;
    }
  }
  if (changed('name')) {
    const n = q('name');
    if (n) {
      n.textContent = s.name;
      n.title = s.name;
    }
    const c = el.querySelector<HTMLElement>('[data-copy-name]');
    if (c) c.setAttribute('data-copy-name', s.name);
  }
  if (changed('online') || changed('name')) q('open')?.setAttribute('aria-label', openLabel(s));
  const healthChanged = !prev || prev.health !== s.health || prev.issues.join('|') !== s.issues.join('|');
  if (healthChanged) {
    const h = q('health');
    if (h) h.innerHTML = healthPill(s);
  }
  const meta = q('meta');
  if (meta) {
    const k = metaKey(s);
    if (meta.getAttribute('data-k') !== k) {
      meta.innerHTML = metaHtml(s);
      meta.setAttribute('data-k', k);
    }
  }
  // Checked on every snapshot: an offline host's "离线 3 分钟" keeps counting.
  const u = q('uptime');
  if (u && s.reported) {
    const up = uptimeState(s, getLang() === 'zh');
    if (u.textContent !== up.text) u.textContent = up.text;
    if (up.title) u.title = up.title;
    else u.removeAttribute('title');
  }
  if (changed('location')) {
    const l = q('loc');
    if (l) l.innerHTML = locationHtml(s);
  }
  // As in Beszel, a bar moves in whole percents and eases only for a step of
  // five points or more: the small moves of every second just change.
  const bar = (field: 'cpu' | 'mem' | 'disk', v: number) => {
    const val = q(`${field}-val`);
    const fill = q(`${field}-fill`);
    const txt = pct(v);
    if (val && val.textContent !== txt) val.textContent = txt;
    if (fill) {
      const w = barWidth(v);
      const was = parseFloat(fill.style.width) || 0;
      if (w !== was) {
        fill.classList.toggle('no-ease', Math.abs(w - was) < 5);
        fill.style.width = w + '%';
      }
      fill.classList.toggle('is-nonzero', fillShows(v));
      const cls = fillClass(v, s.online);
      if (!fill.classList.contains(cls)) {
        fill.classList.remove('fill-ok', 'fill-mid', 'fill-high', 'fill-crit', 'fill-off');
        fill.classList.add(cls);
      }
    }
  };
  if (s.reported) {
    if (changed('cpu') || changed('online')) bar('cpu', s.cpu);
    if (changed('memory') || changed('online')) bar('mem', s.memory);
    if (changed('disk') || changed('online')) bar('disk', s.disk);
  }
  if (s.reported && (changed('netIn') || changed('netOut'))) {
    const i = q('net-in');
    const o = q('net-out');
    if (i) i.textContent = speedMiB(s.netIn);
    if (o) o.textContent = speedMiB(s.netOut);
  }
  if (changed('os') || changed('osIcon')) {
    const o = q('os');
    if (o) o.innerHTML = osHtml(s);
  }
}
