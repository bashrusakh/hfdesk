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

function makeStepper(input, buttonStep) {
  const control = makeNode();
  const decrease = makeNode();
  const increase = makeNode();
  if (buttonStep !== undefined) control.dataset.step = String(buttonStep);
  control.queryMap.set('input[type="number"]', input);
  control.queryMap.set('[data-action="decrease"]', decrease);
  control.queryMap.set('[data-action="increase"]', increase);
  return control;
}
// The speed cap's buttons move 20 Mbit/s while the field keeps its 0.5 step.
const speedStepper = makeStepper(maxSpeed, 20);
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
presets.listMap.set('.preset-btn', presetButtons);

// RAM budget: a continuous GiB value derived from a byte count, so it keeps
// its fractions on blur and while stepping. The field still declares its own
// whole-GiB step and the stepper moves 16.
const ramInput = nodeFor('#availableRamGb');
ramInput.min = '0';
ramInput.step = '1';
ramInput.dataset.allowEmpty = 'true';
ramInput.dataset.preservePrecision = 'true';
const ramStepper = makeStepper(ramInput, 16);
const ramButtons = [32, 64, 128, 256].map(gb => {
  const btn = makeNode();
  btn.dataset.gb = String(gb);
  btn.textContent = String(gb);
  return btn;
});
const ramPresets = nodeFor('#ramPresets');
ramPresets.listMap.set('.preset-btn', ramButtons);

// Password reveal toggle with an explicit pressed state.
const passwordField = nodeFor('#proxyPassword');
passwordField.type = 'password';
const revealToggle = makeNode();
revealToggle.dataset.target = 'proxyPassword';
revealToggle.setAttribute('aria-pressed', 'false');
revealToggle.queryMap.set('.icon-show', makeNode());
revealToggle.queryMap.set('.icon-hide', makeNode());

