#!/usr/bin/env node
'use strict';

// PRO-1427 finding 2 behavioral RED: preview/confirmation invalidation and
// async lifecycle ownership for the public proposal surface. This drives the
// REAL registered page module (public/propose-hash-region.js) inside a vm sandbox
// with a mock DOM, mock fetch and controllable FileReader — no source regex.

const assert = require('assert');
const fs = require('fs');
const vm = require('vm');
const path = require('path');
const { fromRepositoryRoot } = require('../helpers/repository-root');

let passed = 0, failed = 0;
const failures = [];
async function test(name, fn) {
  try { await fn(); passed++; console.log('  \u2713 ' + name); }
  catch (error) {
    failed++; failures.push(name);
    console.error('  \u2717 ' + name + ': ' + error.message);
  }
}

function serializeForm(dom) {
  return JSON.stringify({
    name: dom.get('propose-name').value,
    parent: dom.get('propose-parent').value,
    note: dom.get('propose-note').value,
    text: String(dom.get('propose-paste').value || ''),
  });
}

async function captureReviewed(sb) {
  if (sb.ctx.__proposalPosts.length === 0) sb.seedApproved([]);
  await flush(); // let loadDefinitions resolve and any pending review POST settle
  sb.click('propose-review');
  sb.__reviewedSnapshot = serializeForm(sb.dom);
}

// Active preview membership: a rendered candidate layer is a child of the
// proposal layer group until clearLayers() actually removes it. Historical
// render tokens are NOT proof of a currently displayed preview.
function activePreviewGeometry(ctx) {
  var groups = ctx.__layerGroups || [];
  for (var g = groups.length - 1; g >= 0; g -= 1) {
    var children = groups[g].children || [];
    for (var c = children.length - 1; c >= 0; c -= 1) {
      if (children[c].renderedGeometry) return children[c].renderedGeometry;
    }
  }
  return null;
}

function assertNoHarnessErrors(sb) {
  var errs = sb.ctx.__harnessErrors;
  if (errs.length) throw new Error('harness error: ' + errs.join(' | '));
}

// token.renderedGeometry is produced inside the vm sandbox. Even though JSON
// is shared, deepStrictEqual can still reject structurally-equal values over
// realm-provenance details, and it would not normalize undefined-valued
// members. Compare a faithful JSON round-trip instead: every coordinate,
// type and property assertion stays intact, and extra marker properties on a
// superseded candidate still fail the comparison.
function normalizedGeometry(value) {
  return JSON.parse(JSON.stringify(value));
}

function makeElement(id, tag) {
  return {
    id: id,
    tagName: (tag || 'div').toUpperCase(),
    value: '',
    textContent: '',
    innerHTML: '',
    dataset: {},
    files: null,
    style: { setProperty: function () {} },
    classList: { add: function () {}, remove: function () {}, contains: function () { return false; } },
    children: [],
    listeners: {},
    addEventListener: function (type, handler) {
      (this.listeners[type] = this.listeners[type] || []).push(handler);
    },
    replaceChildren: function () { this.children.length = 0; },
    appendChild: function (child) { child.parentNode = this; this.children.push(child); return child; },
    remove: function () {
      if (this.parentNode) {
        var index = this.parentNode.children.indexOf(this);
        if (index >= 0) this.parentNode.children.splice(index, 1);
        this.parentNode = null;
      }
    },
  };
}

// Fire the REAL handlers the page module registered for an event type.
// No direct handler calls: whatever addEventListener captured is what runs.
function dispatchEvent(el, type) {
  var handlers = el.listeners[type] || [];
  if (!handlers.length) throw new Error('harness error: no ' + type + ' handler registered on #' + el.id);
  handlers.forEach(function (handler) { handler({ type: type, target: el }); });
}

// Visitor-style edit: set the value then fire the REAL change handler. The
// product contract requires change wiring on every candidate field; a missing
// binding is itself the behavioral defect under test (finding-2 D), so this
// must be an assertion failure — never a harness/setup error.
function visitorEdit(sb, id, value) {
  var el = sb.dom.get(id);
  el.value = value;
  var handlers = el.listeners.change || [];
  if (!handlers.length) throw new Error('the page must bind change handling on #' + id + ' so edits invalidate the reviewed candidate immediately');
  handlers.forEach(function (handler) { handler({ type: 'change', target: el }); });
}

// Baseline confirmation copy the product writes for ANY success; a candidate
// acknowledgement is detected only by the recorded name beyond this baseline.
var PENDING_CONFIRMATION_BASELINE = 'approval is pending';

function makeStore() {
  var store = {};
  return {
    get: function (id) {
      if (!store[id]) store[id] = makeElement(id);
      return store[id];
    },
    has: function (id) { return Object.prototype.hasOwnProperty.call(store, id); },
  };
}

function deferred() {
  var out = {};
  out.promise = new Promise(function (resolve, reject) {
    out.resolve = resolve; out.reject = reject;
  });
  return out;
}

