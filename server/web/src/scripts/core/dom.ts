/** Tiny DOM helpers. All dynamic markup goes through esc() / attr(). */

const SVG_NS = 'http://www.w3.org/2000/svg';
const SVG_BANNED = /^(script|foreignobject|iframe|object|embed|animate|animatemotion|animatetransform|set|handler|listener)$/i;

/**
 * Reduce untrusted SVG markup (operator logo, icon CDN responses) to inert
 * drawing, safe for innerHTML; null when it is not a usable <svg>. The
 * document itself must be an <svg> in the SVG namespace. Elements are judged
 * by namespace and local name
 * (an XML document keeps prefixes and case, so <s:script> or <SCRIPT> must
 * not slip past a test of the written name), and anything outside SVG goes.
 * On every element, the root included (an onload there was kept): event
 * handlers, links other than a #fragment or a data: image, and url(…) of
 * anything else (a paint server fetched from another site learns who views
 * the page), as are stylesheets that fetch anything.
 */
export function sanitizeSvg(src: string, size?: number): string | null {
  try {
    const doc = new DOMParser().parseFromString(src, 'image/svg+xml');
    const svg = doc.documentElement;
    if (!svg || svg.namespaceURI !== SVG_NS || svg.localName !== 'svg' || doc.querySelector('parsererror')) return null;
    svg.querySelectorAll('*').forEach((n) => {
      if (n.namespaceURI !== SVG_NS || SVG_BANNED.test(n.localName)) n.remove();
      // A stylesheet that fetches something (@import, url(…) of another site).
      else if (n.localName.toLowerCase() === 'style' && /@import|url\(\s*['"]?\s*(?!#|data:image\/)/i.test(n.textContent || '')) n.remove();
    });
    [svg, ...Array.from(svg.querySelectorAll('*'))].forEach((n) => {
      Array.from(n.attributes).forEach((a) => {
        const name = a.localName.toLowerCase();
        const val = a.value.trim();
        if (
          name.startsWith('on') ||
          (/href|src/.test(name) && !/^#|^data:image\//i.test(val)) ||
          /javascript:|expression\s*\(/i.test(val) ||
          /url\(\s*['"]?\s*(?!#|data:image\/)/i.test(val)
        ) n.removeAttributeNode(a);
      });
    });
    if (size) {
      svg.setAttribute('width', String(size));
      svg.setAttribute('height', String(size));
    }
    return svg.outerHTML;
  } catch {
    return null;
  }
}

export function esc(v: unknown): string {
  if (v == null) return '';
  return String(v)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#039;');
}
export const attr = esc;

/** "8.00 GiB", "16 threads", "2 × DDR4": a number stays on the line of what follows it. */
export function glueUnits(text: string): string {
  return text.replace(/ × /g, '\u00a0×\u00a0').replace(/(\d) (?=\S)/g, '$1\u00a0');
}

/**
 * A short line of parts ("8 cores · 16 threads · 3.20 GHz") that wraps
 * between parts only, with no separator left at the end or start of a line
 * (see .seps). `parts` are HTML; '' parts are dropped.
 */
export function sepsHtml(parts: string[]): string {
  const ps = parts.filter(Boolean);
  return ps.length ? `<span class="seps"><span>${ps.map((p) => `<span>${p}</span>`).join('')}</span></span>` : '';
}

/** sepsHtml() for plain-text parts, each with its numbers kept by their units. */
export function sepsText(parts: string[]): string {
  return sepsHtml(parts.filter(Boolean).map((p) => esc(glueUnits(p))));
}

export function el<T extends HTMLElement = HTMLElement>(html: string): T {
  const tpl = document.createElement('template');
  tpl.innerHTML = html.trim();
  return tpl.content.firstElementChild as T;
}

export function qs<T extends Element = HTMLElement>(sel: string, root: ParentNode = document): T | null {
  return root.querySelector(sel) as T | null;
}

export function qsa<T extends Element = HTMLElement>(sel: string, root: ParentNode = document): T[] {
  return Array.from(root.querySelectorAll(sel)) as T[];
}

export function setText(node: Element | null, text: string): void {
  if (node && node.textContent !== text) node.textContent = text;
}

export async function copyText(text: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch {
    try {
      const ta = document.createElement('textarea');
      ta.value = text;
      ta.style.position = 'fixed';
      ta.style.opacity = '0';
      document.body.appendChild(ta);
      ta.focus();
      ta.select();
      const ok = document.execCommand('copy');
      ta.remove();
      return ok;
    } catch {
      return false;
    }
  }
}

/** Flash a "copied" state on a button that contains .i-copy / .i-check icons. */
export function flashCopied(btn: HTMLElement, ok: boolean, okTitle: string, failTitle: string): void {
  const copy = btn.querySelector<HTMLElement>('.i-copy');
  const check = btn.querySelector<HTMLElement>('.i-check');
  const original = btn.getAttribute('title') || '';
  if (ok && copy && check) {
    copy.hidden = true;
    check.hidden = false;
    btn.classList.add('is-copied');
  }
  btn.setAttribute('title', ok ? okTitle : failTitle);
  window.setTimeout(() => {
    if (copy && check) { copy.hidden = false; check.hidden = true; }
    btn.classList.remove('is-copied');
    btn.setAttribute('title', original);
  }, 1400);
}

export function debounce<T extends (...a: any[]) => void>(fn: T, ms: number): T {
  let timer: number | null = null;
  return ((...args: any[]) => {
    if (timer) window.clearTimeout(timer);
    timer = window.setTimeout(() => { timer = null; fn(...args); }, ms);
  }) as T;
}
