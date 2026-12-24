// Run through TestNavigationUIHistory: real app.js navigation, history and
// README link delegation.
//
// The harness loads the shipped app.js inside Bun's VM with DOM and fetch
// stubs. It drives the actual navigation owner (openRepositoryInDetails,
// traverseRepoHistory, analyzeRepo, README link delegation, search rows and
// related-download entry points) rather than reimplementing its rules here.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const fixture = JSON.parse(process.env.HFDESK_NAV_FIXTURE || '{}');
if (!fixture.serverHtml || !fixture.pathPrefixedServerHtml || !fixture.markdown) {
  console.error('navigation-ui: HFDESK_NAV_FIXTURE is missing the README fixtures');
  process.exit(1);
}

// Auto-detection of this fixture repository finds both namespaces.
const DUAL_REPO = 'owner/both';
// This fixture repository exists only as a dataset, so auto-detection resolves
// it to the dataset namespace.
const DATASET_ONLY_REPO = 'owner/data-only';

let assertions = 0;
function ok(value, message) { assertions++; assert.ok(value, message); }
function eq(actual, expected, message) { assertions++; assert.equal(actual, expected, message); }
function deepEq(actual, expected, message) { assertions++; assert.deepEqual(actual, expected, message); }
function match(value, re, message) { assertions++; assert.match(value, re, message); }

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

function makeNode(extra = {}) {
  return Object.assign({
    value: '',
    textContent: '',
    innerHTML: '',
    hidden: false,
    disabled: false,
    checked: false,
    style: {},
    dataset: {},
    classList: makeClassList(),
    attributes: {},
    tabIndex: 0,
    setAttribute(name, value) { this.attributes[name] = String(value); },
    removeAttribute(name) { delete this.attributes[name]; },
    getAttribute(name) { return Object.prototype.hasOwnProperty.call(this.attributes, name) ? this.attributes[name] : null; },
    handlers: {},
    addEventListener(type, fn) { (this.handlers[type] ||= []).push(fn); },
    appendChild(child) {
      const html = child && (child.innerHTML || child.textContent || '');
      if (html) this.innerHTML = String(this.innerHTML || '') + html;
      return child;
    },
    remove() {},
    focus() {},
    scrollTo() {},
    scrollTop: 0,
    scrollHeight: 0,
    clientHeight: 0
  }, extra);
}

// The analyzer switch is a radio group reached through querySelectorAll, not
// querySelector. The stub nodes have no real focus, so focus() records its
// target for the keyboard assertions.
let lastFocusedAnalyzer = null;
const analyzerButtons = ['1', '2'].map(value => {
  const node = makeNode({ dataset: { analyzer: value } });
  node.focus = () => { lastFocusedAnalyzer = value; };
  return node;
});

const nodes = new Map();
for (const selector of [
  '#analyzeInput', '#analyzeBtn', '#analyzeResult', '#modelsOverviewPanel',
  '#modelsCommunityPanel', '#modelsDetailHeader',
  '#modelsDetailRepo', '#modelsDetailHFLink', '#modelsDetailBack',
  '#modelsDetailForward', '#modelsAnalyzerSwitch', '#modelsAnalyzerExtrasLabel', '#modelsAnalyzerExtras',
  '#analysisLiveRegion',
  '#readmeSection', '#readmePreview', '#modalTitle',
  '#modalBody', '#modalFooter', '#modalBackdrop', '#modalClose', '#toastContainer', '#modelsSpinner',
  '#modelsResultList', '#modelsSearchClear', '#modelsSortSelect',
  '#modelsTypeSelect', '#modelsGguf', '#modelsDatasets', '#scrollArrowUp',
  '#scrollArrowDown', '#storageModeBadge'
]) {
  nodes.set(selector, makeNode());
}

// The real Hub anchor's href property reflects its href attribute, so removing
// the attribute (the header hides an unknown link) must also clear the
// property. A plain node property would keep the previous URL visible.
const detailHfLinkNode = nodes.get('#modelsDetailHFLink');
detailHfLinkNode.attributes.href = '#';
Object.defineProperty(detailHfLinkNode, 'href', {
  get() {
    return Object.prototype.hasOwnProperty.call(this.attributes, 'href') ? this.attributes.href : '';
  },
  set(value) { this.attributes.href = String(value); }
});

// #analyzeBtn starts with a 14px SVG icon. setButtonBusy replaces that icon
// with the shared spinner in place and restores the saved markup when done.
const analyzeBtnNode = nodes.get('#analyzeBtn');
const analyzeBtnRestingHtml = '<svg viewBox="0 0 24 24" width="14" height="14"></svg>';
let analyzeBtnHtml = analyzeBtnRestingHtml;
const analyzeBtnIcon = () => ({
  getBoundingClientRect() { return { width: 14, height: 14 }; },
  get outerHTML() { return analyzeBtnHtml.match(/<svg\b[\s\S]*?<\/svg>/)?.[0] || ''; },
  set outerHTML(value) {
    analyzeBtnHtml = analyzeBtnHtml.replace(/<svg\b[\s\S]*?<\/svg>/, String(value));
  }
});
Object.defineProperty(analyzeBtnNode, 'innerHTML', {
  get() { return analyzeBtnHtml; },
  set(value) { analyzeBtnHtml = String(value); }
});
analyzeBtnNode.querySelector = selector =>
  selector === 'svg' && /<svg\b/.test(analyzeBtnHtml) ? analyzeBtnIcon() : null;

// Persistent polite status region outside the replaceable analysis panels.
// Track text assignments so tests can prove each state announces once.
const analysisLiveRegionNode = nodes.get('#analysisLiveRegion');
analysisLiveRegionNode.setAttribute('role', 'status');
analysisLiveRegionNode.setAttribute('aria-live', 'polite');
analysisLiveRegionNode.setAttribute('aria-atomic', 'true');
analysisLiveRegionNode.classList.add('visually-hidden');
let analysisLiveText = '';
const analysisLiveWrites = [];
Object.defineProperty(analysisLiveRegionNode, 'textContent', {
  get() { return analysisLiveText; },
  set(value) {
    analysisLiveText = String(value);
    if (analysisLiveText) analysisLiveWrites.push(analysisLiveText);
  }
});
const analyzerSwitchGroupNode = nodes.get('#modelsAnalyzerSwitch');
analyzerSwitchGroupNode.setAttribute('role', 'radiogroup');

// #modelsOverviewPanel and #modelsCommunityPanel are real children of
// #analyzeResult. Writing the shared container's innerHTML replaces both tab
// panels, so mirror that relationship: a regression that renders into
// #analyzeResult must also destroy the Community panel in this harness.
const analyzeResultNode = nodes.get('#analyzeResult');
const overviewPanelNode = nodes.get('#modelsOverviewPanel');
const communityPanelNode = nodes.get('#modelsCommunityPanel');
let analyzeResultHtml = '';
Object.defineProperty(analyzeResultNode, 'innerHTML', {
  get() { return analyzeResultHtml; },
  set(value) {
    analyzeResultHtml = String(value);
    overviewPanelNode.innerHTML = '';
    communityPanelNode.innerHTML = '';
  }
});

// The real dialog (index.html) owns its content in #modalBody and its action
// row in #modalFooter: setModalBody relocates every .form-actions block into
// the footer so it stays fixed while the body scrolls. Model that pair, or the
// transfer silently does nothing and the harness proves only the body string.
const modalBodyNode = nodes.get('#modalBody');
const modalFooterNode = nodes.get('#modalFooter');
let modalBodyHtml = '';
const formActionsRe = /<div class="form-actions">[\s\S]*?<\/div>/g;

Object.defineProperty(modalBodyNode, 'innerHTML', {
  get() { return modalBodyHtml; },
  set(value) { modalBodyHtml = String(value); }
});
// The picker's action row is a flat block, so the non-greedy match is exact.
modalBodyNode.querySelectorAll = selector => {
  if (selector !== '.form-actions') return [];
  return Array.from(modalBodyHtml.matchAll(formActionsRe), match => {
    const raw = match[0];
    return {
      innerHTML: raw,
      closest() { return null; },
      querySelectorAll() { return []; },
      detach() { modalBodyHtml = modalBodyHtml.replace(raw, ''); }
    };
  });
};
modalFooterNode.appendChild = function appendChild(child) {
  child?.detach?.();
  const html = child && (child.innerHTML || child.textContent || '');
  if (html) this.innerHTML = String(this.innerHTML || '') + html;
  return child;
};

function makeCreatedNode() {
  const node = makeNode();
  let html = '';
  Object.defineProperty(node, 'innerHTML', {
    get() {
      return html || String(node.textContent)
        .replace(/&/g, '&amp;')
        .replace(/</g, '&lt;')
        .replace(/>/g, '&gt;');
    },
    set(value) { html = String(value); }
  });
  return node;
}

const document = {
  readyState: 'loading',
  body: makeNode(),
  handlers: {},
  addEventListener(type, fn) { (this.handlers[type] ||= []).push(fn); },
  createElement() { return makeCreatedNode(); },
  querySelector(selector) { return nodes.get(selector) || null; },
  querySelectorAll(selector) {
    if (selector === '.models-analyzer-btn') return analyzerButtons;
    return [];
  },
  getElementById(id) { return nodes.get('#' + id) || null; }
};

let calls = [];
let analyzeImpl = defaultAnalyze;
let cacheImpl = () => notFoundResponse();
let readmeImpl = () => ({ html: '<p>readme</p>' });
let healthImpl = () => ({ status: 'ok', version: 'test', endpoint: fixture.endpoint });
let settingsImpl = () => ({ endpoint: fixture.endpoint });

function parseAnalyzePath(rawPath) {
  const u = new URL(rawPath, 'https://hfdesk.test');
  return {
    repo: decodeURIComponent(u.pathname.slice('/api/analyze/'.length)),
    type: u.searchParams.get('type'),
    dataset: u.searchParams.get('dataset'),
    revision: u.searchParams.get('revision') || null
  };
}

function defaultAnalyze(rawPath) {
  const p = parseAnalyzePath(rawPath);
  // type=model|dataset is the only explicit namespace selector. An absent type
  // auto-detects; the legacy dataset parameter only forces dataset for the
  // literal "true".
  const selectedType = p.type === 'model' || p.type === 'dataset'
    ? p.type
    : null;
  const autoDetect = selectedType === null;
  if (autoDetect && p.repo === DUAL_REPO) {
    return {
      needsSelection: true,
      repo: p.repo,
      message: 'This repository exists as both a model and a dataset.',
      options: ['model', 'dataset']
    };
  }
  // Legacy dataset only forces the dataset namespace for the literal "true";
  // every other value auto-detects, matching the server contract.
  const isDataset = selectedType
    ? selectedType === 'dataset'
    : p.dataset === 'true' || (autoDetect && p.repo === DATASET_ONLY_REPO);
  return {
    repo: p.repo,
    is_dataset: isDataset,
    branch: p.revision || 'main',
    type: isDataset ? 'dataset' : 'gguf',
    type_description: isDataset ? 'dataset' : 'gguf',
    file_count: 0,
    total_size_human: '0 B',
    files: []
  };
}

function okResponse(data) {
  return { ok: true, status: 200, json: async () => data };
}
function notFoundResponse() {
  return { ok: false, status: 404, json: async () => ({ error: 'not found' }) };
}

const window = {
  location: { protocol: 'https:', host: 'hfdesk.test', search: '', hash: '', pathname: '/' },
  addEventListener() {}
};

const context = {
  window,
  document,
  console,
  URL,
  URLSearchParams,
  setTimeout,
  clearTimeout,
  localStorage: {
    values: new Map(),
    getItem(key) { return this.values.has(key) ? this.values.get(key) : null; },
    setItem(key, value) { this.values.set(key, String(value)); },
    removeItem(key) { this.values.delete(key); }
  },
  CSS: { escape: value => String(value) },
  confirm: () => true,
  fetch: async (rawPath) => {
    calls.push(rawPath);
    if (rawPath === '/api/health') return okResponse(await healthImpl());
    if (rawPath === '/api/settings') return okResponse(await settingsImpl());
    if (rawPath.startsWith('/api/analyze/')) return okResponse(await analyzeImpl(rawPath));
    if (rawPath.startsWith('/api/readme/')) return okResponse(await readmeImpl(rawPath));
    if (rawPath.startsWith('/api/cache/')) return cacheImpl(rawPath);
    throw new Error('unexpected fetch: ' + rawPath);
  }
};

let source = fs.readFileSync(path.join(__dirname, '..', '..', 'assets', 'static', 'js', 'app.js'), 'utf8');
const marker = '  // Start\n';
if (!source.includes(marker)) {
  console.error('navigation-ui: app.js injection marker is missing');
  process.exit(1);
}
const hook = `
  window.test = {
    state,
    openRepositoryInDetails,
    analyzeRepo,
    traverseRepoHistory,
    currentRepoHistoryEntry,
    history: () => repoHistory.map(entry => ({ ...entry })),
    historyIndex: () => repoHistoryIndex,
    loadReadmePreview,
    handleReadmePreviewClick,
    loadAppVersion,
    loadStorageModeBadge,
    renderRelatedDownloads,
    analyzeRelatedRepo: window.analyzeRelatedRepo,
    selectAnalysisType: window.selectAnalysisType,
    modelsSelectRow: window.modelsSelectRow,
    initModelsPage,
    initModal,
    activateDetailTab,
    handleWSMessage,
    async flushLiveReconcile() {
      if (liveStatusReconcileTimer !== null) {
        clearTimeout(liveStatusReconcileTimer);
        liveStatusReconcileTimer = null;
      }
      await runLiveAnalysisReconcile();
    },
    resetLiveReconcile() {
      if (liveStatusReconcileTimer !== null) clearTimeout(liveStatusReconcileTimer);
      liveStatusReconcileTimer = null;
      liveStatusReconcilePending = false;
      liveStatusReconcileNeedsCache = false;
    },
    showModal,
    hideModal,
    reopenRevisionPicker: window.reopenRevisionPicker,
    showRevisionPickerFromAnalysis: window.showRevisionPickerFromAnalysis,
    getCurrentAnalysis: () => currentAnalysis,
    getSelectionState: () => ({
      repo: currentSelectedRepo,
      type: currentSelectedType,
      isDataset: currentSelectedIsDataset,
      branch: currentSelectedBranch
    }),
    getModal: () => ({
      active: $('#modalBackdrop')?.classList.contains('active') || false,
      title: $('#modalTitle')?.textContent || '',
      body: $('#modalBody')?.innerHTML || '',
      footer: $('#modalFooter')?.innerHTML || ''
    }),
    getDetailHeader: () => ({
      repo: $('#modelsDetailRepo')?.textContent || '',
      href: $('#modelsDetailHFLink')?.href || '',
      hidden: $('#modelsDetailHFLink')?.hidden
    }),
    resetNavigation() {
      analyzeRequestId++;
      readmeRequestId++;
      currentAnalysis = null;
      renderedAnalysis = null;
      stopQuietRefresh();
      currentSelectedRepo = null;
      currentSelectedIsDataset = false;
      currentSelectedBranch = 'main';
      currentAnalyzer = '1';
      currentAnalyzerExtras = false;
      syncAnalyzerSwitch();
      detailActiveTab = 'overview';
      renderDetailTabs(false);
      hasShownRevisionPicker = false;
      revisionPickerNavigationMode = 'replace';
      revisionPickerCancelHandler = null;
      revisionPickerRequestId = null;
      revisionPickerRepo = null;
      repoHistory = [];
      repoHistoryIndex = -1;
      syncRepoHistoryButtons();
    }
  };
`;
source = source.replace(marker, hook + '\n' + marker);
vm.runInNewContext(source, context);
const ui = window.test;
ui.initModelsPage();
ui.initModal();

