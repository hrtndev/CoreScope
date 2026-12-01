#!/usr/bin/env node
'use strict';

// Run with CHROMIUM_PATH and LEAFLET_FIXTURE_DIR (the Leaflet 1.9.4 JS and CSS
// pinned by the admin page). All browser traffic is loopback or fulfilled here.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const http = require('node:http');
const path = require('node:path');
const { test, before, after } = require('node:test');
const { chromium } = require('playwright');

const api = '/api/admin/proposals/hash-regions';
const cdn = 'https://unpkg.com/leaflet@1.9.4/dist/';
const root = path.resolve(__dirname, '../../public');
const candidate = { type: 'Polygon', coordinates: [[[1, 1], [2, 1], [2, 2], [1, 1]]] };
const historical = { type: 'MultiPolygon', coordinates: [[[[3, 3], [4, 3], [4, 4], [3, 3]]]] };
const approved = { type: 'Polygon', coordinates: [[[5, 5], [6, 5], [6, 6], [5, 5]]] };
const corrected = { type: 'Polygon', coordinates: [[[7, 7], [8, 7], [8, 8], [7, 7]]] };
const markup = '<strong data-fixture-note>literal note</strong>';
let browser;
let leafletDir;
before(async () => {
  assert.ok(process.env.LEAFLET_FIXTURE_DIR, 'set LEAFLET_FIXTURE_DIR to the SRI-pinned Leaflet 1.9.4 assets');
  leafletDir = path.resolve(process.env.LEAFLET_FIXTURE_DIR);
  browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH, headless: true, timeout: 10000 });
});
after(async () => { if (browser) await browser.close(); });

function head(proposalId, proposalName) {
  return { proposalId, proposalName, parentName: '', geometryJson: JSON.stringify(candidate),
    note: 'fixture candidate note', noteRedacted: false, revision: 1, status: 'pending' };
}

function event(proposal, eventId, note, geometry, kind = 'comment') {
  return { proposalId: proposal.proposalId, eventId, note, kind, revision: proposal.revision,
    actorType: 'admin', actorLabel: 'fixture moderator', redacted: false, snapshotName: proposal.proposalName,
    snapshotGeometryJson: geometry ? JSON.stringify(geometry) : '' };
}

function holdNext(gates, key) {
  let notify, release;
  const entered = new Promise(resolve => { notify = resolve; });
  const wait = new Promise(resolve => { release = resolve; });
  gates.set(key, { notify, wait });
  return { entered, release };
}

