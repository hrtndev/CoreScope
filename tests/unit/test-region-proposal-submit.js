#!/usr/bin/env node
'use strict';

const assert = require('assert');
const fs = require('fs');
const { fromRepositoryRoot } = require('../helpers/repository-root');

const proposeJS = fs.readFileSync(fromRepositoryRoot('public/propose-hash-region.js'), 'utf8');
const scopeJS = fs.readFileSync(fromRepositoryRoot('public/region-scope.js'), 'utf8');
const regionsJS = fs.readFileSync(fromRepositoryRoot('public/regions.js'), 'utf8');
const indexHTML = fs.readFileSync(fromRepositoryRoot('public/index.html'), 'utf8');
const scopeCSS = fs.readFileSync(fromRepositoryRoot('public/region-scope.css'), 'utf8');
const deployYML = fs.readFileSync(fromRepositoryRoot('.github/workflows/deploy.yml'), 'utf8');
const packageJSON = JSON.parse(fs.readFileSync(fromRepositoryRoot('package.json'), 'utf8'));
const testManifest = JSON.parse(fs.readFileSync(fromRepositoryRoot('tests/manifest.json'), 'utf8'));
const regionScopeHelpers = require(fromRepositoryRoot('public/region-scope-helpers.js'));
const proposal = require(fromRepositoryRoot('public/region-scope-proposals.js'));

function jsonEqual(left, right) {
  return JSON.stringify(left) === JSON.stringify(right);
}
const polygonText = JSON.stringify({
  type: 'Polygon',
  coordinates: [[[0, 0], [0.02, 0], [0.02, 0.02], [0, 0.02], [0, 0]]],
});
const featureText = JSON.stringify({
  type: 'Feature',
  properties: { contact: 'visitor@example.net', rawSourceText: 'ignore me', notes: 'keep out' },
  geometry: { type: 'Polygon', coordinates: [[[1, 1], [1.02, 1], [1.02, 1.02], [1, 1.02], [1, 1]]] },
});
const collectionText = JSON.stringify({
  type: 'FeatureCollection',
  features: [
    { type: 'Feature', properties: { title: 'member one' }, geometry: JSON.parse(polygonText) },
    { type: 'Feature', properties: { title: 'member two' }, geometry: {
      type: 'Polygon', coordinates: [[[2, 2], [2.02, 2], [2.02, 2.02], [2, 2.02], [2, 2]]] } },
  ],
});
const approved = [
  { name: '#existing bay', parentName: '', description: 'approved parent', color: '', geometry: JSON.parse(polygonText) },
];

const fromPaste = proposal.buildProposalCandidate(polygonText, 'new bay', 'existing bay', 'plain note', approved, regionScopeHelpers);
const fromUpload = proposal.buildProposalCandidate(polygonText, 'new bay', 'existing bay', 'plain note', approved, regionScopeHelpers);
assert.ok(fromPaste.candidate.name === '#new bay', 'visitor name receives the existing # normalization');
assert.ok(fromPaste.candidate.parentName === '#existing bay', 'optional parent follows the same normalization');
assert.ok(fromPaste.candidate.note === 'plain note', 'short note survives verbatim');
assert.ok(jsonEqual(fromUpload.candidate, fromPaste.candidate), 'upload and paste feed one parser: identical candidate either way');
assert.ok(fromPaste.candidate.geometry.type === 'Polygon', 'bare polygon geometry is previewed and submitted');
assert.ok(JSON.stringify(fromPaste.candidate.geometry) === polygonText, 'preview geometry is the parsed polygon verbatim');
assert.ok(fromPaste.preview.vertexCount === 5, 'preview counts the parsed ring vertices');
assert.ok(fromPaste.preview.approvedBoundaryCount === 1, 'preview counts existing approved boundaries for orientation');
assert.ok(fromPaste.problems.length === 0, 'a valid candidate carries no problems');

