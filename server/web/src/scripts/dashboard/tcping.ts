/**
 * TCPing panel for the detail dialog: Pulse's chart card.
 *
 *   TCPing latency                                  [⟲ 24 hours ⌄]
 *   TCP handshake time of each probe
 *   chart (SVG polylines, one colour per target)
 *        ■ name  average  loss    ■ name  average    ■ …
 *
 * The range (1, 6, 12 or 24 hours) is cut from the last day of samples on
 * this side, so changing it fetches nothing; the legend gives each target's
 * average and loss over it, and a key picks its line. The chart is plain SVG:
 * the browser rasterises it at the display's native resolution exactly like
 * the surrounding text, so lines and tick labels stay crisp on any pixel
 * ratio, zoom level or scaled display — none of the canvas backing-store
 * pitfalls, and no chart library to ship. Data comes from
 * /api/tcping/history (last 24 h), fetched as the pointer heads for the tab
 * and again whenever a new sample lands.
 */
import { esc, attr, sepsHtml } from '../core/dom';
import { getJSON } from '../core/api';
import { dateTime, timeHM } from '../core/format';
import { t, tn } from '../core/i18n';
import { icon } from '../core/icons';
import { menuButton } from '../core/menu';
import type { Server } from './state';

export interface TCPingTarget {
  name: string;
  address: string;
}
export interface TCPingConfig {
  targets: TCPingTarget[];
  interval_secs: number;
}

// Each target's colour, by its place in the settings: the --series-N tokens
// (global.css), so a theme switch recolours the chart without a redraw.
const series = (i: number) => `var(--series-${(i % 8) + 1})`;
const LOSS_MS = 1000;
const DAY = 24 * 60 * 60 * 1000;
const MINUTE = 60 * 1000;
const HOUR = 60 * MINUTE;

/* ------------------------------------------------------------------ */
/* Config cache                                                         */
/* ------------------------------------------------------------------ */
let config: TCPingConfig | null = null;
let configPromise: Promise<TCPingConfig | null> | null = null;

export async function getTCPingConfig(force = false): Promise<TCPingConfig | null> {
  if (config && !force) return config;
  if (configPromise && !force) return configPromise;
  const p = getJSON<TCPingConfig>('/api/tcping/config')
    .then((c) => {
      let targets: any[] = Array.isArray(c?.targets) ? c.targets : [];
      if (targets.length && typeof targets[0] === 'string') targets = targets.map((a) => ({ name: a, address: a }));
      config = { targets: targets.filter((x) => x && x.address), interval_secs: Number(c?.interval_secs) || 60 };
      return config;
    })
    .catch(() => null)
    .finally(() => {
      if (configPromise === p) configPromise = null;
    });
  configPromise = p;
  return p;
}

export function tcpingConfigured(): boolean {
  return !!(config && config.targets.length);
}

export function invalidateTCPingConfig(): void {
  config = null;
  histories.clear();
}

/* ------------------------------------------------------------------ */
/* History requests                                                     */
/* ------------------------------------------------------------------ */
// A host's 24 h history is fetched when the pointer heads for the TCPing tab
// (hover, focus, press), so the chart is usually in by the time the tab
// opens. A request for the same samples (same tcping signature) is shared,
// for a few hosts and a few minutes at most.
const histories = new Map<string, { sig: string; at: number; res: Promise<any> }>();
const HISTORY_HOSTS = 3;
const HISTORY_MAX_AGE = 5 * MINUTE;

function history(id: string, sig: string): Promise<any> {
  const hit = histories.get(id);
  if (hit && hit.sig === sig && Date.now() - hit.at < HISTORY_MAX_AGE) return hit.res;
  const entry = { sig, at: Date.now(), res: getJSON(`/api/tcping/history?client_id=${encodeURIComponent(id)}`) };
  histories.delete(id);
  histories.set(id, entry);
  // A failed request is not handed to the next caller.
  entry.res.catch(() => {
    if (histories.get(id) === entry) histories.delete(id);
  });
  while (histories.size > HISTORY_HOSTS) histories.delete(histories.keys().next().value as string);
  return entry.res;
}

