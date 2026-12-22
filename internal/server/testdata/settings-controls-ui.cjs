// Run through TestSettingsControlsUI: the shipped app.js settings controls
// (stepper normalization, speed-preset sync and the password reveal state)
// driven with DOM stubs. The harness fires the real handlers registered by
// initSettingsPage/bindSpeedPresets; it never reimplements their rules.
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
    className: '',
    disabled: false,
    type: '',
    min: '',
    max: '',
    step: '',
    style: {},
    dataset: {},
    attributes: {},
    classList: makeClassList(),
    handlers: {},
    queryMap: new Map(),
    listMap: new Map(),
    setAttribute(name, value) { this.attributes[name] = String(value); },
    getAttribute(name) {
      return Object.prototype.hasOwnProperty.call(this.attributes, name) ? this.attributes[name] : null;
    },
    removeAttribute(name) { delete this.attributes[name]; },
    addEventListener(type, fn) { (this.handlers[type] ||= []).push(fn); },
    removeEventListener() {},
    dispatchEvent(event) {
      for (const fn of this.handlers[event.type] || []) fn(event);
      return true;
    },
    querySelector(selector) { return this.queryMap.get(selector) || null; },
    querySelectorAll(selector) { return this.listMap.get(selector) || []; },
    appendChild(child) { return child; },
    removeChild(child) { return child; },
    remove() {},
    focus() {},
    scrollTo() {}
  };
}

const nodes = new Map();
function nodeFor(selector) {
  if (!nodes.has(selector)) nodes.set(selector, makeNode());
  return nodes.get(selector);
}

// Max speed: a fractional-step field that carries two-decimal values and may
// stay empty (= unlimited).
const maxSpeed = nodeFor('#maxSpeed');
maxSpeed.min = '0';
maxSpeed.step = '0.5';
maxSpeed.dataset.allowEmpty = 'true';

// Connections: a whole-number field with bounds and a default.
const connections = nodeFor('#connections');
connections.min = '1';
connections.max = '32';
connections.dataset.default = '8';

// Retries: a whole-number field whose lower bound is zero.
const retries = nodeFor('#retries');
retries.min = '0';
retries.max = '20';
retries.dataset.default = '4';

function makeStepper(input) {
  const control = makeNode();
  const decrease = makeNode();
  const increase = makeNode();
  control.queryMap.set('input[type="number"]', input);
  control.queryMap.set('[data-action="decrease"]', decrease);
  control.queryMap.set('[data-action="increase"]', increase);
  return control;
}
const speedStepper = makeStepper(maxSpeed);
const connectionStepper = makeStepper(connections);
const retryStepper = makeStepper(retries);

// Speed presets in Mbit/s. Unlim is 0, matching how an empty field reads.
const presetButtons = [5, 15, 25, 50, 0].map(mbit => {
  const btn = makeNode();
  btn.dataset.mbit = String(mbit);
  btn.textContent = mbit === 0 ? 'Unlim' : String(mbit);
  return btn;
});
const presets = nodeFor('#speedPresets');
presets.listMap.set('.speed-btn', presetButtons);

// Password reveal toggle with an explicit pressed state.
const passwordField = nodeFor('#proxyPassword');
passwordField.type = 'password';
const revealToggle = makeNode();
revealToggle.dataset.target = 'proxyPassword';
revealToggle.setAttribute('aria-pressed', 'false');
revealToggle.queryMap.set('.icon-show', makeNode());
revealToggle.queryMap.set('.icon-hide', makeNode());

const selectorLists = new Map([
  ['.stepper-control', [speedStepper, connectionStepper, retryStepper]],
  ['#speedPresets .speed-btn', presetButtons],
  ['.toggle-visibility', [revealToggle]]
]);

const window = {
  location: { protocol: 'http:', host: 'hfdesk.test', search: '', hash: '', pathname: '/' },
  addEventListener() {}
};

const context = {
  console,
  URL,
  URLSearchParams,
  Event,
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
    querySelectorAll: selector => selectorLists.get(selector) || [],
    getElementById: id => nodeFor('#' + id)
  }
};

let source = fs.readFileSync(path.join(__dirname, '..', '..', 'assets', 'static', 'js', 'app.js'), 'utf8');
const marker = '  // Start\n';
if (!source.includes(marker)) {
  console.error('settings-controls-ui: app.js injection marker is missing');
  process.exit(1);
}
source = source.replace(marker, `
  window.test = { initSettingsPage, bindSpeedPresets };
  // Start\n`);
vm.runInNewContext(source, context);
const ui = window.test;
ui.initSettingsPage();
ui.bindSpeedPresets();

function fire(node, type) {
  node.dispatchEvent(new Event(type));
}

function stepperButton(control, action) {
  return control.queryMap.get(`[data-action="${action}"]`);
}

function activePresets() {
  return presetButtons.filter(btn => btn.classList.contains('active')).map(btn => btn.dataset.mbit);
}

function pressedPresets() {
  return presetButtons.filter(btn => btn.getAttribute('aria-pressed') === 'true').map(btn => btn.dataset.mbit);
}

// Each case starts from an unhighlighted preset group so an assertion cannot
// pass on state left behind by an earlier case.
function clearPresetHighlight() {
  presetButtons.forEach(btn => btn.classList.remove('active'));
}

