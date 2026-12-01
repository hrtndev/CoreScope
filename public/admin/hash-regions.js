(function (root, factory) {
  'use strict';
  var api = factory();
  if (typeof module === 'object' && module.exports) module.exports = api;
  if (root) root.HashRegionAdminCore = api;
})(typeof window !== 'undefined' ? window : globalThis, function () {
  'use strict';
  var MAX_PAYLOAD_BYTES = 1024 * 1024;

  function normalize(name) {
    name = String(name || '').trim();
    if (!name) return '';
    return name.charAt(0) === '#' ? name : '#' + name;
  }

  function normalizeColor(value) {
    var color = String(value || '').trim();
    if (!color) return '';
    if (!/^#[0-9a-f]{6}$/i.test(color)) throw new Error('Region color must use #RRGGBB format.');
    return color.toLowerCase();
  }

  function clone(value) { return value == null ? value : JSON.parse(JSON.stringify(value)); }

  function renameDefinition(definitions, index, requestedName) {
    var next = normalize(requestedName);
    var previous = normalize(definitions[index].name);
    if (!next || next === '#') throw new Error('Every region needs a name after #.');
    if (definitions.some(function (item, itemIndex) { return itemIndex !== index && normalize(item.name) === next; })) {
      throw new Error('Duplicate region name: ' + next);
    }
    definitions[index].name = next;
    definitions.forEach(function (item, itemIndex) {
      if (itemIndex !== index && normalize(item.parentName) === previous) item.parentName = next;
    });
    return next;
  }

  function descendantNames(definitions, index) {
    var descendants = new Set();
    var frontier = [normalize(definitions[index].name)];
    while (frontier.length) {
      var parent = frontier.pop();
      definitions.forEach(function (item) {
        var name = normalize(item.name);
        if (name && normalize(item.parentName) === parent && !descendants.has(name)) {
          descendants.add(name);
          frontier.push(name);
        }
      });
    }
    return descendants;
  }

  function parentCandidateNames(definitions, index) {
    var blocked = descendantNames(definitions, index);
    blocked.add(normalize(definitions[index].name));
    return definitions.map(function (item) { return normalize(item.name); }).filter(function (name) {
      return name && !blocked.has(name);
    });
  }

  function validateHierarchy(definitions) {
    var names = new Set();
    var parents = {};
    definitions.forEach(function (item) {
      var name = normalize(item.name);
      var parent = normalize(item.parentName);
      if (!name || name === '#') throw new Error('Every region needs a name after #.');
      if (names.has(name)) throw new Error('Duplicate region name: ' + name);
      names.add(name);
      parents[name] = parent;
    });
    Object.keys(parents).forEach(function (name) {
      if (parents[name] && !names.has(parents[name])) throw new Error('Missing parent ' + parents[name] + ' for ' + name + '.');
      if (parents[name] === name) throw new Error(name + ' cannot be its own parent.');
    });
    var state = {};
    function visit(name) {
      if (state[name] === 1) throw new Error('Region hierarchy contains a cycle at ' + name + '.');
      if (state[name] === 2) return;
      state[name] = 1;
      if (parents[name]) visit(parents[name]);
      state[name] = 2;
    }
    Object.keys(parents).forEach(visit);
    return true;
  }

  function orderDefinitionsParentFirst(definitions) {
    var byParent = new Map();
    var names = new Set((definitions || []).map(function (item) { return normalize(item.name); }));
    (definitions || []).forEach(function (definition) {
      var parent = normalize(definition.parentName);
      if (!parent || !names.has(parent)) parent = '';
      if (!byParent.has(parent)) byParent.set(parent, []);
      byParent.get(parent).push(definition);
    });
    var ordered = [];
    var visited = new Set();
    function visit(definition, depth) {
      if (visited.has(definition)) return;
      visited.add(definition);
      ordered.push({ definition: definition, depth: depth });
      (byParent.get(normalize(definition.name)) || []).forEach(function (child) { visit(child, depth + 1); });
    }
    (byParent.get('') || []).forEach(function (definition) { visit(definition, 0); });
    (definitions || []).forEach(function (definition) { visit(definition, 0); });
    return ordered;
  }

  function replacePolygonOuterRing(geometry, points) {
    if (geometry && geometry.type !== 'Polygon') throw new Error('Use full GeoJSON editing for MultiPolygon boundaries.');
    var ring = points.map(function (position) { return [Number(position[0]), Number(position[1])]; });
    if (ring.length < 3) throw new Error('Enter at least three vertices.');
    ring.push(ring[0].slice());
    var holes = geometry && geometry.coordinates ? clone(geometry.coordinates.slice(1)) : [];
    return { type: 'Polygon', coordinates: [ring].concat(holes) };
  }

  function geometryToEditableGeoJSON(geometry) {
    return geometry ? JSON.stringify(geometry, null, 2) : '';
  }

  function parseEditableGeoJSON(text) {
    var geometry = JSON.parse(String(text || ''));
    if (!geometry || (geometry.type !== 'Polygon' && geometry.type !== 'MultiPolygon') || !Array.isArray(geometry.coordinates)) {
      throw new Error('GeoJSON must be a Polygon or MultiPolygon geometry.');
    }
    return clone(geometry);
  }

  function sampleFreehandPoint(points, point, minimumDistance) {
    var result = points.slice();
    if (!result.length) { result.push(point.slice()); return result; }
    var previous = result[result.length - 1];
    var dx = point[0] - previous[0];
    var dy = point[1] - previous[1];
    if (Math.sqrt(dx * dx + dy * dy) >= minimumDistance) result.push(point.slice());
    return result;
  }

  function utf8Bytes(text) {
    if (typeof TextEncoder !== 'undefined') return new TextEncoder().encode(text).length;
    if (typeof Buffer !== 'undefined') return Buffer.byteLength(text, 'utf8');
    return unescape(encodeURIComponent(text)).length;
  }

  function payloadByteStatus(payload) {
    var bytes = utf8Bytes(JSON.stringify(payload));
    var overLimit = bytes > MAX_PAYLOAD_BYTES;
    return {
      bytes: bytes,
      overLimit: overLimit,
      message: bytes.toLocaleString() + ' bytes — ' + (overLimit ? 'over 1 MiB limit' : 'under 1 MiB limit'),
    };
  }

  function backupImportSummary(result) {
    result = result || {};
    var mode = result.mode === 'replace' ? 'replace' : 'merge';
    var parts = [Number(result.added || 0) + ' added', Number(result.updated || 0) + ' updated'];
    if (mode === 'merge') parts.push(Number(result.preserved || 0) + ' preserved');
    else parts.push(Number(result.removed || 0) + ' removed');
    return 'Valid ' + mode + ' backup: ' + parts.join(', ') + '; ' + Number(result.total || 0) + ' regions after import.';
  }

  function isCurrentBackupPreview(generation, currentGeneration, mode, currentMode, text, currentText) {
    return generation === currentGeneration && mode === currentMode && text === currentText;
  }

  var PROPOSAL_ACTIONS = ['approve', 'reject', 'reopen', 'revise', 'comment', 'redact', 'redact-event'];

  function proposalQueueSummary(queue) {
    queue = queue || {};
    var pending = Number(queue.pendingCount || 0);
    var total = Number(queue.total || 0);
    if (!total) return 'No proposal threads recorded.';
    return 'Pending proposals: ' + pending + ' of ' + total + ' recorded.';
  }

  function proposalDisplayNote(proposal) {
    proposal = proposal || {};
    if (proposal.noteRedacted) return 'Note redacted.';
    return String(proposal.note || '');
  }

  function proposalEventTombstone(event) {
    event = event || {};
    if (event.redacted) return '[redacted — reason retained in this row]';
    return String(event.note || '');
  }

  function proposalEventView(event) {
    event = event || {};
    return [String(event.kind || ''), String(event.actorLabel || ''), proposalEventTombstone(event)];
  }

  function proposalHistoryPath(proposalId, offset, limit) {
    var id = String(proposalId == null ? '' : proposalId);
    if (!/^\d+$/.test(id)) throw new Error('Proposal history requires a numeric thread id.');
    var path = '/api/admin/proposals/hash-regions/' + id;
    return offset > 0 ? path + '?limit=' + Number(limit) + '&offset=' + Number(offset) : path;
  }

  // PRO-1427 finding 6: the queue window must stay reachable for decided
  // threads. Only whitelisted statuses become query params — an unknown or
  // missing filter keeps the default pending window, and nothing user-typed
  // reaches the URL unescaped.
  function proposalQueuePath(status, offset) {
    var allowed = ['pending', 'approved', 'rejected', 'all'];
    var value = String(status || '');
    if (allowed.indexOf(value) === -1) value = 'pending';
    var path = '/api/admin/proposals/hash-regions?status=' + encodeURIComponent(value);
    var windowOffset = Number(offset || 0);
    if (windowOffset > 0) path += '&offset=' + windowOffset;
    return path;
  }

  function proposalQueueHasMore(queue) {
    queue = queue || {};
    if (typeof queue.hasMore === 'boolean') return queue.hasMore;
    var shown = Number(queue.offset || 0) + (queue.proposals ? queue.proposals.length : 0);
    return shown < Number(queue.total || 0);
  }

  function proposalQueueFilterLabel(status) {
    var labels = { pending: 'Pending', approved: 'Approved', rejected: 'Rejected', all: 'All threads' };
    return labels[String(status || '')] || 'Pending';
  }

  function proposalActionPath(action) {
    var name = String(action || '');
    if (PROPOSAL_ACTIONS.indexOf(name) === -1) throw new Error('unknown moderation action: ' + name);
    return '/api/admin/proposals/hash-regions/' + name;
  }

  function proposalDecisionText(result) {
    result = result || {};
    return 'Thread ' + String(result.proposalName || '') + ' settled as ' + String(result.status || '') +
      ' at revision ' + Number(result.revision || 0) + '.';
  }

  return {
    MAX_PAYLOAD_BYTES: MAX_PAYLOAD_BYTES,
    normalize: normalize,
    normalizeColor: normalizeColor,
    renameDefinition: renameDefinition,
    descendantNames: descendantNames,
    parentCandidateNames: parentCandidateNames,
    validateHierarchy: validateHierarchy,
    orderDefinitionsParentFirst: orderDefinitionsParentFirst,
    replacePolygonOuterRing: replacePolygonOuterRing,
    geometryToEditableGeoJSON: geometryToEditableGeoJSON,
    parseEditableGeoJSON: parseEditableGeoJSON,
    sampleFreehandPoint: sampleFreehandPoint,
    payloadByteStatus: payloadByteStatus,
    backupImportSummary: backupImportSummary,
    isCurrentBackupPreview: isCurrentBackupPreview,
    PROPOSAL_ACTIONS: PROPOSAL_ACTIONS,
    proposalQueueSummary: proposalQueueSummary,
    proposalDisplayNote: proposalDisplayNote,
    proposalEventTombstone: proposalEventTombstone,
    proposalEventView: proposalEventView,
    proposalHistoryPath: proposalHistoryPath,
    proposalQueuePath: proposalQueuePath,
    proposalQueueHasMore: proposalQueueHasMore,
    proposalQueueFilterLabel: proposalQueueFilterLabel,
    proposalActionPath: proposalActionPath,
    proposalDecisionText: proposalDecisionText,
  };
});

(function () {
  'use strict';
  if (typeof document === 'undefined') return;
  var core = window.HashRegionAdminCore;

  var listEl = document.getElementById('region-editor-list');
  var isEditorPage = !!listEl;
  var isProposalPage = !!document.getElementById('proposal-review-section');
  var errorEl = document.getElementById('regions-error');
  var saveBtn = document.getElementById('save-regions-btn');
  var saveStatus = document.getElementById('save-status');
  var stateSelect = document.getElementById('state-select');
  var countySelect = document.getElementById('county-select');
  var coordinateInput = document.getElementById('geometry-coordinates');
  var geoJSONInput = document.getElementById('geojson-import');
  var payloadStatus = document.getElementById('payload-size-status');
  var freehandInput = document.getElementById('freehand-mode');
  var applyCountiesBtn = document.getElementById('apply-counties-btn');
  var exportRegionsBtn = document.getElementById('export-regions-btn');
  var chooseBackupBtn = document.getElementById('choose-region-backup-btn');
  var backupFileInput = document.getElementById('region-backup-file');
  var backupModeSelect = document.getElementById('region-backup-mode');
  var replaceConfirmInput = document.getElementById('region-replace-confirm');
  var importRegionsBtn = document.getElementById('import-regions-btn');
  var backupStatus = document.getElementById('region-backup-status');
  var definitions = [];
  var rows = [];
  var counties = [];
  var countyByGeoID = new Map();
  var activeIndex = -1;
  var map;
  var geometryLayer;
  var vertexLayer;
  var drawing = false;
  var drawingOwner = null;
  var editGeneration = 0;
  var freehandPointerDown = false;
  var freehandPointerId = null;
  var suppressNextClick = false;
  var drawingPoints = [];
  var tileLayer;
  var regionsLoaded = false;
  var saveRevision = null; // finding 9: token from the last structured load
  var backupText = '';
  var backupPreview = null;
  var backupPreviewText = '';
  var backupPreviewMode = '';
  var backupValidationGeneration = 0;
  var proposalQueueStatus = document.getElementById('proposal-queue-status');
  var proposalQueueList = document.getElementById('proposal-queue-list');
  var proposalQueueFilter = document.getElementById('proposal-queue-filter');
  var proposalQueueMoreBtn = document.getElementById('proposal-queue-more-btn');
  var proposalSelectedStatus = document.getElementById('proposal-selected-status');
  var proposalApproveBtn = document.getElementById('proposal-approve-btn');
  var proposalRejectBtn = document.getElementById('proposal-reject-btn');
  var proposalReopenBtn = document.getElementById('proposal-reopen-btn');
  var proposalRejectReason = document.getElementById('proposal-reject-reason');
  var proposalReviseName = document.getElementById('proposal-revise-name');
  var proposalReviseParent = document.getElementById('proposal-revise-parent');
  var proposalReviseNote = document.getElementById('proposal-revise-note');
  var proposalReviseGeometry = document.getElementById('proposal-revise-geometry');
  var proposalGeometryStatus = document.getElementById('proposal-geometry-status');
  var proposalReviseBtn = document.getElementById('proposal-revise-btn');
  var proposalRedactNoteBtn = document.getElementById('proposal-redact-note-btn');
  var proposalRedactReason = document.getElementById('proposal-redact-reason');
  var proposalEventRedactBtn = document.getElementById('proposal-event-redact-btn');
  var proposalDecisionStatus = document.getElementById('proposal-decision-status');
  var proposalCommentForm = document.getElementById('proposal-comment-form');
  var proposalCommentBtn = document.getElementById('proposal-comment-btn');
  var proposalCommentInput = document.getElementById('proposal-comment-input');
  var proposalHistoryStatus = document.getElementById('proposal-history-status');
  var proposalHistoryList = document.getElementById('proposal-history-list');
  var proposalHistoryMoreBtn = document.getElementById('proposal-history-more-btn');
  var proposalHistoryBackBtn = document.getElementById('proposal-history-back-btn');
  var proposalHistoryRetryBtn = document.getElementById('proposal-history-retry-btn');
  var proposalHistoryGeometryStatus = document.getElementById('proposal-history-geometry-status');
  var proposalFields = [proposalReviseName, proposalReviseParent, proposalReviseNote, proposalReviseGeometry];
  var proposalReview = null;
  var approvedBoundaries = [];
  var proposalLayer = null;
  var proposalHistoryLayer = null;
  var proposalComparisonBounds = null;

  function payloadObject() {
    return { hashRegionDefinitions: definitions.map(function (definition) {
      return {
        name: core.normalize(definition.name),
        parentName: core.normalize(definition.parentName),
        description: String(definition.description || '').trim(),
        color: core.normalizeColor(definition.color),
        geometry: definition.geometry || null,
      };
    }) };
  }

  function updatePayloadStatus() {
    var status = core.payloadByteStatus(payloadObject());
    payloadStatus.textContent = status.message;
    payloadStatus.classList.toggle('is-over-limit', status.overLimit);
    saveBtn.disabled = !regionsLoaded || status.overLimit;
    saveBtn.setAttribute('aria-disabled', saveBtn.disabled ? 'true' : 'false');
    return status;
  }

  function getCookie(name) {
    var match = document.cookie.match(new RegExp('(?:^|; )' + name + '=([^;]*)'));
    return match ? decodeURIComponent(match[1]) : '';
  }

  function csrfHeaders() {
    return { 'X-CSRF-Token': getCookie('corescope_admin_csrf') };
  }

  function fetchJSON(url, opts, ownsRequest) {
    opts = opts || {};
    var headers = Object.assign({}, opts.headers, csrfHeaders());
    return fetch(url, Object.assign({ credentials: 'same-origin' }, opts, { headers: headers })).then(function (response) {
      if (response.status === 401) {
        if (!ownsRequest || ownsRequest()) window.location.href = '/admin/login';
        throw new Error('not logged in');
      }
      return response.json().then(function (body) {
        if (!response.ok) throw new Error(body.error || ('request failed (' + response.status + ')'));
        return body;
      });
    });
  }

  function backupMode() {
    return backupModeSelect.value === 'replace' ? 'replace' : 'merge';
  }

  function refreshBackupImportButton() {
    var mode = backupMode();
    var previewMatches = backupPreview && backupPreview.revision && backupPreviewText === backupText && backupPreviewMode === mode;
    var confirmed = mode !== 'replace' || replaceConfirmInput.checked;
    importRegionsBtn.disabled = !backupText || !previewMatches || !confirmed;
    replaceConfirmInput.disabled = mode !== 'replace';
  }

  function validateBackupForImport() {
    var generation = ++backupValidationGeneration;
    var text = backupText;
    var mode = backupMode();
    backupPreview = null;
    backupPreviewText = '';
    backupPreviewMode = '';
    refreshBackupImportButton();
    backupStatus.classList.toggle('is-destructive', mode === 'replace');
    if (!text) {
      backupStatus.textContent = 'Choose a backup file to validate it before import.';
      return Promise.resolve();
    }
    backupStatus.textContent = 'Validating backup without changing saved regions…';
    return fetchJSON('/api/admin/hash-regions/import?mode=' + encodeURIComponent(mode) + '&dryRun=true', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: text,
    }).then(function (preview) {
      if (!core.isCurrentBackupPreview(generation, backupValidationGeneration, mode, backupMode(), text, backupText)) return;
      backupPreview = preview;
      backupPreviewText = text;
      backupPreviewMode = mode;
      backupStatus.textContent = core.backupImportSummary(preview) +
        (mode === 'replace' && preview.removed ? ' Confirm the removal warning before importing.' : '');
      refreshBackupImportButton();
    }).catch(function (error) {
      if (!core.isCurrentBackupPreview(generation, backupValidationGeneration, mode, backupMode(), text, backupText)) return;
      backupStatus.textContent = 'Backup rejected: ' + (error.message || String(error));
      refreshBackupImportButton();
    });
  }

  function readBackupFile(file) {
    if (file && typeof file.text === 'function') return file.text();
    return new Promise(function (resolve, reject) {
      var reader = new FileReader();
      reader.onload = function () { resolve(String(reader.result || '')); };
      reader.onerror = function () { reject(new Error('Unable to read the selected backup file.')); };
      reader.readAsText(file);
    });
  }

  function normalize(name) {
    return core.normalize(name);
  }

  function cloneGeometry(geometry) {
    return geometry ? JSON.parse(JSON.stringify(geometry)) : null;
  }

  function field(labelText, control) {
    var wrap = document.createElement('div');
    wrap.className = 'region-definition-field';
    var label = document.createElement('label');
    label.textContent = labelText;
    label.htmlFor = control.id;
    wrap.appendChild(label);
    wrap.appendChild(control);
    return wrap;
  }

  function makeInput(id, value) {
    var input = document.createElement('input');
    input.id = id;
    input.type = 'text';
    input.value = value || '';
    return input;
  }

  function createRegionRow(definition, index, depth) {
    var card = document.createElement('article');
    card.className = 'region-definition-card';
    card.style.setProperty('--region-tree-depth', String(depth || 0));
    card.classList.toggle('is-child-region', depth > 0);
    card.setAttribute('aria-label', (depth ? 'Child region level ' + depth + ': ' : 'Root region: ') + (definition.name || 'unnamed'));
    var name = makeInput('region-name-' + index, definition.name);
    name.maxLength = 64;
    name.placeholder = '#region-name';
    var parent = document.createElement('select');
    parent.id = 'region-parent-' + index;
    var description = document.createElement('textarea');
    description.id = 'region-description-' + index;
    description.maxLength = 2000;
    description.value = definition.description || '';
    description.placeholder = 'Explain when and why this scope applies.';
    var colorInput = document.createElement('input');
    colorInput.id = 'region-color-' + index;
    colorInput.type = 'color';
    var customColor = core.normalizeColor(definition.color);
    if (customColor) colorInput.value = customColor;
    else {
      var themeColor = getComputedStyle(document.documentElement).getPropertyValue('--accent').trim();
      try { colorInput.value = core.normalizeColor(themeColor); } catch (_) { /* retain browser default */ }
    }
    colorInput.disabled = !customColor;
    var automaticColor = document.createElement('input');
    automaticColor.id = 'region-color-auto-' + index;
    automaticColor.type = 'checkbox';
    automaticColor.checked = !customColor;
    var automaticColorLabel = document.createElement('label');
    automaticColorLabel.className = 'region-color-auto';
    automaticColorLabel.htmlFor = automaticColor.id;
    automaticColorLabel.appendChild(automaticColor);
    automaticColorLabel.appendChild(document.createTextNode(' Automatic color'));
    var colorField = field('Color', colorInput);
    colorField.appendChild(automaticColorLabel);
    if (customColor) card.style.setProperty('--region-admin-color', customColor);

    name.addEventListener('input', function () {
      if (activeIndex === index) {
        document.getElementById('boundary-active-status').textContent = 'Editing boundary for ' + (normalize(name.value) || 'unnamed region') + '.';
      }
    });
    name.addEventListener('blur', function () {
      clearError();
      try {
        name.value = core.renameDefinition(definitions, index, name.value);
        refreshParentSelectors();
        updateActiveStatus();
        updatePayloadStatus();
      } catch (error) {
        name.value = definitions[index].name;
        showError(error);
      }
    });
    parent.addEventListener('change', function () {
      var previous = definition.parentName;
      definition.parentName = parent.value;
      try {
        core.validateHierarchy(definitions);
        renderRows();
        updatePayloadStatus();
      } catch (error) {
        definition.parentName = previous;
        parent.value = normalize(previous);
        showError(error);
      }
    });
    description.addEventListener('input', function () { definition.description = description.value; updatePayloadStatus(); });
    colorInput.addEventListener('input', function () {
      definition.color = core.normalizeColor(colorInput.value);
      card.style.setProperty('--region-admin-color', definition.color);
      renderGeometry(false);
      updatePayloadStatus();
    });
    automaticColor.addEventListener('change', function () {
      colorInput.disabled = automaticColor.checked;
      definition.color = automaticColor.checked ? '' : core.normalizeColor(colorInput.value);
      if (definition.color) card.style.setProperty('--region-admin-color', definition.color);
      else card.style.removeProperty('--region-admin-color');
      renderGeometry(false);
      updatePayloadStatus();
    });

    var actions = document.createElement('div');
    actions.className = 'region-card-actions';
    var edit = document.createElement('button');
    edit.type = 'button'; edit.className = 'btn-secondary'; edit.textContent = 'Edit boundary';
    edit.addEventListener('click', function () { setActive(index, true); });
    var remove = document.createElement('button');
    remove.type = 'button'; remove.className = 'toggle on'; remove.textContent = 'Remove';
    remove.setAttribute('aria-label', 'Remove ' + (definition.name || 'region'));
    remove.addEventListener('click', function () {
      var removedName = normalize(definition.name);
      var child = definitions.find(function (item) { return normalize(item.parentName) === removedName; });
      if (child) {
        showError(new Error('Move or remove child ' + normalize(child.name) + ' before removing ' + removedName + '.'));
        return;
      }
      cancelDrawing();
      definitions.splice(index, 1);
      activeIndex = -1;
      renderRows();
      renderGeometry(false);
      updatePayloadStatus();
    });
    actions.appendChild(edit);
    actions.appendChild(remove);

    card.appendChild(field('Name', name));
    card.appendChild(field('Parent', parent));
    card.appendChild(field('Description', description));
    card.appendChild(colorField);
    card.appendChild(actions);
    listEl.appendChild(card);
    rows.push({ card: card, name: name, parent: parent, description: description, color: colorInput });
  }

  function renderRows() {
    var activeDefinition = activeIndex >= 0 ? definitions[activeIndex] : null;
    var ordered = core.orderDefinitionsParentFirst(definitions);
    definitions = ordered.map(function (item) { return item.definition; });
    activeIndex = activeDefinition ? definitions.indexOf(activeDefinition) : -1;
    while (listEl.firstChild) listEl.removeChild(listEl.firstChild);
    rows = [];
    if (!definitions.length) {
      var empty = document.createElement('p');
      empty.className = 'admin-note';
      empty.textContent = 'No regions configured yet.';
      listEl.appendChild(empty);
    } else {
      definitions.forEach(function (definition, index) {
        var orderedItem = ordered.find(function (item) { return item.definition === definition; });
        createRegionRow(definition, index, orderedItem ? orderedItem.depth : 0);
      });
    }
    refreshParentSelectors();
    rows.forEach(function (row, index) { row.card.classList.toggle('is-active', index === activeIndex); });
  }

  function refreshParentSelectors() {
    rows.forEach(function (row, index) {
      var saved = definitions[index].parentName || '';
      while (row.parent.firstChild) row.parent.removeChild(row.parent.firstChild);
      var root = document.createElement('option');
      root.value = ''; root.textContent = 'Wildcard root (*)';
      row.parent.appendChild(root);
      core.parentCandidateNames(definitions, index).forEach(function (normalized) {
        var option = document.createElement('option');
        option.value = normalized; option.textContent = normalized;
        row.parent.appendChild(option);
      });
      var normalizedSaved = normalize(saved);
      var canSelectSaved = !normalizedSaved || Array.prototype.some.call(row.parent.options, function (option) { return option.value === normalizedSaved; });
      if (!canSelectSaved) {
        var invalid = document.createElement('option');
        invalid.value = normalizedSaved;
        invalid.textContent = normalizedSaved + ' (invalid parent — choose another)';
        row.parent.appendChild(invalid);
      }
      row.parent.value = normalizedSaved;
    });
  }

  function updateActiveStatus() {
    var status = document.getElementById('boundary-active-status');
    status.textContent = activeIndex >= 0 && definitions[activeIndex]
      ? 'Editing boundary for ' + (normalize(definitions[activeIndex].name) || 'unnamed region') + '.'
      : 'Choose “Edit boundary” on a region.';
  }

  function setActive(index, fit) {
    if (definitions[activeIndex] !== definitions[index]) cancelDrawing();
    activeIndex = index;
    rows.forEach(function (row, rowIndex) { row.card.classList.toggle('is-active', rowIndex === index); });
    updateActiveStatus();
    renderGeometry(fit);
  }

  function leafletColor(variable, fallback) {
    return getComputedStyle(document.documentElement).getPropertyValue(variable).trim() || fallback;
  }

  function syncTileLayer() {
    if (isProposalPage) return;
    var dark = document.documentElement.getAttribute('data-theme') === 'dark';
    var providers = window.MC_TILE_PROVIDERS || {};
    var id = dark && window.MC_getDarkTileProvider ? window.MC_getDarkTileProvider() :
      (!dark && window.MC_getLightTileProvider ? window.MC_getLightTileProvider() : (dark ? 'carto-dark' : 'carto-light'));
    var provider = providers[id];
    var url = provider ? (typeof provider.url === 'function' ? provider.url() : provider.url) :
      (dark ? 'https://{s}.basemaps.cartocdn.com/dark_all/{z}/{x}/{y}{r}.png' : 'https://{s}.basemaps.cartocdn.com/light_all/{z}/{x}/{y}{r}.png');
    if (tileLayer) map.removeLayer(tileLayer);
    tileLayer = L.tileLayer(url, {
      attribution: provider ? provider.attribution : '© OpenStreetMap contributors © CARTO',
      maxZoom: provider ? provider.maxZoom : 19,
    }).addTo(map);
    var pane = map.getPane('tilePane');
    if (pane) pane.style.filter = dark && provider && provider.invertFilter ? provider.invertFilter : '';
  }

  function cancelDrawing() {
    ++editGeneration;
    drawing = false;
    drawingOwner = null;
    drawingPoints = [];
    freehandPointerDown = false;
    var pointerId = freehandPointerId;
    freehandPointerId = null;
    suppressNextClick = false;
    if (map) {
      var container = map.getContainer();
      if (pointerId !== null && container.hasPointerCapture(pointerId)) container.releasePointerCapture(pointerId);
      map.dragging.enable();
    }
    document.getElementById('finish-polygon-btn').disabled = true;
  }

  function isCurrentDrawing() {
    return drawing && drawingOwner === definitions[activeIndex];
  }

  function addFreehandPoint(event) {
    if (!isCurrentDrawing() || event.pointerId !== freehandPointerId) return;
    var rect = map.getContainer().getBoundingClientRect();
    var point = map.containerPointToLatLng(L.point(event.clientX - rect.left, event.clientY - rect.top));
    drawingPoints = core.sampleFreehandPoint(drawingPoints, [point.lng, point.lat], 0.0001);
    renderDrawingVertices();
  }

  function initMap() {
    map = L.map('geometry-map', { preferCanvas: true }).setView([35.85, -86.4], 7);
    if (!isProposalPage) syncTileLayer();
    geometryLayer = L.layerGroup().addTo(map);
    vertexLayer = L.layerGroup().addTo(map);
    map.on('click', function (event) {
      if (suppressNextClick) { suppressNextClick = false; return; }
      if (!isCurrentDrawing() || freehandInput.checked || activeIndex < 0) return;
      drawingPoints.push([event.latlng.lng, event.latlng.lat]);
      renderDrawingVertices();
    });
    var container = map.getContainer();
    container.addEventListener('pointerdown', function (event) {
      if (!isCurrentDrawing() || !freehandInput.checked || activeIndex < 0 || freehandPointerDown) return;
      freehandPointerDown = true;
      freehandPointerId = event.pointerId;
      suppressNextClick = true;
      container.setPointerCapture(event.pointerId);
      map.dragging.disable();
      addFreehandPoint(event);
      event.preventDefault();
    });
    container.addEventListener('pointermove', function (event) {
      if (!freehandPointerDown || !isCurrentDrawing() || event.pointerId !== freehandPointerId) return;
      addFreehandPoint(event);
      event.preventDefault();
    });
    function endFreehand(event) {
      if (!freehandPointerDown || event.pointerId !== freehandPointerId) return;
      freehandPointerDown = false;
      freehandPointerId = null;
      if (event.type !== 'lostpointercapture' && container.hasPointerCapture(event.pointerId)) container.releasePointerCapture(event.pointerId);
      map.dragging.enable();
      if (event.cancelable) event.preventDefault();
    }
    container.addEventListener('pointerup', endFreehand);
    container.addEventListener('pointercancel', endFreehand);
    container.addEventListener('lostpointercapture', endFreehand);
    if (!isProposalPage) {
      window.addEventListener('theme-changed', syncTileLayer);
      window.addEventListener('mc-tile-provider-changed', syncTileLayer);
      new MutationObserver(syncTileLayer).observe(document.documentElement, { attributes: true, attributeFilter: ['data-theme'] });
    }
  }

  function polygonOuterCoordinates(geometry) {
    if (!geometry || geometry.type !== 'Polygon' || !geometry.coordinates.length) return [];
    var ring = geometry.coordinates[0].slice();
    if (ring.length > 1 && ring[0][0] === ring[ring.length - 1][0] && ring[0][1] === ring[ring.length - 1][1]) ring.pop();
    return ring;
  }

  function renderCoordinateText(geometry) {
    geoJSONInput.value = core.geometryToEditableGeoJSON(geometry);
    var multiPolygon = geometry && geometry.type === 'MultiPolygon';
    document.getElementById('draw-polygon-btn').disabled = !!multiPolygon;
    freehandInput.disabled = !!multiPolygon;
    if (multiPolygon) freehandInput.checked = false;
    if (multiPolygon) {
      coordinateInput.value = '';
      coordinateInput.disabled = true;
      document.getElementById('apply-coordinates-btn').disabled = true;
      coordinateInput.placeholder = 'Use the full GeoJSON editor for MultiPolygon boundaries.';
      return;
    }
    coordinateInput.disabled = false;
    document.getElementById('apply-coordinates-btn').disabled = false;
    coordinateInput.placeholder = 'longitude, latitude — one vertex per line';
    coordinateInput.value = polygonOuterCoordinates(geometry).map(function (position) {
      return position[0] + ', ' + position[1];
    }).join('\n');
  }

  function addVertexMarkers(points) {
    var owner = definitions[activeIndex];
    var generation = editGeneration;
    points.forEach(function (position, index) {
      var marker = L.marker([position[1], position[0]], { draggable: true, keyboard: true, title: 'Boundary vertex ' + (index + 1) });
      marker.on('dragend', function () {
        if (owner !== definitions[activeIndex] || generation !== editGeneration) return;
        var latlng = marker.getLatLng();
        points[index] = [latlng.lng, latlng.lat];
        if (drawing) renderDrawingVertices(); else applyPolygonPoints(points);
      });
      marker.addTo(vertexLayer);
    });
  }

  function renderGeometry(fit) {
    geometryLayer.clearLayers();
    vertexLayer.clearLayers();
    var geometry = activeIndex >= 0 ? definitions[activeIndex].geometry : null;
    renderCoordinateText(geometry);
    if (!geometry) return;
    var layer = L.geoJSON(geometry, {
      style: { color: core.normalizeColor(definitions[activeIndex].color) || leafletColor('--accent', 'currentColor'), weight: 2, fillOpacity: 0.14 },
    }).addTo(geometryLayer);
    var points = polygonOuterCoordinates(geometry);
    if (points.length) addVertexMarkers(points);
    if (fit) {
      var bounds = layer.getBounds();
      if (bounds.isValid()) map.fitBounds(bounds, { padding: [20, 20] });
    }
  }

  function renderDrawingVertices() {
    geometryLayer.clearLayers();
    vertexLayer.clearLayers();
    addVertexMarkers(drawingPoints);
    if (drawingPoints.length > 1) {
      L.polyline(drawingPoints.map(function (position) { return [position[1], position[0]]; }), {
        color: leafletColor('--accent', 'currentColor'), weight: 2,
      }).addTo(geometryLayer);
    }
    coordinateInput.value = drawingPoints.map(function (position) { return position[0] + ', ' + position[1]; }).join('\n');
    document.getElementById('finish-polygon-btn').disabled = drawingPoints.length < 3;
  }

  function applyPolygonPoints(points) {
    if (activeIndex < 0 || points.length < 3) return;
    definitions[activeIndex].geometry = core.replacePolygonOuterRing(definitions[activeIndex].geometry, points);
    cancelDrawing();
    renderGeometry(false);
    updatePayloadStatus();
  }

  function setGeometry(geometry, fit) {
    if (activeIndex < 0) throw new Error('Choose a region before editing its boundary.');
    definitions[activeIndex].geometry = cloneGeometry(geometry);
    cancelDrawing();
    renderGeometry(fit);
    updatePayloadStatus();
  }

  function parseCoordinateLines(text) {
    var points = String(text || '').split(/\n+/).filter(function (line) { return line.trim(); }).map(function (line) {
      var parts = line.split(',').map(Number);
      if (parts.length !== 2 || !isFinite(parts[0]) || !isFinite(parts[1]) || parts[0] < -180 || parts[0] > 180 || parts[1] < -90 || parts[1] > 90) {
        throw new Error('Each coordinate line must be “longitude, latitude” in valid ranges.');
      }
      return parts;
    });
    if (points.length < 3) throw new Error('Enter at least three vertices.');
    return points;
  }

  function showError(error) {
    if (!errorEl) {
      if (proposalQueueStatus) proposalQueueStatus.textContent = error.message || String(error);
      return;
    }
    errorEl.style.display = 'block';
    errorEl.textContent = error.message || String(error);
  }

  function clearError() {
    errorEl.style.display = 'none';
    errorEl.textContent = '';
  }

  function refreshCountyOptions() {
    var selectedStates = new Set(Array.prototype.map.call(stateSelect.selectedOptions, function (option) { return option.value; }));
    while (countySelect.firstChild) countySelect.removeChild(countySelect.firstChild);
    counties.filter(function (feature) { return selectedStates.has(feature.properties.STUSPS); })
      .sort(function (a, b) {
        return String(a.properties.STUSPS).localeCompare(String(b.properties.STUSPS)) ||
          String(a.properties.NAME).localeCompare(String(b.properties.NAME));
      }).forEach(function (feature) {
        var option = document.createElement('option');
        option.value = String(feature.properties.GEOID);
        option.textContent = feature.properties.STUSPS + ' — ' + (feature.properties.NAMELSAD || feature.properties.NAME);
        countySelect.appendChild(option);
      });
  }

  function loadCounties() {
    return fetch('/geo/us-counties.geojson').then(function (response) {
      if (!response.ok) throw new Error('county data request failed');
      return response.json();
    }).then(function (collection) {
      counties = (collection.features || []).slice();
      countyByGeoID.clear();
      counties.forEach(function (feature) { countyByGeoID.set(String(feature.properties.GEOID), feature); });
      Array.from(new Set(counties.map(function (feature) { return feature.properties.STUSPS; }))).sort().forEach(function (state) {
        var option = document.createElement('option');
        option.value = state;
        option.textContent = state;
        option.selected = state === 'TN';
        stateSelect.appendChild(option);
      });
      refreshCountyOptions();
      stateSelect.addEventListener('change', refreshCountyOptions);
      applyCountiesBtn.disabled = false;
    }).catch(function (error) {
      counties = [];
      stateSelect.disabled = true;
      countySelect.disabled = true;
      applyCountiesBtn.disabled = true;
      document.getElementById('county-help').textContent = 'County data is unavailable. Existing boundaries and GeoJSON editing remain available.';
      console.warn('[admin-hash-regions]', error);
    });
  }

  function loadMapConfig() {
    return fetchJSON('/api/config/client').then(function (body) {
      if (body && body.map) window.MC_MAP_CFG = body.map;
      if (window.MC_initTileRegistry) window.MC_initTileRegistry(true);
    }).catch(function (error) {
      if (error.message === 'not logged in') throw error;
      console.warn('[admin-hash-regions]', error);
    }).then(initMap);
  }

  function renderProposalRows(queue) {
    while (proposalQueueList.firstChild) proposalQueueList.removeChild(proposalQueueList.firstChild);
    (queue.proposals || []).forEach(function (proposal) {
      var card = document.createElement('article');
      card.className = 'proposal-thread-card' + (proposal.status === 'pending' ? '' : ' is-decided');
      card.setAttribute('data-proposal-id', String(proposal.proposalId));
      card.setAttribute('data-revision', String(proposal.revision));
      if (proposalReview && proposalReview.proposal.proposalId === proposal.proposalId) card.classList.add('is-selected');
      var head = document.createElement('div');
      head.className = 'proposal-thread-head';
      var title = document.createElement('strong');
      title.textContent = proposal.proposalName + (proposal.parentName ? ' → ' + proposal.parentName : '');
      head.appendChild(title);
      var select = document.createElement('button');
      select.type = 'button';
      select.className = 'btn-secondary';
      select.textContent = 'Review';
      select.addEventListener('click', function () { selectProposalThread(proposal); });
      head.appendChild(select);
      card.appendChild(head);
      var noteLine = document.createElement('p');
      noteLine.className = 'proposal-thread-meta';
      noteLine.textContent = core.proposalDisplayNote(proposal) || 'No visitor note.';
      card.appendChild(noteLine);
      var meta = document.createElement('p');
      meta.className = 'proposal-thread-meta';
      meta.textContent = proposal.status + ' · revision ' + proposal.revision + ' · submitted ' + String(proposal.submittedAt || '');
      card.appendChild(meta);
      proposalQueueList.appendChild(card);
    });
  }

  var proposalQueueWindow = { status: 'pending', shown: 0 };
  var proposalQueueGeneration = 0;
  // Keep only bounded, revision-only acknowledgements; never retain masked note
  // text. These protect still-visible queue cards and delayed queue snapshots.
  var confirmedHeadRedactions = new Map();

  function scrubVisibleProposalCard(proposalId, expectedRevision, confirmedRevision) {
    if (!proposalQueueList) return;
    Array.prototype.forEach.call(proposalQueueList.querySelectorAll('.proposal-thread-card'), function (card) {
      if (card.getAttribute('data-proposal-id') !== String(proposalId) ||
        Number(card.getAttribute('data-revision')) > Number(expectedRevision)) return;
      var noteLine = card.querySelector('.proposal-thread-meta');
      if (noteLine) noteLine.textContent = 'Note redacted.';
      card.setAttribute('data-revision', String(confirmedRevision));
    });
  }

  function reconcileConfirmedHead(proposal) {
    var confirmedRevision = confirmedHeadRedactions.get(proposal.proposalId);
    if (confirmedRevision == null) return proposal;
    if (Number(proposal.revision) > confirmedRevision) {
      confirmedHeadRedactions.delete(proposal.proposalId);
      return proposal;
    }
    return Object.assign({}, proposal, { revision: confirmedRevision, note: '', noteRedacted: true });
  }

  function loadProposalQueue() {
    var status = proposalQueueFilter && proposalQueueFilter.value ? proposalQueueFilter.value : 'pending';
    var generation = ++proposalQueueGeneration;
    function ownsQueue() { return generation === proposalQueueGeneration; }
    return fetchJSON(core.proposalQueuePath(status), null, ownsQueue).then(function (queue) {
      if (!ownsQueue()) return;
      proposalQueueWindow.status = status;
      proposalQueueWindow.shown = (queue.proposals || []).length;
      proposalQueueStatus.textContent = core.proposalQueueSummary(queue);
      approvedBoundaries = queue.approved || [];
      queue.proposals = (queue.proposals || []).map(reconcileConfirmedHead);
      renderProposalRows(queue);
      if (proposalQueueMoreBtn) {
        proposalQueueMoreBtn.hidden = !core.proposalQueueHasMore(queue);
      }
      refreshParentOptions(proposalReviseParent.value);
      return queue;
    }).catch(function (error) {
      if (!ownsQueue() || error.message === 'not logged in') return;
      proposalQueueStatus.textContent = 'Proposal queue unavailable: ' + (error.message || String(error));
    });
  }

  function refreshParentOptions(selected) {
    while (proposalReviseParent.firstChild) proposalReviseParent.removeChild(proposalReviseParent.firstChild);
    var none = document.createElement('option');
    none.value = '';
    none.textContent = 'No parent';
    proposalReviseParent.appendChild(none);
    var available = !selected;
    approvedBoundaries.forEach(function (region) {
      if (proposalReviseName.value && region.name === proposalReviseName.value) return;
      var option = document.createElement('option');
      option.value = region.name;
      option.textContent = region.name;
      proposalReviseParent.appendChild(option);
      if (option.value === selected) available = true;
    });
    if (!available) {
      var unavailable = document.createElement('option');
      unavailable.value = selected;
      unavailable.textContent = selected + ' (unavailable)';
      unavailable.disabled = true;
      proposalReviseParent.appendChild(unavailable);
    }
    proposalReviseParent.value = selected;
  }

  function canRedactProposalEvent(review) {
    return review && review === proposalReview && !review.writing && !review.historyRequest && review.event &&
      review.event.proposalId === review.proposal.proposalId && !review.event.redacted;
  }

  function renderProposalHistory(review, events, selectedEventId) {
    while (proposalHistoryList.firstChild) proposalHistoryList.removeChild(proposalHistoryList.firstChild);
    review.event = null;
    var selectPrevious;
    events.forEach(function (event) {
      if (!event || event.proposalId !== review.proposal.proposalId || !Number.isSafeInteger(event.eventId) || event.eventId <= 0) return;
      var item = document.createElement('li');
      var select = document.createElement('button');
      select.type = 'button';
      select.setAttribute('aria-pressed', 'false');
      function selectEvent() {
        if (review !== proposalReview || review.historyRequest || item.parentNode !== proposalHistoryList) return;
        var previous = proposalHistoryList.querySelector('.is-selected');
        if (previous) {
          previous.classList.remove('is-selected');
          previous.firstChild.setAttribute('aria-pressed', 'false');
        }
        item.classList.add('is-selected');
        select.setAttribute('aria-pressed', 'true');
        review.event = event;
        proposalEventRedactBtn.disabled = !canRedactProposalEvent(review);
        renderProposalHistoryGeometry(event);
      }
      item.addEventListener('click', selectEvent);
      if (event.eventId === selectedEventId) selectPrevious = selectEvent;
      var view = core.proposalEventView(event);
      var kind = document.createElement('span');
      kind.className = 'proposal-history-kind';
      kind.textContent = view[0] + ' · r' + event.revision;
      select.appendChild(kind);
      var actor = document.createElement('span');
      actor.className = 'proposal-history-actor';
      actor.textContent = (event.actorType === 'admin' ? view[1] : 'visitor') + ' · ' + String(event.snapshotName || '');
      select.appendChild(actor);
      var note = document.createElement('span');
      note.className = 'proposal-history-note';
      note.textContent = view[2];
      select.appendChild(note);
      item.appendChild(select);
      proposalHistoryList.appendChild(item);
    });
    if (selectPrevious) selectPrevious();
    else {
      proposalEventRedactBtn.disabled = true;
      renderProposalHistoryGeometry(null);
    }
  }

  function updateProposalHistoryControls(review) {
    var page = review.page;
    proposalHistoryBackBtn.hidden = !page || page.offset === 0;
    proposalHistoryMoreBtn.hidden = !page || !page.hasMore;
    proposalHistoryRetryBtn.hidden = review.retryOffset == null;
    [proposalHistoryBackBtn, proposalHistoryMoreBtn, proposalHistoryRetryBtn].forEach(function (button) {
      button.disabled = !!review.historyRequest;
    });
    proposalEventRedactBtn.disabled = !canRedactProposalEvent(review);
  }

  function loadProposalHistory(review, offset, selectedEventId) {
    var request = { offset: offset };
    var proposalId = review.proposal.proposalId;
    function ownsHistory() { return review === proposalReview && review.historyRequest === request; }
    review.historyRequest = request;
    review.retryOffset = null;
    proposalHistoryStatus.textContent = 'Loading thread history…';
    updateProposalHistoryControls(review);
    return fetchJSON(core.proposalHistoryPath(proposalId, offset, review.page && review.page.limit), null, ownsHistory).then(function (page) {
      if (!ownsHistory()) return;
      if (page.proposalId !== proposalId || page.offset !== offset || !Array.isArray(page.events)) {
        throw new Error('Unexpected history page.');
      }
      var events = page.events;
      review.page = { offset: offset, limit: page.limit, end: offset + events.length, hasMore: page.hasMore };
      review.historyRequest = null;
      renderProposalHistory(review, events, selectedEventId);
      proposalHistoryList.scrollTop = 0;
      proposalHistoryStatus.textContent = events.length
        ? 'Events ' + (offset + 1) + '–' + review.page.end + ' of ' + page.total + ' (oldest first).'
        : 'No events in this history window.';
      updateProposalHistoryControls(review);
    }).catch(function (error) {
      if (!ownsHistory()) return;
      review.historyRequest = null;
      review.retryOffset = offset;
      proposalHistoryStatus.textContent = 'History unavailable: ' + (error.message || String(error));
      updateProposalHistoryControls(review);
    });
  }

  function setProposalControlsEnabled(enabled) {
    proposalFields.concat([proposalCommentInput, proposalRedactReason]).forEach(function (control) {
      control.disabled = !enabled;
    });
    setProposalWriteEnabled(enabled);
  }

  function setProposalWriteEnabled(enabled) {
    [proposalApproveBtn, proposalRejectBtn, proposalReopenBtn, proposalReviseBtn, proposalRedactNoteBtn, proposalCommentBtn].forEach(function (control) {
      control.disabled = !enabled;
    });
    proposalEventRedactBtn.disabled = !enabled || !canRedactProposalEvent(proposalReview);
  }

  function selectProposalThread(proposal) {
    proposal = reconcileConfirmedHead(proposal);
    // Object identity retires the previous view, even when reopening the same thread.
    var review = { proposal: proposal, page: null, historyRequest: null, retryOffset: null, event: null, writing: false };
    proposalReview = review;
    setProposalDecisionStatus('');
    proposalGeometryStatus.textContent = '';
    proposalRedactReason.value = '';
    proposalRejectReason.value = '';
    proposalCommentInput.value = '';
    renderProposalHistory(review, []);
    renderSelectedProposal(review, proposal);
    setProposalControlsEnabled(true);
    return loadProposalHistory(review, 0);
  }

  function renderSelectedProposal(review, proposal, previousFields) {
    var values = [proposal.proposalName, proposal.parentName || '', core.proposalDisplayNote(proposal), String(proposal.geometryJson || '')];
    var baseline = previousFields || review.fields;
    proposalFields.forEach(function (field, index) {
      var value = !baseline || field.value === baseline[index] ? values[index] : field.value;
      if (field === proposalReviseParent) refreshParentOptions(value);
      else field.value = value;
    });
    review.fields = values;
    review.proposal = proposal;
    proposalSelectedStatus.textContent = 'Reviewing ' + proposal.proposalName + ' at revision ' + proposal.revision + ' (' + proposal.status + ').';
    renderProposalGeometry(proposal, review.event);
  }

  function addComparisonBoundary(layer) {
    var bounds = layer.getBounds();
    if (!bounds.isValid()) return;
    proposalComparisonBounds = proposalComparisonBounds ? proposalComparisonBounds.extend(bounds) : bounds;
  }

  function renderProposalGeometry(proposal, event) {
    if (!proposalLayer) proposalLayer = L.layerGroup().addTo(map);
    proposalLayer.clearLayers();
    proposalComparisonBounds = null;
    approvedBoundaries.forEach(function (region) {
      if (!region.geometryJson) return;
      try {
        addComparisonBoundary(L.geoJSON(core.parseEditableGeoJSON(region.geometryJson), {
          style: { color: leafletColor('--accent', 'currentColor'), weight: 1, fillOpacity: 0.05, interactive: false },
        }).addTo(proposalLayer));
      } catch (_) { /* a malformed approved boundary never blocks queue review */ }
    });
    if (!proposal.geometryJson) {
      proposalSelectedStatus.textContent += ' No stored boundary for this thread.';
    } else {
      try {
        var proposalGeometry = core.parseEditableGeoJSON(proposal.geometryJson);
        addComparisonBoundary(L.geoJSON(proposalGeometry, {
          style: { color: leafletColor('--region-scope-proposal-color', leafletColor('--warning', 'currentColor')), weight: 3, fillOpacity: 0.18, interactive: false },
        }).addTo(proposalLayer));
      } catch (_) {
        proposalSelectedStatus.textContent += ' Stored boundary could not be drawn.';
      }
    }
    renderProposalHistoryGeometry(event);
  }

  function renderProposalHistoryGeometry(event) {
    if (proposalHistoryLayer) proposalHistoryLayer.clearLayers();
    var bounds = proposalComparisonBounds;
    if (!event) {
      proposalHistoryGeometryStatus.textContent = 'Select a history event to compare its boundary.';
    } else if (!event.snapshotGeometryJson) {
      proposalHistoryGeometryStatus.textContent = 'No stored boundary for this event.';
    } else {
      try {
        var geometry = core.parseEditableGeoJSON(event.snapshotGeometryJson);
        if (!proposalHistoryLayer) proposalHistoryLayer = L.layerGroup().addTo(map);
        var historical = L.geoJSON(geometry, {
          style: { color: leafletColor('--text', 'currentColor'), dashArray: '7 5', weight: 3, fill: false, interactive: false },
        }).addTo(proposalHistoryLayer).getBounds();
        if (!historical.isValid()) throw new Error('Empty historical boundary.');
        if (bounds) historical.extend(bounds);
        bounds = historical;
        proposalHistoryGeometryStatus.textContent = 'Historical boundary for revision ' + event.revision + ' (dashed).';
      } catch (_) {
        if (proposalHistoryLayer) proposalHistoryLayer.clearLayers();
        proposalHistoryGeometryStatus.textContent = 'Historical boundary could not be drawn.';
      }
    }
    if (bounds) map.fitBounds(bounds, { padding: [20, 20] });
  }

  function setProposalDecisionStatus(message) {
    proposalDecisionStatus.textContent = message;
  }

  function refreshProposalAfterWrite(review, action, body, result, submittedFields, redactedEvent) {
    // The history endpoint returns events, not a head. The queue may no longer
    // contain this thread (e.g. approval out of Pending), so apply the confirmed
    // result and acknowledged fields even if the fresh queue omits it.
    var head = result.proposalId === body.proposalId ? Object.assign({}, review.proposal, result) : null;
    var masksHead = action === 'redact';
    if (head && action === 'revise') {
      head.note = body.note;
      head.noteRedacted = false;
      head.geometryJson = body.geometry ? JSON.stringify(body.geometry) : '';
    }
    // This endpoint acknowledges only the event. Masking the current submitted
    // or revised candidate also masks its live note and advances its revision.
    if (redactedEvent && result.redacted && result.eventId === redactedEvent.eventId &&
      (redactedEvent.kind === 'submitted' || redactedEvent.kind === 'revision') &&
      redactedEvent.revision === body.expectedRevision && !review.proposal.noteRedacted) {
      if (!head) head = Object.assign({}, review.proposal, { revision: body.expectedRevision + 1 });
      masksHead = true;
    }
    if (head && masksHead) {
      head.note = '';
      head.noteRedacted = true;
      proposalReviseNote.value = core.proposalDisplayNote(head);
    }
    if (head) renderSelectedProposal(review, head, submittedFields);
    var offset = review.historyRequest ? review.historyRequest.offset : (review.page ? review.page.offset : 0);
    var eventId = review.event && review.event.eventId;
    // Don't leave possibly masked text actionable or visible during a refresh.
    renderProposalHistory(review, []);
    return loadProposalHistory(review, offset, eventId);
  }

  function postModerationAction(action, payload) {
    var review = proposalReview;
    if (!review || review.writing || (action === 'redact-event' && !canRedactProposalEvent(review))) return;
    var body = Object.assign({}, payload, { proposalId: review.proposal.proposalId, expectedRevision: Number(review.proposal.revision) });
    var redactedEvent = action === 'redact-event' ? review.event : null;
    if (redactedEvent) body.eventId = redactedEvent.eventId;
    var submittedFields = action === 'revise' ? proposalFields.map(function (field) { return field.value; }) : null;
    var draft = action === 'comment' ? proposalCommentInput : (action === 'reject' ? proposalRejectReason : null);
    var submittedDraft = draft && draft.value;
    function ownsView() { return review === proposalReview; }
    review.writing = true;
    setProposalWriteEnabled(false);
    setProposalDecisionStatus('Saving moderation action…');
    fetchJSON(core.proposalActionPath(action), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    }, ownsView).then(function (result) {
      var history;
      if (action === 'redact' && result.proposalId === body.proposalId &&
        Number(result.revision) === body.expectedRevision + 1) {
        confirmedHeadRedactions.set(body.proposalId, Number(result.revision));
        scrubVisibleProposalCard(body.proposalId, body.expectedRevision, result.revision);
        if (confirmedHeadRedactions.size > 200) {
          confirmedHeadRedactions.delete(confirmedHeadRedactions.keys().next().value);
        }
      }
      if (action === 'redact-event' && result.redacted && result.eventId === body.eventId &&
        (redactedEvent.kind === 'submitted' || redactedEvent.kind === 'revision') &&
        redactedEvent.revision === body.expectedRevision && !review.proposal.noteRedacted) {
        scrubVisibleProposalCard(body.proposalId, body.expectedRevision, body.expectedRevision + 1);
      }
      if (ownsView()) {
        if (draft && draft.value === submittedDraft) draft.value = '';
        setProposalDecisionStatus(result.status ? core.proposalDecisionText(result) : (result.confirmation || 'Moderation saved.'));
        history = refreshProposalAfterWrite(review, action, body, result, submittedFields, redactedEvent);
      } else if (action === 'redact' && result.proposalId === body.proposalId &&
        Number(result.revision) === body.expectedRevision + 1) {
        // A head mask is confirmed against the exact submitted revision. It
        // can outlive the view object that initiated the write, just like an
        // event mask; never overwrite a newer head or another active write.
        var currentHeadReview = proposalReview;
        if (currentHeadReview && currentHeadReview.proposal.proposalId === body.proposalId) {
          var currentHeadProposal = currentHeadReview.proposal;
          var headIsNewer = Number(currentHeadProposal.revision) > Number(result.revision);
          if (!headIsNewer) {
            var maskedHead = Object.assign({}, currentHeadProposal, result, { note: '', noteRedacted: true });
            renderSelectedProposal(currentHeadReview, maskedHead);
          }
          if (!headIsNewer && !currentHeadReview.writing) {
            setProposalDecisionStatus(result.status ? core.proposalDecisionText(result) : 'Moderation saved.');
          }
          var headOffset = currentHeadReview.historyRequest ? currentHeadReview.historyRequest.offset :
            (currentHeadReview.page ? currentHeadReview.page.offset : 0);
          renderProposalHistory(currentHeadReview, []);
          history = loadProposalHistory(currentHeadReview, headOffset);
        }
      } else if (action === 'redact-event' && result.redacted && result.eventId === body.eventId) {
        // A successful mask belongs to the proposal, not only the view object
        // that started the POST. Reopening the same thread creates a new review
        // object; supersede its older history read at the same offset.
        var current = proposalReview;
        if (current && current.proposal.proposalId === body.proposalId &&
          !current.writing) {
          var currentHead = Object.assign({}, current.proposal);
          var newerHead = Number(currentHead.revision) > body.expectedRevision;
          if (!newerHead && (redactedEvent.kind === 'submitted' || redactedEvent.kind === 'revision') &&
            redactedEvent.revision === body.expectedRevision && Number(currentHead.revision) === body.expectedRevision &&
            !currentHead.noteRedacted) {
            currentHead.note = '';
            currentHead.noteRedacted = true;
            currentHead.revision = body.expectedRevision + 1;
            renderSelectedProposal(current, currentHead);
          }
          current.event = null;
          if (!newerHead) setProposalDecisionStatus(result.confirmation || 'Moderation saved.');
          var offset = current.historyRequest ? current.historyRequest.offset : (current.page ? current.page.offset : 0);
          renderProposalHistory(current, []);
          history = loadProposalHistory(current, offset);
        }
      }
      var queue = loadProposalQueue().then(function (page) {
        if (!page) return;
        var fresh = (page.proposals || []).find(function (proposal) {
          return proposal.proposalId === body.proposalId;
        });
        var selected = proposalReview;
        if (!fresh || !selected || selected.proposal.proposalId !== body.proposalId ||
          Number(fresh.revision) < Number(selected.proposal.revision)) return;
        renderSelectedProposal(selected, reconcileConfirmedHead(fresh));
      });
      return Promise.all([history, queue]);
    }, function (error) {
      if (ownsView()) setProposalDecisionStatus('Moderation failed: ' + (error.message || String(error)));
    }).finally(function () {
      review.writing = false;
      if (ownsView()) setProposalWriteEnabled(true);
    });
  }

  function loadRegions() {
    return fetchJSON('/api/admin/hash-regions').then(function (body) {
      cancelDrawing();
      var structured = Array.isArray(body.hashRegionDefinitions) ? body.hashRegionDefinitions : [];
      definitions = structured.length ? structured.map(function (definition) {
        return {
          name: normalize(definition.name),
          parentName: normalize(definition.parentName),
          description: definition.description || '',
          color: core.normalizeColor(definition.color),
          geometry: cloneGeometry(definition.geometry),
        };
      }) : (body.hashRegions || []).map(function (name) {
        return { name: normalize(name), parentName: '', description: '', color: '', geometry: null };
      });
      // PRO-1427 finding 9: the save token from this load. Every structured
      // save echoes it back, so a publish that landed while this page sat
      // open (a proposal approval) turns our stale save into a reloadable
      // conflict instead of silently erasing the approved region.
      saveRevision = typeof body.saveRevision === 'number' ? body.saveRevision : null;
      regionsLoaded = true;
      renderRows();
      updatePayloadStatus();
    });
  }

  function validateAndCollect() {
    definitions.forEach(function (definition) {
      definition.name = normalize(definition.name);
      definition.parentName = normalize(definition.parentName);
      definition.description = String(definition.description || '').trim();
      definition.color = core.normalizeColor(definition.color);
    });
    core.validateHierarchy(definitions);
    return definitions.map(function (definition) {
      return {
        name: definition.name,
        parentName: definition.parentName || '',
        description: definition.description,
        color: definition.color,
        geometry: definition.geometry || null,
      };
    });
  }

  if (isEditorPage) {
  exportRegionsBtn.addEventListener('click', function () {
    var link = document.createElement('a');
    link.href = '/api/admin/hash-regions/export';
    link.download = 'corescope-hash-regions-v1.json';
    document.body.appendChild(link);
    link.click();
    link.remove();
    backupStatus.textContent = 'Region backup download requested.';
  });

  chooseBackupBtn.addEventListener('click', function () { backupFileInput.click(); });

  backupFileInput.addEventListener('change', function () {
    var file = backupFileInput.files && backupFileInput.files[0];
    var selectionGeneration = ++backupValidationGeneration;
    backupText = '';
    backupPreview = null;
    backupPreviewText = '';
    backupPreviewMode = '';
    refreshBackupImportButton();
    if (!file) return;
    if (file.size > core.MAX_PAYLOAD_BYTES) {
      backupStatus.textContent = 'Backup rejected: file exceeds the 1 MiB limit.';
      return;
    }
    backupStatus.textContent = 'Reading ' + file.name + '…';
    readBackupFile(file).then(function (text) {
      if (selectionGeneration !== backupValidationGeneration) return;
      backupText = text;
      return validateBackupForImport();
    }).catch(function (error) {
      if (selectionGeneration !== backupValidationGeneration) return;
      backupStatus.textContent = 'Backup rejected: ' + (error.message || String(error));
      refreshBackupImportButton();
    });
  });

  backupModeSelect.addEventListener('change', function () {
    replaceConfirmInput.checked = false;
    validateBackupForImport();
  });
  replaceConfirmInput.addEventListener('change', refreshBackupImportButton);

  importRegionsBtn.addEventListener('click', function () {
    var mode = backupMode();
    if (!backupText || !backupPreview || !backupPreview.revision || backupPreviewText !== backupText || backupPreviewMode !== mode) return;
    if (mode === 'replace' && !replaceConfirmInput.checked) return;
    var importedText = backupText;
    var expectedRevision = backupPreview.revision;
    importRegionsBtn.disabled = true;
    backupStatus.textContent = 'Importing validated ' + mode + ' backup…';
    var query = '?mode=' + encodeURIComponent(mode) + '&expectedRevision=' + encodeURIComponent(expectedRevision) +
      (mode === 'replace' ? '&confirm=true' : '');
    fetchJSON('/api/admin/hash-regions/import' + query, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: importedText,
    }).then(function (result) {
      backupStatus.textContent = 'Import complete: ' + core.backupImportSummary(result).replace(/^Valid /, '');
      try { localStorage.setItem('corescope-hash-regions-version', String(Date.now())); } catch (_) {}
      ++backupValidationGeneration;
      backupText = '';
      backupPreview = null;
      backupPreviewText = '';
      backupPreviewMode = '';
      backupFileInput.value = '';
      replaceConfirmInput.checked = false;
      refreshBackupImportButton();
      return loadRegions();
    }).catch(function (error) {
      ++backupValidationGeneration;
      backupPreview = null;
      backupPreviewText = '';
      backupPreviewMode = '';
      backupStatus.textContent = 'Import failed without applying changes: ' + (error.message || String(error)) + ' Validate the backup again before retrying.';
      refreshBackupImportButton();
    });
  });

  document.getElementById('add-region-btn').addEventListener('click', function () {
    definitions.push({ name: '#', parentName: '', description: '', color: '', geometry: null });
    renderRows();
    rows[rows.length - 1].name.focus();
    updatePayloadStatus();
  });

  document.getElementById('draw-polygon-btn').addEventListener('click', function () {
    clearError();
    if (activeIndex < 0) { showError(new Error('Choose a region before drawing.')); return; }
    cancelDrawing();
    drawingOwner = definitions[activeIndex];
    drawing = true; drawingPoints = polygonOuterCoordinates(drawingOwner.geometry);
    renderDrawingVertices();
    document.getElementById('boundary-active-status').textContent = 'Drawing boundary: click the map to add vertices, or drag existing vertices.';
  });

  document.getElementById('finish-polygon-btn').addEventListener('click', function () {
    if (isCurrentDrawing() && drawingPoints.length >= 3) applyPolygonPoints(drawingPoints);
  });

  document.getElementById('clear-geometry-btn').addEventListener('click', function () {
    try { setGeometry(null, false); } catch (error) { showError(error); }
  });

  document.getElementById('apply-coordinates-btn').addEventListener('click', function () {
    clearError();
    try { applyPolygonPoints(parseCoordinateLines(coordinateInput.value)); } catch (error) { showError(error); }
  });

  document.getElementById('import-geojson-btn').addEventListener('click', function () {
    clearError();
    try {
      setGeometry(RegionScopeHelpers.parseGeoJSONGeometry(document.getElementById('geojson-import').value), true);
    } catch (error) { showError(error); }
  });

  applyCountiesBtn.addEventListener('click', function () {
    clearError();
    try {
      var selectedFeatures = Array.prototype.map.call(countySelect.selectedOptions, function (option) {
        return countyByGeoID.get(option.value);
      });
      if (!selectedFeatures.length) throw new Error('Select at least one county.');
      setGeometry(RegionScopeHelpers.countiesToMultiPolygon(selectedFeatures), true);
    } catch (error) { showError(error); }
  });

  saveBtn.addEventListener('click', function () {
    clearError();
    var payload;
    try {
      payload = validateAndCollect();
      var status = core.payloadByteStatus({ hashRegionDefinitions: payload });
      if (status.overLimit) throw new Error('Region definitions exceed the 1 MiB request limit. Simplify boundaries before saving.');
    } catch (error) { showError(error); return; }
    saveBtn.disabled = true;
    saveStatus.textContent = 'Saving…';
    fetchJSON('/api/admin/hash-regions', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ hashRegionDefinitions: payload, saveRevision: saveRevision }),
    }).then(function (body) {
      if (body && typeof body.saveRevision === 'number') saveRevision = body.saveRevision;
      saveStatus.textContent = 'Saved. Changes take effect within about 15 seconds.';
      try { localStorage.setItem('corescope-hash-regions-version', String(Date.now())); } catch (_) {}
      return loadRegions();
    }).catch(function (error) {
      showError(error);
      if (String((error && error.message) || '').indexOf('changed since this list was loaded') !== -1) {
        saveStatus.textContent = 'Someone else changed regions — reload to see the latest, then re-apply your edit.';
      } else {
        saveStatus.textContent = '';
      }
  }).then(function () { updatePayloadStatus(); });
  });
  }

  if (isProposalPage) {
  proposalApproveBtn.addEventListener('click', function () { postModerationAction('approve', {}); });
  // PRO-1427 finding 6: decided threads stay reachable. The filter switches
  // the bounded queue window between pending and decided classes; the more
  // button pages through whatever window the filter answers with.
  if (proposalQueueFilter) {
    proposalQueueFilter.addEventListener('change', function () { loadProposalQueue(); });
  }
  if (proposalQueueMoreBtn) {
    proposalQueueMoreBtn.addEventListener('click', function () {
      var nextOffset = proposalQueueWindow.shown;
      var generation = proposalQueueGeneration;
      var status = proposalQueueWindow.status;
      if (status !== proposalQueueFilter.value) return;
      function ownsQueuePage() { return generation === proposalQueueGeneration && nextOffset === proposalQueueWindow.shown; }
      fetchJSON(core.proposalQueuePath(status, nextOffset), null, ownsQueuePage).then(function (next) {
        if (!ownsQueuePage()) return;
        (next.proposals || []).forEach(function (thread) {
          thread = reconcileConfirmedHead(thread);
          var card = document.createElement('article');
          card.className = 'proposal-thread-card' + (thread.status === 'pending' ? '' : ' is-decided');
          var head = document.createElement('div');
          head.className = 'proposal-thread-head';
          var title = document.createElement('strong');
          title.textContent = thread.proposalName + (thread.parentName ? ' → ' + thread.parentName : '');
          head.appendChild(title);
          var select = document.createElement('button');
          select.type = 'button';
          select.className = 'btn-secondary';
          select.textContent = 'Review';
          select.addEventListener('click', function () { selectProposalThread(thread); });
          head.appendChild(select);
          card.appendChild(head);
          proposalQueueList.appendChild(card);
        });
        proposalQueueWindow.shown += (next.proposals || []).length;
        proposalQueueMoreBtn.hidden = !core.proposalQueueHasMore(next);
      }).catch(function (error) {
        if (!ownsQueuePage() || error.message === 'not logged in') return;
        proposalQueueStatus.textContent = 'Proposal queue continuation failed: ' + (error.message || String(error));
      });
    });
  }
  proposalHistoryMoreBtn.addEventListener('click', function () {
    var review = proposalReview;
    if (review && !review.historyRequest && review.page && review.page.hasMore) loadProposalHistory(review, review.page.end);
  });
  proposalHistoryBackBtn.addEventListener('click', function () {
    var review = proposalReview;
    if (review && !review.historyRequest && review.page && review.page.offset > 0) {
      loadProposalHistory(review, Math.max(0, review.page.offset - review.page.limit));
    }
  });
  proposalHistoryRetryBtn.addEventListener('click', function () {
    var review = proposalReview;
    if (review && !review.historyRequest && review.retryOffset != null) loadProposalHistory(review, review.retryOffset);
  });
  proposalReopenBtn.addEventListener('click', function () { postModerationAction('reopen', {}); });
  proposalRejectBtn.addEventListener('click', function () {
    var reason = String(proposalRejectReason.value || '').trim();
    if (!reason) {
      setProposalDecisionStatus('Rejection requires an administrator-written reason.');
      return;
    }
    postModerationAction('reject', { reason: reason });
  });
  proposalReviseBtn.addEventListener('click', function () {
    if (!proposalReview || proposalReview.writing) return;
    var text = String(proposalReviseGeometry.value || '').trim();
    var geometry;
    try {
      geometry = text ? core.parseEditableGeoJSON(text) : null;
      proposalGeometryStatus.textContent = '';
    } catch (error) {
      proposalGeometryStatus.textContent = 'Geometry correction refused: ' + (error.message || String(error));
      return;
    }
    postModerationAction('revise', {
      name: core.normalize(proposalReviseName.value),
      parentName: proposalReviseParent.value || '',
      note: String(proposalReviseNote.value || '').trim(),
      geometry: geometry,
    });
  });
  proposalRedactNoteBtn.addEventListener('click', function () {
    var reason = String(proposalRedactReason.value || '').trim();
    if (!reason) {
      setProposalDecisionStatus('Redaction requires an administrator-written reason.');
      return;
    }
    postModerationAction('redact', { reason: reason });
  });
  proposalEventRedactBtn.addEventListener('click', function () {
    if (!proposalReview || !canRedactProposalEvent(proposalReview)) return;
    var reason = String(proposalRedactReason.value || '').trim();
    if (!reason) {
      setProposalDecisionStatus('Redaction requires an administrator-written reason.');
      return;
    }
    // /redact-event is the registered route (routes.go); the old
    // /event-redact path did not exist server-side.
    postModerationAction('redact-event', { reason: reason });
  });
  proposalCommentForm.addEventListener('submit', function (event) {
    event.preventDefault();
    var comment = String(proposalCommentInput.value || '').trim();
    if (!comment) {
      setProposalDecisionStatus('A comment needs text before it is added.');
      return;
    }
    postModerationAction('comment', { comment: comment });
  });
  }

  if (isEditorPage) loadCounties();
  var startupLoads = [fetchJSON('/api/admin/me')];
  if (isEditorPage) startupLoads.push(loadRegions());
  if (isEditorPage || isProposalPage) startupLoads.push(loadMapConfig());
  Promise.all(startupLoads).then(function (results) {
    window.renderAccountMenu(results[0]);
  }).then(function () {
    document.body.classList.add('authed');
    return isProposalPage ? loadProposalQueue() : null;
  }).catch(function (error) {
    if (error.message !== 'not logged in') {
      console.error('[admin-hash-regions]', error);
      showError(error);
      document.body.classList.add('authed');
    }
  });
})();
