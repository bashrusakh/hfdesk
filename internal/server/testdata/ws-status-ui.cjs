// Run through TestWebSocketStatusUI: real app.js connection-status flow.
//
// The harness loads the shipped app.js in Node's VM with DOM, fetch, fake
// timer and WebSocket stubs. It drives initWebSocket / handleWSFailure /
// probeHealth rather than reimplementing the threshold, deadline or
// connection-session rules here, so a regression in the shipped view fails.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

let assertions = 0;
function ok(value, message) { assertions++; assert.ok(value, message); }
function eq(actual, expected, message) { assertions++; assert.equal(actual, expected, message); }

const MARKER = '  // Start\n';
const source = fs.readFileSync(
  path.join(__dirname, '..', '..', 'assets', 'static', 'js', 'app.js'),
  'utf8'
);
if (!source.includes(MARKER)) {
  console.error('ws-status-ui: app.js injection marker is missing');
  process.exit(1);
}

// The harness stubs the DOM, so a renamed class or a dropped aria-live
// attribute in the shipped markup would leave every behavioral scenario
// green. Pin the two selectors app.js queries against the real index.html.
const markup = fs.readFileSync(
  path.join(__dirname, '..', '..', 'assets', 'static', 'index.html'),
  'utf8'
);

function startTag(pattern) {
  const match = markup.match(pattern);
  return match ? match[0] : null;
}

function attributeOf(tag, name) {
  if (!tag) return null;
  const match = tag.match(new RegExp(`\\s${name}\\s*=\\s*"([^"]*)"`));
  return match ? match[1] : null;
}

const statusTextTag = startTag(/<[a-z][^>]*\sclass="[^"]*\bstatus-text\b[^"]*"[^>]*>/i);
const statusIndicatorTag = startTag(/<[a-z][^>]*\sclass="[^"]*\bstatus-indicator\b[^"]*"[^>]*>/i);

ok(statusTextTag, 'index.html ships the .status-text element the harness maps');
eq(attributeOf(statusTextTag, 'aria-live'), 'polite',
  '.status-text keeps aria-live="polite" so the failure status is announced');
ok(statusIndicatorTag, 'index.html ships the .status-indicator element the harness maps');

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

// makeNode keeps textContent and children consistent: assigning textContent
// clears children, and reading it joins the children the view rendered. That
// lets the link assertion see exactly what a live aria-live region announces.
function makeNode(tagName = '') {
  return {
    tagName,
    children: [],
    writes: 0,
    _text: '',
    href: '',
    target: '',
    rel: '',
    className: '',
    style: {},
    dataset: {},
    classList: makeClassList(),
    get textContent() {
      if (this.children.length) return this.children.map(child => child.textContent).join('');
      return this._text;
    },
    set textContent(value) {
      this.writes += 1;
      this._text = String(value);
      this.children = [];
    },
    replaceChildren(...children) {
      this.writes += 1;
      this._text = '';
      this.children = children;
    },
    appendChild(child) { this.children.push(child); return child; },
    addEventListener() {},
    querySelector() { return null; },
    querySelectorAll() { return []; },
    remove() {}
  };
}

function flush() {
  return new Promise(resolve => setImmediate(resolve));
}

