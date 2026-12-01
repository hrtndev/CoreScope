#!/usr/bin/env node
'use strict';

const assert = require('assert');
const { fromRepositoryRoot } = require('../helpers/repository-root');
const helpers = require(fromRepositoryRoot('public/region-scope-helpers.js'));

const squareWithHole = {
  type: 'Polygon',
  coordinates: [
    [[0, 0], [10, 0], [10, 10], [0, 10], [0, 0]],
    [[3, 3], [7, 3], [7, 7], [3, 7], [3, 3]],
  ],
};

assert.strictEqual(helpers.pointInGeometry([1, 1], squareWithHole), true, 'point in polygon shell');
assert.strictEqual(helpers.pointInGeometry([5, 5], squareWithHole), false, 'point in polygon hole');
assert.strictEqual(helpers.pointInGeometry([0, 5], squareWithHole), true, 'outer boundary is included');
assert.strictEqual(helpers.pointInGeometry([3, 5], squareWithHole), true, 'hole boundary is included');
assert.strictEqual(helpers.pointInGeometry([12, 5], squareWithHole), false, 'point outside polygon');
assert.strictEqual(helpers.pointInGeometry([21, 1], {
  type: 'MultiPolygon',
  coordinates: [squareWithHole.coordinates, [[[20, 0], [22, 0], [22, 2], [20, 2], [20, 0]]]],
}), true, 'point in later MultiPolygon member');

const definitions = [
  { name: '#country', description: 'Country', geometry: null },
  { name: '#west', parentName: '#country', geometry: { type: 'Polygon', coordinates: [[[-10, -10], [5, -10], [5, 10], [-10, 10], [-10, -10]]] } },
  { name: '#east', parentName: '#country', geometry: { type: 'Polygon', coordinates: [[[0, -10], [10, -10], [10, 10], [0, 10], [0, -10]]] } },
  { name: '#city', parentName: '#east', geometry: { type: 'Polygon', coordinates: [[[1, 1], [2, 1], [2, 2], [1, 2], [1, 1]]] } },
  { name: '#manual', geometry: null },
];
assert.deepStrictEqual(
  helpers.recommendRegions(definitions, [1.5, 1.5]).map((d) => d.name),
  ['#country', '#east', '#city', '#west'],
  'recommendations contain complete ancestor chains in deterministic parent-before-child order'
);

assert.deepStrictEqual(
  helpers.updateSelection(['#country', '#east'], '#east', false),
  ['#country'],
  'manual removal changes selection without mutating recommendations'
);
assert.deepStrictEqual(
  helpers.updateSelection(['#country'], '#west', true),
  ['#country', '#west'],
  'manual addition is deterministic'
);
assert.deepStrictEqual(
  helpers.updateHierarchySelection(definitions, [], '#city', true),
  ['#city', '#country', '#east'],
  'selecting a child also selects the ancestors needed by its command'
);
assert.deepStrictEqual(
  helpers.updateHierarchySelection(definitions, ['#country', '#east', '#city'], '#east', false),
  ['#country'],
  'removing a parent also removes selected descendants'
);

assert.strictEqual(
  helpers.escapeHTML('<img src=x onerror="alert(1)"> Tom & \'Sue\''),
  '&lt;img src=x onerror=&quot;alert(1)&quot;&gt; Tom &amp; &#39;Sue&#39;',
  'descriptions are safe for HTML output'
);

const generated = helpers.buildCommands(definitions, ['#city', '#west']);
assert.deepStrictEqual(generated.mutationCommands, [
  'region def #country #east #city|#country #west',
], 'hierarchy mutation uses the current one-line region def syntax with a sibling jump');
assert.deepStrictEqual(generated.verificationCommands, ['region'], 'verification is a separate stage');
assert.deepStrictEqual(generated.persistenceCommands, ['region save'], 'persistence is a separate stage');
assert.deepStrictEqual(generated.homeCommands, [], 'home is not chosen by default');
assert.deepStrictEqual(generated.defaultCommands, [], 'default is not chosen by default');
assert.deepStrictEqual(generated.commands, generated.mutationCommands, 'legacy commands alias contains only the primary mutation block');
assert.match(generated.warning, /do not remove existing regions/i);
assert.match(generated.defaultWarning, /persists immediately/i, 'default persistence is explained');
assert.strictEqual(generated.mutationCommands.every((line) => Buffer.byteLength(line, 'utf8') <= 158), true,
  'region def commands respect the repeater serial byte limit');

