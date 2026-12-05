/**
 * A button that opens a menu of choices (the theme, view and settings menus).
 * One menu is open at a time. Opening one moves focus to its ticked choice;
 * ↑/↓, Home and End move between the choices, and ←/→ between the parts of
 * a menu laid out side by side (the view menu). Only the choice with focus
 * is in the Tab order (a roving tabindex, so a menu that scrolls, as the
 * view menu does on a phone, has keyboard access). A choice closes the menu
 * and puts focus back on the button, unless the menu stays open for several
 * choices (`keepOpen`, as Beszel's view menu); a click elsewhere, Escape or
 * Tab closes it, Escape with focus back on the button. Escape from the menu
 * or its button is the menu's alone: a menu inside a dialog closes without
 * the dialog. The returned function removes the menu's page-wide listeners
 * (a menu rebuilt with its panel).
 */
const closers: Array<() => void> = [];

export interface MenuOptions {
  /** Stay open after a choice (a menu of settings rather than of actions). */
  keepOpen?: boolean;
}

export function menuButton(btn: HTMLElement, menu: HTMLElement, onPick: (item: HTMLElement) => void, opts: MenuOptions = {}): () => void {
  const items = () => Array.from(menu.querySelectorAll<HTMLElement>('[role^="menuitem"]')).filter((i) => !i.hidden && !i.closest('[hidden]'));
  const isOpen = () => !menu.hidden;
  const all = () => menu.querySelectorAll<HTMLElement>('[role^="menuitem"]');
  const close = () => {
    if (!isOpen()) return;
    menu.hidden = true;
    btn.setAttribute('aria-expanded', 'false');
    all().forEach((i) => i.setAttribute('tabindex', '-1'));
  };
  const focusItem = (which: 'checked' | 'first' | 'last') => {
    const list = items();
    const item = which === 'last' ? list[list.length - 1] : (which === 'checked' && list.find((i) => i.getAttribute('aria-checked') === 'true')) || list[0];
    item?.focus();
  };
  const open = (which: 'checked' | 'first' | 'last') => {
    closers.forEach((c) => c !== close && c());
    menu.hidden = false;
    btn.setAttribute('aria-expanded', 'true');
    focusItem(which);
  };
  closers.push(close);
  // Every choice, the hidden ones too: the menu itself is hidden here.
  all().forEach((i) => i.setAttribute('tabindex', '-1'));
  menu.addEventListener('focusin', (e) => {
    const item = (e.target as HTMLElement).closest<HTMLElement>('[role^="menuitem"]');
    if (!item) return;
    all().forEach((i) => i.setAttribute('tabindex', i === item ? '0' : '-1'));
  });

  btn.addEventListener('click', () => (isOpen() ? close() : open('checked')));
  btn.addEventListener('keydown', (e) => {
    if (e.key === 'Escape' && isOpen()) {
      e.preventDefault();
      close();
      return;
    }
    if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return;
    e.preventDefault();
    open(e.key === 'ArrowUp' ? 'last' : 'checked');
  });
  menu.addEventListener('keydown', (e) => {
    // Handled here, before the page: a dialog (modal.ts) leaves a handled
    // Escape alone.
    if (e.key === 'Escape') {
      e.preventDefault();
      close();
      btn.focus();
      return;
    }
    const list = items();
    const at = list.indexOf(document.activeElement as HTMLElement);
    let next = -1;
    if (e.key === 'ArrowDown') next = (at + 1) % list.length;
    else if (e.key === 'ArrowUp') next = at <= 0 ? list.length - 1 : at - 1;
    else if (e.key === 'Home') next = 0;
    else if (e.key === 'End') next = list.length - 1;
    else if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
      // The first choice of the part before or after this one.
      const parts = Array.from(menu.querySelectorAll<HTMLElement>('[data-menu-part]'));
      const here = parts.findIndex((p) => p.contains(document.activeElement));
      if (parts.length < 2 || here < 0) return;
      const to = parts[(here + (e.key === 'ArrowRight' ? 1 : parts.length - 1)) % parts.length];
      const first = list.find((i) => to.contains(i));
      if (first) next = list.indexOf(first);
    }
    // Once Tab has moved focus on (out of the page too, where focusout names
    // no element).
    else if (e.key === 'Tab') window.setTimeout(close);
    if (next < 0) return;
    e.preventDefault();
    list[next].focus();
  });
  menu.addEventListener('click', (e) => {
    const item = (e.target as HTMLElement).closest<HTMLElement>('[role^="menuitem"]');
    if (!item) return;
    if (opts.keepOpen) {
      // Safari does not focus a clicked button: keep the keyboard's place.
      if (document.activeElement !== item) item.focus({ preventScroll: true });
    } else {
      close();
      btn.focus();
    }
    onPick(item);
  });
  const onDocClick = (e: MouseEvent) => {
    const target = e.target as Node;
    // A choice that rebuilt itself is no longer in the menu: not a click outside.
    if (isOpen() && target.isConnected && !menu.contains(target) && !btn.contains(target)) close();
  };
  // Escape with focus elsewhere (on the page after a click on plain text).
  const onDocKey = (e: KeyboardEvent) => {
    if (e.key !== 'Escape' || !isOpen()) return;
    const inside = menu.contains(document.activeElement) || btn === document.activeElement;
    close();
    if (inside) btn.focus();
  };
  document.addEventListener('click', onDocClick);
  document.addEventListener('keydown', onDocKey);
  // Focus that moves on from the button or a choice to anything else closes
  // the menu (a click that focuses nothing is the click handler's).
  const leave = (e: FocusEvent) => {
    const to = e.relatedTarget as Node | null;
    if (to && to !== btn && !menu.contains(to)) close();
  };
  btn.addEventListener('focusout', leave);
  menu.addEventListener('focusout', leave);
  return () => {
    close();
    document.removeEventListener('click', onDocClick);
    document.removeEventListener('keydown', onDocKey);
    const i = closers.indexOf(close);
    if (i >= 0) closers.splice(i, 1);
  };
}