async function fixture(run) {
  const a = head(11, '#fixture-a');
  const b = head(22, '#fixture-b');
  const heads = new Map([[11, a], [22, b]]);
  const approvedRegions = [{ name: '#fixture-approved', geometryJson: JSON.stringify(approved) }];
  const events = new Map([[11, [event(a, 1101, 'A-only event', historical)]],
    [22, [event(b, 2201, 'B-only event', historical)]]]);
  const gets = [];
  const writes = [];
  const gates = new Map();
  const failures = new Map();
  const errors = [];
  const tileImageRequests = [];
  let queueReads = 0;
  let editorReads = 0;
  let countyReads = 0;
  const contentType = { '.html': 'text/html', '.css': 'text/css', '.js': 'application/javascript', '.svg': 'image/svg+xml' };

  const server = http.createServer(async (request, response) => {
    function send(body, status = 200) {
      response.writeHead(status, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' });
      response.end(JSON.stringify(body));
    }
    try {
      const url = new URL(request.url, 'http://localhost');
      const name = url.pathname;
      if (name === '/api/admin/me') return send({ username: 'fixture moderator' });
      if (name === '/api/admin/hash-regions') { editorReads++; return send({ hashRegionDefinitions: [], saveRevision: 0 }); }
      if (name === '/api/config/client') return send({});
      if (name === '/geo/us-counties.geojson') { countyReads++; return send({ type: 'FeatureCollection', features: [] }); }
      if (name === api && request.method === 'GET') {
        queueReads++;
        const status = url.searchParams.get('status');
        const proposals = [...heads.values()].filter(proposal => status === 'all' || proposal.status === status)
          .map(proposal => ({ ...proposal }));
        const gate = gates.get('queue:' + status);
        if (gate) {
          gates.delete('queue:' + status);
          gate.notify();
          await gate.wait;
        }
        if (failures.has('queue:' + status)) {
          const failure = failures.get('queue:' + status);
          failures.delete('queue:' + status);
          return send({ error: 'fixture request refused' }, failure);
        }
        return send({ proposals, total: proposals.length, pendingCount: [...heads.values()].filter(p => p.status === 'pending').length,
          approved: approvedRegions });
      }
      if (name.startsWith(api + '/')) {
        const action = name.slice(api.length + 1);
        const offset = Number(url.searchParams.get('offset') || 0);
        const key = request.method === 'GET' ? `${action}:${offset}` : action;
        const historySnapshot = request.method === 'GET' && /^\d+$/.test(action)
          ? events.get(Number(action)).map(row => ({ ...row })) : null;
        const gate = gates.get(key);
        if (gate) {
          gates.delete(key);
          gate.notify();
          await gate.wait;
        }
        if (failures.has(key)) {
          const status = failures.get(key);
          failures.delete(key);
          return send({ error: 'fixture request refused' }, status);
        }
        if (request.method === 'GET') {
          const proposalId = Number(action);
          const rows = historySnapshot || events.get(proposalId);
          const limit = Number(url.searchParams.get('limit') || 100);
          gets.push({ proposalId, offset, limit });
          return send({ proposalId, offset, limit, total: rows.length, hasMore: offset + limit < rows.length,
            events: rows.slice(offset, offset + limit) });
        }
        assert.equal(request.method, 'POST');
        let raw = '';
        for await (const chunk of request) raw += chunk;
        const body = JSON.parse(raw);
        writes.push({ action, body });
        const proposal = heads.get(body.proposalId);
        const rows = events.get(body.proposalId);
        assert.ok(proposal, 'write names a fixture thread');
        if (body.expectedRevision !== proposal.revision) return send({ error: 'stale revision' }, 409);
        const nextId = rows[rows.length - 1].eventId + 1;
        if (action === 'redact-event') {
          const target = rows.find(row => row.eventId === body.eventId);
          assert.ok(target && !target.redacted, 'an unmasked event belongs to the posted thread');
          if (['submitted', 'revision'].includes(target.kind) && target.revision === proposal.revision && !proposal.noteRedacted) {
            Object.assign(proposal, { note: '', noteRedacted: true, revision: proposal.revision + 1 });
          }
          target.redacted = true;
          target.note = '';
          rows.push({ ...event(proposal, nextId, body.reason, null, 'redaction'), revision: target.revision,
            redactionTargetId: target.eventId });
          const responseGate = gates.get('redact-event:response');
          if (responseGate) {
            gates.delete('redact-event:response');
            responseGate.notify();
            await responseGate.wait;
          }
          return send({ eventId: target.eventId, redacted: true, confirmation: 'Recorded row masked.' });
        }
        if (action === 'revise') {
          Object.assign(proposal, { proposalName: body.name, parentName: body.parentName, note: body.note,
            noteRedacted: false, geometryJson: JSON.stringify(body.geometry), revision: proposal.revision + 1 });
          rows.push(event(proposal, nextId, body.note, body.geometry, 'revision'));
        } else if (action === 'comment') {
          rows.push(event(proposal, nextId, body.comment, JSON.parse(proposal.geometryJson)));
        } else if (action === 'approve') {
          proposal.status = 'approved';
          approvedRegions.push({ name: proposal.proposalName, geometryJson: proposal.geometryJson });
          rows.push(event(proposal, nextId, '', JSON.parse(proposal.geometryJson), 'approve'));
        } else if (action === 'redact') {
          rows.push(event(proposal, nextId, body.reason, JSON.parse(proposal.geometryJson), 'redaction'));
          proposal.note = '';
          proposal.noteRedacted = true;
          proposal.revision++;
          const responseGate = gates.get('redact:response');
          if (responseGate) {
            gates.delete('redact:response');
            responseGate.notify();
            await responseGate.wait;
          }
        } else {
          assert.fail('unexpected fixture moderation action: ' + action);
        }
        const { proposalId, proposalName, parentName, status, revision } = proposal;
        return send({ proposalId, proposalName, parentName, status, revision });
      }
      const file = path.resolve(root, '.' + (name === '/admin/hash-regions' || name === '/admin/region-proposals' ? name + '.html' : name));
      if (request.method !== 'GET' || !file.startsWith(root + path.sep) || !fs.existsSync(file)) {
        return response.writeHead(404).end();
      }
      response.writeHead(200, { 'Content-Type': contentType[path.extname(file)] || 'application/octet-stream' });
      response.end(fs.readFileSync(file));
    } catch (error) {
      errors.push(error.message);
      send({ error: 'fixture assertion failed' }, 500);
    }
  });
  await new Promise((resolve, reject) => server.listen(0, '127.0.0.1', resolve).once('error', reject));
  const origin = `http://127.0.0.1:${server.address().port}`;
  const context = await browser.newContext({ serviceWorkers: 'block', viewport: { width: 1280, height: 900 } });
  try {
    await context.route('**/*', async route => {
      const url = route.request().url();
      if (new URL(url).origin === origin) return route.continue();
      if (url === cdn + 'leaflet.js' || url === cdn + 'leaflet.css') {
        return route.fulfill({ path: path.join(leafletDir, path.basename(url)), headers: { 'Access-Control-Allow-Origin': '*' } });
      }
      return route.fulfill({ status: 204 }); // no tile, icon or font requests leave the fixture
    });
    const page = await context.newPage();
    page.on('request', request => {
      if (request.resourceType() === 'image' && /tile|cartocdn/i.test(request.url())) tileImageRequests.push(request.url());
    });
    page.on('pageerror', error => errors.push(error.message));
    page.setDefaultTimeout(2500);
    await page.addInitScript(({ api, cdn }) => {
      window.fixture = { decoded: [], geometry: [], dashed: 0, tileLayerCalls: 0 };
      const originalFetch = window.fetch;
      window.fetch = async (...args) => {
        const response = await originalFetch(...args);
        if (String(args[0]).startsWith(api)) {
          const json = response.json.bind(response);
          response.json = async () => {
            const body = await json();
            // Observe the response on the next task, after the application's promise chain.
            setTimeout(() => window.fixture.decoded.push(String(args[0])), 0);
            return body;
          };
        }
        return response;
      };
      document.addEventListener('load', e => {
        if (e.target.src !== cdn + 'leaflet.js') return;
        const tileLayer = L.tileLayer;
        L.tileLayer = function (...args) {
          window.fixture.tileLayerCalls++;
          return tileLayer.apply(this, args);
        };
        const addData = L.GeoJSON.prototype.addData;
        L.GeoJSON.prototype.addData = function (geometry) {
          if (geometry && geometry.coordinates) window.fixture.geometry.push(geometry);
          return addData.call(this, geometry);
        };
      }, true);
      const stroke = CanvasRenderingContext2D.prototype.stroke;
      CanvasRenderingContext2D.prototype.stroke = function (...args) {
        if (this.canvas.closest('#geometry-map') && this.getLineDash().length) window.fixture.dashed++;
        return stroke.apply(this, args);
      };
    }, { api, cdn });
    await page.goto(origin + '/admin/hash-regions', { timeout: 10000 });
    await page.waitForFunction(() => document.body.classList.contains('authed')).catch(() => {
      throw new Error('admin shell did not initialize: ' + errors.join('; '));
    });
    assert.equal(await page.locator('#region-editor-list').count(), 1, 'Regions keeps its editor');
    assert.equal(await page.locator('#proposal-review-section').count(), 0, 'Regions does not contain the review queue');
    assert.equal(queueReads, 0, 'Regions does not load moderation data');
    assert.equal(editorReads, 1, 'Regions loads its own editor data');
    await page.waitForFunction(() => window.fixture.tileLayerCalls > 0);
    const editorTileLayers = await page.evaluate(() => window.fixture.tileLayerCalls);
    assert.ok(editorTileLayers > 0, 'Regions editor still creates its configured base tile layer');
    assert.ok(tileImageRequests.length > 0, 'Regions editor requests its configured tile images');
    const editorReadCount = editorReads;
    const countyReadCount = countyReads;
    const desktopLink = page.getByRole('link', { name: 'Region Proposals', exact: true });
    await desktopLink.waitFor();
    assert.equal(await desktopLink.getAttribute('href'), '/admin/region-proposals');
    await page.setViewportSize({ width: 390, height: 844 });
    await page.locator('#hamburger').click();
    const mobileLink = page.getByRole('link', { name: 'Region Proposals', exact: true });
    await mobileLink.waitFor();
    assert.equal(await mobileLink.isVisible(), true, 'proposal navigation is available in the phone menu');
    await mobileLink.click();
    await page.waitForURL('**/admin/region-proposals');
    assert.equal(await page.locator('#proposal-review-section').count(), 1, 'the dedicated proposal page owns the queue');
    assert.equal(await page.locator('#region-editor-list').count(), 0, 'proposal moderation is independent of editor form nodes');
    assert.equal(editorReads, editorReadCount, 'proposal moderation does not fetch editor data');
    assert.equal(countyReads, countyReadCount, 'proposal moderation does not fetch editor-only county data');
    const proposalTileLayers = await page.evaluate(() => window.fixture.tileLayerCalls);
    assert.equal(proposalTileLayers, 0, 'proposal page does not construct a Leaflet tile layer');
    const proposalTileImageStart = tileImageRequests.length;
    await page.setViewportSize({ width: 1280, height: 900 });
    await page.locator('.proposal-thread-card').first().waitFor();
    await page.evaluate(() => {
      document.documentElement.setAttribute('data-theme', 'dark');
      window.dispatchEvent(new Event('theme-changed'));
    });
    await page.evaluate(() => document.documentElement.setAttribute('data-theme', 'light'));
    await page.waitForTimeout(50);
    assert.equal(await page.evaluate(() => window.fixture.tileLayerCalls), proposalTileLayers,
      'proposal startup and theme changes do not invoke Leaflet tileLayer');
    assert.equal(tileImageRequests.length, proposalTileImageStart, 'proposal page requests no tile images');
    await run({ page, a, b, events, gets, writes, gate: key => holdNext(gates, key), failures,
      queueReads: () => queueReads });
    assert.equal(await page.evaluate(() => window.fixture.tileLayerCalls), proposalTileLayers,
      'proposal selection and history navigation never create tile layers');
    assert.equal(tileImageRequests.length, proposalTileImageStart,
      'proposal startup, selection, history navigation, and theme changes request no tile images');
    assert.deepEqual(errors, [], 'no browser exceptions or fixture contract failures');
  } finally {
    await context.close();
    server.closeAllConnections();
    await new Promise(resolve => server.close(resolve));
  }
}

function review(page, name) {
  return page.locator('.proposal-thread-card').filter({ hasText: name }).getByRole('button', { name: 'Review' }).click();
}
function rows(page) { return page.locator('#proposal-history-list li'); }
function text(page, selector, value) {
  return page.waitForFunction(({ selector, value }) => document.querySelector(selector)?.textContent.includes(value),
    { selector, value }, { timeout: 2500 });
}

async function historyDecoded(page, id, count) {
  await page.waitForFunction(({ url, count }) => window.fixture.decoded.filter(entry => entry.split('?')[0] === url).length >= count,
    { url: api + '/' + id, count }, { timeout: 2500 });
}

test('late A history cannot enable a redaction against B with an A event', { timeout: 20000 }, () => fixture(async h => {
  const { page, writes } = h;
  const a = h.gate('11:0');
  await review(page, '#fixture-a');
  await a.entered;
  await review(page, '#fixture-b');
  await rows(page).getByText('B-only event').waitFor();
  a.release();
  await historyDecoded(page, 11, 1);
  assert.equal(await rows(page).count(), 1, 'the late A page cannot pollute B');
  assert.ok(await page.locator('#proposal-event-redact-btn').isDisabled());
  await rows(page).getByText('B-only event').click();
  await page.locator('#proposal-redact-reason').fill('synthetic redaction reason');
  await page.locator('#proposal-event-redact-btn').click();
  await text(page, '#proposal-decision-status', 'Recorded row masked.');
  await rows(page).getByText('[redacted', { exact: false }).waitFor();
  assert.deepEqual(writes, [{ action: 'redact-event', body: { proposalId: 22, expectedRevision: 1,
    eventId: 2201, reason: 'synthetic redaction reason' } }]);
  assert.ok(await page.locator('#proposal-event-redact-btn').isDisabled());
}));

test('history stays bounded, pages both ways, and draws actual snapshot beside the head', { timeout: 20000 }, () => fixture(async h => {
  const { page, a, events, gets } = h;
  for (let i = 1; i < 100; i++) events.get(11).push(event(a, 1101 + i, `older fixture event ${i}`));
  events.get(11).push(event(a, 1201, markup, historical), event(a, 1202, 'no stored snapshot'));
  // A foreign row must neither be displayed nor become a redaction target.
  events.get(11).push(event(h.b, 2202, 'foreign row', historical));
  await review(page, '#fixture-a');
  await rows(page).getByText('A-only event').waitFor();
  assert.equal(await rows(page).count(), 100);
  await page.locator('#proposal-history-more-btn').click();
  await rows(page).getByText(markup, { exact: true }).waitFor();
  assert.equal(await rows(page).count(), 2, 'only the current page and its own events are rendered');
  assert.equal(await page.locator('[data-fixture-note]').count(), 0);
  await rows(page).getByRole('button').first().press('Enter');
  await page.waitForFunction(() => window.fixture.dashed > 0);
  const geometries = await page.evaluate(() => window.fixture.geometry);
  assert.ok(geometries.some(g => JSON.stringify(g) === JSON.stringify(candidate)));
  assert.ok(geometries.some(g => JSON.stringify(g) === JSON.stringify(approved)));
  assert.ok(geometries.some(g => JSON.stringify(g) === JSON.stringify(historical)), 'actual historical GeoJSON reached Leaflet');
  await text(page, '#proposal-history-geometry-status', 'Historical boundary');
  if (process.env.MODERATION_MAP_SCREENSHOT) {
    await page.locator('#geometry-map').screenshot({ path: process.env.MODERATION_MAP_SCREENSHOT, timeout: 4000 });
  }
  await rows(page).getByText('no stored snapshot').click();
  await text(page, '#proposal-history-geometry-status', 'No stored boundary');
  const strokes = await page.evaluate(() => window.fixture.dashed);
  await page.locator('#proposal-history-back-btn').click();
  await rows(page).getByText('A-only event').waitFor();
  assert.equal(await rows(page).count(), 100);
  assert.equal(await page.evaluate(() => window.fixture.dashed), strokes);
  await page.locator('#proposal-history-more-btn').click();
  await rows(page).getByText(markup, { exact: true }).waitFor();
  assert.deepEqual(gets.map(read => read.offset), [0, 100, 0, 100]);
}));

test('owned writes refresh the active page, candidate revision, and a head leaving the pending queue', { timeout: 20000 }, () => fixture(async h => {
  const { page, a, events, gets, writes } = h;
  for (let i = 1; i <= 100; i++) events.get(11).push(event(a, 1101 + i, `fixture event ${i}`));
  await review(page, '#fixture-a');
  await rows(page).getByText('A-only event').waitFor();
  await page.locator('#proposal-history-more-btn').click();
  await rows(page).getByText('fixture event 100', { exact: true }).waitFor();
  await page.locator('#proposal-revise-name').fill('corrected-fixture');
  await page.locator('#proposal-revise-note').fill('corrected fixture note');
  await page.locator('#proposal-revise-geometry').fill(JSON.stringify(corrected));
  await page.locator('#proposal-revise-btn').click();
  await text(page, '#proposal-selected-status', '#corrected-fixture at revision 2');
  await rows(page).getByText('corrected fixture note').waitFor();
  assert.equal(await rows(page).count(), 2);
  assert.equal(gets.at(-1).offset, 100);
  assert.deepEqual(writes[0].body.geometry, corrected);
  assert.ok((await page.evaluate(() => window.fixture.geometry)).some(g => JSON.stringify(g) === JSON.stringify(corrected)));
  await page.locator('#proposal-comment-input').fill('newly saved comment');
  await page.locator('#proposal-comment-form button').click();
  await rows(page).getByText('newly saved comment').waitFor();
  assert.equal(await page.locator('#proposal-comment-input').inputValue(), '');
  assert.equal(writes[1].body.expectedRevision, 2);
  await page.locator('#proposal-redact-reason').fill('synthetic head mask');
  await page.locator('#proposal-redact-note-btn').click();
  await rows(page).getByText('synthetic head mask').waitFor();
  assert.equal(await page.locator('#proposal-revise-note').inputValue(), 'Note redacted.');
  const geometryCountBeforeApproval = await page.evaluate(() => window.fixture.geometry.length);
  await page.locator('#proposal-approve-btn').click();
  await text(page, '#proposal-selected-status', 'revision 3 (approved)');
  await page.waitForFunction(count => window.fixture.geometry.length > count, geometryCountBeforeApproval);
  await rows(page).getByText('approve · r3').waitFor();
  await page.locator('.proposal-thread-card').filter({ hasText: '#corrected-fixture' }).waitFor({ state: 'detached' });
  assert.ok(gets.slice(1).every(read => read.offset === 100));
}));

test('masking the live event refreshes the head even outside the queue filter', { timeout: 20000 }, () => fixture(async h => {
  const { page, a, events, writes } = h;
  Object.assign(events.get(11)[0], { kind: 'submitted', note: a.note });
  await review(page, '#fixture-a');
  await rows(page).getByText('fixture candidate note').waitFor();
  await page.locator('#proposal-approve-btn').click();
  await page.locator('.proposal-thread-card').filter({ hasText: '#fixture-a' }).waitFor({ state: 'detached' });
  await rows(page).getByText(a.note).click();
  await page.locator('#proposal-redact-reason').fill('synthetic live event mask');
  await page.locator('#proposal-event-redact-btn').click();
  await rows(page).getByText('[redacted', { exact: false }).waitFor();
  assert.equal(await page.locator('#proposal-revise-note').inputValue(), 'Note redacted.', 'the masked head note must not linger');
  await text(page, '#proposal-selected-status', 'revision 2 (approved)');
  await page.locator('#proposal-comment-input').fill('comment after mask');
  await page.locator('#proposal-comment-form button').click();
  await rows(page).getByText('comment after mask').waitFor();
  assert.equal(writes[2].body.expectedRevision, 2);
}));

test('a delayed write from retired A cannot refresh B or erase B drafts; current failures retain drafts', { timeout: 20000 }, () => fixture(async h => {
  const { page, gets } = h;
  await review(page, '#fixture-a');
  await rows(page).getByText('A-only event').waitFor();
  await page.locator('#proposal-comment-input').fill('A submitted draft');
  const post = h.gate('comment');
  await page.locator('#proposal-comment-form button').click();
  await post.entered;
  await review(page, '#fixture-b');
  await rows(page).getByText('B-only event').waitFor();
  await page.locator('#proposal-comment-input').fill('B unsaved draft');
  await page.locator('#proposal-revise-note').fill('B unsaved correction');
  const queueRead = page.waitForResponse(response => new URL(response.url()).pathname === api);
  post.release();
  await queueRead;
  await page.waitForFunction(api => window.fixture.decoded.filter(url => url.startsWith(api + '?')).length === 2,
    api, { timeout: 2500 });
  assert.equal(h.queueReads(), 2, 'the global queue still refreshes after a retired write');
  assert.equal(await page.locator('#proposal-comment-input').inputValue(), 'B unsaved draft');
  assert.equal(await page.locator('#proposal-revise-note').inputValue(), 'B unsaved correction');
  assert.equal(await page.locator('#proposal-decision-status').textContent(), '');
  assert.deepEqual(gets.map(read => read.proposalId), [11, 22]);
  h.failures.set('comment', 409);
  await page.locator('#proposal-comment-form button').click();
  await text(page, '#proposal-decision-status', 'Moderation failed: fixture request refused');
  assert.equal(await page.locator('#proposal-comment-input').inputValue(), 'B unsaved draft');
  assert.equal(await page.locator('#proposal-revise-note').inputValue(), 'B unsaved correction');
  assert.equal(await rows(page).count(), 1);
}));

test('a successful retired A redaction refreshes a reopened A review without clearing its draft', { timeout: 20000 }, () => fixture(async h => {
  const { page, a, events } = h;
  Object.assign(events.get(11)[0], { kind: 'submitted', note: a.note });
  await review(page, '#fixture-a');
  await rows(page).getByText('fixture candidate note').waitFor();
  await rows(page).getByText(a.note).click();
  await page.locator('#proposal-redact-reason').fill('synthetic delayed mask');
  const post = h.gate('redact-event');
  await page.locator('#proposal-event-redact-btn').click();
  await post.entered;

  await review(page, '#fixture-b');
  await rows(page).getByText('B-only event').waitFor();
  await review(page, '#fixture-a');
  await rows(page).getByText(a.note).waitFor();
  await page.locator('#proposal-comment-input').fill('A reopened draft');
  post.release();

  await rows(page).getByText('[redacted', { exact: false }).waitFor();
  await text(page, '#proposal-selected-status', 'revision 2');
  assert.equal(await page.locator('#proposal-revise-note').inputValue(), 'Note redacted.');
  assert.equal(await page.locator('#proposal-comment-input').inputValue(), 'A reopened draft');
  assert.equal(await rows(page).count(), 2, 'the reopened history includes the redacted row and its new audit event');
}));

test('a delayed head-note redaction refreshes a reopened A review without clearing its draft', { timeout: 20000 }, () => fixture(async h => {
  const { page, a, events } = h;
  Object.assign(events.get(11)[0], { kind: 'submitted', note: a.note });
  await review(page, '#fixture-a');
  await rows(page).getByText('fixture candidate note').waitFor();
  await page.locator('#proposal-redact-reason').fill('synthetic delayed head mask');
  const response = h.gate('redact:response');
  await page.locator('#proposal-redact-note-btn').click();
  await response.entered;

  await review(page, '#fixture-b');
  await rows(page).getByText('B-only event').waitFor();
  await review(page, '#fixture-a');
  await rows(page).getByText('synthetic delayed head mask').waitFor();
  await page.locator('#proposal-comment-input').fill('A reopened draft');
  response.release();

  await rows(page).getByText('synthetic delayed head mask').waitFor();
  await text(page, '#proposal-selected-status', 'revision 2');
  assert.equal(await page.locator('#proposal-revise-note').inputValue(), 'Note redacted.');
  assert.equal(await page.locator('#proposal-comment-input').inputValue(), 'A reopened draft');
  assert.equal(await rows(page).count(), 2, 'head redaction records an audit event without masking historical submitted text');
}));

test('a redaction supersedes an in-flight stale history snapshot', { timeout: 20000 }, () => fixture(async h => {
  const { page, a, events } = h;
  Object.assign(events.get(11)[0], { kind: 'submitted', note: a.note });
  await review(page, '#fixture-a');
  await rows(page).getByText(a.note).waitFor();
  await rows(page).getByText(a.note).click();
  await page.locator('#proposal-redact-reason').fill('synthetic delayed mask');
  const post = h.gate('redact-event');
  await page.locator('#proposal-event-redact-btn').click();
  await post.entered;

  await review(page, '#fixture-b');
  const staleRead = h.gate('11:0');
  await review(page, '#fixture-a');
  await staleRead.entered; // fixture captured the unmasked response before waiting
  const queueRefresh = page.waitForResponse(response => new URL(response.url()).pathname === api);
  post.release();
  await queueRefresh;
  await staleRead.release();

  await rows(page).getByText('[redacted', { exact: false }).waitFor();
  assert.equal(await rows(page).getByText(a.note, { exact: true }).count(), 0,
    'the superseded pre-redaction snapshot cannot restore masked text');
}));

test('an older redaction completion preserves a newer corrected head and current status/draft', { timeout: 20000 }, () => fixture(async h => {
  const { page, a, events } = h;
  Object.assign(events.get(11)[0], { kind: 'submitted', note: a.note });
  await review(page, '#fixture-a');
  await rows(page).getByText(a.note).waitFor();
  await rows(page).getByText(a.note).click();
  await page.locator('#proposal-redact-reason').fill('synthetic delayed mask');
  const response = h.gate('redact-event:response');
  await page.locator('#proposal-event-redact-btn').click();
  await response.entered; // redaction committed at r2; its response is still held

  let queueRead = page.waitForResponse(result => new URL(result.url()).pathname === api);
  await page.locator('#proposal-queue-filter').selectOption('all');
  await queueRead;
  queueRead = page.waitForResponse(result => new URL(result.url()).pathname === api);
  await page.locator('#proposal-queue-filter').selectOption('pending');
  await queueRead;
  await review(page, '#fixture-b');
  await review(page, '#fixture-a');
  await page.waitForFunction(() => document.querySelector('#proposal-selected-status').textContent.includes('revision 2'));
  await rows(page).getByText('[redacted', { exact: false }).waitFor();
  await page.locator('#proposal-revise-note').fill('newer correction note');
  await page.locator('#proposal-revise-btn').click();
  await text(page, '#proposal-selected-status', 'revision 3');
  assert.equal(await page.locator('#proposal-revise-note').inputValue(), 'newer correction note');
  await page.locator('#proposal-comment-input').fill('newer unsaved draft');
  const currentStatus = await page.locator('#proposal-decision-status').textContent();
  const historyReads = await page.evaluate(url =>
    window.fixture.decoded.filter(entry => entry.split('?')[0] === url).length, api + '/11');

  response.release();
  await page.waitForFunction(({ url, count }) =>
    window.fixture.decoded.filter(entry => entry.split('?')[0] === url).length > count,
  { url: api + '/11', count: historyReads }, { timeout: 2500 });
  assert.equal(await page.locator('#proposal-revise-note').inputValue(), 'newer correction note');
  assert.equal((await page.locator('#proposal-selected-status').textContent()).includes('revision 3'), true);
  assert.equal(await page.locator('#proposal-comment-input').inputValue(), 'newer unsaved draft');
  assert.equal(await page.locator('#proposal-decision-status').textContent(), currentStatus);
}));

test('confirmed head redaction scrubs reopened stale cards before a delayed queue refresh', { timeout: 20000 }, () => fixture(async h => {
  const { page, a, b, events, failures } = h;
  Object.assign(events.get(11)[0], { kind: 'submitted', note: a.note });
  await review(page, '#fixture-a');
  await rows(page).getByText(a.note).waitFor();
  const response = h.gate('redact:response');
  await page.locator('#proposal-redact-reason').fill('synthetic head mask');
  await page.locator('#proposal-redact-note-btn').click();
  await response.entered; // server has masked the head and advanced to r2
  await review(page, '#fixture-b');
  await review(page, '#fixture-a'); // its already-rendered queue card still has r1/raw text
  const queue = h.gate('queue:pending');
  failures.set('queue:pending', 503);
  response.release();
  await text(page, '#proposal-selected-status', 'revision 2');
  await queue.entered;
  const card = page.locator('.proposal-thread-card').filter({ hasText: '#fixture-a' });
  assert.equal(await card.locator('.proposal-thread-meta').first().textContent(), 'Note redacted.',
    'the visible stale card is scrubbed as soon as the head mask is acknowledged');
  assert.equal(await page.locator('.proposal-thread-card').count(), 2, 'redaction leaves the other queue card rendered');
  const otherCard = page.locator('.proposal-thread-card').filter({ hasText: '#fixture-b' });
  assert.equal(await otherCard.locator('.proposal-thread-meta').first().textContent(), b.note,
    'redaction does not scrub another proposal card');
  assert.equal(await page.locator('#proposal-selected-status').textContent(), 'Reviewing #fixture-a at revision 2 (pending).',
    'the active A review stays focused on the newly confirmed revision');
  queue.release();
  await text(page, '#proposal-queue-status', 'Proposal queue unavailable: fixture request refused');
  assert.equal(await card.locator('.proposal-thread-meta').first().textContent(), 'Note redacted.',
    'a failed refresh leaves the already-rendered card safely redacted');
  assert.equal(await page.locator('#proposal-revise-note').inputValue(), 'Note redacted.',
    'the mask is reconciled before a fresh queue response arrives');
  assert.equal(await page.locator('#proposal-revise-note').inputValue(), 'Note redacted.',
    'reopening from a stale card must not restore confirmed head text');
  await text(page, '#proposal-selected-status', 'revision 2');
}));

test('confirmed head redaction scrubs an active comment view and stale comment conflicts', { timeout: 20000 }, () => fixture(async h => {
  const { page, a, events, writes } = h;
  Object.assign(events.get(11)[0], { kind: 'submitted', note: a.note });
  await review(page, '#fixture-a');
  await rows(page).getByText(a.note).waitFor();
  const mask = h.gate('redact:response');
  await page.locator('#proposal-redact-reason').fill('synthetic head mask');
  await page.locator('#proposal-redact-note-btn').click();
  await mask.entered;
  await review(page, '#fixture-b');
  await review(page, '#fixture-a');
  await page.locator('#proposal-comment-input').fill('pending stale comment');
  const comment = h.gate('comment');
  await page.locator('#proposal-comment-form button').click();
  await comment.entered;
  mask.release();
  await text(page, '#proposal-selected-status', 'revision 2');
  assert.equal(await page.locator('#proposal-revise-note').inputValue(), 'Note redacted.',
    'the confirmed head mask applies while a comment write owns the controls');
  assert.equal(await page.locator('#proposal-comment-input').inputValue(), 'pending stale comment',
    'the active comment draft remains owned by its write');
  comment.release();
  await text(page, '#proposal-decision-status', 'Moderation failed: stale revision');
  assert.equal(await page.locator('#proposal-revise-note').inputValue(), 'Note redacted.');
  assert.deepEqual(writes.map(write => write.action), ['redact', 'comment']);
}));
