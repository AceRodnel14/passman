// Unit tests for SVG app icon validation and sanitization (runs via node:test, no extra deps).
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import {
  APP_ICON_PREFIX,
  CACHE_KEY,
  MAX_APP_ICON_BYTES,
  MAX_APP_ICON_DATA_URL_LEN,
  bytesToBase64,
  isValidAppIcon,
  sanitizeSvgToDataUrl,
} from '../src/lib/appIconSanitize.js';

// Minimal XML DOM shim for testing sanitizeSvgToDataUrl under Node without jsdom.
class FakeNode {
  constructor(nodeType) {
    this.nodeType = nodeType;
    this.parentNode = null;
    this.childNodes = [];
  }
  appendChild(child) {
    child.parentNode = this;
    this.childNodes.push(child);
    return child;
  }
  removeChild(child) {
    const i = this.childNodes.indexOf(child);
    if (i >= 0) {
      this.childNodes.splice(i, 1);
      child.parentNode = null;
    }
    return child;
  }
}

class FakeElement extends FakeNode {
  constructor(name) {
    super(1);
    this.nodeName = name;
    this.localName = name.includes(':') ? name.split(':').pop() : name;
    this.attributes = [];
  }
  getAttribute(name) {
    const a = this.attributes.find((x) => x.name === name);
    return a ? a.value : null;
  }
  hasAttribute(name) {
    return this.attributes.some((x) => x.name === name);
  }
  setAttribute(name, value) {
    const existing = this.attributes.find((x) => x.name === name);
    if (existing) existing.value = String(value);
    else this.attributes.push({ name, localName: name.includes(':') ? name.split(':').pop() : name, value: String(value) });
  }
  removeAttribute(name) {
    this.attributes = this.attributes.filter((x) => x.name !== name);
  }
  removeAttributeNode(attr) {
    this.attributes = this.attributes.filter((x) => x !== attr);
  }
}

class FakeText extends FakeNode {
  constructor(text) {
    super(3);
    this.data = text;
  }
}

class FakePI extends FakeNode {
  constructor(target, data) {
    super(7);
    this.target = target;
    this.data = data;
  }
}

function makeFakeDOM(svgText) {
  const stack = [];
  let root = null;
  let parserError = false;
  let i = 0;

  const fail = () => {
    parserError = true;
    const errEl = new FakeElement('parsererror');
    return { documentElement: errEl, getElementsByTagName: (n) => (n === 'parsererror' ? [errEl] : []) };
  };

  while (i < svgText.length) {
    if (svgText.startsWith('<!--', i)) {
      const end = svgText.indexOf('-->', i + 4);
      if (end < 0) return fail();
      i = end + 3;
      continue;
    }
    if (svgText.startsWith('<?', i)) {
      const end = svgText.indexOf('?>', i + 2);
      if (end < 0) return fail();
      const body = svgText.slice(i + 2, end).trim();
      const space = body.search(/\s/);
      const target = space < 0 ? body : body.slice(0, space);
      const data = space < 0 ? '' : body.slice(space + 1);
      if (stack.length > 0) stack[stack.length - 1].appendChild(new FakePI(target, data));
      i = end + 2;
      continue;
    }
    if (svgText.startsWith('<!', i)) {
      const end = svgText.indexOf('>', i + 2);
      if (end < 0) return fail();
      i = end + 1;
      continue;
    }
    if (svgText.startsWith('</', i)) {
      const end = svgText.indexOf('>', i + 2);
      if (end < 0) return fail();
      const closeName = svgText.slice(i + 2, end).trim();
      const top = stack.pop();
      if (!top || top.nodeName !== closeName) return fail();
      i = end + 1;
      continue;
    }
    if (svgText[i] === '<') {
      const end = svgText.indexOf('>', i + 1);
      if (end < 0) return fail();
      let inner = svgText.slice(i + 1, end).trim();
      const selfClosing = inner.endsWith('/');
      if (selfClosing) inner = inner.slice(0, -1).trim();
      const nameMatch = /^([A-Za-z_][\w:.-]*)/.exec(inner);
      if (!nameMatch) return fail();
      const el = new FakeElement(nameMatch[1]);
      let rest = inner.slice(nameMatch[0].length);
      const attrRe = /^\s+([A-Za-z_][\w:.-]*)\s*=\s*(?:"([^"]*)"|'([^']*)')/;
      while (rest.trim() !== '') {
        const am = attrRe.exec(rest);
        if (!am) return fail();
        el.setAttribute(am[1], am[2] ?? am[3] ?? '');
        rest = rest.slice(am[0].length);
      }
      if (stack.length === 0) {
        if (root) return fail();
        root = el;
      } else {
        stack[stack.length - 1].appendChild(el);
      }
      if (!selfClosing) stack.push(el);
      i = end + 1;
      continue;
    }
    const nextTag = svgText.indexOf('<', i);
    const text = nextTag < 0 ? svgText.slice(i) : svgText.slice(i, nextTag);
    if (stack.length > 0) {
      stack[stack.length - 1].appendChild(new FakeText(text));
    } else if (text.trim() !== '') {
      return fail();
    }
    i = nextTag < 0 ? svgText.length : nextTag;
  }

  if (parserError || stack.length > 0 || !root) return fail();
  return {
    documentElement: root,
    getElementsByTagName(name) {
      const out = [];
      const walk = (n) => {
        if (n.nodeType !== 1) return;
        if (n.nodeName === name || n.localName === name) out.push(n);
        for (const c of n.childNodes) walk(c);
      };
      walk(root);
      return out;
    },
  };
}

class FakeDOMParser {
  parseFromString(str) {
    return makeFakeDOM(str);
  }
}