assert.deepStrictEqual(
  helpers.buildCommands(definitions, ['#manual', '#west']).mutationCommands,
  ['region def #country #west|* #manual'],
  'separate root branches jump back to the wildcard in one region def command'
);

const staged = helpers.buildCommands(definitions, ['#city'], { home: '#east', defaultRegion: '#city' });
assert.deepStrictEqual(staged.homeCommands, ['region home #east'], 'explicit home selection generates its own stage');
assert.deepStrictEqual(staged.defaultCommands, ['region default #city'], 'explicit default selection generates its own stage');
assert.strictEqual(staged.commands.includes('region save'), false, 'primary copied block never contains persistence');

assert.throws(
  () => helpers.buildCommands([{ name: '#child', parentName: '#missing' }], ['#child']),
  /missing parent/i,
  'commands reject a selected hierarchy with a missing parent'
);
assert.throws(
  () => helpers.buildCommands([
    { name: '#a', parentName: '#b' },
    { name: '#b', parentName: '#a' },
  ], ['#a']),
  /cycle/i,
  'commands reject cyclic hierarchies'
);
assert.throws(
  () => helpers.buildCommands([{ name: '#' + 'a'.repeat(30) }], ['#' + 'a'.repeat(30)]),
  /30 UTF-8 bytes/,
  'commands reject names that firmware RegionEntry would truncate'
);
assert.doesNotThrow(
  () => helpers.buildCommands([{ name: '#' + 'a'.repeat(29) }], ['#' + 'a'.repeat(29)]),
  'commands accept the firmware maximum of 30 UTF-8 bytes'
);
const tooManyDefinitions = Array.from({ length: 33 }, (_, index) => ({ name: '#r' + index }));
assert.throws(
  () => helpers.buildCommands(tooManyDefinitions, tooManyDefinitions.map((definition) => definition.name)),
  /32 regions/,
  'commands reject a selection larger than the firmware region table'
);
const maximumDefinitions = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef'.split('').map((name) => ({ name }));
assert.doesNotThrow(
  () => helpers.buildCommands(maximumDefinitions, maximumDefinitions.map((definition) => definition.name)),
  'one-shot region def accepts the firmware maximum of 32 short region entries'
);
assert.strictEqual(
  helpers.buildCommands(maximumDefinitions, maximumDefinitions.map((definition) => definition.name)).mutationCommands.length,
  1,
  'maximum short selection remains one one-shot command'
);

function chainWithLengths(lengths) {
  return lengths.map((length, index) => ({
    name: '#' + String.fromCharCode(65 + index).repeat(length - 1),
    parentName: index ? '#' + String.fromCharCode(64 + index).repeat(lengths[index - 1] - 1) : '',
  }));
}
const exactLimitChain = chainWithLengths([29, 29, 29, 28, 28]);
assert.doesNotThrow(
  () => helpers.buildCommands(exactLimitChain, [exactLimitChain.at(-1).name]),
  '158-byte region def command fits the repeater serial input buffer'
);
const oversizedASCIIChain = chainWithLengths([29, 29, 29, 28, 29]);
assert.throws(
  () => helpers.buildCommands(oversizedASCIIChain, [oversizedASCIIChain.at(-1).name]),
  /158 UTF-8 bytes/,
  '159-byte region def command is rejected before serial truncation'
);
const oversizedMultibyteRoots = Array.from({ length: 6 }, (_, index) => ({
  name: '#' + 'é'.repeat(13) + String.fromCharCode(65 + index),
}));
assert.throws(
  () => helpers.buildCommands(oversizedMultibyteRoots, oversizedMultibyteRoots.map((definition) => definition.name)),
  /158 UTF-8 bytes/,
  'aggregate command limit is measured in UTF-8 bytes rather than JavaScript code units'
);
['#bad.name', '#bad/name', '#bad:name', '#bad@name', ''].forEach((name) => {
  assert.throws(() => helpers.buildCommands([{ name }], [name]), /firmware/i, 'reject firmware-invalid name bytes: ' + JSON.stringify(name));
});
assert.throws(
  () => helpers.buildCommands([{ name: '#root|jump' }], ['#root|jump']),
  /region def delimiter/i,
  'root names cannot inject a region def cursor jump'
);
assert.throws(
  () => helpers.buildCommands([{ name: '#root' }, { name: '#child|jump', parentName: '#root' }], ['#child|jump']),
  /region def delimiter/i,
  'child names cannot inject a region def cursor jump'
);
['#GOOD-name', '$private', '#café', '#[odd]'].forEach((name) => {
  assert.doesNotThrow(() => helpers.buildCommands([{ name }], [name]), 'accept every name whose UTF-8 bytes satisfy firmware: ' + name);
});

