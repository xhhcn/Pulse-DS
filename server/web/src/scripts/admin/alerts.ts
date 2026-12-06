/**
 * The alert settings (a part of the settings dialog) and the event log
 * dialog. The server decides what is an event and sends the notifications
 * (alerts.go); this page only edits where they go and reads the log back.
 */
import { getLang, t } from '../core/i18n';
import { attr, esc } from '../core/dom';
import { HttpError, errorText, getJSON, redirectToLogin, sendJSON } from '../core/api';
import { icon } from '../core/icons';
import { fullStamp, utcOffset } from '../core/format';
import type { Modal } from '../core/modal';

/* ------------------------------------------------------------------ */
/* Settings                                                             */
/* ------------------------------------------------------------------ */
/** Mirror the server's limits (alerts.go). */
export const MAX_CHANNELS = 10;
const MIN_AFTER = 30;
const MAX_AFTER = 3600;
const DEFAULT_AFTER = 60;
const TELEGRAM_TOKEN = /^[0-9]{3,16}:[A-Za-z0-9_-]{20,80}$/;

type ChannelType = 'telegram' | 'wecom' | 'dingtalk' | 'feishu' | 'slack' | 'discord' | 'webhook';
// The order of the type list: the chat apps first, the generic webhook last.
const TYPES: ChannelType[] = ['telegram', 'wecom', 'dingtalk', 'feishu', 'slack', 'discord', 'webhook'];
type FieldKey = 'url' | 'token' | 'chat_id' | 'secret';

interface Channel {
  id?: string;
  type: ChannelType;
  name?: string;
  enabled: boolean;
  url?: string;
  token?: string;
  chat_id?: string;
  secret?: string;
}

export interface AlertConfig {
  offline_after_secs: number;
  notify_offline: boolean;
  notify_reboot: boolean;
  notify_hardware: boolean;
  language: 'zh' | 'en';
  time_zone?: string;
  channels: Channel[];
}

interface FieldSpec {
  key: FieldKey;
  label: string;
  placeholder?: string;
  hint?: string;
  required?: boolean;
  full?: boolean;
}

// What each kind needs: its address (for Telegram the bot's token and the
// chat, the address only for a relay), and for the kinds that sign their
// requests the secret.
const FIELDS: Record<ChannelType, FieldSpec[]> = {
  telegram: [
    { key: 'token', label: 'alerts.f.botToken', placeholder: '123456789:AAF…', required: true },
    { key: 'chat_id', label: 'alerts.f.chatId', placeholder: '-1001234567890', required: true },
    { key: 'url', label: 'alerts.f.apiUrl', placeholder: 'https://api.telegram.org', hint: 'alerts.f.apiUrlHint', full: true },
  ],
  wecom: [{ key: 'url', label: 'alerts.f.robotUrl', placeholder: 'https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=…', required: true, full: true }],
  dingtalk: [
    { key: 'url', label: 'alerts.f.robotUrl', placeholder: 'https://oapi.dingtalk.com/robot/send?access_token=…', required: true, full: true },
    { key: 'secret', label: 'alerts.f.signSecret', placeholder: 'SEC…', hint: 'alerts.f.dingtalkSecretHint', full: true },
  ],
  feishu: [
    { key: 'url', label: 'alerts.f.robotUrl', placeholder: 'https://open.feishu.cn/open-apis/bot/v2/hook/…', required: true, full: true },
    { key: 'secret', label: 'alerts.f.signSecret', hint: 'alerts.f.feishuSecretHint', full: true },
  ],
  slack: [{ key: 'url', label: 'alerts.f.hookUrl', placeholder: 'https://hooks.slack.com/services/…', required: true, full: true }],
  discord: [{ key: 'url', label: 'alerts.f.hookUrl', placeholder: 'https://discord.com/api/webhooks/…', required: true, full: true }],
  webhook: [
    { key: 'url', label: 'alerts.f.hookUrl', placeholder: 'https://example.com/hooks/pulse-ds', required: true, full: true },
    { key: 'secret', label: 'alerts.f.signSecret', hint: 'alerts.f.webhookSecretHint', full: true },
  ],
};