function resetTest() {
  ui.resetNavigation();
  ui.resetLiveReconcile();
  calls = [];
  analyzeImpl = defaultAnalyze;
  cacheImpl = () => notFoundResponse();
  readmeImpl = () => ({ html: '<p>readme</p>' });
  healthImpl = () => ({ status: 'ok', version: 'test', endpoint: fixture.endpoint });
  settingsImpl = () => ({ endpoint: fixture.endpoint });
  ui.state.settings = { endpoint: fixture.endpoint };
  ui.state.settingsLoadFailed = false;
  ui.state.serverEndpoint = '';
  ui.state.settingsEndpointResolved = false;
  nodes.get('#analyzeInput').value = '';
  nodes.get('#analyzeResult').innerHTML = '';
  nodes.get('#modelsOverviewPanel').innerHTML = '';
  nodes.get('#modelsCommunityPanel').innerHTML = '';
  nodes.get('#modelsCommunityPanel').hidden = true;
  nodes.get('#readmePreview').innerHTML = '';
  nodes.get('#readmeSection').hidden = true;
  nodes.get('#modelsDetailRepo').textContent = '';
  nodes.get('#modelsDetailHFLink').href = '';
  nodes.get('#modelsDetailHFLink').hidden = false;
  nodes.get('#modelsAnalyzerExtrasLabel').hidden = true;
  nodes.get('#modelsAnalyzerExtras').disabled = true;
  nodes.get('#modelsAnalyzerExtras').checked = false;
  nodes.get('#modelsDetailBack').disabled = true;
  nodes.get('#modelsDetailForward').disabled = true;
  nodes.get('#modalBackdrop').classList.remove('active');
  nodes.get('#modalBody').innerHTML = '';
  nodes.get('#modalFooter').innerHTML = '';
  nodes.get('#modalTitle').textContent = '';
  analyzeBtnNode.innerHTML = analyzeBtnRestingHtml;
  delete analyzeBtnNode.dataset.busyHtml;
  analyzeBtnNode.removeAttribute('aria-busy');
  nodes.get('#analyzeResult').removeAttribute('aria-busy');
  analysisLiveRegionNode.textContent = '';
  analysisLiveWrites.length = 0;
}

async function flush() {
  for (let i = 0; i < 8; i++) await new Promise(resolve => setImmediate(resolve));
}

function pressEscape() {
  const handlers = document.handlers.keydown || [];
  ok(handlers.length > 0, 'Escape keydown listener must be registered');
  handlers.forEach(handler => handler({ key: 'Escape' }));
}

function analyzePaths() {
  return calls.filter(call => call.startsWith('/api/analyze/'));
}
function readmePaths() {
  return calls.filter(call => call.startsWith('/api/readme/'));
}
function lastAnalyzePath() { return analyzePaths().at(-1); }
function lastReadmePath() { return readmePaths().at(-1); }

// Defer one analyze response so a test can inspect the transition state while
// the request is in flight. settle.resolve() uses the normal fixture response
// for the request path (or supplied data); settle.reject(error) fails it.
function deferredAnalyze() {
  let settle;
  const pending = new Promise((resolve, reject) => { settle = { resolve, reject }; });
  let requestPath = null;
  analyzeImpl = (rawPath) => {
    requestPath = rawPath;
    return pending.then(data => data || defaultAnalyze(rawPath));
  };
  return { path: () => requestPath, settle };
}
function historyRepos() { return Array.from(ui.history(), entry => entry.repo); }
function historyRevisions() { return Array.from(ui.history(), entry => entry.revision); }
function historyTuples() { return Array.from(ui.history(), entry => [entry.repo, entry.repoType, entry.revision]); }

function click(selector) {
  const node = nodes.get(selector);
  const handlers = node?.handlers?.click || [];
  ok(handlers.length > 0, `${selector} must have a click handler`);
  return handlers.at(-1)();
}

function analyzerButton(value) {
  return analyzerButtons.find(btn => btn.dataset.analyzer === value);
}
function clickAnalyzer(value) {
  const handlers = analyzerButton(value)?.handlers?.click || [];
  ok(handlers.length > 0, `Analyzer ${value} must have a click handler`);
  return handlers.at(-1)();
}
function pressAnalyzerKey(value, key) {
  const btn = analyzerButton(value);
  const handlers = btn?.handlers?.keydown || [];
  ok(handlers.length > 0, `Analyzer ${value} must have a keydown handler`);
  handlers.forEach(handler => handler({ key, currentTarget: btn, preventDefault() {} }));
}
function assertAnalyzerSwitchState(checked, label, locked = false) {
  for (const value of ['1', '2']) {
    const btn = analyzerButton(value);
    eq(btn.getAttribute('aria-checked'), value === checked ? 'true' : 'false', `${label}: Analyzer ${value} aria-checked`);
    eq(btn.classList.contains('is-active'), value === checked, `${label}: Analyzer ${value} active class`);
    eq(btn.getAttribute('tabindex'), value === checked ? '0' : '-1', `${label}: Analyzer ${value} roving tabindex`);
    eq(btn.getAttribute('aria-disabled'), locked ? 'true' : null, `${label}: Analyzer ${value} aria-disabled`);
    eq(btn.disabled, false, `${label}: Analyzer ${value} stays focusable`);
  }
  eq(analyzerSwitchGroupNode.getAttribute('aria-disabled'), locked ? 'true' : null, `${label}: analyzer group aria-disabled`);
}
function analyzerExtrasInput() { return nodes.get('#modelsAnalyzerExtras'); }
function analyzerExtrasLabel() { return nodes.get('#modelsAnalyzerExtrasLabel'); }
function assertAnalyzerExtrasState(visible, enabled, checked, label, locked = false) {
  eq(analyzerExtrasLabel().hidden, !visible, `${label}: extras visibility`);
  eq(analyzerExtrasInput().disabled, !enabled, `${label}: extras enabled state`);
  eq(analyzerExtrasInput().checked, checked, `${label}: extras checked state`);
  eq(analyzerExtrasInput().getAttribute('aria-disabled'), locked ? 'true' : null, `${label}: extras aria-disabled`);
  eq(analyzerExtrasLabel().getAttribute('aria-disabled'), locked ? 'true' : null, `${label}: extras label aria-disabled`);
}
function clickAnalyzerExtras(checked) {
  const input = analyzerExtrasInput();
  input.checked = checked;
  const handlers = input.handlers?.change || [];
  ok(handlers.length > 0, 'Analyzer extras must have a change handler');
  return handlers.at(-1)();
}

function analysisLiveStatus() { return analysisLiveRegionNode.textContent; }
function analysisLiveAnnouncements() { return analysisLiveWrites.slice(); }

function assertAnalyzeRefreshBusy(busy, label) {
  eq(analyzeBtnNode.getAttribute('aria-busy'), busy ? 'true' : null, `${label}: refresh button aria-busy`);
  eq(/spinner-sm/.test(analyzeBtnNode.innerHTML), busy, `${label}: refresh button spinner`);
  if (busy) match(analyzeBtnNode.innerHTML, /style="width:14px;height:14px"/, `${label}: spinner matches the 14px icon box`);
  else match(analyzeBtnNode.innerHTML, /<svg\b/, `${label}: resting SVG icon restored`);
  eq(nodes.get('#analyzeResult').getAttribute('aria-busy'), busy ? 'true' : null, `${label}: analyze result region aria-busy`);
}

function fakeAnchor(attrs) {
  return {
    getAttribute(name) {
      return Object.prototype.hasOwnProperty.call(attrs, name) ? attrs[name] : null;
    }
  };
}
function clickEvent(anchor, hasInternalLink = true, overrides = {}) {
  return Object.assign({
    target: { closest() { return hasInternalLink ? anchor : null; } },
    defaultPrevented: false,
    button: 0,
    metaKey: false,
    ctrlKey: false,
    shiftKey: false,
    altKey: false,
    preventDefaultCalls: 0,
    preventDefault() {
      this.defaultPrevented = true;
      this.preventDefaultCalls++;
    }
  }, overrides);
}

function decodeEntities(value) {
  return String(value)
    .replace(/&quot;/g, '"')
    .replace(/&#39;/g, "'")
    .replace(/&amp;/g, '&');
}

function extractLinks(html) {
  const links = [];
  const anchorRe = /<a\b([^>]*)>/gi;
  let anchor;
  while ((anchor = anchorRe.exec(html))) {
    const attrs = {};
    const attrRe = /([a-zA-Z0-9:-]+)="([^"]*)"/g;
    let attr;
    while ((attr = attrRe.exec(anchor[1]))) attrs[attr[1].toLowerCase()] = decodeEntities(attr[2]);
    links.push({
      href: attrs.href || '',
      repo: attrs['data-hf-repo'] || null,
      type: attrs['data-hf-repo-type'] || null,
      revision: attrs['data-hf-repo-revision'] || null
    });
  }
  return links;
}

// extractButtons reads the rendered attributes of each <button>, including
// bare boolean attributes such as disabled, so state assertions come from the
// markup the app actually emitted.
function extractButtons(html) {
  const buttons = [];
  const buttonRe = /<button\b([^>]*)>([\s\S]*?)<\/button>/gi;
  let button;
  while ((button = buttonRe.exec(html))) {
    const attrs = {};
    const attrRe = /([a-zA-Z0-9:-]+)(?:="([^"]*)")?/g;
    let attr;
    while ((attr = attrRe.exec(button[1]))) {
      attrs[attr[1].toLowerCase()] = attr[2] === undefined ? '' : decodeEntities(attr[2]);
    }
    buttons.push({
      attrs,
      text: String(button[2]).replace(/<[^>]*>/g, '').trim()
    });
  }
  return buttons;
}

function defaultActionButton(html) {
  return extractButtons(html).find(button => button.text === 'Use default (main)');
}

// assertFocusableButton mirrors the dialog's focusable filter for the rendered
// markup: a native button with no disabled/hidden state and no negative
// tabindex keeps its tab stop.
function assertFocusableButton(button, label) {
  ok(button, `${label}: the default action is a rendered button`);
  ok(!Object.prototype.hasOwnProperty.call(button.attrs, 'disabled'), `${label}: the default action is enabled`);
  ok(!Object.prototype.hasOwnProperty.call(button.attrs, 'hidden'), `${label}: the default action is not hidden`);
  const tabindex = button.attrs.tabindex;
  ok(tabindex === undefined || Number(tabindex) >= 0, `${label}: the default action keeps a tab stop`);
}

// internalLinkTuples reduces server-rendered HTML to the repository identity
// the click delegation consumes. The Go renderer owns this classification.
function internalLinkTuples(html) {
  return extractLinks(html)
    .filter(link => link.repo)
    .map(link => [link.repo, link.type, link.revision]);
}

function serverLink(html, repo, revision = undefined) {
  return extractLinks(html).find(link =>
    link.repo === repo && (revision === undefined || link.revision === revision));
}

// linkAnchor turns a server-emitted link into the anchor attributes the
// delegated click handler reads. The harness never re-derives classification.
function linkAnchor(link) {
  const attrs = { 'data-hf-repo': link.repo };
  if (link.type) attrs['data-hf-repo-type'] = link.type;
  if (link.revision) attrs['data-hf-repo-revision'] = link.revision;
  return fakeAnchor(attrs);
}

async function testAnalyzeFieldAutoDetectAndRefresh() {
  resetTest();

  // Start from a resolved dataset view of the same repository.
  await ui.openRepositoryInDetails('owner/shared', 'dataset', null, 'push');
  eq(ui.history().length, 1, 'dataset view must create one history stop');
  eq(ui.history()[0].repoType, 'dataset', 'explicit dataset view must be stored as dataset');
  eq(lastAnalyzePath(), '/api/analyze/owner/shared?type=dataset', 'dataset entry sends type=dataset');

  // Analyze field omits the type and must not inherit the current dataset type.
  calls = [];
  analyzeImpl = () => ({ needsSelection: true, repo: 'owner/shared', message: 'choose model or dataset' });
  nodes.get('#analyzeInput').value = 'owner/shared';
  await ui.analyzeRepo();
  eq(lastAnalyzePath(), '/api/analyze/owner/shared', 'Analyze field must auto-detect, not inherit type=dataset');
  eq(ui.history().at(-1).repoType, null, 'pending auto-detect entry must not force a type');

  // Refresh while type selection is pending targets the pending repo and keeps
  // auto-detection; it must not fall back to the previously resolved dataset.
  calls = [];
  click('#analyzeBtn');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/shared', 'refresh during type selection must auto-detect the pending repo');
  eq(ui.history().at(-1).repo, 'owner/shared', 'refresh keeps the pending history entry');
  eq(ui.history().length, 1, 'refresh must refine, not duplicate, the pending entry');

  // Refresh of a resolved dataset view keeps its explicit type.
  resetTest();
  await ui.openRepositoryInDetails('owner/shared', 'dataset', null, 'push');
  calls = [];
  click('#analyzeBtn');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/shared?type=dataset&revision=main', 'refresh of a resolved dataset keeps type=dataset and its resolved revision');
}

async function testDatasetOnlyAutoDetect() {
  resetTest();

  // A dataset-only repository auto-detects successfully through a
  // parameter-free Analyze-field request.
  nodes.get('#analyzeInput').value = DATASET_ONLY_REPO;
  await ui.analyzeRepo();
  eq(lastAnalyzePath(), `/api/analyze/${DATASET_ONLY_REPO}`, 'Analyze field on a dataset-only repository sends no type selector');
  eq(ui.getCurrentAnalysis().is_dataset, true, 'dataset-only auto-detection resolves the dataset namespace');
  eq(ui.history().at(-1).repoType, 'dataset', 'resolved dataset-only auto-detection stores dataset identity');
  eq(ui.history().length, 1, 'dataset-only auto-detection creates one resolved stop');
}

