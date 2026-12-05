/** User tags: plain labels the admin gives a server (its role, its rack, its owner). */
import { esc } from '../core/dom';
import type { Server } from './state';

export function renderTag(tag: string): string {
  return `<span class="tag" title="${esc(tag)}"><span class="tag-text">${esc(tag)}</span></span>`;
}

export function renderTags(s: Server): string {
  return s.tags.map(renderTag).join('');
}
