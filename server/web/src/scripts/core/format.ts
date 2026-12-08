/** Number / unit formatting shared by the dashboard and admin pages. */

export function clampPct(v: unknown): number {
  const n = Number(v);
  if (!Number.isFinite(n)) return 0;
  return Math.min(100, Math.max(0, n));
}

/**
 * A usage reading (CPU, memory, disk, a disk's busy time, a GPU's load), to
 * a tenth of a point. A full one reads "100%": the tenth says nothing there,
 * and the widest figure is then "88.8%", the width every slot is cut to
 * (--val-w), as upstream Pulse writes it.
 */
export function pct(v: unknown): string {
  const s = clampPct(v).toFixed(1);
  return s === '100.0' ? '100%' : `${s}%`;
}

/**
 * Binary sizes with three significant digits, the same rule as the rates
 * (8.00 GiB, 62.4 GiB, 476 GiB, 2.00 TiB). `whole` keeps nominal sizes
 * whole (a 64 GiB DIMM, 2 TiB installed).
 */
export function bytes(v: unknown, whole = false): string {
  const n = Number(v) || 0;
  if (n < 1024) return `${Math.round(n)} B`;
  const units = ['KiB', 'MiB', 'GiB', 'TiB', 'PiB'];
  let i = -1;
  let x = n;
  while (x >= 1024 && i < units.length - 1) { x /= 1024; i++; }
  if (whole) return `${Math.round(x)} ${units[i]}`;
  return `${x.toFixed(x >= 99.95 ? 0 : x >= 9.995 ? 1 : 2)} ${units[i]}`;
}

const BINARY_POW: Record<string, number> = { '': 0, K: 1, M: 2, G: 3, T: 4, P: 5 };

/**
 * The agent's "used / total" text ("780.20 GiB / 2048.00 GiB") re-formatted
 * with bytes(), so the overview cards match the hardware tab
 * ("780 GiB / 2.00 TiB"). Anything else is returned unchanged.
 */
export function capacityPair(text: unknown): string {
  const raw = String(text || '');
  const m = raw.match(/^\s*([\d.]+)\s*([KMGTP]?)i?B\s*\/\s*([\d.]+)\s*([KMGTP]?)i?B\s*$/i);
  if (!m) return raw;
  const size = (num: string, unit: string) => Number(num) * 1024 ** BINARY_POW[unit.toUpperCase()];
  const used = size(m[1], m[2]);
  const total = size(m[3], m[4]);
  if (!Number.isFinite(used) || !Number.isFinite(total)) return raw;
  return `${bytes(used)} / ${bytes(total)}`;
}

/** Decimal-prefixed bytes (GB / TB) used for disk capacities. */
export function bytesDecimal(v: unknown, digits = 1): string {
  const n = Number(v) || 0;
  if (n < 1000) return `${Math.round(n)} B`;
  const units = ['KB', 'MB', 'GB', 'TB', 'PB'];
  let i = -1;
  let x = n;
  while (x >= 1000 && i < units.length - 1) { x /= 1000; i++; }
  return `${x.toFixed(x >= 100 ? 0 : digits)} ${units[i]}`;
}

/** Rate from MiB/s (agent unit) to a readable string. */
export function speedMiB(mib: unknown): string {
  const n = (Number(mib) || 0) * 1024 * 1024;
  return speedBytes(n);
}

/** Rate from decimal MB/s (hardware collector unit). */
export function speedMB(mb: unknown): string {
  return speedBytes((Number(mb) || 0) * 1e6);
}

/**
 * Rates with three significant digits (7.20 KB/s, 72.0 KB/s, 720 KB/s): the
 * width stays steady and nothing flickers in the hundredths on every
 * 3-second update. A value that would round to 1000 moves up a unit. The
 * units are decimal (1 KB/s = 1000 B/s), as their names say and as link
 * speeds and disk sizes are counted; sizes in memory stay binary (KiB, GiB).
 */
export function speedBytes(bps: number): string {
  const units = ['B/s', 'KB/s', 'MB/s', 'GB/s', 'TB/s'];
  let v = Number.isFinite(bps) && bps > 0 ? bps : 0;
  let i = 0;
  while (v >= 999.5 && i < units.length - 1) {
    v /= 1000;
    i++;
  }
  const n = i === 0 || v >= 99.95 ? v.toFixed(0) : v >= 9.995 ? v.toFixed(1) : v.toFixed(2);
  return `${n} ${units[i]}`;
}

