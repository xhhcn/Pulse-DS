/** Hardware tab + issue list + system summary for the detail dialog. */
import { esc, attr, sepsHtml, sepsText } from '../core/dom';
import { bytes, bytesDecimal, cleanCpuModel, cpuTopology, fullStamp, hours, int, linkSpeed, num, pct, plainInt, speedMB, stampText, temp } from '../core/format';
import { icon, locationTitle } from '../core/icons';
import { getLang, t, tn } from '../core/i18n';
import { fillClass, fillShows } from './row';
import type { Server } from './state';

function pill(kind: 'ok' | 'warn' | 'crit' | 'unknown' | 'info', text: string, title = ''): string {
  return `<span class="pill pill-sm pill-${kind}"${title ? ` title="${attr(title)}"` : ''}>${esc(text)}</span>`;
}

// A pool's state in the words the md arrays beside it use; the tooltip keeps
// zpool's own word, which is what `zpool status` and its manual say.
const ZFS_STATES: Record<string, string> = {
  ONLINE: 'hw.healthy',
  DEGRADED: 'hw.degraded',
  FAULTED: 'hw.faulted',
  OFFLINE: 'hw.offline',
  UNAVAIL: 'hw.unavail',
  REMOVED: 'hw.removed',
  SUSPENDED: 'hw.suspended',
};

type Level = 'warn' | 'crit' | '';

/**
 * The server's verdict on one reading (HardwareInfo.Marks, "disks/0/temp"):
 * whether an issue is about it and how serious. The tab colours a value by
 * that and nothing else, so it never looks more or less alarming than the
 * issue list says it is.
 */
function markOf(hw: any, path: string): Level {
  const v = hw?.marks?.[path];
  return v === 'crit' || v === 'warn' ? v : '';
}

function worst(...ls: Level[]): Level {
  return ls.includes('crit') ? 'crit' : ls.includes('warn') ? 'warn' : '';
}

/** Text colour for a judged reading. */
function toneCls(l: Level): string {
  return l === 'crit' ? 'text-[var(--crit)] font-semibold' : l === 'warn' ? 'text-[var(--warn)] font-semibold' : '';
}

function section(key: string, iconName: string, count: number, body: string): string {
  return `<section class="mb-6 last:mb-0"><h3 class="section-title">${icon(iconName, 14)}<span>${esc(t(key))}</span>${count ? `<span class="n">${count}</span>` : ''}</h3>${body}</section>`;
}

function table(head: string[], rows: string[][], widths: string[] = []): string {
  const cols = widths.length ? `<colgroup>${widths.map((w) => `<col style="width:${w}">`).join('')}</colgroup>` : '';
  return `<div class="dtable-wrap"><div class="dtable-scroll"><table class="dtable">${cols}<thead><tr>${head.map((h) => `<th>${esc(h)}</th>`).join('')}</tr></thead><tbody>${rows
    .map((r) => `<tr>${r.map((c) => `<td>${c}</td>`).join('')}</tr>`)
    .join('')}</tbody></table></div></div>`;
}

/**
 * Tables wider than the dialog scroll sideways with the scrollbar hidden, so
 * the edge that has more columns behind it fades out (CSS: .more-left /
 * .more-right) — otherwise a cut-off column reads as a broken table. Such a
 * table also takes focus, so that the arrow keys can scroll it.
 */
export function updateScrollHint(el: HTMLElement): void {
  const max = el.scrollWidth - el.clientWidth;
  el.classList.toggle('more-left', max > 1 && el.scrollLeft > 1);
  el.classList.toggle('more-right', max > 1 && el.scrollLeft < max - 1);
  if (max > 1) {
    if (el.tabIndex !== 0) el.tabIndex = 0;
  } else if (el.hasAttribute('tabindex') && document.activeElement !== el) el.removeAttribute('tabindex');
}

export function syncScrollHints(root: ParentNode): void {
  root.querySelectorAll<HTMLElement>('.dtable-scroll').forEach(updateScrollHint);
}

/** Read / write: "41.2 / 12.5 MB/s" when both share a unit, as the IOPS under them are written. */
function ratePair(read: string, write: string): string {
  const r = read.match(/^(\S+) (\S+)$/);
  const w = write.match(/^(\S+) (\S+)$/);
  if (r && w && r[2] === w[2]) return `${esc(r[1])} <span class="t-3">/</span> ${esc(w[1])} ${esc(r[2])}`;
  return `${esc(read)} <span class="t-3">/</span> ${esc(write)}`;
}

function miniBar(v: number, width = 72): string {
  const p = Math.max(0, Math.min(100, Number(v) || 0));
  return `<span class="inline-flex items-center gap-2"><span class="meter-track" style="width:${width}px;max-width:${width}px"><span class="meter-fill ${fillClass(p, true)}${fillShows(p) ? ' is-nonzero' : ''}" style="width:${p.toFixed(0)}%"></span></span><span class="mini-val">${pct(p)}</span></span>`;
}


/** A cache size as agents report it ("8192K") in KiB; null when unreadable. */
function cacheKiB(v: string): number | null {
  const m = v.match(/^([\d.]+)\s*([KMG])?/i);
  if (!m) return null;
  const n = Number(m[1]);
  if (!Number.isFinite(n) || n <= 0) return null;
  const u = (m[2] || 'K').toUpperCase();
  return u === 'G' ? n * 1048576 : u === 'M' ? n * 1024 : n;
}

function kibText(kib: number): string {
  let n = kib;
  let u = 'KiB';
  if (n >= 1024) { n /= 1024; u = 'MiB'; }
  if (n >= 1024) { n /= 1024; u = 'GiB'; }
  return `${Number.isInteger(n) ? n : n.toFixed(1)} ${u}`;
}

/**
 * The L3 cache: "8 MiB", or the total with its parts where there are several
 * ("128 MiB (8 × 16 MiB)": one per socket on Intel, per CCX or CCD on AMD).
 * Agents before 1.1.1 report the first one only, and no count.
 */
function cacheText(size: string, instances: number): string {
  const kib = cacheKiB(size);
  if (kib == null) return size;
  const each = kibText(kib);
  return instances > 1 ? t('hw.l3parts', { total: kibText(kib * instances), n: instances, each }) : each;
}

/**
 * The BIOS as the agent sends it, "version (date)", with the date year first
 * and in the language's brackets: SMBIOS writes it month first
 * ("04/12/2022"), which most of the world reads as 4 December; Windows
 * agents already send "2022-04-12". Anything else, a two-digit year
 * included, is shown as reported. The inventory export writes it the same.
 */