async function testReadmeServerLinks() {
  // The Go renderer is the only README HTML/URL owner. These fixtures are
  // produced by renderReadmeHTML in TestNavigationUIHistory, so asserting the
  // emitted link set covers classification without a client-side mirror.
  deepEq(
    internalLinkTuples(fixture.serverHtml),
    [
      ['owner/model', 'model', null],
      ['owner/data', 'dataset', null],
      ['owner/model', 'model', 'dev'],
      ['owner/model', 'model', 'refs/pr/1']
    ],
    'server-rendered README internal links (default endpoint)'
  );

  // Reserved Hub routes, blob/tree file paths, same-host links outside the
  // endpoint prefix and other hosts all stay external.
  for (const href of [
    'https://huggingface.co/hardware/a10',
    'https://huggingface.co/inference/models',
    'https://huggingface.co/solutions/models',
    'https://huggingface.co/chat/assistants',
    'https://huggingface.co/owner/model/blob/main/config.json',
    'https://huggingface.co/owner/model/tree/main/folder/file.md',
    'https://huggingface.co/datasets/owner/data/tree/v1/train',
    'https://example.com/owner/model',
    'https://example.com/?a=1&b=2'
  ]) {
    const link = extractLinks(fixture.serverHtml).find(candidate => candidate.href === href);
    ok(link, `server-rendered README must keep ${href}`);
    eq(link.repo, null, `${href} must stay external`);
  }

  deepEq(
    internalLinkTuples(fixture.pathPrefixedServerHtml),
    [
      ['owner/model', 'model', null],
      ['owner/data', 'dataset', 'v1']
    ],
    'server-rendered README internal links (path-prefixed endpoint)'
  );
  for (const href of [
    'https://mirror.example/owner/model',
    'https://mirror.example/hf/owner/model/tree/dev/folder/file.md'
  ]) {
    const link = extractLinks(fixture.pathPrefixedServerHtml).find(candidate => candidate.href === href);
    ok(link, `path-prefixed README must keep ${href}`);
    eq(link.repo, null, `${href} must stay external under the endpoint prefix`);
  }

  // Drive the real server-emitted anchors through the delegated click handler.
  resetTest();
  let link = serverLink(fixture.serverHtml, 'owner/model', null);
  ok(link, 'server-rendered README must expose the model root link');
  let event = clickEvent(linkAnchor(link));
  ui.handleReadmePreviewClick(event);
  eq(event.defaultPrevented, true, 'model README link must prevent the external navigation');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model', 'model README link navigates internally with an explicit model type');
  eq(ui.history().at(-1).repo, 'owner/model', 'model README link enters history');
  eq(ui.history().at(-1).repoType, 'model', 'model README link restores its model type');

  resetTest();
  link = serverLink(fixture.serverHtml, 'owner/data', null);
  ok(link, 'server-rendered README must expose the dataset root link');
  event = clickEvent(linkAnchor(link));
  ui.handleReadmePreviewClick(event);
  eq(event.defaultPrevented, true, 'dataset README link must prevent the external navigation');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/data?type=dataset', 'dataset README link navigates internally with type=dataset');
  eq(ui.history().at(-1).repoType, 'dataset', 'dataset README link restores its dataset type');

  resetTest();
  link = serverLink(fixture.serverHtml, 'owner/model', 'dev');
  ok(link, 'server-rendered README must expose the revision link');
  event = clickEvent(linkAnchor(link));
  ui.handleReadmePreviewClick(event);
  eq(event.defaultPrevented, true, 'revision README link must prevent the external navigation');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=dev', 'revision README link keeps the revision');
  eq(ui.history().at(-1).revision, 'dev', 'revision README link restores the revision');

  resetTest();
  link = serverLink(fixture.serverHtml, 'owner/model', 'refs/pr/1');
  ok(link, 'server-rendered README must expose the encoded-slash revision link');
  event = clickEvent(linkAnchor(link));
  ui.handleReadmePreviewClick(event);
  eq(event.defaultPrevented, true, 'encoded revision README link must prevent the external navigation');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=refs%2Fpr%2F1', 'encoded revision stays one revision segment');
  eq(ui.history().at(-1).revision, 'refs/pr/1', 'encoded revision restores its decoded value');
}

async function assertReadmeClickStaysExternal(event, label, expectedPrevented = false) {
  ui.handleReadmePreviewClick(event);
  eq(event.defaultPrevented, expectedPrevented, `${label} must not change the default action`);
  eq(event.preventDefaultCalls, 0, `${label} must not call preventDefault`);
  await flush();
  eq(ui.history().length, 0, `${label} must not enter history`);
  eq(analyzePaths().length, 0, `${label} must not request analysis`);
}

async function testReadmeClickDelegation() {
  const modelLink = serverLink(fixture.serverHtml, 'owner/model', null);
  ok(modelLink, 'server-rendered README must expose the model root link');

  for (const [label, overrides] of [
    ['Ctrl-modified', { ctrlKey: true }],
    ['Meta-modified', { metaKey: true }],
    ['Shift-modified', { shiftKey: true }],
    ['Alt-modified', { altKey: true }],
    ['middle', { button: 1 }]
  ]) {
    resetTest();
    calls = [];
    const event = clickEvent(linkAnchor(modelLink), true, overrides);
    await assertReadmeClickStaysExternal(event, `${label} README link click`);
  }

  resetTest();
  calls = [];
  const preventedEvent = clickEvent(linkAnchor(modelLink), true, { defaultPrevented: true });
  await assertReadmeClickStaysExternal(preventedEvent, 'already-prevented README link click', true);

  resetTest();
  calls = [];
  const externalEvent = clickEvent(fakeAnchor({}), false);
  await assertReadmeClickStaysExternal(externalEvent, 'anchor without data-hf-repo');

  // Server attributes are the only internal-link source; forged repository or
  // revision values must fail closed before navigation starts.
  for (const forged of ['owner', 'owner/model/extra', '../model', 'owner/..', 'owner\\model', 'owner/model\x00']) {
    resetTest();
    calls = [];
    const event = clickEvent(fakeAnchor({
      'data-hf-repo': forged,
      'data-hf-repo-type': 'model'
    }));
    await assertReadmeClickStaysExternal(event, `forged repository ${JSON.stringify(forged)}`);
  }

  for (const forged of ['..', '.', 'bad\nrevision', 'bad\x00revision', 'bad\\revision']) {
    resetTest();
    calls = [];
    const event = clickEvent(fakeAnchor({
      'data-hf-repo': 'owner/model',
      'data-hf-repo-type': 'model',
      'data-hf-repo-revision': forged
    }));
    await assertReadmeClickStaysExternal(event, `forged revision ${JSON.stringify(forged)}`);
  }
}

async function testReadmePreviewContract() {
  const serverHtml = '<p class="server-markup">server</p>';
  const unsafeMarkdown = "[x](javascript:document.body.innerHTML='pwn')";
  const stalePreviewHtml = '<p class="stale-readme">stale preview</p>';

  resetTest();
  readmeImpl = () => ({ html: serverHtml, markdown: unsafeMarkdown });
  await ui.loadReadmePreview({ repo: 'owner/model', branch: 'main' });
  eq(lastReadmePath(), '/api/readme/owner/model?revision=main', 'README request keeps the revision parameter');
  eq(nodes.get('#readmePreview').innerHTML, serverHtml, 'server-rendered README HTML is used verbatim when markdown is also present');
  eq(nodes.get('#readmeSection').hidden, false, 'server-rendered README reveals the section');
  ok(!/javascript:/i.test(nodes.get('#readmePreview').innerHTML), 'server html precedence never emits the fallback javascript: URL');
  ok(!/document\.body/.test(nodes.get('#readmePreview').innerHTML), 'server html precedence never renders raw markdown');

  resetTest();
  readmeImpl = () => ({ html: serverHtml });
  await ui.loadReadmePreview({ repo: 'owner/data', branch: 'dev', is_dataset: true });
  eq(lastReadmePath(), '/api/readme/owner/data?revision=dev&dataset=true', 'README request keeps revision and dataset');

  // Empty server HTML is valid: sanitization removed everything, so raw
  // markdown must never be rendered and the section stays hidden.
  resetTest();
  nodes.get('#readmePreview').innerHTML = stalePreviewHtml;
  nodes.get('#readmeSection').hidden = false;
  readmeImpl = () => ({ html: '', markdown: unsafeMarkdown });
  await ui.loadReadmePreview({ repo: 'owner/readme', branch: 'main' });
  eq(nodes.get('#readmePreview').innerHTML, '', 'empty html leaves the preview empty');
  eq(nodes.get('#readmeSection').hidden, true, 'empty html hides the README section');
  ok(!/javascript:/i.test(nodes.get('#readmePreview').innerHTML), 'empty html never emits a javascript: URL');
  ok(!/document\.body/.test(nodes.get('#readmePreview').innerHTML), 'empty html never renders raw markdown');

  // A 200 response missing html (or carrying null/non-string html) is a
  // contract error even when markdown is present. The raw markdown must not be
  // rendered, so the preview stays empty and the section stays hidden.
  for (const [html, label, present] of [
    [null, 'null html', true],
    [42, 'non-string html', true],
    [undefined, 'missing html', false]
  ]) {
    resetTest();
    nodes.get('#readmePreview').innerHTML = stalePreviewHtml;
    nodes.get('#readmeSection').hidden = false;
    const payload = { markdown: fixture.markdown };
    if (present) payload.html = html;
    readmeImpl = () => payload;
    await ui.loadReadmePreview({ repo: 'owner/readme', branch: 'main' });
    eq(nodes.get('#readmePreview').innerHTML, '', `${label} leaves the preview empty`);
    eq(nodes.get('#readmeSection').hidden, true, `${label} hides the README section`);
    ok(!/<a\b/i.test(nodes.get('#readmePreview').innerHTML), `${label} never renders markdown links`);
    ok(!/data-hf-repo|javascript:/i.test(nodes.get('#readmePreview').innerHTML), `${label} never exposes unsafe markup or URLs`);
  }

  // A fetch or API error clears any previous README and hides the section.
  resetTest();
  nodes.get('#readmePreview').innerHTML = '<p class="stale">stale</p>';
  nodes.get('#readmeSection').hidden = false;
  readmeImpl = () => { throw new Error('readme unavailable'); };
  await ui.loadReadmePreview({ repo: 'owner/readme', branch: 'main' });
  eq(nodes.get('#readmePreview').innerHTML, '', 'failed README request clears the preview');
  eq(nodes.get('#readmeSection').hidden, true, 'failed README request hides the README section');
}

async function testDualNamespaceSelection() {
  resetTest();

  // The Analyze field omits the type. On a dual-namespace repository the
  // server must be allowed to return needsSelection instead of inheriting a
  // previously resolved namespace.
  analyzeImpl = defaultAnalyze;
  nodes.get('#analyzeInput').value = DUAL_REPO;
  await ui.analyzeRepo();
  eq(lastAnalyzePath(), `/api/analyze/${DUAL_REPO}`, 'Analyze field on a dual repository omits type and dataset and auto-detects');
  eq(ui.history().at(-1).repoType, null, 'pending type selection keeps the history entry untyped');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Selection Required/, 'dual repository renders the type selector');

  // Clicking "Analyze as Model" resolves through the explicit model path and
  // replaces the pending stop, so the selector cannot loop.
  calls = [];
  ui.selectAnalysisType('model', DUAL_REPO);
  await flush();
  eq(lastAnalyzePath(), `/api/analyze/${DUAL_REPO}?type=model`, 'Analyze as Model sends exactly type=model');
  eq(ui.getCurrentAnalysis().is_dataset, false, 'Analyze as Model restores the model view');
  eq(ui.getCurrentAnalysis().type, 'gguf', 'Analyze as Model renders model analysis');
  eq(ui.history().at(-1).repoType, 'model', 'Analyze as Model replaces the pending entry with a model stop');
  eq(ui.history().length, 1, 'type selection refines the pending stop without adding history');
  ok(!/Selection Required/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'explicit model view does not loop back to type selection');
  eq(analyzePaths().filter(p => p === `/api/analyze/${DUAL_REPO}`).length, 0, 'explicit model selection never re-probes auto-detection');

  // A model README link on the same dual repository also keeps model identity.
  resetTest();
  const modelEvent = clickEvent(fakeAnchor({
    'data-hf-repo': DUAL_REPO,
    'data-hf-repo-type': 'model'
  }));
  ui.handleReadmePreviewClick(modelEvent);
  eq(modelEvent.defaultPrevented, true, 'dual model README link prevents external navigation');
  await flush();
  eq(lastAnalyzePath(), `/api/analyze/${DUAL_REPO}?type=model`, 'dual model README link sends type=model');
  eq(ui.getCurrentAnalysis().is_dataset, false, 'dual model README link restores the model view');
  eq(ui.history().at(-1).repoType, 'model', 'dual model README link restores model history');

  // The dataset link selects the other namespace explicitly.
  resetTest();
  const datasetEvent = clickEvent(fakeAnchor({
    'data-hf-repo': DUAL_REPO,
    'data-hf-repo-type': 'dataset'
  }));
  ui.handleReadmePreviewClick(datasetEvent);
  eq(datasetEvent.defaultPrevented, true, 'dual dataset README link prevents external navigation');
  await flush();
  eq(lastAnalyzePath(), `/api/analyze/${DUAL_REPO}?type=dataset`, 'dual dataset README link sends type=dataset');
  eq(ui.getCurrentAnalysis().is_dataset, true, 'dual dataset README link restores the dataset view');
  eq(ui.history().at(-1).repoType, 'dataset', 'dual dataset README link restores dataset history');
}

async function testLineageAndRelatedDownloads() {
  resetTest();
  analyzeImpl = (rawPath) => {
    const data = defaultAnalyze(rawPath);
    data.repo = 'owner/tuned';
    data.gguf = {
      model_name: 'tuned',
      model_chain: [
        { repo: 'owner/base', is_current: false, relation: 'finetune' },
        { repo: 'owner/tuned', is_current: true }
      ]
    };
    data.related_downloads = [
      { repo: 'owner/mmproj', label: 'Vision projector', description: 'mmproj', size_human: '1 MB' }
    ];
    return data;
  };
  await ui.openRepositoryInDetails('owner/tuned', 'model', null, 'push');

  const resultHtml = nodes.get('#modelsOverviewPanel').innerHTML;
  match(resultHtml, /class="lineage-repo-link"/, 'lineage ancestor must render as a link');
  match(resultHtml, /data-repo="owner\/base"/, 'lineage ancestor must carry its repository identity');
  match(resultHtml, /data-repo="owner\/mmproj"/, 'Related Downloads must carry its repository identity');

  const relatedHtml = ui.renderRelatedDownloads([{ repo: 'owner/mmproj', label: 'Vision projector' }]);
  match(relatedHtml, /analyzeRelatedRepo\(this\.dataset\.repo\)/, 'Related Downloads Analyze must use the centralized navigation action');

  calls = [];
  analyzeImpl = defaultAnalyze;
  ui.analyzeRelatedRepo('owner/base');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/base?type=model', 'lineage ancestor navigates internally as a model');
  deepEq(historyRepos(), ['owner/tuned', 'owner/base'], 'lineage ancestor participates in history');

  await ui.traverseRepoHistory(-1);
  eq(ui.currentRepoHistoryEntry().repo, 'owner/tuned', 'Back returns from the lineage ancestor');

  calls = [];
  ui.analyzeRelatedRepo('owner/mmproj');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/mmproj?type=model', 'Related Downloads navigates internally');
  deepEq(historyRepos(), ['owner/tuned', 'owner/mmproj'], 'Related Downloads participates in history');
  await ui.traverseRepoHistory(-1);
  eq(ui.currentRepoHistoryEntry().repo, 'owner/tuned', 'Back returns from Related Downloads');
}

async function testSameRepoModelDatasetHistory() {
  resetTest();
  await ui.openRepositoryInDetails('owner/both', 'model', null, 'push');
  await ui.openRepositoryInDetails('owner/both', 'dataset', null, 'push');
  deepEq(
    historyTuples(),
    [['owner/both', 'model', 'main'], ['owner/both', 'dataset', 'main']],
    'explicit model and dataset views of the same repo are separate stops'
  );

  calls = [];
  await ui.traverseRepoHistory(-1);
  eq(lastAnalyzePath(), '/api/analyze/owner/both?type=model&revision=main', 'Back restores the model view of the same repo');
  await ui.traverseRepoHistory(1);
  eq(lastAnalyzePath(), '/api/analyze/owner/both?type=dataset&revision=main', 'Forward restores the dataset view of the same repo');
}