const details = helpers.recommendRegionDetails(definitions, [1.5, 1.5]);
assert.deepStrictEqual(details.map((item) => [item.definition.name, item.reason]), [
  ['#country', 'ancestor'], ['#east', 'direct'], ['#city', 'direct'], ['#west', 'direct'],
], 'recommendation details distinguish direct boundary matches from required ancestors');

const borderDefinitions = [
  { name: '#us', geometry: null },
  { name: '#us-tn', parentName: '#us', geometry: { type: 'Polygon', coordinates: [[[-88, 35], [-84, 35], [-84, 36.5], [-88, 36.5], [-88, 35]]] } },
  { name: '#us-ky', parentName: '#us', geometry: { type: 'Polygon', coordinates: [[[-89.6, 36.5], [-82, 36.5], [-82, 39.2], [-89.6, 39.2], [-89.6, 36.5]]] } },
];
const borderDetails = helpers.recommendRegionDetails(borderDefinitions, [-87.35, 36.30]);
assert.deepStrictEqual(borderDetails.map((item) => item.definition.name), ['#us', '#us-tn', '#us-ky'],
  'a location near a neighboring boundary includes that region as a border suggestion');
assert.strictEqual(borderDetails.find((item) => item.definition.name === '#us-ky').reason, 'nearby',
  'neighboring boundary suggestion is distinguished from automatic direct matches');
assert.ok(borderDetails.find((item) => item.definition.name === '#us-ky').distanceKm > 0,
  'border suggestions expose their approximate distance');
assert.strictEqual(helpers.recommendRegionDetails(borderDefinitions, [-87.35, 35.5]).some((item) => item.definition.name === '#us-ky'), false,
  'faraway boundaries are not suggested');

assert.deepStrictEqual(
  helpers.reconcileRecommendationSelection(definitions, ['#west'], ['#manual'], ['#east']),
  ['#country', '#manual', '#west'],
  'a new recommendation replaces old automatic geography while preserving manual additions and removals'
);
assert.deepStrictEqual(
  helpers.reconcileRecommendationSelection(definitions, ['#city'], [], ['#east']),
  ['#country'],
  'manual parent removal also suppresses invalid automatically recommended descendants'
);

const counties = [
  { geometry: { type: 'Polygon', coordinates: squareWithHole.coordinates } },
  { geometry: { type: 'MultiPolygon', coordinates: [
    [[[20, 0], [21, 0], [21, 1], [20, 0]]],
    [[[30, 0], [31, 0], [31, 1], [30, 0]]],
  ] } },
];
assert.deepStrictEqual(helpers.countiesToMultiPolygon(counties), {
  type: 'MultiPolygon',
  coordinates: [squareWithHole.coordinates, counties[1].geometry.coordinates[0], counties[1].geometry.coordinates[1]],
}, 'county geometries concatenate into a valid MultiPolygon without computational union');

assert.deepStrictEqual(helpers.parseGeoJSONGeometry({
  type: 'Feature',
  properties: {},
  geometry: squareWithHole,
}), squareWithHole, 'GeoJSON Feature import extracts Polygon geometry');
assert.throws(() => helpers.parseGeoJSONGeometry({ type: 'LineString', coordinates: [[0, 0], [1, 1]] }), /Polygon or MultiPolygon/);

const regionNames = Array.from({ length: 100 }, (_, index) => '#region-' + index);
const regionColorTable = helpers.buildRegionColorTable(regionNames.map((name) => ({ name })));
const regionColors = regionNames.map((name) => regionColorTable[name]);
assert.strictEqual(new Set(regionColors).size, 100, 'every supported region receives a distinct automatic color');
assert.strictEqual(regionColors.every((value) => /var\(--region-scope-auto-lightness\)/.test(value)), true, 'automatic colors derive from theme CSS variables');
const collisionTable = helpers.buildRegionColorTable([
  { name: '#region-29' },
  { name: '#region-32' },
]);
assert.notStrictEqual(collisionTable['#region-29'], collisionTable['#region-32'], 'active-set allocation resolves colliding automatic color slots');
assert.strictEqual(
  helpers.buildRegionColorTable([{ name: '#tn' }])['#tn'],
  helpers.buildRegionColorTable([{ name: '#tn' }, { name: '#ky' }])['#tn'],
  'adding a non-colliding region does not alter an existing name-derived color'
);
assert.strictEqual(helpers.regionColorToken('#tn', '#12ABef'), '#12abef', 'saved admin color overrides automatic assignment');
assert.match(helpers.regionColorToken('#tn', 'red'), /var\(--region-scope-auto-lightness\)/, 'invalid custom color falls back to a theme-derived automatic color');

