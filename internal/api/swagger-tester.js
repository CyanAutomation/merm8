function createTextElement(document, tagName, text, className = '') {
  const element = document.createElement(tagName);
  if (className) element.className = className;
  element.textContent = text == null ? '' : String(text);
  return element;
}

function createResultMessage(document, { tone, heading, details = [] }) {
  const message = document.createElement('div');
  message.className = `result-message result-message--${tone}`;
  message.append(createTextElement(document, 'p', heading, 'result-message__heading'));

  for (const detail of details) {
    message.append(createTextElement(document, 'p', detail, 'result-message__detail'));
  }

  return message;
}

function getErrorMessage(error, fallback = 'Unknown error') {
  if (typeof error === 'string') return error;
  if (error && typeof error.message === 'string') return error.message;
  return fallback;
}

function getSyntaxDetails(error) {
  const details = [];
  const line = error?.line;
  const column = error?.column;
  const location = [line == null ? null : `Line ${line}`, column == null ? null : `Column ${column}`]
    .filter(Boolean)
    .join(', ');
  const message = getErrorMessage(error, 'No syntax details were returned.');

  details.push(location ? `${location}: ${message}` : message);
  return details;
}

export function renderAnalysisResult(document, result) {
  const content = document.createDocumentFragment();

  if (result?.valid === true) {
    const details = [];
    if (result['diagram-type']) details.push(`Type: ${String(result['diagram-type'])}`);
    if (Array.isArray(result.issues) && result.issues.length > 0) {
      details.push(`Found ${result.issues.length} lint issue(s)`);
    }
    content.append(createResultMessage(document, {
      tone: 'valid',
      heading: '✅ Valid Diagram!',
      details,
    }));
    return content;
  }

  const syntaxError = result?.['syntax-error'];
  if (syntaxError) {
    const message = createResultMessage(document, {
      tone: 'invalid',
      heading: '❌ Syntax Error',
      details: getSyntaxDetails(syntaxError),
    });
    const suggestions = Array.isArray(result.suggestions) ? result.suggestions : [];

    if (suggestions.length > 0) {
      message.append(createTextElement(document, 'p', 'Suggestions:', 'result-message__detail result-message__label'));
      for (const suggestion of suggestions) {
        message.append(createTextElement(document, 'p', `💡 ${String(suggestion)}`, 'result-suggestion'));
      }
    }

    content.append(message);
    return content;
  }

  if (result?.error) {
    content.append(createResultMessage(document, {
      tone: 'invalid',
      heading: `❌ Error: ${getErrorMessage(result.error)}`,
    }));
    return content;
  }

  content.append(createResultMessage(document, {
    tone: 'neutral',
    heading: 'The response did not include a validation result.',
  }));
  return content;
}

export function renderHelpContent(document, help) {
  const content = document.createDocumentFragment();
  content.append(createTextElement(document, 'h3', 'Diagram Types', 'help-heading'));

  for (const [type, data] of Object.entries(help?.['diagram-types'] || {})) {
    const section = document.createElement('section');
    section.className = 'help-example';
    section.append(createTextElement(document, 'h4', type, 'help-example__title'));
    section.append(createTextElement(document, 'p', data?.description, 'help-example__description'));
    section.append(createTextElement(document, 'pre', data?.example, 'help-example__code'));
    content.append(section);
  }

  content.append(createTextElement(document, 'h3', 'Common Errors & Fixes', 'help-heading'));
  const errors = Array.isArray(help?.['common-errors']) ? help['common-errors'] : [];
  for (const error of errors) {
    const section = document.createElement('section');
    section.className = 'help-error';
    section.append(createTextElement(document, 'p', error?.pattern, 'help-error__pattern'));
    section.append(createTextElement(document, 'p', `Fix: ${error?.fix ?? ''}`, 'help-error__fix'));
    section.append(createTextElement(document, 'pre', error?.example, 'help-example__code'));
    content.append(section);
  }

  return content;
}

export function createAccessibleTabs({ tablist, tabs, panels }) {
  if (!tablist || tabs.length === 0) {
    return {
      activate: () => {},
      getSelectedTab: () => null,
    };
  }

  let selectedTab = tabs.find((tab) => tab.getAttribute('aria-selected') === 'true') || tabs[0] || null;

  function panelFor(tab) {
    return panels.find((panel) => panel.getAttribute('aria-labelledby') === tab.id);
  }

  function selectTab(nextTab, { focus = false } = {}) {
    if (!tabs.includes(nextTab)) return;
    selectedTab = nextTab;

    for (const tab of tabs) {
      const selected = tab === selectedTab;
      tab.setAttribute('aria-selected', String(selected));
      tab.tabIndex = selected ? 0 : -1;

      const panel = panelFor(tab);
      if (!panel) continue;
      if (selected) panel.removeAttribute('hidden');
      else panel.setAttribute('hidden', 'until-found');
    }

    if (focus) {
      nextTab.focus();
      nextTab.scrollIntoView?.({ block: 'nearest', inline: 'nearest' });
    }
  }

  for (const tab of tabs) {
    tab.addEventListener('click', () => selectTab(tab));
    const panel = panelFor(tab);
    panel?.addEventListener('beforematch', () => selectTab(tab));
  }

  tablist.addEventListener('keydown', (event) => {
    const currentIndex = tabs.indexOf(event.target);
    if (currentIndex < 0 || tabs.length === 0) return;

    let nextIndex;
    switch (event.key) {
      case 'ArrowRight':
        nextIndex = (currentIndex + 1) % tabs.length;
        break;
      case 'ArrowLeft':
        nextIndex = (currentIndex - 1 + tabs.length) % tabs.length;
        break;
      case 'Home':
        nextIndex = 0;
        break;
      case 'End':
        nextIndex = tabs.length - 1;
        break;
      default:
        return;
    }

    event.preventDefault();
    selectTab(tabs[nextIndex], { focus: true });
  });

  if (selectedTab) selectTab(selectedTab);

  return {
    activate: selectTab,
    getSelectedTab: () => selectedTab,
  };
}