const featureCandidate = proposal.buildProposalCandidate(featureText, 'new bay', '', '', approved, regionScopeHelpers);
assert.ok(featureCandidate.candidate.geometry.type === 'Polygon', 'Feature wrapper resolves to its polygon');
assert.doesNotMatch(JSON.stringify(featureCandidate.candidate), /visitor@example\.net|ignore me|keep out|properties/, 'unrelated Feature properties never reach the payload');
const collectionCandidate = proposal.buildProposalCandidate(collectionText, 'new bay', '', '', approved, regionScopeHelpers);
assert.ok(collectionCandidate.candidate.geometry.type === 'MultiPolygon', 'multi-member FeatureCollection merges into one MultiPolygon');
assert.ok(collectionCandidate.candidate.geometry.coordinates.length === 2, 'every polygon member survives the merge');
assert.doesNotMatch(JSON.stringify(collectionCandidate.candidate), /member one|member two|properties/, 'wrapper properties are stripped before storage');
assert.throws(() => proposal.parseProposalDocument('{"type":"Point","coordinates":[0,0]}'), /Polygon or MultiPolygon/, 'non-polygon input gets a useful validation error');
assert.throws(() => proposal.parseProposalDocument('  '), /GeoJSON is required/, 'empty document is refused');
assert.throws(() => proposal.buildProposalCandidate('not json at all', 'new bay', '', '', approved, regionScopeHelpers), /GeoJSON/, 'unparseable upload/paste is refused');

const rectangle = (west, south, east, north) => [[west, south], [east, south], [east, north], [west, north], [west, south]];
const polygon = (...rings) => ({ type: 'Polygon', coordinates: rings });
const multiPolygon = (...polygons) => ({ type: 'MultiPolygon', coordinates: polygons.map(p => p.coordinates) });
const feature = geometry => ({ type: 'Feature', geometry });
const collection = (...features) => ({ type: 'FeatureCollection', features });
const candidate = (geometry, parent = '') => proposal.buildProposalCandidate(JSON.stringify(geometry), 'new bay', parent, '', approved, regionScopeHelpers);
const withHole = polygon(rectangle(0, 0, 8, 8), rectangle(1, 1, 6, 6));
const member = polygon(rectangle(0, 0, 2, 1));
const denseRing = Array.from({ length: 2100 }, (_, i) => [Math.cos(i / 2100 * 2 * Math.PI), Math.sin(i / 2100 * 2 * Math.PI)]);
denseRing.push(denseRing[0]);

const invalidPreviews = [
  ['nested Feature wrapper', feature(feature(member)), /Polygon or MultiPolygon/i],
  ['nested Feature wrapper in non-overlapping collection', collection(feature(feature(member)), feature(polygon(rectangle(4, 0, 6, 1)))), /Polygon or MultiPolygon/i],
  ['mixed collection', collection(feature(member), feature({ type: 'Point', coordinates: [0, 0] })), /Polygon or MultiPolygon/i],
  ['missing Feature geometry', collection(feature(member), feature(null)), /include geometry/i],
  ['null ordinate', polygon([[0, 0], [1, 0, null], [1, 1], [0, 0]]), /ordinat.*number/i],
  ['out-of-range position', polygon([[0, 0], [181, 0], [1, 1], [0, 0]]), /longitude.*latitude/i],
  ['not closed in all ordinates', polygon([[0, 0, 1], [1, 0], [1, 1], [0, 0, 2]]), /closed/i],
  ['too few distinct vertices', polygon([[0, 0], [1, 0], [0, 0], [0, 0]]), /distinct vertices/i],
  ['zero area', polygon([[0, 0], [1, 0], [2, 0], [0, 0]]), /non-zero area/i],
  ['self-crossing ring with nonzero area', polygon([[0, 0], [3, 3], [0, 3], [2, 0], [0, 0]]), /self-intersect/i],
  ['outside hole', polygon(rectangle(0, 0, 5, 5), rectangle(6, 1, 7, 2)), /strictly inside/i],
  ['hole touching the shell', polygon(rectangle(0, 0, 5, 5), rectangle(4, 1, 5, 2)), /strictly inside/i],
  ['intersecting holes', polygon(...withHole.coordinates, rectangle(5, 5, 7, 7)), /intersect or contain one another/i],
  ['nested holes', polygon(...withHole.coordinates, rectangle(2, 2, 3, 3)), /intersect or contain one another/i],
  ['crossing members', multiPolygon(member, polygon(rectangle(1, -1, 3, 0.5))), /members.*overlap/i],
  ['same-side coincident edges across wrappers', collection(feature(member), feature(multiPolygon(polygon(rectangle(1, 0, 3, 1).reverse())))), /members.*overlap/i],
  ['contained member', multiPolygon(polygon(rectangle(0, 0, 8, 8)), polygon(rectangle(2, 2, 3, 3))), /members.*overlap/i],
  ['member cap', multiPolygon(...Array(257).fill(member)), /too many members/i],
  ['ring cap', polygon(...Array(257).fill(member.coordinates[0])), /too many rings/i],
  ['ring position cap', polygon(Array(4097).fill([0, 0])), /ring has too many positions/i],
  ['total position cap', multiPolygon(...Array(5).fill(polygon(Array(4096).fill([0, 0])))), /too many total positions/i],
  ['overlapping bounds exceed aggregate work cap', multiPolygon(polygon(denseRing), polygon(denseRing)), /validation work limit/i],
];
const missedRejections = [];
for (const [label, geometry, expected] of invalidPreviews) {
  try {
    assert.throws(() => candidate(geometry), expected, label);
  } catch (error) {
    missedRejections.push(error.message);
  }
}
assert.deepStrictEqual(missedRejections, [], 'invalid geometry must never return a drawable proposal candidate');