function biosText(raw: string, zh: boolean): string {
  const m = /^(.*\S)\s+\((?:(\d{1,2})\/(\d{1,2})\/(\d{4})|(\d{4}-\d{2}-\d{2}))\)$/.exec(raw);
  if (!m) return raw;
  let date = m[5];
  if (!date) {
    const mo = Number(m[2]);
    const day = Number(m[3]);
    if (mo < 1 || mo > 12 || day < 1 || day > 31) return raw;
    date = `${m[4]}-${String(mo).padStart(2, '0')}-${String(day).padStart(2, '0')}`;
  }
  return zh ? `${m[1]}（${date}）` : `${m[1]} (${date})`;
}

function ghz(mhz: number): string {
  return `${(mhz / 1000).toFixed(mhz >= 10000 ? 0 : 2)} GHz`;
}

/**
 * CPU card: the model line and its topology parts ("4 cores", "8 threads",
 * "3.50 GHz"). Turbo clock, cache and live frequency live in the hardware
 * tab's summary section.
 */
export function cpuSummary(s: Server): { model: string; topo: string[]; base: number; max: number } {
  const c = s.hardware?.cpu;
  const raw = String(c?.model || s.cpuModel || '');
  const baseM = raw.match(/@\s*([\d.]+)\s*GHz/i);
  const base = baseM ? Number(baseM[1]) * 1000 : 0;
  const max = Number(c?.max_mhz) || 0;
  if (!c) return { model: cleanCpuModel(raw, false) || '—', topo: [], base, max };
  const parts: string[] = [];
  if (c.sockets > 1) parts.push(t('detail.sockets', { n: c.sockets }));
  if (c.cores) parts.push(tn('detail.cores', c.cores));
  if (c.threads) parts.push(tn('detail.threads', c.threads));
  // Base clock from the model string ("@ 3.50GHz"); the live frequency is
  // skipped on purpose (an idle box reads 0.8 GHz and only confuses).
  if (base) parts.push(ghz(base));
  else if (max) parts.push(ghz(max));
  return { model: cleanCpuModel(raw, true) || '—', topo: parts, base, max };
}

/** Memory card: the parts of a line describing the installed modules, none when unknown. */
export function memorySummary(s: Server): string[] {
  const m = s.hardware?.memory;
  if (!m) return [];
  const dimms: any[] = Array.isArray(m.dimms) ? m.dimms : [];
  const bits: string[] = [];
  if (dimms.length) {
    // Count × type at the clock the modules actually run at; vendor and
    // rated speed are in the hardware tab.
    const type = dimms[0].type || '';
    const clock = Number(dimms[0].configured_mts) || Number(dimms[0].speed_mts) || 0;
    bits.push(`${dimms.length} × ${type}${clock ? `-${clock}` : ''}`.trim());
  }
  bits.push(m.ecc_supported || dimms.some((d) => d.ecc) ? t('detail.eccYes') : t('detail.eccNo'));
  return bits;
}

// Drive types as vendors write them ("NVMe", not "NVME"); anything else is
// an acronym-like bus name and stays upper case.
const DISK_TYPE: Record<string, string> = { nvme: 'NVMe', ssd: 'SSD', hdd: 'HDD', disk: 'Disk' };
function diskType(v: unknown): string {
  const raw = String(v || 'disk');
  return DISK_TYPE[raw.toLowerCase()] || raw.toUpperCase();
}

/** A hardware RAID controller's logical volume (agents 1.1.2+). */
function isVolume(d: any): boolean {
  return String(d?.type || '').toLowerCase() === 'raid';
}

/**
 * Disk card: the parts of "4 × HDD, 1 × RAID volume · 16 TB · S.M.A.R.T. OK",
 * none when unknown. The capacity is the disks'; a RAID volume counts only
 * where the disks behind it are not listed (they would count twice).
 */
export function diskSummary(s: Server): string[] {
  const hw = s.hardware;
  const disks: any[] = Array.isArray(hw?.disks) ? hw.disks : [];
  if (!disks.length) return [];
  const ctrls: any[] = Array.isArray(hw?.controllers) ? hw.controllers : [];
  const kinds = new Map<string, number>();
  let total = 0;
  let failed = 0;
  let quiet = 0;
  disks.forEach((d) => {
    const vol = isVolume(d);
    const k = vol ? t('hw.raidVolume') : diskType(d.type);
    kinds.set(k, (kinds.get(k) || 0) + 1);
    const c = vol ? ctrls.find((c) => Array.isArray(c.volumes) && c.volumes.includes(d.device)) : null;
    const counted = !vol || !c?.path || !disks.some((p) => p.via === c.path);
    if (counted) total += Number(d.size_bytes) || 0;
    if (d.smart_status === 'failed') failed++;
    if (d.smart_status === 'no-answer') quiet++;
  });
  const kind = Array.from(kinds.entries()).map(([k, n]) => `${n} × ${k}`).join(', ');
  const parts = [kind, total ? bytesDecimal(total) : ''];
  // "S.M.A.R.T. OK" only when no disk failed or stopped answering.
  if (failed || quiet) parts.push(failed ? t('detail.smartFailed', { n: failed }) : '', quiet ? t('detail.smartNoAnswer', { n: quiet }) : '');
  else if (disks.some((d) => d.smart_status === 'passed')) parts.push(t('detail.smartOk'));
  return parts.filter(Boolean);
}

/** Network card: one part per interface ("eno1 1 Gbps up", "eno2 down"). */
export function nicSummary(s: Server): string[] {
  const nics: any[] = Array.isArray(s.hardware?.network) ? s.hardware.network : [];
  return nics.map((n) => {
    const up = n.oper_state === 'up';
    const link = up && Number(n.speed_mbps) > 0 ? ` ${linkSpeed(n.speed_mbps)}` : '';
    const state = up ? t('detail.linkUp') : n.admin_state === 'down' ? t('detail.linkDisabled') : n.oper_state === 'unknown' || !n.oper_state ? t('detail.linkUnknown') : t('detail.linkDown');
    return `${n.name}${link} ${state}`;
  });
}