async function testHistoryTraversalAndForwardTruncation() {
  resetTest();
  await ui.openRepositoryInDetails('owner/a', 'model', 'dev', 'push');
  await ui.openRepositoryInDetails('owner/b', 'dataset', null, 'push');
  await ui.openRepositoryInDetails('owner/c', 'model', 'v2', 'push');

  deepEq(
    historyTuples(),
    [['owner/a', 'model', 'dev'], ['owner/b', 'dataset', 'main'], ['owner/c', 'model', 'v2']],
    'A/B/C history must keep model, dataset and revision stops'
  );
  eq(ui.historyIndex(), 2, 'A/B/C leaves the cursor on C');

  calls = [];
  await ui.traverseRepoHistory(-1);
  eq(lastAnalyzePath(), '/api/analyze/owner/b?type=dataset&revision=main', 'first Back restores B as a dataset');
  eq(ui.historyIndex(), 1, 'first Back moves the cursor to B');

  await ui.traverseRepoHistory(-1);
  eq(lastAnalyzePath(), '/api/analyze/owner/a?type=model&revision=dev', 'second Back restores A at dev');
  eq(ui.historyIndex(), 0, 'second Back moves the cursor to A');

  await ui.traverseRepoHistory(1);
  eq(lastAnalyzePath(), '/api/analyze/owner/b?type=dataset&revision=main', 'first Forward restores B again');
  await ui.traverseRepoHistory(1);
  eq(lastAnalyzePath(), '/api/analyze/owner/c?type=model&revision=v2', 'second Forward restores C at v2');
  eq(ui.historyIndex(), 2, 'Forward returns to C');

  // Back then a new target truncates the forward branch.
  await ui.traverseRepoHistory(-1);
  await ui.openRepositoryInDetails('owner/d', 'model', null, 'push');
  deepEq(historyRepos(), ['owner/a', 'owner/b', 'owner/d'], 'a new target after Back discards the Forward branch');
  eq(ui.historyIndex(), 2, 'the new target becomes the current stop');
  eq(nodes.get('#modelsDetailForward').disabled, true, 'Forward is disabled after truncating the branch');
  await ui.traverseRepoHistory(1);
  eq(ui.historyIndex(), 2, 'Forward cannot move past the truncated branch');
}

async function testSameRepoRootKeepsRevisionStop() {
  resetTest();
  await ui.openRepositoryInDetails('owner/model', 'model', 'dev', 'push');
  eq(ui.history()[0].revision, 'dev', 'non-default revision is the current stop');

  calls = [];
  click('#analyzeBtn');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=dev', 'refresh of a resolved model keeps its explicit type and revision');

  await ui.openRepositoryInDetails('owner/model', 'model', null, 'push');
  deepEq(historyRevisions(), ['dev', 'main'], 'same-repo root pushes a new stop instead of replacing dev');
  eq(ui.historyIndex(), 1, 'the root is current');

  calls = [];
  await ui.traverseRepoHistory(-1);
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=dev', 'Back restores the preserved dev stop');
  eq(ui.historyIndex(), 0, 'Back returns to dev');
}

async function testSameRepoRootLinkKeepsResolvedRevision() {
  resetTest();
  analyzeImpl = (rawPath) => {
    const data = defaultAnalyze(rawPath);
    data.refs = [{ name: 'main', type: 'branch' }, { name: 'dev', type: 'branch' }];
    return data;
  };

  // Resolve the repository view explicitly at main so this regression starts
  // from a settled stop instead of the initial pending picker.
  await ui.openRepositoryInDetails('owner/model', 'model', 'main', 'push');
  deepEq(historyTuples(), [['owner/model', 'model', 'main']], 'resolved main view creates one stop');
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main', 'resolved main view loads revision=main');
  eq(nodes.get('#modalBackdrop').classList.contains('active'), false, 'resolved main view shows no revision picker');

  // The real server renderer emits a same-repo root link without a revision.
  const rootLink = serverLink(fixture.serverHtml, 'owner/model', null);
  ok(rootLink, 'server-rendered README must expose the same-repo root link');
  eq(rootLink.type, 'model', 'README root link keeps the model type');

  calls = [];
  const event = clickEvent(linkAnchor(rootLink));
  ui.handleReadmePreviewClick(event);
  eq(event.defaultPrevented, true, 'same-repo README root link must prevent external navigation');
  await flush();

  deepEq(historyTuples(), [['owner/model', 'model', 'main']], 'same-repo root link keeps the single resolved main stop');
  eq(ui.history().length, 1, 'same-repo root link does not add or replace with an unresolved entry');
  eq(ui.currentRepoHistoryEntry().revision, 'main', 'same-repo root link keeps the resolved revision');
  eq(ui.historyIndex(), 0, 'same-repo root link keeps the current stop');
  eq(analyzePaths().length, 1, 'same-repo root link makes one analyze request');
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main', 'same-repo root link refreshes with revision=main');
  ok(!analyzePaths().includes('/api/analyze/owner/model?type=model'), 'same-repo root link never reloads the unresolved model view');
  eq(nodes.get('#modalBackdrop').classList.contains('active'), false, 'same-repo root link does not reopen the revision picker');
  eq(nodes.get('#modelsDetailBack').disabled, true, 'same-repo root link leaves Back disabled');
}

async function testRefreshPendingRevisionPicker() {
  resetTest();
  await ui.openRepositoryInDetails('owner/previous', 'model', null, 'push');

  calls = [];
  analyzeImpl = (rawPath) => {
    const data = defaultAnalyze(rawPath);
    data.repo = 'owner/pending';
    data.refs = [{ name: 'main', type: 'branch' }, { name: 'dev', type: 'branch' }];
    return data;
  };
  await ui.openRepositoryInDetails('owner/pending', 'model', null, 'push');
  eq(ui.currentRepoHistoryEntry().repo, 'owner/pending', 'revision-picker navigation keeps the pending repo');
  eq(ui.currentRepoHistoryEntry().revision, null, 'revision-picker navigation is still pending');

  calls = [];
  click('#analyzeBtn');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/pending?type=model', 'refresh during the revision picker targets the pending repo');
  eq(ui.history().length, 2, 'refresh refines the pending entry instead of duplicating it');
  eq(ui.historyIndex(), 1, 'refresh keeps the pending entry current');
}

async function testRevisionPickerDefaultAction() {
  // A listed main branch is already the picker's default (badged) revision,
  // so the separate default action must be omitted and leave no empty row.
  resetTest();
  analyzeImpl = (rawPath) => {
    const data = defaultAnalyze(rawPath);
    data.refs = [{ name: 'main', type: 'branch' }, { name: 'dev', type: 'branch' }];
    return data;
  };
  await ui.openRepositoryInDetails('owner/with-main', 'model', null, 'push');
  eq(ui.getModal().active, true, 'multiple refs open the revision picker');
  ok(!/Use default \(main\)/.test(ui.getModal().body), 'a listed main branch suppresses the default action');
  ok(!/form-actions/.test(ui.getModal().body), 'the suppressed default action leaves no empty action row');
  match(ui.getModal().body, /ref-badge">default</, 'the listed main branch carries the default badge instead');
  eq(ui.getModal().footer, '', 'a listed main branch leaves the dialog footer empty');
  ok(!/form-actions/.test(ui.getModal().footer), 'a listed main branch adds no action row to the footer');
  ok(!defaultActionButton(ui.getModal().footer), 'no default action is reachable from the footer');

  // Without a main branch the fallback action is the only default. The action
  // row is authored in the body, but setModalBody owns the dialog: it must
  // relocate the row into #modalFooter so the control stays fixed while the
  // body scrolls and remains reachable there.
  resetTest();
  analyzeImpl = (rawPath) => {
    const data = defaultAnalyze(rawPath);
    data.refs = [{ name: 'dev', type: 'branch' }, { name: 'release', type: 'branch' }];
    return data;
  };
  await ui.openRepositoryInDetails('owner/no-main', 'model', null, 'push');
  eq(ui.getModal().active, true, 'multiple non-main branches open the revision picker');
  ok(!/form-actions/.test(ui.getModal().body), 'the action row is transferred out of the dialog body');
  ok(!/Use default \(main\)/.test(ui.getModal().body), 'the default action is not left in the dialog body');
  match(ui.getModal().footer, /form-actions[\s\S]*Use default \(main\)/, 'no main branch keeps the default action in the dialog footer');
  eq(extractButtons(ui.getModal().footer).length, 1, 'the footer holds exactly the default action');
  assertFocusableButton(defaultActionButton(ui.getModal().footer), 'no main branch');
  match(ui.getModal().body, /data-revision="dev"/, 'the picker still lists the branches in the body');

  // Only branch refs count as the default branch: a tag named main does not
  // suppress the fallback action.
  resetTest();
  analyzeImpl = (rawPath) => {
    const data = defaultAnalyze(rawPath);
    data.refs = [{ name: 'dev', type: 'branch' }, { name: 'main', type: 'tag' }];
    return data;
  };
  await ui.openRepositoryInDetails('owner/tag-only-main', 'model', null, 'push');
  eq(ui.getModal().active, true, 'multiple refs open the revision picker');
  match(ui.getModal().footer, /form-actions[\s\S]*Use default \(main\)/, 'a tag named main keeps the default action in the footer');
  assertFocusableButton(defaultActionButton(ui.getModal().footer), 'tag named main');
  ok(!/form-actions/.test(ui.getModal().body), 'a tag named main leaves no action row in the dialog body');
  ok(!/Use default \(main\)/.test(ui.getModal().body), 'a tag named main keeps the default action out of the dialog body');
  ok(!/ref-badge">default</.test(ui.getModal().body), 'a tag named main is not badged as the default branch');
}

async function testCancelInitialRevisionPickerWithCloseButton() {
  resetTest();
  analyzeImpl = (rawPath) => {
    const data = defaultAnalyze(rawPath);
    data.refs = [{ name: 'main', type: 'branch' }, { name: 'dev', type: 'branch' }];
    return data;
  };

  // A resolved view, then a pending navigation whose repository has multiple
  // refs: the real picker opens and loadRepositoryDetails returns with the pane
  // still showing its loading spinner.
  await ui.openRepositoryInDetails('owner/previous', 'model', 'main', 'push');
  await ui.openRepositoryInDetails('owner/pending', 'model', null, 'push');
  deepEq(
    historyTuples(),
    [['owner/previous', 'model', 'main'], ['owner/pending', 'model', null]],
    'pending picker navigation pushes one unresolved stop'
  );
  eq(ui.historyIndex(), 1, 'the pending picker entry is current');
  eq(ui.getModal().active, true, 'multiple refs open the revision picker');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Analyzing owner\/pending/, 'picker navigation leaves the pane loading before cancel');

  // The real X close path.
  click('#modalClose');
  eq(ui.getModal().active, false, 'the X button closes the picker modal');
  ok(!/loading-state|Analyzing/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'cancel replaces the indefinite loading state');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Select a revision/, 'cancel renders an explicit pending prompt');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /reopenRevisionPicker\(\)/, 'the pending prompt can reopen the picker');
  deepEq(
    historyTuples(),
    [['owner/previous', 'model', 'main'], ['owner/pending', 'model', null]],
    'cancel keeps the previous stop and the pending stop'
  );
  eq(ui.historyIndex(), 1, 'cancel keeps the pending stop current');
  eq(ui.currentRepoHistoryEntry().repo, 'owner/pending', 'the current history entry is still the pending repository');
  eq(ui.getDetailHeader().repo, 'owner/pending', 'the header agrees with the pending history entry');
  eq(nodes.get('#modelsDetailBack').disabled, false, 'Back stays enabled with a previous stop');
  eq(nodes.get('#modelsDetailForward').disabled, true, 'Forward stays disabled at the latest pending stop');
  deepEq(
    { ...ui.getSelectionState() },
    { repo: 'owner/pending', type: 'model', isDataset: false, branch: null },
    'cancel leaves no revision selected while the pending repository/type stay resolved'
  );

  // Reopen from the pending prompt and use the default action, which must resolve
  // the pending stop rather than be mistaken for another cancel.
  ui.reopenRevisionPicker();
  eq(ui.getModal().active, true, 'the pending prompt reopens the picker');
  match(ui.getModal().body, /data-revision="dev"/, 'the reopened picker lists the revisions again');
  window.selectRevision('main', false, 'owner/pending');
  await flush();
  eq(ui.getModal().active, false, 'selecting a revision closes the picker');
  deepEq(
    historyTuples(),
    [['owner/previous', 'model', 'main'], ['owner/pending', 'model', 'main']],
    'the reopened default action refines the pending stop without cancelling it'
  );
  eq(ui.historyIndex(), 1, 'selection keeps the refined stop current');
  eq(ui.currentRepoHistoryEntry().revision, 'main', 'the pending stop resolves to the selected revision');
  eq(ui.getCurrentAnalysis().branch, 'main', 'the selected revision is rendered');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /onclick="showRevisionPickerFromAnalysis\(\)"/, 'the resolved view is no longer pending');
  eq(nodes.get('#modelsDetailBack').disabled, false, 'Back stays enabled after resolving the pending stop');
  eq(nodes.get('#modelsDetailForward').disabled, true, 'Forward stays disabled after resolving the pending stop');
}

async function testCancelInitialRevisionPickerWithEscape() {
  resetTest();
  analyzeImpl = (rawPath) => {
    const data = defaultAnalyze(rawPath);
    if (data.repo === 'owner/solo') {
      data.refs = [{ name: 'main', type: 'branch' }, { name: 'dev', type: 'branch' }];
    }
    return data;
  };

  // No previous history entry: the pending state itself must stay coherent.
  nodes.get('#analyzeInput').value = 'owner/solo';
  await ui.analyzeRepo();
  deepEq(historyTuples(), [['owner/solo', null, null]], 'auto-detected picker navigation starts as one untyped pending stop');
  eq(ui.getModal().active, true, 'auto-detected multiple refs open the picker');

  pressEscape();
  eq(ui.getModal().active, false, 'Escape closes the picker modal');
  ok(!/loading-state|Analyzing/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'Escape replaces the indefinite loading state');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Select a revision/, 'Escape renders the explicit pending prompt');
  deepEq(
    historyTuples(),
    [['owner/solo', 'model', null]],
    'cancel refines the pending stop with the namespace resolved by auto-detection'
  );
  eq(ui.historyIndex(), 0, 'the only pending stop stays current');
  eq(nodes.get('#modelsDetailBack').disabled, true, 'Back is disabled without a previous stop');
  eq(nodes.get('#modelsDetailForward').disabled, true, 'Forward is disabled without a forward branch');
  eq(ui.getDetailHeader().repo, 'owner/solo', 'the header identifies the pending repository without a previous view');
  deepEq(
    { ...ui.getSelectionState() },
    { repo: 'owner/solo', type: 'model', isDataset: false, branch: null },
    'the pending selection state agrees with the resolved type and missing revision'
  );

  ui.reopenRevisionPicker();
  eq(ui.getModal().active, true, 'the pending prompt reopens the picker with no previous history entry');
  window.selectRevision('dev', false, 'owner/solo');
  await flush();
  deepEq(
    historyTuples(),
    [['owner/solo', 'model', 'dev']],
    'selection resolves the single pending stop instead of adding a duplicate'
  );
  eq(ui.historyIndex(), 0, 'the resolved stop remains current');
  eq(ui.getCurrentAnalysis().branch, 'dev', 'the selected revision is rendered');
}

