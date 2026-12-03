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
let delayNextSettingsGet = null;
let failNextSettingsGet = false;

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
    localScanDirs: [],
    proxyRevision: 'test:0'
  };
  if (storedProxy && storedProxy.url) {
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
    if (process.env.SETTINGS_PROXY_UI_BASE) {
      if (path === '/api/settings' && options?.method === 'GET' && failNextSettingsGet) {
        failNextSettingsGet = false;
        throw new Error('injected GET failure');
      }
      if (options?.method === 'POST') posts.push(JSON.parse(options.body || '{}'));
      return fetch(process.env.SETTINGS_PROXY_UI_BASE + path, options);
    }
    if (path === '/api/settings' && options?.method === 'POST') {
      const body = JSON.parse(options.body || '{}');
      posts.push(body);
      if (body.proxy) {
        const merged = { ...(storedProxy || {}), ...body.proxy };
        storedProxy = merged.url ? merged : null;
      }
      return okResponse({ success: true, message: 'Settings saved' });
    }
    if (path === '/api/settings') {
      const payload = settingsPayload();
      if (delayNextSettingsGet) {
        const wait = delayNextSettingsGet;
        delayNextSettingsGet = null;
        await wait;
      }
      return okResponse(payload);
    }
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

async function testPendingLoadPreservesProxy() {
  resetTest();
  let release;
  delayNextSettingsGet = new Promise(resolve => { release = resolve; });
  const pending = ui.loadSettings();
  await clickSave();
  assert.equal(posts.length, 0, 'Save during the initial GET must not POST unknown defaults');
  assert.match(window.messages.at(-1).message, /still loading/);
  release();
  await pending;
  await clickSave();
  assert.equal(posts.length, 1, 'Save works after the settings response populates the form');
  assert.equal(Object.hasOwn(posts.at(-1), 'downloadRoutes'), true);
  assert.deepEqual(storedProxy, initialProxy, 'a pending load must preserve the stored proxy');
}

async function testHiddenProxyPreserved() {
  resetTest();
  storedProxy = { url: '', noEnvProxy: true };
  await ui.loadSettings();
  ui.resetSettings();
  await clickSave();
  assert.equal(storedProxy, null);
}

async function testRealServer() {
  const base = process.env.SETTINGS_PROXY_UI_BASE;
  const legacy = async proxy => {
    const r = await fetch(base + '/api/settings', {
      method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ proxy })
    });
    assert.equal(r.status, 200);
  };
  const actual = async () => (await fetch(base + '/test/proxy')).json();
  const activeProxyAuth = async () => (await fetch(base + '/test/proxy-auth')).json();

  const initialLoad = ui.loadSettings();
  await clickSave();
  assert.equal(posts.length, 0, 'real server Save must wait for the delayed initial GET');
  await initialLoad;
  await clickSave();
  assert.equal(posts.length, 1, 'real server Save succeeds after settings load');
  const loaded = await (await fetch(base + '/api/settings')).json();
  assert.equal(loaded.connections, 9, 'the unrelated save preserves connections');
  assert.equal(loaded.retries, 6, 'the unrelated save preserves retry preferences');
  assert.equal(loaded.endpoint, 'https://hub.example', 'the unrelated save preserves endpoint');
  await clickSave();
  assert.equal((await actual()).no_env_proxy, true, 'unrelated save preserves hidden proxy');
  nodeFor('#proxyUrl').value = 'http://new.example:8080';
  nodeFor('#proxyUsername').value = 'alice';
  nodeFor('#proxyPassword').value = 'first-secret';
  await clickSave();
  assert.equal((await actual()).no_env_proxy || false, false, 'new URL uses displayed checkbox');
  assert.equal(nodeFor('#proxyPassword').value, '');

  nodeFor('#proxyUrl').value = 'http://edited.example:8080';
  await clickSave();
  assert.equal((await actual()).password, 'first-secret', 'ordinary URL edit retains password');

  await legacy({ password: 'second-secret' });
  nodeFor('#proxyUrl').value = 'http://other.example:8080';
  nodeFor('#connections').value = '13';
  await clickSave();
  assert.match(window.messages.at(-1).message, /changed; reload/);
  assert.equal((await actual()).url, 'http://edited.example:8080');
  assert.equal((await actual()).password, 'second-secret');
  assert.notEqual((await (await fetch(base + '/api/settings')).json()).connections, 13);
  await clickSave();
  assert.match(window.messages.at(-1).message, /changed; reload/, 'retry stays blocked');

  await legacy({ url: 'http://alice:old@proxy.example' });
  await ui.loadSettings();
  nodeFor('#proxyUrl').value = 'http://bob:REDACTED@edited.example';
  await clickSave();
  assert.equal((await actual()).url, 'http://bob:old@edited.example',
    'ordinary URL and username editing preserves a hidden URL password');
  nodeFor('#proxyPassword').value = 'REDACTED';
  await clickSave();
  assert.equal((await actual()).url, 'http://bob:REDACTED@edited.example',
    'the existing password field can set the literal URL password');
  assert.equal(nodeFor('#proxyPassword').value, '');

  await legacy({ url: 'http://alice:old@[fe80::1%25eth0]:8080' });
  await ui.loadSettings();
  assert.equal(nodeFor('#proxyUrl').value, 'http://alice:REDACTED@[fe80::1%25eth0]:8080',
    'GET redacts supported Go IPv6-zone URL userinfo');
  nodeFor('#proxyUrl').value = 'http://alice:REDACTED@[fe80::1%25eth0]:8081';
  await clickSave();
  assert.equal((await actual()).url, 'http://alice:old@[fe80::1%25eth0]:8081',
    'editing the port preserves the hidden userinfo password');
  nodeFor('#proxyPassword').value = 'replacement';
  await clickSave();
  assert.equal((await actual()).url, 'http://alice:replacement@[fe80::1%25eth0]:8081',
    'the password field replaces userinfo for a Go-supported URL');

  await legacy({ url: '//alice:old-network-secret@proxy.example:8080' });
  await ui.loadSettings();
  assert.equal(nodeFor('#proxyUrl').value, '//alice:REDACTED@proxy.example:8080',
    'GET masks credentials in a Go-supported scheme-relative proxy URL');
  nodeFor('#proxyUrl').value = '//alice:REDACTED@edited.example:8081';
  await clickSave();
  assert.equal((await actual()).url, '//alice:old-network-secret@edited.example:8081',
    'ordinary UI URL edit preserves userinfo password in scheme-relative form');

  await ui.loadSettings();
  ui.resetSettings();
  nodeFor('#proxyUrl').value = 'http://reset.example:8080';
  nodeFor('#proxyUsername').value = 'new-user';
  await clickSave();
  assert.equal((await actual()).password || '', '', 'Reset must not carry a hidden password');
  nodeFor('#proxyUrl').value = '';
  await clickSave();
  assert.equal(await actual(), null, 'explicit clear removes proxy');

  await legacy({ url: 'http://proxy.example:8080', username: 'alice', password: 'third-secret' });
  await ui.loadSettings();
  ui.resetSettings();
  nodeFor('#proxyUrl').value = 'http://new-user:new-url-secret@reset.example:8080';
  await clickSave();
  assert.equal((await actual()).password || '', '', 'Reset then a new URL-userinfo credential clears the prior separate password');
  assert.equal((await actual()).username || '', '', 'Reset then a new URL-userinfo credential clears the prior separate username');
  let resetProxy = (await actual());
  let authURL = new URL(resetProxy.url);
  assert.equal(authURL.username, 'new-user');
  assert.equal(authURL.password, 'new-url-secret');
  await legacy({ url: 'http://later.example:8080' });
  assert.deepEqual(await activeProxyAuth(), { username: '', password: '' },
    'a subsequent URL without userinfo cannot reactivate credentials cleared by Reset');
  await legacy({ url: 'http://alice:old-url-secret@proxy.example' });
  await ui.loadSettings();
  ui.resetSettings();
  nodeFor('#proxyUrl').value = 'http://alice:REDACTED@reset.example';
  await clickSave();
  assert.equal((await actual()).url, 'http://alice:REDACTED@reset.example',
    'a masked-looking value entered after Reset is literal, not a request to restore the old URL password');

  await legacy({ url: 'http://proxy.example:8080', username: 'alice', password: 'third-secret' });
  await ui.loadSettings();
  ui.resetSettings();
  await clickSave();
  assert.equal(await actual(), null, 'Reset and Save removes proxy');

  await legacy({ url: 'http://another.example', username: 'bob', password: 'other-secret' });
  await clickSave();
  assert.equal((await actual()).password, 'other-secret', 'unrelated save in stale empty form preserves proxy');
  await legacy({ url: '' });
  await ui.loadSettings();
  await legacy({ url: 'http://another.example', username: 'bob', password: 'latest-secret' });
  nodeFor('#proxyUrl').value = 'http://stale.example';
  await clickSave();
  assert.match(window.messages.at(-1).message, /changed; reload/);
  assert.equal((await actual()).url, 'http://another.example', 'stale empty form cannot redirect credentials');
  ui.resetSettings();
  nodeFor('#proxyUrl').value = 'http://reset-stale.example';
  nodeFor('#proxyUsername').value = 'new-user';
  await clickSave();
  assert.match(window.messages.at(-1).message, /changed; reload/);
  assert.equal((await actual()).password, 'latest-secret');

  await legacy({ url: 'http://proxy.example:8080', password: 'fourth-secret' });
  await ui.loadSettings();
  nodeFor('#proxyUrl').value = 'http://retry.example:8080';
  failNextSettingsGet = true;
  await clickSave();
  assert.equal((await actual()).password, 'fourth-secret', 'POST succeeds even if follow-up GET fails');
  nodeFor('#proxyUrl').value = 'http://blocked.example:8080';
  await clickSave();
  assert.equal((await actual()).url, 'http://retry.example:8080');
}

(async () => {
  if (process.env.SETTINGS_PROXY_UI_BASE) {
    await testRealServer();
    return;
  }
  for (const test of [
    testPendingLoadPreservesProxy, testHiddenProxyPreserved, testClearProxyOnSave
  ]) {
    try {
      await test();
      console.log('PASS:', test.name);
    } catch (error) {
      console.error('FAIL:', test.name, error);
      process.exitCode = 1;
    }
  }
})().catch(error => { console.error(error); process.exitCode = 1; });