/** Compact per-interface rows for the overview network card. */
export function nicRows(s: Server): string {
  const nics: any[] = Array.isArray(s.hardware?.network) ? s.hardware.network : [];
  if (!nics.length) return '';
  return nics
    .map((n) => {
      const up = n.oper_state === 'up';
      const cls = up ? 'dot-online' : 'dot-offline';
      return `<div class="flex items-center gap-2 text-[12px] py-1"><span class="dot ${cls}" style="width:6px;height:6px"></span><span class="mono t-1 w-14 shrink-0">${esc(n.name)}</span><span class="t-2 w-16 shrink-0">${esc(linkSpeed(n.speed_mbps))}</span><span class="t-3 tnum">↓ ${esc(speedMB(n.rx_mb_s))}&nbsp;&nbsp;↑ ${esc(speedMB(n.tx_mb_s))}</span></div>`;
    })
    .join('');
}

const ISSUES_SHOWN = 3;

/**
 * Issue list for the overview. Long lists collapse to the first three with a
 * "show N more" toggle (only when that hides at least two lines).
 */
export function renderIssues(s: Server, open = false): string {
  if (!s.issues.length) return '';
  // Critical entries come first; a server that does not report the split
  // colours the whole list by the overall level, as before.
  const crit = s.critCount || (s.health === 'critical' ? s.issues.length : 0);
  const collapsible = s.issues.length > ISSUES_SHOWN + 1;
  const items = s.issues
    .map((i, idx) => {
      const kind = idx < crit ? 'crit' : 'warn';
      return `<div class="issue issue-${kind}"${collapsible && idx >= ISSUES_SHOWN ? ' data-issue-more' : ''}>${icon(kind === 'crit' ? 'alert-circle' : 'alert-triangle', 14)}<span>${esc(i)}</span></div>`;
    })
    .join('');
  const toggle = collapsible
    ? `<button type="button" class="issues-toggle" data-issues-toggle aria-expanded="${open}">${esc(open ? t('detail.lessIssues') : t('detail.moreIssues', { n: s.issues.length - ISSUES_SHOWN }))}</button>`
    : '';
  return `<div class="issues${open ? ' is-open' : ''}" data-issues>${items}${toggle}</div>`;
}

/** Key/value rows describing the machine (overview "System" card). Values are HTML. */
function kernelRow(s: Server): [string, string] | null {
  const sy = s.hardware?.system;
  if (!sy?.kernel) return null;
  return [t('detail.kernel'), `<span class="mono text-[12px]">${esc(sy.kernel)}</span>${sy.reboot_required ? ' ' + pill('warn', t('detail.rebootRequired')) : ''}`];
}

/**
 * Overview "system" card. With a hardware report the card holds identity only
 * (OS, location, machine, board) and kernel/agent go to the hardware summary,
 * so it lines up with the four-row network card next to it.
 */
export function systemRows(s: Server): Array<[string, string]> {
  const hw = s.hardware;
  const rows: Array<[string, string]> = [];
  if (s.os) rows.push([t('detail.os'), esc(s.os)]);
  // The country's name with its code ("德国 (DE)"): the list shows only the flag.
  if (s.location) rows.push([t('detail.location'), esc(locationTitle(s.location, getLang() === 'zh' ? 'zh-CN' : 'en'))]);
  if (hw?.system) {
    const sy = hw.system;
    const machine = [sy.vendor, sy.product].filter(Boolean).join(' ');
    if (machine) rows.push([t('detail.machine'), esc(machine)]);
    if (sy.serial) rows.push([t('detail.serial'), `<span class="mono">${esc(sy.serial)}</span>`]);
    if (sy.board && sy.board !== sy.product) rows.push([t('detail.board'), esc(sy.board)]);
  }
  // Rows for an agent without a hardware snapshot (a VPS, an upstream Pulse
  // agent). A host whose inventory is still loading gets the hardware layout
  // from the start, so its card does not swap rows when the inventory lands.
  if ((hw ? !hw.cpu : !s.hasHw) && s.cpuModel) {
    // Show the cleaned model plus the topology the agent appended, instead of
    // the raw string.
    const topo = cpuTopology(s.cpuModel);
    rows.push([t('detail.cpu'), sepsText([cleanCpuModel(s.cpuModel, false), topo.cores ? tn('detail.cores', topo.cores) : '', topo.threads ? tn('detail.threads', topo.threads) : ''])]);
  }
  if (!s.hasHw) {
    const k = kernelRow(s);
    if (k) rows.push(k);
    // The add dialog stores a placeholder version; it is only real once the
    // agent has pushed.
    if (s.agentVersion && s.reported) rows.push([t('detail.agent'), esc(s.agentVersion)]);
  }
  return rows;
}

// ---------------------------------------------------------------- sensors
//
// A dedicated server reports the same temperature several times over: the
// BMC has its own sensors, the kernel exposes the CPU package and every core
// through hwmon, and ACPI adds generic thermal zones on top. An operator
// wants one reading per component with the BMC as the authority, so the
// panel folds the duplicates away (they stay one click behind "more") and
// collapses the voltage rails to a summary unless one is out of range.
const DIMMS_SHOWN = 8;
const GENERIC_TEMP_CHIPS = new Set(['acpitz', 'thermal', 'acpi']);
const DRIVE_TEMP_CHIPS = new Set(['nvme', 'drivetemp']);

/** A reading's colour: the server's verdict on it (renderSensors puts it in _lv). */
function sensorTone(sn: any): string {
  return sn._lv === 'crit' ? 'is-crit' : sn._lv === 'warn' ? 'is-warn' : '';
}

/** Component name for a reading: the BMC's own label, or a readable name for a kernel driver channel. */
function sensorLabel(sn: any): string {
  const chip = String(sn.chip || '');
  const label = String(sn.label || '');
  switch (chip) {
    case 'ipmi':
    case 'smc':
    case 'acpi':
      return label;
    case 'coretemp': {
      const m = /^Package id (\d+)$/.exec(label);
      return m ? `CPU ${m[1]}` : label;
    }
    case 'k10temp':
    case 'zenpower':
      if (label !== 'Tctl' && label !== 'Tdie') return label;
      return getLang() === 'zh' ? `CPU（${label}）` : `CPU (${label})`;
    case 'thermal':
      return label === 'x86_pkg_temp' ? 'CPU package' : label.replace(/[-_]thermal$/i, '').replace(/^cpu$/i, 'CPU').replace(/^soc$/i, 'SoC');
    case 'acpitz':
      return `ACPI ${label.replace(/^temp/, '')}`;
    case 'drivetemp':
      return 'Drive';
  }
  if (chip.startsWith('pch_')) return 'PCH';
  return [chip, label].filter(Boolean).join(' · ');
}

