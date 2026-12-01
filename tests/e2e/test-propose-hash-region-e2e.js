#!/usr/bin/env node
'use strict';

// PRO-1716 browser validation: dedicated propose-hash-region page
// Tests: route discovery, tools-landing card, regions link, form rendering,
// map rendering, responsive layout, no duplicate form on region-scope.

const assert = require('assert');
const fs = require('fs');
const http = require('http');
const path = require('path');
const { chromium } = require('playwright');

const root = path.join(__dirname, '..', '..', 'public');
const PORT = 18932;

// Minimal API mock — serves definitions, county data, and handles proposal POST
const definitions = [
  { name: '#test-region', color: '#12abef', description: 'Test region', geometry: { type: 'Polygon', coordinates: [[[-90, 34], [-81, 34], [-81, 37], [-90, 37], [-90, 34]]] } },
];

// Small county dataset for testing — includes same-named counties in different states.
var countyFeatures = [
  { type: 'Feature', properties: { GEOID: '47057', STUSPS: 'TN', NAME: 'Franklin', NAMELSAD: 'Franklin County' }, geometry: { type: 'Polygon', coordinates: [[[-87.5, 35.2], [-87.3, 35.2], [-87.3, 35.4], [-87.5, 35.4], [-87.5, 35.2]]] } },
  { type: 'Feature', properties: { GEOID: '47037', STUSPS: 'TN', NAME: 'Davidson', NAMELSAD: 'Davidson County' }, geometry: { type: 'Polygon', coordinates: [[[-87.1, 35.9], [-86.6, 35.9], [-86.6, 36.2], [-87.1, 36.2], [-87.1, 35.9]]] } },
  { type: 'Feature', properties: { GEOID: '21057', STUSPS: 'KY', NAME: 'Franklin', NAMELSAD: 'Franklin County' }, geometry: { type: 'Polygon', coordinates: [[[-84.9, 37.7], [-84.7, 37.7], [-84.7, 37.9], [-84.9, 37.9], [-84.9, 37.7]]] } },
  { type: 'Feature', properties: { GEOID: '21089', STUSPS: 'KY', NAME: 'Jefferson', NAMELSAD: 'Jefferson County' }, geometry: { type: 'Polygon', coordinates: [[[-85.9, 37.9], [-85.5, 37.9], [-85.5, 38.2], [-85.9, 38.2], [-85.9, 37.9]]] } },
  { type: 'Feature', properties: { GEOID: '39049', STUSPS: 'OH', NAME: 'Franklin', NAMELSAD: 'Franklin County' }, geometry: { type: 'Polygon', coordinates: [[[-83.4, 39.9], [-83.0, 39.9], [-83.0, 40.1], [-83.4, 40.1], [-83.4, 39.9]]] } },
];

let proposalPosts = [];

const server = http.createServer((request, response) => {
  const url = new URL(request.url, 'http://localhost');

  if (url.pathname === '/api/config/hash-region-definitions') {
    return response.writeHead(200, { 'Content-Type': 'application/json' }).end(JSON.stringify(definitions));
  }
  if (url.pathname === '/api/config/client') {
    return response.writeHead(200, { 'Content-Type': 'application/json' }).end(JSON.stringify({
      map: { tiles: { lightDefault: 'osm-standard', darkDefault: 'osm-dark', providers: { carto: { enabled: false }, osm: { enabled: true } } } },
    }));
  }
  if (url.pathname === '/geo/us-counties.geojson') {
    return response.writeHead(200, { 'Content-Type': 'application/json' }).end(JSON.stringify({ type: 'FeatureCollection', features: countyFeatures }));
  }
  if (url.pathname === '/api/proposals/hash-regions' && request.method === 'POST') {
    let body = '';
    request.on('data', chunk => { body += chunk; });
    request.on('end', () => {
      proposalPosts.push(JSON.parse(body));
      return response.writeHead(200, { 'Content-Type': 'application/json' }).end(JSON.stringify({
        proposalId: 1, proposalName: '#test-region', status: 'pending', revision: 1,
        confirmation: 'Proposal recorded for administrator review — approval is pending.',
      }));
    });
    return;
  }

  // Serve static files
  let pathname = decodeURIComponent(url.pathname);
  if (pathname === '/') pathname = '/index.html';
  const filePath = path.join(root, pathname);
  const ext = path.extname(filePath);
  const types = { '.html': 'text/html', '.js': 'application/javascript', '.css': 'text/css', '.json': 'application/json' };
  fs.readFile(filePath, (err, data) => {
    if (err) {
      return response.writeHead(404).end('Not found');
    }
    response.writeHead(200, { 'Content-Type': types[ext] || 'application/octet-stream' });
    response.end(data);
  });
});

