// Run through TestDownloadUIDestination: real app.js + real server handlers.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const fixture = JSON.parse(process.env.HFDESK_UI_FIXTURE);
const nodes = new Map();
const calls = [];
const messages = [];
// Queued /api/search responses: a test can control what a search returns (and
// change the endpoint before the async completion runs) without a real Hub.
const searchResponses = [];
let settingsEndpoint = '';
let lowDestination = false;
let sequence = 0;
const window = {};
// The template oracle. makeNode used to auto-vivify a memoized stub child for
// ANY selector, so a job-card assertion passed even when the real template no
// longer contained the node it claimed to check (or updateJobCard's selector
// drifted). Once markup is assigned through innerHTML — the real template a
// browser would parse — a queried selector must match an element parsed from
// that markup; otherwise querySelector throws instead of returning a stub.
// Nodes without assigned markup keep the memoizing stub behavior: there is no
// real template to discriminate against.
const VOID_TAGS = new Set(['area', 'base', 'br', 'col', 'embed', 'hr', 'img',
  'input', 'link', 'meta', 'param', 'source', 'track', 'wbr']);

// parseMarkup turns assigned markup into element records with their class and
// attribute sets plus a parent link, mirroring what a browser would parse.
function parseMarkup(markup) {
  const elements = [];
  const stack = [];
  const tagRe = /<(\/?)([a-zA-Z][\w-]*)((?:"[^"]*"|'[^']*'|[^>"'])*)>/g;
  let match;
  while ((match = tagRe.exec(markup)) !== null) {
    const tag = match[2].toLowerCase();
    if (match[1] === '/') {
      if (stack.length) stack.pop();
      continue;
    }
    const element = { tag, classes: new Set(), attrs: new Map(), parent: stack[stack.length - 1] || null };
    const attrRe = /([a-zA-Z_:][-\w:.]*)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+)))?/g;
    let attr;
    while ((attr = attrRe.exec(match[3])) !== null) {
      const name = attr[1].toLowerCase();
      const value = attr[2] !== undefined ? attr[2] : attr[3] !== undefined ? attr[3] : attr[4] !== undefined ? attr[4] : '';
      if (name === 'class') {
        for (const cls of value.split(/\s+/)) if (cls) element.classes.add(cls);
      } else {
        element.attrs.set(name, value);
      }
    }
    elements.push(element);
    if (!/\/\s*$/.test(match[3]) && !VOID_TAGS.has(tag)) stack.push(element);
  }
  return elements;
}