function sensorChip(sn: any, label: string, title = ''): string {
  const val =
    sn.kind === 'temp'
      ? temp(sn.value)
      : sn.kind === 'fan'
        ? `${plainInt(sn.value)} RPM`
        : sn.kind === 'psu' || sn.kind === 'state'
          ? esc(sn.text || '—')
          : `${num(sn.value, 2)} ${esc(sn.unit || '')}`;
  return `<span class="sensor ${sensorTone(sn)}${sn._dup ? ' is-dup' : ''}" title="${attr(title || label)}"><span class="truncate max-w-[180px]">${esc(label)}</span><b>${val}</b></span>`;
}

function sensorToggle(key: string, open: boolean, text: string): string {
  return `<button type="button" class="sensor-toggle" data-sensor-toggle="${key}" aria-expanded="${open}">${esc(text)}</button>`;
}

function sensorGroup(key: string, head: string, chips: string[]): string {
  return `<div class="sensor-group"><div class="sensor-group-head"><span class="sensor-group-label">${esc(t('hw.sensorGroup.' + key))}</span>${head}</div>${
    chips.length ? `<div class="flex flex-wrap gap-1.5">${chips.join('')}</div>` : ''
  }</div>`;
}

function renderTemps(all: any[], open: Set<string>): string {
  const temps = all.filter((s) => s.kind === 'temp');
  if (!temps.length) return '';
  const bmc = temps.some((s) => s.chip === 'ipmi');
  const specific = temps.some((s) => !GENERIC_TEMP_CHIPS.has(String(s.chip || '')));
  const cores = temps.filter((s) => s.chip === 'coretemp' && /^Core \d+$/.test(String(s.label || '')));
  const nvmeCount = temps.filter((s) => s.chip === 'nvme' && s.label === 'Composite').length;
  let nvmeIdx = 0;
  const shown: string[] = [];
  const hidden: string[] = [];
  for (const s of temps) {
    const chip = String(s.chip || '');
    let label = sensorLabel(s);
    if (chip === 'nvme') label = s.label === 'Composite' ? (nvmeCount > 1 ? `NVMe ${++nvmeIdx}` : 'NVMe') : `NVMe · ${s.label}`;
    // A reading an issue is about is never folded away, except into the
    // merged core entry, which carries its cores' verdicts.
    const dup =
      chip !== 'ipmi' &&
      (cores.includes(s)
        ? !bmc || !s._lv // merged into one entry below, or the BMC reports the CPU
        : !s._lv &&
          ((chip === 'nvme' && s.label !== 'Composite') || // per-channel readings behind the composite
            (bmc && !DRIVE_TEMP_CHIPS.has(chip)) || // the BMC already reports the component
            (GENERIC_TEMP_CHIPS.has(chip) && specific))); // ACPI zones mirror real chips
    if (dup) hidden.push(sensorChip({ ...s, _dup: true }, label));
    else shown.push(sensorChip(s, label));
    if (!bmc && cores.length && s === cores[0]) {
      const vals = cores.map((c) => Number(c.value));
      const hi = Math.max(...vals);
      const lo = Math.min(...vals);
      shown.push(sensorChip({ kind: 'temp', value: hi, _lv: worst(...cores.map((c) => c._lv as Level)) }, t('hw.sensor.cores', { n: cores.length }), `${temp(lo)} – ${temp(hi)}`));
    }
  }
  const isOpen = open.has('temp');
  const toggle = hidden.length ? sensorToggle('temp', isOpen, isOpen ? t('hw.sensor.less') : t('hw.sensor.more', { n: hidden.length })) : '';
  return sensorGroup('temp', '', isOpen ? [...shown, ...hidden, toggle] : [...shown, toggle]);
}

function renderVolts(all: any[], open: Set<string>): string {
  const volts = all.filter((s) => s.kind === 'volt');
  if (!volts.length) return '';
  const bad = volts.filter((s) => s.status && s.status !== 'ok').length;
  const isOpen = bad > 0 || open.has('volt');
  const summary = bad ? tn('hw.sensor.voltBad', volts.length, { bad }) : tn('hw.sensor.voltOk', volts.length);
  const head = `<span class="sensor-group-sum${bad ? ' is-warn' : ''}">${esc(summary)}</span>${bad ? '' : sensorToggle('volt', isOpen, isOpen ? t('hw.sensor.less') : t('hw.sensor.show'))}`;
  return sensorGroup('volt', head, isOpen ? volts.map((s) => sensorChip(s, sensorLabel(s))) : []);
}

/**
 * Fans. A BMC lists the fans the chassis has; a board's monitoring chip lists
 * every header, and an empty one reads 0 RPM for ever. Headers that have not
 * been seen turning (the server's Sensor.spun) fold behind a toggle; a fan
 * that has turned and then stopped stays in view, with its warning.
 */
function renderFans(all: any[], open: Set<string>): string {
  const fans = all.filter((s) => s.kind === 'fan');
  if (!fans.length) return '';
  const idle = (s: any) => s.chip !== 'ipmi' && Number(s.value) === 0 && !s.spun && !s._lv;
  const shown = fans.filter((s) => !idle(s)).map((s) => sensorChip(s, sensorLabel(s)));
  const hidden = fans.filter(idle).map((s) => sensorChip({ ...s, _dup: true }, sensorLabel(s)));
  const isOpen = open.has('fan');
  const toggle = hidden.length ? sensorToggle('fan', isOpen, isOpen ? t('hw.sensor.less') : tn('hw.sensor.idleFans', hidden.length)) : '';
  return sensorGroup('fan', '', isOpen ? [...shown, ...hidden, toggle] : [...shown, toggle]);
}

function renderSensors(hw: any, open: Set<string>): string {
  // Each reading carries the server's verdict on it (see markOf).
  const all: any[] = hw.sensors.map((s: any, i: number) => ({ ...s, _lv: markOf(hw, `sensors/${i}`) }));
  const plain = (key: string, kinds: string[]) => {
    const list = all.filter((s) => kinds.includes(String(s.kind || '')));
    return list.length ? sensorGroup(key, '', list.map((s) => sensorChip(s, sensorLabel(s)))) : '';
  };
  const known = new Set(['temp', 'fan', 'volt', 'power', 'current', 'psu', 'state']);
  const other = all.filter((s) => !known.has(String(s.kind || '')));
  return [
    renderTemps(all, open),
    renderFans(all, open),
    renderVolts(all, open),
    plain('power', ['power', 'current']),
    plain('psu', ['psu']),
    // The BMC's discrete sensors (agents 1.1.1+): redundancy, and any
    // drive slot, CPU or memory that reports trouble.
    plain('state', ['state']),
    other.length ? `<div class="sensor-group"><div class="flex flex-wrap gap-1.5">${other.map((s) => sensorChip(s, sensorLabel(s))).join('')}</div></div>` : '',
  ].join('');
}