export function linkSpeed(mbps: unknown): string {
  const n = Number(mbps);
  if (!Number.isFinite(n) || n <= 0) return '—';
  if (n >= 1000) return `${(n / 1000).toFixed(n % 1000 === 0 ? 0 : 1)} Gbps`;
  return `${n} Mbps`;
}

export function num(v: unknown, digits = 1): string {
  const n = Number(v);
  return Number.isFinite(n) ? n.toFixed(digits) : '—';
}

/**
 * A count, the same in every browser: both of the page's languages group by
 * threes with a comma, and, as ISO 80000-1 allows, a figure of four digits
 * stays whole ("4200 IOPS", "12,345 IOPS"). Not toLocaleString(): a German
 * browser would print "9.100" beside "3.35 GHz".
 */
export function int(v: unknown): string {
  const n = Math.round(Number(v));
  if (!Number.isFinite(n)) return '—';
  const digits = String(Math.abs(n));
  return (n < 0 ? '-' : '') + (digits.length > 4 ? digits.replace(/\B(?=(\d{3})+$)/g, ',') : digits);
}

/** A rating or a reading as its maker writes it, never grouped: "3200 MT/s", "12000 RPM". */
export function plainInt(v: unknown): string {
  const n = Math.round(Number(v));
  return Number.isFinite(n) ? String(n) : '—';
}

export function temp(v: unknown): string {
  const n = Number(v);
  return Number.isFinite(n) ? `${Math.round(n)}°C` : '—';
}

export function hours(v: unknown, zh = false): string {
  const n = Number(v);
  if (!Number.isFinite(n)) return '—';
  if (n < 48) return `${Math.round(n)} ${zh ? '小时' : 'h'}`;
  const d = n / 24;
  if (d < 365) return `${d.toFixed(0)} ${zh ? '天' : 'd'}`;
  return `${(d / 365).toFixed(1)} ${zh ? '年' : 'y'}`;
}

/** Server-formatted uptime ("12h" / "45d") → numeric hours for sorting. */
export function uptimeHours(s: unknown): number {
  const str = String(s || '').trim();
  let m = str.match(/^(\d+)\s*d/i);
  if (m) return parseInt(m[1], 10) * 24;
  m = str.match(/^(\d+)\s*h/i);
  if (m) return parseInt(m[1], 10);
  m = str.match(/(\d+):(\d+):(\d+)/);
  if (m) return parseInt(m[1], 10) + parseInt(m[2], 10) / 60;
  return -1;
}

/** Server uptime string → compact localized form for table cells ("45d" → "45 天" / "45d"). */
export function uptimeShort(s: unknown, zh: boolean): string {
  const str = String(s || '').trim();
  if (!str) return '—';
  let m = str.match(/^(\d+)\s*d$/i);
  if (m) return zh ? `${m[1]} 天` : `${m[1]}d`;
  m = str.match(/^(\d+)\s*h$/i);
  if (m) return zh ? `${m[1]} 小时` : `${m[1]}h`;
  return str;
}

/** Server uptime string → localized long form ("45d" → "45 days"). */
export function uptimeLong(s: unknown, zh: boolean): string {
  const str = String(s || '').trim();
  if (!str) return '—';
  let m = str.match(/^(\d+)\s*d$/i);
  if (m) return zh ? `${m[1]} 天` : `${m[1]} day${m[1] === '1' ? '' : 's'}`;
  m = str.match(/^(\d+)\s*h$/i);
  if (m) return zh ? `${m[1]} 小时` : `${m[1]} hour${m[1] === '1' ? '' : 's'}`;
  return str;
}

