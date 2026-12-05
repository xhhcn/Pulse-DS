#!/usr/bin/env node
// Regenerates the flags and OS glyphs shipped with the dashboard
// (public/icons) and the manifest the pages read
// (src/scripts/core/icon-manifest.ts). Run it by hand from server/web after
// `npm ci`, with network access — `node scripts/sync-icons.mjs` — and commit
// the result; builds never fetch icons and pages never contact an icon CDN.
//
// Flags: every Unicode regional-indicator flag that Emoji One v1 draws
// (@iconify-json/emojione-v1, a dependency), keyed by ISO 3166-1 alpha-2 code.
// The code → name mapping comes from Unicode's emoji-test.txt (CLDR short
// names, matched against the set's names and aliases) rather than a
// hand-written table, plus the four countries whose v1 names predate their
// current CLDR names. A flag whose drawing is larger than MAX_SVG_BYTES (the
// detailed coats of arms, up to 0.9 MB) is rendered to a 64 px PNG instead,
// with sharp (installed with Astro): at the 18–20 px it is shown at, the two
// look the same.
// OS glyphs: the single-colour Simple Icons marks the dashboard draws in the
// text colour (src/scripts/core/icons.ts OS_GLYPHS), from a pinned release
// of @iconify-json/simple-icons.

import { mkdir, readFile, rm, writeFile } from 'node:fs/promises';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import sharp from 'sharp';

const root = join(dirname(fileURLToPath(import.meta.url)), '..');
const outDir = join(root, 'public', 'icons');

const EMOJI_TEST = 'https://unicode.org/Public/emoji/16.0/emoji-test.txt';
const SIMPLE_ICONS = 'https://cdn.jsdelivr.net/npm/@iconify-json/simple-icons@1.2.105/icons.json';
const MAX_SVG_BYTES = 32 * 1024;
const PNG_SIZE = 64;

// Countries Emoji One v1 knows under an older name.
const FLAG_EXTRA = {
  MM: 'flag-for-myanmar',
  SH: 'flag-for-st-helena',
  TR: 'flag-for-turkey',
  VI: 'flag-for-us-virgin-islands',
};

// Names a location may be written as, besides the CLDR and Emoji One names.
const NAME_ALIASES = {
  usa: 'US', 'united-states-of-america': 'US', america: 'US', uk: 'GB', britain: 'GB', 'great-britain': 'GB', england: 'GB',
  uae: 'AE', korea: 'KR', 'south-korea': 'KR', 'north-korea': 'KP', 'republic-of-korea': 'KR', 'czech-republic': 'CZ',
  'russian-federation': 'RU', burma: 'MM', bosnia: 'BA', 'hong-kong': 'HK', hongkong: 'HK', 'hong-kong-sar': 'HK',
  macau: 'MO', macao: 'MO', 'macau-sar': 'MO', 'macao-sar': 'MO', taiwan: 'TW', holland: 'NL', 'the-netherlands': 'NL',
  'ivory-coast': 'CI', 'cote-d-ivoire': 'CI', 'north-macedonia': 'MK', macedonia: 'MK', palestine: 'PS', eswatini: 'SZ', swaziland: 'SZ',
  'vatican': 'VA', 'holy-see': 'VA', 'turkiye': 'TR', 'east-timor': 'TL', 'cape-verde': 'CV', 'cabo-verde': 'CV',
};

// The glyphs icons.ts can pick (OS_GLYPHS there).
const OS_GLYPHS = [
  'proxmox', 'raspberrypi', 'deepin', 'debian', 'ubuntu', 'linuxmint', 'popos', 'elementary', 'zorin', 'kalilinux',
  'parrotsecurity', 'manjaro', 'endeavouros', 'garudalinux', 'archlinux', 'rockylinux', 'almalinux', 'centos', 'redhat',
  'oracle', 'fedora', 'opensuse', 'alpinelinux', 'gentoo', 'voidlinux', 'slackware', 'nixos', 'solus', 'freebsd',
  'apple', 'windows', 'linux',
];

async function get(url, as = 'text') {
  const res = await fetch(url);
  if (!res.ok) throw new Error(`${url}: HTTP ${res.status}`);
  return as === 'json' ? res.json() : res.text();
}