async function test(name, fn) {
  try {
    await fn();
    console.log(`  \u2713 ${name}`);
  } catch (err) {
    console.error(`  \u2717 ${name}: ${err.message}`);
    process.exitCode = 1;
  }
}

async function run() {
  return new Promise((resolve, reject) => {
    server.listen(PORT, async () => {
      console.log(`Test server running on http://localhost:${PORT}`);
      let browser;

      try {
        browser = await chromium.launch({
          headless: true,
          executablePath: process.env.CHROMIUM_PATH || undefined,
          args: ['--no-sandbox', '--disable-gpu', '--disable-dev-shm-usage'],
        });
        // Desktop test
        const desktopCtx = await browser.newContext({ viewport: { width: 1280, height: 800 } });
        const desktopPage = await desktopCtx.newPage();

        // Mobile test
        const mobileCtx = await browser.newContext({ viewport: { width: 390, height: 844 } });
        const mobilePage = await mobileCtx.newPage();

        await runDesktopTests(desktopPage);
        await runMobileTests(mobilePage);
        await runProposalSubmissionTest(desktopPage);
        await runNoDuplicateFormTest(desktopPage);
        await runCountyPickerTests(desktopPage);
        await runCountyVsUploadTests(desktopPage);
        await test('mixed FeatureCollection cannot be previewed or submitted', () => runInvalidPreviewTest(desktopPage, 'mixed'));
        await test('nested Feature wrapper cannot be previewed or submitted', () => runInvalidPreviewTest(desktopPage, 'nested'));
        await test('self-intersecting polygon cannot be previewed or submitted', () => runInvalidPreviewTest(desktopPage, 'crossing'));
        await test('mobile form warns about sensitive input and explains note visibility before submission', () => runPrivacyTest(mobilePage));
        await test('clearing counties uses the file currently in the chooser', () => runCountyUploadFallbackTest(desktopPage));
        await test('a retired county fetch cannot clear the reopened picker', () => runCountyRemountTest(desktopPage));

      } catch (error) {
        process.exitCode = 1;
        console.error('Test runner error:', error);
      } finally {
        try {
          if (browser) await browser.close();
        } catch (error) {
          reject(error);
        } finally {
          server.close(() => resolve());
        }
      }
    });
  });
}