class FakeXMLSerializer {
  serializeToString(node) {
    if (node.nodeType === 3) return node.data;
    if (node.nodeType === 7) return `<?${node.target} ${node.data}?>`;
    const attrs = node.attributes.map((a) => ` ${a.name}="${a.value.replaceAll('"', '&quot;')}"`).join('');
    if (node.childNodes.length === 0) return `<${node.nodeName}${attrs}/>`;
    const inner = node.childNodes.map((c) => this.serializeToString(c)).join('');
    return `<${node.nodeName}${attrs}>${inner}</${node.nodeName}>`;
  }
}

const opts = { DOMParserImpl: FakeDOMParser, XMLSerializerImpl: FakeXMLSerializer };
const decodeDataUrl = (url) => Buffer.from(url.slice(APP_ICON_PREFIX.length), 'base64').toString('utf8');

test('isValidAppIcon validates prefix, type, and length', () => {
  const ok = APP_ICON_PREFIX + bytesToBase64(new TextEncoder().encode('<svg/>'));
  assert.equal(isValidAppIcon(ok), true);
  assert.equal(isValidAppIcon(null), false);
  assert.equal(isValidAppIcon(undefined), false);
  assert.equal(isValidAppIcon(''), false);
  assert.equal(isValidAppIcon('data:image/png;base64,AAAA'), false);
  assert.equal(isValidAppIcon('javascript:alert(1)'), false);
  assert.equal(isValidAppIcon(APP_ICON_PREFIX + 'A'.repeat(MAX_APP_ICON_DATA_URL_LEN)), false);
});

test('sanitizeSvgToDataUrl strips scripts, disallowed tags, PIs, event handlers, and external hrefs', () => {
  const dirty = `<!DOCTYPE svg><svg width="32" height="32" onload="alert(1)">
    <?xml-stylesheet type="text/css" href="https://evil.example/x.css"?>
    <script>alert(1)</script>
    <foreignObject><div>nope</div></foreignObject>
    <iframe src="https://evil.example"></iframe>
    <object data="x"></object>
    <embed src="x" />
    <applet></applet>
    <base href="https://evil.example" />
    <defs><linearGradient id="g"><stop offset="0%" stop-color="#000"/></linearGradient></defs>
    <a href="https://evil.example" onclick="evil()"><circle cx="16" cy="16" r="10" fill="url(#g)"/></a>
    <use href="#g" xlink:href="javascript:alert(1)" ONERROR="boom()"/>
    <use xlink:href="  #g "/>
  </svg>`;

  const url = sanitizeSvgToDataUrl(dirty, opts);
  assert.equal(isValidAppIcon(url), true);
  const xml = decodeDataUrl(url);
  assert.match(xml, /xmlns="http:\/\/www\.w3\.org\/2000\/svg"/);
  assert.match(xml, /viewBox="0 0 32 32"/);
  for (const forbidden of ['<script', '<foreignObject', '<iframe', '<object', '<embed', '<applet', '<base', 'onload', 'onclick', 'ONERROR', 'evil.example', 'javascript:', 'xml-stylesheet', 'DOCTYPE']) {
    assert.equal(xml.includes(forbidden), false, `should strip ${forbidden}: ${xml}`);
  }
  assert.match(xml, /href="#g"/);
  assert.ok(xml.includes('xlink:href="  #g "'));
});

test('sanitizeSvgToDataUrl preserves existing viewBox and handles px dimensions / non-numeric dimensions', () => {
  const withVb = decodeDataUrl(sanitizeSvgToDataUrl('<svg viewBox="0 0 100 50" width="20" height="10"><rect/></svg>', opts));
  assert.match(withVb, /viewBox="0 0 100 50"/);

  const withPx = decodeDataUrl(sanitizeSvgToDataUrl('<svg width="48px" height="24.5px"><rect/></svg>', opts));
  assert.match(withPx, /viewBox="0 0 48 24.5"/);

  const withPct = decodeDataUrl(sanitizeSvgToDataUrl('<svg width="100%" height="100%"><rect/></svg>', opts));
  assert.equal(withPct.includes('viewBox='), false);
});

test('sanitizeSvgToDataUrl round-trips UTF-8 safely', () => {
  const url = sanitizeSvgToDataUrl('<svg viewBox="0 0 16 16"><title>🔑 clés</title></svg>', opts);
  assert.match(decodeDataUrl(url), /🔑 clés/);
});

test('sanitizeSvgToDataUrl rejects empty, invalid XML, non-svg root, and oversized inputs', () => {
  assert.throws(() => sanitizeSvgToDataUrl('', opts), /empty/i);
  assert.throws(() => sanitizeSvgToDataUrl('   ', opts), /empty/i);
  assert.throws(() => sanitizeSvgToDataUrl('<svg><unclosed></svg>', opts), /valid SVG/i);
  assert.throws(() => sanitizeSvgToDataUrl('<html><body>hi</body></html>', opts), /<svg>/i);
  const big = `<svg><text>${'é'.repeat(MAX_APP_ICON_BYTES / 2 + 10)}</text></svg>`;
  assert.throws(() => sanitizeSvgToDataUrl(big, opts), /32 KB/i);
});

test('theme-init.js stays in sync with CACHE_KEY and APP_ICON_PREFIX', () => {
  const initJs = readFileSync(new URL('../public/theme-init.js', import.meta.url), 'utf8');
  assert.ok(initJs.includes(`'${CACHE_KEY}'`), 'theme-init.js should read CACHE_KEY');
  assert.ok(initJs.includes(`'${APP_ICON_PREFIX}'`), 'theme-init.js should check APP_ICON_PREFIX');
});
