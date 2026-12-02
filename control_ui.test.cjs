'use strict';

const {test} = require('node:test');
const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const vm = require('node:vm');

// 用最小 DOM 适配器执行真实控制器，隔离网络与实际进程操作；布局另用浏览器验收。
function fixture() {
    const nodes = new Map();
    let document;
    class Element {
        constructor(tag = 'div') {
            this.tagName = tag.toUpperCase(); this.children = []; this.parentNode = null;
            this.listeners = new Map(); this.attributes = new Map(); this.dataset = {};
            this.hidden = false; this.disabled = false; this.open = false; this.value = '';
            this.className = ''; this.scrollTop = 0; this.isConnected = true;
            this.elements = {}; this.validityMessage = ''; this.text = '';
            this.classList = {
                add: name => { this.className = [...new Set([...this.className.split(' ').filter(Boolean), name])].join(' '); },
                remove: name => { this.className = this.className.split(' ').filter(item => item !== name).join(' '); },
                toggle: (name, enabled) => { enabled ? this.classList.add(name) : this.classList.remove(name); },
                contains: name => this.className.split(' ').includes(name),
            };
        }
        get textContent() { return this.text + this.children.map(child => child.textContent).join(''); }
        set textContent(value) { this.text = String(value ?? ''); this.children = []; }
        append(...children) {
            for (let child of children) {
                if (!(child instanceof Element)) { const node = new Element('#text'); node.textContent = child; child = node; }
                child.parentNode = this; this.children.push(child);
            }
        }
        prepend(child) { child.remove(); child.parentNode = this; this.children.unshift(child); }
        replaceChildren(...children) { this.children.forEach(child => { child.parentNode = null; }); this.children = []; this.text = ''; this.append(...children); }
        remove() { if (this.parentNode) this.parentNode.children = this.parentNode.children.filter(child => child !== this); this.parentNode = null; }
        setAttribute(name, value) { this.attributes.set(name, String(value)); }
        removeAttribute(name) { this.attributes.delete(name); }
        getAttribute(name) { return this.attributes.get(name); }
        closest(tag) { return this.tagName.toLowerCase() === tag ? this : this.parentNode?.closest(tag); }
        addEventListener(name, listener) { if (!this.listeners.has(name)) this.listeners.set(name, []); this.listeners.get(name).push(listener); }
        async fire(name, values = {}) {
            const event = {target: this, currentTarget: this, preventDefault() {}, ...values};
            await Promise.all((this.listeners.get(name) || []).map(listener => listener(event)));
        }
        focus(options) { document.activeElement = this; this.focusOptions = options; }
        showModal() { assert.equal(this.open, false, 'drawer cannot be shown twice'); this.open = true; }
        close() { this.open = false; void this.fire('close'); }
        reset() { for (const control of Object.values(this.elements)) control.value = ''; }
        setCustomValidity(value) { this.validityMessage = value; }
        scrollIntoView() { throw new Error('opening details must not scroll the application list'); }
        getBoundingClientRect() { return {left: 300, right: 1000, top: 0, bottom: 700}; }
        get childElementCount() { return this.children.length; }
    }
    const get = id => {
        if (!nodes.has(id)) { const node = new Element(); node.id = id; nodes.set(id, node); }
        return nodes.get(id);
    };
    document = {getElementById: get, createElement: tag => new Element(tag),
        createTextNode: text => { const node = new Element('#text'); node.textContent = text; return node; },
        querySelectorAll: () => [], addEventListener() {}, hidden: false, body: new Element('body'), documentElement: new Element('html')};
    document.activeElement = document.body;
    for (const id of ['entry-form', 'password-form']) {
        const form = get(id);
        for (const name of ['username', 'password', 'newPassword']) form.elements[name] = new Element('input');
    }
    get('app-details').hidden = true;
    new Element('label').append(get('language-picker'));
    const streams = [];
    class EventSource {
        constructor(url) { this.url = url; this.closed = false; streams.push(this); }
        addEventListener() {}
        close() { this.closed = true; }
    }
    class FormData {
        constructor(form) {
            this.values = new Map();
            const visit = node => {
                if (node.name && !node.disabled && (node.type !== 'checkbox' || node.checked)) this.values.set(node.name, node.value);
                node.children.forEach(visit);
            };
            visit(form);
        }
        get(name) { return this.values.get(name) ?? null; }
        has(name) { return this.values.has(name); }
    }
    const context = vm.createContext({document, Node: Element, FormData, EventSource, URLSearchParams, TextEncoder, TextDecoder, atob,
        Headers, queueMicrotask, setTimeout, clearTimeout, console,
        window: {addEventListener() {}, scrollY: 880}, location: {hash: '#apps', pathname: '/manage'},
        navigator: {languages: ['en-US'], language: 'en-US'}, history: {replaceState() {}}, crypto: require('node:crypto').webcrypto});
    vm.runInContext(readFileSync(require.resolve('./res/js/locale.js'), 'utf8'), context);
    const source = readFileSync(require.resolve('./res/js/control.js'), 'utf8');
    const boot = source.lastIndexOf('\nrenderExecutions();\nvoid perform(');
    assert.ok(boot > 0);
    vm.runInContext(source.slice(0, boot), context);
    context.fixtureApp = {id: 'alpha', name: 'Alpha', status: 'running', desiredState: 'running',
        capabilities: {historicalLogs: true, logStream: true, jobs: [], actions: ['start', 'stop', 'restart']}};
    context.fixtureApi = async path => {
        if (path.includes('/logs')) return {data: 'first log line\n', hasMore: false, nextCursor: 'next'};
        return {appId: 'alpha', config: {displayName: 'Alpha', command: 'sleep 30', directory: '/', jobs: []}, savedVersion: 1, runningVersion: 1};
    };
    vm.runInContext('api = (...args) => fixtureApi(...args); appList = [fixtureApp]; auth = {authenticated: true};', context);
    const run = code => vm.runInContext(code, context);
    const find = (node, text) => node.children.find(child => child.tagName === 'BUTTON' && child.textContent === text) || node.children.map(child => find(child, text)).find(Boolean);
    return {get, document, streams, context, run, find, Element};
}

