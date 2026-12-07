'use strict';

const {language, t} = gopmLocale;
const controlURL = (path, hash = '') => path + location.search + hash;
const apiRoot = '/api/v1';
const byId = id => document.getElementById(id);
const pathPart = value => encodeURIComponent(value);
const appPath = id => `/apps/${pathPart(id)}`;
const keyPath = id => `/keys/${pathPart(id)}`;
const lines = value => value.split(/\r?\n/).map(line => line.trim()).filter(Boolean);
const capitalized = value => value ? value[0].toUpperCase() + value.slice(1) : 'Unknown';
const displayEnum = value => t(capitalized(value?.replaceAll('_', ' ')));
const pages = new Set(['apps', 'processes', 'ports', 'settings', 'security', 'keys', 'backup']);
const pageSections = {
    apps: ['registry', 'activity'],
    settings: ['general', 'network', 'logging', 'notifications', 'updates'],
    security: ['account', 'sessions', 'audit'],
    backup: ['import', 'export'],
};
const settingsGroups = ['general', 'network', 'logging', 'notifications'];
const settingsFormTarget = group => byId(`settings-${group}-form`);
const hasSettingsDraft = () => settingsGroups.some(group => settingsFormTarget(group).firstElementChild?.dataset.edited);
const scopes = ['apps:read', 'apps:operate', 'logs:read', 'apps:configure', 'apps:register', 'jobs:run', 'instance:operate'];
const terminalStates = new Set(['succeeded', 'failed', 'interrupted', 'cancelled', 'canceled', 'timed_out']);
const statusClasses = {
    running: 'good', active: 'good', succeeded: 'good', pending: 'warn', queued: 'warn', stopping: 'warn',
    'retry wait': 'warn', expired: 'warn', fatal: 'bad', failed: 'bad', revoked: 'bad', interrupted: 'bad',
};

let auth = {};
let page = '';
let appList = [];
let appsLoad = 0;
let appActionPending = false;
const selectedApps = new Set();
const appRows = new Map();
const lifecycleActions = ['start', 'stop', 'restart'];
const batchButtons = new Map([...lifecycleActions, 'remove'].map(action => [action, byId(`batch-${action}`)]));
let appView = 0;
let settingsLoad = 0;
let settingsData;
let updates;
let keysLoad = 0;
let importGeneration = 0;
let importPlan = null;
let executionTimer;
let stopLogStream;
let dialogQueue = Promise.resolve();
let executionLoading = false;
let sessionRecovery;
let managementVersion = 0;
let appReturnFocus;
let appDirty = false;
const executions = new Map();

function element(tag, text, className) {
    const node = document.createElement(tag);
    if (text !== undefined && text !== null) node.textContent = String(text);
    if (className) node.className = className;
    return node;
}

function button(text, handler, className) {
    const node = element('button', text, className);
    node.type = 'button';
    if (handler) node.addEventListener('click', () => perform(node, () => handler(node)));
    return node;
}

function submitButton(text, className = 'primary') {
    const node = button(text, null, className);
    node.type = 'submit';
    return node;
}

function field(label, input, hint) {
    const wrap = element('label');
    wrap.append(document.createTextNode(label), input);
    if (hint) wrap.append(element('small', hint, 'muted'));
    return wrap;
}

function input(name, value = '', options = {}) {
    const node = element('input');
    node.name = name;
    Object.assign(node, options);
    node.value = value ?? '';
    return node;
}

function textarea(name, value = '', rows = 3) {
    const node = element('textarea');
    node.name = name;
    node.value = value ?? '';
    node.rows = rows;
    node.spellcheck = false;
    return node;
}

function select(name, choices, value) {
    const node = element('select');
    node.name = name;
    for (const [key, text] of choices) {
        const option = element('option', text);
        option.value = key;
        node.append(option);
    }
    node.value = value;
    return node;
}

function checkbox(name, text, checked, value = 'on') {
    const control = input(name, value, {type: 'checkbox', checked: Boolean(checked)});
    const label = field(text, control);
    label.className = 'checkbox';
    label.prepend(control);
    return label;
}

function group(title, className = 'stack') {
    const node = element('fieldset', null, className);
    node.append(element('legend', title));
    return node;
}

function actionBar(...controls) {
    const actions = element('div', null, 'actions');
    actions.append(...controls);
    return actions;
}

function badge(value) {
    return element('span', displayEnum(value), `badge ${Object.hasOwn(statusClasses, value) ? statusClasses[value] : ''}`);
}

function labeledValue(label, value) {
    return element('span', `${label} ${value ?? '—'}`);
}

function dateText(value) {
    const date = new Date(value);
    return value && Number.isFinite(date.getTime()) && date.getUTCFullYear() > 1 ? date.toLocaleString(language) : '—';
}

function empty(target, message) {
    target.replaceChildren(element('p', message, 'empty'));
}

function noticeTarget() {
    return byId('app-drawer').open ? byId('app-detail-notice') : byId('notice');
}

function message(text = '', error = false, target = noticeTarget()) {
    target.textContent = text;
    target.classList.toggle('error', error);
    target.hidden = !text;
}

const statusMessages = {
    400: t('The server rejected these values. Check the fields and try again.'),
    401: t('Your session has ended. Sign in to continue.'),
    403: t('This action requires permission or recent password verification.'),
    404: t('This resource or feature is unavailable on this instance.'),
    405: t('This action is unavailable on this instance.'),
    409: t('The resource changed or conflicts with the current configuration.'),
    413: t('The request exceeds the server size limit.'),
    422: t('The server could not apply these values. Check the fields and try again.'),
    429: t('The server is limiting requests. Wait and try again.'),
    503: t('The instance is temporarily unavailable. Try again shortly.'),
};

const loginForbiddenMessages = new Map([
    ['default password requires local login', t('The default password only works on the host running gopm. Open the console at localhost or 127.0.0.1 and change the password under Security before signing in remotely.')],
    ['invalid request origin', t('The sign-in address did not match the address received by gopm. Open the console directly or check that your reverse proxy preserves the original Host header.')],
]);

class APIError extends Error {
    constructor(status, safeMessage) {
        super(safeMessage || statusMessages[status] || t('The request failed. Try again shortly.'));
        this.status = status;
    }
}

async function api(path, {method = 'GET', body, jsonBody = JSON.stringify(body), headers = {}, format = 'json', recover = true} = {}) {
    const generation = managementVersion;
    const requestHeaders = new Headers(headers);
    if (method !== 'GET' && auth.csrf) requestHeaders.set('X-CSRF-Token', auth.csrf);
    if (jsonBody !== undefined) requestHeaders.set('Content-Type', 'application/json');
    let response;
    try {
        response = await fetch(apiRoot + path, {
            method, headers: requestHeaders, cache: 'no-store', credentials: 'same-origin', redirect: 'error',
            body: jsonBody,
        });
    } catch {
        throw new APIError(0, t('Could not connect to gopm. Check the connection and try again.'));
    }
    if (!response.ok) {
        if (response.status === 401 && recover && auth.authenticated && generation === managementVersion) await recoverSession();
        const contentType = response.headers.get('Content-Type');
        const payload = contentType?.includes('application/json') ? await response.json().catch(() => ({})) : {};
        let safeMessage = safeDetail(payload?.error);
        if (path === '/auth/login' && method === 'POST' && response.status === 403) {
            const detail = contentType?.split(';', 1)[0] === 'text/plain' ? await response.text().catch(() => '') : '';
            safeMessage = loginForbiddenMessages.get(detail.trim()) || t('Sign-in was blocked. Open the gopm console directly and try again.');
        }
        const error = new APIError(response.status, safeMessage);
        if (Number.isSafeInteger(payload?.version)) error.currentVersion = payload.version;
        if (payload?.applyStatus === 'failed') error.applyFailed = safeDetail(payload.applyError, t('The configuration was saved, but could not be applied.'));
        throw error;
    }
    if (response.status === 204) return undefined;
    if (format === 'blob') return response.blob();
    if (format === 'text') return response.text();
    if (format === 'none') return undefined;
    try {
        return await response.json();
    } catch {
        throw new APIError(0, t('gopm returned an unexpected response.'));
    }
}

async function perform(control, task, target) {
    if (control?.disabled) return;
    if (control) control.disabled = true;
    message('', false, target);
    try {
        await task();
    } catch (error) {
        message(error instanceof APIError ? error.message : t('The action could not be completed.'), true, target);
    } finally {
        if (control) control.disabled = false;
    }
}

function onSubmit(form, task, target) {
    let pending = false;
    form.addEventListener('submit', event => {
        event.preventDefault();
        if (pending) return;
        pending = true;
        const values = new FormData(form);
        void perform(event.submitter || form.querySelector('button[type="submit"]'), () => task(values, event), target)
            .finally(() => { pending = false; });
    });
}

const dialog = byId('dialog');
const appDrawer = byId('app-drawer');
byId('close-dialog').addEventListener('click', () => dialog.close());
byId('close-app').addEventListener('click', event => void perform(event.currentTarget, requestCloseApp));
appDrawer.addEventListener('close', closeApp);
appDrawer.addEventListener('cancel', event => {
    event.preventDefault();
    void perform(null, requestCloseApp);
});
appDrawer.addEventListener('click', event => {
    if (event.target !== appDrawer) return;
    const rect = appDrawer.getBoundingClientRect();
    if (event.clientX < rect.left || event.clientX > rect.right || event.clientY < rect.top || event.clientY > rect.bottom) {
        void perform(null, requestCloseApp);
    }
});

function showDialog(title, build) {
    const generation = managementVersion;
    const next = dialogQueue.then(() => {
        if (generation !== managementVersion) return undefined;
        const target = byId('dialog-notice');
        const body = byId('dialog-body');
        byId('dialog-title').textContent = title;
        message('', false, target);
        return new Promise(resolve => {
            let active = true;
            let result;
            const finish = value => {
                if (!active || !dialog.open) return;
                result = value;
                dialog.close();
            };
            body.replaceChildren(build(finish, target));
            dialog.addEventListener('close', () => {
                active = false;
                body.replaceChildren();
                message('', false, target);
                resolve(result);
            }, {once: true});
            dialog.showModal();
        });
    });
    dialogQueue = next.catch(() => undefined);
    return next;
}

function confirmAction(title, text, label, danger = false, items = [], note = '') {
    return showDialog(title, finish => {
        const content = element('div', null, 'stack');
        content.append(element('p', text));
        if (items.length) {
            const list = element('ul', null, 'app-confirm-list');
            for (const item of items) list.append(element('li', item));
            content.append(list);
        }
        if (note) content.append(element('p', note, 'muted'));
        content.append(actionBar(
            button(t('Cancel'), () => finish(false)),
            button(label, () => finish(true), danger ? 'danger' : 'primary'),
        ));
        return content;
    });
}

async function refreshAuth() {
    const generation = managementVersion;
    const status = await api('/auth/status', {recover: false});
    if (generation !== managementVersion) return auth;
    auth = status;
    if (auth.authenticated && updates && !byId('workspace').hidden) startUpdateCheck();
    return auth;
}

function clearManagement() {
    closeApp();
    managementVersion++;
    auditLoad++;
    appsLoad++;
    appView++;
    settingsLoad++;
    settingsData = undefined;
    page = '';
    keysLoad++;
    clearHostViews();
    appList = [];
    appActionPending = false;
    selectedApps.clear();
    appRows.clear();
    updateAppSelection();
    byId('app-batch-results').replaceChildren();
    byId('app-batch-results').hidden = true;
    stopLogStream?.();
    executions.clear();
    clearTimeout(executionTimer);
    importPlan = null;
    updates = undefined;
    renderUpdate();
    byId('import-form').reset();
    byId('password-form').reset();
    for (const id of ['app-list', 'app-details', 'operations', 'listener-status', 'keys-content', 'audit-entries']) byId(id).replaceChildren();
    for (const group of settingsGroups) settingsFormTarget(group).replaceChildren();
    invalidateImport();
    byId('app-details').hidden = true;
    for (const id of ['count-apps', 'count-running', 'count-stopped', 'count-other']) byId(id).textContent = '—';
    renderExecutions();
    if (dialog.open) dialog.close();
}

function updatePasswordValidity(control, enforce = true) {
    const tooShort = enforce && control.value && Array.from(control.value).length < 7;
    control.setCustomValidity(tooShort ? t('Use at least 7 characters.') : '');
}

byId('entry-form').elements.password.addEventListener('input', event => {
    updatePasswordValidity(event.target, byId('entry-form').dataset.mode === 'setup');
});
byId('password-form').elements.newPassword.addEventListener('input', event => updatePasswordValidity(event.target));

