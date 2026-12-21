import { api } from './api.js';
import { storageGet } from './util.js';
import { CACHE_KEY, MAX_APP_ICON_BYTES, isValidAppIcon, sanitizeSvgToDataUrl } from './appIconSanitize.js';

export { CACHE_KEY, MAX_APP_ICON_BYTES, isValidAppIcon, sanitizeSvgToDataUrl };

const DEFAULT_FAVICON = '/favicon.svg';
const ICON_URL = '/api/admin/icon';

function loadCached() {
  const v = storageGet(CACHE_KEY, null);
  return isValidAppIcon(v) ? v : null;
}

function cacheIcon(data) {
  try {
    if (data) localStorage.setItem(CACHE_KEY, JSON.stringify(data));
    else localStorage.removeItem(CACHE_KEY);
  } catch {
    /* ignore */
  }
}

export const appIcon = $state({ data: loadCached() });

export function applyFavicon(data) {
  if (typeof document === 'undefined') return;
  const link = document.querySelector('link[rel="icon"]');
  if (!link) return;
  link.setAttribute('type', 'image/svg+xml');
  link.setAttribute('href', data || DEFAULT_FAVICON);
}

applyFavicon(appIcon.data);

/** Adopt the server's app icon (initial state load) without saving it back. */
export function adoptAppIcon(v) {
  const next = isValidAppIcon(v) ? v : null;
  appIcon.data = next;
  cacheIcon(next);
  applyFavicon(next);
}

/** Optimistically update the app icon and persist it via the admin API. */
export async function saveAppIcon(next) {
  const normalized = next == null ? null : (isValidAppIcon(next) ? next : null);
  if (next != null && normalized === null) {
    throw new Error('Invalid SVG app icon.');
  }
  const prev = appIcon.data;
  appIcon.data = normalized;
  cacheIcon(normalized);
  applyFavicon(normalized);
  try {
    const res = await api('PUT', ICON_URL, { icon: normalized });
    adoptAppIcon(res && 'icon' in res ? res.icon : normalized);
  } catch (err) {
    appIcon.data = prev;
    cacheIcon(prev);
    applyFavicon(prev);
    throw err;
  }
}