test('configuration opens in a modal and closes without moving the list, returning keyboard focus', async () => {
    const f = fixture();
    f.context.trigger = new f.Element('button');
    await f.run("openApp('alpha', 'config', true, trigger)");
    assert.equal(f.get('app-drawer').open, true);
    assert.equal(f.get('app-details').dataset.view, 'config');
    assert.equal(f.document.body.classList.contains('drawer-open'), true);
    assert.ok(f.find(f.get('app-details'), 'Save draft'));
    assert.equal(f.context.window.scrollY, 880);
    await f.run('requestCloseApp()');
    await Promise.resolve();
    assert.equal(f.get('app-drawer').open, false);
    assert.equal(f.get('app-details').children.length, 0);
    assert.equal(f.document.body.classList.contains('drawer-open'), false);
    assert.equal(f.document.activeElement, f.context.trigger);
    assert.equal(f.context.trigger.focusOptions.preventScroll, true);
});

test('logs load inside the drawer and switching to configuration closes the live stream', async () => {
    const f = fixture();
    await f.run("openApp('alpha', 'logs')");
    assert.equal(f.get('app-details').dataset.view, 'logs');
    assert.ok(f.get('app-details').textContent.includes('first log line'));
    await f.find(f.get('app-details'), 'Follow live').fire('click');
    assert.equal(f.streams.length, 1);
    assert.equal(f.streams[0].closed, false);
    await f.run("openApp('alpha', 'config')");
    assert.equal(f.streams[0].closed, true);
    assert.equal(f.get('app-drawer').open, true);
    assert.equal(f.get('app-details').dataset.view, 'config');
});

