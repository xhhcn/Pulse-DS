/** View-model helpers for the public dashboard. */
import { clampPct, uptimeHours } from '../core/format';
import { getLang } from '../core/i18n';
import { countryCode, locationName } from '../core/icons';

export type HealthKey = 'ok' | 'warn' | 'critical' | 'unknown' | '';
export type FilterKey = 'all' | 'online' | 'offline' | 'attention';
export type SortField = 'default' | 'name' | 'location' | 'health' | 'cpu' | 'memory' | 'disk' | 'net' | 'uptime' | 'os';
export const SORT_FIELDS: readonly SortField[] = ['default', 'name', 'location', 'health', 'cpu', 'memory', 'disk', 'net', 'uptime', 'os'];
/** Figures sort largest first when picked, names A to Z. */
export function firstDir(f: SortField): 'asc' | 'desc' {
  return f === 'cpu' || f === 'memory' || f === 'disk' || f === 'net' || f === 'uptime' ? 'desc' : 'asc';
}

export interface Server {
  id: string;
  name: string;
  raw: any;
  online: boolean;
  health: HealthKey;
  issues: string[];
  /** How many leading entries of `issues` are critical (0 on old servers). */
  critCount: number;
  tags: string[];
  cpu: number;
  memory: number;
  disk: number;
  netIn: number;
  netOut: number;
  totalIn: number;
  totalOut: number;
  uptime: string;
  uptimeH: number;
  location: string;
  os: string;
  osIcon: string;
  type: string;
  cpuModel: string;
  memoryInfo: string;
  swapInfo: string;
  diskInfo: string;
  agentVersion: string;
  updatedAt: string;
  /** False for a system that was added in the admin page but whose agent has never pushed. */
  reported: boolean;
  hideTcping: boolean;
  /** The agent reports a hardware inventory (its contents may not be loaded yet). */
  hasHw: boolean;
  /** The inventory, from the last fetch; null until one has been loaded. */
  hardware: any | null;
  /** A newer collection exists than the loaded `hardware`. */
  hwStale: boolean;
  /** When the agent collected its latest inventory ('' without hardware). */
  hwAt: string;
  hwSig: string;
  tcpingSig: string;
}

/*
 * Hardware inventories are not part of the live stream (they are most of its
 * size and change once a minute); a frame only says when the host's inventory
 * was collected (`hardware_at`). The inventory itself is fetched for the host
 * whose dialog is open and kept here, so later frames reuse it. A newer
 * collection marks it stale; the old copy stays on screen until the new one
 * has arrived, so an open hardware tab never blanks.
 */
const hwCache = new Map<string, { at: string; hw: any }>();

export function rememberHardware(id: string, hw: any): void {
  if (hw && typeof hw === 'object') hwCache.set(id, { at: String(hw.collected_at || ''), hw });
}

export function hasHardware(raw: any): boolean {
  return !!(raw?.hardware && typeof raw.hardware === 'object') || !!raw?.hardware_at;
}

export function healthKeyOf(raw: any): HealthKey {
  const h = String(raw?.health || '');
  const hasHw = hasHardware(raw);
  if (h === 'ok' || h === 'warn' || h === 'critical') return h;
  // "unknown" without any hardware snapshot means the agent simply does not
  // report hardware (VPS / old agent): show nothing rather than "Unknown".
  return hasHw ? 'unknown' : '';
}

/**
 * Changes when a new TCPing sample lands (the detail panel then re-reads the
 * history). A target the agent skipped (no route of its address family from
 * this host) adds no history row, so only the skipped state counts for it,
 * not the time of each skip.
 */
export function tcpingSignature(raw: any): string {
  const d = raw?.tcping_data;
  if (!d || typeof d !== 'object') return '';
  return Object.keys(d)
    .sort()
    .map((k) => (d[k]?.skipped === true ? `${k}#skip` : `${k}@${d[k]?.timestamp || ''}`))
    .join('|');
}