export function prefetchTCPingHistory(s: Server): void {
  if (!s.hideTcping && tcpingConfigured()) history(s.id, s.tcpingSig || '').catch(() => {});
}

/**
 * Targets the agent reported as skipped: this host has no route of their
 * address family (an IPv6 target on an IPv4-only host). That is neither
 * packet loss nor a timeout, and no history is kept for them.
 */
export function skippedTargets(s: Server): Set<string> {
  const d = s.raw?.tcping_data;
  const out = new Set<string>();
  if (d && typeof d === 'object') for (const k of Object.keys(d)) if (d[k]?.skipped === true) out.add(k);
  return out;
}

function targetName(address: string): string {
  const tg = config?.targets.find((x) => x.address === address);
  return tg?.name || address;
}

/**
 * The latest latency per target as HTML for the overview's network card, with
 * the same three significant digits as the TCPing tab. Each target
 * ("GitHub 61.6 ms") wraps as one unit, so a line breaks between targets; only
 * a name longer than the whole line wraps inside itself.
 */
export function latestLatencyHtml(s: Server): string {
  const d = s.raw?.tcping_data;
  if (!d || typeof d !== 'object') return '';
  const order = config?.targets.map((x) => x.address) || Object.keys(d);
  const parts: string[] = [];
  for (const addr of order) {
    const v = d[addr];
    if (!v) continue;
    if (v.skipped === true) {
      parts.push(`<span title="${attr(t('tcping.noRouteHint'))}">${esc(targetName(addr))}\u00a0<span class="t-3">${esc(t('tcping.noRoute'))}</span></span>`);
      continue;
    }
    const lat = Number(v.latency);
    const ok = Number.isFinite(lat) && lat > 0 && lat <= LOSS_MS;
    parts.push(`${esc(targetName(addr))}\u00a0${ok ? fmtMs(lat).replace(' ', '\u00a0') : esc(t('tcping.timeout'))}`);
  }
  return sepsHtml(parts);
}

/* ------------------------------------------------------------------ */
/* Panel                                                                */
/* ------------------------------------------------------------------ */
interface Point {
  x: number;
  y: number | null;
}
/** One probe cycle: every target's sample (null = timeout) under a shared x. */
interface Cluster {
  x: number;
  vals: Map<string, number | null>;
}
interface TargetStats {
  /** Average of the answered probes; null when none answered. */
  avg: number | null;
  loss: number;
  count: number;
}
/** Pixel geometry of the last render, used to resolve hover positions. */
interface Layout {
  width: number;
  height: number;
  left: number;
  right: number;
  top: number;
  bottom: number;
  xs: number[]; // pixel x of every cluster
  y: (ms: number) => number;
  /** Half the gap that breaks a line, in pixels: no hover readout further away. */
  hoverReach: number;
}

/** The chart's time ranges in hours, as in Pulse. */
const RANGES = [1, 6, 12, 24] as const;
type RangeHours = (typeof RANGES)[number];
const RANGE_KEY = 'pulse.tcpingRange';

const isRange = (v: number): v is RangeHours => (RANGES as readonly number[]).includes(v);

/**
 * The range last picked in this browser. A phone starts on the last hour:
 * a day of probes on a chart 300 px wide is a solid band, not a line.
 */
function loadRange(): RangeHours {
  try {
    const v = Number(localStorage.getItem(RANGE_KEY));
    if (isRange(v)) return v;
  } catch {
    /* storage blocked: the default */
  }
  return window.matchMedia('(max-width: 639px)').matches ? 1 : 24;
}

function saveRange(h: RangeHours): void {
  try {
    localStorage.setItem(RANGE_KEY, String(h));
  } catch {
    /* kept for this page only */
  }
}

const rangeLabel = (h: number) => tn('tcping.range', h);

