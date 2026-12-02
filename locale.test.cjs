'use strict';

const {test} = require('node:test');
const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const vm = require('node:vm');

const source = readFileSync(require.resolve('./res/js/locale.js'), 'utf8');
const preferenceKey = 'gopm.language';

// Execute the entire production script with isolated DOM, storage, and navigation.
function node(text = '', attributes = {}) {
    return {
        textContent: text,
        attributes: new Map(Object.entries(attributes)),
        getAttribute(name) { return this.attributes.get(name) ?? null; },
        setAttribute(name, value) { this.attributes.set(name, String(value)); },
    };
}

function fixture({navigator = {languages: ['en-US'], language: 'en-US'},
    storage = new Map(), storageBlocked = false, writesBlocked = false,
    href = 'http://locale.test/manage#apps', nodes = [], confirm = () => true} = {}) {
    const calls = {reads: [], writes: [], confirms: [], navigations: [], selectors: []};
    const label = {hidden: true};
    const listeners = new Map();
    const picker = {
        value: '',
        closest(selector) { assert.equal(selector, 'label'); return label; },
        addEventListener(name, handler) { assert.equal(name, 'change'); listeners.set(name, handler); },
    };
    const location = {
        href, search: new URL(href).search,
        reload() { calls.navigations.push({type: 'reload', href}); },
        replace(url) { calls.navigations.push({type: 'replace', href: String(url)}); },
    };
    const document = {
        documentElement: {lang: 'en'},
        querySelectorAll(selector) {
            calls.selectors.push(selector);
            assert.match(selector, /^\[data-i18n(?:-(?:aria-label|placeholder|data-original-title))?\]$/);
            const attribute = selector.slice(1, -1);
            return nodes.filter(item => item.attributes.has(attribute));
        },
        getElementById(id) { assert.equal(id, 'language-picker'); return picker; },
    };
    const context = vm.createContext({document, navigator, location, URL, URLSearchParams,
        localStorage: {
            getItem(key) {
                calls.reads.push(key);
                if (storageBlocked) throw new Error('Storage unavailable');
                return storage.get(key) ?? null;
            },
            setItem(key, value) {
                if (storageBlocked || writesBlocked) throw new Error('Storage unavailable');
                calls.writes.push([key, value]);
                storage.set(key, value);
            },
        },
        window: {confirm(message) { calls.confirms.push(message); return confirm(message); }},
    });
    vm.runInContext(source, context, {filename: 'res/js/locale.js'});
    const locale = vm.runInContext('gopmLocale', context);
    return {locale, picker, label, document, calls, storage,
        change(value) { picker.value = value; listeners.get('change')(); }};
}

function assertLanguage(f, language, mode) {
    assert.equal(f.locale.language, language);
    f.locale.init();
    assert.equal(f.document.documentElement.lang, language);
    assert.equal(f.picker.value, mode);
    assert.equal(f.label.hidden, false);
}

test('no preference defaults to system mode without writing a preference', () => {
    const f = fixture({navigator: {languages: ['zh-CN'], language: 'en-US'}});
    assertLanguage(f, 'zh-CN', 'system');
    assert.deepEqual(f.calls.reads, [preferenceKey]);
    assert.deepEqual(f.calls.writes, []);
    assert.deepEqual(f.calls.navigations, []);
});

test('system mode selects the first supported navigator language and falls back safely', async t => {
    const cases = [
        ['simplified Chinese', {languages: ['zh-CN']}, 'zh-CN'],
        ['traditional Chinese uses simplified UI', {languages: ['zh-TW']}, 'zh-CN'],
        ['Chinese without region', {languages: ['zh']}, 'zh-CN'],
        ['case insensitive Chinese', {languages: ['ZH-HK']}, 'zh-CN'],
        ['English', {languages: ['en-GB']}, 'en'],
        ['English before Chinese', {languages: ['en-US', 'zh-CN']}, 'en'],
        ['Chinese before English', {languages: ['zh-TW', 'en-US']}, 'zh-CN'],
        ['skip unsupported language', {languages: ['fr-FR', 'zh-CN']}, 'zh-CN'],
        ['unsupported list falls back to English', {languages: ['fr-FR'], language: 'zh-CN'}, 'en'],
        ['empty list falls back to navigator.language', {languages: [], language: 'zh-TW'}, 'zh-CN'],
        ['missing list falls back to navigator.language', {language: 'zh-CN'}, 'zh-CN'],
        ['English fallback language', {language: 'en-US'}, 'en'],
        ['unsupported fallback language', {language: 'ja-JP'}, 'en'],
        ['missing language information', {}, 'en'],
    ];
    for (const [name, navigator, language] of cases) {
        await t.test(name, () => assertLanguage(fixture({navigator}), language, 'system'));
    }
});