function entry(mode) {
    const setup = mode === 'setup';
    const form = byId('entry-form');
    form.reset();
    form.dataset.mode = mode;
    form.elements.password.autocomplete = setup ? 'new-password' : 'current-password';
    form.elements.password.minLength = setup ? 7 : 0;
    updatePasswordValidity(form.elements.password, setup);
    byId('entry-title').textContent = setup ? t('Set up an administrator') : t('Sign in');
    byId('entry-description').textContent = setup ? t('Use at least 7 characters. Numbers alone are fine. Creating the account enables protection immediately.') : t('Enter your gopm administrator credentials.');
    byId('entry-submit').textContent = setup ? t('Create administrator') : t('Sign in');
    byId('default-credentials').hidden = setup || !auth.protected;
    byId('entry').hidden = false;
    byId('workspace').hidden = true;
    form.elements.username.focus();
}

function displayAuth() {
    byId('loading').hidden = true;
    byId('identity').hidden = !auth.authenticated;
    const mode = byId('mode');
    mode.textContent = auth.protected ? t('Protected') : t('Local access');
    mode.className = `badge ${auth.protected ? 'good' : 'warn'}`;
    byId('username').textContent = auth.username || '';
    byId('logout').hidden = !auth.protected || !auth.authenticated;
    byId('local-security').hidden = !auth.local;
    byId('protected-security').hidden = !auth.protected || !auth.authenticated;
    byId('tab-security-sessions').hidden = !auth.protected;
    if (!auth.authenticated) {
        clearManagement();
        entry('login');
        byId('entry-form').hidden = !auth.protected;
        if (!auth.protected) {
            byId('entry-title').textContent = t('Local access required');
            byId('entry-description').textContent = t('Open gopm on the host to configure an administrator.');
        }
        return;
    }
    byId('entry-form').hidden = false;
    if (location.pathname === '/login' && auth.local) {
        entry('setup');
        return;
    }
    if (location.pathname === '/login') history.replaceState(null, '', controlURL('/manage', location.hash));
    byId('entry').hidden = true;
    byId('workspace').hidden = false;
    byId('password-form').elements.username.value = auth.username || '';
    showPage();
    startUpdateCheck();
}

async function recoverSession() {
    const generation = managementVersion;
    const session = auth.csrf;
    if (sessionRecovery?.generation === generation && sessionRecovery.session === session) return sessionRecovery.promise;

    const recovery = {generation, session};
    sessionRecovery = recovery;
    recovery.promise = api('/auth/status', {recover: false}).catch(() => ({protected: true})).then(status => {
        if (generation !== managementVersion || auth.csrf !== session) return;
        auth = status;
        if (!auth.authenticated || auth.csrf !== session) displayAuth();
    }).finally(() => {
        if (sessionRecovery === recovery) sessionRecovery = undefined;
    });
    return recovery.promise;
}

async function requireRecent() {
    const generation = managementVersion;
    await refreshAuth();
    if (generation !== managementVersion) return false;
    if (!auth.authenticated) {
        displayAuth();
        throw new APIError(401);
    }
    if (auth.recent) return true;
    return showDialog(t('Verify your password'), (finish, target) => {
        const form = element('form', null, 'stack');
        form.append(field(t('Current password'), input('password', '', {type: 'password', autocomplete: 'current-password', required: true, maxLength: 512})), submitButton(t('Verify password')));
        onSubmit(form, async values => {
            try {
                await api('/auth/reauthenticate', {method: 'POST', body: {password: values.get('password')}});
            } catch (error) {
                if (error.status === 403) throw new APIError(403, t('Password verification failed. Check your password and try again.'));
                throw error;
            } finally {
                form.reset();
                values.delete('password');
            }
            if (generation !== managementVersion) return;
            await refreshAuth();
            if (generation === managementVersion) finish(Boolean(auth.authenticated));
        }, target);
        return form;
    });
}

onSubmit(byId('entry-form'), async values => {
    const form = byId('entry-form');
    const mode = form.dataset.mode;
    try {
        await api(`/auth/${mode}`, {method: 'POST', body: Object.fromEntries(values), recover: false});
    } catch (error) {
        if (mode === 'login' && error.status === 401) throw new APIError(401, t('Username or password is incorrect.'));
        if (mode === 'setup' && (error.status === 409 || error.status === 503)) {
            await refreshAuth();
            displayAuth();
        }
        throw error;
    } finally {
        form.elements.password.value = '';
        values.delete('password');
    }
    await refreshAuth();
    if (mode === 'setup' && auth.authenticated) history.replaceState(null, '', controlURL('/manage', '#security'));
    displayAuth();
    message(mode === 'setup' ? t('Administrator account created.') : '');
});

byId('logout').addEventListener('click', event => void perform(event.currentTarget, async () => {
    await api('/auth/logout', {method: 'POST', body: {}});
    auth = {protected: true};
    history.replaceState(null, '', controlURL('/login'));
    displayAuth();
    message(t('Signed out.'));
}));

byId('start-setup').addEventListener('click', () => {
    history.replaceState(null, '', controlURL('/login'));
    entry('setup');
});

onSubmit(byId('password-form'), async values => {
    const form = byId('password-form');
    try {
        await api('/auth/password', {method: 'POST', body: Object.fromEntries(values)});
    } catch (error) {
        if (error.status === 403) throw new APIError(403, t('Password verification failed. Check your current password and try again.'));
        if (error.status === 503) {
            await refreshAuth();
            displayAuth();
        }
        throw error;
    } finally {
        form.elements.password.value = '';
        form.elements.newPassword.value = '';
        values.delete('password');
        values.delete('newPassword');
    }
    await refreshAuth();
    displayAuth();
    message(t('Administrator credentials saved.'));
});

byId('revoke-sessions').addEventListener('click', event => void perform(event.currentTarget, async () => {
    if (!await confirmAction(t('Revoke all sessions'), t('All browsers must sign in again, including this one.'), t('Revoke all sessions'), true)) return;
    if (!await requireRecent()) return;
    await api('/auth/sessions', {method: 'DELETE'});
    auth = {protected: true};
    history.replaceState(null, '', controlURL('/login'));
    displayAuth();
    message(t('All sessions revoked.'));
}));

function showPage() {
    if (byId('workspace').hidden) return;
    const previousPage = page;
    const [requested, requestedSection] = location.hash.slice(1).split('/');
    page = pages.has(requested) ? requested : 'apps';
    const sections = pageSections[page] || [];
    const section = sections.includes(requestedSection) && !byId(`tab-${page}-${requestedSection}`).hidden ? requestedSection : sections[0];
    for (const name of sections) {
        const active = name === section;
        byId(`section-${page}-${name}`).hidden = !active;
        const link = byId(`tab-${page}-${name}`);
        if (active) link.setAttribute('aria-current', 'page');
        else link.removeAttribute('aria-current');
    }
    if (page !== 'apps') closeApp();
    for (const name of pages) byId(`page-${name}`).hidden = name !== page;
    for (const link of document.querySelectorAll('[data-page]')) {
        if (link.dataset.page === page) link.setAttribute('aria-current', 'page');
        else link.removeAttribute('aria-current');
    }
    if (page === 'apps') {
        if (section === 'registry') void perform(null, loadApps);
        scheduleExecutions();
    }
    if (page === 'settings') {
        byId('refresh-settings').hidden = section === 'updates';
        if (section !== 'updates' && (!settingsData || (previousPage !== page && !hasSettingsDraft()))) void perform(null, loadSettings);
    }
    if (page === 'keys') void perform(null, loadKeys);
    if (hostViews[page]) void loadHostView(page);
}

window.addEventListener('hashchange', showPage);
byId('skip-main').addEventListener('click', event => {
    event.preventDefault();
    byId('main').focus();
});

function localExpiry(value) {
    const now = new Date(value);
    if (!Number.isFinite(now.getTime())) return '';
    return new Date(now.getTime() - now.getTimezoneOffset() * 60000).toISOString().slice(0, 16);
}

function defaultExpiry() {
    return localExpiry(Date.now() + 30 * 24 * 60 * 60 * 1000);
}

function validExpiry(value) {
    const date = new Date(value);
    const now = new Date();
    const limit = new Date(now);
    limit.setFullYear(now.getFullYear() + 1);
    if (!Number.isFinite(date.getTime()) || date <= now || date > limit) throw new APIError(400, t('Choose an expiration within the next year.'));
    return date.toISOString();
}

async function loadKeys() {
    const generation = ++keysLoad;
    const target = byId('keys-content');
    byId('new-key').hidden = !auth.protected;
    if (!auth.protected) {
        const wrap = element('div', null, 'empty');
        wrap.append(element('p', t('Set up an administrator in Security to manage API Keys.')), element('p'));
        const link = element('a', t('Open Security'));
        link.href = '#security';
        wrap.lastChild.append(link);
        target.replaceChildren(wrap);
        return;
    }
    const keys = await api('/keys');
    if (generation !== keysLoad) return;
    if (!keys.length) {
        empty(target, t('No API Keys have been created.'));
        return;
    }
    target.replaceChildren(...keys.map(key => {
        const row = element('article', null, 'item');
        const head = element('div', null, 'bar');
        head.append(element('h2', key.name), badge(key.state));
        const metadata = element('div', null, 'item-meta');
        metadata.append(element('code', key.id), labeledValue(t('Created'), dateText(key.createdAt)),
            labeledValue(t('Expires'), key.expiresAt ? dateText(key.expiresAt) : t('Never expires')), labeledValue(t('Last used'), dateText(key.lastUsed)));
        const rights = element('div', null, 'item-meta');
        const applications = key.apps?.includes('*') ? t('All applications') : key.apps?.join(', ') || t('None');
        rights.append(labeledValue(t('Scopes'), key.scopes?.join(', ') || t('None')), labeledValue(t('Applications'), applications));
        row.append(head, metadata, rights);
        if (key.state !== 'revoked') {
            const actions = actionBar();
            if (key.state !== 'expired') {
                if (key.state === 'active') actions.append(button(t('Disable'), () => changeKey(key, 'disable')));
                else actions.append(button(t('Enable'), () => changeKey(key, 'enable')));
                actions.append(button(t('Edit'), () => editKey(key)));
            }
            actions.append(button(t('Rotate'), () => rotateKey(key)), button(t('Revoke'), () => changeKey(key, 'revoke'), 'danger'));
            row.append(actions);
        }
        return row;
    }));
}

async function editKey(key) {
    const appNames = new Map();
    if (key) {
        for (const app of await api('/apps')) if (app.id) appNames.set(app.id, app.name || app.id);
        for (const id of key.apps || []) if (!appNames.has(id)) appNames.set(id, id);
    }
    const data = await showDialog(key ? t('Edit API Key') : t('Create API Key'), (finish, target) => {
        const form = element('form', null, 'stack');
        const permissions = group(t('Scopes'), 'check-list');
        const selectAllLabel = checkbox('all-scopes', t('Select all'), false);
        const selectAll = selectAllLabel.querySelector('input');
        permissions.append(selectAllLabel, ...scopes.map(scope => checkbox('scopes', scope, key?.scopes?.includes(scope), scope)));
        const scopeInputs = Array.from(permissions.querySelectorAll('input[name="scopes"]'));
        const syncSelectAll = () => {
            selectAll.checked = scopeInputs.every(control => control.checked);
            selectAll.indeterminate = !selectAll.checked && scopeInputs.some(control => control.checked);
        };
        permissions.addEventListener('change', event => {
            if (event.target === selectAll) for (const control of scopeInputs) control.checked = selectAll.checked;
            syncSelectAll();
        });
        syncSelectAll();
        form.append(field(t('Name'), input('name', key?.name, {required: true, maxLength: 128})), permissions);
        if (key) {
            const registry = group(t('Application scope'), 'check-list');
            for (const [id, name] of appNames) {
                const label = id === '*' ? t('All applications') : name === id ? name : `${name} (${id})`;
                registry.append(checkbox('apps', label, key.apps?.includes(id), id));
            }
            if (!appNames.size) registry.append(element('p', t('Register an application to grant an application-scoped permission.'), 'muted'));
            form.append(registry, field(t('Expiration'), input('expiresAt', key.expiresAt ? localExpiry(key.expiresAt) : '',
                {type: 'datetime-local', required: Boolean(key.expiresAt)}), key.expiresAt ? undefined : t('Leave blank for no expiration.')));
        } else {
            form.append(element('p', t('Selected scopes apply to all applications, including future applications. This Key does not expire.'), 'muted'));
        }
        form.append(submitButton(key ? t('Save API Key') : t('Create API Key')));
        onSubmit(form, async values => {
            const chosenScopes = values.getAll('scopes');
            if (!chosenScopes.length) throw new APIError(400, t('Select at least one scope.'));
            const name = values.get('name').trim();
            if (!name) throw new APIError(400, t('Enter a name.'));
            const settings = {name, scopes: chosenScopes};
            if (key) {
                settings.apps = values.getAll('apps');
                if (chosenScopes.some(scope => scope !== 'apps:register' && scope !== 'instance:operate') && !settings.apps.length) {
                    throw new APIError(400, t('Select at least one application for the chosen scopes.'));
                }
                const expiry = values.get('expiresAt');
                if (expiry) settings.expiresAt = validExpiry(expiry);
            }
            finish(settings);
        }, target);
        return form;
    });
    if (!data || !await requireRecent()) return;
    const generation = managementVersion;
    const result = await api(key ? keyPath(key.id) : '/keys', {method: key ? 'PATCH' : 'POST', body: key ? {...data, action: 'update'} : data});
    if (generation !== managementVersion) return;
    if (!key) await revealKey(result.token);
    await loadKeys();
    message(key ? t('API Key saved.') : t('API Key created and ready to use.'));
}

