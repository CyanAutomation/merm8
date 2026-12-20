import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { test } from 'node:test';

import {
  createAccessibleTabs,
  createTesterController,
  renderAnalysisResult,
  renderHelpContent,
} from './swagger-tester.js';

const htmlPath = new URL('./swagger.html', import.meta.url);

class FakeClassList {
  constructor(element) {
    this.element = element;
    this.values = new Set();
  }

  add(value) {
    this.values.add(value);
  }

  remove(value) {
    this.values.delete(value);
  }

  contains(value) {
    return this.values.has(value);
  }

  toggle(value, force) {
    const shouldAdd = force ?? !this.values.has(value);
    if (shouldAdd) this.values.add(value);
    else this.values.delete(value);
    return shouldAdd;
  }
}

class FakeElement {
  constructor(tagName, document) {
    this.tagName = tagName.toUpperCase();
    this.ownerDocument = document;
    this.attributes = new Map();
    this.children = [];
    this.listeners = new Map();
    this.parentNode = null;
    this.classList = new FakeClassList(this);
    this.dataset = {};
    this.disabled = false;
    this.value = '';
    this._textContent = '';
    this.textContentWrites = 0;
    this.innerHTMLWrites = [];
    this._tabIndex = -1;
  }

  set id(value) {
    this.setAttribute('id', value);
  }

  get id() {
    return this.getAttribute('id') || '';
  }

  set className(value) {
    this._className = value;
    this.classList.values = new Set(String(value).split(/\s+/).filter(Boolean));
  }

  get className() {
    return [...this.classList.values].join(' ');
  }

  set tabIndex(value) {
    this._tabIndex = Number(value);
    this.setAttribute('tabindex', String(value));
  }

  get tabIndex() {
    return this._tabIndex;
  }

  set hidden(value) {
    if (value) this.setAttribute('hidden', '');
    else this.removeAttribute('hidden');
  }

  get hidden() {
    return this.hasAttribute('hidden');
  }

  set textContent(value) {
    this._textContent = String(value);
    this.textContentWrites += 1;
    this.children = [];
  }

  get textContent() {
    return this._textContent + this.children.map((child) => child.textContent).join('');
  }

  set innerHTML(value) {
    this.innerHTMLWrites.push(String(value));
    this._textContent = '';
    this.children = [];
  }

  setAttribute(name, value) {
    this.attributes.set(name, String(value));
  }

  getAttribute(name) {
    return this.attributes.get(name) ?? null;
  }

  hasAttribute(name) {
    return this.attributes.has(name);
  }

  removeAttribute(name) {
    this.attributes.delete(name);
  }

  append(...nodes) {
    for (const node of nodes) {
      if (node.isFragment) {
        this.append(...node.children);
        node.children = [];
        continue;
      }
      node.parentNode = this;
      this.children.push(node);
    }
  }

  replaceChildren(...nodes) {
    this.children = [];
    this._textContent = '';
    this.append(...nodes);
  }

  addEventListener(type, callback) {
    const listeners = this.listeners.get(type) || [];
    listeners.push(callback);
    this.listeners.set(type, listeners);
  }

  dispatch(type, properties = {}) {
    const event = {
      type,
      target: this,
      currentTarget: this,
      defaultPrevented: false,
      preventDefault() {
        this.defaultPrevented = true;
      },
      ...properties,
    };

    let current = this;
    while (current) {
      event.currentTarget = current;
      for (const callback of current.listeners.get(type) || []) callback(event);
      current = current.parentNode;
    }
    return event;
  }

  focus() {
    this.ownerDocument.activeElement = this;
  }
}

class FakeDocument {
  constructor() {
    this.elementsById = new Map();
    this.createdElements = [];
  }

  createElement(tagName) {
    const element = new FakeElement(tagName, this);
    this.createdElements.push(element);
    return element;
  }

  createDocumentFragment() {
    const fragment = new FakeElement('#fragment', this);
    fragment.isFragment = true;
    return fragment;
  }

  register(element) {
    if (element.id) this.elementsById.set(element.id, element);
    return element;
  }

  getElementById(id) {
    return this.elementsById.get(id) || null;
  }
}