function installReader(ctx, mode) {
  ctx.FileReader = function MockFileReader() {
    var reader = this;
    reader.result = '';
    reader.onload = null;
    reader.onerror = null;
    reader.readAsText = function (file) {
      if (mode === 'error') {
        setTimeout(function () { if (reader.onerror) reader.onerror(); }, 0);
        return;
      }
      var content = mode === 'slow' ? file.slowContent : file.content;
      setTimeout(function () {
        reader.result = content;
        if (reader.onload) reader.onload();
      }, 0);
    };
  };
}

function buildSandbox() {
  var dom = makeStore();
  var fetchCalls = [];
  var fetchQueue = [];
  var deferredPosts = [];
  var ctx = {
    console: console,
    setTimeout: setTimeout, clearTimeout: clearTimeout,
    TextEncoder: TextEncoder, URLSearchParams: URLSearchParams,
    Promise: Promise, Set: Set, Map: Map, Math: Math, Number: Number,
    String: String, Array: Array, Object: Object, JSON: JSON, Error: Error,
    RegExp: RegExp, Boolean: Boolean, Date: Date, Infinity: Infinity, NaN: NaN,
    parseInt: parseInt, parseFloat: parseFloat, isNaN: isNaN,
  };
  ctx.window = ctx;
  ctx.globalThis = ctx;
  var historyState = { state: null };
  ctx.history = { replaceState: function () {}, state: null };
  ctx.location = { hash: '' };
  Object.defineProperty(ctx.history, 'state', { get: function () { return historyState.state; } });
  ctx.__windowListeners = {};
  ctx.addEventListener = function (type, handler) {
    (ctx.__windowListeners[type] = ctx.__windowListeners[type] || []).push(handler);
  };
  ctx.removeEventListener = function () {};
  ctx.document = {
    getElementById: function (id) { return dom.get(id); },
    createElement: function (tag) { return makeElement('created-' + tag, tag); },
    createDocumentFragment: function () { return makeElement('fragment'); },
    addEventListener: function () {},
    documentElement: { style: {} },
  };
  ctx.getComputedStyle = function () { return { getPropertyValue: function () { return ''; } }; };
  function isDefinitionsCall(entry) {
    return String(entry.url).indexOf('hash-region-definitions') >= 0;
  }
  var harnessErrors = [];
  ctx.__harnessErrors = harnessErrors;
  ctx.fetch = function (url, options) {
    var entry = { url: url, options: options };
    fetchCalls.push(entry);
    // Definitions polls are served from the queue first (init/reload only).
    // A proposal POST consumes the NEXT armed deferred in dispatch order. An
    // unarmed POST is a HARNESS ERROR — never a silent auto-success, which
    // previously let tests "resolve" an already-settled promise and skip the
    // intended completion path entirely.
    var isDefs = String(url).indexOf('hash-region-definitions') >= 0;
    var next;
    if (isDefs) {
      next = fetchQueue.length ? fetchQueue.shift() : deferred();
    } else {
      if (!deferredPosts.length) {
        harnessErrors.push('unarmed proposal POST dispatched: ' + url);
      }
      next = deferredPosts.shift() || deferred();
    }
    entry.deferred = next;
    return next.promise;
  };
  ctx.__fetchCalls = fetchCalls;
  ctx.__fetchQueue = fetchQueue;
  ctx.__deferredPosts = deferredPosts;
  Object.defineProperty(ctx, '__proposalPosts', {
    get: function () { return fetchCalls.filter(function (entry) { return !isDefinitionsCall(entry); }); },
  });

  // Leaflet stub with REAL layer-group membership: clearLayers() actually
  // removes children, so preview invalidation is observable through active
  // layer membership instead of a history list that keeps stale draws.
  function leafToken(extra) {
    var token = extra || {};
    token.children = token.children || [];
    token.addTo = function () { return token; };
    token.clearLayers = function () {
      for (var i = 0; i < token.children.length; i += 1) token.children[i].remove();
      token.children.length = 0;
      return token;
    };
    token.removeLayer = function (layer) {
      var index = token.children.indexOf(layer);
      if (index >= 0) token.children.splice(index, 1);
      if (layer) layer.parentNode = null;
      return token;
    };
    token.addLayer = function (layer) { token.children.push(layer); return token; };
    token.remove = function () {};
    token.on = function () {};
    token.setView = function () { return token; };
    token.fitBounds = function () {};
    token.getZoom = function () { return 7; };
    token.getContainer = function () { return makeElement('map-container'); };
    return token;
  }
  ctx.__geoJSONRenders = [];
  var layerGroups = [];
  ctx.L = {
    map: function () { return leafToken(); },
    layerGroup: function () {
      var token = leafToken();
      layerGroups.push(token);
      return token;
    },
    tileLayer: function () { return leafToken(); },
    geoJSON: function (geometry) {
      var token = leafToken();
      token.renderedGeometry = geometry;
      var originalAddTo = token.addTo;
      token.addTo = function (group) {
        if (group && group.children) group.children.push(token);
        return originalAddTo(group);
      };
      ctx.__geoJSONRenders.push(token);
      return token;
    },
  };
  ctx.__layerGroups = layerGroups;

  // SPA hook the page module expects.
  ctx.registerPage = function (name, mod) { ctx.__pages[ctx.__pages.length] = [name, mod]; };
  ctx.__pages = [];

  // Shared helpers must exist as browser globals for the page runtime.
  var storageMap = {};
  ctx.localStorage = {
    getItem: function (key) { return Object.prototype.hasOwnProperty.call(storageMap, key) ? storageMap[key] : null; },
    setItem: function (key, value) { storageMap[key] = String(value); },
    removeItem: function (key) { delete storageMap[key]; },
  };
  var helperSource = fs.readFileSync(fromRepositoryRoot('public/region-scope-helpers.js'), 'utf8');
  vm.createContext(ctx);
  vm.runInContext(helperSource, ctx);
  assert.ok(ctx.RegionScopeHelpers, 'RegionScopeHelpers must load in the sandbox');
  var proposalSource = fs.readFileSync(fromRepositoryRoot('public/region-scope-proposals.js'), 'utf8');
  vm.runInContext(proposalSource, ctx);
  assert.ok(ctx.RegionProposalHelpers, 'RegionProposalHelpers must load in the sandbox');

  var pageSource = fs.readFileSync(fromRepositoryRoot('public/propose-hash-region.js'), 'utf8');
  vm.runInContext(pageSource, ctx);
  assert.strictEqual(ctx.__pages.length, 1, 'propose-hash-region module registers exactly one page');
  assert.strictEqual(ctx.__pages[0][0], 'tools-propose-hash-region', 'page route is tools-propose-hash-region');

  var sandbox = {
    ctx: ctx,
    dom: dom,
    seedApproved: function (list) {
      var seed = deferred();
      seed.promise = seed.promise.then(function () { return undefined; });
      seed.resolve({ ok: true, status: 200, json: async function () { return list; } });
      fetchQueue.unshift(seed);
    },
    armPost: function () {
      var d = deferred();
      deferredPosts.push(d);
      return d;
    },
    assertArmed: function (postIndex, armed) {
      var posts = ctx.__proposalPosts;
      if (posts.length <= postIndex) throw new Error('harness error: expected a POST at index ' + postIndex);
      if (armed && posts[postIndex].deferred !== armed) {
        throw new Error('harness error: POST ' + postIndex + ' did not consume the deferred this test armed');
      }
      return posts[postIndex];
    },
    fetchCalls: fetchCalls,
    fetchQueue: fetchQueue,
    page: ctx.__pages[0][1],
    init: function () { sandbox.page.init(makeElement('container')); },
    destroy: function () { sandbox.page.destroy(); },
    click: function (id) { dispatchEvent(dom.get(id), 'click'); },
    change: function (id) { dispatchEvent(dom.get(id), 'change'); },
    status: function () { return dom.get('propose-status').textContent; },
    confirmation: function () { return dom.get('propose-confirmation').textContent; },
  };
  return sandbox;
}