async function revealKey(token) {
    if (!token) return;
    await showDialog(t('Copy your API Key'), (_finish, target) => {
        const content = element('div', null, 'stack');
        const secret = element('pre', token);
        secret.tabIndex = 0;
        content.append(element('p', t('Keep this token in a secure place. It is displayed once.')), secret);
        if (navigator.clipboard) content.append(button(t('Copy token'), async () => {
            try {
                await navigator.clipboard.writeText(token);
                message(t('Token copied.'), false, target);
            } catch {
                message(t('Select and copy the token from the display.'), true, target);
            }
        }));
        return content;
    });
}

async function rotateKey(key) {
    const data = await showDialog(t('Rotate API Key'), (finish, target) => {
        const form = element('form', null, 'stack');
        form.append(element('p', t('The replacement Key will be ready to use immediately with the same permissions and application scope. Revoke the previous Key after switching callers.')));
        if (key.expiresAt) form.append(field(t('New expiration'), input('expiresAt', defaultExpiry(), {type: 'datetime-local', required: true})));
        else form.append(element('p', t('Never expires'), 'muted'));
        form.append(submitButton(t('Create replacement')));
        onSubmit(form, async values => {
            const request = {action: 'rotate'};
            if (key.expiresAt) request.expiresAt = validExpiry(values.get('expiresAt'));
            finish(request);
        }, target);
        return form;
    });
    if (!data || !await requireRecent()) return;
    const generation = managementVersion;
    const result = await api(keyPath(key.id), {method: 'POST', body: data});
    if (generation !== managementVersion) return;
    await revealKey(result.token);
    await loadKeys();
    message(t('Replacement Key created and ready to use.'));
}

async function changeKey(key, action) {
    if (action === 'revoke' && !await confirmAction(t('Revoke API Key'), t('Permanently revoke {0}?', key.name), t('Revoke API Key'), true)) return;
    if (!await requireRecent()) return;
    await api(keyPath(key.id), action === 'revoke' ? {method: 'DELETE'} : {method: 'PATCH', body: {action}});
    await loadKeys();
    message({enable: t('API Key enabled.'), disable: t('API Key disabled.'), revoke: t('API Key revoked.')}[action]);
}

byId('new-key').addEventListener('click', event => void perform(event.currentTarget, () => editKey()));

function table(headers, rows, className = 'table-wrap') {
    const wrap = element('div', null, className);
    const grid = element('table');
    const head = element('thead');
    const row = element('tr');
    headers.forEach(label => {
        const cell = element('th', label);
        cell.scope = 'col';
        row.append(cell);
    });
    head.append(row);
    const body = element('tbody');
    rows.forEach(cells => {
        const tr = element('tr');
        for (const contents of cells) {
            const cell = element('td');
            if (contents instanceof Node) cell.append(contents);
            else cell.textContent = contents ?? '—';
            tr.append(cell);
        }
        body.append(tr);
    });
    grid.append(head, body);
    wrap.append(grid);
    return wrap;
}

const hostPageSize = 50;
const pendingHostStops = new Set();
const hostViews = {
    processes: {
        rows: null, offset: 0, load: 0,
        title: t('Host processes'),
        columns: [t('PID'), t('Parent PID'), t('Name'), t('Started at'), t('Memory (bytes)'), t('Status'), t('Actions')],
        filter: byId('include-managed-processes'),
        matches: (process, query, filter) => (filter.checked || !process.managed) && hostMatch(query, process.pid, process.name),
        cells: process => [process.pid, process.parentPid, process.name || t('Unknown'), dateText(process.startedAt),
            process.memoryBytes?.toLocaleString(language), process.managed ? t('Protected by gopm') : t('External process'), hostStopButton(process)],
        empty: t('No processes match the current filters.'),
        partial: t('The process list may be incomplete.'),
    },
    ports: {
        rows: null, offset: 0, load: 0,
        title: t('Listening ports'),
        columns: [t('Protocol'), t('Address family'), t('Address'), t('Port'), t('PID'), t('Process name')],
        filter: byId('ports-protocol'),
        matches: (port, query, filter) => (!filter.value || port.protocol === filter.value) &&
            hostMatch(query, port.port, port.address, port.pid || null, port.name),
        cells: port => [port.protocol.toUpperCase(), port.family === 'ipv6' ? 'IPv6' : 'IPv4',
            element('code', port.address), port.port, port.pid || null, port.pid ? port.name || t('Unknown') : t('Unknown owner')],
        empty: t('No listening ports match the current filters.'),
        partial: t('The port list may be incomplete.'),
    },
};

function hostMatch(query, ...fields) {
    return !query || fields.some(value => String(value ?? '').toLowerCase().includes(query));
}

function clearHostViews() {
    pendingHostStops.clear();
    byId('include-managed-processes').checked = false;
    byId('ports-protocol').value = '';
    message('', false, byId('process-stop-notice'));
    for (const [kind, view] of Object.entries(hostViews)) {
        view.load++;
        view.rows = null;
        view.offset = 0;
        byId(`search-${kind}`).value = '';
        byId(`refresh-${kind}`).disabled = false;
        message('', false, byId(`${kind}-notice`));
        renderHostView(kind);
    }
}

async function loadHostView(kind) {
    if (!auth.authenticated || byId('workspace').hidden) return;
    const view = hostViews[kind];
    const control = byId(`refresh-${kind}`);
    if (control.disabled) return;
    const generation = ++view.load;
    const notice = byId(`${kind}-notice`);
    control.disabled = true;
    message(t('Loading…'), false, notice);
    try {
        const result = await api(`/host/${kind}`);
        if (generation !== view.load) return;
        if (!Array.isArray(result?.[kind])) throw new APIError(0, t('gopm returned an unexpected response.'));
        view.rows = result[kind];
        renderHostView(kind);
        message(result.partial ? view.partial : '', false, notice);
    } catch (error) {
        if (generation !== view.load) return;
        view.rows = null;
        renderHostView(kind);
        let text = error instanceof APIError ? error.message : t('The action could not be completed.');
        if (error.status === 403) {
            text = auth.local ? t('Set up an administrator in Security to view host processes and ports.') :
                t('Sign in as an administrator to view host processes and ports.');
        }
        message(text, true, notice);
    } finally {
        if (generation === view.load) control.disabled = false;
    }
}

function renderHostView(kind) {
    const view = hostViews[kind];
    const query = byId(`search-${kind}`).value.trim().toLowerCase();
    const matches = view.rows?.filter(row => view.matches(row, query, view.filter)) ?? [];
    const target = byId(`${kind}-results`);
    byId(`${kind}-pager`).hidden = !matches.length;
    const range = byId(`${kind}-range`);
    if (!matches.length) {
        range.textContent = '';
        if (view.rows) empty(target, view.empty);
        else target.replaceChildren();
        return;
    }
    const lastOffset = Math.floor((matches.length - 1) / hostPageSize) * hostPageSize;
    view.offset = Math.min(view.offset, lastOffset);
    const end = Math.min(view.offset + hostPageSize, matches.length);
    range.textContent = t('Showing {0}–{1} of {2}', view.offset + 1, end, matches.length);
    byId(`${kind}-previous`).disabled = view.offset === 0;
    byId(`${kind}-next`).disabled = end === matches.length;
    const grid = table(view.columns, matches.slice(view.offset, end).map(view.cells), 'table-wrap host-table');
    grid.tabIndex = 0;
    grid.setAttribute('role', 'region');
    grid.setAttribute('aria-label', view.title);
    target.replaceChildren(grid);
}

for (const [kind, view] of Object.entries(hostViews)) {
    const applyFilters = () => {
        view.offset = 0;
        renderHostView(kind);
    };
    byId(`refresh-${kind}`).addEventListener('click', () => {
        if (kind === 'processes' && !byId('refresh-processes').disabled) message('', false, byId('process-stop-notice'));
        return loadHostView(kind);
    });
    byId(`search-${kind}`).addEventListener('input', applyFilters);
    view.filter.addEventListener('change', applyFilters);
    for (const [direction, delta] of [['previous', -hostPageSize], ['next', hostPageSize]]) {
        const control = byId(`${kind}-${direction}`);
        control.addEventListener('click', () => {
            if (control.disabled) return;
            view.offset += delta;
            renderHostView(kind);
        });
    }
}

const hostStopErrors = {
    403: t('Stopping this process requires permission or recent password verification.'),
    409: t('The process exited, changed, or is protected by gopm. Refresh the list before trying again.'),
    503: t('Stopping host processes is unavailable on this host.'),
};

function hostStopButton(process) {
    const {pid, name, startedAt, managed, canStop} = process;
    if (managed || !canStop || !Number.isSafeInteger(pid) || pid <= 0 || !Number.isSafeInteger(startedAt) || startedAt <= 0) return null;
    const label = t('{0} (PID {1})', name || t('Unknown'), pid);
    const control = button(t('Stop'), null, 'danger');
    control.disabled = pendingHostStops.has(pid);
    control.setAttribute('aria-label', t('Stop {0}', label));
    control.addEventListener('click', () => stopHostProcess(pid, startedAt, label, control));
    return control;
}

async function stopHostProcess(pid, startedAt, label, control) {
    const generation = managementVersion;
    const stillViewing = () => generation === managementVersion && page === 'processes' &&
        auth.authenticated && !byId('workspace').hidden;
    if (control.disabled || pendingHostStops.has(pid) || !stillViewing()) return;
    const notice = byId('process-stop-notice');
    message('', false, notice);
    pendingHostStops.add(pid);
    control.disabled = true;
    try {
        const confirmed = await confirmAction(t('Stop process'), t('Request to stop {0}?', label), t('Stop process'), true, [],
            t('On Windows, the process is terminated immediately. On Unix, the process receives a termination request and may take time to exit.'));
        if (!confirmed || !stillViewing() || !await requireRecent() || !stillViewing()) return;
        await api(`/host/processes/${pid}/stop`, {method: 'POST', body: {startedAt}});
        if (generation !== managementVersion) return;
        message(t('Stop requested for {0}.', label), false, notice);
    } catch (error) {
        if (generation === managementVersion) {
            message(error instanceof APIError ? hostStopErrors[error.status] || error.message : t('The action could not be completed.'), true, notice);
        }
        return;
    } finally {
        if (generation === managementVersion) {
            pendingHostStops.delete(pid);
            if (control.isConnected) control.disabled = false;
            else renderHostView('processes');
        }
    }
    await loadHostView('processes');
}

let auditLoad = 0;
byId('refresh-audit').addEventListener('click', event => void perform(event.currentTarget, async () => {
    const generation = ++auditLoad;
    const entries = await api('/audit');
    if (generation !== auditLoad) return;
    const target = byId('audit-entries');
    if (!entries.length) {
        empty(target, t('No audit entries yet.'));
        return;
    }
    target.replaceChildren(table([t('Time'), t('Actor'), t('Resource'), t('Application'), t('HTTP status'), t('Request ID')],
        entries.slice().reverse().map(entry => [dateText(entry.at), entry.actor, `${entry.method} ${entry.resource}`, entry.app || '—', entry.status, element('code', entry.requestId)])));
}));

function appLabel(app) {
    return app.name && app.name !== app.id ? `${app.name} (${app.id})` : app.id;
}

function supportsAction(app, action) {
    return action === 'remove' || Boolean(app.capabilities?.actions?.includes(action));
}

function selectedAppList() {
    return appList.filter(app => selectedApps.has(app.id));
}

function updateAppSelection() {
    const selected = selectedAppList();
    byId('app-batch-tools').hidden = !appList.length;
    byId('app-selection-tools').hidden = !selected.length;
    byId('app-selection-count').textContent = t('{0} selected', selected.length);
    byId('clear-app-selection').disabled = appActionPending || !selected.length;
    const all = byId('select-all-apps');
    all.checked = appList.length > 0 && selected.length === appList.length;
    all.indeterminate = selected.length > 0 && !all.checked;
    all.disabled = appActionPending || !appList.length;
    for (const [id, {selection, mutations}] of appRows) {
        selection.checked = selectedApps.has(id);
        selection.disabled = appActionPending;
        for (const control of mutations) control.disabled = appActionPending;
    }
    for (const [action, control] of batchButtons) {
        control.disabled = appActionPending || !selected.some(app => supportsAction(app, action));
    }
}