test('saved manual preferences override the system and invalid preferences use system', async t => {
    for (const [saved, system, expected, mode] of [
        ['zh-CN', 'en-US', 'zh-CN', 'zh-CN'],
        ['en', 'zh-CN', 'en', 'en'],
        ['system', 'zh-TW', 'zh-CN', 'system'],
        ['fr', 'zh-CN', 'zh-CN', 'system'],
        ['zh-TW', 'en-US', 'en', 'system'],
        ['', 'zh-CN', 'zh-CN', 'system'],
    ]) {
        await t.test(JSON.stringify(saved), () => {
            const f = fixture({storage: new Map([[preferenceKey, saved]]), navigator: {languages: [system]}});
            assertLanguage(f, expected, mode);
            assert.deepEqual(f.calls.writes, []);
        });
    }
});

test('valid URL lang overrides saved preferences; invalid URL lang preserves them', async t => {
    for (const [lang, saved, expected, mode] of [
        ['zh-CN', 'en', 'zh-CN', 'zh-CN'],
        ['en', 'zh-CN', 'en', 'en'],
        ['system', 'en', 'zh-CN', 'system'],
        ['invalid', 'en', 'en', 'en'],
        ['', 'en', 'en', 'en'],
    ]) {
        await t.test(JSON.stringify(lang), () => {
            const f = fixture({href: `http://locale.test/manage?lang=${lang}#apps`,
                storage: new Map([[preferenceKey, saved]]), navigator: {languages: ['zh-TW']}});
            assertLanguage(f, expected, mode);
            assert.deepEqual(f.calls.writes, []);
        });
    }
});

test('blocked storage still permits system detection and URL language override', () => {
    assertLanguage(fixture({storageBlocked: true, navigator: {languages: ['zh-CN']}}), 'zh-CN', 'system');
    assertLanguage(fixture({storageBlocked: true, href: 'http://locale.test/manage?lang=zh-CN'}), 'zh-CN', 'zh-CN');
});

test('init translates marked static text and attributes and preserves unmarked content', () => {
    const title = node('  gopm · Control plane  ', {'data-i18n': ''});
    const button = node('Close', {'data-i18n': '', 'aria-label': 'Close dialog', 'data-i18n-aria-label': ''});
    const placeholder = node('', {placeholder: 'Enter a name.', 'data-i18n-placeholder': ''});
    const tooltip = node('', {'data-original-title': 'Refresh', 'data-i18n-data-original-title': ''});
    const unknown = node('My custom caption', {'data-i18n': ''});
    const program = node('Running');
    const command = node('echo "Restart" && printf "{0}"');
    const log = node('Start\nRunning\nFailed\n');
    const f = fixture({navigator: {languages: ['zh-CN']}, nodes: [title, button, placeholder, tooltip, unknown, program, command, log]});
    f.locale.init();
    assert.equal(title.textContent, 'gopm · 管理控制台');
    assert.equal(button.textContent, '关闭');
    assert.equal(button.getAttribute('aria-label'), '关闭对话框');
    assert.equal(placeholder.getAttribute('placeholder'), '请输入名称。');
    assert.equal(tooltip.getAttribute('data-original-title'), '刷新');
    assert.equal(unknown.textContent, 'My custom caption');
    assert.equal(program.textContent, 'Running');
    assert.equal(command.textContent, 'echo "Restart" && printf "{0}"');
    assert.equal(log.textContent, 'Start\nRunning\nFailed\n');
});

test('English init retains English static labels and accessibility text', () => {
    const label = node('Applications', {'data-i18n': '', 'aria-label': 'Application views', 'data-i18n-aria-label': ''});
    const f = fixture({nodes: [label]});
    f.locale.init();
    assert.equal(label.textContent, 'Applications');
    assert.equal(label.getAttribute('aria-label'), 'Application views');
});

test('switching remembers a manual choice across a fresh page and system mode can be restored', () => {
    const storage = new Map();
    const options = {storage, navigator: {languages: ['zh-TW']}};
    const first = fixture(options);
    first.locale.init();
    first.change('en');
    assert.deepEqual(first.calls.writes, [[preferenceKey, 'en']]);
    assert.deepEqual(first.calls.navigations, [{type: 'reload', href: 'http://locale.test/manage#apps'}]);
    const remembered = fixture(options);
    assertLanguage(remembered, 'en', 'en');
    remembered.change('zh-CN');
    assert.equal(storage.get(preferenceKey), 'zh-CN');
    const chinese = fixture({...options, navigator: {languages: ['en-US']}});
    assertLanguage(chinese, 'zh-CN', 'zh-CN');
    chinese.change('system');
    assert.deepEqual(chinese.calls.writes, [[preferenceKey, 'system']]);
    assert.equal(chinese.calls.navigations.length, 1);
    assertLanguage(fixture({...options, navigator: {languages: ['en-US']}}), 'en', 'system');
    assertLanguage(fixture(options), 'zh-CN', 'system');
});

test('a successful storage write removes URL lang while preserving other parameters and fragment', () => {
    const f = fixture({href: 'http://locale.test/manage?view=all&lang=zh-CN#keys'});
    f.locale.init();
    f.change('en');
    assert.deepEqual(f.calls.writes, [[preferenceKey, 'en']]);
    assert.deepEqual(f.calls.navigations, [{type: 'replace', href: 'http://locale.test/manage?view=all#keys'}]);
    assertLanguage(fixture({storage: f.storage, href: f.calls.navigations[0].href}), 'en', 'en');
});