var POLY_A = JSON.stringify({
  type: 'Polygon',
  coordinates: [[[0, 0], [0.02, 0], [0.02, 0.02], [0, 0.02], [0, 0]]],
});
var POLY_B = JSON.stringify({
  type: 'Polygon',
  coordinates: [[[5, 5], [5.02, 5], [5.02, 5.02], [5, 5.02], [5, 5]]],
});

function flush() {
  return new Promise(function (resolve) { setTimeout(resolve, 0); });
}

async function main() {
  await runAll();
}

function runAll() {
  var chain = Promise.resolve();
  TESTS.forEach(function (entry) {
    chain = chain.then(function () { return test(entry[0], entry[1]); });
  });
  return chain.then(function () {
    console.log('region proposal lifecycle contract: ' + passed + ' pass, ' + failed + ' fail');
    if (failed) {
      console.log('failing cases: ' + failures.join(' | '));
      process.exit(1);
    }
    process.exit(0);
  });
}

var TESTS = [];
function caseOf(name, fn) { TESTS.push([name, fn]); }
  caseOf('RED: edit after Check invalidates the reviewed candidate and blocks blind submission', async function () {
    var sb = buildSandbox();
    installReader(sb.ctx, 'fast');
    sb.init();
    sb.dom.get('propose-paste').value = POLY_A;
    sb.dom.get('propose-name').value = 'first bay';
    await captureReviewed(sb);
    assert.match(sb.status(), /#first bay/, 'review shows the reviewed candidate name');
    // Visitor edits the name AFTER reviewing via a REAL change event. Submit
    // must not silently review a different candidate and post it without an
    // explicit re-check, and the displayed preview/confirmation must clear.
    visitorEdit(sb, 'propose-name', 'edited after review');
    assert.strictEqual(activePreviewGeometry(sb.ctx), null,
      'a real name edit must immediately remove the displayed preview geometry');
    assert.match(sb.status(), /changed since it was checked|Review it again/i,
      'a real edit must immediately tell the visitor the reviewed candidate went stale');
    sb.click('propose-submit');
    assert.strictEqual(sb.ctx.__proposalPosts.length, 0,
      'submitting an un-reviewed (edited-after-review) candidate must POST nothing: ' + sb.ctx.__proposalPosts.length);
    assert.match(sb.status(), /check the proposal again|reviewed proposal is stale|review it again/i,
      'status must tell the visitor the reviewed candidate went stale');
    assertNoHarnessErrors(sb);
  });

  caseOf('RED: submit posts exactly the last reviewed candidate', async function () {
    var sb = buildSandbox();
    installReader(sb.ctx, 'fast');
    sb.init();
    sb.dom.get('propose-paste').value = POLY_A;
    sb.dom.get('propose-name').value = 'first bay';
    await captureReviewed(sb);
    visitorEdit(sb, 'propose-note', 'added after review');
    sb.click('propose-submit');
    assert.strictEqual(sb.ctx.__proposalPosts.length, 0,
      'a note edited after review must also require an explicit re-check before POST');
    // Re-check now locks the new note in, and submit posts exactly it.
    var firstPost = sb.armPost();
    await captureReviewed(sb);
    sb.click('propose-submit');
    sb.assertArmed(0, firstPost);
    assert.strictEqual(sb.ctx.__proposalPosts.length, 1, 're-checked candidate submits exactly once');
    var body = JSON.parse(sb.ctx.__proposalPosts[0].options.body);
    assert.strictEqual(body.note, 'added after review', 'posted note equals the reviewed note');
    assert.strictEqual(body.name, '#first bay', 'posted name equals the reviewed name');
    firstPost.resolve({ ok: true, status: 200, json: async function () {
      return { proposalId: 3, proposalName: '#first bay', revision: 1, status: 'pending' };
    } });
    await flush(); await flush();
    assert.match(sb.confirmation(), /#first bay/, 'the owning completion confirms the submitted candidate');
    assertNoHarnessErrors(sb);
  });

  caseOf('RED: superseded file read cannot overwrite a newer paste', async function () {
    var sb = buildSandbox();
    installReader(sb.ctx, 'slow');
    sb.init();
    // Start a slow upload whose text carries POLY_B geometry.
    var chooser = sb.dom.get('propose-file');
    // The upload carries a marker property that must never reach the candidate.
    var staleUploadText = JSON.stringify(Object.assign(JSON.parse(POLY_B), { markerProperty: 'stale-upload-wins' }));
    chooser.files = [{ name: 'old.geojson', content: staleUploadText, slowContent: staleUploadText }];
    sb.change('propose-file');
    // While the read is pending, the visitor pastes a newer candidate.
    sb.dom.get('propose-paste').value = POLY_A;
    await flush(); await flush(); await flush();
    assert.strictEqual(sb.dom.get('propose-paste').value, POLY_A,
      'a superseded upload completion must not clear or replace the newer pasted GeoJSON');
    sb.dom.get('propose-name').value = 'paste wins';
    var firstPost = sb.armPost();
    await captureReviewed(sb);
    assert.doesNotMatch(sb.status(), /Cannot preview/, 'newer paste previews cleanly');
    assert.deepStrictEqual(normalizedGeometry(activePreviewGeometry(sb.ctx)), normalizedGeometry(JSON.parse(POLY_A)),
      'the ACTIVE displayed preview is the newer paste, not the stale upload text');
    // The strongest ownership proof: whatever submit posts must equal the newer paste.
    sb.click('propose-submit');
    sb.assertArmed(0, firstPost);
    assert.strictEqual(sb.ctx.__proposalPosts.length, 1, 'reviewed candidate submits once after the stale read settled');
    var posted = JSON.parse(sb.ctx.__proposalPosts[0].options.body);
    assert.deepStrictEqual(posted.geometry, normalizedGeometry(JSON.parse(POLY_A)),
      'the posted geometry is the newer paste, never the superseded upload text');
    firstPost.resolve({ ok: true, status: 200, json: async function () {
      return { proposalId: 5, proposalName: '#paste wins', revision: 1, status: 'pending' };
    } });
    await flush(); await flush();
    assertNoHarnessErrors(sb);
  });

  [true, false].forEach(function (readStartedBeforeSubmit) {
    caseOf('a fallback upload ' + (readStartedBeforeSubmit ? 'already reading' : 'started while submitting') + ' preserves pasted proposal confirmation', async function () {
      var sb = buildSandbox();
      var reader;
      sb.ctx.FileReader = function () {
        reader = this;
        this.readAsText = function () {};
      };
      sb.init();
      sb.dom.get('propose-paste').value = POLY_A;
      sb.dom.get('propose-name').value = 'pasted region';
      function chooseFallback() {
        sb.dom.get('propose-file').files = [{ name: 'fallback.geojson' }];
        sb.change('propose-file');
      }
      if (readStartedBeforeSubmit) chooseFallback();
      var post = sb.armPost();
      await captureReviewed(sb);
      sb.click('propose-submit');
      var body = JSON.parse(sb.assertArmed(0, post).options.body);
      assert.deepStrictEqual(body.geometry, JSON.parse(POLY_A), 'the active paste is posted');
      if (!readStartedBeforeSubmit) chooseFallback();
      reader.result = POLY_B;
      reader.onload();
      post.resolve({ ok: true, status: 200, json: async function () {
        return { proposalId: 52, proposalName: '#pasted region', revision: 1, status: 'pending' };
      } });
      await flush(); await flush();
      assert.match(sb.confirmation(), /#pasted region/, 'a fallback file must not suppress the active paste acknowledgement');
      visitorEdit(sb, 'propose-paste', '');
      await captureReviewed(sb);
      assert.deepStrictEqual(normalizedGeometry(activePreviewGeometry(sb.ctx)), JSON.parse(POLY_B),
        'clearing paste exposes the current uploaded fallback');
      assertNoHarnessErrors(sb);
    });
  });

  [false, true].forEach(function (networkFailure) {
    [false, true].forEach(function (fileFailure) {
      caseOf((networkFailure ? 'network' : 'HTTP') + ' submission failure survives a late fallback file ' + (fileFailure ? 'error' : 'read'), async function () {
        var sb = buildSandbox();
        var reader;
        sb.ctx.FileReader = function () {
          reader = this;
          this.readAsText = function () {};
        };
        sb.init();
        sb.dom.get('propose-paste').value = POLY_A;
        sb.dom.get('propose-name').value = 'pasted region';
        sb.dom.get('propose-file').files = [{ name: 'fallback.geojson' }];
        sb.change('propose-file');
        var post = sb.armPost();
        await captureReviewed(sb);
        sb.click('propose-submit');
        sb.assertArmed(0, post);
        if (networkFailure) {
          post.reject(new Error('network unavailable'));
        } else {
          post.resolve({ ok: false, status: 429, json: async function () { return {}; } });
        }
        await flush(); await flush();
        var failure = sb.status();
        assert.match(failure, /^Submission failed: .+/, 'the active submission has a visible error');
        if (fileFailure) reader.onerror();
        else { reader.result = POLY_B; reader.onload(); }
        assert.strictEqual(sb.status(), failure, 'the fallback file notice must not replace the submission error');
        assert.strictEqual(sb.confirmation(), '', 'a failed submission stays unconfirmed');
        await captureReviewed(sb);
        assert.doesNotMatch(sb.status(), /^Submission failed:/, 'an explicit recheck replaces the old error');
        assertNoHarnessErrors(sb);
      });
    });
  });

  caseOf('RED: a late response for a superseded submission cannot confirm after remount', async function () {
    var sb = buildSandbox();
    installReader(sb.ctx, 'fast');
    sb.init();
    var firstPost = sb.armPost();
    sb.dom.get('propose-paste').value = POLY_A;
    sb.dom.get('propose-name').value = 'first bay';
    await captureReviewed(sb);
    sb.click('propose-submit');
    sb.assertArmed(0, firstPost);
    assert.strictEqual(sb.ctx.__proposalPosts.length, 1, 'reviewed candidate submits once');
    // Visitor navigates away (SPA destroy + remount) while the POST is in flight.
    sb.destroy();
    sb.page.init(makeElement('container'));
    firstPost.resolve({ ok: true, status: 200, json: async function () {
      return { proposalId: 99, proposalName: '#ghost', revision: 1, status: 'pending' };
    } });
    await flush(); await flush();
    assert.strictEqual(sb.dom.get('propose-confirmation').textContent, '',
      'a stale completion after navigation/remount must not write a confirmation into the new page instance');
    assertNoHarnessErrors(sb);
  });

  caseOf('RED: a late success within the SAME mount cannot confirm a superseded candidate', async function () {
    var sb = buildSandbox();
    installReader(sb.ctx, 'fast');
    sb.init();
    // Arm the FIRST submission before dispatch so its completion is real and
    // controllable — an unarmed POST would be a harness error.
    var firstPost = sb.armPost();
    sb.dom.get('propose-paste').value = POLY_A;
    sb.dom.get('propose-name').value = 'first bay';
    await captureReviewed(sb);
    sb.click('propose-submit');
    sb.assertArmed(0, firstPost);
    assert.strictEqual(sb.ctx.__proposalPosts.length, 1, 'reviewed candidate submits once');
    var firstBody = JSON.parse(sb.ctx.__proposalPosts[0].options.body);
    // No navigation at all: while the first POST is in flight the visitor
    // edits to a NEW candidate with a REAL change event and re-checks. The old
    // request must lose UI ownership even though no second request dispatched.
    var secondPost = sb.armPost();
    visitorEdit(sb, 'propose-name', 'second bay');
    await captureReviewed(sb);
    firstPost.resolve({ ok: true, status: 200, json: async function () {
      return { proposalId: 7, proposalName: '#first-bay', revision: 1, status: 'pending' };
    } });
    await flush(); await flush();
    // The old acknowledgement must not appear as the CURRENT candidate's
    // confirmation at all — not even appended to the pending baseline.
    var conf = sb.dom.get('propose-confirmation').textContent;
    assert.ok(!/#first-bay/.test(conf),
      'a superseded same-mount success must not write its acknowledgement into the current page state: ' + conf);
    // Submitting the locked newer candidate still posts exactly once with a
    // working key, and its own completion confirms it.
    sb.click('propose-submit');
    sb.assertArmed(1, secondPost);
    assert.strictEqual(sb.ctx.__proposalPosts.length, 2, 'the newer candidate still submits once after a superseded completion arrived');
    var body = JSON.parse(sb.ctx.__proposalPosts[1].options.body);
    assert.strictEqual(body.name, '#second bay', 'the newer submission posts the newer reviewed name');
    // Black-box key ownership: the stale acknowledgement of the FIRST
    // candidate must not have consumed or rotated the key carried by the
    // still-pending SECOND submission — both requests are in flight, and a
    // distinct candidate must carry a distinct payload-bound key.
    assert.strictEqual(firstBody.submissionKey !== body.submissionKey, true,
      'the two submissions carry distinct payload-bound keys');
    secondPost.resolve({ ok: true, status: 200, json: async function () {
      return { proposalId: 8, proposalName: '#second bay', revision: 1, status: 'pending' };
    } });
    await flush(); await flush();
    assert.match(sb.confirmation(), /#second bay/, 'the owning completion confirms the current candidate');
    conf = sb.dom.get('propose-confirmation').textContent;
    assert.ok(!/#first-bay/.test(conf), 'the superseded acknowledgement never appears as current: ' + conf);
    assertNoHarnessErrors(sb);
  });

  caseOf('RED: a late failure for a superseded submission cannot overwrite current status', async function () {
    var sb = buildSandbox();
    installReader(sb.ctx, 'fast');
    sb.init();
    // Arm the first submission before dispatch so its completion is real.
    var firstPost = sb.armPost();
    sb.dom.get('propose-paste').value = POLY_A;
    sb.dom.get('propose-name').value = 'first bay';
    await captureReviewed(sb);
    sb.click('propose-submit');
    sb.assertArmed(0, firstPost);
    // Same mount, no navigation: a new candidate review becomes current.
    visitorEdit(sb, 'propose-paste', POLY_B);
    visitorEdit(sb, 'propose-name', 'second bay');
    await captureReviewed(sb);
    var statusBefore = sb.status();
    firstPost.resolve({ ok: false, status: 413, json: async function () { return { error: 'too many' }; } });
    await flush(); await flush();
    // Restored strict behavioral assertion: the current review status must be
    // byte-identical after a completion that no longer owns the page state.
    assert.strictEqual(sb.status(), statusBefore,
      'a superseded failed completion must not rewrite the current review status');
    // Re-submitting the current candidate must still work with its key.
    var secondPost = sb.armPost();
    sb.click('propose-submit');
    sb.assertArmed(1, secondPost);
    assert.strictEqual(sb.ctx.__proposalPosts.length, 2,
      'the current reviewed candidate still submits after a superseded failure: ' + sb.ctx.__proposalPosts.length);
    var secondBody = JSON.parse(sb.ctx.__proposalPosts[1].options.body);
    assert.strictEqual(secondBody.name, '#second bay', 'the retry posts the current reviewed candidate');
    secondPost.resolve({ ok: true, status: 200, json: async function () {
      return { proposalId: 12, proposalName: '#second bay', revision: 1, status: 'pending' };
    } });
    await flush(); await flush();
    assert.match(sb.confirmation(), /#second bay/, 'the current candidate confirms through its own completion');
    assertNoHarnessErrors(sb);
  });

  caseOf('RED: a late network rejection for a superseded submission cannot overwrite current status', async function () {
    var sb = buildSandbox();
    installReader(sb.ctx, 'fast');
    sb.init();
    var firstPost = sb.armPost();
    sb.dom.get('propose-paste').value = POLY_A;
    sb.dom.get('propose-name').value = 'first bay';
    await captureReviewed(sb);
    sb.click('propose-submit');
    sb.assertArmed(0, firstPost);
    visitorEdit(sb, 'propose-name', 'second bay');
    await captureReviewed(sb);
    var statusBefore = sb.status();
    firstPost.reject(new Error('network down'));
    await flush(); await flush();
    assert.strictEqual(sb.status(), statusBefore,
      'a superseded network rejection must not rewrite the current review status');
    var secondPost = sb.armPost();
    sb.click('propose-submit');
    sb.assertArmed(1, secondPost);
    assert.strictEqual(sb.ctx.__proposalPosts.length, 2,
      'the current reviewed candidate still submits after a superseded rejection: ' + sb.ctx.__proposalPosts.length);
    secondPost.resolve({ ok: true, status: 200, json: async function () {
      return { proposalId: 13, proposalName: '#second bay', revision: 1, status: 'pending' };
    } });
    await flush(); await flush();
    assert.match(sb.confirmation(), /#second bay/, 'the current candidate confirms through its own completion');
    assertNoHarnessErrors(sb);
  });

  caseOf('RED: two overlapping submissions keep per-request ownership', async function () {
    var sb = buildSandbox();
    installReader(sb.ctx, 'fast');
    sb.init();
    var firstPost = sb.armPost();
    sb.dom.get('propose-paste').value = POLY_A;
    sb.dom.get('propose-name').value = 'first bay';
    await captureReviewed(sb);
    sb.click('propose-submit');
    sb.assertArmed(0, firstPost);
    // Visitor re-checks a changed candidate and submits again while the first
    // request is still in flight: both requests are outstanding at once.
    visitorEdit(sb, 'propose-name', 'second bay');
    var secondPost = sb.armPost();
    await captureReviewed(sb);
    sb.click('propose-submit');
    sb.assertArmed(1, secondPost);
    assert.strictEqual(sb.ctx.__proposalPosts.length, 2, 'the newer reviewed candidate submits a second request');
    // Resolve them out of order: the LATER request completes first.
    secondPost.resolve({ ok: true, status: 200, json: async function () {
      return { proposalId: 11, proposalName: '#second bay', revision: 1, status: 'pending' };
    } });
    await flush(); await flush();
    assert.match(sb.confirmation(), /#second bay/, 'the owning later completion confirms its candidate');
    firstPost.resolve({ ok: true, status: 200, json: async function () {
      return { proposalId: 10, proposalName: '#first-bay', revision: 1, status: 'pending' };
    } });
    await flush(); await flush();
    assert.match(sb.confirmation(), /#second bay/, 'the earlier superseded completion must not overwrite the newer confirmation');
    var conf = sb.dom.get('propose-confirmation').textContent;
    assert.ok(!/#first-bay/.test(conf), 'the superseded acknowledgement never appears as current: ' + conf);
    assertNoHarnessErrors(sb);
  });

  caseOf('RED: a stale completion cannot overwrite a pending distinct-candidate submission', async function () {
    var sb = buildSandbox();
    installReader(sb.ctx, 'fast');
    sb.init();
    // Request A: first bay / POLY_A, armed before dispatch, left PENDING.
    var postA = sb.armPost();
    sb.dom.get('propose-paste').value = POLY_A;
    sb.dom.get('propose-name').value = 'first bay';
    await captureReviewed(sb);
    sb.click('propose-submit');
    sb.assertArmed(0, postA);
    var bodyA = JSON.parse(sb.ctx.__proposalPosts[0].options.body);
    assert.strictEqual(bodyA.name, '#first bay', 'request A carries the reviewed A name');
    assert.deepStrictEqual(normalizedGeometry(bodyA.geometry), normalizedGeometry(JSON.parse(POLY_A)),
      'request A carries the reviewed A geometry');
    assert.ok(typeof bodyA.submissionKey === 'string' && bodyA.submissionKey.length > 0,
      'request A carries a nonempty submission key');
    // The visitor edits to candidate B and reviews it while A is in flight.
    visitorEdit(sb, 'propose-paste', POLY_B);
    visitorEdit(sb, 'propose-name', 'second bay');
    sb.dom.get('propose-note').value = 'b note';
    await captureReviewed(sb);
    var previewB = normalizedGeometry(activePreviewGeometry(sb.ctx));
    assert.deepStrictEqual(previewB, normalizedGeometry(JSON.parse(POLY_B)),
      'candidate B owns the active preview before its dispatch');
    // Request B: distinct candidate, armed before dispatch, left PENDING.
    var postB = sb.armPost();
    sb.click('propose-submit');
    sb.assertArmed(1, postB);
    var bodyB = JSON.parse(sb.ctx.__proposalPosts[1].options.body);
    // Capture the pending-B status AFTER B dispatched: dispatching a request
    // legitimately writes 'Submitting proposal…', so a pre-dispatch review
    // status would falsely blame a settled stale A for that ordinary write.
    var statusB = sb.status();
    assert.match(statusB, /Submitting/, 'pending submission shows the in-flight status');
    // The submission payload is FLAT: name/parentName/note/geometry/submissionKey.
    // Assert the entire real B body with its real fixture values, so a missing
    // or changed field can never pass (a .candidate sub-object is undefined).
    assert.deepStrictEqual(Object.keys(bodyB).sort(),
      ['geometry', 'name', 'note', 'parentName', 'submissionKey'],
      'the dispatched B body carries exactly the flat submission payload fields');
    assert.strictEqual(bodyB.name, '#second bay', 'dispatched B posts the reviewed B name');
    assert.strictEqual(bodyB.parentName, '', 'dispatched B posts the reviewed B parent');
    assert.strictEqual(bodyB.note, 'b note', 'dispatched B posts the reviewed B note');
    assert.deepStrictEqual(normalizedGeometry(bodyB.geometry), normalizedGeometry(JSON.parse(POLY_B)),
      'dispatched B posts the real reviewed B geometry');
    assert.ok(typeof bodyB.submissionKey === 'string' && bodyB.submissionKey.length > 0,
      'dispatched B carries a nonempty submission key');
    assert.strictEqual(bodyA.submissionKey !== bodyB.submissionKey, true,
      'a changed candidate carries a distinct payload-bound key even while the old POST is outstanding');
    // Settle the stale A success: nothing about current page state may move.
    postA.resolve({ ok: true, status: 200, json: async function () {
      return { proposalId: 21, proposalName: '#first bay', revision: 1, status: 'pending' };
    } });
    await flush(); await flush();
    assert.strictEqual(sb.status(), statusB, 'a stale success must not rewrite the current review status');
    assert.deepStrictEqual(normalizedGeometry(activePreviewGeometry(sb.ctx)), previewB,
      'a stale success must not remove or replace the active preview');
    assert.ok(!sb.confirmation().includes('#first bay'),
      'a stale success must not write its acknowledgement while a distinct submission is pending: ' + sb.confirmation());
    // Fail B; retrying the identical candidate must be request C with byte-
    // identical full serialized candidate AND the same key as B.
    postB.reject(new Error('dropped response'));
    await flush(); await flush();
    var postC = sb.armPost();
    sb.click('propose-submit');
    sb.assertArmed(2, postC);
    assert.strictEqual(sb.ctx.__proposalPosts.length, 3, 'the identical retry dispatches once: ' + sb.ctx.__proposalPosts.length);
    var rawBodyC = sb.ctx.__proposalPosts[2].options.body;
    var bodyC = JSON.parse(rawBodyC);
    // Exact full serialized request equality: compare the actual captured POST
    // bodies, not an undefined sub-property against itself.
    assert.strictEqual(rawBodyC, sb.ctx.__proposalPosts[1].options.body,
      'the identical retry posts the byte-identical full serialized request as B');
    assert.deepStrictEqual(bodyC, bodyB, 'the identical retry parses to the exact same submission payload as B');
    assert.strictEqual(bodyC.name, '#second bay', 'retry C retains the real reviewed B name');
    assert.strictEqual(bodyC.parentName, '', 'retry C retains the real reviewed B parent');
    assert.strictEqual(bodyC.note, 'b note', 'retry C retains the real reviewed B note');
    assert.deepStrictEqual(normalizedGeometry(bodyC.geometry), normalizedGeometry(JSON.parse(POLY_B)),
      'retry C retains the real reviewed B geometry');
    assert.strictEqual(bodyC.submissionKey, bodyB.submissionKey,
      'the identical failed-response retry keeps B key; only a different candidate mints another');
    postC.resolve({ ok: true, status: 200, json: async function () {
      return { proposalId: 22, proposalName: '#second bay', revision: 1, status: 'pending' };
    } });
    await flush(); await flush();
    assert.match(sb.confirmation(), /#second bay/, 'the owning completion confirms the retried candidate');
    assertNoHarnessErrors(sb);
  });

  caseOf('GREEN-side guard: clean reviewed candidate still submits exactly once with its key', async function () {
    var sb = buildSandbox();
    installReader(sb.ctx, 'fast');
    sb.init();
    var firstPost = sb.armPost();
    sb.dom.get('propose-paste').value = POLY_A;
    sb.dom.get('propose-name').value = 'first bay';
    await captureReviewed(sb);
    sb.click('propose-submit');
    sb.assertArmed(0, firstPost);
    assert.strictEqual(sb.ctx.__proposalPosts.length, 1, 'reviewed candidate submits once');
    var body = JSON.parse(sb.ctx.__proposalPosts[0].options.body);
    assert.strictEqual(body.name, '#first bay', 'posted name is the reviewed one');
    assert.strictEqual(body.note, '', 'posted note matches reviewed state');
    assert.deepStrictEqual(normalizedGeometry(body.geometry), normalizedGeometry(JSON.parse(POLY_A)),
      'posted geometry is the reviewed candidate verbatim');
    firstPost.resolve({ ok: true, status: 200, json: async function () {
      return { proposalId: 4, proposalName: '#first bay', revision: 1, status: 'pending' };
    } });
    await flush(); await flush();
    assert.match(sb.confirmation(), /#first bay/, 'confirmation reports the recorded stable acknowledgement');
    assertNoHarnessErrors(sb);
  });


main().catch(function (error) {
  console.error('harness error: ' + (error && error.stack || error));
  process.exit(2);
});
