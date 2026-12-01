#!/usr/bin/env node
'use strict';
const { fromRepositoryRoot } = require('../helpers/repository-root');

const assert = require('assert');
const fs = require('fs');
const core = require(fromRepositoryRoot('public', 'admin', 'hash-regions.js'));

const queue = {
  pendingCount: 2,
  total: 5,
  offset: 0,
  limit: 50,
  proposals: [
    {
      proposalId: 4, proposalName: '#new bay', parentName: '#existing bay',
      note: 'visitor source note', noteRedacted: false,
      geometryJson: '{"type":"Polygon","coordinates":[[[0,0],[1,0],[1,1],[0,0]]]}',
      status: 'pending', revision: 1, submittedAt: '2026-11-20T09:00:00+00:00',
      updatedAt: '2026-11-20T09:00:00+00:00',
    },
    {
      proposalId: 6, proposalName: '#quiet cove', parentName: '',
      note: 'masked text', noteRedacted: true,
      geometryJson: '', status: 'rejected', revision: 3,
      submittedAt: '2026-11-19T08:00:00+00:00', updatedAt: '2026-11-20T10:00:00+00:00',
    },
  ],
  approved: [
    { name: '#existing bay', parentName: '', geometryJson: '{"type":"Polygon","coordinates":[[[9,9],[10,9],[10,10],[9,9]]]}' },
  ],
};
assert.equal(core.proposalQueueSummary(queue), 'Pending proposals: 2 of 5 recorded.', 'queue status counts pending and total threads');
assert.equal(core.proposalQueueSummary({ pendingCount: 0, total: 0 }), 'No proposal threads recorded.', 'empty queue says so plainly');
assert.equal(core.proposalDisplayNote({ note: 'masked text', noteRedacted: true }), 'Note redacted.', 'redacted head note shows a tombstone, never the masked text');
assert.equal(core.proposalDisplayNote({ note: 'visitor source note', noteRedacted: false }), 'visitor source note', 'plain note survives verbatim for admin review');
const history = [
  { eventId: 1, kind: 'submitted', actorType: 'visitor', actorLabel: '', note: 'visitor source note', redacted: false, snapshotName: '#new bay' },
  { eventId: 2, kind: 'approve', actorType: 'admin', actorLabel: 'mod', note: '', redacted: false, snapshotName: '#new bay' },
  { eventId: 3, kind: 'reject', actorType: 'admin', actorLabel: 'mod', note: 'duplicate of existing bay', redacted: false, snapshotName: '#quiet cove' },
  { eventId: 4, kind: 'redaction', actorType: 'admin', actorLabel: 'mod', note: 'masked email contact', redacted: true, snapshotName: '#quiet cove' },
];
assert.equal(core.proposalEventTombstone(history[3]), '[redacted — reason retained in this row]', 'redaction tombstone marks the row without erasing identity');
assert.equal(core.proposalEventTombstone(history[2]), 'duplicate of existing bay', 'admin rejection reason stays readable in permanent history');
assert.deepEqual(core.proposalEventView(history[1]), ['approve', 'mod', ''], 'admin decisions stay attributed to the acting administrator');
assert.equal(core.proposalHistoryPath(4), '/api/admin/proposals/hash-regions/4', 'history path keeps the numeric thread id in the URL tail');
// PRO-1427 finding 6: the queue window is status-filtered and paginated, so
// its path comes from a validating helper. The helper must still resolve to
// the authenticated admin endpoint — same base path, whitelisted status only.
assert.equal(core.proposalQueuePath('all', 0), '/api/admin/proposals/hash-regions?status=all', 'queue path targets the authenticated admin endpoint with the requested status');
assert.equal(core.proposalQueuePath('', 50), '/api/admin/proposals/hash-regions?status=pending&offset=50', 'an unknown or missing status keeps the default pending window and carries the offset');
assert.throws(() => core.proposalHistoryPath('4; inject'), /numeric/, 'non-numeric thread ids cannot smuggle a history path');
assert.throws(() => core.proposalActionPath('delete'), /unknown moderation action/, 'unknown moderation actions are refused');
assert.equal(core.proposalActionPath('reject'), '/api/admin/proposals/hash-regions/reject', 'reject posts to the moderation endpoint');
assert.equal(core.proposalDecisionText({ proposalId: 4, proposalName: '#new bay', revision: 2, status: 'approved' }),
  'Thread #new bay settled as approved at revision 2.', 'decision confirmation reports the settled state without promising publication timing');

