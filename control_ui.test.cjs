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
        get firstElementChild() { return this.children[0]; }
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
        delete(name) { this.values.delete(name); }
        [Symbol.iterator]() { return this.values[Symbol.iterator](); }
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
    const requestAPI = context.api;
    vm.runInContext('api = (...args) => fixtureApi(...args); appList = [fixtureApp]; auth = {authenticated: true};', context);
    const run = code => vm.runInContext(code, context);
    const find = (node, text) => node.children.find(child => child.tagName === 'BUTTON' && child.textContent === text) || node.children.map(child => find(child, text)).find(Boolean);
    return {get, document, streams, context, run, find, Element, requestAPI};
}

test('factory credential instructions appear on sign-in even when default login is unavailable', () => {
    const f = fixture();
    f.run('auth = {protected: true, defaultCredentials: true}; displayAuth();');
    assert.equal(f.get('default-credentials').hidden, false);

    f.run('auth = {protected: true, defaultCredentials: false}; displayAuth();');
    assert.equal(f.get('default-credentials').hidden, false);

    f.run('auth = {protected: false}; displayAuth();');
    assert.equal(f.get('default-credentials').hidden, true);
    assert.equal(f.get('entry-form').hidden, true);

    f.run("location.pathname = '/login'; auth = {authenticated: true, local: true}; displayAuth();");
    assert.equal(f.get('entry-form').dataset.mode, 'setup');
    assert.equal(f.get('default-credentials').hidden, true);
});

test('sign-in tells the user how to resolve a forbidden response', async t => {
    const cases = [
        ['default password requires local login', 'The default password only works on the host running gopm. Open the console at localhost or 127.0.0.1 and change the password under Security before signing in remotely.'],
        ['invalid request origin', 'The sign-in address did not match the address received by gopm. Open the console directly or check that your reverse proxy preserves the original Host header.'],
        ['unrecognized refusal', 'Sign-in was blocked. Open the gopm console directly and try again.'],
    ];
    for (const [detail, expected] of cases) {
        await t.test(detail, async () => {
            const f = fixture();
            f.context.api = f.requestAPI;
            const requests = [];
            f.context.fetch = async (path, options) => {
                requests.push([path, options.method]);
                return new Response(`${detail}\n`, {status: 403, headers: {'Content-Type': 'text/plain; charset=utf-8'}});
            };
            f.run('auth = {protected: true}; displayAuth();');
            const form = f.get('entry-form');
            const password = form.elements.password;
            password.name = 'password';
            password.value = 'fixture-password';
            form.append(password);
            await form.fire('submit', {submitter: f.get('entry-submit')});
            await new Promise(resolve => setImmediate(resolve));
            assert.deepEqual(requests, [['/api/v1/auth/login', 'POST']]);
            assert.equal(f.get('notice').textContent, expected);
            assert.equal(password.value, '');
        });
    }
});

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

test('page links resolve to one section and preserve legacy top-level hashes', async () => {
    const f = fixture();
    f.context.fixtureApi = async () => [];
    for (const [hash, page, active, inactive] of [
        ['#apps/activity', 'apps', 'activity', 'registry'],
        ['#settings/updates', 'settings', 'updates', 'general'],
        ['#security/audit', 'security', 'audit', 'account'],
        ['#backup/export', 'backup', 'export', 'import'],
        ['#backup', 'backup', 'import', 'export'],
        ['#backup/missing', 'backup', 'import', 'export'],
    ]) {
        f.context.location.hash = hash;
        f.run('showPage()');
        assert.equal(f.get(`page-${page}`).hidden, false);
        assert.equal(f.get(`section-${page}-${active}`).hidden, false);
        assert.equal(f.get(`section-${page}-${inactive}`).hidden, true);
        assert.equal(f.get(`tab-${page}-${active}`).getAttribute('aria-current'), 'page');
    }
    await new Promise(resolve => setImmediate(resolve));
});