export function renderHardware(s: Server, open: Set<string> = new Set()): string {
  const hw = s.hardware;
  if (!hw) {
    return `<div class="d-card p-6 text-center text-[13px] t-3">${esc(t('detail.noHardware'))}</div>`;
  }
  const zh = getLang() === 'zh';
  const out: string[] = [];
  const kv = (rows: Array<[string, string]>) => `<dl class="kv kv-2">${rows.map(([k, v]) => `<dt>${esc(k)}</dt><dd>${v}</dd>`).join('')}</dl>`;

  // Inventory order: processor, memory, storage, network, GPU, sensors, system.

  // Processor
  {
    const c = hw.cpu;
    const cs = cpuSummary(s);
    const rows: Array<[string, string]> = [];
    if (cs.model && cs.model !== '—') rows.push([t('hw.col.model'), esc(cs.model)]);
    const topo: string[] = [];
    if (c?.sockets > 1) topo.push(t('detail.sockets', { n: c.sockets }));
    if (c?.cores) topo.push(tn('detail.cores', c.cores));
    if (c?.threads) topo.push(tn('detail.threads', c.threads));
    if (topo.length) rows.push([t('hw.topology'), sepsText(topo)]);
    // A base clock is only worth a row when it differs from the maximum:
    // platforms without a separate base rating (ARM boards, AMD under
    // cpufreq) report the same figure for both.
    const maxMhz = Number(c?.max_mhz) || 0;
    if (cs.base && Math.abs(cs.base - maxMhz) >= 50) rows.push([t('hw.baseFreq'), esc(ghz(cs.base))]);
    if (maxMhz) rows.push([t('hw.maxFreq'), esc(ghz(maxMhz))]);
    if (c?.mhz) rows.push([t('hw.currentFreq'), esc(ghz(Number(c.mhz)))]);
    if (c?.l3_cache) rows.push([t('hw.l3'), esc(cacheText(String(c.l3_cache), Number(c.l3_instances) || 0))]);
    if (Array.isArray(hw.load) && hw.load.length >= 3) {
      rows.push([t('hw.load'), `<span class="${toneCls(markOf(hw, 'load'))} tnum">${hw.load.slice(0, 3).map((v: number) => num(v, 2)).join(' / ')}</span>`]);
    }
    if (rows.length) out.push(section('hw.processor', 'cpu', 0, kv(rows)));
  }

  // Memory: totals, then the modules.
  {
    const m = hw.memory;
    const dimms: any[] = Array.isArray(m?.dimms) ? m.dimms : [];
    const rows: Array<[string, string]> = [];
    const installed = dimms.length ? dimms.reduce((acc: number, d: any) => acc + (Number(d.size_bytes) || 0), 0) : Number(m?.total_bytes) || 0;
    const countNote = dimms.length === 1 ? t('hw.module') : dimms.length ? t('hw.modules', { n: dimms.length }) : '';
    if (installed) rows.push([t('hw.total'), esc(bytes(installed, true)) + (countNote ? ` <span class="t-3">· ${esc(countNote)}</span>` : '')]);
    if (m) rows.push([t('hw.col.ecc'), esc(m.ecc_supported ? t('hw.eccSupported') : t('hw.eccNot'))]);
    if (m?.ecc_supported) {
      // -1: the modules are ECC but the kernel has no error-reporting driver
      // for this memory controller, so there are no counts to show.
      const ce = Number(m.ecc_correctable);
      const ue = Number(m.ecc_uncorrectable);
      if (ce < 0 && ue < 0) rows.push([t('hw.eccErrors'), `<span class="t-3">${esc(t('detail.eccNone'))}</span>`]);
      else {
        const recent = Number(m.ecc_recent) || 0;
        rows.push([
          t('hw.eccErrors'),
          `<span class="${toneCls(markOf(hw, 'memory/ecc'))}">${esc(t('detail.eccCounts', { ce: int(Math.max(0, ce)), ue: int(Math.max(0, ue)) }))}</span>${recent ? ` <span class="t-3">${esc(t('hw.eccRecent', { n: int(recent) }))}</span>` : ''}`,
        ]);
      }
    }
    let modules = '';
    if (dimms.length) {
      // Columns nobody reports (part numbers in the public view, clocks on
      // platforms that do not expose them) are dropped, not dashed out.
      const withPart = dimms.some((d: any) => d.part_number);
      const withSpeed = dimms.some((d: any) => d.speed_mts || d.configured_mts);
      const trs = dimms.map((d: any) => [
        // Apple silicon reports one slot-less "Unified" entry; show it in the same table.
        `<span class="font-semibold mono">${esc(/^unified$/i.test(String(d.locator || '')) ? t('hw.unifiedMemory') : d.locator || '—')}</span>`,
        esc(bytes(d.size_bytes || 0, true)),
        esc(d.type || '—'),
        ...(withSpeed
          ? [
              `${d.speed_mts ? `${plainInt(d.speed_mts)} MT/s` : '—'}${d.speed_nominal ? `<span class="t-3">${esc(t('hw.nominal'))}</span>` : ''}${d.configured_mts && d.configured_mts !== d.speed_mts ? `<span class="t-3">${esc(t('hw.configured', { v: `${plainInt(d.configured_mts)} MT/s` }))}</span>` : ''}`,
            ]
          : []),
        esc(d.manufacturer || '—'),
        ...(withPart ? [`<span class="mono">${esc(d.part_number || '—')}</span>`] : []),
        d.ecc ? esc(t('common.yes')) : esc(t('common.no')),
      ]);
      const head = [t('hw.col.slot'), t('hw.col.size'), t('hw.col.type'), ...(withSpeed ? [t('hw.col.speed')] : []), t('hw.col.manufacturer'), ...(withPart ? [t('hw.col.part')] : []), t('hw.col.ecc')];
      let widths: string[] = [];
      if (withSpeed && withPart) widths = ['12%', '9%', '8%', '29%', '12%', '22%', '8%'];
      else if (withSpeed) widths = ['14%', '11%', '10%', '37%', '18%', '10%'];
      else if (withPart) widths = ['16%', '12%', '12%', '20%', '30%', '10%'];
      else widths = ['24%', '20%', '20%', '24%', '12%'];
      // A dual-socket board lists 16 to 32 identical modules, which pushed
      // disks and NICs a screen further down. The rows carry inventory, not
      // health (ECC errors are counted per controller, above), so long lists
      // fold to the first few; it never folds away just one or two rows.
      const fold = trs.length > DIMMS_SHOWN + 2 && !open.has('dimms');
      const shown = fold ? trs.slice(0, DIMMS_SHOWN) : trs;
      const toggle =
        trs.length > DIMMS_SHOWN + 2
          ? `<div class="mt-2">${sensorToggle('dimms', !fold, fold ? t('detail.moreIssues', { n: trs.length - DIMMS_SHOWN }) : t('detail.lessIssues'))}</div>`
          : '';
      modules = `<div class="${rows.length ? 'mt-3' : ''}">${table(head, shown, widths)}${toggle}</div>`;
    }
    if (rows.length || modules) out.push(section('hw.memory', 'memory', dimms.length, kv(rows) + modules));
  }

  // Storage
  if (Array.isArray(hw.disks) && hw.disks.length) {
    const detail = hw.disks.some((d: any) => d.temp_c != null || d.power_on_hours != null || d.wear_pct != null || d.reallocated != null || d.pending != null || d.media_errors != null);
    // Disks read through a RAID controller name it only where there are
    // several: "megaraid,0" is otherwise plain enough.
    const vias = new Set(hw.disks.map((d: any) => d.via).filter(Boolean));
    const rows = hw.disks.map((d: any, i: number) => {
      const mk = (f: string) => markOf(hw, `disks/${i}/${f}`);
      const vol = isVolume(d);
      // A disk behind a RAID controller that has stopped answering (agents
      // 1.1.2+) is amber only where the server raised it, and grey where the
      // controller as a whole is the issue.
      const smart = vol
        ? `<span class="t-3" title="${attr(t('hw.raidVolumeSmart'))}">—</span>`
        : d.smart_status === 'failed'
          ? pill('crit', t('hw.smart.failed'))
          : d.smart_status === 'passed'
            ? pill('ok', t('hw.smart.passed'))
            : d.smart_status === 'no-answer'
              ? `<span title="${attr(t('hw.smart.noAnswerTitle'))}">${pill(mk('smart') === 'warn' ? 'warn' : 'unknown', t('hw.smart.noAnswer'))}</span>`
              : pill('unknown', t('hw.smart.unknown'));
      const kind = [vol ? t('hw.raidVolume') : d.type ? diskType(d.type) : '', d.via && vias.size > 1 ? String(d.via) : ''].filter(Boolean).map(esc);
      // Life: the percentage on its own line; total written and (only when
      // it has dropped) spare capacity underneath, so the column stays narrow.
      let life = '—';
      if (d.wear_pct != null || d.written_bytes || (d.spare_avail_pct != null && d.spare_avail_pct < 100)) {
        const left = d.wear_pct != null ? Math.max(0, 100 - Number(d.wear_pct)) : null;
        const main = left == null ? '—' : `<span class="${toneCls(worst(mk('wear'), mk('spare')))}">${left.toFixed(0)}%</span>`;
        const sub: string[] = [];
        if (d.spare_avail_pct != null && d.spare_avail_pct < 100) sub.push(esc(t('hw.spare', { pct: num(d.spare_avail_pct, 0) })));
        if (d.written_bytes) sub.push(`${esc(bytesDecimal(d.written_bytes))} ${esc(t('hw.written'))}`);
        life = main + (sub.length ? `<div class="t-3 text-[12px]">${sepsHtml(sub)}</div>` : '');
      }
      const sectors: string[] = [];
      if (d.media_errors) sectors.push(esc(t('hw.media', { n: int(d.media_errors) })));
      if (d.reallocated != null && d.reallocated > 0) sectors.push(esc(t('hw.realloc', { n: int(d.reallocated) })));
      if (d.pending != null && d.pending > 0) sectors.push(esc(t('hw.pending', { n: int(d.pending) })));
      // Serial and firmware: what an RMA ticket or a firmware advisory asks for.
      // (A RAID volume's serial is its WWN, not a disk's: agents 1.1.2+ leave it out.)
      const ids = [d.serial && !vol ? `<span class="mono">SN ${esc(d.serial)}</span>` : '', d.firmware ? esc(t('hw.firmwareShort', { v: d.firmware })) : ''].filter(Boolean);
      // Every cell puts its fact first and what qualifies it underneath (the
      // kind of drive, the serial, the IOPS), and the lists of parts wrap
      // between parts: ten columns then fit the widest dialog.
      return [
        `<span class="font-semibold">${esc(d.device)}</span>${kind.length ? `<div class="t-3 text-[12px]">${sepsHtml(kind)}</div>` : ''}`,
        `<div class="wrap">${esc(d.model || '—')}</div>${ids.length ? `<div class="t-3 text-[12px]">${sepsHtml(ids)}</div>` : ''}`,
        d.size_bytes ? esc(bytesDecimal(d.size_bytes)) : '—',
        smart,
        ...(detail
          ? [
              `<span class="${toneCls(mk('temp'))}">${temp(d.temp_c)}</span>`,
              d.power_on_hours != null ? esc(hours(d.power_on_hours, zh)) : '—',
              life,
              sectors.length
                ? `<div class="${toneCls(worst(mk('media'), mk('realloc'), mk('pending')))}">${sepsHtml(sectors)}</div>`
                : d.reallocated != null || d.pending != null || d.media_errors != null
                  ? '0'
                  : '—',
            ]
          : []),
        // A disk behind a controller has no IO counters of its own: its volume has.
        d.via ? '<span class="t-3">—</span>' : `${ratePair(speedMB(d.read_mb_s), speedMB(d.write_mb_s))}<div class="t-3 text-[12px]">${int(d.read_iops)} / ${int(d.write_iops)} IOPS</div>`,
        d.via ? '<span class="t-3">—</span>' : miniBar(d.util_pct, 48),
      ];
    });
    const head = [t('hw.col.device'), t('hw.col.model'), t('hw.col.size'), t('hw.col.smart'), ...(detail ? [t('hw.col.temp'), t('hw.col.hours'), t('hw.col.life'), t('hw.col.sectors')] : []), t('hw.col.io'), t('hw.col.util')];
    // The hint is about a missing smartctl, so it only applies to drives that
    // implement SMART at all: SD cards and eMMC chips never do, and telling
    // their owner to install smartmontools would send them after nothing.
    // A RAID volume has none either: the controller section says how its
    // disks are read.
    const smartCapable = hw.disks.some((d: any) => !['sd', 'emmc', 'raid'].includes(String(d.type || '').toLowerCase()));
    const hint = detail || !smartCapable ? '' : `<p class="text-[12px] t-3 mt-2">${esc(t('hw.smartHint'))}</p>`;
    out.push(section('hw.disks', 'hard-drive', hw.disks.length, table(head, rows) + hint));
  }

  // Hardware RAID controllers (agents 1.1.2+): their volumes, the disks read
  // through them and whether that works. Plain text, unless the server raised
  // an issue about it (no disk read through it for an hour).
  if (Array.isArray(hw.controllers) && hw.controllers.length) {
    const disks: any[] = Array.isArray(hw.disks) ? hw.disks : [];
    const state: Record<string, string> = {
      ok: 'hw.pt.ok',
      direct: 'hw.pt.direct',
      'no-answer': 'hw.pt.noAnswer',
      off: 'hw.pt.off',
      'no-smartctl': 'hw.pt.noSmartctl',
      'old-smartctl': 'hw.pt.oldSmartctl',
      timeout: 'hw.pt.timeout',
      error: 'hw.pt.error',
      unsupported: 'hw.pt.unsupported',
    };
    const rows = hw.controllers.map((c: any, i: number) => {
      const behind = c.path ? disks.filter((d) => d.via === c.path).length : 0;
      const ids = [c.driver ? esc(c.driver) : '', c.path ? esc(c.path) : ''].filter(Boolean);
      const pt = String(c.passthrough || '');
      const ptText = state[pt] ? t(state[pt]) : pt === '' && c.path ? t('hw.pt.pending') : pt;
      return [
        `<span class="font-semibold">${esc(c.name || c.driver || '—')}</span>${ids.length ? `<div class="t-3 text-[12px] mono">${sepsHtml(ids)}</div>` : ''}`,
        Array.isArray(c.volumes) && c.volumes.length ? esc(c.volumes.join(', ')) : '<span class="t-3">—</span>',
        behind ? int(behind) : '<span class="t-3">—</span>',
        ptText ? `<span class="${toneCls(markOf(hw, `controllers/${i}/passthrough`)) || (pt === 'ok' || pt === 'direct' ? '' : 't-3')}">${esc(ptText)}</span>` : '<span class="t-3">—</span>',
      ];
    });
    out.push(
      section(
        'hw.controllers',
        'circuit-board',
        hw.controllers.length,
        table([t('hw.col.controller'), t('hw.col.volumes'), t('hw.col.behind'), t('hw.col.passthrough')], rows, ['38%', '16%', '14%', '32%']),
      ),
    );
  }

  if (Array.isArray(hw.filesystems) && hw.filesystems.length) {
    const rows = hw.filesystems.map((f: any) => [
      `<span class="font-semibold mono">${esc(f.mount)}</span>${f.device ? `<div class="t-3 text-[12px] mono">${esc(f.device)}</div>` : ''}`,
      esc(f.fstype || '—'),
      `${esc(bytes(f.used_bytes || 0))} <span class="t-3">/ ${esc(bytes(f.total_bytes || 0))}</span>`,
      miniBar(f.used_pct),
    ]);
    out.push(section('hw.filesystems', 'database', hw.filesystems.length, table([t('hw.col.mount'), t('hw.col.fstype'), t('hw.col.used'), t('hw.col.usage')], rows, ['34%', '12%', '26%', '28%'])));
  }

  const raidRows: string[][] = [];
  (Array.isArray(hw.raid) ? hw.raid : []).forEach((r: any) => {
    const inactive = String(r.state || '').toLowerCase() === 'inactive';
    const degraded = r.degraded || (Number(r.disks_total) > 0 && Number(r.disks_active) < Number(r.disks_total));
    const state = inactive ? pill('crit', t('hw.inactive')) : degraded ? pill('crit', t('hw.degraded')) : pill('ok', t('hw.healthy'));
    // What the progress belongs to (agents 1.1.1+): only a recovery rebuilds
    // a member; the monthly check, a resync and a reshape are routine.
    let op = '';
    if (r.rebuild_pct != null) {
      const pct = num(r.rebuild_pct);
      const sync = String(r.sync || '');
      op =
        ' ' +
        (sync === 'check'
          ? pill('info', t('hw.checking', { pct }))
          : sync === 'resync'
            ? pill('info', t('hw.resyncing', { pct }))
            : sync === 'reshape'
              ? pill('info', t('hw.reshaping', { pct }))
              : pill('warn', t('hw.rebuilding', { pct })));
    }
    const level = String(r.level || '');
    raidRows.push([
      `<span class="font-semibold mono">${esc(r.name)}</span>`,
      esc(/^raid\d+$/i.test(level) ? `RAID ${level.slice(4)}` : level || 'md'),
      Number(r.disks_total) > 0 ? `${int(r.disks_active)} / ${int(r.disks_total)}` : '<span class="t-3">—</span>',
      `${state}${op}`,
    ]);
  });
  // A pool as an array: its layout, its disks online / in all, its state with
  // any errors and a resilver. Agents before 1.0.15 read only the name and
  // the state (and never the errors), so the members say nothing then.
  (Array.isArray(hw.zfs) ? hw.zfs : []).forEach((z: any, i: number) => {
    const st = String(z.state || '').trim().toUpperCase();
    // How full the pool is (agents 1.1.1+): a dataset's free space is the
    // pool's, so the filesystems above cannot say it.
    const size = Number(z.size_bytes) || 0;
    const fill = size
      ? `<div class="t-3 text-[12px]" title="${attr(t('hw.zfsCapTitle'))}">${esc(bytes(z.alloc_bytes))} / ${esc(bytes(size))} · <span class="${toneCls(markOf(hw, `zfs/${i}/capacity`))}">${int(z.cap_pct)}%</span></div>`
      : '';
    const errors = Number(z.errors) || 0;
    const errorText = errors ? ` <span class="text-[var(--warn)]">${esc(tn('hw.zfsErrors', errors, { n: int(errors) }))}</span>` : '';
    // ZFS calls its rebuild a resilver (as the health issue does).
    const rebuild = z.rebuild_pct != null ? ' ' + pill('warn', t('hw.resilvering', { pct: num(z.rebuild_pct) })) : '';
    raidRows.push([
      `<span class="font-semibold mono">${esc(z.name)}</span>${fill}`,
      z.layout ? `ZFS ${esc(z.layout)}` : 'ZFS',
      z.devices_total ? `${int(z.devices_online)} / ${int(z.devices_total)}` : '<span class="t-3">—</span>',
      `${st ? pill(st === 'ONLINE' ? 'ok' : 'crit', ZFS_STATES[st] ? t(ZFS_STATES[st]) : st, t('hw.zpoolState', { s: st })) : '<span class="t-3">—</span>'}${errorText}${rebuild}`,
    ]);
  });
  if (raidRows.length) out.push(section('hw.raid', 'layers', raidRows.length, table([t('hw.col.array'), t('hw.col.level'), t('hw.col.members'), t('hw.col.state')], raidRows)));

  // Network
  if (Array.isArray(hw.network) && hw.network.length) {
    const rows = hw.network.map((n: any, i: number) => {
      const mk = (f: string) => markOf(hw, `network/${i}/${f}`);
      const up = n.oper_state === 'up';
      const idle = n.admin_state === 'down' && !n.rx_bytes && !n.tx_bytes; // unconfigured port: no figures to show
      const errs = (Number(n.rx_errors) || 0) + (Number(n.tx_errors) || 0);
      const drops = (Number(n.rx_dropped) || 0) + (Number(n.tx_dropped) || 0);
      const recent = Number(n.err_recent) || 0;
      // The port's controller and hardware address (agents 1.1.1+; the address only for admins).
      const ids = [n.model ? esc(n.model) : '', n.mac ? `<span class="mono">${esc(n.mac)}</span>` : ''].filter(Boolean);
      const link = mk('link');
      return [
        `<span class="font-semibold mono">${esc(n.name)}</span>${ids.length ? `<div class="t-3 text-[12px] wrap">${sepsHtml(ids)}</div>` : ''}`,
        `<span class="${toneCls(mk('speed'))}">${esc(linkSpeed(n.speed_mbps))}</span>${n.duplex && n.duplex !== 'unknown' && up ? ` <span class="${toneCls(mk('duplex')) || 't-3'}">${esc(n.duplex === 'full' ? t('hw.duplexFull') : n.duplex === 'half' ? t('hw.duplexHalf') : n.duplex)}</span>` : ''}`,
        up
          ? pill('ok', t('hw.up'))
          : n.admin_state === 'down'
            ? pill('unknown', t('detail.linkDisabled'))
            : n.oper_state === 'unknown' || !n.oper_state
              ? pill('unknown', t('detail.linkUnknown'))
              : pill(link === 'crit' ? 'crit' : link ? 'warn' : 'unknown', t('detail.linkDown')),
        idle ? '—' : `<span class="t-3">↓</span> ${esc(speedMB(n.rx_mb_s))} <span class="t-3">·</span> <span class="t-3">↑</span> ${esc(speedMB(n.tx_mb_s))}`,
        idle ? '—' : `${esc(bytes(n.rx_bytes || 0))} <span class="t-3">/</span> ${esc(bytes(n.tx_bytes || 0))}`,
        // Lifetime totals are informational; what matters is growth, which the
        // server reports as err_recent (last ~20 min) and flags from 50 up.
        idle
          ? '—'
          : `<span class="${toneCls(mk('errors'))}">${int(errs)}</span>${recent ? ` <span class="t-3">+${int(recent)}</span>` : ''} <span class="t-3">/</span> ${int(drops)}`,
      ];
    });
    out.push(
      section(
        'hw.network',
        'network',
        hw.network.length,
        table([t('hw.col.device'), t('hw.col.link'), t('hw.col.state'), t('hw.col.rate'), `${t('detail.totalIn')} / ${t('detail.totalOut')}`, t('hw.col.errors')], rows),
      ),
    );
  }

  // GPU (compute cards with counters)
  if (Array.isArray(hw.gpus) && hw.gpus.length) {
    const rows = hw.gpus.map((g: any, i: number) => [
      `<span class="font-semibold">${esc(g.name)}</span>`,
      g.util_pct != null && (g.util_pct > 0 || g.mem_total_mb > 0) ? miniBar(g.util_pct) : '—',
      // MiB, as the drivers count it; written as every other memory size is,
      // used then total in grey, as in the filesystems' table.
      g.mem_total_mb > 0 ? `${esc(bytes(g.mem_used_mb * 1048576))} <span class="t-3">/ ${esc(bytes(g.mem_total_mb * 1048576))}</span>` : '—',
      g.temp_c > 0 ? `<span class="${toneCls(markOf(hw, `gpus/${i}/temp`))}">${temp(g.temp_c)}</span>` : '—',
    ]);
    out.push(section('hw.gpu', 'zap', hw.gpus.length, table([t('hw.col.device'), t('hw.col.usage'), t('hw.col.memory'), t('hw.col.temp')], rows)));
  }

  // Sensors
  if (Array.isArray(hw.sensors) && hw.sensors.length) {
    out.push(section('hw.sensors', 'thermometer', hw.sensors.length, renderSensors(hw, open)));
  }

  // System: identity and firmware, the way an inventory sheet lists it.
  {
    const sy = hw.system || {};
    const rows: Array<[string, string]> = [];
    const machine = [sy.vendor, sy.product].filter(Boolean).join(' ');
    if (machine) rows.push([t('detail.machine'), esc(machine)]);
    if (sy.serial) rows.push([t('detail.serial'), `<span class="mono">${esc(sy.serial)}</span>`]);
    // Boards that carry the same name as the product (Intel server boards) add nothing.
    if (sy.board && sy.board !== sy.product) rows.push([t('detail.board'), esc(sy.board)]);
    if (sy.bios) rows.push([t('hw.firmware'), esc(biosText(String(sy.bios), getLang() === 'zh'))]);
    if (Array.isArray(sy.display_adapters) && sy.display_adapters.length) {
      const names = sy.display_adapters.map((n: string) => (/aspeed|matrox/i.test(n) ? `${esc(n)}<span class="t-3">${esc(t('hw.onboard'))}</span>` : esc(n)));
      rows.push([t('hw.graphics'), sepsHtml(names)]);
    }
    const k = kernelRow(s);
    if (k) rows.push(k);
    if (s.agentVersion) rows.push([t('detail.agent'), esc(s.agentVersion)]);
    if (hw.collected_at) {
      const d = new Date(hw.collected_at);
      // The date too once it is not today: an offline host's last inventory
      // can be days old, and a bare "04:48:42" would read as this morning.
      if (!isNaN(d.getTime())) rows.push([t('detail.hwCollected'), `<span title="${attr(fullStamp(d))}">${esc(stampText(d))}</span>`]);
    }
    if (rows.length) out.push(section('hw.system', 'info', 0, kv(rows)));
  }

  if (!out.length) out.push(`<div class="d-card p-6 text-center text-[13px] t-3">${esc(t('detail.noHardware'))}</div>`);
  return out.join('');
}