// County picker helpers — statesFromCounties, countyFeaturesForStates,
// countiesToMultiPolygon with real-world-like county data, and
// updateSelection for county membership.

// Build a small set of county features that includes same-named counties
// in different states (Franklin County exists in TN, KY, OH, etc.).
var franklinTN = {
  type: 'Feature',
  properties: { GEOID: '47057', STUSPS: 'TN', NAME: 'Franklin', NAMELSAD: 'Franklin County' },
  geometry: { type: 'Polygon', coordinates: [[[-87.5, 35.2], [-87.3, 35.2], [-87.3, 35.4], [-87.5, 35.4], [-87.5, 35.2]]] },
};
var franklinKY = {
  type: 'Feature',
  properties: { GEOID: '21057', STUSPS: 'KY', NAME: 'Franklin', NAMELSAD: 'Franklin County' },
  geometry: { type: 'Polygon', coordinates: [[[-84.9, 37.7], [-84.7, 37.7], [-84.7, 37.9], [-84.9, 37.9], [-84.9, 37.7]]] },
};
var franklinOH = {
  type: 'Feature',
  properties: { GEOID: '39049', STUSPS: 'OH', NAME: 'Franklin', NAMELSAD: 'Franklin County' },
  geometry: { type: 'Polygon', coordinates: [[[-83.4, 39.9], [-83.0, 39.9], [-83.0, 40.1], [-83.4, 40.1], [-83.4, 39.9]]] },
};
var davidsonTN = {
  type: 'Feature',
  properties: { GEOID: '47037', STUSPS: 'TN', NAME: 'Davidson', NAMELSAD: 'Davidson County' },
  geometry: { type: 'Polygon', coordinates: [[[-87.1, 35.9], [-86.6, 35.9], [-86.6, 36.2], [-87.1, 36.2], [-87.1, 35.9]]] },
};
var jeffersonKY = {
  type: 'Feature',
  properties: { GEOID: '21089', STUSPS: 'KY', NAME: 'Jefferson', NAMELSAD: 'Jefferson County' },
  geometry: { type: 'Polygon', coordinates: [[[-85.9, 37.9], [-85.5, 37.9], [-85.5, 38.2], [-85.9, 38.2], [-85.9, 37.9]]] },
};
var allCounties = [franklinTN, franklinKY, franklinOH, davidsonTN, jeffersonKY];

// statesFromCounties — extracts unique state codes, sorted.
assert.deepStrictEqual(
  helpers.statesFromCounties(allCounties),
  ['KY', 'OH', 'TN'],
  'statesFromCounties extracts unique STUSPS codes sorted'
);
assert.deepStrictEqual(
  helpers.statesFromCounties([]),
  [],
  'statesFromCounties returns empty for no features'
);
assert.deepStrictEqual(
  helpers.statesFromCounties(null),
  [],
  'statesFromCounties handles null input'
);

// countyFeaturesForStates — filters and sorts by state, then name, then GEOID.
var tnCounties = helpers.countyFeaturesForStates(allCounties, ['TN']);
assert.strictEqual(tnCounties.length, 2, 'TN filter returns 2 counties');
assert.strictEqual(tnCounties[0].properties.GEOID, '47037', 'TN counties sorted by name (Davidson before Franklin)');
assert.strictEqual(tnCounties[1].properties.GEOID, '47057');

var kyCounties = helpers.countyFeaturesForStates(allCounties, ['KY']);
assert.strictEqual(kyCounties.length, 2, 'KY filter returns 2 counties');
assert.strictEqual(kyCounties[0].properties.GEOID, '21057', 'KY counties sorted by name (Franklin before Jefferson)');
assert.strictEqual(kyCounties[1].properties.GEOID, '21089');