export class TCPingPanel {
  private root: HTMLElement;
  private systemId = '';
  private sig = '';
  private cfg: TCPingConfig | null = null;
  private active: string | null = null;
  /** The day of samples as fetched; `data` and `clusters` hold the chosen range of it. */
  private all = new Map<string, Point[]>();
  private data = new Map<string, Point[]>();
  private clusters: Cluster[] = [];
  /** Kept across hosts for this page even where the browser stores nothing. */
  private range: RangeHours = loadRange();
  private layout: Layout | null = null;
  private hover = -1;
  private skipped = new Set<string>();
  private loading = false;
  private loaded = false;
  private token = 0;
  private observer: ResizeObserver | null = null;
  private disposeMenu: (() => void) | null = null;
  private renderQueued = false;

  constructor(root: HTMLElement) {
    this.root = root;
  }

  /** (Re)mount for a system. Safe to call again with the same id. */
  async mount(s: Server): Promise<void> {
    if (this.systemId === s.id && this.cfg) {
      this.resize();
      return;
    }
    this.teardown();
    this.systemId = s.id;
    this.sig = s.tcpingSig || '';
    this.skipped = skippedTargets(s);
    const cfg = await getTCPingConfig();
    if (this.systemId !== s.id) return;
    if (!cfg || !cfg.targets.length) {
      this.root.innerHTML = `<div class="d-card p-6 text-center text-[13px] t-3">${esc(t('tcping.notConfigured'))}</div>`;
      return;
    }
    this.cfg = cfg;
    this.renderShell();
    await this.load(false);
  }

  unmount(): void {
    this.token++;
    this.teardown();
    this.systemId = '';
    this.loading = false;
    this.root.innerHTML = '';
  }

  /** The dialog switched to this tab or the box changed: redraw to the new size. */
  resize(): void {
    if (!this.cfg || this.renderQueued) return;
    this.renderQueued = true;
    requestAnimationFrame(() => {
      this.renderQueued = false;
      this.renderChart();
    });
  }

  /** Called when the server reports a new tcping sample for this system. */
  async refresh(s: Server): Promise<void> {
    if (!this.systemId || this.systemId !== s.id || this.loading) return;
    this.sig = s.tcpingSig || '';
    this.skipped = skippedTargets(s);
    await this.load(true);
  }

  private teardown(): void {
    this.observer?.disconnect();
    this.observer = null;
    this.disposeMenu?.();
    this.disposeMenu = null;
    this.cfg = null;
    this.active = null;
    this.all = new Map();
    this.data = new Map();
    this.clusters = [];
    this.layout = null;
    this.hover = -1;
    this.skipped = new Set();
    this.loaded = false;
  }

  /* ---------------- shell ---------------- */

  private renderShell(): void {
    const ranges = RANGES.map(
      (h) =>
        `<button type="button" class="menu-item" role="menuitemradio" aria-checked="false" data-range="${h}"><span class="mark"><span class="mark-dot"></span></span><span>${esc(rangeLabel(h))}</span></button>`,
    ).join('');
    this.root.innerHTML = `
      <section class="tp-card">
        <div class="tp-head">
          <div class="min-w-0">
            <h3 class="tp-title">${esc(t('tcping.titleBase'))}</h3>
            <p class="tp-sub">${esc(t('tcping.subtitle'))}</p>
          </div>
          <div class="relative flex shrink-0">
            <button type="button" class="tp-range-btn" data-tp="range-btn" aria-haspopup="menu" aria-expanded="false">${icon('history', 14)}<span data-tp="range-label"></span>${icon('chevron-down', 14)}</button>
            <div class="menu tp-range-menu" role="menu" data-tp="range-menu" aria-label="${attr(t('tcping.rangeTitle'))}" hidden>${ranges}</div>
          </div>
        </div>
        <div class="tp-frame" data-tp="frame">
          <div class="tp-status" data-tp="status"><span class="spinner"></span></div>
          <svg class="tp-svg is-hidden" data-tp="svg" role="img" aria-label="${attr(t('tcping.titleBase'))}"></svg>
          <div class="tp-tip" data-tp="tip" hidden></div>
        </div>
        <div class="tp-legend" data-tp="legend"></div>
      </section>`;
    this.syncRange();
    this.q('legend').addEventListener('click', (e) => {
      const btn = (e.target as HTMLElement).closest<HTMLElement>('[data-target]');
      if (btn) this.setActive(btn.dataset.target === this.active ? null : btn.dataset.target || null);
    });
    this.disposeMenu = menuButton(this.q('range-btn'), this.q('range-menu'), (item) => this.setRange(Number(item.dataset.range)));
    const frame = this.q('frame');
    frame.addEventListener('pointermove', (e) => this.onPointer(e));
    frame.addEventListener('pointerdown', (e) => this.onPointer(e));
    frame.addEventListener('pointerleave', () => this.setHover(-1));
    frame.addEventListener('pointercancel', () => this.setHover(-1));
    if (typeof ResizeObserver === 'function') {
      this.observer = new ResizeObserver(() => this.resize());
      this.observer.observe(frame);
    }
  }