test('settings tabs save independently and keep other drafts on the latest saved version', async () => {
    const f = fixture();
    let settings = {version: 7, name: 'original', address: '127.0.0.1:11313', allowRemote: false};
    const requests = [];
    f.context.fixtureApi = async (path, options) => {
        assert.equal(path, '/settings');
        if (!options) return settings;
        requests.push(JSON.parse(JSON.stringify(options.body)));
        settings = {...settings, ...options.body, version: settings.version + 1};
        return settings;
    };
    f.run("location.hash = '#settings'; showPage();");
    await new Promise(resolve => setImmediate(resolve));
    const general = f.get('settings-general-form').firstElementChild;
    const network = f.get('settings-network-form').firstElementChild;
    const name = general.firstElementChild.children[1].children.find(control => control.name === 'name');
    const address = network.firstElementChild.children[1].children.find(control => control.name === 'address');
    address.value = '';
    await network.fire('input');
    f.run("location.hash = '#settings/network'; showPage(); location.hash = '#settings/general'; showPage();");
    name.value = 'updated';
    await general.fire('input');
    await general.fire('submit', {submitter: f.find(general, 'Save settings')});
    await new Promise(resolve => setImmediate(resolve));
    assert.deepEqual(requests, [{version: 7, name: 'updated'}]);
    assert.equal(f.get('settings-network-form').firstElementChild, network);
    assert.equal(address.value, '');
    assert.equal(f.run('hasSettingsDraft()'), true);

    f.run("location.hash = '#settings/network'; showPage();");
    address.value = '127.0.0.1:18083';
    await network.fire('submit', {submitter: f.find(network, 'Save settings')});
    await new Promise(resolve => setImmediate(resolve));
    assert.deepEqual(requests[1], {version: 8, address: '127.0.0.1:18083', allowRemote: false});
    assert.equal(f.run('hasSettingsDraft()'), false);
});

test('app configuration keeps controls mounted and reveals an invalid field in another tab', async () => {
    const f = fixture();
    await f.run("openApp('alpha', 'config')");
    const form = f.get('app-details').children.find(node => node.tagName === 'FORM');
    const [tabs, process, environment] = form.children;
    const [processTab, environmentTab] = tabs.children;
    const field = process.firstElementChild.children.flatMap(label => label.children).find(control => control.name === 'command');
    field.value = 'sleep 60';
    await tabs.fire('keydown', {target: processTab, key: 'ArrowRight'});
    assert.equal(f.document.activeElement, environmentTab);
    assert.equal(process.hidden, true);
    assert.equal(environment.hidden, false);
    assert.equal(environmentTab.getAttribute('aria-selected'), 'true');
    await form.fire('invalid', {target: field});
    assert.equal(process.hidden, false);
    assert.equal(environment.hidden, true);
    assert.equal(field.value, 'sleep 60');
});

test('host processes open from the hash, default to external processes and paginate filtered results', async () => {
    const f = fixture();
    const external = Array.from({length: 55}, (_, index) => ({pid: 100 + index, name: `External worker ${index}`, managed: false}));
    const protectedProcess = {pid: 300, name: 'gopm', startedAt: 1750000000000, managed: true, canStop: true};
    f.context.fixtureApi = async path => {
        assert.equal(path, '/host/processes');
        return {processes: [protectedProcess, ...external], partial: true};
    };
    f.run("location.hash = '#processes'; showPage();");
    await nextTurn();
    const results = f.get('processes-results');
    const rows = () => results.children[0].children[0].children[1].children;
    assert.equal(f.get('page-processes').hidden, false);
    assert.equal(f.get('page-ports').hidden, true);
    assert.equal(rows().length, 50);
    assert.match(f.get('processes-notice').textContent, /may be incomplete/);
    assert.equal(f.get('processes-range').textContent, 'Showing 1–50 of 55');
    await f.get('processes-next').fire('click');
    assert.equal(rows().length, 5);
    assert.equal(f.get('processes-range').textContent, 'Showing 51–55 of 55');
    assert.equal(f.get('processes-next').disabled, true);

    const search = f.get('search-processes');
    search.value = '300';
    await search.fire('input');
    assert.match(results.textContent, /No processes match/);
    const filter = f.get('include-managed-processes');
    filter.checked = true;
    await filter.fire('change');
    assert.equal(rows().length, 1);
    assert.match(results.textContent, /gopm.*Protected by gopm/);
    assert.equal(f.find(results, 'Stop'), undefined);

    search.value = 'EXTERNAL WORKER 54';
    await search.fire('input');
    assert.match(results.textContent, /154.*External worker 54/);
    assert.equal(f.get('processes-range').textContent, 'Showing 1–1 of 1');
});