export function normalize(raw: any): Server {
  // The server sends the issue list in both languages (index-aligned);
  // older servers only send the Chinese one.
  const zhIssues: string[] = Array.isArray(raw?.health_issues) ? raw.health_issues.map(String) : [];
  const enIssues: string[] = Array.isArray(raw?.health_issues_en) ? raw.health_issues_en.map(String) : [];
  const issues = getLang() !== 'zh' && enIssues.length === zhIssues.length ? enIssues : zhIssues;
  const tags = Array.isArray(raw?.tags) ? raw.tags.filter((t: unknown) => typeof t === 'string') : [];
  const id = String(raw?.id ?? '');
  const hasHw = hasHardware(raw);
  if (raw?.hardware && typeof raw.hardware === 'object') rememberHardware(id, raw.hardware);
  const cached = hasHw ? hwCache.get(id) : undefined;
  const hw = cached ? cached.hw : null;
  const hwAt = String(raw?.hardware?.collected_at || raw?.hardware_at || '');
  const health = healthKeyOf(raw);
  return {
    id,
    name: String(raw?.name || 'unknown'),
    raw,
    online: !(raw?.alert === true),
    health,
    issues,
    critCount: Math.max(0, Math.min(issues.length, Number(raw?.health_critical) || 0)),
    tags,
    cpu: clampPct(raw?.cpu),
    memory: clampPct(raw?.memory),
    disk: clampPct(raw?.disk),
    netIn: Number(raw?.net_in_mb_s) || 0,
    netOut: Number(raw?.net_out_mb_s) || 0,
    totalIn: Number(raw?.total_net_in_bytes) || 0,
    totalOut: Number(raw?.total_net_out_bytes) || 0,
    uptime: String(raw?.time || ''),
    uptimeH: uptimeHours(raw?.time),
    location: String(raw?.location || ''),
    os: String(raw?.os || ''),
    osIcon: String(raw?.os_icon || ''),
    type: String(raw?.virtualization_type || ''),
    cpuModel: String(raw?.cpu_model || ''),
    memoryInfo: String(raw?.memory_info || ''),
    swapInfo: String(raw?.swap_info || ''),
    diskInfo: String(raw?.disk_info || ''),
    agentVersion: String(raw?.agent_version || ''),
    updatedAt: String(raw?.updated_at || ''),
    // The server stores Go's zero time ("0001-01-01T00:00:00Z") until the
    // first push, which parses to a negative timestamp.
    reported: Date.parse(String(raw?.updated_at || '')) > 0,
    hideTcping: raw?.hide_tcping === true,
    hasHw,
    hardware: hw,
    hwStale: !!cached && cached.at !== hwAt,
    hwAt,
    hwSig: hw ? `${health}|${cached!.at}|${issues.join(';')}` : '',
    tcpingSig: tcpingSignature(raw),
  };
}

const HEALTH_RANK: Record<string, number> = { critical: 0, warn: 1, unknown: 2, ok: 3, '': 4 };

export function matchesQuery(s: Server, q: string): boolean {
  if (!q) return true;
  // The location as the page shows it too: the country's name in the page's
  // language and its code, whichever of the two the agent reported.
  const place = s.location ? [locationName(s.location, getLang() === 'zh' ? 'zh-CN' : 'en'), countryCode(s.location)] : [];
  const hay = [s.name, s.location, ...place, s.os, s.cpuModel, s.raw?.ipv4, s.raw?.ipv6, s.type, ...s.tags].join(' | ').toLowerCase();
  return q
    .split(/\s+/)
    .filter(Boolean)
    .every((part) => hay.includes(part));
}

export function matchesFilter(s: Server, f: FilterKey): boolean {
  switch (f) {
    // A host still waiting for its agent is neither (the summary counts it apart).
    case 'online':
      return s.reported && s.online;
    case 'offline':
      return s.reported && !s.online;
    case 'attention':
      return s.health === 'warn' || s.health === 'critical';
    default:
      return true;
  }
}

export function sortServers(list: Server[], field: SortField, dir: 'asc' | 'desc'): Server[] {
  if (field === 'default') return list;
  const m = dir === 'asc' ? 1 : -1;
  const cmpStr = (a: string, b: string) => {
    if (!a && !b) return 0;
    if (!a) return 1; // empty values always last
    if (!b) return -1;
    return a.localeCompare(b, undefined, { numeric: true, sensitivity: 'base' }) * m;
  };
  const cmpNum = (a: number, b: number) => (a - b) * m;
  return [...list].sort((a, b) => {
    switch (field) {
      case 'name':
        return cmpStr(a.name.toLowerCase(), b.name.toLowerCase());
      case 'location':
        return cmpStr(a.location.toLowerCase(), b.location.toLowerCase());
      case 'os':
        return cmpStr(a.os.toLowerCase(), b.os.toLowerCase());
      case 'net':
        return cmpNum(a.netIn + a.netOut, b.netIn + b.netOut);
      case 'uptime':
        return cmpNum(a.uptimeH, b.uptimeH);
      case 'cpu':
        return cmpNum(a.cpu, b.cpu);
      case 'memory':
        return cmpNum(a.memory, b.memory);
      case 'disk':
        return cmpNum(a.disk, b.disk);
      case 'health':
        return cmpNum(HEALTH_RANK[a.health] ?? 4, HEALTH_RANK[b.health] ?? 4);
      default:
        return 0;
    }
  });
}