  private q(name: string): HTMLElement {
    return this.root.querySelector(`[data-tp="${name}"]`) as HTMLElement;
  }

  /** A key in the legend picks its line (the others fade); again, all lines. */
  private setActive(address: string | null): void {
    this.active = address;
    this.root.querySelectorAll<HTMLButtonElement>('[data-target]').forEach((btn) => {
      btn.setAttribute('aria-pressed', String(btn.dataset.target === address));
    });
    this.renderChart();
  }

  private setRange(h: number): void {
    if (!isRange(h)) return;
    if (h !== this.range) {
      this.range = h;
      saveRange(h);
    }
    this.syncRange();
    if (this.loaded) this.applyRange();
  }

  /** The range button's label and the menu's dot. */
  private syncRange(): void {
    const label = rangeLabel(this.range);
    const el = this.q('range-label');
    if (el) el.textContent = label;
    this.q('range-btn')?.setAttribute('aria-label', t('tcping.rangeAria', { r: label }));
    this.root.querySelectorAll<HTMLElement>('[data-range]').forEach((i) => i.setAttribute('aria-checked', String(Number(i.dataset.range) === this.range)));
  }

  private status(html: string): void {
    const st = this.q('status');
    const svg = this.q('svg');
    if (st) {
      st.innerHTML = html;
      st.hidden = !html;
    }
    if (svg) svg.classList.toggle('is-hidden', !!html);
    if (html) this.setHover(-1);
  }

  /* ---------------- data ---------------- */

  private async load(incremental: boolean): Promise<void> {
    const id = this.systemId;
    const token = ++this.token;
    this.loading = true;
    try {
      const cfg = this.cfg;
      if (!cfg) return;
      let res: any;
      try {
        res = await history(id, this.sig);
      } catch {
        // A refresh that fails keeps the chart it has; a first load that
        // fails still names the targets, without values.
        if (!incremental && token === this.token) {
          this.updateStats();
          this.status(esc(t('common.noData')));
        }
        return;
      }
      if (token !== this.token || this.systemId !== id) return;
      const results: any[] = Array.isArray(res) ? res : Array.isArray(res?.results) ? res.results : [];
      const cutoff = Date.now() - DAY;
      const byTarget = new Map<string, Point[]>();
      cfg.targets.forEach((tg) => byTarget.set(tg.address, []));
      for (const r of results) {
        const arr = byTarget.get(r.target);
        if (!arr) continue;
        const ts = Date.parse(r.timestamp);
        if (!Number.isFinite(ts) || ts < cutoff) continue;
        const lat = r.latency == null ? null : Number(r.latency);
        arr.push({ x: ts, y: lat == null || !Number.isFinite(lat) || lat <= 0 || lat > LOSS_MS ? null : lat });
      }
      byTarget.forEach((arr) => arr.sort((a, b) => a.x - b.x));
      this.all = byTarget;
      this.loaded = true;
      this.applyRange();
    } finally {
      if (token === this.token) this.loading = false;
    }
  }