async function loadApps() {
    const generation = ++appsLoad;
    const apps = await api('/apps');
    if (generation !== appsLoad) return;
    appList = apps.sort((left, right) => (left.name || left.id).localeCompare(right.name || right.id));
    renderApps();
}

function renderApps() {
    const ids = new Set(appList.map(app => app.id));
    for (const id of selectedApps) if (!ids.has(id)) selectedApps.delete(id);
    const running = appList.filter(app => app.status === 'running').length;
    const stopped = appList.filter(app => app.status === 'stopped').length;
    byId('count-apps').textContent = appList.length;
    byId('count-running').textContent = running;
    byId('count-stopped').textContent = stopped;
    byId('count-other').textContent = appList.length - running - stopped;
    const target = byId('app-list');
    appRows.clear();
    if (!appList.length) {
        empty(target, t('No applications are registered.'));
        updateAppSelection();
        return;
    }
    target.replaceChildren(table([t('Selection'), t('Application'), t('Status'), t('Desired state'), t('Actions')], appList.map(app => {
        const selection = input('selected-app', app.id, {type: 'checkbox'});
        selection.setAttribute('aria-label', t('Select {0}', appLabel(app)));
        selection.addEventListener('change', () => {
            if (appActionPending) return;
            if (selection.checked) selectedApps.add(app.id);
            else selectedApps.delete(app.id);
            updateAppSelection();
        });
        const name = element('div');
        name.append(element('span', app.name || app.id, 'app-name'));
        if (app.id !== app.name && app.name) name.append(element('code', app.id, 'muted'));
        if (app.savedVersion !== app.appliedVersion) name.append(element('span', t('Unapplied configuration'), 'muted'));
        const menu = element('details', null, 'app-action-menu');
        menu.setAttribute('name', 'application-actions');
        const summary = element('summary', t('More actions'));
        summary.setAttribute('aria-label', t('More actions for {0}', appLabel(app)));
        const primary = {running: 'stop', stopped: 'start'}[app.status];
        const visible = [];
        const operations = [];
        const actions = [];
        for (const action of lifecycleActions.filter(action => supportsAction(app, action))) {
            const control = button(displayEnum(action), () => runAppAction(action, [app]));
            operations.push(control);
            (action === primary ? visible : actions).push(control);
        }
        actions.push(button(t('Configure'), () => openApp(app.id, 'config', true, summary)));
        if (app.capabilities?.historicalLogs) actions.push(button(t('Logs'), () => openApp(app.id, 'logs', true, summary)));
        if (app.capabilities?.jobs?.length) actions.push(button(t('Jobs'), () => openApp(app.id, 'jobs', true, summary)));
        const remove = button(t('Remove application'), () => runAppAction('remove', [app]), 'danger');
        const items = element('div', null, 'app-menu-items');
        items.append(...actions, remove);
        menu.append(summary, items);
        visible.push(menu);
        appRows.set(app.id, {selection, mutations: [...operations, remove]});
        return [selection, name, badge(app.status), t(`Desired ${capitalized(app.desiredState).toLowerCase()}`), actionBar(...visible)];
    }), 'table-wrap app-table'));
    updateAppSelection();
}

document.addEventListener('click', event => {
    for (const menu of document.querySelectorAll('.app-action-menu[open]')) {
        if (!menu.contains(event.target) || event.target.closest('button')) menu.open = false;
    }
}, true);
document.addEventListener('keydown', event => {
    if (event.key !== 'Escape') return;
    const menu = document.querySelector('.app-action-menu[open]');
    if (menu) {
        menu.open = false;
        menu.firstElementChild.focus();
    }
});

byId('select-all-apps').addEventListener('change', event => {
    if (appActionPending) return;
    selectedApps.clear();
    if (event.currentTarget.checked) for (const app of appList) selectedApps.add(app.id);
    updateAppSelection();
});
byId('clear-app-selection').addEventListener('click', () => {
    if (appActionPending) return;
    selectedApps.clear();
    updateAppSelection();
});
for (const [action, control] of batchButtons) {
    control.addEventListener('click', () => void perform(null, () => runAppAction(action, selectedAppList(), {batchLabel: control.textContent.trim()})));
}
byId('refresh-apps').addEventListener('click', event => void perform(event.currentTarget, loadApps));
byId('open-app').addEventListener('click', event => void perform(event.currentTarget, async () => {
    const id = await showDialog(t('Open application configuration'), (finish, target) => {
        const form = element('form', null, 'stack');
        form.append(field(t('Application ID'), input('id', '', {required: true, maxLength: 128}), t('You can open a saved draft by its ID.')), submitButton(t('Open configuration')));
        onSubmit(form, async values => finish(validAppID(values.get('id'))), target);
        return form;
    });
    if (id) await openApp(id, 'config');
}));

function details(title, id, kind) {
    const box = byId('app-details');
    const opening = !appDrawer.open;
    if (opening && !appReturnFocus) appReturnFocus = document.activeElement;
    byId('app-detail-title').textContent = title;
    byId('app-detail-context').textContent = id ? t('Application details') : t('New application');
    const app = appList.find(item => item.id === id);
    const tabs = byId('app-detail-tabs');
    tabs.replaceChildren();
    const views = [['config', t('Configuration')]];
    if (app?.capabilities?.historicalLogs) views.push(['logs', t('Logs')]);
    if (app?.capabilities?.jobs?.length) views.push(['jobs', t('Jobs')]);
    for (const [view, label] of views) {
        const tab = button(label, () => openApp(id, view));
        tab.setAttribute('aria-controls', 'app-details');
        if (view === kind) tab.setAttribute('aria-current', 'page');
        tab.disabled = view === kind || !id;
        tabs.append(tab);
    }
    box.replaceChildren();
    box.dataset.view = kind;
    box.dataset.appId = id;
    box.hidden = false;
    box.scrollTop = 0;
    appDirty = false;
    message('', false, byId('app-detail-notice'));
    document.body.classList.add('drawer-open');
    if (opening) appDrawer.showModal();
    return box;
}

async function allowAppNavigation() {
    if (!appDirty) return true;
    const generation = appView;
    const discard = await confirmAction(t('Discard unsaved changes'), t('Your configuration changes have not been saved.'), t('Discard changes'), true);
    return discard && generation === appView;
}

async function requestCloseApp() {
    if (await allowAppNavigation()) closeApp();
}

function closeApp() {
    const box = byId('app-details');
    if (!appDrawer.open && box.hidden) return;
    appView++;
    stopLogStream?.();
    appDirty = false;
    box.hidden = true;
    delete box.dataset.appId;
    box.replaceChildren();
    document.body.classList.remove('drawer-open');
    if (appDrawer.open) appDrawer.close();
    const trigger = appReturnFocus;
    appReturnFocus = undefined;
    queueMicrotask(() => {
        if (!appDrawer.open) (trigger?.isConnected ? trigger : byId('refresh-apps')).focus({preventScroll: true});
    });
}

async function openApp(id, kind, focus = true, trigger) {
    if (focus && !await allowAppNavigation()) return;
    const generation = ++appView;
    stopLogStream?.();
    if (!appDrawer.open) appReturnFocus = trigger || document.activeElement;
    const box = details(id, id, kind);
    const loading = element('p', 'Loading…', 'muted');
    box.append(loading);
    if (focus) byId('app-detail-title').focus({preventScroll: true});
    try {
        if (kind === 'config') {
            const config = await api(`${appPath(id)}/config`);
            if (generation === appView) renderAppConfig(config);
        }
        if (kind === 'logs') await renderLogs(id, box, generation);
        if (kind === 'jobs') {
            const app = await api(appPath(id));
            if (generation === appView) renderPresetList(app, box);
        }
    } catch (error) {
        if (generation === appView) message(error instanceof APIError ? error.message : t('The application details could not be loaded.'), true);
    } finally {
        loading.remove();
    }
}

function idempotencyHeader() {
    const nonce = crypto.getRandomValues(new Uint8Array(16));
    return {'Idempotency-Key': Array.from(nonce, byte => byte.toString(16).padStart(2, '0')).join('')};
}

async function requestAppRemoval(id, version) {
    try {
        await api(`${appPath(id)}/config`, {method: 'DELETE', body: {version}});
    } catch (error) {
        if (error.status === 409 && error.currentVersion !== undefined) {
            throw new APIError(409, t('The configuration changed to version {0}. Review the current configuration before removing the application.', error.currentVersion));
        }
        throw error;
    }
}

function showAppBatchResults(label, summary, failures = [], notes = []) {
    const target = byId('app-batch-results');
    target.replaceChildren(element('strong', label), element('p', summary));
    if (failures.length) {
        const list = element('ul');
        for (const {app, detail} of failures) list.append(element('li', `${appLabel(app)} — ${detail}`));
        target.append(list);
    }
    for (const note of notes) target.append(element('p', note, 'muted'));
    target.hidden = false;
}

async function runAppAction(action, apps, {batchLabel, drawerGeneration} = {}) {
    if (appActionPending) {
        if (drawerGeneration !== undefined) throw new APIError(409, t('Wait for the current application action to finish.'));
        return;
    }
    const targets = apps.filter(app => supportsAction(app, action));
    if (!targets.length) return;
    const generation = managementVersion;
    const removing = action === 'remove';
    const label = removing ? t('Remove application') : displayEnum(action);
    const skipped = apps.length - targets.length;
    appActionPending = true;
    updateAppSelection();
    try {
        if (batchLabel) {
            const question = removing ? t('Remove the following applications? Their managed processes will stop.') : t('Apply this action to the following applications?');
            const note = skipped ? t('Skipping {0} due to lack of support for this action.', skipped) : '';
            if (!await confirmAction(batchLabel, question, batchLabel, removing, targets.map(appLabel), note)) return;
        } else if (action !== 'start') {
            const title = removing ? label : t('{0} application', label);
            const app = appLabel(targets[0]);
            const question = removing ? t('Remove {0}? Its managed process will stop and its configuration will be removed.', app) : t('{0} {1}?', label, app);
            if (!await confirmAction(title, question, label, removing)) return;
        }
        if (generation !== managementVersion || (drawerGeneration !== undefined && drawerGeneration !== appView)) return;
        if (batchLabel) showAppBatchResults(batchLabel, t('Processing {0} applications…', targets.length));
        const succeeded = new Set();
        const failures = [];
        let sessionEnded = false;
        for (const app of targets) {
            try {
                const record = removing ? await requestAppRemoval(app.id, app.savedVersion) : await api(`${appPath(app.id)}/actions/${action}`, {
                    method: 'POST', body: {}, headers: idempotencyHeader(),
                });
                if (generation !== managementVersion) return;
                if (record) rememberExecution(record);
                succeeded.add(app.id);
                if (batchLabel) selectedApps.delete(app.id);
            } catch (error) {
                if (generation !== managementVersion) return;
                failures.push({app, detail: error instanceof APIError ? error.message : t('The action could not be completed.')});
                if (error.status === 401) {
                    sessionEnded = true;
                    break;
                }
            }
        }
        const notes = [];
        const unsent = targets.length - succeeded.size - failures.length;
        if (unsent) notes.push(t('{0} requests were not sent.', unsent));
        if (removing) {
            if (succeeded.size) {
                if (succeeded.has(byId('app-details').dataset.appId)) closeApp();
                appList = appList.filter(app => !succeeded.has(app.id));
                renderApps();
            }
            if (!sessionEnded) {
                try {
                    await loadApps();
                } catch {
                    notes.push(t('The application list could not be refreshed. Use Refresh to try again.'));
                }
            }
        }
        if (generation !== managementVersion) return;
        if (batchLabel) {
            const summary = removing ? t('{0} removed · {1} failed', succeeded.size, failures.length)
                : t('Accepted {0} · Failed {1} · Skipped {2}', succeeded.size, failures.length, skipped);
            showAppBatchResults(batchLabel, summary, failures, notes);
        } else {
            const summary = failures[0]?.detail || (removing ? t('Application removed.') : t('{0} operation accepted.', label));
            const notice = drawerGeneration === appView ? byId('app-detail-notice') : byId('notice');
            message([summary, ...notes].join(' '), Boolean(failures.length || notes.length), notice);
        }
    } finally {
        if (generation === managementVersion) {
            appActionPending = false;
            updateAppSelection();
        }
    }
}

const logEncodingByApp = new Map();