/** The time zone this browser runs in: notification times are written in it. */
export function browserZone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || '';
  } catch {
    return '';
  }
}

const el = <T extends HTMLElement = HTMLElement>(id: string) => document.getElementById(id) as T;
// What each card holds for every field, whichever kind it shows: switching
// the kind back and forth loses nothing typed.
const cardValues = new WeakMap<HTMLElement, Record<FieldKey, string>>();
let cardSeq = 0;
// The zone of the settings as saved, for the line under the language.
let savedZone = '';

function channelsBox(): HTMLElement {
  return el('s-al-channels');
}

function cards(): HTMLElement[] {
  return Array.from(channelsBox().querySelectorAll<HTMLElement>('.al-ch'));
}

/** Read the shown fields into the card's store. */
function keepValues(card: HTMLElement): Record<FieldKey, string> {
  const vals = cardValues.get(card) || { url: '', token: '', chat_id: '', secret: '' };
  card.querySelectorAll<HTMLInputElement>('[data-field]').forEach((i) => (vals[i.dataset.field as FieldKey] = i.value));
  cardValues.set(card, vals);
  return vals;
}

function renderFields(card: HTMLElement, type: ChannelType): void {
  const vals = keepValues(card);
  const box = card.querySelector('.al-ch-fields') as HTMLElement;
  const uid = card.dataset.uid;
  box.innerHTML = FIELDS[type]
    .map((f) => {
      const id = `al-${uid}-${f.key}`;
      const hint = f.hint ? `<p id="${id}-hint" class="field-hint">${esc(t(f.hint))}</p>` : '';
      // A credential: no spelling help, no autofill, no capitalising.
      return `<div class="${f.full ? 'is-full' : ''}">
        <label class="field-label" for="${id}">${esc(t(f.label))}</label>
        <input id="${id}" class="input mono" data-field="${f.key}" value="${attr(vals[f.key] || '')}" placeholder="${attr(f.placeholder || '')}" autocomplete="off" autocapitalize="off" spellcheck="false"${f.required ? ' aria-required="true"' : ''}${f.hint ? ` aria-describedby="${id}-hint"` : ''} />
        ${hint}
      </div>`;
    })
    .join('');
  box.querySelectorAll('input').forEach((i) => i.addEventListener('input', () => clearCardError(card, i)));
}

function typeName(type: ChannelType): string {
  return t(`alerts.t.${type}`);
}

function renumber(): void {
  cards().forEach((c, i) => c.setAttribute('aria-label', t('alerts.channelN', { n: i + 1 })));
  const add = el<HTMLButtonElement>('s-al-add');
  add.disabled = cards().length >= MAX_CHANNELS;
  el('s-al-empty').hidden = cards().length > 0;
}

function channelCard(ch: Channel): HTMLElement {
  const card = document.createElement('div');
  card.className = 'al-ch subcard';
  card.setAttribute('role', 'group');
  card.dataset.uid = String(++cardSeq);
  card.dataset.id = ch.id || '';
  cardValues.set(card, { url: ch.url || '', token: ch.token || '', chat_id: ch.chat_id || '', secret: ch.secret || '' });
  const type = TYPES.includes(ch.type) ? ch.type : 'telegram';
  card.innerHTML = `
    <div class="al-ch-head">
      <div class="select-wrap al-type">
        <select class="select" aria-label="${attr(t('alerts.type'))}">${TYPES.map((x) => `<option value="${x}"${x === type ? ' selected' : ''}>${esc(typeName(x))}</option>`).join('')}</select>
        <span class="select-caret">${icon('chevron-down', 14)}</span>
      </div>
      <input class="input al-name" maxlength="64" autocomplete="off" value="${attr(ch.name || '')}" placeholder="${attr(t('alerts.namePlaceholder'))}" aria-label="${attr(t('alerts.name'))}" />
      <label class="al-enable"><span class="switch"><input type="checkbox" class="al-on"${ch.enabled ? ' checked' : ''} /><span></span></span><span>${esc(t('alerts.enabled'))}</span></label>
      <button type="button" class="btn btn-sm al-remove" title="${attr(t('alerts.remove'))}" aria-label="${attr(t('alerts.remove'))}">${icon('x', 13)}</button>
    </div>
    <div class="al-ch-fields"></div>
    <div class="al-ch-foot">
      <button type="button" class="btn btn-sm al-test">${icon('send', 13)}<span>${esc(t('alerts.test'))}</span></button>
      <span class="al-result" role="status"></span>
    </div>`;
  renderFields(card, type);
  const select = card.querySelector('select') as HTMLSelectElement;
  select.addEventListener('change', () => {
    renderFields(card, select.value as ChannelType);
    setResult(card, '', '');
  });
  card.querySelector('.al-remove')?.addEventListener('click', () => {
    // Focus goes to the next card's remove button, or to "Add channel".
    const list = cards();
    const next = list[list.indexOf(card) + 1] || list[list.indexOf(card) - 1];
    card.remove();
    renumber();
    ((next?.querySelector('.al-remove') as HTMLElement | null) || el('s-al-add')).focus();
  });
  card.querySelector('.al-test')?.addEventListener('click', () => runTest(card));
  return card;
}