const selectorLists = new Map([
  ['.stepper-control', [speedStepper, connectionStepper, retryStepper, ramStepper]],
  ['#speedPresets .preset-btn', presetButtons],
  ['#ramPresets .preset-btn', ramButtons],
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

// Settings payload returned by the stubbed /api/settings GET. Each load case
// replaces it before calling loadSettings.
let settingsResponse = {};
context.fetch = async () => ({ ok: true, json: async () => settingsResponse });

let source = fs.readFileSync(path.join(__dirname, '..', '..', 'assets', 'static', 'js', 'app.js'), 'utf8');
const marker = '  // Start\n';
if (!source.includes(marker)) {
  console.error('settings-controls-ui: app.js injection marker is missing');
  process.exit(1);
}
source = source.replace(marker, `
  window.test = { initSettingsPage, bindSpeedPresets, loadSettings, resetSettings };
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

function pressedValues(buttons) {
  return buttons
    .filter(btn => btn.getAttribute('aria-pressed') === 'true')
    .map(btn => btn.dataset.mbit !== undefined ? btn.dataset.mbit : btn.dataset.gb);
}

function pressedPresets() {
  return pressedValues(presetButtons);
}

function pressedRamPresets() {
  return pressedValues(ramButtons);
}

// Each case starts from an unhighlighted preset group so an assertion cannot
// pass on state left behind by an earlier case.
function clearPresetHighlight() {
  presetButtons.forEach(btn => btn.setAttribute('aria-pressed', 'false'));
}

function testSpeedStepperButtonStep() {
  maxSpeed.value = '10';
  const decrease = stepperButton(speedStepper, 'decrease');
  const increase = stepperButton(speedStepper, 'increase');
  fire(increase, 'click');
  assert.equal(maxSpeed.value, '30', 'the speed stepper adds its 20 Mbit/s button step');
  fire(increase, 'click');
  assert.equal(maxSpeed.value, '50', 'repeated button steps stay exact');
  fire(decrease, 'click');
  assert.equal(maxSpeed.value, '30');
  maxSpeed.value = '0';
  fire(decrease, 'click');
  assert.equal(maxSpeed.value, '0', 'the stepper must not go below the field minimum');
  assert.equal(decrease.disabled, true, 'the decrease button is disabled at the minimum');
  assert.equal(increase.disabled, false, 'the increase button stays enabled without a maximum');
  assert.equal(maxSpeed.step, '0.5', 'the button step does not rewrite the field step');
}

function testStepperPreservesPrecision() {
  maxSpeed.value = '12.34';
  fire(stepperButton(speedStepper, 'increase'), 'click');
  assert.equal(maxSpeed.value, '32.34',
    'a step click keeps the value precision instead of rounding to the button step');
  fire(stepperButton(speedStepper, 'decrease'), 'click');
  assert.equal(maxSpeed.value, '12.34');

  maxSpeed.value = '2.675';
  fire(stepperButton(speedStepper, 'increase'), 'click');
  assert.equal(maxSpeed.value, '22.675',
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
  assert.deepEqual(pressedPresets(), [], 'no preset is highlighted for a value no preset equals');
}

function testBlurClampsAndSyncsPresets() {
  clearPresetHighlight();
  maxSpeed.value = '-5';
  fire(maxSpeed, 'blur');
  assert.equal(maxSpeed.value, '0', 'a negative speed clamps to the minimum');
  assert.deepEqual(pressedPresets(), ['0'], 'Unlim is highlighted because 0 means unlimited');
  assert.equal(stepperButton(speedStepper, 'decrease').disabled, true,
    'the decrease button follows the clamped value');

  maxSpeed.value = '5';
  fire(maxSpeed, 'blur');
  assert.deepEqual(pressedPresets(), ['5'], 'the matching preset is highlighted after blur');

  maxSpeed.value = '';
  fire(maxSpeed, 'blur');
  assert.equal(maxSpeed.value, '', 'data-allow-empty keeps an empty value on blur');
  assert.deepEqual(pressedPresets(), ['0'], 'empty reads as unlimited and highlights Unlim');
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

function testRamBudgetStepper() {
  ramInput.value = '32';
  const decrease = stepperButton(ramStepper, 'decrease');
  const increase = stepperButton(ramStepper, 'increase');
  fire(increase, 'click');
  assert.equal(ramInput.value, '48', 'the RAM stepper moves in 16 GiB button steps');
  fire(increase, 'click');
  assert.equal(ramInput.value, '64');
  fire(decrease, 'click');
  assert.equal(ramInput.value, '48');
  ramInput.value = '0';
  fire(decrease, 'click');
  assert.equal(ramInput.value, '0', 'the RAM stepper clamps at its minimum');
  assert.equal(decrease.disabled, true, 'the decrease button is disabled at zero');
  assert.equal(ramInput.step, '1', 'the button step does not rewrite the field step');

  ramInput.value = '50.5';
  fire(ramInput, 'blur');
  assert.equal(ramInput.value, '50.5',
    'the RAM field preserves a fractional budget on blur');

  fire(increase, 'click');
  assert.equal(ramInput.value, '66.5',
    'the RAM stepper keeps the fraction when adding its 16 GiB button step');
  fire(decrease, 'click');
  assert.equal(ramInput.value, '50.5',
    'the RAM stepper keeps the fraction when stepping back');
}

function testRamBudgetPresets() {
  fire(ramButtons[1], 'click');
  assert.equal(ramInput.value, '64', 'a RAM preset fills the field');
  assert.deepEqual(pressedRamPresets(), ['64'], 'the selected RAM preset is pressed');

  ramInput.value = '100';
  fire(ramInput, 'input');
  assert.deepEqual(pressedRamPresets(), [], 'manual input clears the RAM preset highlight');

  fire(ramButtons[3], 'click');
  assert.equal(ramInput.value, '256');
  assert.deepEqual(pressedRamPresets(), ['256'], 'selecting another preset replaces the highlight');

  ramInput.value = '';
  fire(ramInput, 'blur');
  assert.equal(ramInput.value, '', 'the RAM field keeps an empty value on blur');
  assert.deepEqual(pressedRamPresets(), [], 'an empty budget highlights no preset');

  ramInput.value = '32';
  fire(ramInput, 'blur');
  assert.deepEqual(pressedRamPresets(), ['32'], 'blur re-syncs the matching preset');
}

// A simulated settings load writes field values programmatically; stepper
// button bounds and preset highlights must follow without a user input event.
async function testStepperStateAfterLoad() {
  // Start from states opposite to the loaded values so a missing refresh
  // cannot pass by accident.
  connections.value = '32';
  fire(connections, 'blur');
  assert.equal(stepperButton(connectionStepper, 'increase').disabled, true);
  ramInput.value = '0';
  fire(ramInput, 'blur');
  assert.equal(stepperButton(ramStepper, 'decrease').disabled, true);

  settingsResponse = {
    connections: 6,
    maxActive: 4,
    maxSpeed: '25MB',
    retries: 7,
    availableRamBytes: 1610612736, // 1.5 GiB: a valid fractional budget
    proxy: null,
    proxyRevision: null
  };
  await ui.loadSettings();

  assert.equal(String(connections.value), '6');
  assert.equal(stepperButton(connectionStepper, 'decrease').disabled, false,
    'a loaded value re-enables the decrease button');
  assert.equal(stepperButton(connectionStepper, 'increase').disabled, false,
    'a loaded value re-enables the increase button');
  assert.equal(ramInput.value, '1.5',
    'a fractional RAM budget loaded from the server is shown without rounding');
  assert.equal(stepperButton(ramStepper, 'decrease').disabled, false,
    'the RAM buttons follow the loaded budget');

  fire(ramInput, 'blur');
  assert.equal(ramInput.value, '1.5',
    'blurring a loaded fractional RAM budget preserves it');
}

function testStepperStateAfterReset() {
  // Move the steppers away from their defaults first.
  connections.value = '32';
  fire(connections, 'blur');
  assert.equal(stepperButton(connectionStepper, 'increase').disabled, true);
  ramInput.value = '64';
  fire(ramInput, 'blur');
  assert.equal(stepperButton(ramStepper, 'decrease').disabled, false);

  // resetSettings confirms and toasts; drop the toast container so the
  // harness does not wait on its dismissal timers.
  const toastContainer = nodes.get('#toastContainer');
  nodes.set('#toastContainer', null);
  try {
    ui.resetSettings();
  } finally {
    if (toastContainer === undefined) nodes.delete('#toastContainer');
    else nodes.set('#toastContainer', toastContainer);
  }

  assert.equal(connections.value, '8');
  assert.equal(stepperButton(connectionStepper, 'increase').disabled, false,
    'reset re-enables the increase button for the default value');
  assert.equal(ramInput.value, '');
  assert.equal(stepperButton(ramStepper, 'decrease').disabled, true,
    'reset disables the RAM decrease button at the empty minimum');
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

(async () => {
  for (const test of [
    testSpeedStepperButtonStep,
    testStepperPreservesPrecision,
    testBlurPreservesPrecision,
    testBlurClampsAndSyncsPresets,
    testIntegerSteppersUnchanged,
    testRamBudgetStepper,
    testRamBudgetPresets,
    testStepperStateAfterLoad,
    testStepperStateAfterReset,
    testPasswordRevealPressedState
  ]) {
    try {
      await test();
      console.log('PASS:', test.name);
    } catch (error) {
      console.error('FAIL:', test.name, error);
      process.exitCode = 1;
    }
  }
})();