async function renderLogs(id, target, generation) {
    const encoding = select('log-encoding', [['utf-8', 'UTF-8'], ['gbk', 'GBK'], ['gb18030', 'GB18030']], logEncodingByApp.get(id) || 'utf-8');
    const encoder = new TextEncoder();
    let decoder;
    const output = element('pre', null, 'app-log-output');
    output.tabIndex = 0;
    output.setAttribute('aria-label', t('Application log output'));
    const status = element('p', null, 'muted');
    status.setAttribute('role', 'status');
    let cursor = '';
    let stream;
    let busy = false;
    const path = `${appPath(id)}/logs`;
    const query = reset => {
        const params = new URLSearchParams({limit: '16384'});
        if (!reset && cursor) params.set('cursor', cursor);
        return params;
    };
    const appendPage = (result, reset) => {
        // The JSON text is lossless only when the source bytes form valid UTF-8.
        const bytes = result.dataBase64 ? Uint8Array.from(atob(result.dataBase64), char => char.charCodeAt(0)) : encoder.encode(result.data);
        if (reset || !decoder) decoder = new TextDecoder(encoding.value);
        const text = decoder.decode(bytes, {stream: true});
        cursor = result.nextCursor || '';
        output.textContent = ((reset ? '' : output.textContent) + text).slice(-262144);
        more.textContent = result.hasMore ? t('Read next page') : t('Check for new logs');
    };
    const updateControls = () => {
        more.disabled = busy || Boolean(stream);
        restart.disabled = busy || Boolean(stream);
        follow.disabled = busy;
        encoding.disabled = busy;
        follow.textContent = stream ? t('Stop following') : t('Follow live');
    };
    const stop = reason => {
        stream?.close();
        stream = undefined;
        if (stopLogStream === stop) stopLogStream = undefined;
        updateControls();
        status.textContent = reason || t('Live log stream stopped.');
    };
    const load = async reset => {
        if (busy || stream) return;
        busy = true;
        updateControls();
        try {
            const result = await api(`${path}?${query(reset)}`);
            if (generation !== appView) return;
            appendPage(result, reset);
            status.textContent = !output.textContent ? t('No log output is available.') : result.hasMore ? t('More log output is available.') : t('End of current log output.');
        } catch (error) {
            if (generation !== appView) return;
            if (error.status === 409) throw new APIError(409, t('The log cursor is stale. Reload from the beginning.'));
            throw error;
        } finally {
            busy = false;
            updateControls();
        }
    };
    const restart = button(t('Reload from beginning'), () => load(true));
    const more = button(t('Read next page'), () => load(false));
    const follow = button(t('Follow live'));
    follow.hidden = !appList.find(app => app.id === id)?.capabilities?.logStream || typeof EventSource !== 'function';
    const startFollowing = () => {
        const connection = new EventSource(`${apiRoot}${path}?${query(false)}`);
        stream = connection;
        stopLogStream = stop;
        updateControls();
        status.textContent = t('Connecting to the live log stream…');
        connection.onopen = () => { if (stream === connection) status.textContent = t('Following live logs.'); };
        connection.onmessage = event => {
            if (stream !== connection || generation !== appView) return;
            try {
                appendPage(JSON.parse(event.data), false);
                output.scrollTop = output.scrollHeight;
            } catch {
                stop(t('The live log stream returned an unexpected response.'));
            }
        };
        connection.addEventListener('reset', () => {
            if (stream === connection) stop(t('The log changed. Reload from the beginning.'));
        });
        connection.onerror = () => {
            if (stream !== connection) return;
            stop(t('The live log stream disconnected. Check for new logs or follow again.'));
            if (auth.authenticated) void recoverSession();
        };
    };
    follow.addEventListener('click', () => {
        if (stream) stop();
        else if (!busy) startFollowing();
    });
    encoding.addEventListener('change', () => void perform(null, async () => {
        if (busy || generation !== appView) return;
        logEncodingByApp.set(id, encoding.value);
        const wasFollowing = Boolean(stream);
        if (wasFollowing) stop();
        cursor = '';
        decoder = undefined;
        output.textContent = '';
        status.textContent = '';
        await load(true);
        if (wasFollowing && generation === appView) startFollowing();
    }, byId('app-detail-notice')));
    const controls = actionBar(restart, more, follow, field(t('Log encoding'), encoding));
    controls.classList.add('app-log-controls');
    target.append(controls, status, output);
    await load(true);
}

function renderPresetList(app, target) {
    const presets = app.capabilities?.jobs || [];
    const content = element('div', null, 'stack');
    content.append(element('h3', t('Job presets')));
    if (!presets.length) content.append(element('p', t('No enabled job presets are available for this application.'), 'muted'));
    for (const preset of presets) {
        const row = element('div', null, 'bar');
        const description = element('div');
        description.append(element('strong', preset.id), element('p', t('Time limit {0}s', preset.timeoutSeconds), 'muted'));
        row.append(description, button(t('Run job'), () => submitJob(app, preset), 'primary'));
        content.append(row);
    }
    target.append(content);
}

async function submitJob(app, preset) {
    const parameters = await showDialog(t('Run {0}', preset.id), (finish, target) => {
        const form = element('form', null, 'stack');
        for (const parameter of preset.parameters || []) {
            const name = `parameter-${parameter.name}`;
            const control = parameter.type === 'boolean' ? select(name, [['false', t('False')], ['true', t('True')]], 'false') :
                parameter.type === 'integer' ? input(name, '', {inputMode: 'numeric', required: true, pattern: '-?[0-9]+'}) : input(name, '', {maxLength: 1024});
            form.append(field(parameter.name, control, displayEnum(parameter.type)));
        }
        form.append(submitButton(t('Run job')));
        onSubmit(form, async values => {
            const entries = [];
            for (const parameter of preset.parameters || []) {
                const value = values.get(`parameter-${parameter.name}`);
                let encoded;
                if (parameter.type === 'integer') {
                    if (!/^-?\d{1,19}$/.test(value)) throw new APIError(400, t('Enter a valid 64-bit integer.'));
                    const number = BigInt(value);
                    if (number < -9223372036854775808n || number > 9223372036854775807n) throw new APIError(400, t('Enter a valid 64-bit integer.'));
                    encoded = number.toString();
                } else if (parameter.type === 'boolean') {
                    encoded = JSON.stringify(value === 'true');
                } else {
                    if (value.startsWith('-') || new TextEncoder().encode(value).length > 1024) {
                        throw new APIError(400, t('Enter up to 1024 bytes for each string parameter and begin with a character other than a hyphen.'));
                    }
                    encoded = JSON.stringify(value);
                }
                entries.push(`${JSON.stringify(parameter.name)}:${encoded}`);
            }
            finish(`{${entries.join(',')}}`);
        }, target);
        return form;
    });
    if (!parameters) return;
    const generation = managementVersion;
    const record = await api(`${appPath(app.id)}/jobs`, {
        method: 'POST', jsonBody: `{"presetId":${JSON.stringify(preset.id)},"parameters":${parameters}}`, headers: idempotencyHeader(),
    });
    if (generation !== managementVersion) return;
    rememberExecution(record);
    message(t('Job accepted.'));
}

function executionPath(id, isJob) {
    return `/${isJob ? 'jobs' : 'operations'}/${pathPart(id)}`;
}

function finished(record) {
    return Boolean(record.finishedAt || terminalStates.has(record.status) || record.unavailable);
}

function rememberExecution(record) {
    executions.set(record.id, record);
    renderExecutions();
    scheduleExecutions();
}

function renderExecutions() {
    const target = byId('operations');
    byId('refresh-operations').hidden = !executions.size;
    const count = byId('operation-count');
    count.hidden = !executions.size;
    count.textContent = executions.size.toLocaleString(language);
    if (!executions.size) {
        empty(target, t('New operations and jobs appear here as they run.'));
        return;
    }
    target.replaceChildren(...Array.from(executions.values()).reverse().map(record => {
        const isJob = Boolean(record.presetId);
        const item = element('article', null, 'item');
        const title = element('div', null, 'bar');
        title.append(element('h3', `${isJob ? record.presetId : displayEnum(record.action)} · ${record.appId}`), badge(record.unavailable ? 'unavailable' : record.status));
        const metadata = element('div', null, 'item-meta');
        metadata.append(element('code', record.id), labeledValue(t('Submitted'), dateText(record.createdAt)));
        if (record.durationMs != null) metadata.append(labeledValue(t('Duration'), `${record.durationMs} ms`));
        if (record.exitCode != null) metadata.append(labeledValue(t('Exit code'), record.exitCode));
        item.append(title, metadata);
        if (record.error) item.append(element('p', safeDetail(record.error, t('Execution ended with an error.')), 'muted'));
        if (record.persistenceError) item.append(element('p', t('The execution result could not be saved.'), 'muted'));
        if (record.cancelRequested && !finished(record)) item.append(element('p', t('Cancellation requested.'), 'muted'));
        if (record.outputTruncated) item.append(element('p', t('Job output reached the server limit.'), 'muted'));
        const actions = actionBar();
        if (isJob && !finished(record) && !record.cancelRequested) actions.append(button(t('Cancel job'), () => cancelJob(record), 'danger'));
        if (isJob && record.outputUrl && !record.unavailable) actions.append(button(t('View output'), () => showJobOutput(record)));
        if (actions.childElementCount) item.append(actions);
        return item;
    }));
}

async function cancelJob(record) {
    if (!await confirmAction(t('Cancel job'), t('Request cancellation of {0}?', record.presetId), t('Cancel job'), true)) return;
    const generation = managementVersion;
    const result = await api(`${executionPath(record.id, true)}/cancel`, {method: 'POST', body: {}});
    if (generation === managementVersion) rememberExecution(result);
}

async function showJobOutput(record) {
    const generation = managementVersion;
    const output = await api(`${executionPath(record.id, true)}/output`, {format: 'text'});
    if (generation !== managementVersion) return;
    await showDialog(t('Job output · {0}', record.presetId), () => {
        const data = element('pre', output || t('No output was recorded.'));
        data.tabIndex = 0;
        return data;
    });
}

function scheduleExecutions(delay = 1200) {
    clearTimeout(executionTimer);
    if (page === 'apps' && auth.authenticated && !document.hidden && Array.from(executions.values()).some(record => !finished(record))) {
        executionTimer = setTimeout(() => void refreshExecuted(false), delay);
    }
}

async function refreshExecuted(manual) {
    if (executionLoading || !auth.authenticated) return;
    executionLoading = true;
    const generation = managementVersion;
    let retry = false;
    let changed = false;
    let updateApps = false;
    try {
        const records = Array.from(executions.values()).filter(record => manual || !finished(record));
        await Promise.all(records.map(async record => {
            try {
                const current = await api(executionPath(record.id, Boolean(record.presetId)));
                if (generation !== managementVersion || executions.get(record.id) !== record) return;
                if (current.status === record.status && current.cancelRequested === record.cancelRequested && !record.unavailable) return;
                executions.set(record.id, current);
                changed = true;
                if (!record.presetId && finished(current)) updateApps = true;
            } catch (error) {
                if (generation !== managementVersion || executions.get(record.id) !== record) return;
                if (error.status === 403 || error.status === 404) {
                    executions.set(record.id, {...record, unavailable: true});
                    changed = true;
                } else {
                    retry = true;
                }
            }
        }));
        if (generation !== managementVersion) return;
        if (changed) renderExecutions();
        if (updateApps) await loadApps();
        if (manual && retry) throw new APIError(503, t('Some results could not be refreshed. Try again shortly.'));
    } catch (error) {
        if (manual) throw error;
    } finally {
        executionLoading = false;
        scheduleExecutions(retry ? 5000 : 1200);
    }
}

byId('find-execution').addEventListener('click', event => void perform(event.currentTarget, async () => {
    const result = await showDialog(t('Look up an execution'), (finish, target) => {
        const form = element('form', null, 'stack');
        form.append(field(t('Type'), select('kind', [['operation', t('Application operation')], ['job', t('Job')]], 'operation')),
            field(t('Execution ID'), input('id', '', {required: true, minLength: 32, maxLength: 32, pattern: '[a-f0-9]{32}'})), submitButton(t('Look up')));
        onSubmit(form, async values => finish({id: values.get('id'), isJob: values.get('kind') === 'job'}), target);
        return form;
    });
    if (!result) return;
    const generation = managementVersion;
    const record = await api(executionPath(result.id, result.isJob));
    if (generation === managementVersion) rememberExecution(record);
}));

byId('refresh-operations').addEventListener('click', event => void perform(event.currentTarget, () => refreshExecuted(true)));
document.addEventListener('visibilitychange', () => scheduleExecutions());