async function runCountyPickerTests(page) {
  console.log('\n=== County Picker (Desktop 1280x800) ===');

  await page.goto(`http://localhost:${PORT}/#/tools/propose-hash-region`);
  await page.waitForSelector('.propose-page', { timeout: 5000 });

  // Test: County mode button exists and is not active initially
  var countyBtn = await page.$('#propose-county-mode');
  assert.ok(countyBtn, 'county mode button exists');
  var btnPressed = await page.$eval('#propose-county-mode', el => el.getAttribute('aria-pressed'));
  assert.strictEqual(btnPressed, 'false', 'county mode button is not active initially');

  // Test: Click county mode button — picker should appear
  let delayedCountyRequest = true;
  const delayFirstCountyRequest = async route => {
    if (!delayedCountyRequest || !route.request().url().includes('/geo/us-counties.geojson')) {
      return route.continue();
    }
    delayedCountyRequest = false;
    const response = await route.fetch();
    await new Promise(resolve => setTimeout(resolve, 900));
    return route.fulfill({ response });
  };
  await page.route('**/geo/us-counties.geojson', delayFirstCountyRequest);
  await page.click('#propose-county-mode');
  await page.locator('.propose-county-state').first().waitFor({ timeout: 5000 });
  var pickerVisible = await page.$eval('#propose-county-picker', el => el.hidden === false);
  assert.ok(pickerVisible, 'county picker is visible after clicking mode button');

  // Test: State filter buttons appear
  var stateButtons = await page.$$('.propose-county-state');
  assert.ok(stateButtons.length >= 3, 'state filter buttons appear (TN, KY, OH)');
  assert.strictEqual(delayedCountyRequest, false, 'county loading exercised the delayed response');
  await page.unroute('**/geo/us-counties.geojson', delayFirstCountyRequest);

  // Test: Select TN state filter — county list should show TN counties
  await page.click('[data-county-state="TN"]');
  await page.waitForTimeout(200);
  var tnRows = await page.$$('.propose-county-row');
  assert.ok(tnRows.length >= 2, 'TN filter shows at least 2 counties');

  // Test: Select KY state filter — county list should show KY counties
  await page.click('[data-county-state="KY"]');
  await page.waitForTimeout(200);
  var kyRows = await page.$$('.propose-county-row');
  assert.ok(kyRows.length >= 2, 'KY filter shows at least 2 counties');

  // Test: Select counties — check Franklin TN and Franklin KY (same name, different state)
  // Franklin TN has GEOID 47057, Franklin KY has GEOID 21057
  var franklinTNCheckbox = await page.$('#propose-county-47057');
  assert.ok(franklinTNCheckbox, 'Franklin TN checkbox exists');
  var franklinKYCheckbox = await page.$('#propose-county-21057');
  assert.ok(franklinKYCheckbox, 'Franklin KY checkbox exists');

  // Select Franklin TN
  await page.click('#propose-county-47057');
  await page.waitForTimeout(100);
  var selectionStatus = await page.$eval('#propose-county-selection', el => el.textContent);
  assert.ok(selectionStatus.includes('1 county'), 'selection status shows 1 county after selecting Franklin TN');

  // Select Franklin KY (same name, different state)
  await page.click('#propose-county-21057');
  await page.waitForTimeout(100);
  selectionStatus = await page.$eval('#propose-county-selection', el => el.textContent);
  assert.ok(selectionStatus.includes('2 counties'), 'selection status shows 2 counties after selecting Franklin KY');

  // Test: Selection row highlights as selected
  var selectedRows = await page.$$('.propose-county-row.is-selected');
  assert.ok(selectedRows.length >= 2, 'selected county rows have is-selected class');

  // Test: Clear county selection
  await page.click('#propose-county-clear');
  await page.waitForTimeout(100);
  var clearedStatus = await page.$eval('#propose-county-selection', el => el.textContent);
  assert.ok(!clearedStatus.includes('Selected'), 'clear button resets selection status');
  var clearedSelectedRows = await page.$$('.propose-county-row.is-selected');
  assert.strictEqual(clearedSelectedRows.length, 0, 'clear removes all is-selected classes');
  assert.strictEqual(await page.locator('.propose-county-row input:checked').count(), 0, 'clear unchecks visible county checkboxes');

  // Test: Re-select counties and verify preview invalidation
  await page.click('#propose-county-47057');
  await page.waitForTimeout(100);
  await page.click('#propose-county-21057');
  await page.waitForTimeout(100);

  // Preview should be invalidated (submit disabled)
  var submitDisabled = await page.$eval('#propose-submit', el => el.disabled);
  assert.strictEqual(submitDisabled, true, 'submit is disabled after county selection (stale preview)');

  // Test: Preview with county selection
  await page.fill('#propose-name', '#county-fixture');
  await page.click('#propose-review');
  await page.waitForTimeout(300);
  var statusAfterReview = await page.$eval('#propose-status', el => el.textContent);
  assert.ok(statusAfterReview.includes('Candidate'), 'review shows candidate info for county selection');
  var submitEnabled = await page.$eval('#propose-submit', el => el.disabled);
  assert.strictEqual(submitEnabled, false, 'submit is enabled after reviewing county selection');

  // Test: Switching state filter keeps selection
  await page.click('[data-county-state="OH"]');
  await page.waitForTimeout(200);
  var selectionAfterFilter = await page.$eval('#propose-county-selection', el => el.textContent);
  assert.ok(selectionAfterFilter.includes('2 counties'), 'selection persists after state filter change');

  // Test: County selection invalidates reviewed proposal when changed
  await page.click('#propose-county-47057'); // uncheck Franklin TN
  await page.waitForTimeout(100);
  submitDisabled = await page.$eval('#propose-submit', el => el.disabled);
  assert.strictEqual(submitDisabled, true, 'submit disabled after county removal invalidates preview');
}