async function testCancelAnalysisRevisionPickerKeepsRenderedView() {
  resetTest();
  analyzeImpl = (rawPath) => {
    const data = defaultAnalyze(rawPath);
    data.refs = [{ name: 'main', type: 'branch' }, { name: 'dev', type: 'branch' }];
    return data;
  };
  await ui.openRepositoryInDetails('owner/model', 'model', 'main', 'push');

  const rendered = nodes.get('#modelsOverviewPanel').innerHTML;
  const renderedHistory = historyTuples();
  const renderedHeader = ui.getDetailHeader();
  ok(rendered.includes('showRevisionPickerFromAnalysis'), 'the rendered analysis exposes the change-revision action');

  // X close path of a picker opened from a rendered analysis.
  window.showRevisionPickerFromAnalysis();
  eq(ui.getModal().active, true, 'the rendered analysis reopens the picker');
  click('#modalClose');
  eq(ui.getModal().active, false, 'the X button closes the analysis picker');
  deepEq(historyTuples(), renderedHistory, 'cancelling the analysis picker adds no history stop and rolls nothing back');
  eq(ui.historyIndex(), 0, 'cancelling the analysis picker keeps the rendered stop current');
  eq(ui.getCurrentAnalysis().branch, 'main', 'cancelling the analysis picker keeps the rendered revision');
  eq(ui.getDetailHeader().repo, renderedHeader.repo, 'cancelling the analysis picker keeps the header unchanged');
  eq(nodes.get('#modelsOverviewPanel').innerHTML, rendered, 'cancelling the analysis picker keeps the rendered view unchanged');
  ok(!/Select a revision|loading-state/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'cancelling the analysis picker renders neither a pending prompt nor a spinner');

  // Escape close path behaves the same way.
  window.showRevisionPickerFromAnalysis();
  eq(ui.getModal().active, true, 'the rendered analysis picker reopens after cancel');
  pressEscape();
  eq(ui.getModal().active, false, 'Escape closes the analysis picker');
  deepEq(historyTuples(), renderedHistory, 'Escape on the analysis picker adds no history stop');
  eq(ui.historyIndex(), 0, 'Escape on the analysis picker keeps the rendered stop current');
  eq(ui.getCurrentAnalysis().branch, 'main', 'Escape on the analysis picker keeps the rendered revision');
  eq(nodes.get('#modelsOverviewPanel').innerHTML, rendered, 'Escape on the analysis picker keeps the rendered view unchanged');
}

async function testUnrelatedModalSettlesPendingRevisionPicker() {
  resetTest();
  analyzeImpl = (rawPath) => {
    const data = defaultAnalyze(rawPath);
    data.refs = [{ name: 'main', type: 'branch' }, { name: 'dev', type: 'branch' }];
    return data;
  };

  // A resolved view, then a pending navigation whose repository has multiple
  // refs: the real picker opens and the pane shows its loading spinner.
  await ui.openRepositoryInDetails('owner/previous', 'model', 'main', 'push');
  await ui.openRepositoryInDetails('owner/pending', 'model', null, 'push');
  eq(ui.getModal().active, true, 'the initial pending picker opens before the unrelated modal');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Analyzing owner\/pending/, 'the pending picker leaves the pane loading');

  // An unrelated dialog (for example a finished cache rebuild) replaces the
  // picker. It must settle the pending navigation instead of silently
  // discarding the picker identity and leaving the spinner behind.
  ui.showModal('Rebuild Complete', '<p>Rebuild finished</p>');
  eq(ui.getModal().active, true, 'the unrelated modal opens over the pending navigation');
  eq(ui.getModal().title, 'Rebuild Complete', 'the unrelated modal replaces the revision picker');
  ok(!/loading-state|Analyzing/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'superseding the pending picker clears the loading spinner');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Select a revision/, 'superseding the pending picker renders the explicit pending prompt');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /reopenRevisionPicker\(\)/, 'the settled pending prompt can reopen the picker');
  deepEq(
    historyTuples(),
    [['owner/previous', 'model', 'main'], ['owner/pending', 'model', null]],
    'superseding the picker keeps both history stops and no selection'
  );
  eq(ui.historyIndex(), 1, 'the pending stop stays current after supersession');
  eq(ui.getDetailHeader().repo, 'owner/pending', 'the header agrees with the pending history entry after supersession');
  eq(nodes.get('#modelsDetailBack').disabled, false, 'Back stays enabled after supersession');
  eq(nodes.get('#modelsDetailForward').disabled, true, 'Forward stays disabled at the latest pending stop');
  deepEq(
    { ...ui.getSelectionState() },
    { repo: 'owner/pending', type: 'model', isDataset: false, branch: null },
    'supersession leaves no revision selected while the pending repository/type stay resolved'
  );

  // Closing the unrelated modal must leave the coherent pending state, not the
  // indefinite loading state.
  click('#modalClose');
  eq(ui.getModal().active, false, 'the X button closes the unrelated modal');
  ok(!/loading-state|Analyzing/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'closing the unrelated modal leaves no loading spinner');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Select a revision/, 'closing the unrelated modal keeps the explicit pending prompt');
  deepEq(
    historyTuples(),
    [['owner/previous', 'model', 'main'], ['owner/pending', 'model', null]],
    'closing the unrelated modal does not rewrite history'
  );
  eq(ui.historyIndex(), 1, 'closing the unrelated modal keeps the pending stop current');
  eq(ui.getDetailHeader().repo, 'owner/pending', 'closing the unrelated modal keeps the header coherent');
  eq(nodes.get('#modelsDetailBack').disabled, false, 'Back stays enabled after closing the unrelated modal');
  eq(nodes.get('#modelsDetailForward').disabled, true, 'Forward stays disabled after closing the unrelated modal');

  // The pending stop can still be reopened and resolved normally.
  ui.reopenRevisionPicker();
  eq(ui.getModal().active, true, 'the settled prompt reopens the picker after the unrelated modal');
  match(ui.getModal().body, /data-revision="dev"/, 'the reopened picker lists the revisions again');
  window.selectRevision('dev', false, 'owner/pending');
  await flush();
  eq(ui.getModal().active, false, 'selecting a revision closes the reopened picker');
  deepEq(
    historyTuples(),
    [['owner/previous', 'model', 'main'], ['owner/pending', 'model', 'dev']],
    'the pending stop resolves normally after the unrelated modal'
  );
  eq(ui.getCurrentAnalysis().branch, 'dev', 'the revision selected after supersession is rendered');

  // Escape on the unrelated modal follows the same coherent path.
  await ui.openRepositoryInDetails('owner/pending2', 'model', null, 'push');
  eq(ui.getModal().active, true, 'a second initial pending picker opens');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Analyzing owner\/pending2/, 'the second pending picker leaves the pane loading');
  ui.showModal('Rebuild Complete', '<p>Rebuild finished</p>');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Select a revision/, 'supersession settles the second pending picker');
  pressEscape();
  eq(ui.getModal().active, false, 'Escape closes the unrelated modal');
  ok(!/loading-state|Analyzing/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'Escape close leaves no loading spinner');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Select a revision/, 'Escape close keeps the explicit pending prompt');
  eq(ui.currentRepoHistoryEntry().repo, 'owner/pending2', 'Escape close keeps the second pending stop current');
  eq(ui.currentRepoHistoryEntry().revision, null, 'Escape close does not invent a revision selection');
}

async function testUnrelatedModalKeepsAnalysisRevisionPickerView() {
  resetTest();
  analyzeImpl = (rawPath) => {
    const data = defaultAnalyze(rawPath);
    data.refs = [{ name: 'main', type: 'branch' }, { name: 'dev', type: 'branch' }];
    return data;
  };
  await ui.openRepositoryInDetails('owner/model', 'model', 'main', 'push');

  const rendered = nodes.get('#modelsOverviewPanel').innerHTML;
  const renderedHistory = historyTuples();
  const renderedHeader = ui.getDetailHeader();
  const renderedSelection = { ...ui.getSelectionState() };
  ok(rendered.includes('showRevisionPickerFromAnalysis'), 'the rendered analysis exposes the change-revision action');

  // A picker reopened from a rendered analysis is a view transition. An
  // unrelated modal that replaces it must not settle anything or touch the
  // rendered analysis.
  window.showRevisionPickerFromAnalysis();
  eq(ui.getModal().active, true, 'the analysis picker opens');
  ui.showModal('Rebuild Complete', '<p>Rebuild finished</p>');
  eq(ui.getModal().active, true, 'the unrelated modal replaces the analysis picker');
  eq(nodes.get('#modelsOverviewPanel').innerHTML, rendered, 'an unrelated modal leaves the rendered analysis unchanged');
  ok(!/Select a revision|loading-state/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'an unrelated modal renders neither a pending prompt nor a spinner for the analysis picker');
  deepEq(historyTuples(), renderedHistory, 'an unrelated modal adds no history stop for the analysis picker');
  eq(ui.getDetailHeader().repo, renderedHeader.repo, 'an unrelated modal keeps the analysis header unchanged');
  deepEq({ ...ui.getSelectionState() }, renderedSelection, 'an unrelated modal keeps the rendered selection state unchanged');

  click('#modalClose');
  eq(ui.getModal().active, false, 'the unrelated modal closes');
  eq(nodes.get('#modelsOverviewPanel').innerHTML, rendered, 'closing the unrelated modal leaves the rendered analysis unchanged');
  ok(!/Select a revision|loading-state/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'closing the unrelated modal renders neither a pending prompt nor a spinner for the analysis picker');
  deepEq(historyTuples(), renderedHistory, 'closing the unrelated modal keeps the analysis history unchanged');
}

async function testRevisionChangeFromRenderedAnalysis() {
  resetTest();
  analyzeImpl = (rawPath) => {
    const data = defaultAnalyze(rawPath);
    data.refs = [{ name: 'main', type: 'branch' }, { name: 'dev', type: 'branch' }];
    return data;
  };

  // The initial pending picker has no rendered view yet. Choosing main refines
  // the one pending entry instead of adding a stop.
  await ui.openRepositoryInDetails('owner/model', 'model', null, 'push');
  eq(ui.history().length, 1, 'initial revision navigation creates one pending stop');
  eq(ui.currentRepoHistoryEntry().revision, null, 'initial picker keeps the entry pending');
  match(nodes.get('#modalBody').innerHTML, /data-revision="main"/, 'initial picker lists main');

  calls = [];
  window.selectRevision('main', false, 'owner/model');
  await flush();
  deepEq(
    historyTuples(),
    [['owner/model', 'model', 'main']],
    'initial picker selection refines the pending entry into one main stop'
  );
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main', 'initial picker selection loads main');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /onclick="showRevisionPickerFromAnalysis\(\)"/, 'rendered analysis header exposes the change picker link');

  // The rendered analysis header's change link reopens the picker for a view
  // that is already a history stop; choosing dev must preserve main.
  calls = [];
  window.showRevisionPickerFromAnalysis();
  match(nodes.get('#modalBody').innerHTML, /data-revision="dev"/, 'rendered analysis picker lists dev');

  window.selectRevision('dev', false, 'owner/model');
  await flush();
  deepEq(
    historyTuples(),
    [['owner/model', 'model', 'main'], ['owner/model', 'model', 'dev']],
    'rendered analysis revision change pushes dev after main'
  );
  eq(ui.historyIndex(), 1, 'rendered analysis revision change is the current stop');
  eq(ui.currentRepoHistoryEntry().revision, 'dev', 'the current stop is dev');
  eq(ui.getCurrentAnalysis().branch, 'dev', 'the current analysis renders dev');
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=dev', 'revision change loads dev');
  eq(nodes.get('#modelsDetailBack').disabled, false, 'Back remains enabled after the revision change');

  calls = [];
  await ui.traverseRepoHistory(-1);
  eq(ui.historyIndex(), 0, 'Back returns to the preserved main stop');
  eq(ui.currentRepoHistoryEntry().revision, 'main', 'the current stop is main again');
  eq(ui.getCurrentAnalysis().branch, 'main', 'the rendered analysis is main again');
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main', 'Back reloads the main analysis');
  eq(nodes.get('#modelsDetailBack').disabled, true, 'Back is disabled at the first stop');
  eq(nodes.get('#modelsDetailForward').disabled, false, 'Forward is enabled after returning to main');

  // Re-selecting the revision already rendered refines the current stop
  // instead of duplicating it, and keeps the Forward branch intact.
  calls = [];
  window.showRevisionPickerFromAnalysis();
  window.selectRevision('main', false, 'owner/model');
  await flush();
  deepEq(
    historyTuples(),
    [['owner/model', 'model', 'main'], ['owner/model', 'model', 'dev']],
    're-selecting the rendered revision does not duplicate the stop'
  );
  eq(ui.historyIndex(), 0, 're-selecting the rendered revision keeps the current stop');
  eq(nodes.get('#modelsDetailForward').disabled, false, 'the preserved Forward stop remains reachable');

  calls = [];
  await ui.traverseRepoHistory(1);
  eq(ui.historyIndex(), 1, 'Forward returns to dev');
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=dev', 'Forward reloads the dev analysis');
}

async function testRevisionPickerScopedToItsNavigation() {
  resetTest();
  analyzeImpl = (rawPath) => {
    const data = defaultAnalyze(rawPath);
    if (data.repo === 'owner/a' || data.repo === 'owner/c') {
      data.refs = [{ name: 'main', type: 'branch' }, { name: 'dev', type: 'branch' }];
    }
    return data;
  };

  // Open the picker for A, then leave its revision unresolved.
  await ui.openRepositoryInDetails('owner/a', 'model', null, 'push');
  eq(ui.getModal().active, true, 'A revision picker opens');
  eq(ui.currentRepoHistoryEntry().repo, 'owner/a', 'A pending stop is current while its picker is open');
  eq(ui.currentRepoHistoryEntry().revision, null, 'A pending stop has no revision yet');

  // Start a new repository transition to B. B has one ref, so it resolves
  // without opening a replacement picker.
  const navigation = ui.openRepositoryInDetails('owner/b', 'model', null, 'push');
  eq(ui.getModal().active, false, 'a new repository transition closes the A picker immediately');
  await flush();
  eq(ui.currentRepoHistoryEntry().repo, 'owner/b', 'B becomes the current history stop');
  eq(ui.currentRepoHistoryEntry().revision, 'main', 'B resolves to its default revision');
  eq(ui.getCurrentAnalysis().repo, 'owner/b', 'B is the rendered analysis');
  await navigation;

  const beforeHistory = historyTuples();
  const beforeSelection = { ...ui.getSelectionState() };

  // A stale A button call must be ignored: it belongs to the superseded
  // navigation and would otherwise replace B's stop with A at dev.
  window.selectRevision('dev', false, 'owner/a');
  await flush();
  eq(ui.currentRepoHistoryEntry().repo, 'owner/b', 'stale A selection leaves B as the current stop');
  eq(ui.currentRepoHistoryEntry().revision, 'main', 'stale A selection leaves B on its revision');
  eq(ui.getCurrentAnalysis().repo, 'owner/b', 'stale A selection leaves B rendered');
  deepEq(historyTuples(), beforeHistory, 'stale A selection does not rewrite history');
  deepEq({ ...ui.getSelectionState() }, beforeSelection, 'stale A selection does not change the selection state');

  // Normal selection still applies while its own navigation is current.
  await ui.openRepositoryInDetails('owner/c', 'model', null, 'push');
  eq(ui.getModal().active, true, 'C revision picker opens for the current navigation');
  window.selectRevision('dev', false, 'owner/c');
  await flush();
  eq(ui.getModal().active, false, 'C selection closes its picker');
  eq(ui.currentRepoHistoryEntry().repo, 'owner/c', 'C remains the current stop after selection');
  eq(ui.currentRepoHistoryEntry().revision, 'dev', 'C selection resolves the same stop to dev');
  eq(ui.getCurrentAnalysis().branch, 'dev', 'C selection renders the selected revision');
}