  /** Cut the chosen range out of the day's samples, then the legend and the chart. */
  private applyRange(): void {
    const cfg = this.cfg;
    if (!cfg) return;
    const from = Date.now() - this.range * HOUR;
    const data = new Map<string, Point[]>();
    this.all.forEach((pts, addr) => {
      // Sorted by time: the first sample inside the range, by halving.
      let lo = 0;
      let hi = pts.length;
      while (lo < hi) {
        const mid = (lo + hi) >> 1;
        if (pts[mid].x < from) lo = mid + 1;
        else hi = mid;
      }
      data.set(addr, lo ? pts.slice(lo) : pts);
    });
    this.data = data;
    this.clusters = clusterSamples(data, cfg.interval_secs);
    this.updateStats();
    if (!this.clusters.length) {
      // Nothing to point at: no readout from the last chart's geometry.
      this.layout = null;
      const noRoute = cfg.targets.every((tg) => this.skipped.has(tg.address));
      this.status(esc(noRoute ? t('tcping.noRouteAll') : tn('tcping.noData', this.range)));
      return;
    }
    this.status('');
    this.renderChart();
  }

  private statsFor(address: string): TargetStats {
    const pts = this.data.get(address) || [];
    let ok = 0;
    let sum = 0;
    for (const p of pts) {
      if (p.y != null) {
        ok++;
        sum += p.y;
      }
    }
    return { avg: ok ? sum / ok : null, loss: pts.length ? ((pts.length - ok) / pts.length) * 100 : 0, count: pts.length };
  }

  /**
   * The legend's keys: one per target, each picking its line. They are made
   * with their first values, not before (the row's height is held meanwhile):
   * a key that took its value later would widen and push the centred row
   * sideways.
   */
  private keysHtml(cfg: TCPingConfig): string {
    return cfg.targets
      .map((tg, i) => {
        const title = tg.name && tg.name !== tg.address ? `${tg.name} · ${tg.address}` : tg.address;
        return `<button type="button" class="tp-key" data-target="${attr(tg.address)}" data-title="${attr(title)}" aria-pressed="${tg.address === this.active}" title="${attr(title)}"><span class="tp-swatch" style="background:${series(i)}"></span><span class="tp-key-name">${esc(tg.name || tg.address)}</span><span class="tp-key-val" data-tp-avg></span><span class="tp-key-val" data-tp-loss hidden></span></button>`;
      })
      .join('');
  }

  /** Each key's average and loss over the range: the loss only when there is some. */
  private updateStats(): void {
    const legend = this.q('legend');
    if (!legend || !this.cfg) return;
    if (!legend.childElementCount) legend.innerHTML = this.keysHtml(this.cfg);
    const set = (e: HTMLElement | null, v: string) => {
      if (e && e.textContent !== v) e.textContent = v;
    };
    legend.querySelectorAll<HTMLElement>('[data-target]').forEach((btn) => {
      const addr = btn.dataset.target || '';
      const st = this.statsFor(addr);
      const noRoute = !st.count && this.skipped.has(addr);
      set(btn.querySelector<HTMLElement>('[data-tp-avg]'), noRoute ? t('tcping.noRoute') : st.avg == null ? '—' : fmtMs(st.avg));
      const loss = btn.querySelector<HTMLElement>('[data-tp-loss]');
      if (loss) {
        const shown = st.count > 0 && st.loss > 0;
        set(loss, shown ? t('tcping.lossValue', { v: fmtLoss(st.loss) }) : '');
        loss.hidden = !shown;
      }
      const title = btn.dataset.title || '';
      const want = noRoute ? `${title}\n${t('tcping.noRouteHint')}` : title;
      if (btn.title !== want) btn.title = want;
    });
  }

  /* ---------------- chart ---------------- */