async function runCountyVsUploadTests(page) {
  console.log('\n=== County vs Upload/Paste (Desktop 1280x800) ===');

  await page.goto(`http://localhost:${PORT}/#/tools/propose-hash-region`);
  await page.waitForSelector('.propose-page', { timeout: 5000 });

  // Test: Upload/paste still work without county mode
  await page.fill('#propose-name', '#upload-test');
  await page.fill('#propose-paste', JSON.stringify({
    type: 'Polygon',
    coordinates: [[[0, 0], [0.02, 0], [0.02, 0.02], [0, 0.02], [0, 0]]],
  }));
  await page.click('#propose-review');
  await page.waitForTimeout(200);
  var status1 = await page.$eval('#propose-status', el => el.textContent);
  assert.ok(status1.includes('#upload-test'), 'paste GeoJSON works without county mode');
  var submit1 = await page.$eval('#propose-submit', el => el.disabled);
  assert.strictEqual(submit1, false, 'submit enabled after paste preview');

  // Test: County mode does not discard paste content
  await page.click('#propose-county-mode');
  await page.waitForTimeout(500);
  var pasteValue = await page.$eval('#propose-paste', el => el.value);
  assert.ok(pasteValue.length > 0, 'paste content preserved when opening county mode');

  // Test: County mode active — paste content is not the candidate
  await page.click('#propose-review');
  await page.waitForTimeout(300);
  var status2 = await page.$eval('#propose-status', el => el.textContent);
  assert.ok(status2.includes('pasted GeoJSON') || status2.includes('county selection') || status2.includes('Candidate'),
    'status explains paste vs county interaction');
}

async function runCountyUploadFallbackTest(page) {
  await page.goto(`http://localhost:${PORT}/#/tools`);
  await page.goto(`http://localhost:${PORT}/#/tools/propose-hash-region`);
  await page.fill('#propose-name', '#upload-fallback');
  const shape = x => ({ type: 'Polygon', coordinates: [[[x, 35], [x + 0.1, 35], [x + 0.1, 35.1], [x, 35.1], [x, 35]]] });
  const upload = (name, geometry) => page.locator('#propose-file').setInputFiles({
    name, mimeType: 'application/geo+json', buffer: Buffer.from(JSON.stringify(geometry)),
  });
  const older = shape(-82), newer = shape(-80);
  const status = page.locator('#propose-status');
  await upload('older.geojson', older);
  await status.filter({ hasText: /Candidate.*upload-fallback/ }).waitFor({ timeout: 5000 });
  await page.click('#propose-county-mode');
  await page.click('[data-county-state="TN"]');
  await page.check('#propose-county-47057');
  await upload('newer.geojson', newer);
  await status.filter({ hasText: /county selection stays the active candidate/i }).waitFor({ timeout: 5000 });
  await page.click('#propose-county-clear');
  assert.ok(await page.locator('#propose-submit').isDisabled(), 'Clear requires a fresh review');
  await page.click('#propose-review');
  const [response] = await Promise.all([
    page.waitForResponse(r => r.request().method() === 'POST' && r.url().endsWith('/api/proposals/hash-regions'), { timeout: 5000 }),
    page.click('#propose-submit', { timeout: 5000 }),
  ]);
  assert.deepStrictEqual(response.request().postDataJSON().geometry, newer, 'fallback submits the current file, not the previous upload');
}