test('logs preserve split characters across pages and live events when switching encodings', async () => {
    const f = fixture();
    const basePage = (bytes, cursor) => ({data: Buffer.from(bytes).toString('utf8'), dataBase64: Buffer.from(bytes).toString('base64'), nextCursor: cursor, hasMore: true});
    let page = basePage([0xe4, 0xb8], 'utf8-first');
    const requests = [];
    f.context.fixtureApi = async path => {
        requests.push(path);
        if (path.includes('cursor=utf8-first')) return {...basePage([0xad], 'utf8-next'), hasMore: false};
        return page;
    };
    await f.run("openApp('alpha', 'logs')");
    const drawer = f.get('app-details');
    const output = drawer.children.find(node => node.tagName === 'PRE');
    const encoding = drawer.children.find(node => node.classList.contains('app-log-controls')).children.at(-1).children.at(-1);
    assert.equal(encoding.value, 'utf-8');
    assert.equal(output.textContent, '');
    await f.find(drawer, 'Read next page').fire('click');
    assert.equal(output.textContent, '中');
    await f.find(drawer, 'Follow live').fire('click');
    const previous = f.streams[0];

    page = basePage([0xd6], 'gbk-first');
    encoding.value = 'gbk';
    await encoding.fire('change');
    await nextTurn();
    assert.equal(previous.closed, true);
    assert.equal(requests.at(-1).includes('cursor='), false);
    assert.match(f.streams[1].url, /cursor=gbk-first/);
    previous.onmessage({data: JSON.stringify({data: 'obsolete'})});
    f.streams[1].onmessage({data: JSON.stringify(basePage([0xd0, 0xce, 0xc4], 'gbk-next'))});
    // These GBK bytes also form a valid UTF-8 string, so the API omits dataBase64.
    f.streams[1].onmessage({data: JSON.stringify({data: '¡', nextCursor: 'gbk-valid-utf8'})});
    assert.equal(output.textContent, '中文隆');

    page = basePage([0x95, 0x32], 'gb18030-first');
    encoding.value = 'gb18030';
    await encoding.fire('change');
    await nextTurn();
    assert.equal(f.streams[1].closed, true);
    assert.equal(output.textContent, '');
    f.streams[2].onmessage({data: JSON.stringify(basePage([0x82, 0x36], 'gb18030-next'))});
    assert.equal(output.textContent, '𠀀');
    await f.run("openApp('alpha', 'logs')");
    assert.equal(f.streams[2].closed, true);
    assert.equal(drawer.children[0].children.at(-1).children.at(-1).value, 'gb18030');
});

test('following after a failed encoding reload starts from the beginning with the new decoder', async () => {
    const f = fixture();
    await f.run("openApp('alpha', 'logs')");
    const drawer = f.get('app-details');
    const encoding = drawer.children[0].children.at(-1).children.at(-1);
    const output = drawer.children.find(node => node.tagName === 'PRE');
    f.context.fixtureApi = async () => { throw f.run('new APIError(503)'); };
    encoding.value = 'gbk';
    await encoding.fire('change');
    await nextTurn();
    assert.equal(output.textContent, '');
    assert.equal(f.get('app-detail-notice').hidden, false);
    await f.find(drawer, 'Follow live').fire('click');
    assert.doesNotMatch(f.streams[0].url, /cursor=/);
    f.streams[0].onmessage({data: JSON.stringify({dataBase64: '1tDOxA=='})});
    assert.equal(output.textContent, '中文');
});

test('Escape and backdrop close the drawer and release the log stream', async () => {
    for (const method of ['cancel', 'click']) {
        const f = fixture();
        await f.run("openApp('alpha', 'logs')");
        await f.find(f.get('app-details'), 'Follow live').fire('click');
        await f.get('app-drawer').fire(method, {clientX: 100, clientY: 100});
        await new Promise(resolve => setImmediate(resolve));
        assert.equal(f.get('app-drawer').open, false);
        assert.equal(f.streams[0].closed, true);
    }
});

test('a late configuration response cannot reopen or repopulate a closed drawer', async () => {
    const f = fixture();
    let resolve;
    f.context.fixtureApi = () => new Promise(done => { resolve = done; });
    const pending = f.run("openApp('alpha', 'config')");
    await new Promise(done => setImmediate(done));
    f.run('closeApp()');
    resolve({appId: 'alpha', config: {command: 'sleep 30'}});
    await pending;
    assert.equal(f.get('app-drawer').open, false);
    assert.equal(f.get('app-details').children.length, 0);
});