function makeElement(document, tagName, id) {
  const element = document.createElement(tagName);
  element.id = id;
  return document.register(element);
}

function makeTabs(document) {
  const tablist = document.createElement('div');
  tablist.setAttribute('role', 'tablist');

  const tabs = ['templates', 'custom', 'help'].map((name, index) => {
    const tab = makeElement(document, 'button', `tester-tab-${name}`);
    tab.setAttribute('role', 'tab');
    tab.setAttribute('aria-selected', String(index === 0));
    tab.setAttribute('type', 'button');
    tab.tabIndex = index === 0 ? 0 : -1;
    tablist.append(tab);
    return tab;
  });

  const panels = ['templates', 'custom', 'help'].map((name, index) => {
    const panel = makeElement(document, 'div', `tester-panel-${name}`);
    panel.setAttribute('role', 'tabpanel');
    panel.setAttribute('aria-labelledby', `tester-tab-${name}`);
    if (index > 0) panel.setAttribute('hidden', 'until-found');
    return panel;
  });

  return { tablist, tabs, panels };
}

function makeControllerFixture(fetchImpl) {
  const document = new FakeDocument();
  const input = makeElement(document, 'textarea', 'custom-input');
  input.value = 'graph TD; A --> B';
  const output = makeElement(document, 'div', 'custom-output');
  const status = makeElement(document, 'p', 'tester-status');
  const button = makeElement(document, 'button', 'validate-button');
  button.textContent = 'Validate Diagram';
  const controller = createTesterController({
    document,
    fetchImpl,
    baseUrl: 'https://example.test',
  });

  return { controller, document, input, output, status, button };
}

test('tester fields have explicit labels and the tab panels expose selected state', async () => {
  const html = await readFile(htmlPath, 'utf8');

  assert.match(html, /<label[^>]+for="custom-input"[^>]*>/);
  for (const id of ['template-flowchart', 'template-sequence', 'template-class', 'template-state']) {
    assert.match(html, new RegExp(`<label[^>]+for="${id}"[^>]*>`));
    assert.match(html, new RegExp(`<textarea[^>]+id="${id}"`));
  }
  assert.match(html, /<textarea[^>]+id="custom-input"/);
  assert.match(html, /role="tablist"[^>]+aria-label=/);
  assert.match(html, /role="tab"[^>]+aria-selected="true"/);
  assert.match(html, /role="tabpanel"[^>]+aria-labelledby=/);
  assert.match(html, /id="tester-status"[^>]+role="status"[^>]+aria-live="polite"[^>]+aria-atomic="true"/);
  assert.match(html, /type="module" src="\/v1\/docs\/swagger-tester\.js"/);
  assert.doesNotMatch(html, /\bonclick=/i);
  assert.doesNotMatch(html, /aria-controls=/);
});

test('tabs follow keyboard focus and keep panel visibility and selected state in sync', () => {
  const document = new FakeDocument();
  const { tablist, tabs, panels } = makeTabs(document);
  const tabsUI = createAccessibleTabs({ tablist, tabs, panels });

  assert.equal(tabs[0].getAttribute('aria-selected'), 'true');
  assert.equal(tabs[0].tabIndex, 0);
  assert.equal(panels[0].hidden, false);
  assert.equal(panels[1].getAttribute('hidden'), 'until-found');

  const right = tabs[0].dispatch('keydown', { key: 'ArrowRight' });
  assert.equal(right.defaultPrevented, true);
  assert.equal(document.activeElement, tabs[1]);
  assert.equal(tabs[1].getAttribute('aria-selected'), 'true');
  assert.equal(tabs[1].tabIndex, 0);
  assert.equal(panels[1].hidden, false);
  assert.equal(panels[0].getAttribute('hidden'), 'until-found');

  tabs[1].dispatch('keydown', { key: 'End' });
  assert.equal(document.activeElement, tabs[2]);
  assert.equal(tabs[2].getAttribute('aria-selected'), 'true');
  tabs[2].dispatch('keydown', { key: 'ArrowRight' });
  assert.equal(document.activeElement, tabs[0]);

  panels[1].dispatch('beforematch');
  assert.equal(tabs[1].getAttribute('aria-selected'), 'true');
  assert.equal(panels[1].hidden, false);
  assert.equal(tabsUI.getSelectedTab(), tabs[1]);
});

