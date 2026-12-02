// Run through TestSettingsProxyUI: the shipped app.js settings save path with
// DOM and fetch stubs. The harness clicks the real #saveSettingsBtn handler and
// inspects the POST body it produces; it never reimplements the form-to-body
// mapping that is under test.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

function makeClassList() {
  const values = new Set();
  return {
    add(...names) { names.forEach(name => values.add(name)); },
    remove(...names) { names.forEach(name => values.delete(name)); },
    toggle(name, force) {
      const on = force === undefined ? !values.has(name) : !!force;
      if (on) values.add(name); else values.delete(name);
      return on;
    },
    contains(name) { return values.has(name); }
  };
}

function makeNode() {
  return {
    value: '',
    checked: false,
    textContent: '',
    innerHTML: '',
    title: '',
    className: '',
    hidden: false,
    disabled: false,
    type: '',
    min: '',
    style: {},
    dataset: {},
    attributes: {},
    classList: makeClassList(),
    handlers: {},
    setAttribute(name, value) { this.attributes[name] = String(value); },
    getAttribute(name) {
      return Object.prototype.hasOwnProperty.call(this.attributes, name) ? this.attributes[name] : null;
    },
    removeAttribute(name) { delete this.attributes[name]; },
    addEventListener(type, fn) { (this.handlers[type] ||= []).push(fn); },
    removeEventListener() {},
    appendChild(child) { return child; },
    removeChild(child) { return child; },
    remove() {},
    focus() {},
    scrollTo() {},
    querySelector(selector) { return nodeFor(selector); },
    querySelectorAll() { return []; }
  };
}

const nodes = new Map();
function nodeFor(selector) {
  if (!nodes.has(selector)) nodes.set(selector, makeNode());
  return nodes.get(selector);
}

const initialProxy = {
  url: 'http://proxy.example:8080',
  username: 'proxy-user',
  password: 'stored-secret',
  noProxy: 'localhost',
  noEnvProxy: false,
  insecureSkipVerify: true
};
let storedProxy = { ...initialProxy };
const posts = [];

function okResponse(data) {
  return { ok: true, status: 200, json: async () => data };
}

// The GET projection deliberately omits the password: the real server never
// returns it. Clear intent is carried by the URL field alone.
function settingsPayload() {
  const payload = {
    connections: 8,
    maxActive: 3,
    verify: 'size',
    endpoint: '',
    retries: 4,
    maxSpeed: '',
    downloadRoutes: {},
    configuredCacheDir: '',
    localDir: '',
    localScanDirs: []
  };
  if (storedProxy) {
    payload.proxy = {
      url: storedProxy.url,
      username: storedProxy.username,
      noProxy: storedProxy.noProxy,
      noEnvProxy: storedProxy.noEnvProxy,
      insecureSkipVerify: storedProxy.insecureSkipVerify
    };
  }
  return payload;
}

const window = {
  location: { protocol: 'http:', host: 'hfdesk.test', search: '', hash: '', pathname: '/' },
  addEventListener() {}
};

const context = {
  console,
  URL,
  URLSearchParams,
  setTimeout,
  clearTimeout,
  setImmediate,
  CSS: { escape: value => String(value) },
  confirm: () => true,
  localStorage: {
    values: new Map(),
    getItem(key) { return this.values.has(key) ? this.values.get(key) : null; },
    setItem(key, value) { this.values.set(key, String(value)); },
    removeItem(key) { this.values.delete(key); }
  },
  window,
  document: {
    readyState: 'loading',
    body: makeNode(),
    handlers: {},
    addEventListener(type, fn) { (this.handlers[type] ||= []).push(fn); },
    createElement() { return makeNode(); },
    querySelector: selector => nodeFor(selector),
    querySelectorAll: () => [],
    getElementById: id => nodeFor('#' + id)
  },
  fetch: async (path, options) => {
    if (path === '/api/settings' && options?.method === 'POST') {
      const body = JSON.parse(options.body || '{}');
      posts.push(body);
      // Mirror the server contract: proxy.url === "" clears the stored proxy.
      if (body.proxy && body.proxy.url === '') storedProxy = null;
      return okResponse({ success: true, message: 'Settings saved' });
    }
    if (path === '/api/settings') return okResponse(settingsPayload());
    throw new Error('unexpected fetch: ' + path);
  }
};