  private renderChart(): void {
    const cfg = this.cfg;
    const svg = this.q('svg') as unknown as SVGSVGElement | null;
    if (!cfg || !svg || !this.clusters.length) return;
    const box = svg.getBoundingClientRect();
    const width = Math.round(box.width);
    const height = Math.round(box.height);
    if (width < 40 || height < 40) return; // hidden tab; redrawn on resize

    // Scales.
    const clusters = this.clusters;
    let xMin = clusters[0].x;
    let xMax = clusters[clusters.length - 1].x;
    if (xMax - xMin < MINUTE) {
      xMin -= MINUTE / 2;
      xMax += MINUTE / 2;
    }
    let peak = 0;
    for (const c of clusters) c.vals.forEach((v) => (peak = v != null && v > peak ? v : peak));
    const { max: yMax, step } = niceMax(peak);
    const yLabels: number[] = [];
    for (let v = 0; v <= yMax + 1e-9; v += step) yLabels.push(v);
    const labelChars = Math.max(...yLabels.map((v) => `${fmtTick(v)} ms`.length));
    const left = 10 + Math.round(labelChars * 7); // ~7 px per tabular digit at the 12 px tick size
    const right = width - 6;
    const top = 8;
    const bottom = height - 22;
    const x = (ts: number) => left + ((ts - xMin) / (xMax - xMin)) * (right - left);
    const y = (ms: number) => bottom - (ms / yMax) * (bottom - top);
    const xs = clusters.map((c) => x(c.x));
    // A stretch with no samples at all (agent offline, server restarted) is a
    // gap, not a straight line through readings that never existed: break
    // wherever cycles are much further apart than usual.
    const steps = clusters.slice(1).map((c, k) => c.x - clusters[k].x).sort((a, b) => a - b);
    const typical = steps.length ? steps[steps.length >> 1] : 0;
    const maxGap = Math.max(typical * 3, (cfg.interval_secs || 60) * 1000 * 2.5);
    const hoverReach = Math.max(8, ((maxGap / 2) / (xMax - xMin)) * (right - left));
    this.layout = { width, height, left, right, top, bottom, xs, y, hoverReach };

    const parts: string[] = [];
    // Grid + y labels.
    parts.push('<g class="tp-grid">');
    for (const v of yLabels) {
      const py = Math.round(y(v)) + 0.5;
      parts.push(`<line x1="${left}" x2="${right}" y1="${py}" y2="${py}"${v === 0 ? ' class="tp-axis"' : ''}></line>`);
    }
    parts.push('</g><g class="tp-ylabels">');
    for (const v of yLabels) {
      parts.push(`<text x="${left - 8}" y="${y(v).toFixed(1)}" text-anchor="end" dominant-baseline="middle">${fmtTick(v)} ms</text>`);
    }
    parts.push('</g><g class="tp-xlabels">');
    // About one label per 110 px, but never fewer than three even on a phone.
    for (const ts of timeTicks(xMin, xMax, Math.max(3, Math.floor((right - left) / 110)))) {
      const px = x(ts);
      const anchor = px < left + 28 ? 'start' : px > right - 28 ? 'end' : 'middle';
      parts.push(`<text x="${px.toFixed(1)}" y="${height - 5}" text-anchor="${anchor}">${esc(timeHM(new Date(ts)))}</text>`);
    }
    parts.push('</g><g class="tp-lines">');
    // One path per target; timeouts, missing cycles and gaps in time break the line.
    cfg.targets.forEach((tg, i) => {
      const cls = !this.active ? 'tp-line' : tg.address === this.active ? 'tp-line is-active' : 'tp-line is-dim';
      let d = '';
      let run = 0;
      let lastPt = '';
      const dots: string[] = [];
      const flush = () => {
        // An isolated sample between two gaps has no segment: mark it with a dot.
        if (run === 1) dots.push(`<circle class="tp-dot" cx="${lastPt.split(',')[0]}" cy="${lastPt.split(',')[1]}" r="1.75"></circle>`);
        run = 0;
      };
      clusters.forEach((c, k) => {
        const v = c.vals.get(tg.address);
        if (k > 0 && c.x - clusters[k - 1].x > maxGap) flush();
        if (v == null) {
          flush();
          return;
        }
        const pt = `${xs[k].toFixed(1)},${y(v).toFixed(1)}`;
        d += (run === 0 ? 'M' : 'L') + pt;
        lastPt = pt;
        run++;
      });
      flush();
      parts.push(`<g class="${cls}" style="--c:${series(i)}"><path d="${d}"></path>${dots.join('')}</g>`);
    });
    parts.push('</g>');
    // Hover layer: crosshair + one marker per target (positioned on hover).
    parts.push(`<g class="tp-hover" data-tp="hover" style="display:none"><line class="tp-cross" x1="0" x2="0" y1="${top}" y2="${bottom}"></line>`);
    cfg.targets.forEach((tg, i) => {
      parts.push(`<circle class="tp-marker" data-marker="${attr(tg.address)}" r="3" style="--c:${series(i)};display:none"></circle>`);
    });
    parts.push('</g>');

    svg.setAttribute('viewBox', `0 0 ${width} ${height}`);
    svg.setAttribute('width', String(width));
    svg.setAttribute('height', String(height));
    svg.innerHTML = parts.join('');
    if (this.hover >= 0) this.setHover(Math.min(this.hover, clusters.length - 1), true);
  }