// createHarness starts a fresh app.js closure so scenarios cannot inherit
// rendered status, epoch or failure counters from each other.
function createHarness({ protocol = 'https:', fetch: fetchImpl } = {}) {
  const timers = [];
  const sockets = [];
  const fetchCalls = [];
  let nextTimerID = 1;

  const statusText = makeNode('span');
  statusText._text = 'Connecting...';
  const indicator = makeNode('span');
  const nodes = new Map([
    ['.status-text', statusText],
    ['.status-indicator', indicator]
  ]);

  const document = {
    readyState: 'loading',
    body: makeNode('body'),
    addEventListener() {},
    createElement(tagName) { return makeNode(tagName); },
    createTextNode(value) {
      const node = makeNode('#text');
      node._text = String(value);
      return node;
    },
    querySelector(selector) { return nodes.get(selector) || null; },
    querySelectorAll() { return []; },
    getElementById() { return null; }
  };

  const window = {
    location: { protocol, host: 'hfdesk.test', search: '', hash: '', pathname: '/' },
    addEventListener() {}
  };

  class FakeWebSocket {
    constructor(url) {
      this.url = url;
      this.onopen = null;
      this.onclose = null;
      this.onmessage = null;
      this.onerror = null;
      sockets.push(this);
    }
  }

  const context = {
    window,
    document,
    console,
    URL,
    URLSearchParams,
    AbortController,
    localStorage: { getItem() { return null; }, setItem() {}, removeItem() {} },
    CSS: { escape: value => String(value) },
    setTimeout(fn, delay) {
      const id = nextTimerID++;
      timers.push({ id, fn, delay });
      return id;
    },
    clearTimeout(id) {
      const index = timers.findIndex(timer => timer.id === id);
      if (index >= 0) timers.splice(index, 1);
    },
    fetch(rawPath, options) {
      // probeHealth registers its deadline synchronously before it fetches,
      // so the newest pending timer at fetch time is that deadline.
      const call = {
        path: rawPath,
        options,
        deadline: timers.length ? timers[timers.length - 1] : null
      };
      fetchCalls.push(call);
      if (!fetchImpl) return Promise.reject(new Error('unexpected fetch: ' + rawPath));
      return fetchImpl(rawPath, options);
    },
    WebSocket: FakeWebSocket
  };

  const instrumented = source.replace(MARKER, `
  window.test = {
    init,
    initWebSocket,
    getStatusMode: () => state.wsStatusMode
  };
` + '\n' + MARKER);
  vm.runInNewContext(instrumented, context);

  function fireTimer(timer) {
    const index = timers.indexOf(timer);
    assert.notEqual(index, -1, 'the timer must still be pending');
    timers.splice(index, 1);
    timer.fn();
  }

  return {
    ui: window.test,
    statusText,
    indicator,
    sockets,
    timers,
    fetchCalls,
    flush,
    fireTimer,
    // A reconnect is scheduled after the threshold probe, so it is the newest
    // pending timer whenever no health deadline was just registered.
    fireReconnect() { fireTimer(timers[timers.length - 1]); }
  };
}

function currentSocket(harness) {
  const socket = harness.sockets[harness.sockets.length - 1];
  assert.ok(socket, 'a socket attempt exists');
  return socket;
}

function closeCurrent(harness) {
  currentSocket(harness).onclose();
}

// crossThreshold reaches the third consecutive failure through the real
// reconnect path; the third close starts the one threshold probe.
function crossThreshold(harness) {
  harness.ui.initWebSocket();
  closeCurrent(harness);
  eq(harness.ui.getStatusMode(), 'reconnecting', 'the first failure shows the retry label');
  eq(harness.fetchCalls.length, 0, 'failures below the threshold never probe health');

  harness.fireReconnect();
  closeCurrent(harness);
  eq(harness.fetchCalls.length, 0, 'the second failure still never probes health');

  harness.fireReconnect();
  closeCurrent(harness);
}

async function testHealthyOpen() {
  const harness = createHarness();
  harness.ui.initWebSocket();
  eq(harness.sockets.length, 1, 'the first attempt constructs one socket');

  currentSocket(harness).onopen();
  eq(harness.statusText.textContent, 'Connected', 'a healthy open renders Connected');
  eq(harness.ui.getStatusMode(), 'connected', 'the status cache records the rendered mode');
  ok(harness.indicator.classList.contains('connected'), 'the indicator turns connected');
  eq(harness.fetchCalls.length, 0, 'a healthy open never probes health');
}

async function testThresholdProbeAndLaterFailures() {
  let resolveHealth = null;
  let healthCalls = 0;
  const harness = createHarness({
    fetch(rawPath) {
      if (rawPath !== '/api/health') throw new Error('unexpected fetch: ' + rawPath);
      healthCalls += 1;
      return new Promise(resolve => { resolveHealth = resolve; });
    }
  });

  crossThreshold(harness);
  eq(healthCalls, 1, 'the third failure probes health exactly once');
  eq(harness.statusText.textContent, 'Reconnecting...',
    'the threshold keeps the retry label until the probe settles');

  resolveHealth({ ok: true });
  await harness.flush();
  eq(harness.ui.getStatusMode(), 'unavailable', 'a reachable server means the handshake was refused');
  eq(harness.statusText.textContent, 'Live updates unavailable — reverse-proxy setup',
    'the status reads as one sentence and names the reverse-proxy remedy');
  const linked = harness.statusText.children;
  eq(linked.length, 2, 'the unavailable status keeps the lead text and the link');
  eq(linked[0].textContent, 'Live updates unavailable — ', 'the connector joins the fragments');
  eq(linked[1].textContent, 'reverse-proxy setup', 'the link keeps its label');
  eq(linked[1].href, 'https://github.com/bashrusakh/hfdesk/blob/main/README.md#reverse-proxy',
    'the link keeps its exact target');
  eq(linked[1].target, '_blank', 'the link keeps its target window');
  eq(linked[1].rel, 'noopener noreferrer', 'the link keeps its rel protections');

  const writes = harness.statusText.writes;
  const fetches = harness.fetchCalls.length;
  harness.fireReconnect();
  closeCurrent(harness);
  await harness.flush();
  eq(healthCalls, 1, 'later failures never re-probe health');
  eq(harness.fetchCalls.length, fetches, 'later failures issue no additional request');
  eq(harness.statusText.writes, writes, 'later failures do not rewrite the settled status');
  eq(harness.ui.getStatusMode(), 'unavailable', 'the settled mode survives later failures');

  harness.fireReconnect();
  currentSocket(harness).onopen();
  eq(harness.statusText.textContent, 'Connected', 'a reconnect renders Connected again');
  eq(harness.statusText.children.length, 0, 'the unavailable link is removed on reconnect');
  eq(harness.ui.getStatusMode(), 'connected', 'the status cache follows the reconnect');
}