test('listening ports show missing ownership and filter address, port, PID and name by protocol', async () => {
    const f = fixture();
    let fail = false;
    f.context.fixtureApi = async path => {
        assert.equal(path, '/host/ports');
        if (fail) throw f.run('new APIError(503)');
        return {ports: [
            {protocol: 'tcp', family: 'ipv6', address: '::1', port: 8080, pid: 234, name: 'alpha'},
            {protocol: 'udp', family: 'ipv4', address: '0.0.0.0', port: 53, pid: 0},
        ], partial: true};
    };
    f.run("location.hash = '#ports'; showPage();");
    await nextTurn();
    const results = f.get('ports-results');
    assert.match(results.textContent, /TCPIPv6::18080234alpha/);
    assert.match(results.textContent, /UDPIPv40\.0\.0\.053—Unknown owner/);
    assert.match(f.get('ports-notice').textContent, /may be incomplete/);
    const search = f.get('search-ports');
    for (const query of ['::1', '8080', '234', 'ALPHA']) {
        search.value = query;
        await search.fire('input');
        assert.match(results.textContent, /alpha/);
        assert.doesNotMatch(results.textContent, /Unknown owner/);
    }
    const protocol = f.get('ports-protocol');
    protocol.value = 'udp';
    await protocol.fire('change');
    assert.match(results.textContent, /No listening ports match/);
    search.value = '53';
    await search.fire('input');
    assert.match(results.textContent, /Unknown owner/);
    fail = true;
    await f.get('refresh-ports').fire('click');
    assert.equal(results.children.length, 0);
    assert.equal(f.get('ports-notice').classList.contains('error'), true);
    assert.match(f.get('ports-notice').textContent, /temporarily unavailable/);
});

test('stopping an external process requires confirmation and password verification and sends its start time', async () => {
    const f = fixture();
    const process = {pid: 876, parentPid: 75, name: 'editor', startedAt: 1750000000123, memoryBytes: 2048, managed: false, canStop: true};
    const requests = [];
    let recent = false;
    f.context.fixtureApi = async (path, options) => {
        requests.push([path, options?.method, JSON.stringify(options?.body)]);
        if (path === '/host/processes') return {processes: [process, {...process, pid: 877, startedAt: undefined}], partial: false};
        if (path === '/auth/status') return {authenticated: true, protected: true, recent};
        if (path === '/auth/reauthenticate') recent = true;
    };
    f.run("location.hash = '#processes'; showPage();");
    await nextTurn();
    const results = f.get('processes-results');
    const stop = f.find(results, 'Stop');
    assert.equal(stop.getAttribute('aria-label'), 'Stop editor (PID 876)');
    const rows = results.children[0].children[0].children[1].children;
    assert.equal(f.find(rows[1], 'Stop'), undefined);

    const dialog = f.get('dialog-body');
    let pending = stop.fire('click');
    await nextTurn();
    assert.match(dialog.textContent, /editor \(PID 876\).*On Windows, the process is terminated immediately.*On Unix/);
    await f.find(dialog, 'Cancel').fire('click');
    await pending;
    assert.equal(requests.length, 1);

    pending = stop.fire('click');
    await nextTurn();
    await f.find(dialog, 'Stop process').fire('click');
    await nextTurn();
    assert.equal(f.get('dialog-title').textContent, 'Verify your password');
    assert.deepEqual(requests.map(([path]) => path), ['/host/processes', '/auth/status']);
    const form = dialog.children[0];
    form.children[0].children.at(-1).value = 'valid-password';
    await form.fire('submit', {submitter: f.find(form, 'Verify password')});
    await pending;
    assert.deepEqual(requests.map(([path]) => path), ['/host/processes', '/auth/status', '/auth/reauthenticate',
        '/auth/status', '/host/processes/876/stop', '/host/processes']);
    assert.deepEqual(requests[4], ['/host/processes/876/stop', 'POST', '{"startedAt":1750000000123}']);
    assert.equal(f.get('process-stop-notice').textContent, 'Stop requested for editor (PID 876).');
});