// parseCompound parses tag/.class/#id/[attr](="value") pieces of one compound
// selector. It returns null for anything the oracle cannot evaluate
// (pseudo-classes, unquoted nesting), so the caller fails closed rather than
// silently accepting a selector it never checked.
function parseCompound(token) {
  const parts = /^([a-zA-Z][\w-]*)((?:[.#][\w-]+|\[[^\]]+\])*)$|^((?:[.#][\w-]+|\[[^\]]+\])+)$/.exec(token);
  if (!parts) return null;
  const compound = { tag: parts[1] ? parts[1].toLowerCase() : '', classes: [], attrs: [] };
  const rest = parts[2] !== undefined ? parts[2] : parts[3];
  const pieceRe = /[.#][\w-]+|\[[^\]]+\]/g;
  let piece;
  while ((piece = pieceRe.exec(rest)) !== null) {
    const text = piece[0];
    if (text[0] === '.') { compound.classes.push(text.slice(1)); continue; }
    if (text[0] === '#') { compound.attrs.push(['id', text.slice(1)]); continue; }
    const attr = /^\[([\w-]+)(?:([~|^$*]?=)"?([^"\]]*)"?)?\]$/.exec(text);
    if (!attr) return null;
    compound.attrs.push([attr[1].toLowerCase(), attr[3] === undefined ? null : attr[3]]);
  }
  return compound;
}

function matchesCompound(element, compound) {
  if (compound.tag && element.tag !== compound.tag) return false;
  for (const cls of compound.classes) if (!element.classes.has(cls)) return false;
  for (const [name, value] of compound.attrs) {
    if (!element.attrs.has(name)) return false;
    if (value !== null && element.attrs.get(name) !== value) return false;
  }
  return true;
}

function chainMatches(element, chain) {
  let index = chain.length - 1;
  if (!matchesCompound(element, chain[index].compound)) return false;
  let current = element;
  while (index > 0) {
    index--;
    if (chain[index + 1].combinator === 'child') {
      current = current.parent;
      if (!current || !matchesCompound(current, chain[index].compound)) return false;
      continue;
    }
    let ancestor = current.parent;
    while (ancestor && !matchesCompound(ancestor, chain[index].compound)) ancestor = ancestor.parent;
    if (!ancestor) return false;
    current = ancestor;
  }
  return true;
}

// markupHasSelector reports whether some element of the parsed markup matches
// the selector. Unsupported selector syntax throws: an unverifiable query must
// not pass as if it had been checked.
function markupHasSelector(elements, selector) {
  for (const alternative of selector.split(',')) {
    const tokens = alternative.replace(/\s*>\s*/g, ' > ').trim().split(/\s+/).filter(Boolean);
    const chain = [];
    let pending = ' ';
    for (const token of tokens) {
      if (token === '>') {
        if (!chain.length || pending !== ' ') throw new Error('oracle cannot verify selector ' + JSON.stringify(selector));
        pending = 'child';
        continue;
      }
      const compound = parseCompound(token);
      if (!compound) throw new Error('oracle cannot verify selector ' + JSON.stringify(selector));
      chain.push({ compound, combinator: chain.length === 0 ? null : pending });
      pending = ' ';
    }
    if (!chain.length) throw new Error('oracle cannot verify selector ' + JSON.stringify(selector));
    for (const element of elements) if (chainMatches(element, chain)) return true;
  }
  return false;
}

// makeNode is the observed DOM: a small element stub whose querySelector
// memoizes one child per selector, so real render code (createJobCard /
// updateJobCard) can write fields the assertions then read back. Reads of
// innerHTML keep the historical textContent-derived escaping (escapeHtml
// depends on it) until code assigns innerHTML itself.
function makeNode() {
  const children = new Map();
  let text = '';
  let html = null;
  let parsed = [];
  return {
    get textContent() { return text; },
    set textContent(value) { text = String(value); html = null; parsed = []; },
    get innerHTML() {
      if (html !== null) return html;
      return String(text).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
    },
    set innerHTML(value) { html = String(value); parsed = parseMarkup(html); children.clear(); },
    className: '',
    title: '',
    style: { display: '' },
    dataset: {},
    classList: {
      add() {},
      remove() {},
      contains() { return false; },
      toggle() {},
    },
    onclick: null,
    appendChild(child) { return child; },
    removeChild(child) { return child; },
    remove() {},
    addEventListener() {},
    querySelector(selector) {
      if (html !== null && !markupHasSelector(parsed, selector)) {
        throw new Error(
          'selector ' + JSON.stringify(selector) + ' matches no element in this node\'s markup; ' +
          'the queried element must pre-exist in the real template, not only in the memoizing stub');
      }
      if (!children.has(selector)) children.set(selector, makeNode());
      return children.get(selector);
    },
    querySelectorAll() { return []; },
  };
}
const context = {
  window,
  confirm: () => true,
  document: {
    readyState: 'loading', addEventListener() {},
    createElement() { return makeNode(); },
    getElementById: id => nodes.get('#' + id) || null,
    querySelector: selector => nodes.get(selector) || null,
    querySelectorAll: () => []
  },
  localStorage: { getItem() { return null; }, setItem() {} },
  URLSearchParams,
  // A constructor stub: init() opens a socket, and the harness has no server.
  WebSocket: function(url) { this.url = String(url); },
  CSS: { escape: s => s },
  fetch: async (path, options) => {
    // The /api/settings mock records request bodies for assertions and echoes
    // the saved endpoint on later GETs; the rest of the test configuration is
    // not persisted, and the server's scheduler/destination fixtures are not
    // changed.
    if (path === '/api/settings') {
      const body = options?.body ? JSON.parse(options.body) : null;
      calls.push({ path, body });
      // Echo the saved endpoint on the next GET like the real handler does.
      if (body && Object.prototype.hasOwnProperty.call(body, 'endpoint')) settingsEndpoint = body.endpoint;
      return { ok: true, json: async () => ({downloadRoutes: fixture.routes || {}, proxyRevision: 'test:0', endpoint: settingsEndpoint}) };
    }
    if (path.startsWith('/api/search?') && searchResponses.length) {
      calls.push({ path });
      return { ok: true, json: async () => searchResponses.shift() };
    }
    const response = await fetch(fixture.url + path, options);
    const data = await response.json();
    calls.push({ path, body: options?.body ? JSON.parse(options.body) : null, data });
    // Destination is resolved by the real handler. Only available capacity is
    // injected: cache and destination intentionally have opposite free space.
    if (path === '/api/diskfree' && options?.method === 'POST') {
      data.free = (lowDestination ? 1 : 1024) * 1024 * 1024;
    } else if (path.startsWith('/api/diskfree?') || (path === '/api/diskfree' && !options)) {
      data.free = (lowDestination ? 1024 : 1) * 1024 * 1024;
    }
    return { ok: response.ok, json: async () => data };
  }
};
let source = fs.readFileSync('../assets/static/js/app.js', 'utf8');
source = source.replace('  // Start\n', `
  // init() selects a page through navigateTo; keep the real navigation while
  // recording that choice, so the startup search count stays observable.
  const realNavigateTo = navigateTo;
  window.test = {
    state, getConfiguredRouteOptions, routeKeyForAnalysis, renderRouteSelect,
    routeSelectValue, renderSelectableItems, renderFilesTab,
    resetFileTree, fileTreeToggleFile, startDownload,
    searchPipelineTags, renderModelsResultList, loadModelsSearch,
    loadSettings, saveSettings, resetSettings, init,
    setAnalysis(value) { currentAnalysis = value; },
    setAdvancedOptions(value) { advancedOptions = value; },
    createJobCard, updateJobCard
  };
  showToast = (message, type) => window.messages.push({message, type});
  navigateTo = (page) => {
    window.navigatedTo = page;
    if (page === 'models') realNavigateTo(page);
  };
  // Start\n`);
window.messages = messages;
vm.runInNewContext(source, context);
const ui = window.test;
ui.state.settings = { downloadRoutes: fixture.routes || {} };
nodes.set('#modalBackdrop', { classList: { remove() {} } });

function select(id, analysis) {
  nodes.delete('#quantRouteSelect');
  nodes.delete('#nonSelectableRoute');
  nodes.delete('#dlModalRoute');
  ui.setAnalysis(analysis);
  const html = ui.renderRouteSelect(id);
  assert(!/llm\/|value="audio"/.test(html), 'raw keys must not appear in markup');
  const chosen = html.match(/value="(-?\d+)" selected/);
  nodes.set('#' + id, { value: chosen[1], dataset: { optionCount: String(ui.getConfiguredRouteOptions().length) } });
  return ui.routeSelectValue(id);
}

async function run(entry, type, { dataset = false, manual = '', low = false, choice } = {}) {
  const repo = 'fixture/case' + (++sequence);
  const analysis = { repo, type, branch: 'custom', is_dataset: dataset, files: [{ path: 'model.bin', size: 123 }] };
  const id = entry === 'quant' ? 'quantRouteSelect' : entry === 'modal' ? 'dlModalRoute' : 'nonSelectableRoute';
  let key = select(id, analysis);
  if (choice !== undefined) {
    nodes.get('#' + id).value = String(ui.getConfiguredRouteOptions().findIndex(o => o.key === choice));
    key = ui.routeSelectValue(id);
  }
  nodes.set('#dlModalLocalDir', { value: manual });
  const semantic = dataset ? '' : type === 'gguf' ? 'llm/gguf'
    : ['transformers', 'gptq', 'awq'].includes(type) ? 'llm/safetensors' : 'audio';
  assert.equal(ui.routeKeyForAnalysis(analysis), semantic);
  const expectedKey = choice !== undefined ? choice
    : semantic && (fixture.routes?.[semantic] || fixture.routes?.llm && semantic.startsWith('llm/')) ? semantic : '';
  assert.equal(key, expectedKey);
  const expectedPath = manual || (expectedKey && (fixture.routes[expectedKey] || fixture.routes.llm)) || fixture.local || fixture.cache;
  calls.length = 0;
  messages.length = 0;
  lowDestination = low;
  if (entry === 'quant') await window.downloadQuant(repo, 'weights', dataset, 'Weights', 'fixture/parent', repo);
  if (entry === 'file') {
    // The Files tree start surface checks files through selection state, then
    // posts the strict request with the same Save to pick and disk guard the
    // other entries exercise.
    ui.resetFileTree(analysis);
    ui.fileTreeToggleFile('model.bin');
    await window.downloadSelectedFiles();
  }
  if (entry === 'all') await window.startWizardDownload(repo, dataset);
  if (entry === 'modal') await window.confirmDirectDownload(repo, dataset, 'custom');
  if (entry === 'form') {
    const prefix = dataset ? 'dataset' : 'model';
    for (const [name, value] of Object.entries({ Repo: repo, Revision: 'custom', Filter: '', Exclude: '', LocalDir: manual })) {
      nodes.set('#' + prefix + name, { value });
    }
    await ui.startDownload(dataset ? 'dataset' : 'model');
  }
  const preview = calls.find(c => c.path === '/api/diskfree');
  assert(preview, `${entry}/${type}: disk preview missing`);
  assert(preview.body, `${entry}/${type}: default GET checks the wrong disk`);
  const appPath = entry === 'form' ? manual || fixture.local || fixture.cache : expectedPath;
  const physicalPath = appPath === fixture.cache ? fixture.cache + '/hub' : appPath;
  assert.equal(preview.data.path, physicalPath);
  assert.equal(preview.body.routeKey || '', entry === 'form' ? '' : expectedKey);
  const download = calls.find(c => c.path === '/api/download');
  if (low) {
    assert(!download, `${entry}/${type}: destination full, cache free must block`);
    assert(messages.some(m => m.type === 'error'));
  } else {
    assert(download, `${entry}/${type}: destination free, cache full must allow: ${JSON.stringify(messages)}`);
    assert.deepEqual(download.body, preview.body, 'guard and creation must use the identical request');
    assert.equal(download.data.outputDir, appPath, 'CreateJob retains the app/friendly root');
    assert.equal(download.data.hubDir || download.data.outputDir, preview.data.path, 'Physical job destination must match disk preview');
    if (entry === 'quant') assert.equal(download.body.localRepo, 'fixture/parent');
    if (entry === 'file') assert.equal(download.body.strictFiles, true, 'the tree start surface posts a strict selection');
  }
}

(async () => {
  for (const type of ['gguf', 'transformers', 'gptq', 'awq']) {
    for (const low of [false, true]) await run('quant', type, { low });
  }
  for (const entry of ['file', 'all', 'modal', 'form']) {
    for (const low of [false, true]) await run(entry, 'audio', { low });
  }
  for (const entry of ['quant', 'file', 'all', 'modal', 'form']) {
    await run(entry, 'gguf', { dataset: true });
  }
  for (const entry of ['modal', 'form']) {
    for (const low of [false, true]) await run(entry, 'gguf', { manual: fixture.manual, low });
  }
  await run('quant', 'gguf', { choice: '' });
  if (fixture.routes?.audio) await run('quant', 'gguf', { choice: 'audio' });
  // The Files tree selects repository-relative paths exactly: a root-level
  // entry is encoded as "./name" so a same-named nested alias is not selected,
  // while a nested entry keeps its canonical relative path. The request is a
  // strict selection and the displayed names stay unencoded.
  const filesPanel = {
    innerHTML: '',
    dataset: {},
    addEventListener() {},
    setAttribute() {},
    removeAttribute() {},
    querySelector: () => null,
    querySelectorAll: () => []
  };
  nodes.set('#modelsFilesPanel', filesPanel);
  const rootAnalysis = { repo: 'fixture/filelist', type: 'audio', branch: 'main', files: [{ path: 'model.bin', size: 123 }] };
  ui.setAnalysis(rootAnalysis);
  ui.renderFilesTab(rootAnalysis);
  assert(filesPanel.innerHTML.includes('>model.bin<'), 'root file-list display name must stay unencoded');
  ui.fileTreeToggleFile('model.bin');
  calls.length = 0;
  messages.length = 0;
  await window.downloadSelectedFiles();
  let fileDownload = calls.find(c => c.path === '/api/download');
  assert(fileDownload, 'root file-list request missing');
  assert.deepEqual(fileDownload.body.filters, ['./model.bin']);
  assert.equal(fileDownload.body.strictFiles, true, 'root file list posts a strict selection');
  assert(!('exactMatch' in fileDownload.body), 'a strict request does not send exactMatch');
  assert(!fileDownload.body.filters.includes('model.bin'), 'root file list must not send the legacy basename selector');
  assert(messages.some(m => m.message === 'Queued: 1 file'), 'root file-list toast reports the strict selection');
  calls.length = 0;
  messages.length = 0;
  const nestedAnalysis = { repo: 'fixture/filelist', type: 'audio', branch: 'main', files: [{ path: 'nested/model.bin', size: 42 }] };
  ui.setAnalysis(nestedAnalysis);
  ui.resetFileTree(nestedAnalysis);
  ui.fileTreeToggleFile('nested/model.bin');
  await window.downloadSelectedFiles();
  fileDownload = calls.find(c => c.path === '/api/download');
  assert(fileDownload, 'nested file-list request missing');
  assert.deepEqual(fileDownload.body.filters, ['nested/model.bin']);
  assert.equal(fileDownload.body.strictFiles, true, 'nested file list posts a strict selection');
  assert(messages.some(m => m.message === 'Queued: 1 file'), 'nested file-list toast keeps the selection count');
  // D4 start-flow plaque: with custom filters, Start queues the download
  // first (non-blocking) and then dry-runs the identical request; the
  // filters_unmatched notice of that fresh plan surfaces as a warning
  // toast naming exactly the unmatched pattern.
  calls.length = 0;
  messages.length = 0;
  const plaqueAnalysis = { repo: 'owner/plaque', type: 'gguf', branch: 'main' };
  ui.setAnalysis(plaqueAnalysis);
  select('nonSelectableRoute', plaqueAnalysis);
  nodes.set('#dlModalLocalDir', { value: '' });
  ui.setAdvancedOptions({ filter: '.safetensors,q4', exclude: '', shardRanges: '' });
  await window.startWizardDownload('owner/plaque', false);
  assert(calls.find(c => c.path === '/api/download'), 'start flow must queue the download (non-blocking)');
  const plaquePlan = calls.find(c => c.path === '/api/plan');
  assert(plaquePlan && plaquePlan.body.dryRun === true, 'start flow must dry-run the same request for the plaque');
  assert.equal(plaquePlan.body.filters.join(','), '.safetensors,q4', 'plaque plan must use the started filters');
  assert(messages.some(m => m.type === 'warning' && m.message === 'filter "q4" matched nothing'),
    'unmatched filter must surface as a warning toast: ' + JSON.stringify(messages));
  ui.setAdvancedOptions({ filter: '', exclude: '', shardRanges: '' });

  // D4 job-card warnings: the card's single warnings block renders what
  // the job's own plan reported through job.warnings (strings) and hides
  // it when the plan reported none.
  const warnedJob = {
    id: 'warn-1', repo: 'owner/plaque', revision: 'main', status: 'running',
    progress: { totalFiles: 1, completedFiles: 0, totalBytes: 10, downloadedBytes: 5 },
    warnings: ['filter "q4" matched nothing']
  };
  const card = ui.createJobCard(warnedJob);
  assert(card.innerHTML.includes('data-role="warnings"'),
    'the real job-card template must pre-contain the data-role="warnings" node');
  ui.updateJobCard(card, warnedJob);
  const warnBlock = card.querySelector('[data-role="warnings"]');
  assert(warnBlock.innerHTML.includes('filter "q4" matched nothing'),
    'job card must render the unmatched-filter warning: ' + warnBlock.innerHTML);
  assert.notEqual(warnBlock.style.display, 'none', 'job warnings block must be visible');
  ui.updateJobCard(card, { ...warnedJob, warnings: undefined });
  assert.equal(warnBlock.style.display, 'none', 'job warnings block must hide when the plan reported none');
  // Dataset renderers must not offer inert controls, even with routes configured.
  ui.setAnalysis({ repo: 'fixture/data', type: 'gguf', is_dataset: true });
  assert(!ui.renderSelectableItems([{label: 'Data', id: 'data'}], 'items').includes('quantRouteSelect'));
  const datasetAnalysis = { repo: 'fixture/data', type: 'gguf', is_dataset: true, files: [{ path: 'data.bin', size: 7 }] };
  ui.setAnalysis(datasetAnalysis);
  ui.renderFilesTab(datasetAnalysis);
  assert(!filesPanel.innerHTML.includes('nonSelectableRoute'), 'a dataset tree must not offer a destination picker');
  // D5b config presets: the Dataset Configs category renders above Dataset
  // Splits, exactly one Recommended badge sits on the config row, and
  // downloading that row posts its folder filter with exactMatch.
  const configPresetAnalysis = { repo: 'fixture/configs', type: 'gguf', branch: 'main', is_dataset: true, files: [{ path: 'cc100/train/part.parquet', size: 10 }] };
  ui.setAnalysis(configPresetAnalysis);
  const configPresetHtml = ui.renderSelectableItems([
    { id: 'cc100/', label: 'cc100 (train+test)', category: 'config', filter_value: 'cc100/',
      recommended: true, size_human: '4.1 GB', files: ['cc100/train/part.parquet'] },
    { id: 'wiki/', label: 'wiki (validation)', category: 'config', filter_value: 'wiki/', size_human: '300 B' },
    { id: 'train', label: 'Train', category: 'split', filter_value: 'train', size_human: '3.0 GB' },
    { id: 'test', label: 'Test', category: 'split', filter_value: 'test', size_human: '1.1 GB' }
  ], 'configPresetItems');
  const configCatPos = configPresetHtml.indexOf('Dataset Configs');
  const splitCatPos = configPresetHtml.indexOf('Dataset Splits');
  assert(configCatPos !== -1 && splitCatPos !== -1, 'both dataset categories must render: ' + configPresetHtml);
  assert(configCatPos < splitCatPos, 'Dataset Configs must render above Dataset Splits');
  const recBadges = configPresetHtml.match(/★ rec/g) || [];
  assert.equal(recBadges.length, 1, 'exactly one Recommended badge must render');
  assert(configPresetHtml.slice(configCatPos, splitCatPos).includes('★ rec'),
    'the Recommended badge must sit on the config preset, not a split');
  const configRow = /data-fv="cc100\/"[\s\S]*?data-download="([^"]+)"/.exec(configPresetHtml);
  assert(configRow, 'the config preset row must carry a download payload');
  calls.length = 0;
  messages.length = 0;
  await window.downloadQuantFromButton({ dataset: { download: configRow[1] }, closest: () => null });
  const configDownload = calls.find(c => c.path === '/api/download');
  assert(configDownload, 'config preset download request missing');
  const configPreview = calls.find(c => c.path === '/api/diskfree');
  assert(configPreview && configPreview.body, 'config preset must check the disk first');
  assert.deepEqual(configDownload.body, configPreview.body, 'guard and creation must use the identical config request');
  assert.deepEqual(configDownload.body.filters, ['cc100/'], 'config row must send its folder filter');
  assert.equal(configDownload.body.exactMatch, true, 'the config folder filter is exact');
  assert.equal(configDownload.body.dataset, true, 'the config preset stays a dataset request');
  // Family-exact selection: a rare-format family row (OpenVINO here) routes
  // through the exact-artifact request path, so its request carries exactly
  // item.files, while the pre-existing files-less format row keeps its legacy
  // token request byte-identical.
  const familyAnalysis = { repo: 'fixture/family', type: 'transformers', branch: 'main',
    files: [{ path: 'model.xml', size: 10 }, { path: 'model.bin', size: 20 }] };
  ui.setAnalysis(familyAnalysis);
  const familyHtml = ui.renderSelectableItems([
    { id: 'safetensors', label: 'SafeTensors', category: 'format', filter_value: 'safetensors',
      recommended: true, size_human: '1.0 B' },
    { id: 'openvino', label: 'OpenVINO', category: 'format', filter_value: '.xml',
      size_human: '30 B', files: ['model.xml', 'model.bin'] }
  ], 'familyItems');
  const safeRow = /data-fv="safetensors"[\s\S]*?data-download="([^"]+)"/.exec(familyHtml);
  const familyRow = /data-fv="\.xml"[\s\S]*?data-download="([^"]+)"/.exec(familyHtml);
  assert(safeRow && familyRow, 'both format rows must carry download payloads: ' + familyHtml);
  calls.length = 0;
  messages.length = 0;
  await window.downloadQuantFromButton({ dataset: { download: safeRow[1] }, closest: () => null });
  const safeDownload = calls.find(c => c.path === '/api/download');
  assert(safeDownload, 'safetensors row download request missing');
  assert.deepEqual(safeDownload.body,
    { repo: 'fixture/family', revision: 'main', dataset: false, filters: ['safetensors'], exactMatch: true },
    'files-less format row request must stay byte-identical to the legacy token body');
  calls.length = 0;
  messages.length = 0;
  await window.downloadQuantFromButton({ dataset: { download: familyRow[1] }, closest: () => null });
  const familyDownload = calls.find(c => c.path === '/api/download');
  assert(familyDownload, 'family row download request missing');
  assert.deepEqual(familyDownload.body.filters, ['./model.xml', './model.bin'],
    'family row must send exactly item.files through the exact-artifact path');
  assert.equal(familyDownload.body.exactMatch, true, 'family row selection must be exact');
  assert(!familyDownload.body.strictFiles, 'the exact-artifact path does not escalate to strictFiles');
  // Best-set component rows: a ready component carries its chosen weight set
  // as item.files, so its request routes through the exact-artifact path with
  // exactly those members, while a weightless component row keeps its legacy
  // folder-filter request byte-identical and its plain token status key.
  const componentAnalysis = { repo: 'fixture/pipeline', type: 'diffusers', branch: 'main',
    files: [{ path: 'unet/diffusion_pytorch_model.fp16.safetensors', size: 10 }] };
  ui.setAnalysis(componentAnalysis);
  const componentHtml = ui.renderSelectableItems([
    { id: 'unet', label: 'Unet (fp16)', category: 'component', filter_value: 'unet',
      recommended: true, size_human: '10 B', files: ['unet/diffusion_pytorch_model.fp16.safetensors'] },
    { id: 'tokenizer', label: 'tokenizer', category: 'component', filter_value: 'tokenizer',
      size_human: '20 B' }
  ], 'componentItems');
  const readyRow = /data-fv="unet"[\s\S]*?data-status-key="([^"]+)"[\s\S]*?data-download="([^"]+)"/.exec(componentHtml);
  const thinRow = /data-fv="tokenizer"[\s\S]*?data-status-key="([^"]+)"[\s\S]*?data-download="([^"]+)"/.exec(componentHtml);
  assert(readyRow && thinRow, 'both component rows must carry download payloads: ' + componentHtml);
  assert.equal(decodeURIComponent(readyRow[1]).startsWith('artifact:'), true,
    'a ready component row is status-keyed by its chosen files');
  assert.equal(thinRow[1], 'tokenizer', 'a weightless component row keeps its plain token status key');
  calls.length = 0;
  messages.length = 0;
  await window.downloadQuantFromButton({ dataset: { download: readyRow[2] }, closest: () => null });
  const readyDownload = calls.find(c => c.path === '/api/download');
  assert(readyDownload, 'ready component download request missing');
  assert.deepEqual(readyDownload.body,
    { repo: 'fixture/pipeline', revision: 'main', dataset: false,
      filters: ['unet/diffusion_pytorch_model.fp16.safetensors'], exactMatch: true },
    'a ready component row must send exactly item.files through the exact-artifact path');
  calls.length = 0;
  messages.length = 0;
  await window.downloadQuantFromButton({ dataset: { download: thinRow[2] }, closest: () => null });
  const thinDownload = calls.find(c => c.path === '/api/download');
  assert(thinDownload, 'weightless component download request missing');
  assert.deepEqual(thinDownload.body,
    { repo: 'fixture/pipeline', revision: 'main', dataset: false,
      filters: ['tokenizer'], exactMatch: true },
    'a weightless component row request must stay byte-identical to the legacy folder-filter body');
  // No configured destinations leave both analysis surfaces without a picker.
  if (!Object.keys(fixture.routes || {}).length) {
    const noRouteAnalysis = { repo: 'fixture/model', type: 'gguf', files: [{ path: 'model.bin', size: 7 }] };
    ui.setAnalysis(noRouteAnalysis);
    assert(!ui.renderSelectableItems([{label: 'Model', id: 'model'}], 'items').includes('quantRouteSelect'));
    ui.renderFilesTab(noRouteAnalysis);
    assert(!filesPanel.innerHTML.includes('nonSelectableRoute'), 'no configured destinations leave the tree without a picker');
  } else {
    const routedAnalysis = { repo: 'fixture/model', type: 'gguf', files: [{ path: 'model.bin', size: 7 }] };
    ui.setAnalysis(routedAnalysis);
    ui.renderFilesTab(routedAnalysis);
    assert(filesPanel.innerHTML.includes('nonSelectableRoute'), 'configured destinations keep the tree Save to picker');
  }
  // A changed configuration must not reinterpret a previously selected index.
  const oldRoutes = ui.state.settings.downloadRoutes;
  ui.state.settings.downloadRoutes = {audio: '/audio'};
  select('quantRouteSelect', {type: 'audio'});
  ui.state.settings.downloadRoutes = {diffusion: '/diffusion'};
  assert.equal(ui.routeSelectValue('quantRouteSelect'), '');
  ui.state.settings.downloadRoutes = oldRoutes;
  // Embedding specialization and unrelated mappings stay intact.
  assert.equal(ui.routeKeyForAnalysis({type: 'transformers', transformers: {task: 'feature-extraction'}}), 'embedding');
  assert.equal(ui.routeKeyForAnalysis({type: 'diffusers'}), 'diffusion');
  assert.equal(ui.routeKeyForAnalysis({type: 'unknown'}), '');
  // Search reports the task even when analysis only identifies a weight format.
  nodes.set('#modelsResultList', makeNode());
  ui.renderModelsResultList([
    {id: 'fixture/asr', pipelineTag: 'automatic-speech-recognition'},
    {id: 'fixture/tts', pipelineTag: 'text-to-speech'},
    {id: 'fixture/cls', pipelineTag: 'audio-classification'},
    {id: 'fixture/emb', pipelineTag: 'feature-extraction'},
    {id: 'fixture/sim', pipelineTag: 'sentence-similarity'},
    {id: 'fixture/t2i', pipelineTag: 'text-to-image'},
    {id: 'fixture/llm', pipelineTag: 'text-generation'},
    {id: 'fixture/plain'}
  ], '', false);
  ui.renderModelsResultList([{id: 'fixture/data', pipelineTag: 'text-classification'}], '', true);
  assert(!ui.searchPipelineTags.has('fixture/data'), 'dataset results must not feed the route hint');
  for (const [repo, type, want] of [
    ['fixture/asr', 'transformers', 'audio'],
    ['fixture/tts', 'transformers', 'audio'],
    ['fixture/cls', 'generic', 'audio'],
    ['fixture/emb', 'generic', 'embedding'],
    ['fixture/sim', 'generic', 'embedding'],
    ['fixture/t2i', 'generic', 'diffusion'],
    ['fixture/llm', 'transformers', 'llm/safetensors'],
    ['fixture/plain', 'transformers', 'llm/safetensors'],
    ['fixture/plain', 'unknown', '']
  ]) {
    assert.equal(ui.routeKeyForAnalysis({repo, type}), want,
      `${repo}/${type} must prefill ${want || 'the default'}`);
  }
  // The remembered pipeline tag is consulted before the transformers task
  // mapping: an audio tag wins over feature-extraction, while a tag that adds
  // no routing signal leaves the task mapping in charge.
  ui.renderModelsResultList([{id: 'fixture/prec', pipelineTag: 'text-to-speech'}], '', false);
  assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/prec', type: 'transformers', transformers: {task: 'feature-extraction'}}), 'audio',
    'an audio pipeline tag must win over the feature-extraction task mapping');
  ui.renderModelsResultList([{id: 'fixture/prec', pipelineTag: 'text-generation'}], '', false);
  assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/prec', type: 'transformers', transformers: {task: 'feature-extraction'}}), 'embedding',
    'a non-routing pipeline tag must leave the feature-extraction task mapping in charge');
  // A later result for the same repository without a tag is authoritative and
  // drops the stale hint; repositories absent from that list keep theirs for
  // history navigation.
  ui.renderModelsResultList([{id: 'fixture/stale', pipelineTag: 'text-to-speech'}], '', false);
  assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/stale', type: 'transformers'}), 'audio');
  ui.renderModelsResultList([{id: 'fixture/stale'}], '', false);
  assert(!ui.searchPipelineTags.has('fixture/stale'), 'a tagless later result must drop the stale hint');
  assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/stale', type: 'transformers'}), 'llm/safetensors',
    'a dropped hint must fall back to the structural route');
  assert(ui.searchPipelineTags.has('fixture/asr'), 'a repository absent from the later list keeps its hint');
  // The analyzed Hub task is authoritative for routing: it wins over the
  // remembered search hint and over the weight-format default, while
  // pipelineRouteKey remains the single tag-to-route mapping owner.
  ui.renderModelsResultList([{id: 'fixture/gguf-hint', pipelineTag: 'text-to-image'}], '', false);
  assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/gguf-hint', type: 'gguf', gguf: {hub_task: 'feature-extraction'}}), 'embedding',
    'the analyzed Hub task must win over the search hint');
  assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/gguf-hint', type: 'gguf'}), 'diffusion',
    'without an analyzed Hub task the search hint remains the secondary source');
  assert.equal(ui.routeKeyForAnalysis({repo: 'Qwen/Qwen3-Embedding-4B-GGUF', type: 'gguf', gguf: {hub_task: 'feature-extraction'}}), 'embedding',
    'a GGUF embedding repo with no pipeline_tag must route to embedding');
  assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/gguf-plain', type: 'gguf', gguf: {}}), 'llm/gguf',
    'the weight-format default still applies without a Hub task');
  assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/gguf-audio', type: 'gguf', gguf: {hub_task: 'text-to-speech'}}), 'audio',
    'the analyzed Hub task still maps through pipelineRouteKey');
  // A present but unmapped analyzed Hub task is authoritative: it suppresses
  // the remembered search hint instead of falling back to it, so routing stays
  // deterministic once analysis has spoken.
  ui.renderModelsResultList([{id: 'fixture/gguf-unmapped', pipelineTag: 'feature-extraction'}], '', false);
  assert.equal(ui.searchPipelineTags.get('fixture/gguf-unmapped'), 'feature-extraction',
    'the remembered hint must exist for the suppression case to discriminate');
  assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/gguf-unmapped', type: 'gguf', gguf: {hub_task: 'text-generation'}}), 'llm/gguf',
    'an unmapped analyzed Hub task must suppress the remembered hint');
  for (const type of ['gguf', 'gptq', 'awq']) {
    for (const [repo, want] of [
      ['fixture/asr', 'audio'], ['fixture/tts', 'audio'],
      ['fixture/emb', 'embedding'], ['fixture/sim', 'embedding'],
      ['fixture/t2i', 'diffusion']
    ]) {
      assert.equal(ui.routeKeyForAnalysis({repo, type}), want, `${repo}/${type}`);
    }
    const fallback = type === 'gguf' ? 'llm/gguf' : 'llm/safetensors';
    assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/llm', type}), fallback);
    assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/plain', type}), fallback);
  }
  assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/asr', type: 'gguf', is_dataset: true}), '');
  assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/t2i', type: 'audio'}), 'audio');
  assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/asr', type: 'diffusers'}), 'diffusion',
    'Diffusers keeps its established route over a pipeline hint');
  assert.equal(ui.routeKeyForAnalysis({repo: 'fixture/asr', type: 'audio'}), 'audio');
  if (fixture.routes?.audio) {
    assert.equal(select('quantRouteSelect', {repo: 'fixture/asr', type: 'transformers'}), 'audio',
      'a speech model opened from search must select the configured Audio destination');
  }
  ui.state.settings.downloadRoutes = {llm: '/llm', audio: '/audio', embedding: '/emb', diffusion: '/diff'};
  for (const id of ['quantRouteSelect', 'nonSelectableRoute', 'dlModalRoute']) {
    assert.equal(select(id, {repo: 'fixture/asr', type: 'gguf'}), 'audio');
    assert.equal(select(id, {repo: 'fixture/sim', type: 'gguf'}), 'embedding');
    assert.equal(select(id, {repo: 'fixture/t2i', type: 'gguf'}), 'diffusion');
  }
  ui.state.settings.downloadRoutes = {llm: '/llm'};
  assert.equal(select('quantRouteSelect', {repo: 'fixture/asr', type: 'gguf'}), '',
    'an unconfigured Audio folder must leave the server default selected');
  ui.state.settings.downloadRoutes = oldRoutes;
  // Cold start: the initial search can start before settings or health have
  // resolved the endpoint. Learning it while the request is in flight is not an
  // endpoint change, so the completion still renders and records its hints.
  const coldList = makeNode();
  coldList.innerHTML = 'sentinel';
  nodes.set('#modelsResultList', coldList);
  ui.searchPipelineTags.clear();
  delete ui.state.settings.endpoint;
  ui.state.serverEndpoint = '';
  searchResponses.push({results: [{id: 'fixture/cold', pipelineTag: 'text-to-speech'}]});
  const coldSearch = ui.loadModelsSearch();
  ui.state.settings.endpoint = 'https://huggingface.co';
  await coldSearch;
  assert.notEqual(coldList.innerHTML, 'sentinel', 'a cold-start search must render once the endpoint resolves');
  assert(ui.searchPipelineTags.has('fixture/cold'), 'a cold-start search must record its hints');
  delete ui.state.settings.endpoint;
  // A superseded completion must not hide the spinner of a newer in-flight
  // search: only the latest request owns it.
  const spinner = makeNode();
  nodes.set('#modelsSpinner', spinner);
  let resolveOlder;
  let resolveNewer;
  searchResponses.push(new Promise(resolve => { resolveOlder = resolve; }));
  searchResponses.push(new Promise(resolve => { resolveNewer = resolve; }));
  const olderSearch = ui.loadModelsSearch();
  const newerSearch = ui.loadModelsSearch();
  assert.equal(spinner.style.display, '', 'both searches show the spinner');
  resolveOlder({results: []});
  await olderSearch;
  assert.equal(spinner.style.display, '', 'the older completion must not hide the newer spinner');
  resolveNewer({results: []});
  await newerSearch;
  assert.equal(spinner.style.display, 'none', 'the newest completion hides the spinner');
  // A superseded search that fails must not overwrite a newer rendered list.
  const errorList = makeNode();
  nodes.set('#modelsResultList', errorList);
  let rejectStale;
  searchResponses.push(new Promise((_, reject) => { rejectStale = reject; }));
  searchResponses.push({results: [{id: 'fixture/fresh', pipelineTag: 'text-to-speech'}]});
  const failingSearch = ui.loadModelsSearch();
  const freshSearch = ui.loadModelsSearch();
  await freshSearch;
  const freshHTML = errorList.innerHTML;
  assert(freshHTML.includes('fixture/fresh'), 'the newer search renders its list');
  rejectStale(new Error('stale search failed'));
  await failingSearch;
  assert.equal(errorList.innerHTML, freshHTML, 'a superseded search error must not overwrite the newer list');
  // A search completion arriving after the endpoint changed is stale: it must
  // neither render its results nor repopulate the route hints the endpoint
  // change cleared. A completion on the same endpoint keeps both behaviors.
  const searchList = makeNode();
  searchList.innerHTML = 'sentinel';
  nodes.set('#modelsResultList', searchList);
  ui.searchPipelineTags.clear();
  ui.state.settings.endpoint = 'https://hub-a.example';
  searchResponses.push({results: [{id: 'fixture/racing', pipelineTag: 'text-to-speech'}]});
  const racingSearch = ui.loadModelsSearch();
  ui.state.settings.endpoint = 'https://hub-b.example';
  await racingSearch;
  assert.equal(searchList.innerHTML, 'sentinel', 'a stale search completion must not render');
  assert(!ui.searchPipelineTags.has('fixture/racing'), 'a stale search completion must not record hints');
  searchResponses.push({results: [{id: 'fixture/stable', pipelineTag: 'text-to-speech'}]});
  await ui.loadModelsSearch();
  assert(ui.searchPipelineTags.has('fixture/stable'), 'a current search completion still records hints');
  delete ui.state.settings.endpoint;
  // The config-only coarse key must survive a normal save and be cleared by a
  // reset, even though no form field exposes that internal key.
  for (const id of ['hfToken', 'connections', 'maxActive', 'maxSpeed', 'retries', 'verify', 'endpoint',
    'proxyUrl', 'proxyUsername', 'proxyPassword', 'proxyNoProxy', 'proxyNoEnvProxy']) nodes.set('#' + id, makeNode());
  await ui.loadSettings();
  ui.state.settings.downloadRoutes = {llm: '/config-only'};
  await ui.saveSettings();
  assert.equal(calls.filter(c => c.path === '/api/settings' && c.body).at(-1).body.downloadRoutes.llm, '/config-only');
  ui.state.settings.downloadRoutes = {llm: '/config-only'};
  ui.resetSettings();
  await ui.saveSettings();
  assert.equal(Object.keys(calls.filter(c => c.path === '/api/settings' && c.body).at(-1).body.downloadRoutes).length, 0);
  // Search hints are Hub-endpoint specific: an actual endpoint change on save
  // clears them, while an unchanged endpoint keeps them.
  ui.searchPipelineTags.set('fixture/asr', 'automatic-speech-recognition');
  nodes.get('#endpoint').value = 'https://mirror.example';
  await ui.saveSettings();
  assert.equal(ui.searchPipelineTags.size, 0, 'saving a changed endpoint must clear the search hints');
  ui.searchPipelineTags.set('fixture/asr', 'automatic-speech-recognition');
  // Save the same non-empty configured endpoint again: a regression that
  // clears the hints whenever the saved endpoint is non-empty must fail here.
  ui.state.settings.endpoint = 'https://mirror.example';
  nodes.get('#endpoint').value = 'https://mirror.example';
  await ui.saveSettings();
  assert(ui.searchPipelineTags.has('fixture/asr'), 'an unchanged non-empty endpoint must keep the search hints');
  // A search that was already in flight when the endpoint was saved must not
  // restore the hints that save cleared, even when a settings reload later
  // leaves the endpoint value equal to the one the search started on.
  ui.searchPipelineTags.clear();
  ui.state.settings.endpoint = 'https://huggingface.co';
  let resolveSavedSearch;
  searchResponses.push(new Promise(resolve => { resolveSavedSearch = resolve; }));
  const savedSearch = ui.loadModelsSearch();
  nodes.get('#endpoint').value = 'https://mirror.example';
  await ui.saveSettings();
  resolveSavedSearch({results: [{id: 'fixture/saved', pipelineTag: 'text-to-speech'}]});
  await savedSearch;
  assert(!ui.searchPipelineTags.has('fixture/saved'),
    'a search from before a saved endpoint change must not restore hints');
  // Realistic interleaving: a search can start before the endpoint is known.
  // A save that changes the endpoint must still invalidate it, so the
  // completion cannot restore the hints that save cleared.
  ui.searchPipelineTags.clear();
  delete ui.state.settings.endpoint;
  ui.state.serverEndpoint = '';
  let resolveUnknownEndpoint;
  searchResponses.push(new Promise(resolve => { resolveUnknownEndpoint = resolve; }));
  const unknownSearch = ui.loadModelsSearch();
  nodes.get('#endpoint').value = 'https://hub-c.example';
  await ui.saveSettings();
  resolveUnknownEndpoint({results: [{id: 'fixture/late', pipelineTag: 'text-to-speech'}]});
  await unknownSearch;
  assert(!ui.searchPipelineTags.has('fixture/late'),
    'a search started before the endpoint was known must not restore hints after a save');
  // A trailing-slash-only edit is the same endpoint: it must keep the hints
  // and must not invalidate a search already in flight.
  ui.state.settings.endpoint = 'https://hub.example';
  ui.searchPipelineTags.set('fixture/asr', 'automatic-speech-recognition');
  let resolveSameEndpoint;
  searchResponses.push(new Promise(resolve => { resolveSameEndpoint = resolve; }));
  const sameEndpointSearch = ui.loadModelsSearch();
  nodes.get('#endpoint').value = 'https://hub.example/';
  await ui.saveSettings();
  resolveSameEndpoint({results: [{id: 'fixture/same', pipelineTag: 'text-to-speech'}]});
  await sameEndpointSearch;
  assert(ui.searchPipelineTags.has('fixture/asr'), 'a trailing-slash-only save must keep the search hints');
  assert(ui.searchPipelineTags.has('fixture/same'), 'a trailing-slash-only save must not invalidate a pending search');
  // A genuinely different endpoint still clears the hints and discards the
  // search that was in flight.
  ui.searchPipelineTags.set('fixture/asr', 'automatic-speech-recognition');
  let resolveOtherEndpoint;
  searchResponses.push(new Promise(resolve => { resolveOtherEndpoint = resolve; }));
  const otherEndpointSearch = ui.loadModelsSearch();
  nodes.get('#endpoint').value = 'https://other.example';
  await ui.saveSettings();
  resolveOtherEndpoint({results: [{id: 'fixture/other', pipelineTag: 'text-to-speech'}]});
  await otherEndpointSearch;
  assert.equal(ui.searchPipelineTags.size, 0, 'a genuinely different endpoint must clear the hints');
  // Startup dispatches exactly one /api/search: init() navigates to the models
  // page and that navigation owns the search, with no direct duplicate. The
  // navigation stub runs the real models-page load, so this exercises the same
  // path a browser takes.
  nodes.set('#modalBackdrop', makeNode());
  window.location = { protocol: 'http:', host: 'localhost', search: '', hash: '' };
  nodes.set('#modelsResultList', makeNode());
  searchResponses.push({results: []});
  calls.length = 0;
  ui.init();
  assert.equal(window.navigatedTo, 'models', 'startup navigates to the default models page');
  assert.equal(calls.filter(c => c.path.startsWith('/api/search')).length, 1,
    'startup must dispatch exactly one models search');
  console.log(`PASS: ${sequence} download/guard cases against real server; four LLM types, Audio, dataset, explicit/default/chosen destinations`);
})().catch(error => { console.error(error); process.exitCode = 1; });