// Server errors may include input or process data. Display only fixed messages.
const fixedDetails = new Set([
    'invalid appId', 'application already exists', 'configuration access denied', 'recent administrator sign-in required',
    'execution user is invalid or unsupported on this host', 'changing execution user requires gopm to run as root',
    'environment must contain unique NAME=value entries', 'invalid display name', 'invalid secret action or value',
    'invalid notification mode', 'too many notification recipients', 'invalid dingtalk group', 'enabled webhooks require a command, a credential and allowed events',
    'invalid or duplicate webhook event', 'invalid or duplicate application ID', 'invalid instance name', 'distributed master must be a host and port',
    'client URL must be an HTTP or HTTPS URL without credentials or query parameters', 'a non-loopback listener requires allowRemote',
    'candidate listener is unavailable', 'listener must use an IP address or localhost and a port from 1 to 65535',
    'an unarmed staged listener and guardian mode are required', 'guardian restart was rejected',
    'listener handoff is in progress', 'candidate listener could not bind; previous address restored',
    'invalid or duplicate YAML configuration fields', 'invalid gopm configuration YAML', 'too many job presets', 'duplicate job preset ID',
    'invalid job preset ID', 'job executable must be an absolute file path', 'job executable must support direct execution',
    'job directory must be an absolute directory path', 'job timeout must be between 0 and 300 seconds', 'too many job arguments or parameters',
    'invalid fixed job argument', 'invalid or duplicate job parameter name', 'job parameter type must be string, integer, or boolean',
    'server restarted before execution completed', 'could not save running status', 'server is draining',
    'application registration changed before execution', 'application webhook is running', 'could not save stopped intent',
    'application did not stop before the cleanup deadline', 'could not save running intent', 'application exited or could not start',
    'application startup was not confirmed before the deadline', 'application operation capacity reached', 'job capacity reached',
    'server drained before job completed', 'job canceled', 'could not set job execution identity', 'could not start job executable',
    'could not clean up the owned job process', 'job execution deadline exceeded', 'job exited unsuccessfully',
    'application registration is unavailable', 'an application webhook is running', 'could not persist the effective application configuration',
    'could not replace the application configuration', 'application startup failed and the previous configuration could not be restored',
    'application startup failed and recovery state could not be saved', 'configuration applied but recovery state could not be saved',
    'application did not start with the saved configuration; previous version restored', 'application of the saved version was interrupted',
    'application deletion was interrupted', 'could not remove the running application',
]);

function safeDetail(detail, fallback) {
    return fixedDetails.has(detail) ? t(capitalized(detail) + '.') : fallback;
}

function validAppID(value) {
    const id = value.trim();
    if (!id || id === '.' || id === '..' || new TextEncoder().encode(id).length > 128 || /[\\/\u0000-\u001f\u007f-\u009f]/.test(id)) {
        throw new APIError(400, t('Enter a valid application ID using up to 128 bytes.'));
    }
    return id;
}

function numericInput(name, value, min, max, required = false) {
    return input(name, value, {type: 'number', min, max, step: 1, required});
}

function logFields(value = {}) {
    const controls = group(t('Log rotation and retention'), 'fields');
    controls.append(field(t('Daily rotation'), select('logDaily', [['', t('Use default')], ['true', t('On')], ['false', t('Off')]], value.daily == null ? '' : String(value.daily))),
        field(t('File size limit (MB)'), numericInput('logSize', value.maxSizeMB, 1, 1024)),
        field(t('Retention (days)'), numericInput('logAge', value.maxAgeDays, 0, 3650)),
        field(t('Maximum backups'), numericInput('logBackups', value.maxBackups, 0, 10000)));
    return controls;
}

function readLog(values) {
    const result = {};
    const daily = values.get('logDaily');
    if (daily !== '') result.daily = daily === 'true';
    for (const [name, key] of [['logSize', 'maxSizeMB'], ['logAge', 'maxAgeDays'], ['logBackups', 'maxBackups']]) {
        if (values.get(name) !== '') result[key] = Number(values.get(name));
    }
    return result;
}

function secretField(name, label, configured, {rows = 0, hint = ''} = {}) {
    const row = element('div', null, 'secret-row');
    const mode = select(`${name}Action`, [['keep', t('Keep')], ['replace', t('Replace')], ['clear', t('Clear')]], 'keep');
    const value = rows ? textarea(name, '', rows) : input(name, '', {type: 'password', autocomplete: 'new-password'});
    value.classList.add('write-only');
    value.autocomplete = 'off';
    value.disabled = true;
    const entry = field(t('New {0}', label.toLowerCase()), value, hint);
    entry.hidden = true;
    row.append(field(label, mode, configured), entry);
    mode.addEventListener('change', () => {
        const replacing = mode.value === 'replace';
        entry.hidden = !replacing;
        value.disabled = !replacing;
        value.required = replacing;
        if (!replacing) value.value = '';
    });
    return row;
}

function parseArray(value, label) {
    let list;
    try {
        list = JSON.parse(value);
    } catch {
        throw new APIError(400, t('{0} must be a JSON array.', label));
    }
    if (!Array.isArray(list)) throw new APIError(400, t('{0} must be a JSON array.', label));
    return list;
}

function readSecret(values, name, transform = value => value) {
    const action = values.get(`${name}Action`);
    if (action === 'keep') return undefined;
    if (action === 'replace') return {action, value: transform(values.get(name))};
    return {action: 'clear'};
}

function configured(value) {
    return value ? t('Configured') : t('Empty');
}

function countConfigured(value) {
    return value ? t('{0} configured', value) : t('Empty');
}

function notificationFields(value = {}, app = false) {
    const controls = group(app ? t('Application notifications') : t('Notification defaults'));
    if (app) controls.append(field(t('Notification mode'), select('notificationMode', [['inherit', t('Use instance defaults')], ['override', t('Use application settings')], ['disabled', t('Disabled')]], value.mode || 'inherit')));
    controls.append(secretField('pushoverToken', t('Pushover token'), configured(value.pushoverTokenConfigured)),
        secretField('pushoverUsers', t('Pushover recipients'), countConfigured(value.pushoverUsersCount), {rows: 2, hint: t('Enter one recipient key per line.')}),
        secretField('dingtalkGroups', t('DingTalk groups'), countConfigured(value.dingtalkGroupsCount), {rows: 3, hint: t('Enter a JSON array of group objects with a secret and a mobiles array.')}));
    return controls;
}

function readNotifications(values, app = false) {
    const result = {
        pushoverToken: readSecret(values, 'pushoverToken'),
        pushoverUsers: readSecret(values, 'pushoverUsers', lines),
        dingtalkGroups: readSecret(values, 'dingtalkGroups', value => parseArray(value, t('DingTalk groups'))),
    };
    if (app) result.mode = values.get('notificationMode');
    return result;
}

function webhookFields(hook = {}) {
    const controls = group(t('Webhook'));
    controls.append(field(t('Webhook policy'), select('webhookEnabled', [['', t('Keep current policy')], ['true', t('Enabled')], ['false', t('Disabled')]], ''),
        hook.legacy ? t('Legacy policy') : hook.enabled ? t('Currently enabled') : t('Currently disabled')),
    field(t('Allowed events'), textarea('webhookEvents', hook.events?.join('\n')), t('Enter one event per line.')),
    field(t('Webhook command'), input('webhookCommand', hook.command)),
    field(t('Timeout (seconds)'), numericInput('webhookTimeout', hook.timeout ?? 0, 0, 86400, true)),
    secretField('webhookSecret', t('Signing secret'), configured(hook.secretConfigured)),
    secretField('webhookKey', t('Dedicated Key'), configured(hook.keyConfigured)));
    return controls;
}

function appFields(value, app) {
    const general = group(t('Process configuration'), 'fields');
    if (!value.appId) general.append(field(t('Application ID'), input('appId', '', {required: true, maxLength: 128})));
    const command = field(t('Start command'), input('command', value.command, {required: true}));
    command.classList.add('wide');
    general.append(field(t('Display name'), input('displayName', value.displayName, {maxLength: 256})), command,
        field(t('Stop command'), input('stopCommand', value.stopCommand)), field(t('Working directory'), input('directory', value.directory)));
    const user = input('user', value.user);
    user.readOnly = app?.capabilities?.userSwitching === false;
    general.append(field(t('Execution user'), user, user.readOnly ? t('This host cannot switch users.') : t('Leave blank to use the gopm service account.')),
        field(t('Start retries'), numericInput('startRetries', value.startRetries ?? 0, 0, 1000, true)),
        field(t('Start seconds'), numericInput('startSeconds', value.startSeconds ?? 0, 0, 86400, true)),
        field(t('Stop timeout (seconds)'), numericInput('stopTimeout', value.stopTimeout ?? 0, 0, 86400, true)),
        checkbox('startAuto', t('Start when gopm starts'), value.startAuto));
    const env = group(t('Environment'));
    env.append(secretField('environ', t('Environment variables'), countConfigured(value.environ?.count), {rows: 4, hint: t('Enter one NAME=value entry per line.')}));
    const jobs = group(t('Job presets'));
    jobs.append(field(t('Presets (JSON)'), textarea('jobs', JSON.stringify(value.jobs || [], null, 2), 5),
        t('Define id, enabled and executable. Optional fields include args, parameters, directory and timeoutSeconds. Parameters contain name and type.')));
    return [
        [t('Process'), general],
        [t('Environment'), env],
        [t('Logs'), logFields(value.log)],
        [t('Notifications'), notificationFields(value.notifications, true)],
        [t('Webhook'), webhookFields(value.webhook)],
        [t('Job presets'), jobs],
    ];
}

function appConfigSections(form, box, fields, initialSection) {
    const tabs = element('div', null, 'page-tabs config-tabs');
    tabs.setAttribute('role', 'tablist');
    tabs.setAttribute('aria-label', t('Configuration'));
    const sections = fields.map(([label, fieldset], index) => {
        const tab = button(label);
        const panel = element('div');
        tab.id = `app-config-tab-${index}`;
        panel.id = `app-config-section-${index}`;
        tab.setAttribute('role', 'tab');
        tab.setAttribute('aria-controls', panel.id);
        panel.setAttribute('role', 'tabpanel');
        panel.setAttribute('aria-labelledby', tab.id);
        panel.append(fieldset);
        tab.addEventListener('click', () => selectSection(index));
        tabs.append(tab);
        return {tab, panel, fieldset};
    });
    function selectSection(index) {
        box.dataset.configSection = index;
        sections.forEach(({tab, panel}, position) => {
            const selected = position === index;
            tab.setAttribute('aria-selected', selected);
            tab.tabIndex = selected ? 0 : -1;
            panel.hidden = !selected;
        });
    }
    tabs.addEventListener('keydown', event => {
        const index = sections.findIndex(({tab}) => tab === event.target);
        if (index < 0) return;
        const last = sections.length - 1;
        const next = {ArrowLeft: index === 0 ? last : index - 1, ArrowRight: index === last ? 0 : index + 1, Home: 0, End: last}[event.key];
        if (!Number.isInteger(next)) return;
        event.preventDefault();
        selectSection(next);
        sections[next].tab.focus();
    });
    let revealingInvalid = false;
    form.addEventListener('invalid', event => {
        if (revealingInvalid) return;
        const invalidGroup = event.target.closest('fieldset');
        const index = sections.findIndex(({fieldset}) => fieldset === invalidGroup);
        if (index < 0) return;
        revealingInvalid = true;
        selectSection(index);
        queueMicrotask(() => { revealingInvalid = false; });
    }, true);
    form.append(tabs, ...sections.map(({panel}) => panel));
    selectSection(initialSection);
}

function readAppFields(values, original = {}) {
    const command = values.get('command');
    if (!command.trim()) throw new APIError(400, t('Enter a start command.'));
    const requestedHook = values.get('webhookEnabled');
    const webhook = {
        enabled: requestedHook === '' ? undefined : requestedHook === 'true',
        events: lines(values.get('webhookEvents')),
        command: values.get('webhookCommand'),
        timeout: Number(values.get('webhookTimeout')),
        secret: readSecret(values, 'webhookSecret'),
        key: readSecret(values, 'webhookKey'),
    };
    if (webhook.enabled === true && (!webhook.command.trim() || !webhook.events.length)) {
        throw new APIError(400, t('An enabled webhook requires a command and at least one event.'));
    }
    const notifications = readNotifications(values, true);
    const patch = {
        displayName: values.get('displayName'), command, stopCommand: values.get('stopCommand'), directory: values.get('directory'), user: values.get('user'),
        startAuto: values.has('startAuto'), startRetries: Number(values.get('startRetries')), startSeconds: Number(values.get('startSeconds')), stopTimeout: Number(values.get('stopTimeout')),
        environ: readSecret(values, 'environ', value => {
            const entries = value.split(/\r?\n/).filter(line => line !== '');
            if (entries.some(line => line.indexOf('=') < 1)) throw new APIError(400, t('Use one NAME=value entry per line.'));
            return entries;
        }),
        log: readLog(values), notifications, webhook,
        jobs: parseArray(values.get('jobs'), t('Job presets')),
    };
    if (original.appId) {
        if (notifications.mode === original.notifications?.mode) delete notifications.mode;
        const unchangedEvents = JSON.stringify(webhook.events) === JSON.stringify(original.webhook?.events || []);
        if (unchangedEvents) delete webhook.events;
        if (webhook.command === original.webhook?.command) delete webhook.command;
        if (webhook.timeout === original.webhook?.timeout) delete webhook.timeout;
        for (const name of ['displayName', 'command', 'stopCommand', 'directory', 'user', 'startAuto', 'startRetries', 'startSeconds', 'stopTimeout']) {
            if (patch[name] === original[name]) delete patch[name];
        }
        if (JSON.stringify(patch.jobs) === JSON.stringify(original.jobs || [])) delete patch.jobs;
        if (['daily', 'maxSizeMB', 'maxAgeDays', 'maxBackups'].every(name => patch.log[name] === original.log?.[name])) delete patch.log;
    }
    return patch;
}