function slug(s) {
  return s.normalize('NFKD').replace(/[̀-ͯ]/g, '').toLowerCase()
    .replace(/&/g, 'and').replace(/[’']/g, '').replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '');
}

async function main() {
  const set = JSON.parse(await readFile(join(root, 'node_modules', '@iconify-json', 'emojione-v1', 'icons.json'), 'utf8'));
  const [emojiTest, simple] = await Promise.all([get(EMOJI_TEST), get(SIMPLE_ICONS, 'json')]);

  const aliases = set.aliases || {};
  const resolve = (name) => {
    for (let i = 0; i < 5 && aliases[name]; i++) name = aliases[name].parent;
    return set.icons[name] ? name : null;
  };

  const flags = {};
  const names = {};
  const re = /^(1F1[0-9A-F]{2}) (1F1[0-9A-F]{2})\s*; fully-qualified\s*#\s*\S+\s+E[\d.]+\s+flag: (.+)$/;
  for (const line of emojiTest.split('\n')) {
    const m = re.exec(line.trim());
    if (!m) continue;
    const iso = String.fromCharCode(parseInt(m[1], 16) - 0x1f1e6 + 65, parseInt(m[2], 16) - 0x1f1e6 + 65);
    const s = slug(m[3]);
    const hit = resolve(`flag-for-flag-${s}`) || resolve(`flag-for-${s}`);
    if (!hit) continue;
    flags[iso] = hit;
    names[s] = iso;
  }
  for (const [iso, name] of Object.entries(FLAG_EXTRA)) {
    if (!set.icons[name]) throw new Error(`emojione-v1 has no ${name}`);
    flags[iso] = name;
  }
  // The set's own names (and their aliases) for the same flags, then the
  // common alternatives, so "Germany", "Hong Kong" or "USA" find a flag too.
  const byIcon = Object.fromEntries(Object.entries(flags).map(([iso, n]) => [n, iso]));
  for (const n of Object.keys(set.icons)) if (byIcon[n]) names[n.replace(/^flag-for-/, '')] ??= byIcon[n];
  for (const [a, { parent }] of Object.entries(aliases)) {
    const target = resolve(parent);
    if (target && byIcon[target] && a.startsWith('flag-for-')) names[a.replace(/^flag-for-/, '')] ??= byIcon[target];
  }
  for (const [a, iso] of Object.entries(NAME_ALIASES)) if (flags[iso]) names[a] = iso;

  await rm(outDir, { recursive: true, force: true });
  await mkdir(join(outDir, 'flags'), { recursive: true });
  await mkdir(join(outDir, 'os'), { recursive: true });

  const files = {};
  const w = set.width || 16, h = set.height || 16;
  for (const [iso, name] of Object.entries(flags).sort(([a], [b]) => a.localeCompare(b))) {
    const icon = set.icons[name];
    if (icon.rotate || icon.hFlip || icon.vFlip) throw new Error(`${name}: transformed icons are not handled`);
    const iw = icon.width || w, ih = icon.height || h;
    const svg = `<svg xmlns="http://www.w3.org/2000/svg" width="${iw}" height="${ih}" viewBox="${icon.left || 0} ${icon.top || 0} ${iw} ${ih}">${icon.body}</svg>`;
    const base = iso.toLowerCase();
    if (Buffer.byteLength(svg) <= MAX_SVG_BYTES) {
      await writeFile(join(outDir, 'flags', `${base}.svg`), svg);
      files[iso] = `${base}.svg`;
    } else {
      const png = await sharp(Buffer.from(svg), { density: (72 * PNG_SIZE) / Math.max(iw, ih) })
        .resize(PNG_SIZE, PNG_SIZE, { fit: 'contain', background: { r: 0, g: 0, b: 0, alpha: 0 } })
        .png({ compressionLevel: 9, palette: true })
        .toBuffer();
      await writeFile(join(outDir, 'flags', `${base}.png`), png);
      files[iso] = `${base}.png`;
    }
  }

  const os = [];
  for (const g of OS_GLYPHS) {
    const icon = simple.icons[g];
    if (!icon) throw new Error(`simple-icons has no ${g}`);
    const iw = icon.width || simple.width || 24, ih = icon.height || simple.height || 24;
    // A mask: only the shape counts, so the brand-neutral body is kept as is.
    await writeFile(join(outDir, 'os', `${g}.svg`), `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ${iw} ${ih}">${icon.body}</svg>`);
    os.push(g);
  }

  await writeFile(join(outDir, 'ATTRIBUTION.txt'), [
    'Icons shipped with the dashboard (regenerate with scripts/sync-icons.mjs).',
    '',
    'flags/  Emoji One (v1) by Emoji One — CC BY-SA 4.0',
    '        https://github.com/joypixels/emojione-legacy',
    '        https://creativecommons.org/licenses/by-sa/4.0/',
    `        Flags whose drawing exceeds ${MAX_SVG_BYTES / 1024} KB are rendered to ${PNG_SIZE} px PNG`,
    '        files, shared under the same licence.',
    'os/     Simple Icons — CC0 1.0',
    '        https://github.com/simple-icons/simple-icons',
    '',
  ].join('\n'));

  const sortedNames = Object.fromEntries(Object.entries(names).sort(([a], [b]) => a.localeCompare(b)));
  await writeFile(join(root, 'src', 'scripts', 'core', 'icon-manifest.ts'), [
    '// Generated by scripts/sync-icons.mjs — do not edit by hand.',
    '',
    '/** ISO 3166-1 alpha-2 code → its flag under /icons/flags/. */',
    `export const FLAG_FILES: Readonly<Record<string, string>> = ${JSON.stringify(files, null, 2)};`,
    '',
    '/** A country name as a slug ("germany", "hong-kong-sar-china", "usa") → its code. */',
    `export const FLAG_NAMES: Readonly<Record<string, string>> = ${JSON.stringify(sortedNames, null, 2)};`,
    '',
    '/** OS glyphs under /icons/os/<name>.svg. */',
    `export const OS_FILES: ReadonlySet<string> = new Set(${JSON.stringify(os)});`,
    '',
  ].join('\n'));

  const png = Object.values(files).filter((f) => f.endsWith('.png')).length;
  console.log(`flags for ${Object.keys(files).length} codes (${png} as PNG), ${Object.keys(sortedNames).length} names; ${os.length} OS glyphs`);
}

main().catch((err) => { console.error(err); process.exit(1); });