async function runCountyRemountTest(page) {
  await page.goto(`http://localhost:${PORT}/#/tools`);
  await page.evaluate(() => {
    const originalFetch = window.fetch;
    let count = 0;
    window.fetch = function (...args) {
      if (args[0] !== '/geo/us-counties.geojson') return originalFetch.apply(this, args);
      const number = ++count;
      return originalFetch.apply(this, args).then(response => {
        if (number === 1) setTimeout(() => { window.firstCountyRequestSettled = true; }, 0);
        return response;
      });
    };
  });
  let releaseOld;
  let oldStarted;
  const held = new Promise(resolve => { releaseOld = resolve; });
  const started = new Promise(resolve => { oldStarted = resolve; });
  let requests = 0;
  const route = async request => {
    if (++requests === 1) {
      oldStarted();
      await held;
      return request.fulfill({ status: 503, body: '{}' });
    }
    return request.continue();
  };
  await page.route('**/geo/us-counties.geojson', route);
  try {
    await page.evaluate(() => { location.hash = '#/tools/propose-hash-region'; });
    await page.click('#propose-county-mode');
    await Promise.race([started, page.waitForTimeout(5000).then(() => { throw Error('first county request did not start'); })]);
    await page.evaluate(() => { location.hash = '#/tools'; });
    await page.waitForSelector('.tools-card');
    await page.evaluate(() => { location.hash = '#/tools/propose-hash-region'; });
    await page.click('#propose-county-mode');
    const state = page.locator('[data-county-state="TN"]');
    await state.waitFor({ timeout: 5000 });
    assert.strictEqual(requests, 2, 'new mount received its own dataset');
    releaseOld();
    await page.waitForFunction(() => window.firstCountyRequestSettled === true);
    await page.click('#propose-county-mode');
    await page.click('#propose-county-mode');
    assert.ok(await state.isVisible(), 'late failure did not erase the newer mount state list');
    await state.click();
    await page.check('#propose-county-47057');
    await page.fill('#propose-name', '#remounted-county');
    await page.click('#propose-review');
    assert.ok(await page.locator('#propose-submit').isEnabled(), 'county geometry remains reviewable');
  } finally {
    releaseOld();
    await page.unroute('**/geo/us-counties.geojson', route);
  }
}

async function runDesktopTests(page) {
  console.log('\n=== Desktop (1280x800) ===');

  // Test 1: Tools landing card exists
  await page.goto(`http://localhost:${PORT}/#/tools`);
  await page.waitForSelector('.tools-card', { timeout: 5000 });
  const cards = await page.$$('.tools-card');
  assert.ok(cards.length >= 4, 'tools landing has at least 4 cards');
  const cardText = await page.$eval('.tools-card:nth-child(4)', el => el.textContent);
  assert.ok(cardText.includes('Propose a Hash Region'), 'fourth card is Propose a Hash Region');

  // Test 2: Navigate to the dedicated page
  await page.goto(`http://localhost:${PORT}/#/tools/propose-hash-region`);
  await page.waitForSelector('.propose-page', { timeout: 5000 });
  const title = await page.$eval('h2', el => el.textContent);
  assert.strictEqual(title, 'Propose a Hash Region', 'page title is correct');

  // Test 3: Form fields exist
  await page.waitForSelector('#propose-name', { timeout: 5000 });
  await page.waitForSelector('#propose-parent', { timeout: 5000 });
  await page.waitForSelector('#propose-note', { timeout: 5000 });
  await page.waitForSelector('#propose-paste', { timeout: 5000 });
  await page.waitForSelector('#propose-file', { timeout: 5000 });
  await page.waitForSelector('#propose-review', { timeout: 5000 });
  await page.waitForSelector('#propose-submit', { timeout: 5000 });

  // Test 4: Map container exists
  await page.waitForSelector('#propose-map', { timeout: 5000 });
  const mapVisible = await page.$eval('#propose-map', el => el.offsetHeight > 0);
  assert.ok(mapVisible, 'map container is visible');

  // Test 5: Desktop layout — form and map side by side
  const sideBySide = await page.$eval('.propose-layout', el => {
    const form = el.querySelector('.propose-form-card').getBoundingClientRect();
    const map = el.querySelector('.propose-map-card').getBoundingClientRect();
    return getComputedStyle(el).display === 'grid' && map.left >= form.right && Math.abs(map.top - form.top) < 2;
  });
  assert.ok(sideBySide, 'desktop form and map are side by side');
}