function setResult(card: HTMLElement, text: string, kind: '' | 'ok' | 'err'): void {
  const r = card.querySelector('.al-result') as HTMLElement;
  r.textContent = text;
  r.className = `al-result${kind ? ` is-${kind}` : ''}`;
}

function clearCardError(card: HTMLElement, input: HTMLElement): void {
  if (!input.hasAttribute('aria-invalid')) return;
  input.removeAttribute('aria-invalid');
  setResult(card, '', '');
}

/** The settings as fetched, into the form. */
export function fillAlerts(raw: any): void {
  const cfg: AlertConfig = {
    offline_after_secs: Number(raw?.offline_after_secs) || DEFAULT_AFTER,
    notify_offline: raw?.notify_offline !== false,
    notify_reboot: raw?.notify_reboot !== false,
    notify_hardware: raw?.notify_hardware !== false,
    language: raw?.language === 'en' ? 'en' : 'zh',
    time_zone: String(raw?.time_zone || ''),
    channels: Array.isArray(raw?.channels) ? raw.channels : [],
  };
  el<HTMLInputElement>('s-al-offline').checked = cfg.notify_offline;
  el<HTMLInputElement>('s-al-reboot').checked = cfg.notify_reboot;
  el<HTMLInputElement>('s-al-hw').checked = cfg.notify_hardware;
  el<HTMLInputElement>('s-al-after').value = String(cfg.offline_after_secs);
  el<HTMLSelectElement>('s-al-lang').value = cfg.language;
  el('s-al-after-hint').classList.remove('is-error');
  savedZone = cfg.time_zone || '';
  zoneLine();
  const box = channelsBox();
  box.innerHTML = '';
  cfg.channels.slice(0, MAX_CHANNELS).forEach((ch) => box.appendChild(channelCard(ch)));
  renumber();
}

function zoneLine(): void {
  const z = browserZone();
  const line = el('s-al-zone');
  if (!z) line.textContent = '';
  else if (savedZone && savedZone !== z) line.textContent = t('alerts.zoneChange', { old: savedZone, z });
  else line.textContent = t('alerts.zone', { z });
}

function readCard(card: HTMLElement): Channel {
  const vals = keepValues(card);
  const type = (card.querySelector('select') as HTMLSelectElement).value as ChannelType;
  const ch: Channel = {
    type,
    name: (card.querySelector('.al-name') as HTMLInputElement).value.trim(),
    enabled: (card.querySelector('.al-on') as HTMLInputElement).checked,
  };
  if (card.dataset.id) ch.id = card.dataset.id;
  // Only the fields this kind shows go out.
  FIELDS[type].forEach((f) => {
    const v = (vals[f.key] || '').trim();
    if (v) ch[f.key] = v;
  });
  return ch;
}

function urlProblem(v: string): string {
  if (v.length > 2048) return t('alerts.err.urlLong');
  let u: URL;
  try {
    u = new URL(v);
  } catch {
    return t('alerts.err.url');
  }
  if ((u.protocol !== 'https:' && u.protocol !== 'http:') || !u.host || u.username || u.password) return t('alerts.err.url');
  return '';
}