// Times are always 24-hour and dates ISO-ordered: the unambiguous forms
// operations dashboards use, whatever the browser locale says.
const pad2 = (n: number) => (n < 10 ? '0' : '') + n;
export function timeHM(d: Date): string {
  return `${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
}
export function timeHMS(d: Date): string {
  return `${timeHM(d)}:${pad2(d.getSeconds())}`;
}
export function dateTime(d: Date): string {
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${timeHMS(d)}`;
}
/** A moment as short as it stays unambiguous: "04:48:42" today, "12-05 04:48:42" earlier this year, the whole date before. */
export function stampText(d: Date, now = new Date()): string {
  if (d.getFullYear() !== now.getFullYear()) return dateTime(d);
  if (d.getMonth() === now.getMonth() && d.getDate() === now.getDate()) return timeHMS(d);
  return `${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${timeHMS(d)}`;
}
/** "UTC+08:00": this browser's offset at `d` (summer time included), as notifications write it. */
export function utcOffset(d: Date): string {
  const m = -d.getTimezoneOffset();
  const a = Math.abs(m);
  return `UTC${m < 0 ? '-' : '+'}${pad2(Math.floor(a / 60))}:${pad2(a % 60)}`;
}
/** "2026-12-07 14:03:05 (UTC+08:00)": a moment in full, as every time's tooltip and the notifications write it. */
export function fullStamp(d: Date): string {
  return `${dateTime(d)} (${utcOffset(d)})`;
}

/**
 * Time since `iso` as a bare duration for table cells ("3 小时" / "3h"); ''
 * when the time is unknown. relativeAgo() is the sentence form ("3 小时前").
 */
export function sinceShort(iso: unknown, zh: boolean): string {
  const t = Date.parse(String(iso || ''));
  if (!Number.isFinite(t) || t <= 0) return '';
  const s = Math.max(1, Math.round((Date.now() - t) / 1000));
  if (s < 60) return zh ? `${s} 秒` : `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return zh ? `${m} 分钟` : `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 24) return zh ? `${h} 小时` : `${h}h`;
  const d = Math.floor(h / 24);
  return zh ? `${d} 天` : `${d}d`;
}

export function relativeAgo(iso: unknown, zh: boolean): string {
  const t = Date.parse(String(iso || ''));
  if (!Number.isFinite(t) || t <= 0) return '—';
  const s = Math.max(0, Math.round((Date.now() - t) / 1000));
  if (s < 5) return zh ? '刚刚' : 'just now';
  if (s < 60) return zh ? `${s} 秒前` : `${s}s ago`;
  const m = Math.floor(s / 60);
  if (m < 60) return zh ? `${m} 分钟前` : `${m}m ago`;
  const h = Math.floor(m / 60);
  if (h < 24) return zh ? `${h} 小时前` : `${h}h ago`;
  const d = Math.floor(h / 24);
  return zh ? `${d} 天前` : `${d}d ago`;
}

/**
 * "Intel(R) Xeon(R) CPU E3-1240 v5 @ 3.50GHz 4 Core / 8 Thread" → "Intel Xeon E3-1240 v5",
 * "AMD Ryzen 5 5600 6-Core Processor" → "AMD Ryzen 5 5600". The topology the
 * agent appends is read separately by cpuTopology().
 */
export function cleanCpuModel(model: string, stripFreq: boolean): string {
  let m = String(model || '');
  m = m.replace(/\(R\)|\(TM\)|\(r\)|\(tm\)/g, '');
  m = m.replace(/\s+\d+\s+(Physical|Virtual)\s+Cores?$/i, '');
  m = m.replace(/\s+\d+\s+Core\s*\/\s*\d+\s+Threads?$/i, '');
  m = m.replace(/\s+\d+\s+Cores?$/i, '');
  m = m.replace(/\s+\d+-Core\b/i, '');
  if (stripFreq) m = m.replace(/\s*@\s*[\d.]+\s*[GM]Hz/i, '');
  m = m.replace(/\bCPU\b/g, '').replace(/\bProcessor\b/g, '');
  return m.replace(/\s{2,}/g, ' ').trim();
}

/** Cores / threads the agent appends to the model string ("… 6 Core / 12 Thread"); zeros when absent. */
export function cpuTopology(model: string): { cores: number; threads: number } {
  const m = String(model || '').match(/(\d+)\s+Core\s*\/\s*(\d+)\s+Threads?$/i);
  return m ? { cores: Number(m[1]), threads: Number(m[2]) } : { cores: 0, threads: 0 };
}