async function runMobileTests(page) {
  console.log('\n=== Mobile (390px) ===');

  // Test 6: Mobile layout — stacked
  await page.goto(`http://localhost:${PORT}/#/tools/propose-hash-region`);
  await page.waitForSelector('.propose-page', { timeout: 5000 });

  // Check that form fields are usable at mobile width
  const nameInput = await page.$('#propose-name');
  const nameRect = await nameInput.boundingBox();
  assert.ok(nameRect.width > 200, 'name input is wide enough at 390px');

  // Check map is visible
  const mapVisible = await page.$eval('#propose-map', el => el.offsetHeight > 0);
  assert.ok(mapVisible, 'map is visible on mobile');

  // Check no horizontal overflow
  const bodyWidth = await page.$eval('body', el => el.scrollWidth);
  const viewportWidth = await page.$eval('body', el => el.clientWidth);
  assert.ok(bodyWidth <= viewportWidth + 10, 'no horizontal overflow on mobile');
}

async function runProposalSubmissionTest(page) {
  console.log('\n=== Proposal Submission ===');

  await page.goto(`http://localhost:${PORT}/#/tools/propose-hash-region`);
  await page.waitForSelector('.propose-page', { timeout: 5000 });

  // Submit must be disabled before any preview
  var submitDisabledInitial = await page.$eval('#propose-submit', el => el.disabled);
  assert.strictEqual(submitDisabledInitial, true, 'submit is disabled before any preview');

  // Fill in the form
  await page.fill('#propose-name', '#test-proposal');
  await page.fill('#propose-note', 'A test proposal');
  await page.fill('#propose-paste', JSON.stringify({
    type: 'Polygon',
    coordinates: [[[0, 0], [0.02, 0], [0.02, 0.02], [0, 0.02], [0, 0]]],
  }));

  // Click Check proposal
  await page.click('#propose-review');
  await page.waitForSelector('#propose-status', { timeout: 5000 });
  var statusAfterReview = await page.$eval('#propose-status', el => el.textContent);
  assert.ok(statusAfterReview.includes('#test-proposal'), 'review shows the candidate name');
  assert.ok(statusAfterReview.includes('approval is pending'), 'review states approval is pending');

  // Submit must be enabled after a valid preview
  var submitDisabledAfterValid = await page.$eval('#propose-submit', el => el.disabled);
  assert.strictEqual(submitDisabledAfterValid, false, 'submit is enabled after a valid preview');

  // Edit a field to invalidate the preview
  await page.fill('#propose-name', '#test-proposal-edited');
  await page.waitForTimeout(100);

  // Submit must be disabled again after edit
  var submitDisabledAfterEdit = await page.$eval('#propose-submit', el => el.disabled);
  assert.strictEqual(submitDisabledAfterEdit, true, 'submit is disabled after an edit invalidates the preview');

  // Re-check to re-enable
  await page.click('#propose-review');
  await page.waitForSelector('#propose-status', { timeout: 5000 });
  var submitDisabledAfterRecheck = await page.$eval('#propose-submit', el => el.disabled);
  assert.strictEqual(submitDisabledAfterRecheck, false, 'submit is enabled after re-checking');

  // Click Submit and wait for the async acknowledgement, not its always-visible container.
  await page.click('#propose-submit');
  await page.locator('#propose-confirmation').filter({ hasText: /approval is pending|submitted for review/i }).waitFor({ timeout: 5000 });

  // Verify the POST was made
  assert.ok(proposalPosts.length > 0, 'a proposal POST was dispatched');
  var post = proposalPosts[proposalPosts.length - 1];
  assert.strictEqual(post.name, '#test-proposal-edited', 'submitted name is normalized');
  assert.strictEqual(post.note, 'A test proposal', 'submitted note matches');
  assert.ok(post.geometry, 'submitted geometry is present');
  assert.ok(post.submissionKey, 'submission key is present');
}

async function runNoDuplicateFormTest(page) {
  console.log('\n=== No Duplicate Form ===');

  // Navigate to region-scope and verify the embedded form is gone
  await page.goto(`http://localhost:${PORT}/#/tools/region-scope`);
  await page.waitForSelector('.region-scope-page', { timeout: 5000 });

  // The old form should NOT exist
  const oldFormExists = await page.$('#region-proposal-form') !== null;
  assert.ok(!oldFormExists, 'region-scope does NOT carry the embedded proposal form');

  // The new link should exist
  const linkExists = await page.$('#region-proposal-link') !== null;
  assert.ok(linkExists, 'region-scope carries a link to the dedicated page');

  // Verify the link points to the correct route
  const linkHref = await page.$eval('#region-proposal-link', el => el.href);
  assert.ok(linkHref.includes('/#/tools/propose-hash-region'), 'link points to the dedicated page');
}