function draftMode(form, data, value, app) {
    if (!data || !['running', 'retry wait', 'stopping'].includes(data.processState) && app?.desiredState !== 'running') return false;
    const fields = ['command', 'stopCommand', 'directory', 'user', 'startRetries', 'startSeconds', 'stopTimeout'];
    const values = new FormData(form);
    return data.needsRestart || values.get('environAction') !== 'keep' || fields.some(name => String(value[name] ?? '') !== values.get(name));
}

function renderAppConfig(data, section = 0) {
    const id = data?.appId || '';
    const value = data?.config || {};
    const app = appList.find(item => item.id === id);
    const box = details(value.displayName || id || t('Register application'), id, 'config');
    const generation = appView;
    if (data) {
        const meta = element('div', null, 'item-meta');
        meta.append(element('code', id), badge(data.applyStatus), labeledValue(t('Saved version'), data.savedVersion),
            labeledValue(t('Applied version'), data.runningVersion || '—'), labeledValue(t('Process'), displayEnum(data.processState)));
        if (app?.capabilities?.platform) meta.append(labeledValue(t('Host OS'), app.capabilities.platform));
        if (app?.desiredState) meta.append(labeledValue(t('Desired state'), displayEnum(app.desiredState)));
        box.append(meta);
        if (data.applyError) box.append(element('p', safeDetail(data.applyError, t('The saved configuration could not be applied.')), 'notice error'));
        if (data.needsRestart) box.append(element('p', t('The saved configuration requires a restart to take effect.'), 'muted'));
        const actions = [button(t('Version history'), () => showAppHistory(data)), button(t('Reload configuration'), async () => {
            if (await confirmAction(t('Reload configuration'), t('Discard unsaved form changes and load the current version?'), t('Reload'))) await openApp(id, 'config', false);
        })];
        if (data.savedVersion !== data.runningVersion) actions.push(button(data.needsRestart ? t('Apply and restart') : t('Apply saved version'), async () => {
            if (data.needsRestart && !await confirmAction(t('Apply saved version'), t('Restart {0} to apply the saved version?', id), t('Apply and restart'))) return;
            await appMutation(id, '/apply', 'POST', {version: data.savedVersion}, generation);
        }));
        actions.push(button(t('Remove application'), () => runAppAction('remove', [
            {id, name: value.displayName, savedVersion: data.savedVersion},
        ], {drawerGeneration: generation}), 'danger'));
        box.append(actionBar(...actions));
    }
    const form = element('form', null, 'stack');
    form.autocomplete = 'off';
    appConfigSections(form, box, appFields(value, app), section);
    const save = submitButton(data ? t('Save draft') : t('Register application'), data ? '' : 'primary');
    save.value = data ? 'save' : 'apply';
    const controls = actionBar(save);
    controls.classList.add('app-form-actions');
    form.addEventListener('input', () => { appDirty = true; });
    form.addEventListener('change', () => { appDirty = true; });
    if (data) {
        const apply = submitButton(t('Save and apply'));
        apply.value = 'apply';
        const updateApplyLabel = () => { apply.textContent = draftMode(form, data, value, app) ? t('Save and restart') : t('Save and apply'); };
        form.addEventListener('input', updateApplyLabel);
        form.addEventListener('change', updateApplyLabel);
        updateApplyLabel();
        controls.append(apply);
    }
    form.append(controls);
    onSubmit(form, async (values, event) => {
        const mode = event.submitter?.value || (data ? 'save' : 'apply');
        const patch = readAppFields(values, value);
        if (data && mode === 'apply' && draftMode(form, data, value, app) && !await confirmAction(t('Save and restart'), t('Apply this configuration and restart {0}?', id), t('Save and restart'))) return;
        const body = data ? {...patch, mode, version: data.savedVersion} : {...patch, mode, appId: validAppID(values.get('appId'))};
        await appMutation(id || body.appId, '', data ? 'PATCH' : 'POST', body, generation);
    });
    box.append(form);
}

function versionError(error, resource) {
    if (error.status === 409 && error.currentVersion !== undefined) {
        throw new APIError(409, t('{0} is now at version {1}. Reload and compare your changes before saving again.', resource, error.currentVersion));
    }
    throw error;
}

async function appMutation(id, suffix, method, body, generation) {
    const url = method === 'POST' && !suffix ? '/apps' : `${appPath(id)}/config${suffix}`;
    let result;
    let failure;
    try {
        result = await api(url, {method, body});
    } catch (error) {
        if (!error.applyFailed) versionError(error, t('Application configuration'));
        failure = error.applyFailed;
        if (appView === generation) result = await api(`${appPath(id)}/config`);
    }
    if (!auth.authenticated) return;
    if (appView === generation && result) {
        appView++;
        renderAppConfig(result, Number(byId('app-details').dataset.configSection) || 0);
    }
    await loadApps();
    if (failure) message(failure, true);
    else message(result?.applyStatus === 'pending' ? t('Application draft saved.') : t('Application configuration applied.'));
}

function safeAppSnapshot(config) {
    const {appId, displayName, command, stopCommand, directory, user, startAuto, startRetries, startSeconds, stopTimeout, log, jobs} = config;
    return {appId, displayName, command, stopCommand, directory, user, startAuto, startRetries, startSeconds, stopTimeout, log, jobs,
        environmentEntries: config.environ?.count || 0,
        notifications: {mode: config.notifications?.mode, pushoverTokenConfigured: config.notifications?.pushoverTokenConfigured,
            pushoverUsersCount: config.notifications?.pushoverUsersCount, dingtalkGroupsCount: config.notifications?.dingtalkGroupsCount},
        webhook: {enabled: config.webhook?.enabled, command: config.webhook?.command, timeout: config.webhook?.timeout, events: config.webhook?.events,
            secretConfigured: config.webhook?.secretConfigured, keyConfigured: config.webhook?.keyConfigured}};
}

function snapshot(label, data) {
    const section = element('details');
    const output = element('pre', JSON.stringify(data, null, 2));
    output.tabIndex = 0;
    section.append(element('summary', label), output);
    return section;
}

async function showAppHistory(data) {
    const generation = appView;
    const result = await api(`${appPath(data.appId)}/config/history`);
    if (generation !== appView) return;
    const version = await showDialog(t('Application version history'), finish => {
        const list = element('div', null, 'stack');
        for (const revision of result.history) {
            const row = element('article', null, 'item');
            row.append(element('h3', t('Version {0} · {1}', revision.version, displayEnum(revision.action))), element('p', dateText(revision.at), 'muted'));
            if (revision.config) {
                row.append(snapshot(t('View configuration'), safeAppSnapshot(revision.config)));
                if (revision.version !== data.savedVersion) row.append(button(t('Restore as draft'), () => finish(revision.version)));
            }
            list.append(row);
        }
        return list;
    });
    if (version == null || !await confirmAction(t('Restore application version'), t('Save version {0} as a new draft?', version), t('Restore as draft'))) return;
    await appMutation(data.appId, '/rollback', 'POST', {version: data.savedVersion, targetVersion: version, mode: 'save'}, generation);
}

byId('new-app').addEventListener('click', event => void perform(event.currentTarget, async () => {
    if (!await allowAppNavigation()) return;
    if (!appDrawer.open) appReturnFocus = event.currentTarget;
    appView++;
    stopLogStream?.();
    renderAppConfig();
    byId('app-detail-title').focus({preventScroll: true});
}));

const updateStatuses = {
    available: 'An update is available.',
    up_to_date: 'gopm is up to date on this channel.',
    no_release: 'No releases are available on this channel.',
    no_package: 'The latest release has no package for this host.',
    incompatible_release: 'This release predates guardian and cannot be installed as an update.',
    unknown_version: 'A release package is available. The installed build has no comparable version.',
};

function updateReleaseURL(value) {
    if (typeof value !== 'string') return '';
    const prefix = '/navyran/gopm/releases/tag/';
    try {
        const url = new URL(value);
        if (url.origin === 'https://github.com' && !url.username && !url.password &&
            url.pathname.startsWith(prefix) && url.pathname.length > prefix.length) return url.href;
    } catch {
        // Leave invalid release links hidden.
    }
    return '';
}

function startUpdateCheck() {
    if (updates && updates.session === auth.csrf) return;
    updates = {session: auth.csrf, channel: ''};
    void checkUpdate('');
}

function renderUpdate() {
    const result = updates?.result;
    const available = result?.status === 'available';
    const canInstall = available || result?.status === 'unknown_version';
    const releaseDetails = byId('update-release-details');
    const releaseLink = byId('update-release-url');
    const releaseURL = updateReleaseURL(result?.releaseURL);
    const latest = typeof result?.latestVersion === 'string' ? result.latestVersion : '';
    const asset = typeof result?.asset === 'string' ? result.asset : '';

    byId('update-current-version').textContent = updates?.currentVersion || '—';
    byId('update-channel').value = updates?.channel || '';
    byId('update-refresh').disabled = !updates || Boolean(updates.request);
    const status = byId('update-status');
    const resultStatus = result ? t(updateStatuses[result.status]) : '';
    status.className = updates?.error ? 'notice error' : 'muted';
    status.textContent = updates?.error || (updates?.request ? t('Checking GitHub for updates…') : resultStatus);

    releaseDetails.replaceChildren();
    if (latest) releaseDetails.append(labeledValue(t('Latest release'), latest));
    if (asset) releaseDetails.append(labeledValue(t('Package'), asset));
    releaseDetails.hidden = !latest && !asset;
    if (releaseURL) releaseLink.setAttribute('href', releaseURL);
    else releaseLink.removeAttribute('href');
    releaseLink.hidden = !releaseURL;
    byId('update-instructions').hidden = !canInstall;
    byId('update-actions').hidden = !canInstall && !releaseURL;

    const announcement = available ? t('gopm update available') : '';
    const noticeText = available && latest ? `${announcement} · ${latest}` : announcement;
    const notice = byId('update-notice-text');
    byId('update-notice').hidden = !available;
    if (notice.textContent !== noticeText) notice.textContent = noticeText;
}

async function checkUpdate(channel, refresh = false) {
    const state = updates;
    const activeSession = () => auth.authenticated && state && state.session === auth.csrf;
    if (!activeSession() || state.request?.channel === channel) return;
    const request = {channel};
    const current = () => activeSession() && updates === state && state.request === request;
    if (state.channel !== channel) state.result = undefined;
    state.channel = channel;
    state.request = request;
    state.error = '';
    renderUpdate();

    const query = new URLSearchParams();
    if (channel) query.set('channel', channel);
    if (refresh) query.set('refresh', '1');
    const search = query.toString();
    const path = search ? `/update?${search}` : '/update';
    try {
        const result = await api(path, {recover: false});
        if (!current()) return;
        if (typeof result?.currentVersion !== 'string' || !['stable', 'dev'].includes(result.channel) ||
            (channel && result.channel !== channel) || !Object.hasOwn(updateStatuses, result.status)) {
            throw new APIError(0);
        }
        state.channel = result.channel;
        state.currentVersion = result.currentVersion;
        state.result = result;
    } catch (error) {
        if (!current()) return;
        if (error.status === 401) await recoverSession();
        if (!current()) return;
        state.error = error.status === 429 ? statusMessages[429] : t('Could not check GitHub for updates. Try again.');
    } finally {
        if (current()) {
            state.request = undefined;
            renderUpdate();
        }
    }
}

function showUpgradeInstructions() {
    const result = updates?.result;
    if (result?.status !== 'available' && result?.status !== 'unknown_version') return;
    const unversioned = result.status === 'unknown_version';
    return showDialog(t('Upgrade instructions'), () => {
        const content = element('div', null, 'stack');
        if (unversioned) content.append(element('p', t(updateStatuses.unknown_version)));
        content.append(
            element('p', t('Stop all gopm instances using this executable and stop the jobs in any service manager that could restart them.')),
            element('p', t('On the host, run the command with that same gopm executable. Replace <main-config-path> with the path to the main configuration file.')),
            element('pre', `gopm --conf <main-config-path> update-self --channel ${result.channel}${unversioned ? ' --allow-unversioned' : ''}`),
            element('p', t('When the upgrade succeeds, restart gopm yourself or start it through your service manager.')),
        );
        return content;
    });
}