test('process stop failures show specific errors and never retry the POST', async () => {
    const f = fixture();
    let status;
    let attempts = 0;
    f.context.fixtureApi = async path => {
        if (path === '/host/processes') return {processes: [{pid: 654, canStop: true, startedAt: 1750000000123}], partial: false};
        if (path === '/auth/status') return {authenticated: true, protected: true, recent: true};
        attempts++;
        throw f.run(`new APIError(${status})`);
    };
    f.run("location.hash = '#processes'; showPage();");
    await nextTurn();
    const notice = f.get('process-stop-notice');
    const dialog = f.get('dialog-body');
    for (const [code, expected] of [[409, /exited, changed, or is protected/], [403, /requires permission or recent/], [503, /unavailable on this host/]]) {
        status = code;
        const pending = f.find(f.get('processes-results'), 'Stop').fire('click');
        await nextTurn();
        assert.match(dialog.textContent, /Unknown \(PID 654\)/);
        await f.find(dialog, 'Stop process').fire('click');
        await pending;
        assert.equal(notice.classList.contains('error'), true);
        assert.match(notice.textContent, expected);
    }
    assert.equal(attempts, 3);
});

test('logout clears both host views and discards late results and errors', async () => {
    const f = fixture();
    const deferred = new Map();
    f.context.fixtureApi = async path => {
        if (path === '/auth/logout') return;
        return new Promise((resolve, reject) => deferred.set(path, {resolve, reject}));
    };
    f.run("location.hash = '#processes'; showPage(); location.hash = '#ports'; showPage();");
    f.get('search-processes').value = 'old process';
    f.get('include-managed-processes').checked = true;
    f.get('search-ports').value = 'old port';
    f.get('ports-protocol').value = 'tcp';
    await f.get('logout').fire('click');
    await nextTurn();
    deferred.get('/host/processes').resolve({processes: [{pid: 123, name: 'old process'}], partial: true});
    deferred.get('/host/ports').reject(f.run('new APIError(503)'));
    await nextTurn();
    assert.equal(f.get('workspace').hidden, true);
    for (const kind of ['processes', 'ports']) {
        assert.equal(f.get(`${kind}-results`).children.length, 0);
        assert.equal(f.get(`${kind}-notice`).hidden, true);
        assert.equal(f.get(`search-${kind}`).value, '');
        assert.equal(f.get(`refresh-${kind}`).disabled, false);
    }
    assert.equal(f.get('include-managed-processes').checked, false);
    assert.equal(f.get('ports-protocol').value, '');
});

test('logout during a stop permission check discards the old auth status and does not send a stop request', async () => {
    const f = fixture();
    const calls = [];
    let finishAuth;
    f.context.fixtureApi = async path => {
        calls.push(path);
        if (path === '/host/processes') return {processes: [{pid: 123, name: 'worker', canStop: true, startedAt: 1750000000123}]};
        if (path === '/auth/status') return new Promise(resolve => { finishAuth = resolve; });
    };
    f.run("location.hash = '#processes'; showPage();");
    await nextTurn();
    const pending = f.find(f.get('processes-results'), 'Stop').fire('click');
    await nextTurn();
    await f.find(f.get('dialog-body'), 'Stop process').fire('click');
    await nextTurn();
    await f.get('logout').fire('click');
    await nextTurn();
    finishAuth({protected: true, authenticated: true, recent: true});
    await pending;
    assert.deepEqual(calls, ['/host/processes', '/auth/status', '/auth/logout']);
    assert.equal(f.run('Boolean(auth.authenticated)'), false);
    assert.equal(f.get('process-stop-notice').hidden, true);
    assert.equal(f.get('processes-results').children.length, 0);
});