async function runInvalidPreviewTest(page, invalidKind) {
  await page.goto(`http://localhost:${PORT}/#/tools`);
  await page.goto(`http://localhost:${PORT}/#/tools/propose-hash-region`);
  const valid = { type: 'Polygon', coordinates: [[[0, 0], [2, 0], [2, 2], [0, 2], [0, 0]]] };
  const mixed = { type: 'FeatureCollection', features: [
    { type: 'Feature', geometry: valid }, { type: 'Feature', geometry: { type: 'Point', coordinates: [0, 0] } },
  ] };
  const nested = { type: 'FeatureCollection', features: [
    { type: 'Feature', geometry: { type: 'Feature', geometry: valid } },
    { type: 'Feature', geometry: { type: 'Polygon', coordinates: [[[4, 0], [6, 0], [6, 2], [4, 2], [4, 0]]] } },
  ] };
  const crossing = { type: 'Polygon', coordinates: [[[0, 0], [3, 3], [0, 3], [2, 0], [0, 0]]] };
  const submit = page.locator('#propose-submit');
  const status = page.locator('#propose-status');
  const paste = page.locator('#propose-paste');
  await page.fill('#propose-name', '#geometry-fixture');
  await paste.fill(JSON.stringify(valid));
  await page.click('#propose-review');
  assert.ok(await submit.isEnabled(), 'valid starting preview enables Submit');

  if (invalidKind === 'mixed' || invalidKind === 'nested') {
    await paste.fill(JSON.stringify(invalidKind === 'mixed' ? mixed : nested));
    await page.click('#propose-review');
  } else {
    await paste.clear();
    await page.locator('#propose-file').setInputFiles({
      name: 'crossing.geojson', mimeType: 'application/geo+json', buffer: Buffer.from(JSON.stringify(crossing)),
    });
    await status.filter({ hasText: /Candidate|Cannot preview/ }).waitFor({ timeout: 5000 });
  }
  assert.ok(await submit.isDisabled(), 'invalid geometry cannot enable Submit');
  const message = await status.textContent();
  assert.match(message, /Cannot preview/, 'no successful candidate preview is shown');
  assert.match(message, invalidKind === 'crossing' ? /self-intersect/i : /Polygon or MultiPolygon/i);

  const postCount = proposalPosts.length;
  // Exercise the handler as well as the native disabled control.
  const requests = await page.evaluate(() => {
    const originalFetch = window.fetch;
    let posts = 0;
    window.fetch = (...args) => {
      if (args[0] === '/api/proposals/hash-regions' && args[1]?.method === 'POST') posts++;
      return originalFetch(...args);
    };
    try {
      document.querySelector('#propose-submit').dispatchEvent(new MouseEvent('click'));
      return posts;
    } finally {
      window.fetch = originalFetch;
    }
  });
  assert.strictEqual(requests, 0, 'the invalid draft does not dispatch a POST even if the handler is invoked');
  assert.strictEqual(proposalPosts.length, postCount, 'the fixture received no invalid submission');
  await paste.fill(JSON.stringify(valid));
  await page.click('#propose-review');
  assert.ok(await submit.isEnabled(), 'correcting the candidate allows a fresh preview');
}

async function runPrivacyTest(page) {
  const form = page.locator('#propose-form');
  const warning = form.getByText(/do not include personal information or secrets/i);
  assert.ok(await warning.isVisible(), 'warning is visible without a successful preview');
  assert.match(await warning.textContent(), /note is visible to administrators only.*not published with approval/i);
  for (const field of ['#propose-name', '#propose-note', '#propose-paste', '#propose-file']) {
    const descriptions = await form.locator(field).evaluate(el => (el.getAttribute('aria-describedby') || '')
      .split(/\s+/).map(id => document.getElementById(id)?.textContent).join(' '));
    assert.match(descriptions, /personal information or secrets/i, `${field} is associated with the warning`);
  }
  assert.ok(await form.locator('#propose-submit').isDisabled(), 'guidance is visible before submission is available');
}

run().catch(err => {
  console.error('Test runner error:', err);
  process.exit(1);
});