async function testRefreshInFlightNavigation() {
  resetTest();
  await ui.openRepositoryInDetails('owner/previous', 'model', null, 'push');

  const pending = [];
  calls = [];
  analyzeImpl = (rawPath) => new Promise(resolve => {
    pending.push(() => resolve({ ...defaultAnalyze(rawPath), repo: 'owner/inflight' }));
  });
  const navigation = ui.openRepositoryInDetails('owner/inflight', 'model', null, 'push');
  await new Promise(resolve => setImmediate(resolve));
  eq(lastAnalyzePath(), '/api/analyze/owner/inflight?type=model', 'in-flight navigation starts against the new repo');

  calls = [];
  click('#analyzeBtn');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/inflight?type=model', 'refresh during an in-flight navigation targets the pending repo');

  while (pending.length) pending.shift()();
  await navigation;
  await flush();
  eq(ui.currentRepoHistoryEntry().repo, 'owner/inflight', 'refresh keeps the in-flight repo current');
}

async function testDetailHeaderTracksTypedInFlightNavigation() {
  resetTest();
  await ui.openRepositoryInDetails('owner/previous', 'model', null, 'push');
  eq(ui.getDetailHeader().repo, 'owner/previous', 'rendered model view labels the previous repository');
  eq(ui.getDetailHeader().href, 'https://huggingface.co/owner/previous', 'rendered model view links the previous repository');

  // Start A -> B typed navigation and stop before the response resolves.
  const deferred = deferredAnalyze();
  const navigation = ui.openRepositoryInDetails('owner/next', 'dataset', null, 'push');
  await flush();
  eq(deferred.path(), '/api/analyze/owner/next?type=dataset', 'typed transition requests the target dataset namespace');
  eq(ui.getDetailHeader().repo, 'owner/next', 'header identifies the target while it loads');
  eq(ui.getDetailHeader().href, 'https://huggingface.co/datasets/owner/next', 'dataset Hub link targets the new repository while loading');
  ok(!/owner\/previous/.test(ui.getDetailHeader().href), 'in-flight dataset link never keeps the previous href');
  deepEq(
    { ...ui.getSelectionState() },
    { repo: 'owner/next', type: 'dataset', isDataset: true, branch: 'main' },
    'selection state reflects the target transition before the response'
  );

  deferred.settle.resolve();
  await navigation;
  await flush();
  eq(ui.getDetailHeader().repo, 'owner/next', 'header stays on the target after resolution');
  eq(ui.getDetailHeader().href, 'https://huggingface.co/datasets/owner/next', 'dataset Hub link stays correct after resolution');
  eq(ui.getDetailHeader().hidden, false, 'resolved dataset keeps the Hub action visible');
}

async function testDetailHeaderSurvivesGenericAnalyzeError() {
  resetTest();
  await ui.openRepositoryInDetails('owner/previous', 'model', null, 'push');

  const deferred = deferredAnalyze();
  const navigation = ui.openRepositoryInDetails('owner/failing', 'dataset', null, 'push');
  await flush();
  eq(ui.getDetailHeader().repo, 'owner/failing', 'loading target labels the failing repository');
  eq(ui.getDetailHeader().href, 'https://huggingface.co/datasets/owner/failing', 'loading target links the failing dataset');

  deferred.settle.reject(new Error('analysis unavailable'));
  await navigation;
  await flush();
  eq(ui.getDetailHeader().repo, 'owner/failing', 'generic analyze error leaves the header on the target repository');
  eq(ui.getDetailHeader().href, 'https://huggingface.co/datasets/owner/failing', 'generic analyze error keeps the target dataset Hub link');
  eq(ui.getDetailHeader().hidden, false, 'generic analyze error keeps the known target type visible');
  deepEq(
    { ...ui.getSelectionState() },
    { repo: 'owner/failing', type: 'dataset', isDataset: true, branch: 'main' },
    'generic analyze error leaves selection state on the target repository'
  );
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Analysis Failed/, 'generic analyze error renders the failure state');
  ok(!/owner\/previous/.test(ui.getDetailHeader().repo + ui.getDetailHeader().href), 'generic analyze error never reverts to the previous repository');
}

async function testSearchRowDatasetHeaderDuringLoading() {
  resetTest();
  const deferred = deferredAnalyze();
  const row = makeNode({ dataset: { repoType: 'dataset' } });
  ui.modelsSelectRow(row, 'owner/data');
  await flush();

  eq(deferred.path(), '/api/analyze/owner/data?type=dataset', 'dataset search row requests the dataset namespace');
  eq(ui.getDetailHeader().repo, 'owner/data', 'dataset search row labels the target while loading');
  eq(ui.getDetailHeader().href, 'https://huggingface.co/datasets/owner/data', 'dataset search row uses the dataset Hub URL while loading');
  ok(ui.getDetailHeader().href !== 'https://huggingface.co/owner/data', 'dataset search row never builds the model Hub URL');
  eq(ui.getSelectionState().isDataset, true, 'dataset search row state is dataset during loading');
  eq(ui.getSelectionState().type, 'dataset', 'dataset search row type is dataset during loading');

  deferred.settle.resolve();
  await flush();
  eq(ui.getDetailHeader().href, 'https://huggingface.co/datasets/owner/data', 'dataset search row keeps the dataset Hub URL after resolution');
}

async function testUntypedNavigationHidesHubLinkUntilResolved() {
  resetTest();
  await ui.openRepositoryInDetails('owner/previous', 'model', null, 'push');
  ok(ui.getDetailHeader().href !== '', 'previous view exposes its Hub link');

  const deferred = deferredAnalyze();
  nodes.get('#analyzeInput').value = 'owner/auto';
  const navigation = ui.analyzeRepo();
  await flush();
  eq(deferred.path(), '/api/analyze/owner/auto', 'untyped Analyze-field transition keeps auto-detection');
  eq(ui.getDetailHeader().repo, 'owner/auto', 'untyped transition labels the target immediately');
  eq(ui.getDetailHeader().hidden, true, 'untyped transition hides the Hub action while the type is unknown');
  eq(ui.getDetailHeader().href, '', 'untyped transition clears the previous Hub href');
  ok(!/owner\/previous/.test(ui.getDetailHeader().href), 'untyped transition never keeps the previous href');
  eq(ui.getSelectionState().repo, 'owner/auto', 'untyped transition selects the target repository');
  eq(ui.getSelectionState().type, null, 'untyped transition leaves the namespace unresolved');

  deferred.settle.resolve();
  await navigation;
  await flush();
  eq(ui.getDetailHeader().repo, 'owner/auto', 'auto-detected view keeps the target repository');
  eq(ui.getDetailHeader().hidden, false, 'auto-detection reveals the Hub action once the type resolves');
  eq(ui.getDetailHeader().href, 'https://huggingface.co/owner/auto', 'auto-detected model resolves the model Hub link');
  eq(ui.getSelectionState().type, 'model', 'auto-detection resolves the selection type');
}

async function testHeaderResyncDuringInFlightNavigation() {
  resetTest();
  await ui.openRepositoryInDetails('owner/previous', 'model', null, 'push');

  const deferred = deferredAnalyze();
  const navigation = ui.openRepositoryInDetails('owner/next', 'dataset', null, 'push');
  await flush();
  eq(ui.getDetailHeader().repo, 'owner/next', 'in-flight target is selected before re-sync');

  // Settings and health can resolve after a navigation starts. Their re-sync
  // must use the target selection state rather than the previous view.
  await ui.loadStorageModeBadge();
  await flush();
  eq(ui.getDetailHeader().repo, 'owner/next', 'settings re-sync keeps the in-flight target repository');
  eq(ui.getDetailHeader().href, 'https://huggingface.co/datasets/owner/next', 'settings re-sync keeps the in-flight dataset link');

  await ui.loadAppVersion();
  await flush();
  eq(ui.getDetailHeader().repo, 'owner/next', 'health re-sync keeps the in-flight target repository');
  eq(ui.getDetailHeader().href, 'https://huggingface.co/datasets/owner/next', 'health re-sync keeps the in-flight dataset link');

  deferred.settle.resolve();
  await navigation;
  await flush();
  eq(ui.getDetailHeader().repo, 'owner/next', 're-synced target survives response resolution');
  eq(ui.getDetailHeader().href, 'https://huggingface.co/datasets/owner/next', 're-synced dataset link survives response resolution');
}

async function testSearchRowAndDetailHeader() {
  resetTest();
  const row = makeNode({ dataset: { repoType: 'dataset' } });
  ui.modelsSelectRow(row, 'owner/data');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/data?type=dataset', 'dataset search rows keep their explicit type');

  resetTest();
  ui.state.settings = { endpoint: 'https://hf.example.test:443' };
  await ui.openRepositoryInDetails('owner/model', 'dataset', null, 'push');
  eq(ui.getDetailHeader().href, 'https://hf.example.test/datasets/owner/model', 'external Hub action uses the configured endpoint');
  eq(ui.getDetailHeader().repo, 'owner/model', 'detail header keeps the repository identity');
}

async function testDetailHeaderEndpointFromHealth() {
  const endpoint = fixture.pathPrefixedEndpoint;

  // Counterexample: a custom endpoint is configured server-side, but only
  // /api/health reports it; /api/settings is empty or failed. Before health
  // resolves, the Hub action must stay hidden instead of guessing the default.
  resetTest();
  ui.state.settings = {};
  ui.state.settingsLoadFailed = true;
  healthImpl = () => ({ status: 'ok', version: 'test', endpoint });

  await ui.openRepositoryInDetails('owner/model', 'model', null, 'push');
  await flush();
  eq(ui.getDetailHeader().repo, 'owner/model', 'detail header still shows the repository without endpoint settings');
  eq(ui.getDetailHeader().hidden, true, 'Hub action stays hidden while the endpoint is unknown');
  eq(ui.getDetailHeader().href, '', 'Hub action keeps no guessed href while the endpoint is unknown');
  ok(!/huggingface\.co/.test(ui.getDetailHeader().href), 'Hub action never guesses huggingface.co');

  await ui.loadAppVersion();
  await flush();
  eq(ui.getDetailHeader().hidden, false, 'health endpoint reveals the Hub action');
  eq(ui.getDetailHeader().href, `${endpoint}/owner/model`, 'health endpoint including its path prefix drives the Hub action');
  ok(!/huggingface\.co/.test(ui.getDetailHeader().href), 'custom health endpoint never falls back to huggingface.co');

  // Empty server config: health reports the public Hub, so the link works and
  // the dataset namespace prefix is preserved.
  resetTest();
  ui.state.settings = {};
  ui.state.settingsLoadFailed = true;
  healthImpl = () => ({ status: 'ok', version: 'test', endpoint: 'https://huggingface.co' });

  await ui.openRepositoryInDetails('owner/model', 'dataset', null, 'push');
  await flush();
  eq(ui.getDetailHeader().hidden, true, 'Hub action waits for the health response before using the default endpoint');
  await ui.loadAppVersion();
  await flush();
  eq(ui.getDetailHeader().href, 'https://huggingface.co/datasets/owner/model', 'default health endpoint drives the dataset Hub action');
  eq(ui.getDetailHeader().hidden, false, 'default health endpoint reveals the dataset Hub action');
}

async function testDetailHeaderEndpointFromSettings() {
  const customEndpoint = 'https://hf.example.test';

  // A custom endpoint arrived from /api/health, then a settings load reports
  // the default (empty) endpoint. The stale health value must not keep driving
  // the Hub action.
  resetTest();
  ui.state.settings = {};
  ui.state.settingsLoadFailed = true;
  healthImpl = () => ({ status: 'ok', version: 'test', endpoint: customEndpoint });
  settingsImpl = () => ({ endpoint: '' });

  await ui.openRepositoryInDetails('owner/model', 'model', null, 'push');
  await ui.loadAppVersion();
  await flush();
  eq(ui.getDetailHeader().href, `${customEndpoint}/owner/model`, 'health endpoint drives the Hub action before settings load');

  await ui.loadStorageModeBadge();
  await flush();
  eq(ui.getDetailHeader().href, 'https://huggingface.co/owner/model', 'default settings endpoint replaces the stale health endpoint');
  eq(ui.getDetailHeader().hidden, false, 'default settings endpoint keeps the Hub action visible');
  ok(!/hf\.example\.test/.test(ui.getDetailHeader().href), 'stale custom health endpoint no longer drives the Hub action');

  // Health failed or returned no endpoint, then a settings load reports the
  // default endpoint. The default is known, so the action must appear instead
  // of staying hidden.
  resetTest();
  ui.state.settings = {};
  ui.state.settingsLoadFailed = true;
  healthImpl = () => ({ status: 'ok', version: 'test', endpoint: '' });
  settingsImpl = () => ({ endpoint: '' });

  await ui.openRepositoryInDetails('owner/model', 'model', null, 'push');
  await flush();
  eq(ui.getDetailHeader().hidden, true, 'Hub action stays hidden while the endpoint is unknown');

  await ui.loadAppVersion();
  await flush();
  eq(ui.getDetailHeader().hidden, true, 'empty health endpoint leaves the Hub action hidden');

  await ui.loadStorageModeBadge();
  await flush();
  eq(ui.getDetailHeader().hidden, false, 'default settings endpoint reveals the Hub action');
  eq(ui.getDetailHeader().href, 'https://huggingface.co/owner/model', 'default settings endpoint supplies the Hub href');
}

async function testSettingsEndpointAuthoritativeOverLateHealth() {
  const customEndpoint = 'https://hf.example.test';

  resetTest();
  ui.state.settings = {};
  ui.state.settingsLoadFailed = true;
  settingsImpl = () => ({ endpoint: '' });

  // Health snapshotted the custom endpoint at startup but its response is
  // deferred. Settings resolve first with the default (empty) preference.
  let settleHealth;
  healthImpl = () => new Promise(resolve => { settleHealth = resolve; });
  const health = ui.loadAppVersion();

  await ui.openRepositoryInDetails('owner/model', 'model', null, 'push');
  await flush();
  eq(ui.getDetailHeader().hidden, true, 'Hub action stays hidden until settings or health supplies an endpoint');

  await ui.loadStorageModeBadge();
  await flush();
  eq(ui.state.serverEndpoint, 'https://huggingface.co', 'default settings endpoint is remembered');
  eq(ui.getDetailHeader().href, 'https://huggingface.co/owner/model', 'default settings endpoint drives the Hub action before health resolves');

  // The late health response must not restore its stale custom snapshot over
  // the settings-authoritative default.
  settleHealth({ status: 'ok', version: 'test', endpoint: customEndpoint });
  await health;
  await flush();

  eq(ui.state.serverEndpoint, 'https://huggingface.co', 'late health response does not overwrite the remembered endpoint');
  eq(ui.getDetailHeader().href, 'https://huggingface.co/owner/model', 'late health endpoint never replaces the settings-authoritative link');
  ok(!/hf\.example\.test/.test(ui.getDetailHeader().href), 'late custom health endpoint never appears in the Hub link');
}

async function testNavigationPreservesCommunityPanel() {
  resetTest();

  // Establish the Community scope for this repository first: a scope change
  // legitimately clears Community state, so this test exercises an ordinary
  // navigation of the same repository view.
  await ui.openRepositoryInDetails('owner/model', 'model', 'main', 'push');

  const overview = nodes.get('#modelsOverviewPanel');
  const community = nodes.get('#modelsCommunityPanel');
  const shared = nodes.get('#analyzeResult');
  const seeded = '<div class="community-view">preserved community content</div>';
  community.innerHTML = seeded;

  // A different revision is a full view transition: it clears to the loading
  // state while the Overview panel, not the shared container, owns the render.
  const pending = ui.openRepositoryInDetails('owner/model', 'model', 'dev', 'push');
  // loadRepositoryDetails writes its loading state synchronously, before the
  // first await, so the Overview panel must already own it here.
  match(overview.innerHTML, /Analyzing owner\/model/, 'loading state renders in the Overview panel');
  ok(!/Analyzing|loading-state/.test(shared.innerHTML), 'navigation leaves the shared result container untouched');
  eq(community.innerHTML, seeded, 'Community panel survives the loading state');

  await pending;
  await flush();
  match(overview.innerHTML, /analysis-card/, 'analysis result renders in the Overview panel');
  eq(community.innerHTML, seeded, 'Community panel is preserved across repository navigation');
  eq(shared.innerHTML, '', 'shared result container is not the render target');
}