test('analysis results render returned strings as text and build the result in one reusable component', () => {
  const document = new FakeDocument();
  const returnedText = '<img src=x onerror="globalThis.pwned = true">';
  const result = renderAnalysisResult(document, {
    valid: false,
    'syntax-error': { line: 3, column: 8, message: returnedText },
    suggestions: [returnedText],
  });

  assert.match(result.textContent, /Syntax Error/);
  assert.match(result.textContent, new RegExp(returnedText.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')));
  assert.equal(document.createdElements.reduce((count, el) => count + el.innerHTMLWrites.length, 0), 0);
  assert.equal(document.createdElements.filter((el) => el.tagName === 'IMG').length, 0);
});

test('success responses are announced once and restore the submit button', async () => {
  const payload = { valid: true, 'diagram-type': 'flowchart', issues: [{ rule: 'test' }] };
  const fixture = makeControllerFixture(async (url, options) => {
    assert.equal(url, 'https://example.test/v1/analyze');
    assert.equal(options.method, 'POST');
    assert.equal(JSON.parse(options.body).code, fixture.input.value);
    return { ok: true, json: async () => payload };
  });

  await fixture.controller.testDiagram('custom-input', 'custom-output', fixture.button);

  assert.match(fixture.output.textContent, /Valid Diagram!/);
  assert.match(fixture.output.textContent, /Type: flowchart/);
  assert.match(fixture.status.textContent, /Valid diagram/);
  assert.equal(fixture.status.textContentWrites, 1);
  assert.equal(fixture.button.disabled, false);
  assert.equal(fixture.button.textContent, 'Validate Diagram');
});

test('HTTP error responses use text rendering and announce the error once', async () => {
  const returnedText = '<svg onload="globalThis.pwned = true">';
  const fixture = makeControllerFixture(async () => ({
    ok: false,
    status: 500,
    json: async () => ({ error: { message: returnedText } }),
  }));

  await fixture.controller.testDiagram('custom-input', 'custom-output', fixture.button);

  assert.match(fixture.output.textContent, new RegExp(returnedText.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')));
  assert.match(fixture.status.textContent, new RegExp(returnedText.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')));
  assert.equal(fixture.status.textContentWrites, 1);
  assert.equal(fixture.document.createdElements.reduce((count, el) => count + el.innerHTMLWrites.length, 0), 0);
});

test('network errors are rendered as text and announced once', async () => {
  const returnedText = '<strong>connection failed</strong>';
  const fixture = makeControllerFixture(async () => {
    throw new Error(returnedText);
  });

  await fixture.controller.testDiagram('custom-input', 'custom-output', fixture.button);

  assert.match(fixture.output.textContent, /Failed to analyze/);
  assert.ok(fixture.output.textContent.includes(returnedText));
  assert.ok(fixture.status.textContent.includes(returnedText));
  assert.equal(fixture.status.textContentWrites, 1);
  assert.equal(fixture.button.disabled, false);
});

test('help response fields render as text', () => {
  const document = new FakeDocument();
  const returnedText = '<img src=x onerror="globalThis.pwned = true">';
  const result = renderHelpContent(document, {
    'diagram-types': {
      [returnedText]: { description: returnedText, example: returnedText },
    },
    'common-errors': [{ pattern: returnedText, fix: returnedText, example: returnedText }],
  });

  assert.ok(result.textContent.includes(returnedText));
  assert.equal(document.createdElements.reduce((count, el) => count + el.innerHTMLWrites.length, 0), 0);
  assert.equal(document.createdElements.filter((el) => el.tagName === 'IMG').length, 0);
});

test('tester layout has a small-screen grid and a horizontally navigable tab row', async () => {
  const html = await readFile(htmlPath, 'utf8');

  assert.match(html, /container-type:\s*inline-size/);
  assert.match(html, /@container[^\{]*\{[^}]*grid-template-columns:\s*repeat\(2/);
  assert.match(html, /overflow-x:\s*auto/);
  assert.doesNotMatch(html, /overflow-x:\s*(hidden|clip)/);
});