byId('update-channel').addEventListener('change', event => {
    const channel = event.currentTarget.value;
    if (channel === 'stable' || channel === 'dev') void checkUpdate(channel);
});
byId('update-refresh').addEventListener('click', () => {
    if (!byId('update-refresh').disabled) void checkUpdate(updates.channel, true);
});
for (const id of ['update-instructions', 'update-notice-instructions']) {
    byId(id).addEventListener('click', () => void showUpgradeInstructions());
}

async function loadSettings() {
    const generation = ++settingsLoad;
    const settings = await api('/settings');
    if (generation === settingsLoad) renderSettings(settings);
}

function listenerCandidate(values) {
    const address = values.get('address').trim();
    if (!address) throw new APIError(400, t('Enter a listener address and port.'));
    return {address, allowRemote: values.has('allowRemote')};
}

function settingsForm(name, fields, changes, preserveDrafts) {
    const target = settingsFormTarget(name);
    if (preserveDrafts && target.firstElementChild?.dataset.edited) return;
    const generation = settingsLoad;
    const form = element('form', null, 'panel detail stack');
    form.autocomplete = 'off';
    const markEdited = () => { form.dataset.edited = 'true'; };
    form.addEventListener('input', markEdited);
    form.addEventListener('change', markEdited);
    const save = submitButton(t('Save settings'));
    const controls = actionBar(save);
    if (name === 'network') {
        controls.prepend(button(t('Check listener'), async () => {
            const result = await api('/settings/listener/validate', {method: 'POST', body: listenerCandidate(new FormData(form))});
            if (result.available) message(t('Listener is available.'));
        }));
    }
    form.append(fields, controls);
    onSubmit(form, async values => {
        form.inert = true;
        try {
            const patch = await changes(values);
            if (!patch || generation !== settingsLoad) return;
            if (!Object.keys(patch).length) {
                delete form.dataset.edited;
                message(t('Settings are already up to date.'));
                return;
            }
            let result;
            try {
                result = await api('/settings', {method: 'PATCH', body: {version: settingsData.version, ...patch}});
            } catch (error) {
                versionError(error, t('Instance settings'));
            }
            if (generation !== settingsLoad) return;
            delete form.dataset.edited;
            renderSettings(result, true);
            message(name === 'network' && result.pendingListener ? t('Settings saved. The listener change is staged.') : t('Settings saved.'));
        } finally {
            form.inert = false;
        }
    });
    target.replaceChildren(form);
}

function renderSettings(settings, preserveDrafts = false) {
    settingsData = settings;
    const generation = settingsLoad;
    const pending = settings.pendingListener;
    const info = element('div', null, 'panel detail');
    const current = element('div', null, 'item-meta');
    current.append(labeledValue(t('Active listener'), settings.address), labeledValue(t('Access'), settings.allowRemote ? t('Remote enabled') : t('Local only')), labeledValue(t('Version'), settings.version));
    info.append(element('h2', t('Listener status')), current);
    if (settings.listenerError) info.append(element('p', safeDetail(settings.listenerError, t('The listener change failed.')), 'notice error'));
    if (pending) {
        const stage = element('div', null, 'item-meta');
        stage.append(labeledValue(pending.armed ? t('Handoff in progress') : t('Staged address'), pending.address), labeledValue(t('Access'), pending.allowRemote ? t('Remote enabled') : t('Local only')));
        info.append(stage);
        if (!settings.listenerApplyAvailable) info.append(element('p', t('Applying a staged listener requires guardian mode.'), 'muted'));
        else if (!pending.armed) info.append(button(t('Apply staged listener'), () => applyListener(settings, generation), 'primary'));
    }
    byId('listener-status').replaceChildren(info);

    const general = group(t('General'), 'fields');
    general.append(field(t('Instance name'), input('name', settings.name, {maxLength: 256})),
        field(t('Distributed master'), input('master', settings.master), t('Enter host:port.')),
        field(t('Client URL'), input('clientURL', settings.clientURL, {type: 'url'}), t('Enter an HTTP or HTTPS URL.')));
    settingsForm('general', general, values => Object.fromEntries(
        [...values].filter(([name, value]) => value !== (settings[name] || ''))), preserveDrafts);

    const network = group(t('Network'), 'fields');
    const initialAddress = pending?.address || settings.address;
    const initialRemote = pending?.allowRemote ?? settings.allowRemote;
    network.append(field(t('Listener address'), input('address', initialAddress, {required: true}), t('Enter an IP address or localhost and a port.')),
        checkbox('allowRemote', t('Allow remote access'), initialRemote));
    settingsForm('network', network, async values => {
        const plan = listenerCandidate(values);
        if (plan.address === initialAddress && plan.allowRemote === initialRemote) return {};
        if (plan.allowRemote && !auth.protected) throw new APIError(403, t('Set up an administrator in Security before enabling remote access.'));
        if (plan.allowRemote && !await requireRecent()) return null;
        return plan;
    }, preserveDrafts);

    settingsForm('logging', logFields(settings.log), values => {
        const log = readLog(values);
        return ['daily', 'maxSizeMB', 'maxAgeDays', 'maxBackups'].some(name => settings.log?.[name] !== log[name]) ? {log} : {};
    }, preserveDrafts);
    settingsForm('notifications', notificationFields(settings.notifications), values => {
        const notifications = readNotifications(values);
        return Object.values(notifications).some(value => value !== undefined) ? {notifications} : {};
    }, preserveDrafts);
}

async function applyListener(settings, generation) {
    const pending = settings.pendingListener;
    if (!await confirmAction(t('Apply staged listener'), t('Restart gopm to switch to {0}? The browser may need to reconnect.', pending.address), t('Apply staged listener'))) return;
    if ((pending.allowRemote || !auth.local) && !await requireRecent()) return;
    let result;
    try {
        result = await api('/settings/listener/apply', {method: 'POST', body: {version: settings.version}});
    } catch (error) {
        versionError(error, t('Instance settings'));
    }
    if (generation !== settingsLoad) return;
    renderSettings({...settingsData, pendingListener: {...pending, armed: true}}, true);
    message(t('Listener handoff accepted{0}. Reconnect at {1} to verify the active listener.', result.operationId ? ` (${result.operationId})` : '', pending.address));
}

byId('refresh-settings').addEventListener('click', event => void perform(event.currentTarget, async () => {
    if (hasSettingsDraft() && !await confirmAction(t('Reload settings'), t('Discard unsaved form changes and load the current version?'), t('Reload'))) return;
    await loadSettings();
}));

function invalidateImport() {
    importGeneration++;
    importPlan = null;
    byId('import-results').replaceChildren();
    byId('import-actions').replaceChildren();
    byId('import-preview').hidden = true;
}

function settingsSnapshot(settings) {
    const {version, name, address, allowRemote, master, clientURL, log, pendingListener} = settings;
    return {version, name, address, allowRemote, master, clientURL, log, pendingListener,
        notifications: {pushoverTokenConfigured: settings.notifications?.pushoverTokenConfigured,
            pushoverUsersCount: settings.notifications?.pushoverUsersCount, dingtalkGroupsCount: settings.notifications?.dingtalkGroupsCount}};
}

function renderImport(plan) {
    const target = byId('import-results');
    const actions = byId('import-actions');
    const apps = plan.preview.apps || [];
    const settings = plan.preview.settings;
    const sections = [];
    const controls = [];
    if (apps.length) {
        const list = element('section', null, 'stack');
        list.append(element('h3', plan.savedApps ? t('Saved application drafts') : t('Application changes')));
        for (const app of apps) {
            const item = element('article', null, 'item');
            const caption = element('div', null, 'bar');
            caption.append(element('strong', app.appId || t('Missing application ID')), badge(app.error ? 'invalid' : app.action));
            item.append(caption, element('p', t('Version {0}', app.version), 'muted'));
            if (app.error) item.append(element('p', safeDetail(app.error, t('The application configuration is invalid.')), 'notice error'));
            if (app.config) item.append(snapshot(t('View configuration'), safeAppSnapshot(app.config)));
            if (plan.savedApps) item.append(button(t('Open configuration'), async () => {
                history.pushState(null, '', '#apps');
                showPage();
                await openApp(app.appId, 'config');
            }));
            list.append(item);
        }
        sections.push(list);
        if (!plan.savedApps && apps.some(app => app.action !== 'unchanged') && apps.every(app => !app.error)) {
            controls.push(button(t('Save application drafts'), () => commitImport(plan, 'apps'), 'primary'));
        }
    }
    if (settings) {
        const section = element('section', null, 'stack');
        section.append(element('h3', plan.savedSettings ? t('Saved instance settings') : t('Proposed instance settings')), snapshot(t('View settings'), settingsSnapshot(settings)));
        if (plan.preview.settingsError) section.append(element('p', safeDetail(plan.preview.settingsError, t('The instance settings could not be validated.')), 'notice error'));
        else if (!plan.savedSettings) controls.push(button(t('Save instance settings'), () => commitImport(plan, 'settings'), 'primary'));
        sections.push(section);
    }
    target.replaceChildren(...sections);
    if (!sections.length) empty(target, t('There are no settings or application changes to import.'));
    actions.replaceChildren(...controls);
    byId('import-preview').hidden = false;
}

byId('import-yaml').addEventListener('input', invalidateImport);
byId('import-file').addEventListener('change', event => {
    const file = event.currentTarget.files[0];
    invalidateImport();
    const generation = importGeneration;
    if (!file) return;
    void perform(null, async () => {
        if (file.size > 2 * 1024 * 1024) throw new APIError(413);
        const yaml = await file.text();
        if (generation !== importGeneration) return;
        byId('import-yaml').value = yaml;
    });
});

onSubmit(byId('import-form'), async () => {
    const yaml = byId('import-yaml').value;
    invalidateImport();
    const generation = importGeneration;
    if (!yaml.trim()) throw new APIError(400, t('Choose a YAML file or enter YAML contents.'));
    const preview = await api('/config/import/preview', {method: 'POST', body: {yaml}});
    if (generation !== importGeneration) return;
    importPlan = {preview, savedApps: false, savedSettings: false};
    renderImport(importPlan);
    if (!byId('section-backup-import').hidden && page === 'backup') byId('import-title').focus();
});

async function commitImport(plan, resource) {
    if (plan !== importPlan || plan.committing) return;
    plan.committing = true;
    try {
        const isApps = resource === 'apps';
        const generation = importGeneration;
        const label = isApps ? t('Save application drafts') : t('Save instance settings');
        if (!await confirmAction(label, isApps ? t('Save these application settings as drafts for review and application?') : t('Replace the instance settings with the previewed values?'), label)) return;
        if (!isApps && plan.preview.settings.pendingListener?.allowRemote) {
            if (!auth.protected) throw new APIError(403, t('Set up an administrator in Security before enabling remote access.'));
            if (!await requireRecent()) return;
        }
        if (generation !== importGeneration) return;
        const body = {yaml: byId('import-yaml').value, resource};
        if (isApps) body.versions = Object.fromEntries(plan.preview.apps.map(app => [app.appId, app.version]));
        else body.settingsVersion = plan.preview.settings.version;
        let result;
        try {
            result = await api('/config/import', {method: 'POST', body});
        } catch (error) {
            if (error.status === 409) throw new APIError(409, t('The configuration changed after preview. Preview this YAML again before saving.'));
            throw error;
        }
        if (generation !== importGeneration) return;
        if (isApps) {
            plan.savedApps = true;
            plan.preview.apps = result.apps;
        } else {
            plan.savedSettings = true;
            plan.preview.settings = result.settings;
        }
        if ((!plan.preview.apps.some(app => app.action !== 'unchanged') || plan.savedApps) && (!plan.preview.settings || plan.savedSettings)) byId('import-form').reset();
        renderImport(plan);
        message(isApps ? t('Application drafts saved. Open each configuration to apply it.') : t('Instance settings imported.'));
    } finally {
        plan.committing = false;
    }
}

byId('export-config').addEventListener('click', event => void perform(event.currentTarget, async () => {
    const generation = managementVersion;
    const data = await api('/config/export', {format: 'blob'});
    if (generation !== managementVersion) return;
    const url = URL.createObjectURL(data);
    const download = element('a');
    download.href = url;
    download.download = 'gopm-config.yml';
    document.body.append(download);
    download.click();
    download.remove();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
}));

gopmLocale.init({hasUnsavedInput: () => {
    const entry = byId('entry-form').elements;
    const credentials = byId('password-form').elements;
    return Boolean(appDirty || entry.username.value || entry.password.value || credentials.password.value ||
        credentials.newPassword.value || (auth.protected && credentials.username.value !== (auth.username || '')) ||
        byId('import-yaml').value || byId('import-file').files.length || hasSettingsDraft());
}});
renderExecutions();
void perform(null, async () => {
    try {
        await refreshAuth();
        displayAuth();
    } catch (error) {
        byId('loading').textContent = t('Could not load the control plane. Reload this page to try again.');
        throw error;
    }
});