async function testSameViewRefreshKeepsRenderedDetails() {
  resetTest();
  eq(analysisLiveRegionNode.getAttribute('role'), 'status', 'analysis live region has status role');
  eq(analysisLiveRegionNode.getAttribute('aria-live'), 'polite', 'analysis live region is polite');
  eq(analysisLiveRegionNode.getAttribute('aria-atomic'), 'true', 'analysis live region is atomic');
  ok(analysisLiveRegionNode.classList.contains('visually-hidden'), 'analysis live region is visually hidden');
  await ui.openRepositoryInDetails('owner/model', 'model', 'main', 'push');
  const overview = nodes.get('#modelsOverviewPanel');
  const initialHtml = overview.innerHTML;
  ok(/analysis-card/.test(initialHtml), 'initial view renders the analysis details');

  const deferred = deferredAnalyze();
  click('#analyzeBtn');
  await flush();
  eq(deferred.path(), '/api/analyze/owner/model?type=model&revision=main', 'same-view refresh requests the displayed view');
  eq(overview.innerHTML, initialHtml, 'same-view refresh keeps rendered details mounted while pending');
  ok(!/loading-state|Analyzing/.test(overview.innerHTML), 'same-view refresh does not render the loading state');
  assertAnalyzeRefreshBusy(true, 'same-view refresh pending');
  eq(analysisLiveStatus(), 'Refreshing owner/model…', 'same-view refresh announces progress');

  deferred.settle.resolve({ ...defaultAnalyze(deferred.path()), type_description: 'refreshed-result' });
  await flush();
  match(overview.innerHTML, /refreshed-result/, 'same-view refresh renders the new result when it arrives');
  ok(!/loading-state|Analyzing/.test(overview.innerHTML), 'completed same-view refresh leaves no loading state');
  assertAnalyzeRefreshBusy(false, 'same-view refresh resolved');
  eq(analysisLiveStatus(), 'Analysis updated for owner/model.', 'same-view refresh announces completion');
  eq(ui.getCurrentAnalysis().type_description, 'refreshed-result', 'same-view refresh commits the new analysis');
  eq(ui.history().length, 1, 'same-view refresh refines the current history stop');

  ui.activateDetailTab('files');
  eq(overview.hidden, true, 'Files tab hides the Overview panel');
  const tabDeferred = deferredAnalyze();
  click('#analyzeBtn');
  await flush();
  eq(overview.hidden, true, 'Overview stays hidden while a quiet refresh is pending on Files');
  eq(analysisLiveStatus(), 'Refreshing owner/model…', 'live status announces progress while Overview is hidden');
  tabDeferred.settle.resolve({ ...defaultAnalyze(tabDeferred.path()), type_description: 'files-tab-result' });
  await flush();
  match(overview.innerHTML, /files-tab-result/, 'quiet refresh on Files renders the result');
  eq(analysisLiveStatus(), 'Analysis updated for owner/model.', 'live status announces completion across tabs');
  eq(overview.hidden, false, 'settled refresh returns to the Overview panel');
}

async function testSameViewRefreshGuardsDuplicateTriggers() {
  resetTest();
  await ui.openRepositoryInDetails('owner/model', 'model', 'main', 'push');
  const overview = nodes.get('#modelsOverviewPanel');

  calls = [];
  let deferred = deferredAnalyze();
  clickAnalyzer('2');
  await flush();
  eq(deferred.path(), '/api/analyze/owner/model?type=model&revision=main&analyzer=2', 'Analyzer 2 refresh sends analyzer=2');
  eq(analyzePaths().length, 1, 'Analyzer 2 refresh issues one request');
  assertAnalyzeRefreshBusy(true, 'Analyzer 2 refresh pending');
  ok(/analysis-card/.test(overview.innerHTML) && !/loading-state/.test(overview.innerHTML), 'Analyzer 2 refresh keeps rendered details mounted');
  assertAnalyzerSwitchState('2', 'Analyzer 2 pending', true);
  assertAnalyzerExtrasState(true, true, false, 'Analyzer 2 pending', true);
  eq(analysisLiveStatus(), 'Refreshing owner/model…', 'Analyzer 2 refresh announces progress');
  eq(analysisLiveAnnouncements().length, 1, 'Analyzer 2 refresh announces progress once');

  click('#analyzeBtn');
  clickAnalyzer('1');
  pressAnalyzerKey('2', 'ArrowLeft');
  clickAnalyzerExtras(true);
  eq(analyzePaths().length, 1, 'duplicate same-view triggers issue no second analyze request');
  assertAnalyzerSwitchState('2', 'guarded triggers keep Analyzer 2', true);
  assertAnalyzerExtrasState(true, true, false, 'guarded extras change is reverted', true);
  assertAnalyzeRefreshBusy(true, 'still waiting after duplicate triggers');
  eq(analysisLiveAnnouncements().length, 1, 'guarded triggers do not duplicate the live announcement');
  eq(analysisLiveStatus(), 'Refreshing owner/model…', 'guarded triggers keep the progress status');

  deferred.settle.resolve({ ...defaultAnalyze(deferred.path()), type_description: 'analyzer-2-result' });
  await flush();
  match(overview.innerHTML, /analyzer-2-result/, 'Analyzer 2 quiet refresh renders its result');
  assertAnalyzeRefreshBusy(false, 'Analyzer 2 refresh resolved');
  assertAnalyzerSwitchState('2', 'Analyzer 2 refresh resolved');
  assertAnalyzerExtrasState(true, true, false, 'Analyzer 2 refresh resolved');
  eq(analysisLiveStatus(), 'Analysis updated for owner/model.', 'Analyzer 2 refresh announces completion');

  calls = [];
  deferred = deferredAnalyze();
  clickAnalyzerExtras(true);
  await flush();
  eq(deferred.path(), '/api/analyze/owner/model?type=model&revision=main&analyzer=2&artifacts=variant,format', 'extras refresh keeps Analyzer 2 and artifacts params');
  eq(analyzePaths().length, 1, 'extras refresh issues one request');
  assertAnalyzeRefreshBusy(true, 'extras refresh pending');
  ok(/analyzer-2-result/.test(overview.innerHTML) && !/loading-state|Analyzing/.test(overview.innerHTML), 'extras refresh keeps rendered details mounted');
  assertAnalyzerSwitchState('2', 'extras refresh pending', true);
  assertAnalyzerExtrasState(true, true, true, 'extras refresh pending', true);
  eq(analysisLiveStatus(), 'Refreshing owner/model…', 'extras refresh announces progress');
  deferred.settle.resolve({ ...defaultAnalyze(deferred.path()), type_description: 'extras-result' });
  await flush();
  match(overview.innerHTML, /extras-result/, 'extras quiet refresh renders its result');
  assertAnalyzeRefreshBusy(false, 'extras refresh resolved');
  assertAnalyzerSwitchState('2', 'extras refresh resolved');
  assertAnalyzerExtrasState(true, true, true, 'extras refresh resolved');
  eq(analysisLiveStatus(), 'Analysis updated for owner/model.', 'extras refresh announces completion');
  deepEq(historyTuples(), [['owner/model', 'model', 'main']], 'analyzer and extras quiet refreshes keep one history stop');
}

async function testDifferentViewNavigationSupersedesQuietRefresh() {
  resetTest();
  await ui.openRepositoryInDetails('owner/model', 'model', 'main', 'push');
  const overview = nodes.get('#modelsOverviewPanel');
  const pending = [];
  analyzeImpl = rawPath => new Promise(resolve => pending.push({ rawPath, resolve }));
  const settle = (entry, data) => entry.resolve(data || defaultAnalyze(entry.rawPath));

  calls = [];
  click('#analyzeBtn');
  await flush();
  eq(pending.length, 1, 'quiet refresh starts one request');
  assertAnalyzeRefreshBusy(true, 'quiet refresh before different navigation');
  eq(analysisLiveStatus(), 'Refreshing owner/model…', 'quiet refresh announces progress before navigation');

  const navigation = ui.openRepositoryInDetails('owner/other', 'dataset', 'dev', 'push');
  await flush();
  eq(pending.length, 2, 'different view navigation starts its own request');
  eq(pending[1].rawPath, '/api/analyze/owner/other?type=dataset&revision=dev', 'different view sends its target identity');
  match(overview.innerHTML, /Analyzing owner\/other \(dev\)/, 'different view shows the loading state immediately');
  assertAnalyzeRefreshBusy(false, 'different view clears the quiet busy indicator');
  eq(analysisLiveStatus(), '', 'different view clears the quiet live status');
  eq(ui.getCurrentAnalysis(), null, 'different view clears the displayed analysis while loading');

  settle(pending[1]);
  await navigation;
  await flush();
  match(overview.innerHTML, /owner\/other/, 'different view renders its own result');
  assertAnalyzeRefreshBusy(false, 'different view resolved with no busy indicator');

  calls = [];
  click('#analyzeBtn');
  await flush();
  eq(pending.length, 3, 'new same-view refresh starts after navigation settles');
  eq(pending[2].rawPath, '/api/analyze/owner/other?type=dataset&revision=dev', 'new quiet refresh targets the displayed view');
  assertAnalyzeRefreshBusy(true, 'new quiet refresh owns busy state');
  eq(analysisLiveStatus(), 'Refreshing owner/other…', 'new quiet refresh announces its own progress');

  settle(pending[0]);
  await flush();
  assertAnalyzeRefreshBusy(true, 'stale quiet response does not clear the newer busy indicator');
  eq(analysisLiveStatus(), 'Refreshing owner/other…', 'stale quiet response keeps the newer live status');
  ok(/owner\/other/.test(overview.innerHTML) && !/owner\/model/.test(overview.innerHTML), 'stale quiet response does not redraw the old repository');

  settle(pending[2], { ...defaultAnalyze(pending[2].rawPath), type_description: 'owner-other-refreshed' });
  await flush();
  match(overview.innerHTML, /owner-other-refreshed/, 'new quiet refresh renders its refreshed result');
  assertAnalyzeRefreshBusy(false, 'new quiet refresh clears busy state on settle');
  eq(analysisLiveStatus(), 'Analysis updated for owner/other.', 'new quiet refresh announces its completion');
}

async function testQuietRefreshFallbacksAndErrorStates() {
  const startRendered = async () => {
    resetTest();
    await ui.openRepositoryInDetails('owner/model', 'model', 'main', 'push');
  };

  await startRendered();
  let deferred = deferredAnalyze();
  click('#analyzeBtn');
  await flush();
  assertAnalyzeRefreshBusy(true, 'error case pending');
  eq(analysisLiveStatus(), 'Refreshing owner/model…', 'error case announces progress');
  deferred.settle.reject(new Error('analysis unavailable'));
  await flush();
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Analysis Failed/, 'same-view error renders the failure state after the request');
  ok(!/analysis-card/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'same-view error replaces the old rendered analysis');
  assertAnalyzeRefreshBusy(false, 'same-view error clears busy');
  eq(ui.getCurrentAnalysis(), null, 'same-view error clears the previous analysis');
  eq(analysisLiveStatus(), 'Analysis failed for owner/model.', 'same-view error announces failure once');
  deepEq(analysisLiveAnnouncements(), ['Refreshing owner/model…', 'Analysis failed for owner/model.'], 'error state produces one progress and one failure announcement');

  deferred = deferredAnalyze();
  const retry = ui.openRepositoryInDetails('owner/model', 'model', 'main', 'push');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Analyzing owner\/model/, 'navigation from the error state shows the loading state immediately');
  assertAnalyzeRefreshBusy(false, 'full navigation from error state does not show quiet busy');
  eq(analysisLiveStatus(), '', 'new navigation clears the quiet failure status');
  deferred.settle.resolve();
  await retry;
  await flush();
  ok(/analysis-card/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'navigation from error state renders normally');

  await startRendered();
  deferred = deferredAnalyze();
  click('#analyzeBtn');
  await flush();
  const gated = new Error('gated');
  gated.code = 'gated_repo';
  gated.payload = { repo: 'owner/model', repo_type: 'model', details: 'Access requested', has_token: false, accept_url: 'https://huggingface.co/owner/model' };
  deferred.settle.reject(gated);
  await flush();
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Gated repository/, 'same-view gated response renders the gated card');
  ok(!/analysis-card/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'gated response replaces the previous analysis');
  ok(!/role="alert"/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'gated fallback relies on the single polite status announcement');
  assertAnalyzeRefreshBusy(false, 'gated fallback clears busy');
  eq(ui.getCurrentAnalysis(), null, 'gated fallback clears the stale analysis');
  eq(analysisLiveStatus(), 'Analysis failed: owner/model is gated.', 'gated fallback announces the gated failure');
  deepEq({ ...ui.getSelectionState() }, { repo: 'owner/model', type: 'model', isDataset: false, branch: 'main' }, 'gated fallback keeps the target selection');

  await startRendered();
  deferred = deferredAnalyze();
  click('#analyzeBtn');
  await flush();
  deferred.settle.resolve({ needsSelection: true, repo: 'owner/model', message: 'Choose a namespace' });
  await flush();
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Selection Required/, 'same-view needsSelection renders the selection card');
  assertAnalyzeRefreshBusy(false, 'needsSelection fallback clears busy');
  eq(ui.getCurrentAnalysis(), null, 'needsSelection fallback clears the previous analysis');
  eq(analysisLiveStatus(), 'Selection required for owner/model.', 'needsSelection fallback announces the result');

  await startRendered();
  deferred = deferredAnalyze();
  const replace = ui.openRepositoryInDetails('owner/model', 'model', null, 'replace');
  await flush();
  eq(deferred.path(), '/api/analyze/owner/model?type=model', 'unresolved same-view refresh keeps revision unset');
  assertAnalyzeRefreshBusy(true, 'picker fallback pending keeps rendered details');
  ok(/analysis-card/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'picker fallback pending keeps rendered details mounted');
  deferred.settle.resolve({
    ...defaultAnalyze(deferred.path()),
    refs: [{ name: 'main', type: 'branch' }, { name: 'dev', type: 'branch' }]
  });
  await replace;
  await flush();
  eq(ui.getModal().active, true, 'multi-ref same-view response opens the revision picker');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /Analyzing owner\/model/, 'picker fallback replaces the view with the loading state');
  assertAnalyzeRefreshBusy(false, 'picker fallback clears busy');
  eq(analysisLiveStatus(), '', 'picker fallback hands status to its loading state');
  ok(ui.getCurrentAnalysis()?.refs?.length === 2, 'picker fallback commits the picker analysis');
}