  private onPointer(e: PointerEvent): void {
    const lay = this.layout;
    const svg = this.q('svg');
    if (!lay || !svg) return;
    const rect = svg.getBoundingClientRect();
    const px = e.clientX - rect.left;
    const py = e.clientY - rect.top;
    if (px < lay.left - 12 || px > lay.right + 12 || py < 0 || py > lay.height) {
      this.setHover(-1);
      return;
    }
    // Nearest cluster by x (xs is sorted).
    let lo = 0;
    let hi = lay.xs.length - 1;
    while (lo < hi) {
      const mid = (lo + hi) >> 1;
      if (lay.xs[mid] < px) lo = mid + 1;
      else hi = mid;
    }
    if (lo > 0 && Math.abs(lay.xs[lo - 1] - px) <= Math.abs(lay.xs[lo] - px)) lo--;
    // Inside a gap there is nothing to read.
    if (Math.abs(lay.xs[lo] - px) > lay.hoverReach) {
      this.setHover(-1);
      return;
    }
    this.setHover(lo, false, py);
  }

  /** Move the crosshair, markers and tooltip to cluster `idx` (-1 hides them). */
  private setHover(idx: number, force = false, pointerY?: number): void {
    const tip = this.q('tip');
    const hoverG = this.root.querySelector<SVGGElement>('[data-tp="hover"]');
    if (idx === this.hover && !force) {
      if (idx >= 0 && pointerY != null && tip) this.placeTip(tip, pointerY);
      return;
    }
    this.hover = idx;
    const lay = this.layout;
    const cfg = this.cfg;
    if (idx < 0 || !lay || !cfg || !hoverG || !tip) {
      if (hoverG) hoverG.style.display = 'none';
      if (tip) tip.hidden = true;
      return;
    }
    const c = this.clusters[idx];
    const px = lay.xs[idx];
    hoverG.style.display = '';
    const cross = hoverG.querySelector<SVGLineElement>('.tp-cross');
    if (cross) {
      const cx = String(Math.round(px) + 0.5);
      cross.setAttribute('x1', cx);
      cross.setAttribute('x2', cx);
    }
    const rows: string[] = [];
    cfg.targets.forEach((tg, i) => {
      const marker = hoverG.querySelector<SVGCircleElement>(`[data-marker="${cssEscape(tg.address)}"]`);
      const v = c.vals.has(tg.address) ? c.vals.get(tg.address) : undefined;
      const shown = v !== undefined && (!this.active || tg.address === this.active);
      if (marker) {
        if (shown && v != null) {
          marker.style.display = '';
          marker.setAttribute('cx', px.toFixed(1));
          marker.setAttribute('cy', lay.y(v).toFixed(1));
        } else {
          marker.style.display = 'none';
        }
      }
      if (!shown) return;
      const value = v == null ? esc(t('tcping.timeout')) : `${v.toFixed(2)} ms`;
      rows.push(
        `<div class="tp-tip-row${v == null ? ' is-timeout' : ''}"><span class="dot" style="background:${series(i)}"></span><span>${esc(tg.name || tg.address)}</span><b>${value}</b></div>`,
      );
    });
    tip.innerHTML = `<div class="tp-tip-title">${esc(dateTime(new Date(c.x)))}</div>${rows.join('')}`;
    tip.hidden = false;
    this.placeTip(tip, pointerY ?? (lay.top + lay.bottom) / 2);
  }