let source = fs.readFileSync(path.join(__dirname, '..', '..', 'assets', 'static', 'js', 'app.js'), 'utf8');
const marker = '  // Start\n';
if (!source.includes(marker)) {
  console.error('settings-proxy-ui: app.js injection marker is missing');
  process.exit(1);
}
source = source.replace(marker, `
  window.test = {
    state,
    loadSettings,
    saveSettings,
    resetSettings,
    initSettingsPage
  };
  showToast = (message, type) => window.messages.push({ message, type });
  // Start\n`);
window.messages = [];
vm.runInNewContext(source, context);
const ui = context.window.test;
ui.initSettingsPage();

function resetTest() {
  storedProxy = { ...initialProxy };
  posts.length = 0;
  window.messages.length = 0;
  nodeFor('#proxyUrl').value = '';
  nodeFor('#proxyUsername').value = '';
  nodeFor('#proxyPassword').value = '';
  nodeFor('#proxyNoProxy').value = '';
  nodeFor('#proxyNoEnvProxy').checked = false;
}

async function loadStoredProxy() {
  await ui.loadSettings();
  assert.equal(nodeFor('#proxyUrl').value, initialProxy.url, 'stored proxy URL must be loaded into the form');
  assert.equal(nodeFor('#proxyPassword').value, '', 'a stored password must never be displayed in the form');
}

function clickSave() {
  const handlers = nodeFor('#saveSettingsBtn').handlers.click || [];
  assert(handlers.length > 0, 'the real Save button must have a click handler');
  return handlers.at(-1)();
}

async function testClearProxyOnSave() {
  resetTest();
  await loadStoredProxy();

  // The user clears the only field that carries clear intent, then clicks Save.
  nodeFor('#proxyUrl').value = '';
  await clickSave();

  const body = posts.at(-1);
  assert(body, 'Save must POST /api/settings');
  assert(body.proxy, 'an empty proxy URL must still send a proxy object (omission means preserve)');
  assert.equal(body.proxy.url, '', 'the cleared URL must be sent verbatim as an empty string');
  assert.equal(Object.prototype.hasOwnProperty.call(body.proxy, 'password'), false,
    'an unchanged/empty password must not be sent');
  assert.equal(Object.prototype.hasOwnProperty.call(body.proxy, 'insecureSkipVerify'), false,
    'insecureSkipVerify must stay absent so the server merges its stored value');
  assert.equal(Object.prototype.hasOwnProperty.call(body, 'token'), false,
    'an unchanged token must not be sent on an ordinary save');

  // The stubbed GET after the POST reports no proxy, exactly as the server does
  // after a successful clear. The form must not resurrect the old URL.
  assert.equal(nodeFor('#proxyUrl').value, '', 'the URL field stays empty when the server reports no proxy');
  await ui.loadSettings(); // a later settings (re)load, e.g. after switching tabs
  assert.equal(nodeFor('#proxyUrl').value, '', 'a later settings reload must not resurrect the cleared proxy');
}

async function testResetThenSaveClearsProxy() {
  resetTest();
  await loadStoredProxy();

  ui.resetSettings(); // form-only until Save, for every setting
  assert.equal(nodeFor('#proxyUrl').value, '', 'Reset clears the proxy field in the form');
  await clickSave();

  const body = posts.at(-1);
  assert(body && body.proxy, 'Save after Reset must send a proxy object');
  assert.equal(body.proxy.url, '', 'Reset followed by Save must clear the stored proxy URL');
}

async function testNonEmptyProxyPreservesPasswordRule() {
  resetTest();
  await loadStoredProxy();

  // A typed password is an authored change and must be sent with a real URL.
  nodeFor('#proxyUsername').value = 'new-user';
  nodeFor('#proxyPassword').value = 'new-secret';
  await clickSave();
  let body = posts.at(-1);
  assert.equal(body.proxy.url, initialProxy.url, 'a non-empty URL must be sent verbatim');
  assert.equal(body.proxy.username, 'new-user', 'authored proxy fields must be sent');
  assert.equal(body.proxy.password, 'new-secret', 'a changed password must be sent');

  // An empty password on a later save preserves the stored credential.
  resetTest();
  await loadStoredProxy();
  await clickSave();
  body = posts.at(-1);
  assert.equal(body.proxy.url, initialProxy.url, 'a normal save keeps a configured proxy');
  assert.equal(Object.prototype.hasOwnProperty.call(body.proxy, 'password'), false,
    'an unchanged password must be omitted on a later save');
}

(async () => {
  await testClearProxyOnSave();
  await testResetThenSaveClearsProxy();
  await testNonEmptyProxyPreservesPasswordRule();
  console.log('PASS: settings proxy clear/save cases against the shipped app.js');
})().catch(error => { console.error(error); process.exitCode = 1; });