function getValidAnnouncement(result) {
  const details = ['Valid diagram.'];
  const diagramType = result['diagram-type'];
  const issueCount = Array.isArray(result.issues) ? result.issues.length : 0;
  if (diagramType) details.push(`Type: ${String(diagramType)}.`);
  if (issueCount > 0) details.push(`${issueCount} lint issue${issueCount === 1 ? '' : 's'} found.`);
  return details.join(' ');
}

function getSyntaxAnnouncement(result) {
  const details = getSyntaxDetails(result['syntax-error']);
  const suggestionCount = Array.isArray(result.suggestions) ? result.suggestions.length : 0;
  if (suggestionCount > 0) {
    details.push(`${suggestionCount} suggestion${suggestionCount === 1 ? '' : 's'} available.`);
  }
  return `Syntax error. ${details.join(' ')}`;
}

function getResultAnnouncement(result) {
  if (result?.valid === true) return getValidAnnouncement(result);
  if (result?.['syntax-error']) return getSyntaxAnnouncement(result);
  if (result?.error) return `Error: ${getErrorMessage(result.error)}`;
  return 'The response did not include a validation result.';
}

function renderFailure(document, message) {
  const content = document.createDocumentFragment();
  content.append(createResultMessage(document, {
    tone: 'invalid',
    heading: message,
  }));
  return content;
}

function showOutput(output, content) {
  output.replaceChildren(content);
  output.classList.add('show');
}

export function createTesterController({ document, fetchImpl, baseUrl }) {
  const status = document.getElementById('tester-status');

  function announce(message) {
    if (status) status.textContent = message;
  }

  async function testDiagram(inputId, outputId, button) {
    const input = document.getElementById(inputId);
    const output = document.getElementById(outputId);
    if (!input || !output) {
      announce('The diagram tester could not find its input or result panel.');
      return null;
    }

    const originalLabel = button?.textContent;
    if (button) {
      button.disabled = true;
      button.textContent = '⏳ Analyzing...';
    }

    try {
      const response = await fetchImpl(`${baseUrl}/v1/analyze`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ code: input.value }),
      });
      const result = await response.json();

      if (response.ok === false) {
        throw new Error(getErrorMessage(result?.error, `Request failed with status ${response.status}.`));
      }

      showOutput(output, renderAnalysisResult(document, result));
      announce(getResultAnnouncement(result));
      return result;
    } catch (error) {
      const message = `Failed to analyze: ${getErrorMessage(error)}`;
      showOutput(output, renderFailure(document, message));
      announce(message);
      return null;
    } finally {
      if (button) {
        button.disabled = false;
        button.textContent = originalLabel;
      }
    }
  }

  async function loadHelp(outputId, button) {
    const output = document.getElementById(outputId);
    if (!output) {
      announce('The help panel could not be found.');
      return null;
    }

    const originalLabel = button?.textContent;
    if (button) {
      button.disabled = true;
      button.textContent = 'Loading help...';
    }

    try {
      const response = await fetchImpl(`${baseUrl}/v1/analyze/help`);
      const help = await response.json();
      if (response.ok === false) {
        throw new Error(getErrorMessage(help?.error, `Request failed with status ${response.status}.`));
      }
      showOutput(output, renderHelpContent(document, help));
      announce('Help and diagram examples loaded.');
      return help;
    } catch (error) {
      const message = `Failed to load help: ${getErrorMessage(error)}`;
      showOutput(output, renderFailure(document, message));
      announce(message);
      return null;
    } finally {
      if (button) {
        button.disabled = false;
        button.textContent = originalLabel;
      }
    }
  }

  return { testDiagram, loadHelp };
}

export function mountInteractiveTester(document = globalThis.document, window = globalThis.window) {
  if (!document || !window) return null;

  const root = document.querySelector('[data-interactive-tester]');
  if (!root) return null;

  const tablist = root.querySelector('[role="tablist"]');
  const tabs = Array.from(root.querySelectorAll('[role="tab"]'));
  const panels = Array.from(root.querySelectorAll('[role="tabpanel"]'));
  const tabsUI = createAccessibleTabs({ tablist, tabs, panels });
  const controller = createTesterController({
    document,
    fetchImpl: window.fetch.bind(window),
    baseUrl: window.location.origin,
  });

  root.addEventListener('click', (event) => {
    const button = event.target.closest?.('[data-tester-action]');
    if (!button || !root.contains(button)) return;

    if (button.dataset.testerAction === 'analyze') {
      void controller.testDiagram(button.dataset.inputId, button.dataset.outputId, button);
    } else if (button.dataset.testerAction === 'load-help') {
      void controller.loadHelp(button.dataset.outputId, button);
    }
  });

  if (typeof window.SwaggerUIBundle === 'function') {
    window.ui = window.SwaggerUIBundle({
      url: '/v1/spec',
      dom_id: '#swagger-ui',
      presets: [window.SwaggerUIBundle.presets.apis, window.SwaggerUIStandalonePreset],
      layout: 'StandaloneLayout',
      requestInterceptor: (request) => {
        request.headers['Content-Type'] = 'application/json';
        return request;
      },
      responseInterceptor: (response) => response,
    });
  }

  return { tabs: tabsUI, controller };
}

if (typeof document !== 'undefined' && typeof window !== 'undefined') {
  const start = () => mountInteractiveTester(document, window);
  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', start, { once: true });
  else start();
}