/** What is wrong with a channel, and in which field; null when nothing. */
function channelProblem(ch: Channel): { field: FieldKey; msg: string } | null {
  for (const f of FIELDS[ch.type]) {
    const v = ch[f.key] || '';
    if (!v) {
      if (f.required) return { field: f.key, msg: t(f.key === 'token' ? 'alerts.err.token' : f.key === 'chat_id' ? 'alerts.err.chatId' : 'alerts.err.url') };
      continue;
    }
    if (f.key === 'url') {
      const p = urlProblem(v);
      if (p) return { field: 'url', msg: p };
    } else if (f.key === 'token' && !TELEGRAM_TOKEN.test(v)) return { field: 'token', msg: t('alerts.err.token') };
    else if (f.key === 'chat_id' && (v.length > 64 || /[\s/?#&]/.test(v))) return { field: 'chat_id', msg: t('alerts.err.chatId') };
    else if (f.key === 'secret' && v.length > 256) return { field: 'secret', msg: t('alerts.err.secret') };
  }
  return null;
}

function markField(card: HTMLElement, field: string, msg: string): void {
  const input = card.querySelector<HTMLInputElement>(`[data-field="${field}"]`) || card.querySelector<HTMLInputElement>('select');
  setResult(card, msg, 'err');
  if (input) {
    input.setAttribute('aria-invalid', 'true');
    input.focus();
  } else card.scrollIntoView({ block: 'nearest' });
}

/** The form as settings to save, or null with the first problem marked. */
function collectAlerts(): AlertConfig | null {
  const afterInput = el<HTMLInputElement>('s-al-after');
  const raw = afterInput.value.trim();
  const after = raw === '' ? DEFAULT_AFTER : Number(raw);
  if (!Number.isInteger(after) || after < MIN_AFTER || after > MAX_AFTER) {
    el('s-al-after-hint').classList.add('is-error');
    afterInput.setAttribute('aria-invalid', 'true');
    afterInput.focus();
    return null;
  }
  const channels: Channel[] = [];
  for (const card of cards()) {
    const ch = readCard(card);
    const p = channelProblem(ch);
    if (p) {
      markField(card, p.field, p.msg);
      return null;
    }
    channels.push(ch);
  }
  return {
    offline_after_secs: after,
    notify_offline: el<HTMLInputElement>('s-al-offline').checked,
    notify_reboot: el<HTMLInputElement>('s-al-reboot').checked,
    notify_hardware: el<HTMLInputElement>('s-al-hw').checked,
    language: el<HTMLSelectElement>('s-al-lang').value === 'en' ? 'en' : 'zh',
    time_zone: browserZone(),
    channels,
  };
}

interface ConfigError {
  field: string;
  channel?: number;
  error: string;
}

function configError(err: unknown): ConfigError | null {
  if (!(err instanceof HttpError) || err.status !== 400) return null;
  try {
    const v = JSON.parse(err.body);
    return v && typeof v.field === 'string' ? v : null;
  } catch {
    return null;
  }
}

/** A refusal the form can point at: the field, in the page's words. */
function showConfigError(ce: ConfigError, card?: HTMLElement): boolean {
  const msgs: Record<string, string> = {
    url: t('alerts.err.url'),
    token: t('alerts.err.token'),
    chat_id: t('alerts.err.chatId'),
    secret: t('alerts.err.secret'),
    type: t('alerts.err.type'),
  };
  if (ce.field === 'offline_after_secs') {
    el('s-al-after-hint').classList.add('is-error');
    el('s-al-after').setAttribute('aria-invalid', 'true');
    el('s-al-after').focus();
    return true;
  }
  const target = card || (ce.channel ? cards()[ce.channel - 1] : undefined);
  if (target && msgs[ce.field]) {
    markField(target, ce.field, msgs[ce.field]);
    return true;
  }
  return false;
}

/**
 * Saves the alert settings. Resolves with what was saved, or null when a
 * field is wrong (marked in place); throws on any other failure.
 */
export async function saveAlerts(): Promise<AlertConfig | null> {
  const cfg = collectAlerts();
  if (!cfg) return null;
  try {
    return await sendJSON<AlertConfig>('POST', '/api/admin/alerts', cfg);
  } catch (err) {
    const ce = configError(err);
    // A zone this server's time zone database does not know: save without
    // it (the server's own zone), rather than refuse the settings.
    if (ce && ce.field === 'time_zone' && cfg.time_zone) {
      cfg.time_zone = '';
      return await sendJSON<AlertConfig>('POST', '/api/admin/alerts', cfg);
    }
    if (ce && showConfigError(ce)) return null;
    if (ce && ce.field === 'channels') throw new Error(t('alerts.err.tooMany', { n: MAX_CHANNELS }));
    throw err;
  }
}

async function runTest(card: HTMLElement): Promise<void> {
  const btn = card.querySelector('.al-test') as HTMLButtonElement;
  if (btn.disabled) return;
  card.querySelectorAll('[aria-invalid]').forEach((i) => i.removeAttribute('aria-invalid'));
  const ch = readCard(card);
  const p = channelProblem(ch);
  if (p) {
    markField(card, p.field, p.msg);
    return;
  }
  btn.disabled = true;
  setResult(card, t('alerts.testing'), '');
  try {
    const res = await sendJSON<{ ok: boolean; error?: string }>('POST', '/api/admin/alerts/test', {
      channel: ch,
      language: el<HTMLSelectElement>('s-al-lang').value,
      time_zone: browserZone(),
    });
    if (res && res.ok) setResult(card, t('alerts.testOk'), 'ok');
    else setResult(card, t('alerts.testFailed', { msg: (res && res.error) || t('common.error') }), 'err');
  } catch (err) {
    if (err instanceof HttpError && err.status === 401) return redirectToLogin('/admin');
    const ce = configError(err);
    if (ce && showConfigError(ce, card)) return;
    if (err instanceof HttpError && err.status === 429) setResult(card, t('alerts.testBusy'), 'err');
    else setResult(card, t('alerts.testFailed', { msg: errorText(err) }), 'err');
  } finally {
    btn.disabled = false;
  }
}

export function setupAlerts(): void {
  el('s-al-add').addEventListener('click', () => {
    if (cards().length >= MAX_CHANNELS) return;
    const card = channelCard({ type: 'telegram', enabled: true });
    channelsBox().appendChild(card);
    renumber();
    (card.querySelector('select') as HTMLElement).focus();
  });
  const after = el<HTMLInputElement>('s-al-after');
  after.addEventListener('input', () => {
    after.removeAttribute('aria-invalid');
    el('s-al-after-hint').classList.remove('is-error');
  });
}

/** The panel in the page's language again (its cards are built in script). */
export function relabelAlerts(): void {
  if (!document.getElementById('s-al-channels')) return;
  const box = channelsBox();
  cards().forEach((card) => {
    const ch = readCard(card);
    const fresh = channelCard(ch);
    fresh.dataset.id = card.dataset.id || '';
    cardValues.set(fresh, keepValues(card));
    renderFields(fresh, ch.type);
    box.replaceChild(fresh, card);
  });
  zoneLine();
  renumber();
}

/* ------------------------------------------------------------------ */
/* Event log                                                            */
/* ------------------------------------------------------------------ */
interface AlertIssue {
  key: string;
  zh: string;
  en: string;
  critical?: boolean;
}

interface AlertEvent {
  seq: number;
  time: string;
  kind: string;
  server_id: string;
  server: string;
  since?: string;
  downtime?: number;
  uptime?: number;
  rebooted?: boolean;
  issues?: AlertIssue[];
  delivery?: string;
  errors?: string[];
}

const PAGE = 100;
let evModal: Modal | null = null;
let evOldest = 0;
let evBusy = false;
let evShown: AlertEvent[] = [];

/** "2 h 5 min" / "2 小时 5 分钟": two units at most. */
export function duration(secs: number): string {
  const s = Math.max(0, Math.round(secs));
  if (s < 60) return t('dur.s', { n: s });
  const m = Math.floor(s / 60);
  if (m < 60) return t('dur.m', { n: m });
  const h = Math.floor(m / 60);
  if (h < 24) return m % 60 ? t('dur.hm', { h, m: m % 60 }) : t('dur.h', { n: h });
  const d = Math.floor(h / 24);
  return h % 24 ? t('dur.dh', { d, h: h % 24 }) : t('dur.d', { n: d });
}

const pad2 = (n: number) => (n < 10 ? '0' : '') + n;

/** "12-06 08:00:12" this year, "2025-12-06 08:00" before it. */
function shortTime(d: Date): string {
  const hm = `${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
  if (d.getFullYear() !== new Date().getFullYear()) return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${hm}`;
  return `${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${hm}:${pad2(d.getSeconds())}`;
}

function severity(ev: AlertEvent): 'crit' | 'warn' | 'ok' | 'info' {
  switch (ev.kind) {
    case 'offline':
      return 'crit';
    case 'recovered':
    case 'hardware_ok':
      return 'ok';
    case 'hardware':
      return (ev.issues || []).some((i) => i.critical) ? 'crit' : 'warn';
    default:
      return 'info';
  }
}

// Issues shown in full per event; the rest of a long list folds away.
const ISSUES_SHOWN = 4;

function issueLines(ev: AlertEvent, zh: boolean): string {
  const lines = (ev.issues || []).map((i) => {
    const text = esc(zh ? i.zh || i.en : i.en || i.zh);
    if (ev.kind === 'hardware_ok') return `<div>${esc(t('events.d.cleared'))}${zh ? '：' : ': '}${text}</div>`;
    const cls = i.critical ? 'is-crit' : 'is-warn';
    return `<div><span class="${cls}">${esc(t(i.critical ? 'events.d.crit' : 'events.d.warn'))}</span>${zh ? '：' : ': '}${text}</div>`;
  });
  if (lines.length <= ISSUES_SHOWN + 1) return lines.join('');
  const rest = lines.slice(ISSUES_SHOWN);
  return `${lines.slice(0, ISSUES_SHOWN).join('')}<details class="ev-more"><summary>${esc(t('events.d.more', { n: rest.length }))}</summary>${rest.join('')}</details>`;
}

function detailHtml(ev: AlertEvent, zh: boolean): string {
  switch (ev.kind) {
    case 'offline':
      return ev.since ? `<div>${esc(t('events.d.lastReport', { t: shortTime(new Date(ev.since)) }))}</div>` : '';
    case 'recovered': {
      const d = duration(ev.downtime || 0);
      return `<div>${esc(t(ev.rebooted ? 'events.d.downRebooted' : 'events.d.down', { d }))}</div>`;
    }
    case 'reboot':
      return ev.uptime ? `<div>${esc(t('events.d.up', { d: duration(ev.uptime) }))}</div>` : '';
    case 'hardware':
    case 'hardware_ok':
      return issueLines(ev, zh);
  }
  return '';
}

function deliveryHtml(ev: AlertEvent): string {
  const state = ev.delivery || 'none';
  const cls = state === 'sent' ? 'is-ok' : state === 'failed' ? 'is-crit' : ['partial', 'dropped', 'stopped'].includes(state) ? 'is-warn' : '';
  const label = t(`events.dl.${state}`);
  const tip = ['none', 'off', 'muted', 'dropped', 'stopped'].includes(state) ? t(`events.dlt.${state}`) : '';
  const head = `<span class="ev-dl-label">${esc(t('events.col.delivery'))}${zhSep()}</span>`;
  return `<div class="ev-delivery ${cls}"${tip ? ` title="${attr(tip)}"` : ''}>${head}${esc(label)}${tip ? `<span class="sr-only">${zhSep()}${esc(tip)}</span>` : ''}</div>`;
}

function zhSep(): string {
  return getLang() === 'zh' ? '：' : ': ';
}

function eventRow(ev: AlertEvent, zh: boolean): string {
  const when = new Date(ev.time);
  const errors = (ev.errors || []).length ? `<div class="ev-errors ${ev.delivery === 'failed' ? 'is-crit' : 'is-warn'}">${ev.errors!.map((e) => esc(e)).join('<br>')}</div>` : '';
  return `<li class="ev-row">
    <div class="ev-time" title="${attr(fullStamp(when))}">${esc(shortTime(when))}</div>
    <div class="ev-server">${esc(ev.server || ev.server_id)}</div>
    <div class="ev-kind"><span class="ev-dot is-${severity(ev)}" aria-hidden="true"></span><span>${esc(t(`events.kind.${ev.kind}`))}</span></div>
    <div class="ev-detail">${detailHtml(ev, zh)}${errors}</div>
    ${deliveryHtml(ev)}
  </li>`;
}

function paintEvents(more: boolean): void {
  const list = el('events-list');
  const frame = el('events-frame');
  const zh = getLang() === 'zh';
  frame.classList.toggle('is-empty', !evShown.length);
  if (!evShown.length) {
    list.innerHTML = `<li class="empty-state"><span class="empty-icon">${icon('history', 20)}</span><div class="empty-title">${esc(t('events.empty.title'))}</div><div class="empty-desc">${esc(t('events.empty.desc'))}</div></li>`;
  } else {
    list.innerHTML = evShown.map((ev) => eventRow(ev, zh)).join('');
  }
  el('events-more-wrap').hidden = !more;
}

let evMore = false;

async function loadEvents(reset: boolean): Promise<void> {
  if (evBusy) return;
  evBusy = true;
  const moreBtn = el<HTMLButtonElement>('events-more');
  const hadFocus = document.activeElement === moreBtn;
  try {
    const q = reset || !evOldest ? '' : `&before=${evOldest}`;
    const data = await getJSON<{ events: AlertEvent[]; more: boolean }>(`/api/admin/events?limit=${PAGE}${q}`);
    const got = Array.isArray(data?.events) ? data.events : [];
    evShown = reset ? got : evShown.concat(got);
    if (got.length) evOldest = got[got.length - 1].seq;
    evMore = data?.more === true;
    paintEvents(evMore);
  } catch (err) {
    if (err instanceof HttpError && err.status === 401) return redirectToLogin('/admin');
    if (reset) {
      el('events-frame').classList.add('is-empty');
      el('events-list').innerHTML = `<li class="empty-state"><span class="empty-icon is-crit">${icon('alert-circle', 20)}</span><div class="empty-title">${esc(t('events.loadFailed'))}</div><div class="empty-desc">${esc(errorText(err))}</div></li>`;
      el('events-more-wrap').hidden = true;
    } else {
      el('events-more-wrap').hidden = false;
    }
  } finally {
    evBusy = false;
    // The last page in: the button goes, and focus to the dialog's own.
    if (hadFocus && el('events-more-wrap').hidden) el('events-modal').querySelector<HTMLElement>('.modal-foot [data-modal-close]')?.focus();
  }
}

export function setupEvents(modal: Modal): void {
  evModal = modal;
  // The older events come in above the button, which stays where it is.
  el('events-more').addEventListener('click', () => loadEvents(false));
}

/** The log's description, with the zone its times are in (named, as the alert settings name it). */
function eventsSub(): void {
  el('events-sub').textContent = t('events.sub', { z: browserZone() || utcOffset(new Date()) });
}

export async function openEvents(): Promise<void> {
  if (!evModal) return;
  eventsSub();
  evShown = [];
  evOldest = 0;
  el('events-frame').classList.add('is-empty');
  el('events-list').innerHTML = `<li class="py-12 text-center text-[13px] t-3">${esc(t('events.loading'))}</li>`;
  el('events-more-wrap').hidden = true;
  // Opened with its rows when they come quickly, so it doesn't flash the
  // loading line and then grow; with the loading line when they don't.
  const load = loadEvents(true);
  await Promise.race([load, new Promise((r) => setTimeout(r, 300))]);
  evModal.open();
  await load;
}

/** The open log in the page's language again. */
export function relabelEvents(): void {
  eventsSub();
  if (evModal?.isOpen && evShown.length) paintEvents(evMore);
}
