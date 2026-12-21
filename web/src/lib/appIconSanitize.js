export const APP_ICON_PREFIX = 'data:image/svg+xml;base64,';
export const MAX_APP_ICON_BYTES = 32 * 1024;
export const MAX_APP_ICON_DATA_URL_LEN = 64 * 1024;
export const CACHE_KEY = 'passman.icon';

const SVG_NS = 'http://www.w3.org/2000/svg';
const DISALLOWED_ELEMENTS = new Set([
  'script',
  'foreignobject',
  'iframe',
  'object',
  'embed',
  'applet',
  'base',
]);

export function isValidAppIcon(v) {
  return typeof v === 'string' && v.startsWith(APP_ICON_PREFIX) && v.length <= MAX_APP_ICON_DATA_URL_LEN;
}

export function bytesToBase64(bytes) {
  let bin = '';
  const chunk = 0x8000;
  for (let i = 0; i < bytes.length; i += chunk) {
    bin += String.fromCharCode(...bytes.subarray(i, i + chunk));
  }
  return btoa(bin);
}

function parseDimension(val) {
  if (typeof val !== 'string') return null;
  const m = /^\s*(\d+(?:\.\d+)?)\s*(?:px)?\s*$/i.exec(val);
  if (!m) return null;
  const n = Number(m[1]);
  return Number.isFinite(n) && n > 0 ? n : null;
}

function cleanElement(el) {
  for (const attr of Array.from(el.attributes || [])) {
    const local = (attr.localName || attr.name).toLowerCase();
    const name = attr.name.toLowerCase();
    if (local.startsWith('on') || name.startsWith('on')) {
      el.removeAttributeNode ? el.removeAttributeNode(attr) : el.removeAttribute(attr.name);
      continue;
    }
    if (local === 'href' || name === 'href' || name === 'xlink:href') {
      if (!String(attr.value ?? '').trim().startsWith('#')) {
        el.removeAttributeNode ? el.removeAttributeNode(attr) : el.removeAttribute(attr.name);
      }
    }
  }

  for (const child of Array.from(el.childNodes || [])) {
    if (child.nodeType === 7) {
      // ProcessingInstruction nodes (e.g. <?xml-stylesheet ...?>) are rejected by the backend.
      child.parentNode?.removeChild(child);
      continue;
    }
    if (child.nodeType !== 1) continue;
    const tag = (child.localName || child.nodeName || '').toLowerCase();
    if (DISALLOWED_ELEMENTS.has(tag)) {
      child.parentNode?.removeChild(child);
      continue;
    }
    cleanElement(child);
  }
}

/**
 * Validates and sanitizes an SVG string into a base64 SVG data URL.
 * Rejects empty files, invalid XML, non-SVG roots, and SVGs over 32 KB.
 */
export function sanitizeSvgToDataUrl(svgText, { DOMParserImpl = DOMParser, XMLSerializerImpl = XMLSerializer } = {}) {
  if (typeof svgText !== 'string' || svgText.trim() === '') {
    throw new Error('The SVG file is empty.');
  }
  const encoder = new TextEncoder();
  if (encoder.encode(svgText).length > MAX_APP_ICON_BYTES) {
    throw new Error('SVG must be at most 32 KB.');
  }

  const doc = new DOMParserImpl().parseFromString(svgText, 'image/svg+xml');
  const hasParserError =
    (typeof doc.getElementsByTagName === 'function' && doc.getElementsByTagName('parsererror').length > 0) ||
    (doc.documentElement && (doc.documentElement.localName || doc.documentElement.nodeName || '').toLowerCase() === 'parsererror');
  if (hasParserError) {
    throw new Error('That file is not valid SVG XML.');
  }

  const svg = doc.documentElement;
  if (!svg || (svg.localName || svg.nodeName || '').toLowerCase() !== 'svg') {
    throw new Error('Root element must be <svg>.');
  }

  cleanElement(svg);

  if (svg.getAttribute('xmlns') !== SVG_NS) {
    svg.setAttribute('xmlns', SVG_NS);
  }
  if (!svg.hasAttribute('viewBox')) {
    const w = parseDimension(svg.getAttribute('width'));
    const h = parseDimension(svg.getAttribute('height'));
    if (w && h) svg.setAttribute('viewBox', `0 0 ${w} ${h}`);
  }

  const serialized = new XMLSerializerImpl().serializeToString(svg);
  const outBytes = encoder.encode(serialized);
  if (outBytes.length === 0) {
    throw new Error('The SVG file is empty.');
  }
  if (outBytes.length > MAX_APP_ICON_BYTES) {
    throw new Error('SVG must be at most 32 KB.');
  }

  return APP_ICON_PREFIX + bytesToBase64(outBytes);
}