test('unsaved changes can cancel closing or switching tabs, then be deliberately discarded', async () => {
    const f = fixture();
    await f.run("openApp('alpha', 'config')");
    f.run('appDirty = true; confirmAction = async () => false;');
    await f.run('requestCloseApp()');
    await f.run("openApp('alpha', 'logs')");
    assert.equal(f.get('app-drawer').open, true);
    assert.equal(f.get('app-details').dataset.view, 'config');
    f.run('confirmAction = async () => true;');
    await f.run("openApp('alpha', 'logs')");
    assert.equal(f.get('app-details').dataset.view, 'logs');
});

test('loading errors are visible inside the open drawer', async () => {
    const f = fixture();
    f.run("api = async () => { throw new APIError(404, 'Missing application.'); };");
    await f.run("openApp('alpha', 'config')");
    assert.equal(f.get('app-detail-notice').hidden, false);
    assert.equal(f.get('app-detail-notice').textContent, 'Missing application.');
});

test('new-password validation counts Unicode characters and allows seven digits', () => {
    const f = fixture();
    f.context.control = new f.Element('input');
    for (const [value, valid] of [['123456', false], ['1234567', true], ['abcdefg', true], ['🙂'.repeat(6), false], ['🙂'.repeat(7), true]]) {
        f.context.control.value = value;
        f.run('updatePasswordValidity(control)');
        assert.equal(f.context.control.validityMessage === '', valid, value);
    }
    f.context.control.value = 'legacy';
    f.run('updatePasswordValidity(control, false)');
    assert.equal(f.context.control.validityMessage, '');
});

const nextTurn = () => new Promise(resolve => setImmediate(resolve));

test('batch operations list eligible apps, prevent overlapping actions and keep failed apps selected', async () => {
    const f = fixture();
    const alpha = f.context.fixtureApp;
    const beta = {...alpha, id: 'beta', name: 'Beta'};
    const gamma = {...alpha, id: 'gamma', name: 'Gamma', capabilities: {actions: ['stop']}};
    const calls = [];
    f.context.fixtureApi = async (path, options) => {
        if (path === '/apps') return [alpha, beta, gamma];
        calls.push([path, options.headers['Idempotency-Key']]);
        if (path.includes('/beta/')) throw f.run('new APIError(403, "Denied.")');
        return {id: 'record-alpha', appId: 'alpha', action: 'restart', status: 'queued'};
    };
    const restart = f.get('batch-restart');
    restart.textContent = 'Batch restart';
    await f.run('loadApps()');
    const all = f.get('select-all-apps');
    all.checked = true;
    await all.fire('change');
    await restart.fire('click');
    await nextTurn();
    assert.match(f.get('dialog-body').textContent, /Alpha \(alpha\).*Beta \(beta\).*Skipping 1/);
    assert.doesNotMatch(f.get('dialog-body').textContent, /Gamma/);
    assert.equal(f.get('batch-remove').disabled, true);
    await restart.fire('click');
    await f.find(f.get('dialog-body'), 'Batch restart').fire('click');
    await nextTurn();
    assert.deepEqual(calls.map(([path]) => path), ['/apps/alpha/actions/restart', '/apps/beta/actions/restart']);
    assert.ok(calls.every(([, key]) => /^[a-f0-9]{32}$/.test(key)));
    assert.notEqual(calls[0][1], calls[1][1]);
    assert.match(f.get('operations').textContent, /record-alpha/);
    assert.match(f.get('app-batch-results').textContent, /Accepted 1 · Failed 1 · Skipped 1.*Beta \(beta\) — Denied\./);
    assert.equal(f.get('app-selection-count').textContent, '2 selected');
    assert.equal(all.indeterminate, true);
});