test('a failed storage write persists the selection through URL, including restoration to system', () => {
    // Reads may work even when writes are blocked (for example when the quota is exhausted).
    const storage = new Map([[preferenceKey, 'en']]);
    const options = {storage, writesBlocked: true, navigator: {languages: ['zh-TW']}};
    const f = fixture({...options, href: 'http://locale.test/manage?view=all#keys'});
    f.locale.init();
    f.change('zh-CN');
    assert.deepEqual(f.calls.navigations, [{type: 'replace', href: 'http://locale.test/manage?view=all&lang=zh-CN#keys'}]);
    assert.equal(storage.get(preferenceKey), 'en');
    const next = fixture({...options, href: f.calls.navigations[0].href});
    assertLanguage(next, 'zh-CN', 'zh-CN');
    next.change('system');
    assert.deepEqual(next.calls.navigations, [{type: 'replace', href: 'http://locale.test/manage?view=all&lang=system#keys'}]);
    assertLanguage(fixture({...options, href: next.calls.navigations[0].href}), 'zh-CN', 'system');
});

test('declining the unsaved-input confirmation restores selection without persistence or navigation', () => {
    let checks = 0;
    const storage = new Map([[preferenceKey, 'zh-CN']]);
    const f = fixture({storage, confirm: () => false});
    f.locale.init({hasUnsavedInput: () => { checks++; return true; }});
    assert.equal(checks, 0, 'init must not inspect unsaved input');
    f.change('en');
    assert.equal(checks, 1);
    assert.deepEqual(f.calls.confirms, ['切换语言会刷新页面并丢弃未保存的输入。是否继续？']);
    assert.equal(f.picker.value, 'zh-CN');
    assert.equal(f.locale.language, 'zh-CN');
    assert.equal(f.document.documentElement.lang, 'zh-CN');
    assert.equal(storage.get(preferenceKey), 'zh-CN');
    assert.deepEqual(f.calls.writes, []);
    assert.deepEqual(f.calls.navigations, []);
});

test('accepting the unsaved-input confirmation permits switching', () => {
    const f = fixture();
    f.locale.init({hasUnsavedInput: () => true});
    f.change('zh-CN');
    assert.deepEqual(f.calls.confirms, ['Switching languages reloads this page and discards unsaved input. Continue?']);
    assert.deepEqual(f.calls.writes, [[preferenceKey, 'zh-CN']]);
    assert.equal(f.calls.navigations.length, 1);
});

test('unchanged or invalid picker values neither inspect inputs nor change preferences', () => {
    const f = fixture();
    f.locale.init({hasUnsavedInput() { assert.fail('unchanged/invalid choice must not inspect inputs'); }});
    f.change('system');
    f.change('invalid');
    assert.deepEqual(f.calls.confirms, []);
    assert.deepEqual(f.calls.writes, []);
    assert.deepEqual(f.calls.navigations, []);
});

test('t translates fixed templates without recursively translating or damaging interpolated data', () => {
    const {t} = fixture({navigator: {languages: ['zh-CN']}}).locale;
    assert.equal(t('Restart'), '重启');
    assert.equal(t('Run {0}', 'Restart'), '运行「Restart」');
    const payload = 'Running / echo "$&" <script> {1}\nFailed 日志';
    assert.equal(t('Run {0}', payload), `运行「${payload}」`);
    assert.equal(t('{0} {1}?', 'Stop', payload), `是否Stop「${payload}」？`);
    assert.equal(t('Job output · {0}', payload), `任务输出 · ${payload}`);
    assert.equal(t('Version {0} · {1}', 0, false), '版本 0 · false');
    assert.equal(t('Version {0} · {1}', 'Running'), '版本 Running · {1}');
    assert.equal(t('Run {0}'), '运行「{0}」');
    assert.equal(t('Restart custom-program?'), 'Restart custom-program?');
    assert.equal(t('echo Running && echo Start\nFailed\n'), 'echo Running && echo Start\nFailed\n');
    assert.equal(t('toString'), 'toString');
    assert.equal(t('__proto__'), '__proto__');
    const english = fixture().locale.t;
    assert.equal(english('Run {0}', payload), `Run ${payload}`);
});

test('native init neither reads nor writes sensitive form values or unmarked program/log content', () => {
    const sensitive = ['password', 'username', 'api-token', 'command', 'environment', 'import-yaml', 'log-output'].map(name => {
        const item = node('', {name});
        for (const property of ['value', 'textContent', 'innerHTML', 'files', 'checked']) {
            Object.defineProperty(item, property, {
                get() { assert.fail(`init read sensitive ${name}.${property}`); },
                set() { assert.fail(`init wrote sensitive ${name}.${property}`); },
            });
        }
        return item;
    });
    const f = fixture({navigator: {languages: ['zh-CN']}, nodes: sensitive});
    assert.doesNotThrow(() => f.locale.init());
    assert.deepEqual(f.calls.reads, [preferenceKey]);
    assert.deepEqual(f.calls.writes, []);
    assert.deepEqual(f.calls.confirms, []);
    assert.deepEqual(f.calls.navigations, []);
    assert.equal(f.picker.value, 'system');
});