const editorHTML = fs.readFileSync(fromRepositoryRoot('public', 'admin', 'hash-regions.html'), 'utf8');
const adminHTML = fs.readFileSync(fromRepositoryRoot('public', 'admin', 'region-proposals.html'), 'utf8');
const adminJS = fs.readFileSync(fromRepositoryRoot('public', 'admin', 'hash-regions.js'), 'utf8');
assert.doesNotMatch(editorHTML, /proposal-review-section/, 'Regions contains no duplicate or hidden proposal queue');
assert.match(adminHTML, /id="proposal-review-section"/, 'dedicated proposal page carries the review section');
assert.doesNotMatch(adminHTML, /id="region-editor-list"/, 'proposal page does not depend on editor form nodes');
assert.match(adminHTML, /id="proposal-queue-status"[^>]*role="status"/, 'queue count is announced to assistive tech');
assert.match(adminHTML, /id="proposal-queue-list"/, 'queue rows render into a dedicated container');
assert.match(adminHTML, /id="proposal-reject-reason"/, 'rejection exposes a required admin reason field');
assert.match(adminHTML, /id="proposal-comment-form"/, 'discussion comments live in an explicit form');
assert.match(adminHTML, /id="proposal-redact-note-btn"/, 'head-note redaction is an explicit control');
assert.match(adminHTML, /id="proposal-event-redact-btn"/, 'history redaction is a separate control');
assert.match(adminJS, /fetchJSON\(core\.proposalQueuePath\(/, 'queue loads through the authenticated CSRF-aware fetch via the validating path helper');
assert.match(adminJS, /proposalQueueSummary\(/, 'queue status renders through the shared summary helper');
assert.match(adminJS, /proposalDisplayNote\(/, 'head notes render with redaction tombstones');
assert.match(adminJS, /proposalLayer/, 'candidate geometry previews on its own review layer');
assert.match(adminJS, /L\.geoJSON\(proposalGeometry/, 'the stored candidate boundary is drawn on the map');
assert.match(adminJS, /core\.proposalHistoryPath\(/, 'thread history fetches through the validating path helper');
assert.match(adminJS, /proposalEventTombstone\(/, 'history rows display redaction tombstones');
assert.match(adminJS, /expectedRevision/, 'moderation writes carry the revision the admin read so concurrent edits conflict instead of overwrite');
assert.match(adminJS, /proposalDecisionText\(/, 'decisions confirm the settled thread state');
assert.doesNotMatch(adminJS, /window\.location[\s\S]{0,40}proposal-queue/, 'the private queue never navigates away on reload failure');
// PRO-1427 findings 3 & 4 static guards: the correction/redaction surface
// must speak the registered server contract (behavioral proof runs below).
assert.match(adminHTML, /id="proposal-revise-geometry"/, 'the review form exposes a proposal geometry correction control');
assert.match(adminHTML, /id="proposal-redact-reason"/, 'redaction exposes a required reason field');
assert.doesNotMatch(adminJS, /\/api\/admin\/proposals\/hash-regions\/event-redact/, 'no handler calls the unregistered /event-redact path');
assert.match(core.proposalActionPath('redact-event'), /\/redact-event$/, 'the validated action map resolves event redaction to the registered route');
console.log('admin hash-region proposal queue, discussion, and history UI contracts hold');

// ── PRO-1427 findings 3 & 4: the registered admin correction/redaction
// handlers must speak the server's real contract. These regressions execute
// the production IIFE against a DOM/Leaflet stub and inspect the POST bodies
// the real click handlers dispatch; they are behavioral, not source regexes.

const CORRECTED_GEOMETRY = {
  type: 'Polygon',
  coordinates: [[[0, 0], [2, 0], [2, 2], [0, 2], [0, 0]]],
};
const STORED_GEOMETRY = JSON.parse(queue.proposals[0].geometryJson);

function adminHarness(historyResponse) {
  const vm = require('vm');
  function element(seed) {
    const handlers = {};
    return Object.assign({
      handlers, children: [], value: '', checked: false, disabled: false,
      style: { setProperty() {}, removeProperty() {} },
      classList: { toggle() {}, add() {}, remove() {} },
      textContent: '',
      setAttribute() {}, getAttribute() { return ''; },
      querySelector(selector) { return selector === '.is-selected' ? null : element(); }, querySelectorAll() { return []; },
      addEventListener(type, callback) { handlers[type] = callback; },
      fire(type, event = {}) { if (handlers[type]) handlers[type](event); },
      appendChild(child) { child.parentNode = this; this.children.push(child); },
      removeChild(child) { child.parentNode = null; this.children.splice(this.children.indexOf(child), 1); },
      get firstChild() { return this.children[0]; },
      get options() { return this.children; },
    }, seed || {});
  }
  const elements = new Map();
  const document = {
    getElementById(id) {
      if (!elements.has(id)) elements.set(id, element());
      return elements.get(id);
    },
    createElement: element, createTextNode: element, documentElement: element(),
    cookie: 'corescope_admin_csrf=tok',
    body: { classList: { add() {}, remove() {} }, appendChild() {} },
  };
  function layer() {
    return { layers: [], addTo(target) { if (target && target.layers) target.layers.push(this); return this; },
      clearLayers() { this.layers = []; }, getBounds() { return { isValid() { return true; } }; } };
  }
  const map = { handlers: {}, setView() { return this; }, on() {}, fitBounds() {},
    getContainer() { return element(); }, getPane() { return null; } };
  const L = { map() { return map; }, tileLayer: layer, layerGroup: layer, geoJSON: layer, polyline: layer };
  const posts = [];
  function respond(body) {
    return { ok: true, status: 200, json() { return Promise.resolve(body); } };
  }
  const HISTORY_PAGE = { proposalId: 4, total: 1, offset: 0, limit: 100, hasMore: false, events: [
    { eventId: 1, proposalId: 4, revision: 1, kind: 'submitted', actorType: 'visitor', actorLabel: '',
      note: 'visitor source note', redacted: false, snapshotName: '#new bay' },
  ] };
  function fetchImpl(url, opts) {
    const path = String(url);
    if (path === '/api/admin/me') return Promise.resolve(respond({ username: 'mod' }));
    if (path === '/api/config/client') return Promise.resolve(respond({}));
    if (path === '/api/admin/hash-regions') return Promise.resolve(respond({ hashRegionDefinitions: [] }));
    if (path === '/geo/us-counties.geojson') return Promise.resolve(respond({ type: 'FeatureCollection', features: [] }));
    if (path.startsWith('/api/admin/proposals/hash-regions')) {
      if (!opts || opts.method !== 'POST') {
        const id = /^\/api\/admin\/proposals\/hash-regions\/(\d+)(?:\?|$)/.exec(path);
        if (id && historyResponse) return historyResponse(Number(id[1])).then(respond);
        return Promise.resolve(respond(path.endsWith('/4') ? HISTORY_PAGE : queue));
      }
      posts.push({ path, body: JSON.parse(opts.body) });
      return Promise.resolve(respond({ proposalId: 4, proposalName: '#new bay', parentName: '', revision: 2, status: 'pending' }));
    }
    throw new Error('unexpected fetch in admin harness: ' + path);
  }
  const consoleShim = { log() {}, warn() {}, error() {} };
  const window = { addEventListener() {}, HashRegionAdminCore: core, location: {}, renderAccountMenu() {} };
  vm.runInNewContext(adminJS, {
    window, document, L, fetch: fetchImpl, console: consoleShim,
    getComputedStyle() { return { getPropertyValue() { return ''; } }; },
    MutationObserver: class { observe() {} },
    setTimeout, clearTimeout,
    localStorage: { getItem() { return null; }, setItem() {} },
  }, { filename: 'public/admin/hash-regions.js' });
  function flush(rounds) {
    let chain = Promise.resolve();
    for (let i = 0; i < (rounds || 6); i++) chain = chain.then(() => new Promise((resolve) => setTimeout(resolve, 0)));
    return chain;
  }
  function control(id) { return document.getElementById(id); }
  async function selectPendingThread() {
    await flush(12); // startup: /api/admin/me, definitions, map config, counties, queue
    assert.ok(control('proposal-queue-list').children.length, 'startup finished and the proposal queue rendered');
    posts.length = 0;
    const card = control('proposal-queue-list').children[0];
    const reviewButton = card.children[0].children[1]; // Review button inside the thread head
    assert.equal(reviewButton.textContent, 'Review', 'the rendered thread offers a Review control');
    reviewButton.fire('click');
    await flush(8); // history load settles; every event row is rendered
    posts.length = 0;
  }
  return { window, control, posts, flush, selectPendingThread };
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((accept, refuse) => { resolve = accept; reject = refuse; });
  return { promise, resolve, reject };
}

function historyPage(proposalId, note) {
  return { proposalId, total: 1, offset: 0, limit: 100, hasMore: false, events: [
    { proposalId, eventId: proposalId * 10, kind: 'submitted', revision: 1, note },
  ] };
}

const adminFailures = [];
async function adminRegression(name, test) {
  try { await test(); console.log('PASS: ' + name); }
  catch (error) { adminFailures.push(error); console.error('FAIL: ' + name + '\n' + (error && error.stack)); }
}

(async () => {
  await adminRegression('a late A history response cannot replace B or retarget event redaction', async () => {
    const a = deferred(), b = deferred();
    const h = adminHarness(id => (id === 4 ? a : b).promise);
    await h.flush();
    const cards = h.control('proposal-queue-list').children;
    cards[0].children[0].children[1].fire('click');
    cards[1].children[0].children[1].fire('click');
    b.resolve(historyPage(6, 'event from B'));
    await h.flush();
    a.resolve(historyPage(4, 'stale event from A'));
    await h.flush();

    const rows = h.control('proposal-history-list').children;
    assert.equal(rows.length, 1, 'A must not append to the selected window');
    assert.equal(rows[0].children[0].children[2].textContent, 'event from B');
    rows[0].fire('click');
    h.control('proposal-redact-reason').value = 'fixture reason';
    h.control('proposal-event-redact-btn').fire('click');
    await h.flush();
    assert.deepEqual(h.posts[0].body, { proposalId: 6, expectedRevision: 3, eventId: 60, reason: 'fixture reason' });
  });

  await adminRegression('a retired history request cannot report an error after returning to the same thread', async () => {
    const firstA = deferred(), secondA = deferred(), b = deferred();
    const requests = { 4: [firstA, secondA], 6: [b] };
    const h = adminHarness(id => requests[id].shift().promise);
    await h.flush();
    const cards = h.control('proposal-queue-list').children;
    [0, 1, 0].forEach(index => cards[index].children[0].children[1].fire('click'));
    secondA.resolve(historyPage(4, 'current event from A'));
    await h.flush();
    const status = h.control('proposal-history-status').textContent;
    b.resolve(historyPage(6, 'retired event from B'));
    await h.flush();
    firstA.reject(new Error('retired request failed'));
    await h.flush();
    assert.equal(h.control('proposal-history-status').textContent, status);
    assert.equal(h.control('proposal-history-list').children.length, 1);
  });

  await adminRegression('Save correction posts the server schema: name, note and a corrected geometry', async () => {
    const h = adminHarness();
    await h.selectPendingThread();
    h.control('proposal-revise-name').value = 'renamed bay';
    h.control('proposal-revise-note').value = 'corrected note';
    const geometryControl = h.control('proposal-revise-geometry');
    assert.ok(geometryControl, 'the review form exposes a proposal geometry correction control');
    geometryControl.value = JSON.stringify(CORRECTED_GEOMETRY);
    h.control('proposal-revise-btn').fire('click');
    await h.flush();
    const revise = h.posts.filter((p) => p.path.endsWith('/revise'))[0];
    assert.ok(revise, 'Save correction dispatches one POST to the registered revise route');
    assert.equal(revise.path, '/api/admin/proposals/hash-regions/revise', 'correction posts to the registered moderation path');
    const sent = revise.body;
    assert.ok(Object.prototype.hasOwnProperty.call(sent, 'name'),
      'the correction body carries the server-requested "name" field, not a private "proposalName" alias');
    assert.equal(sent.name, '#renamed bay', 'the corrected name keeps the canonical # normalization the server expects');
    assert.equal(sent.note, 'corrected note', 'the corrected note is sent verbatim');
    assert.deepEqual(sent.geometry, CORRECTED_GEOMETRY,
      'the posted geometry is the admin-corrected boundary, never a stale resubmission of the stored one');
    assert.ok(!Object.prototype.hasOwnProperty.call(sent, 'proposalName'),
      'the mismatched proposalName key no longer reaches the server contract');
  });

  await adminRegression('an untouched geometry field still posts the stored candidate boundary', async () => {
    const h = adminHarness();
    await h.selectPendingThread();
    assert.equal(h.control('proposal-revise-geometry').value, queue.proposals[0].geometryJson,
      'selecting a thread pre-fills the geometry control with the stored candidate');
    h.control('proposal-revise-name').value = '#new bay';
    h.control('proposal-revise-btn').fire('click');
    await h.flush();
    const revise = h.posts.filter((p) => p.path.endsWith('/revise'))[0];
    assert.ok(revise, 'Save correction dispatched a revise POST');
    assert.deepEqual(revise.body.geometry, STORED_GEOMETRY, 'an unedited geometry field submits the stored candidate unchanged');
  });

  await adminRegression('head-note redaction sends the required reason to the registered route', async () => {
    const h = adminHarness();
    await h.selectPendingThread();
    h.control('proposal-redact-note-btn').fire('click');
    await h.flush();
    assert.equal(h.posts.filter((p) => p.path.endsWith('/redact')).length, 0,
      'a redaction without a reason is refused client-side before any POST: the server requires an administrator-written reason');
    const reasonControl = h.control('proposal-redact-reason');
    assert.ok(reasonControl, 'the redaction section exposes a reason field');
    reasonControl.value = 'visitor email in note';
    h.control('proposal-redact-note-btn').fire('click');
    await h.flush();
    const redact = h.posts.filter((p) => p.path.endsWith('/redact'))[0];
    assert.ok(redact, 'the reasoned redaction dispatches one POST to the registered redact route');
    assert.equal(redact.path, '/api/admin/proposals/hash-regions/redact', 'head redaction posts to the registered path');
    assert.equal(redact.body.reason, 'visitor email in note', 'the required redaction reason travels in the body');
  });

  await adminRegression('event redaction targets the registered /redact-event route with a reason', async () => {
    const h = adminHarness();
    await h.selectPendingThread();
    const historyList = h.control('proposal-history-list');
    assert.ok(historyList.children.length, 'thread history rendered rows for the selected proposal');
    historyList.children[0].fire('click'); // select the submitted event row
    h.control('proposal-event-redact-btn').fire('click');
    await h.flush();
    const eventRedacts = h.posts.filter((p) => p.path.includes('redact'));
    assert.equal(eventRedacts.length, 0,
      'an event redaction without a reason is refused client-side: the server requires an administrator-written reason');
    h.control('proposal-redact-reason').value = 'mask visitor contact';
    h.control('proposal-event-redact-btn').fire('click');
    await h.flush();
    const target = h.posts.filter((p) => p.path.includes('redact'))[0];
    assert.ok(target, 'the reasoned event redaction dispatches a POST');
    assert.equal(target.path, '/api/admin/proposals/hash-regions/redact-event',
      'event redaction calls the registered /redact-event route, not an unregistered /event-redact path');
    assert.equal(target.body.proposalId, 4, 'the event redaction names the selected thread');
    assert.ok(Number(target.body.eventId) > 0, 'the event redaction names the selected history row');
    assert.equal(target.body.reason, 'mask visitor contact', 'the required event-redaction reason travels in the body');
  });

  if (adminFailures.length) {
    console.error(adminFailures.length + ' admin proposal correction/redaction regressions failed');
    process.exit(1);
  }
  console.log('admin proposal correction and redaction controls speak the real server contract');
})();

// ── PRO-1427 finding 5: a FAILED moderation action must retain the unsaved
// admin draft. The production handlers clear the rejection reason and comment
// box as soon as the POST promise settles, but postModerationAction resolves
// (it does not reject) after a server failure — so a conflicting or refused
// write silently erased whatever the administrator had typed. These cases
// drive the real registered click/submit handlers against a failing backend
// and assert the draft text survives; they are behavioral, not source regex.

function failingAdminHarness(failPaths) {
  const vm = require('vm');
  function element(seed) {
    const handlers = {};
    return Object.assign({
      handlers, children: [], value: '', checked: false, disabled: false,
      style: { setProperty() {}, removeProperty() {} },
      classList: { toggle() {}, add() {}, remove() {} },
      textContent: '',
      setAttribute() {}, getAttribute() { return ''; },
      querySelector(selector) { return selector === '.is-selected' ? null : element(); }, querySelectorAll() { return []; },
      addEventListener(type, callback) { handlers[type] = callback; },
      fire(type, event = {}) { if (handlers[type]) handlers[type](event); },
      appendChild(child) { child.parentNode = this; this.children.push(child); },
      removeChild(child) { child.parentNode = null; this.children.splice(this.children.indexOf(child), 1); },
      get firstChild() { return this.children[0]; },
      get options() { return this.children; },
    }, seed || {});
  }
  const elements = new Map();
  const document = {
    getElementById(id) {
      if (!elements.has(id)) elements.set(id, element());
      return elements.get(id);
    },
    createElement: element, createTextNode: element, documentElement: element(),
    cookie: 'corescope_admin_csrf=tok',
    body: { classList: { add() {}, remove() {} }, appendChild() {} },
  };
  function layer() {
    return { layers: [], addTo(target) { if (target && target.layers) target.layers.push(this); return this; },
      clearLayers() { this.layers = []; }, getBounds() { return { isValid() { return true; } }; } };
  }
  const map = { handlers: {}, setView() { return this; }, on() {}, fitBounds() {},
    getContainer() { return element(); }, getPane() { return null; } };
  const L = { map() { return map; }, tileLayer: layer, layerGroup: layer, geoJSON: layer, polyline: layer };
  const posts = [];
  function respond(body) {
    return { ok: true, status: 200, json() { return Promise.resolve(body); } };
  }
  const HISTORY_PAGE = { proposalId: 4, total: 1, offset: 0, limit: 100, hasMore: false, events: [
    { eventId: 1, proposalId: 4, revision: 1, kind: 'submitted', actorType: 'visitor', actorLabel: '',
      note: 'visitor source note', redacted: false, snapshotName: '#new bay' },
  ] };
  function fetchImpl(url, opts) {
    const path = String(url);
    if (path === '/api/admin/me') return Promise.resolve(respond({ username: 'mod' }));
    if (path === '/api/config/client') return Promise.resolve(respond({}));
    if (path === '/api/admin/hash-regions') return Promise.resolve(respond({ hashRegionDefinitions: [] }));
    if (path === '/geo/us-counties.geojson') return Promise.resolve(respond({ type: 'FeatureCollection', features: [] }));
    if (path.startsWith('/api/admin/proposals/hash-regions')) {
      if (!opts || opts.method !== 'POST') {
        return Promise.resolve(respond(path.endsWith('/4') ? HISTORY_PAGE : queue));
      }
      posts.push({ path, body: JSON.parse(opts.body) });
      if (failPaths.some((suffix) => path.endsWith(suffix))) {
        return Promise.resolve({ ok: false, status: 409, json() {
          return Promise.reject(new Error('proposal candidate changed concurrently'));
        } });
      }
      return Promise.resolve(respond({ proposalId: 4, proposalName: '#new bay', parentName: '', revision: 2, status: 'pending' }));
    }
    throw new Error('unexpected fetch in failing admin harness: ' + path);
  }
  const consoleShim = { log() {}, warn() {}, error() {} };
  const window = { addEventListener() {}, HashRegionAdminCore: core, location: {}, renderAccountMenu() {} };
  vm.runInNewContext(adminJS, {
    window, document, L, fetch: fetchImpl, console: consoleShim,
    getComputedStyle() { return { getPropertyValue() { return ''; } }; },
    MutationObserver: class { observe() {} },
    setTimeout, clearTimeout,
    localStorage: { getItem() { return null; }, setItem() {} },
  }, { filename: 'public/admin/hash-regions.js' });
  function flush(rounds) {
    let chain = Promise.resolve();
    for (let i = 0; i < (rounds || 6); i++) chain = chain.then(() => new Promise((resolve) => setTimeout(resolve, 0)));
    return chain;
  }
  function control(id) { return document.getElementById(id); }
  async function selectPendingThread() {
    await flush(12);
    assert.ok(control('proposal-queue-list').children.length, 'startup finished and the proposal queue rendered');
    posts.length = 0;
    const card = control('proposal-queue-list').children[0];
    const reviewButton = card.children[0].children[1];
    reviewButton.fire('click');
    await flush(8);
    posts.length = 0;
  }
  return { window, control, posts, flush, selectPendingThread };
}

const draftFailures = [];
async function draftRegression(name, test) {
  try { await test(); console.log('PASS: ' + name); }
  catch (error) { draftFailures.push(error); console.error('FAIL: ' + name + '\n' + (error && error.stack)); }
}

(async () => {
  await draftRegression('a failed rejection keeps the administrator-written reason in the box', async () => {
    const h = failingAdminHarness(['/reject']);
    await h.selectPendingThread();
    h.control('proposal-reject-reason').value = 'duplicate of an approved site';
    h.control('proposal-reject-btn').fire('click');
    await h.flush(10);
    const reject = h.posts.filter((p) => p.path.endsWith('/reject'))[0];
    assert.ok(reject, 'the reasoned rejection dispatched one POST');
    assert.equal(reject.body.reason, 'duplicate of an approved site', 'the draft reason reached the server');
    assert.equal(h.control('proposal-reject-reason').value, 'duplicate of an approved site',
      'a failed moderation write must NOT erase the unsaved rejection reason');
    const status = h.control('proposal-decision-status').textContent;
    assert.match(status, /failed/i, 'the failure is reported to the administrator, not swallowed');
  });

  await draftRegression('a failed comment keeps the typed comment in the box', async () => {
    const h = failingAdminHarness(['/comment']);
    await h.selectPendingThread();
    h.control('proposal-comment-input').value = 'this shape overlaps the harbour line';
    h.control('proposal-comment-form').fire('submit', { preventDefault() {} });
    await h.flush(10);
    const comment = h.posts.filter((p) => p.path.endsWith('/comment'))[0];
    assert.ok(comment, 'the comment dispatched one POST');
    assert.equal(comment.body.comment, 'this shape overlaps the harbour line', 'the draft comment reached the server');
    assert.equal(h.control('proposal-comment-input').value, 'this shape overlaps the harbour line',
      'a failed moderation write must NOT erase the unsaved comment draft');
  });

  await draftRegression('a SUCCESSFUL rejection still clears the reason box', async () => {
    const h = failingAdminHarness([]); // no failing paths: success response
    await h.selectPendingThread();
    h.control('proposal-reject-reason').value = 'final decision reason';
    h.control('proposal-reject-btn').fire('click');
    await h.flush(10);
    assert.ok(h.posts.filter((p) => p.path.endsWith('/reject')).length === 1, 'the rejection POST dispatched');
    assert.equal(h.control('proposal-reject-reason').value, '',
      'a successful write may clear the sent draft so the next thread starts clean');
  });

  if (draftFailures.length) {
    console.error(draftFailures.length + ' moderation draft-retention regressions failed');
    process.exit(1);
  }
  console.log('failed moderation writes retain unsaved admin drafts; successful writes clear them');
})();