test('batch removal uses the confirmed versions, never retries conflicts and refreshes selection', async () => {
    const f = fixture();
    let apps = [
        {...f.context.fixtureApp, savedVersion: 7},
        {...f.context.fixtureApp, id: 'beta', name: 'Beta', savedVersion: 2},
    ];
    const calls = [];
    f.context.fixtureApi = async (path, options) => {
        if (path === '/apps') return apps.slice();
        calls.push([path, options.method, options.body.version]);
        if (path.includes('/alpha/')) throw f.run("Object.assign(new APIError(409), {currentVersion: 8})");
        apps = apps.filter(app => app.id !== 'beta');
    };
    const remove = f.get('batch-remove');
    remove.textContent = 'Batch remove';
    await f.run('loadApps()');
    const all = f.get('select-all-apps');
    all.checked = true;
    await all.fire('change');
    await remove.fire('click');
    await nextTurn();
    apps[0] = {...apps[0], savedVersion: 8};
    await f.run('loadApps()');
    await f.find(f.get('dialog-body'), 'Batch remove').fire('click');
    await nextTurn();
    assert.deepEqual(calls, [['/apps/alpha/config', 'DELETE', 7], ['/apps/beta/config', 'DELETE', 2]]);
    assert.match(f.get('app-batch-results').textContent, /1 removed · 1 failed.*Alpha \(alpha\).*version 8/);
    assert.doesNotMatch(f.get('app-list').textContent, /Beta/);
    assert.equal(f.get('app-selection-count').textContent, '1 selected');
});

test('an expired session stops an in-flight batch and clears the previous session’s state', async () => {
    const f = fixture();
    const alpha = f.context.fixtureApp;
    const beta = {...alpha, id: 'beta', name: 'Beta'};
    const calls = [];
    f.context.fixtureApi = async path => {
        if (path === '/apps') return [alpha, beta];
        calls.push(path);
        f.run('auth = {authenticated: false}; clearManagement();');
        throw f.run('new APIError(401)');
    };
    await f.run('loadApps();');
    const all = f.get('select-all-apps');
    all.checked = true;
    await all.fire('change');
    const stop = f.get('batch-stop');
    stop.textContent = 'Batch stop';
    await stop.fire('click');
    await nextTurn();
    await f.find(f.get('dialog-body'), 'Batch stop').fire('click');
    await nextTurn();
    assert.deepEqual(calls, ['/apps/alpha/actions/stop']);
    assert.equal(f.get('app-batch-results').hidden, true);
    assert.equal(f.get('app-selection-count').textContent, '0 selected');
    assert.equal(f.run('appActionPending'), false);
});

test('removal from the configuration drawer reports failure there and closes after success', async () => {
    const f = fixture();
    const version = 4;
    let removed = false;
    let attempts = 0;
    f.context.fixtureApi = async (path, options) => {
        if (path === '/apps') return removed ? [] : [f.context.fixtureApp];
        if (options?.method !== 'DELETE') return {appId: 'alpha', config: {command: 'sleep 30'}, savedVersion: version};
        assert.equal(path, '/apps/alpha/config');
        assert.equal(options.body.version, version);
        if (++attempts === 1) throw f.run('new APIError(403, "Denied.")');
        removed = true;
    };
    await f.run("openApp('alpha', 'config')");
    for (const shouldClose of [false, true]) {
        const pending = f.find(f.get('app-details'), 'Remove application').fire('click');
        await nextTurn();
        await f.find(f.get('dialog-body'), 'Remove application').fire('click');
        await pending;
        assert.equal(f.get('app-drawer').open, !shouldClose);
        if (!shouldClose) assert.equal(f.get('app-detail-notice').textContent, 'Denied.');
    }
    assert.equal(f.get('notice').textContent, 'Application removed.');
});

test('list removal closes a drawer opened for the same application while deletion was pending', async () => {
    const f = fixture();
    const app = {...f.context.fixtureApp, savedVersion: 1};
    let finishDelete;
    let removed = false;
    f.context.fixtureApi = async (path, options) => {
        if (path === '/apps') return removed ? [] : [app];
        if (options?.method !== 'DELETE') return {appId: 'alpha', config: {command: 'sleep 30'}, savedVersion: 1};
        await new Promise(resolve => { finishDelete = resolve; });
        removed = true;
    };
    await f.run('loadApps()');
    const pending = f.find(f.get('app-list'), 'Remove application').fire('click');
    await nextTurn();
    await f.find(f.get('dialog-body'), 'Remove application').fire('click');
    await nextTurn();
    await f.run("openApp('alpha', 'config')");
    assert.equal(f.get('app-drawer').open, true);
    finishDelete();
    await pending;
    assert.equal(f.get('app-drawer').open, false);
    assert.equal(f.get('app-details').children.length, 0);
});