function testFractionalStepper() {
  maxSpeed.value = '10';
  const decrease = stepperButton(speedStepper, 'decrease');
  const increase = stepperButton(speedStepper, 'increase');
  fire(increase, 'click');
  assert.equal(maxSpeed.value, '10.5', 'the fractional stepper must add its 0.5 step');
  fire(increase, 'click');
  assert.equal(maxSpeed.value, '11', 'repeated fractional steps stay exact');
  fire(decrease, 'click');
  assert.equal(maxSpeed.value, '10.5');
  maxSpeed.value = '0';
  fire(decrease, 'click');
  assert.equal(maxSpeed.value, '0', 'the stepper must not go below the field minimum');
  assert.equal(decrease.disabled, true, 'the decrease button is disabled at the minimum');
  assert.equal(increase.disabled, false, 'the increase button stays enabled without a maximum');
}

function testStepperPreservesPrecision() {
  maxSpeed.value = '12.34';
  fire(stepperButton(speedStepper, 'increase'), 'click');
  assert.equal(maxSpeed.value, '12.84',
    'a step click keeps the value precision instead of rounding to the step');
  fire(stepperButton(speedStepper, 'decrease'), 'click');
  assert.equal(maxSpeed.value, '12.34');

  maxSpeed.value = '2.675';
  fire(stepperButton(speedStepper, 'increase'), 'click');
  assert.equal(maxSpeed.value, '3.175',
    'binary floating-point noise is removed from the stepped value');

  maxSpeed.value = '0';
  fire(stepperButton(speedStepper, 'decrease'), 'click');
  assert.equal(maxSpeed.value, '0', 'the min clamp still applies to a step click');
}

function testBlurPreservesPrecision() {
  clearPresetHighlight();
  maxSpeed.value = '12.34';
  fire(maxSpeed, 'blur');
  assert.equal(maxSpeed.value, '12.34',
    'blur must not round a two-decimal value to the 0.5 step precision');
  maxSpeed.value = '4.96';
  fire(maxSpeed, 'blur');
  assert.equal(maxSpeed.value, '4.96',
    'blur must preserve a non-step value instead of coercing it to 5');
  assert.deepEqual(activePresets(), [], 'no preset is highlighted for a value no preset equals');
}

function testBlurClampsAndSyncsPresets() {
  clearPresetHighlight();
  maxSpeed.value = '-5';
  fire(maxSpeed, 'blur');
  assert.equal(maxSpeed.value, '0', 'a negative speed clamps to the minimum');
  assert.deepEqual(activePresets(), ['0'], 'Unlim is highlighted because 0 means unlimited');
  assert.equal(stepperButton(speedStepper, 'decrease').disabled, true,
    'the decrease button follows the clamped value');

  maxSpeed.value = '5';
  fire(maxSpeed, 'blur');
  assert.deepEqual(activePresets(), ['5'], 'the matching preset is highlighted after blur');
  assert.deepEqual(pressedPresets(), ['5'], 'aria-pressed follows the highlighted preset');

  maxSpeed.value = '';
  fire(maxSpeed, 'blur');
  assert.equal(maxSpeed.value, '', 'data-allow-empty keeps an empty value on blur');
  assert.deepEqual(activePresets(), ['0'], 'empty reads as unlimited and highlights Unlim');
  assert.deepEqual(pressedPresets(), ['0'], 'aria-pressed follows the unlimited preset');
}

function testIntegerSteppersUnchanged() {
  connections.value = '40';
  fire(connections, 'blur');
  assert.equal(connections.value, '32', 'an integer stepper clamps to its maximum on blur');

  connections.value = '0';
  fire(connections, 'blur');
  assert.equal(connections.value, '1', 'an integer stepper clamps to its minimum on blur');

  connections.value = '4.7';
  fire(connections, 'blur');
  assert.equal(connections.value, '4', 'an integer stepper keeps its whole-number normalization');

  connections.value = '';
  fire(connections, 'blur');
  assert.equal(connections.value, '8', 'an empty integer field restores its default on blur');

  retries.value = '-3';
  fire(retries, 'blur');
  assert.equal(retries.value, '0', 'retries clamps to zero');

  connections.value = '8';
  fire(stepperButton(connectionStepper, 'increase'), 'click');
  assert.equal(connections.value, '9', 'an integer stepper still adds one');
  connections.value = '32';
  fire(stepperButton(connectionStepper, 'increase'), 'click');
  assert.equal(connections.value, '32', 'an integer stepper stays at its maximum');
}

function testPasswordRevealPressedState() {
  assert.equal(revealToggle.getAttribute('aria-pressed'), 'false');
  fire(revealToggle, 'click');
  assert.equal(passwordField.type, 'text', 'the first click reveals the value');
  assert.equal(revealToggle.getAttribute('aria-pressed'), 'true',
    'the pressed state follows the visible value');
  fire(revealToggle, 'click');
  assert.equal(passwordField.type, 'password', 'the second click masks the value again');
  assert.equal(revealToggle.getAttribute('aria-pressed'), 'false',
    'the pressed state returns to unpressed');
}

for (const test of [
  testFractionalStepper,
  testStepperPreservesPrecision,
  testBlurPreservesPrecision,
  testBlurClampsAndSyncsPresets,
  testIntegerSteppersUnchanged,
  testPasswordRevealPressedState
]) {
  try {
    test();
    console.log('PASS:', test.name);
  } catch (error) {
    console.error('FAIL:', test.name, error);
    process.exitCode = 1;
  }
}