var multiState = helpers.countyFeaturesForStates(allCounties, ['TN', 'KY']);
assert.strictEqual(multiState.length, 4, 'multi-state filter returns 4 counties');
assert.strictEqual(multiState[0].properties.STUSPS, 'KY', 'KY comes before TN alphabetically');
assert.strictEqual(multiState[3].properties.STUSPS, 'TN', 'TN counties come after KY');

var emptyFilter = helpers.countyFeaturesForStates(allCounties, []);
assert.strictEqual(emptyFilter.length, 0, 'empty state filter returns no counties');

var noMatch = helpers.countyFeaturesForStates(allCounties, ['CA']);
assert.strictEqual(noMatch.length, 0, 'non-existent state filter returns no counties');

// countiesToMultiPolygon — combines county geometries into MultiPolygon.
var tnMulti = helpers.countiesToMultiPolygon(tnCounties);
assert.strictEqual(tnMulti.type, 'MultiPolygon', 'combined TN counties produce MultiPolygon');
assert.strictEqual(tnMulti.coordinates.length, 2, 'two TN counties produce two polygon coordinate arrays');

var franklinMulti = helpers.countiesToMultiPolygon([franklinTN, franklinKY, franklinOH]);
assert.strictEqual(franklinMulti.type, 'MultiPolygon', 'same-named counties in different states produce MultiPolygon');
assert.strictEqual(franklinMulti.coordinates.length, 3, 'three Franklin counties produce three polygon coordinate arrays');

// updateSelection — add/remove county by GEOID, sorted, deduplicated.
var sel = helpers.updateSelection([], '47057', true);
assert.deepStrictEqual(sel, ['47057'], 'add first county');

sel = helpers.updateSelection(sel, '47037', true);
assert.deepStrictEqual(sel, ['47037', '47057'], 'add second county, sorted by GEOID');

sel = helpers.updateSelection(sel, '47057', false);
assert.deepStrictEqual(sel, ['47037'], 'remove county by GEOID');

sel = helpers.updateSelection(sel, '47037', false);
assert.deepStrictEqual(sel, [], 'remove last county');

// Same GEOID add twice is a no-op (Set deduplication).
sel = helpers.updateSelection(['47057'], '47057', true);
assert.deepStrictEqual(sel, ['47057'], 'adding existing GEOID is idempotent');

// updateSelection preserves sort order across state changes.
sel = helpers.updateSelection(['21057'], '47057', true);
assert.deepStrictEqual(sel, ['21057', '47057'], 'GEOID sort across states');

sel = helpers.updateSelection(['21057', '47057'], '21057', false);
assert.deepStrictEqual(sel, ['47057'], 'removal keeps remaining sorted');

// countiesToMultiPolygon handles null/empty input gracefully.
assert.deepStrictEqual(helpers.countiesToMultiPolygon(null), { type: 'MultiPolygon', coordinates: [] }, 'null input returns empty MultiPolygon');
assert.deepStrictEqual(helpers.countiesToMultiPolygon([]), { type: 'MultiPolygon', coordinates: [] }, 'empty input returns empty MultiPolygon');

// countiesToMultiPolygon handles mixed geometry types (Polygon + MultiPolygon features).
var mixedCounties = [
  { geometry: { type: 'Polygon', coordinates: [[[0, 0], [1, 0], [1, 1], [0, 1], [0, 0]]] } },
  { geometry: { type: 'MultiPolygon', coordinates: [[[2, 0], [3, 0], [3, 1], [2, 1], [2, 0]], [[4, 0], [5, 0], [5, 1], [4, 1], [4, 0]]] } },
];
var mixedResult = helpers.countiesToMultiPolygon(mixedCounties);
assert.strictEqual(mixedResult.type, 'MultiPolygon', 'mixed geometry types produce MultiPolygon');
assert.strictEqual(mixedResult.coordinates.length, 3, 'Polygon + MultiPolygon feature yields 3 coordinate arrays');

// countiesToMultiPolygon skips features with no geometry.
var sparseCounties = [
  { geometry: { type: 'Polygon', coordinates: [[[0, 0], [1, 0], [1, 1], [0, 1], [0, 0]]] } },
  {},
  { geometry: null },
];
var sparseResult = helpers.countiesToMultiPolygon(sparseCounties);
assert.strictEqual(sparseResult.coordinates.length, 1, 'null/missing geometry features are skipped');

console.log('tests/unit/test-region-scope-helper.js: all tests passed');