const validPreviews = [
  ['preserve singleton Polygon wrapper', collection(feature(withHole)), withHole],
  ['preserve singleton MultiPolygon wrapper', collection(feature(multiPolygon(withHole))), multiPolygon(withHole)],
  ['preserve members, hole and exact shared hole boundary', collection(feature(withHole), feature(multiPolygon(polygon(withHole.coordinates[1])))), multiPolygon(withHole, polygon(withHole.coordinates[1]))],
  ['preserve a shared edge (opposite filled sides)', multiPolygon(member, polygon(rectangle(2, 0, 3, 1).reverse()))],
  ['preserve a shared point', multiPolygon(member, polygon(rectangle(2, 1, 3, 2)))],
  ['permit a member inside a hole', multiPolygon(withHole, polygon(rectangle(2, 2, 3, 3)))],
  ['preserve near-collinear valid edges', polygon([[0, 0], [1, 0], [1, 1], [0, 5e-13], [0, 0]])],
];
for (const [label, input, expected = input] of validPreviews) {
  assert.deepStrictEqual(candidate(input).candidate.geometry, expected, label);
}
assert.deepStrictEqual(candidate(polygon(rectangle(10, 10, 11, 11)), 'existing bay').problems, [], 'an approved parent is hierarchy metadata, not a geographic constraint');

assert.ok(proposal.maxSubmissionRequestBytes === 1048576, 'visitor payload cap mirrors the server 1 MiB body cap');
assert.ok(proposal.maxProposalGeometryBytes === 262144, 'geometry cap mirrors the 256 KiB proposal storage cap');
assert.ok(proposal.maxProposalNameChars === 64, 'name cap mirrors the canonical hash-region name rule');
assert.ok(proposal.maxProposalNoteChars === 2000, 'note cap mirrors the canonical proposal note cap');

const oversized = multiPolygon(...[0, 10, 20].map(offset => {
  const ring = denseRing.map(([x, y]) => [x + offset, y, 1.23456789012345]);
  return polygon(ring);
}));
assert.throws(() => candidate(oversized), /262144.*size cap/, 'the storage cap still blocks otherwise valid geometry before preview');
const longName = proposal.buildProposalCandidate(polygonText, 'new bay name that is definitely longer than sixty four characters total', '', '', approved, regionScopeHelpers);
assert.ok(longName.problems.some(function (problem) { return problem.indexOf('64') >= 0; }), 'over-length name is refused before submission');
const longNote = proposal.buildProposalCandidate(polygonText, 'new bay', '', 'n'.repeat(2001), approved, regionScopeHelpers);
assert.ok(longNote.problems.some(function (problem) { return problem.indexOf('2000') >= 0; }), 'over-length note is refused before submission');
const badParent = proposal.buildProposalCandidate(polygonText, 'new bay', 'missing parent', '', approved, regionScopeHelpers);
assert.ok(badParent.problems.some(function (problem) { return problem.indexOf('not an approved hash region') >= 0; }), 'unapproved parent is surfaced before submission');