async function testStaleProbeDoesNotRewriteNewerSession() {
  let resolveHealth = null;
  const harness = createHarness({
    fetch() {
      return new Promise(resolve => { resolveHealth = resolve; });
    }
  });

  crossThreshold(harness);
  // The old threshold probe is still pending. A reconnect opens a new epoch
  // and then fails once, below the threshold, so the retry label is current.
  harness.fireReconnect();
  const socket = currentSocket(harness);
  socket.onopen();
  eq(harness.ui.getStatusMode(), 'connected', 'the reconnect opens a new session');
  socket.onclose();
  eq(harness.ui.getStatusMode(), 'reconnecting', 'one failure in the new session is below threshold');

  resolveHealth({ ok: true });
  await harness.flush();
  eq(harness.ui.getStatusMode(), 'reconnecting',
    'a probe from the previous session must not write a failure state');
  eq(harness.statusText.textContent, 'Reconnecting...',
    'the newer session keeps its retry label');
  eq(harness.statusText.children.length, 0, 'no unavailable link is rendered by the stale probe');
}

async function testHealthDeadline() {
  let healthCalls = 0;
  const harness = createHarness({
    fetch(rawPath, options) {
      if (rawPath !== '/api/health') throw new Error('unexpected fetch: ' + rawPath);
      healthCalls += 1;
      return new Promise((resolve, reject) => {
        options.signal.addEventListener('abort', () => reject(new Error('aborted')), { once: true });
      });
    }
  });

  crossThreshold(harness);
  eq(healthCalls, 1, 'the threshold probe is in flight');
  const probe = harness.fetchCalls[0];
  ok(probe.deadline, 'the probe registers a deadline timer');
  eq(probe.deadline.delay, 3000, 'the probe is bounded by the named 3s deadline');

  harness.fireTimer(probe.deadline);
  await harness.flush();
  eq(harness.ui.getStatusMode(), 'offline',
    'an expired probe is treated as unreachable health, not a refused handshake');
  eq(harness.statusText.textContent, 'Offline', 'the header settles on Offline');
  eq(healthCalls, 1, 'the deadline settles the one probe without polling');
  eq(harness.fetchCalls.length, 1, 'no replacement request is issued');
  eq(harness.timers.length, 1, 'the independent socket retry stays scheduled');
  eq(harness.timers[0].delay, 3000, 'the socket retry keeps its own delay');
}

async function testFilePreviewStatus() {
  const harness = createHarness({
    protocol: 'file:',
    fetch: () => Promise.resolve({
      ok: true,
      json: async () => ({ version: 'test', endpoint: '' })
    })
  });

  harness.ui.init();
  await harness.flush();
  eq(harness.sockets.length, 0, 'a file preview never opens a socket');
  eq(harness.statusText.textContent, 'Preview', 'the preview branch renders Preview');
  eq(harness.ui.getStatusMode(), 'preview',
    'the status cache matches the rendered preview label');
  ok(!harness.indicator.classList.contains('connected'),
    'the preview indicator stays disconnected');
}

(async () => {
  await testHealthyOpen();
  await testThresholdProbeAndLaterFailures();
  await testStaleProbeDoesNotRewriteNewerSession();
  await testHealthDeadline();
  await testFilePreviewStatus();
  console.log(`PASS: ${assertions} websocket-status assertions against real app.js and index.html`);
})().catch(error => {
  console.error('ws-status-ui FAILED:', error && error.message ? error.message : error);
  if (error && error.stack) console.error(error.stack);
  process.exitCode = 1;
});