async function testSameViewRefreshPreservesRouteSelection() {
  resetTest();
  ui.state.settings.downloadRoutes = { 'llm/gguf': '/gguf', audio: '/audio' };
  const itemData = {
    files: [{ path: 'model.gguf', size: 10 }],
    selectable_items: [{ id: 'q4', filter_value: 'q4', label: 'Q4', files: ['model.gguf'] }]
  };
  analyzeImpl = rawPath => ({ ...defaultAnalyze(rawPath), ...itemData });
  await ui.openRepositoryInDetails('owner/model', 'model', 'main', 'push');
  const makeTrackedSelect = () => {
    const node = makeNode({ dataset: { optionCount: '2' } });
    let value = '1';
    const assigned = [];
    Object.defineProperty(node, 'value', {
      get() { return value; },
      set(next) { value = String(next); assigned.push(value); }
    });
    return { node, assigned };
  };
  const quant = makeTrackedSelect();
  const files = makeTrackedSelect();
  nodes.set('#quantRouteSelect', quant.node);
  nodes.set('#nonSelectableRoute', files.node);
  try {
    const deferred = deferredAnalyze();
    calls = [];
    click('#analyzeBtn');
    await flush();
    assertAnalyzeRefreshBusy(true, 'route refresh pending');
    deferred.settle.resolve({ ...defaultAnalyze(deferred.path()), ...itemData });
    await flush();
    assertAnalyzeRefreshBusy(false, 'route refresh resolved');
    ok(calls.some(path => path.startsWith('/api/cache/owner/model?')
      && path.includes('destination=selected&routeKey=audio')), 'cache sync uses the user-selected destination route');
    match(nodes.get('#modelsOverviewPanel').innerHTML, /quantRouteSelect/, 'refreshed result renders the destination control');
    deepEq(quant.assigned, ['1'], 'rendered overview select keeps the user-selected route');
    deepEq(files.assigned, ['1'], 'rendered files select keeps the user-selected route');
  } finally {
    nodes.delete('#quantRouteSelect');
    nodes.delete('#nonSelectableRoute');
  }
}

async function testQuietRefreshCacheSyncRace() {
  resetTest();
  const oldFiles = [{ path: 'shared.gguf', size: 100, sha256: 'a'.repeat(64), is_lfs: true }];
  const oldItem = { category: 'quantization', filter_value: 'old-q4', label: 'Old Q4', files: ['shared.gguf'] };
  analyzeImpl = rawPath => ({
    ...defaultAnalyze(rawPath),
    files: oldFiles,
    selectable_items: [oldItem]
  });
  cacheImpl = () => okResponse({
    files: [{ name: 'shared.gguf', size: 100, sha256: 'a'.repeat(64) }]
  });
  await ui.openRepositoryInDetails('owner/model', 'model', 'main', 'push');
  ui.resetLiveReconcile();
  match(nodes.get('#modelsOverviewPanel').innerHTML, /quant-dl-btn-done/, 'initial analysis renders its done cache marker');

  const deferred = deferredAnalyze();
  click('#analyzeBtn');
  await flush();
  const cacheRequests = [];
  let resolveQuietCache = null;
  cacheImpl = rawPath => {
    cacheRequests.push(rawPath);
    if (cacheRequests.length === 1) {
      return new Promise(resolve => { resolveQuietCache = resolve; });
    }
    return okResponse({ files: [{ name: 'shared.gguf', size: 100, sha256: 'a'.repeat(64) }] });
  };
  deferred.settle.resolve({
    ...defaultAnalyze(deferred.path()),
    files: [{ path: 'shared.gguf', size: 100, is_lfs: true }],
    selectable_items: [{ category: 'quantization', filter_value: 'new-q4', label: 'New Q4', files: ['shared.gguf'] }]
  });
  await flush();
  eq(cacheRequests.length, 1, 'quiet refresh starts its own cache lookup');
  ok(typeof resolveQuietCache === 'function', 'quiet refresh cache lookup is pending');
  assertAnalyzeRefreshBusy(true, 'quiet cache lookup pending');

  // A live reconcile for the still-rendered old analysis runs during the
  // quiet refresh's delayed cache lookup and must not claim presenceRequest.
  ui.handleWSMessage({ type: 'init', data: { jobs: [] } });
  await ui.flushLiveReconcile();
  eq(cacheRequests.length, 1, 'old-analysis live reconcile does not supersede the quiet cache lookup');
  assertAnalyzeRefreshBusy(true, 'quiet refresh still pending after old reconcile');

  resolveQuietCache(okResponse({
    files: [{ name: 'shared.gguf', size: 100, sha256: 'a'.repeat(64) }]
  }));
  await flush();
  assertAnalyzeRefreshBusy(false, 'quiet refresh commits after delayed cache response');
  const resultHtml = nodes.get('#modelsOverviewPanel').innerHTML;
  match(resultHtml, /New Q4/, 'quiet refresh renders the new selectable row');
  match(resultHtml, /quant-dl-btn-unverified/, 'quiet refresh renders its own unknown cache status');
  ok(!/quant-dl-btn-done/.test(resultHtml), 'old done snapshot does not survive the quiet commit');

  const cacheCountAfterCommit = cacheRequests.length;
  await ui.flushLiveReconcile();
  eq(cacheRequests.length, cacheCountAfterCommit + 1, 'post-commit reconcile still syncs cache after the quiet token clears');
  match(nodes.get('#modelsOverviewPanel').innerHTML, /quant-dl-btn-unverified/, 'post-commit reconcile keeps the quiet snapshot result');
}

async function testClearAnalysisCancelsQuietRefresh() {
  resetTest();
  await ui.openRepositoryInDetails('owner/model', 'model', 'main', 'push');
  const deferred = deferredAnalyze();
  click('#analyzeBtn');
  await flush();
  assertAnalyzeRefreshBusy(true, 'quiet refresh pending before clear');
  eq(analysisLiveStatus(), 'Refreshing owner/model…', 'quiet refresh announces progress before clear');
  window.clearAnalysis();
  assertAnalyzeRefreshBusy(false, 'clearAnalysis clears quiet busy');
  eq(analysisLiveStatus(), '', 'clearAnalysis clears the analysis live status');
  ok(!/analysis-card/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'clearAnalysis replaces the rendered view');
  deferred.settle.resolve();
  await flush();
  assertAnalyzeRefreshBusy(false, 'stale quiet response after clear stays idle');
  eq(analysisLiveStatus(), '', 'stale quiet response after clear stays silent');
  eq(ui.getCurrentAnalysis(), null, 'stale quiet response after clear does not restore analysis');
  ok(!/analysis-card/.test(nodes.get('#modelsOverviewPanel').innerHTML), 'stale quiet response after clear does not redraw');
}

async function testAnalyzerSwitch() {
  // Runs before any other test, so this is the genuine load-time default:
  // Analyzer 1 checked and owning the group's tab stop; extras hidden,
  // disabled, and unchecked.
  assertAnalyzerSwitchState('1', 'initial load');
  assertAnalyzerExtrasState(false, false, false, 'initial load');

  resetTest();
  await ui.openRepositoryInDetails('owner/model', 'model', 'main', 'push');
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main', 'Analyzer 1 request carries no analyzer parameter');
  ok(!/[?&]analyzer=/.test(lastAnalyzePath()), 'Analyzer 1 never sends an analyzer parameter');
  ok(!/[?&]artifacts=/.test(lastAnalyzePath()), 'Analyzer 1 never sends an artifacts parameter');
  assertAnalyzerExtrasState(false, false, false, 'Analyzer 1 with repository');

  // Selecting Analyzer 2 re-runs the same repo/revision with analyzer=2 and
  // refines the current stop instead of adding a duplicate history entry.
  calls = [];
  clickAnalyzer('2');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main&analyzer=2', 'Analyzer 2 re-runs the current analysis with analyzer=2');
  ok(!/[?&]artifacts=/.test(lastAnalyzePath()), 'Analyzer 2 starts without the extras opt-in');
  deepEq(historyTuples(), [['owner/model', 'model', 'main']], 'Analyzer 2 refines the current stop without duplicating history');
  eq(ui.historyIndex(), 0, 'Analyzer 2 keeps the single stop current');
  assertAnalyzerSwitchState('2', 'after selecting Analyzer 2');
  assertAnalyzerExtrasState(true, true, false, 'after selecting Analyzer 2');

  // Re-selecting the active option must not launch another request.
  calls = [];
  clickAnalyzer('2');
  await flush();
  eq(analyzePaths().length, 0, 're-selecting the active Analyzer 2 issues no new request');
  assertAnalyzerExtrasState(true, true, false, 'after re-selecting Analyzer 2');

  // Checking the opt-in re-runs with artifacts=variant,format and replaces
  // the current stop rather than adding history.
  calls = [];
  clickAnalyzerExtras(true);
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main&analyzer=2&artifacts=variant,format', 'checked extras opts into variant and format rows');
  deepEq(historyTuples(), [['owner/model', 'model', 'main']], 'extras re-run refines the current stop');
  eq(ui.historyIndex(), 0, 'extras re-run keeps the single stop current');
  assertAnalyzerExtrasState(true, true, true, 'after checking extras');

  // Re-applying the active checkbox issues no duplicate request.
  calls = [];
  clickAnalyzerExtras(true);
  await flush();
  eq(analyzePaths().length, 0, 're-applying the checked extras option issues no new request');

  // Unchecking drops artifacts again while keeping Analyzer 2.
  calls = [];
  clickAnalyzerExtras(false);
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main&analyzer=2', 'unchecking extras drops the artifacts parameter');
  deepEq(historyTuples(), [['owner/model', 'model', 'main']], 'unchecking extras keeps one history stop');
  assertAnalyzerExtrasState(true, true, false, 'after unchecking extras');

  calls = [];
  clickAnalyzerExtras(false);
  await flush();
  eq(analyzePaths().length, 0, 're-applying the unchecked extras option issues no new request');

  // Switch to Analyzer 1 with extras checked: no analyzer/artifacts params,
  // and the control stays hidden/disabled while retaining its in-page choice.
  calls = [];
  clickAnalyzerExtras(true);
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main&analyzer=2&artifacts=variant,format', 're-checking extras restores artifacts');
  calls = [];
  clickAnalyzer('1');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main', 'Analyzer 1 drops analyzer and artifacts even when extras is checked');
  ok(!/[?&](analyzer|artifacts)=/.test(lastAnalyzePath()), 'Analyzer 1 sends neither analyzer nor artifacts');
  deepEq(historyTuples(), [['owner/model', 'model', 'main']], 'switching analyzers keeps one history stop');
  assertAnalyzerSwitchState('1', 'switching back to Analyzer 1');
  assertAnalyzerExtrasState(false, false, true, 'Analyzer 1 hides and disables extras');

  // Returning to Analyzer 2 restores the in-page opt-in; unchecking leaves the
  // switch in the state expected by the switch-back assertions below.
  calls = [];
  clickAnalyzer('2');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main&analyzer=2&artifacts=variant,format', 'returning to Analyzer 2 keeps the opt-in');
  assertAnalyzerExtrasState(true, true, true, 'returning to Analyzer 2');
  calls = [];
  clickAnalyzerExtras(false);
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main&analyzer=2', 'unchecking extras before switching keeps Analyzer 2 only');
  assertAnalyzerExtrasState(true, true, false, 'extras cleared before switch');

  // Switching back to Analyzer 1 drops the parameter again.
  calls = [];
  clickAnalyzer('1');
  await flush();
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main', 'Analyzer 1 drops the analyzer parameter');
  ok(!/[?&](analyzer|artifacts)=/.test(lastAnalyzePath()), 'switching back never sends analyzer or artifacts parameters');
  deepEq(historyTuples(), [['owner/model', 'model', 'main']], 'switching back keeps one history stop');
  assertAnalyzerExtrasState(false, false, false, 'after switching back to Analyzer 1');

  // Radio-group keyboard behavior: ArrowRight moves focus and selects.
  lastFocusedAnalyzer = null;
  calls = [];
  pressAnalyzerKey('1', 'ArrowRight');
  await flush();
  eq(lastFocusedAnalyzer, '2', 'ArrowRight moves focus to Analyzer 2');
  assertAnalyzerSwitchState('2', 'after ArrowRight');
  assertAnalyzerExtrasState(true, true, false, 'after ArrowRight');
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main&analyzer=2', 'ArrowRight selects Analyzer 2 and re-runs the analysis');

  // Home and End reach the ends of the group.
  lastFocusedAnalyzer = null;
  calls = [];
  pressAnalyzerKey('2', 'Home');
  await flush();
  eq(lastFocusedAnalyzer, '1', 'Home focuses the first option');
  assertAnalyzerSwitchState('1', 'after Home');
  assertAnalyzerExtrasState(false, false, false, 'after Home');
  eq(lastAnalyzePath(), '/api/analyze/owner/model?type=model&revision=main', 'Home selects Analyzer 1 and drops the parameter');

  lastFocusedAnalyzer = null;
  calls = [];
  pressAnalyzerKey('1', 'End');
  await flush();
  eq(lastFocusedAnalyzer, '2', 'End focuses the last option');
  assertAnalyzerSwitchState('2', 'after End');
  assertAnalyzerExtrasState(true, true, false, 'after End');

  // Leave the shared switch at its default so later exact-URL assertions are
  // unaffected.
  clickAnalyzer('1');
  await flush();
  assertAnalyzerSwitchState('1', 'restored default');
  assertAnalyzerExtrasState(false, false, false, 'restored default');
}

(async () => {
  await testAnalyzerSwitch();
  await testAnalyzeFieldAutoDetectAndRefresh();
  await testDatasetOnlyAutoDetect();
  await testReadmeServerLinks();
  await testReadmeClickDelegation();
  await testReadmePreviewContract();
  await testDualNamespaceSelection();
  await testLineageAndRelatedDownloads();
  await testSameRepoModelDatasetHistory();
  await testHistoryTraversalAndForwardTruncation();
  await testSameRepoRootKeepsRevisionStop();
  await testSameRepoRootLinkKeepsResolvedRevision();
  await testRefreshPendingRevisionPicker();
  await testRevisionPickerDefaultAction();
  await testCancelInitialRevisionPickerWithCloseButton();
  await testCancelInitialRevisionPickerWithEscape();
  await testCancelAnalysisRevisionPickerKeepsRenderedView();
  await testUnrelatedModalSettlesPendingRevisionPicker();
  await testUnrelatedModalKeepsAnalysisRevisionPickerView();
  await testRevisionChangeFromRenderedAnalysis();
  await testRevisionPickerScopedToItsNavigation();
  await testRefreshInFlightNavigation();
  await testDetailHeaderTracksTypedInFlightNavigation();
  await testDetailHeaderSurvivesGenericAnalyzeError();
  await testSearchRowDatasetHeaderDuringLoading();
  await testUntypedNavigationHidesHubLinkUntilResolved();
  await testHeaderResyncDuringInFlightNavigation();
  await testSearchRowAndDetailHeader();
  await testDetailHeaderEndpointFromHealth();
  await testDetailHeaderEndpointFromSettings();
  await testSettingsEndpointAuthoritativeOverLateHealth();
  await testNavigationPreservesCommunityPanel();
  await testSameViewRefreshKeepsRenderedDetails();
  await testSameViewRefreshGuardsDuplicateTriggers();
  await testDifferentViewNavigationSupersedesQuietRefresh();
  await testQuietRefreshFallbacksAndErrorStates();
  await testSameViewRefreshPreservesRouteSelection();
  await testQuietRefreshCacheSyncRace();
  await testClearAnalysisCancelsQuietRefresh();
  console.log(`PASS: ${assertions} navigation/history/readme assertions against real app.js`);
})().catch(error => {
  console.error('navigation-ui FAILED:', error && error.message ? error.message : error);
  if (error && error.stack) console.error(error.stack);
  process.exitCode = 1;
});