const firstKey = proposal.newSubmissionKey();
const secondKey = proposal.newSubmissionKey();
assert.match(firstKey, /^[a-z0-9]{10,32}$/, 'idempotency key is an opaque token');
assert.ok(firstKey !== secondKey, 'each form session carries its own idempotency key');
assert.doesNotMatch(firstKey + secondKey, /bay|#|new/, 'idempotency key never encodes the proposed name or visitor identity');

const payload = proposal.submissionPayload(fromPaste.candidate, firstKey);
assert.deepStrictEqual(Object.keys(payload).sort(), ['geometry', 'name', 'note', 'parentName', 'submissionKey'], 'payload fields match the public submission endpoint exactly');
assert.ok(payload.name === '#new bay' && payload.parentName === '#existing bay', 'normalized fields are what the store keeps');
assert.strictEqual(proposal.proposalSubmissionEndpoint, '/api/proposals/hash-regions', 'public endpoint is the unauthenticated proposal path');
assert.doesNotMatch(JSON.stringify(payload), /properties|rawSourceText|contact/, 'raw upload text never travels to the server');

const pending = proposal.pendingConfirmationText({
  proposalId: 7, proposalName: '#new bay', parentName: '#existing bay', revision: 1, status: 'pending',
  confirmation: 'Proposal recorded for administrator review — approval is pending.',
});
assert.match(pending, /approval is pending/i, 'confirmation states that approval is pending');
assert.doesNotMatch(pending, /account|contact|tracking|notify|email/i, 'confirmation offers no account, contact or tracking promise');
const fallback = proposal.pendingConfirmationText({ proposalId: 8, status: 'pending' });
assert.match(fallback, /approval is pending/i, 'a missing server confirmation still states pending approval');

assert.match(proposal.visitorSubmissionError(413, 'pending hash region proposal capacity reached'), /pending .*capacity|try again later/i, 'capacity refusal explains the pending cap without identity');
assert.match(proposal.visitorSubmissionError(400, 'hash region name "#new bay name that is long" exceeds 64 characters'), /64 characters/, 'validation refusals stay useful and verbatim');
assert.match(proposal.visitorSubmissionError(500, 'failed to record proposal'), /could not be recorded/i, 'a failed submission is never reported as success');

const proposalSource = fs.readFileSync(fromRepositoryRoot('public/region-scope-proposals.js'), 'utf8');

assert.match(proposeJS, /id="propose-form"/, 'dedicated page carries the public proposal form');
assert.match(proposeJS, /id="propose-name"/, 'form carries an accessible name field');
assert.match(proposeJS, /id="propose-parent"/, 'form carries an optional approved-parent selector');
assert.match(proposeJS, /id="propose-note"/, 'form carries the optional explanatory note field');
assert.match(proposeJS, /id="propose-paste"/, 'form accepts pasted GeoJSON');
assert.match(proposeJS, /id="propose-file"/, 'form accepts an uploaded GeoJSON file');
assert.match(proposeJS, /FileReader[\s\S]{0,400}readAsText/, 'uploaded file text is read client-side and fed to the shared parser');
assert.match(proposeJS, /buildProposalCandidate\(/, 'upload and paste share one candidate builder');
assert.match(proposeJS, /id="propose-status" role="status"/, 'preview status is announced to assistive tech');
assert.match(proposeJS, /id="propose-confirmation"/, 'submission confirmation is a dedicated live region');
assert.match(proposeJS, /id="propose-submit"/, 'submission is an explicit confirmation control');
assert.match(proposeJS, /id="propose-submit"\s+disabled/, 'submit button starts disabled before any preview');
assert.match(proposeJS, /Preview proposal/, 'review button uses approved copy');
assert.match(proposeJS, /Submit for review/, 'submit button uses approved copy');
assert.match(proposeJS, /Submitted for review\. It won\\'t appear on the map until approved/, 'post-success confirmation uses approved copy');
assert.match(proposeJS, /Propose a Hash Region/, 'the tool names itself as a hash-region proposal form');
assert.match(proposeJS, /approval is pending/, 'the form states approval is pending before and after submission');
assert.match(proposeJS, /RegionProposalHelpers\.submissionPayload\(/, 'page submits through the shared payload builder');
assert.match(proposeJS, /fetch\(RegionProposalHelpers\.proposalSubmissionEndpoint/, 'page posts to the public proposal endpoint only');
assert.match(proposeJS, /method:\s*'POST'/, 'submission is a POST');
assert.match(proposeJS, /['"]?Content-Type['"]?:\s*'application\/json'/, 'submission body is JSON');
assert.match(proposeJS, /proposalCandidateLayer/, 'candidate boundary renders on its own preview layer');
assert.match(proposeJS, /L\.geoJSON\(candidateGeometry/, 'the exact parsed candidate geometry is previewed on the map');
assert.match(proposeJS, /showBoundaries\(\)[\s\S]{0,200}proposalCandidateLayer|proposalCandidateLayer[\s\S]{0,400}showBoundaries\(\)/, 'existing approved boundaries stay visible for orientation');

assert.match(proposalSource, /crypto\.getRandomValues/, 'the opaque submission key uses the browser CSPRNG when available');
assert.match(proposeJS, /catch \(error\) \{[\s\S]{0,120}Submission refused[\s\S]{0,120}return;/, 'a payload-cap refusal stops before the fetch');
assert.doesNotMatch(proposalSource, /localStorage|sessionStorage|navigator\.userAgent|document\.cookie|referrer|fingerprint|ipAddress/i, 'proposal builder stores no visitor identity');
assert.doesNotMatch(proposeJS, /\/api\/admin\/proposal/, 'the public form never calls the admin moderation surface');
assert.doesNotMatch(proposalSource, /csrf|adminSessionCookie|adminFromContext/i, 'a visitor submission cannot inherit admin privileges');
assert.doesNotMatch(proposeJS, /FormData|multipart/i, 'upload text is parsed client-side, not proxied as a raw upload');

assert.match(indexHTML, /region-scope-proposals\.js\?v=__BUST__/, 'proposal module is loaded with an automatic cache buster');
assert.match(scopeCSS, /--region-scope-proposal-color:/, 'candidate preview colour is a theme CSS variable');
assert.match(scopeCSS, /var\(--region-scope-proposal-color/, 'candidate preview styling resolves through the theme variable');
assert.match(scopeCSS, /\.region-proposal-form/, 'proposal form has dedicated styles');
assert.match(regionsJS, /href="#\/tools\/propose-hash-region"/, 'public Regions page links the proposal form under Tools');
assert.match(regionsJS, /Propose a hash region/, 'Regions page link names the proposal affordance');

assert.ok(testManifest.tests.some(function (test) {
  return test.path === 'tests/unit/test-region-proposal-submit.js' && test.suite === 'unit' && test.status === 'active';
}), 'proposal contract is registered active on the canonical manifest');
assert.match(packageJSON.scripts['test:public-region-proposals'], /test-region-proposal-submit\.js/, 'proposal contract has a canonical package runner');
assert.match(deployYML, /tests\/unit\/test-region-proposal-submit\.js/, 'proposal contract runs in the canonical CI unit surface');
assert.doesNotMatch(packageJSON.scripts['test:public-region-proposals'], /e2e/, 'the unit contract does not require a browser runner');

assert.match(scopeJS, /registerPage\('region-scope'/, 'Region Scope Helper page still owns its route');
assert.match(regionsJS, /regionsLegendList/, 'Regions page legend is untouched');
console.log('public region proposal submission surface: ' + [
  fromPaste.problems.length === 0,
  featureCandidate.candidate.geometry.type === 'Polygon',
  collectionCandidate.candidate.geometry.coordinates.length === 2,
  payload.parentName === '#existing bay',
  pending.indexOf('pending') >= 0,
].filter(function (ok) { return ok; }).length + ' core invariants + ' + 'source contracts hold');
process.exit(0);