  private placeTip(tip: HTMLElement, pointerY: number): void {
    const lay = this.layout;
    if (!lay || this.hover < 0) return;
    const frame = this.q('frame');
    const svg = this.q('svg');
    const fr = frame.getBoundingClientRect();
    const sr = svg.getBoundingClientRect();
    const offX = sr.left - fr.left;
    const offY = sr.top - fr.top;
    const px = lay.xs[this.hover];
    const w = tip.offsetWidth;
    const h = tip.offsetHeight;
    let leftPx = offX + px + 14;
    if (leftPx + w > fr.width - 6) leftPx = offX + px - 14 - w;
    if (leftPx < 6) leftPx = 6;
    let topPx = offY + pointerY - h / 2;
    topPx = Math.max(6, Math.min(fr.height - h - 6, topPx));
    tip.style.left = `${Math.round(leftPx)}px`;
    tip.style.top = `${Math.round(topPx)}px`;
  }
}

/* ------------------------------------------------------------------ */
/* Helpers                                                              */
/* ------------------------------------------------------------------ */

/**
 * Group the per-target samples of one probe cycle under a single x value.
 * Targets are pinged together, so their timestamps differ by milliseconds;
 * anything closer than a third of the interval belongs to the same cycle.
 */
function clusterSamples(byTarget: Map<string, Point[]>, intervalSecs: number): Cluster[] {
  const tol = Math.max(2000, Math.min(10000, ((intervalSecs || 60) * 1000) / 3));
  const all: Array<{ x: number; addr: string; y: number | null }> = [];
  byTarget.forEach((pts, addr) => pts.forEach((p) => all.push({ x: p.x, addr, y: p.y })));
  all.sort((a, b) => a.x - b.x);
  const out: Cluster[] = [];
  let cur: Cluster | null = null;
  for (const s of all) {
    if (!cur || s.x - cur.x > tol || cur.vals.has(s.addr)) {
      cur = { x: s.x, vals: new Map() };
      out.push(cur);
    }
    cur.vals.set(s.addr, s.y);
  }
  return out;
}

/** Y axis: a round step with at most five labels (0 … max). */
function niceMax(peak: number): { max: number; step: number } {
  const v = peak > 0 ? peak : 1;
  for (const step of [0.5, 1, 2, 5, 10, 20, 25, 50, 100, 200, 250, 500, 1000, 2000]) {
    if (v <= step * 4) return { max: Math.max(step, Math.ceil(v / step) * step), step };
  }
  return { max: Math.ceil(v / 5000) * 5000, step: 5000 };
}

/**
 * X axis: the finest round step (local-time minutes / hours) whose labels
 * inside the range still fit — so a narrow phone chart gets its three labels
 * instead of one stray hour mark.
 */
function timeTicks(min: number, max: number, maxLabels: number): number[] {
  const steps = [1, 2, 5, 10, 15, 20, 30, 60, 120, 180, 240, 360, 720, 1440].map((m) => m * MINUTE);
  const tz = new Date(min).getTimezoneOffset() * MINUTE;
  const ticksFor = (step: number): number[] => {
    const out: number[] = [];
    for (let ts = Math.ceil((min - tz) / step) * step + tz; ts <= max; ts += step) out.push(ts);
    return out;
  };
  for (const step of steps) {
    const ticks = ticksFor(step);
    if (ticks.length <= maxLabels) return ticks;
  }
  return ticksFor(steps[steps.length - 1]);
}

function fmtTick(v: number): string {
  return Number.isInteger(v) ? String(v) : v.toFixed(1);
}

function fmtMs(v: number): string {
  return `${v.toFixed(v < 10 ? 2 : v < 100 ? 1 : 0)} ms`;
}

/**
 * One rule for every key of the legend: whole percent, with a decimal only
 * below 1% where it carries meaning (<0.1%, 0.4%, 5%, 12%). 0.96% rounds to
 * "1%", not "1.0%".
 */
function fmtLoss(v: number): string {
  if (!(v > 0)) return '0%';
  if (v < 0.1) return '<0.1%';
  const tenth = Math.round(v * 10) / 10;
  return tenth < 1 ? `${tenth.toFixed(1)}%` : `${Math.round(v)}%`;
}

function cssEscape(v: string): string {
  return typeof CSS !== 'undefined' && CSS.escape ? CSS.escape(v) : v.replace(/["\\]/g, '\\$&');
}
