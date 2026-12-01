/* Dedicated "Propose a Hash Region" page (route #/tools/propose-hash-region). */
(function () {
  'use strict';

  var map = null;
  var boundaryLayer = null;
  var proposalCandidateLayer = null;
  var definitions = [];
  var loadGeneration = 0;
  var definitionsCache = null;
  var definitionsCacheVersion = '';
  var definitionsPromise = null;
  var definitionsPromiseVersion = '';
  var proposalUploadText = '';
  var proposalFormSessionKey = '';
  var proposalFormSessionKeyCandidate = '';
  var reviewedProposalSnapshot = '';
  var proposalLatestRequestId = 0;
  var proposalLiveSubmissionSnapshot = '';
  var proposalUploadReadSeq = 0;
  var themeColorHandler = null;
  var submissionFailurePrefix = 'Submission failed: ';

  // County picker state
  var countyFeatures = [];
  var countyByGeoID = new Map();
  var countyStates = [];
  var countySelection = [];
  var countyStatesFilter = [];
  var countyModeOn = false;
  var countyData = { loaded: false, loadingPromise: null, failed: false };
  var countyGeometryCache = '';
  var countyGeometryCacheKey = '';
  var countyRowNodes = new Map();
  var countyPickerVisible = false;
  var countyRowLimit = 400;

  function element(id) { return document.getElementById(id); }

  function trim(s) { return String(s == null ? '' : s).trim(); }

  function definitionsVersion() {
    try { return localStorage.getItem('corescope-hash-regions-version') || ''; } catch (_) { return ''; }
  }

  function color(token, fallback) {
    var value = getComputedStyle(document.documentElement).getPropertyValue(token).trim();
    return value || fallback;
  }

  function initMap() {
    map = L.map('propose-map', { preferCanvas: true }).setView([35.85, -86.4], 7);
    if (typeof window._applyTilesToNodeMap === 'function') {
      window._applyTilesToNodeMap(map);
    } else {
      console.warn('[propose-hash-region] _applyTilesToNodeMap unavailable — using OSM fallback');
      L.tileLayer('https://tile.openstreetmap.org/{z}/{x}/{y}.png', {
        attribution: '\u00a9 OpenStreetMap contributors', maxZoom: 19,
      }).addTo(map);
    }
    boundaryLayer = L.layerGroup().addTo(map);
    proposalCandidateLayer = L.layerGroup().addTo(map);
    showBoundaries();
  }

  function showBoundaries() {
    if (!boundaryLayer) return;
    boundaryLayer.clearLayers();
    definitions.forEach(function (definition) {
      if (!definition.geometry) return;
      var token = colorByName.get(definition.name) || color('--accent', 'currentColor');
      var probe = document.createElement('span');
      probe.style.color = token;
      probe.style.position = 'absolute';
      probe.style.visibility = 'hidden';
      document.body.appendChild(probe);
      var renderedColor = getComputedStyle(probe).color;
      probe.remove();
      L.geoJSON(definition.geometry, {
        style: function () {
          return {
            color: renderedColor,
            weight: 1,
            fillOpacity: 0.04,
          };
        },
        interactive: false,
      }).addTo(boundaryLayer);
    });
  }

  var colorByName = new Map();

  function rebuildColorTable() {
    colorByName.clear();
    definitions.forEach(function (definition) {
      var token = color('--accent', 'currentColor');
      colorByName.set(definition.name, token);
    });
  }

  function renderLoadedDefinitions(body, generation) {
    if (generation !== loadGeneration) return;
    definitions = Array.isArray(body) ? body : [];
    definitions.sort(function (a, b) { return a.name.localeCompare(b.name); });
    rebuildColorTable();
    updateProposalParentSelector();
    showBoundaries();
  }

  function loadDefinitions(generation) {
    var status = element('propose-status');
    var version = definitionsVersion();
    if (definitionsCache && definitionsCacheVersion === version) {
      renderLoadedDefinitions(definitionsCache, generation);
      return Promise.resolve();
    }
    if (status) status.textContent = 'Loading saved region definitions\u2026';
    if (!definitionsPromise || definitionsPromiseVersion !== version) {
      definitionsPromiseVersion = version;
      definitionsPromise = fetch('/api/config/hash-region-definitions').then(function (response) {
        if (!response.ok) throw new Error('request failed (' + response.status + ')');
        return response.json();
      }).then(function (body) {
        var loaded = Array.isArray(body) ? body : [];
        if (definitionsVersion() === version) {
          definitionsCache = loaded;
          definitionsCacheVersion = version;
        }
        return loaded;
      }).finally(function () {
        if (definitionsPromiseVersion === version) definitionsPromise = null;
      });
    }
    return definitionsPromise.then(function (body) {
      if (generation !== loadGeneration) return;
      renderLoadedDefinitions(body, generation);
    }).catch(function (error) {
      if (generation !== loadGeneration) return;
      if (status) status.textContent = 'Could not load region definitions: ' + error.message;
    });
  }

  // Alternate input sources — paste wins while non-empty, then the county
  // selection, then the uploaded file. Sources never merge.
  function proposalInputText() {
    var pasted = String(element('propose-paste').value || '').trim();
    if (pasted) return pasted;
    if (countyModeOn && countySelection.length) return countyGeometryText();
    return String(proposalUploadText || '').trim();
  }

  function countySelectionKey() { return countySelection.join(','); }

  function invalidateCountyGeometry() {
    countyGeometryCache = '';
    countyGeometryCacheKey = '';
  }

  function countyGeometryText() {
    var key = countySelectionKey();
    if (key !== countyGeometryCacheKey) {
      var features = countySelection
        .map(function (geoid) { return countyByGeoID.get(geoid); })
        .filter(function (feature) { return feature != null; });
      countyGeometryCacheKey = key;
      countyGeometryCache = features.length
        ? JSON.stringify(RegionScopeHelpers.countiesToMultiPolygon(features))
        : '';
    }
    return countyGeometryCache;
  }

  function ensureCountiesLoaded() {
    if (countyData.loaded) return Promise.resolve(true);
    if (countyData.loadingPromise) return countyData.loadingPromise;
    var generation = loadGeneration;
    countyData.loadingPromise = fetch('/geo/us-counties.geojson').then(function (response) {
      if (!response.ok) throw new Error('county data request failed (' + response.status + ')');
      return response.json();
    }).then(function (collection) {
      if (generation !== loadGeneration) return false;
      countyFeatures = Array.isArray(collection && collection.features) ? collection.features : [];
      countyByGeoID.clear();
      countyFeatures.forEach(function (feature) {
        var geoid = feature && feature.properties ? String(feature.properties.GEOID || '') : '';
        if (geoid) countyByGeoID.set(geoid, feature);
      });
      countyStates = RegionScopeHelpers.statesFromCounties(countyFeatures);
      countyData.loaded = true;
      countyData.failed = false;
      return true;
    }).catch(function (error) {
      if (generation !== loadGeneration) return false;
      countyData.loadingPromise = null;
      countyData.failed = true;
      countyFeatures = [];
      countyByGeoID.clear();
      countyStates = [];
      console.warn('[propose-hash-region] county data failed:', error);
      return false;
    });
    return countyData.loadingPromise;
  }

  function updateCountySelectionStatus() {
    var status = element('propose-county-selection');
    if (!status) return;
    if (!countySelection.length) {
      status.textContent = countyPickerVisible
        ? 'No counties selected yet. Pick counties from the list; selections are kept even when the state filter changes.'
        : '';
      return;
    }
    var LABEL_MAX = 8;
    var names = countySelection.map(function (geoid) {
      var feature = countyByGeoID.get(geoid);
      var props = feature && feature.properties ? feature.properties : null;
      if (!props) return geoid;
      return String(props.STUSPS) + ' \u2014 ' + String(props.NAMELSAD || props.NAME);
    });
    var shown = names.slice(0, LABEL_MAX).join('; ');
    var extra = names.length > LABEL_MAX ? ' \u00b7 +' + (names.length - LABEL_MAX) + ' more' : '';
    status.textContent = 'Selected ' + countySelection.length +
      (countySelection.length === 1 ? ' county' : ' counties') + ': ' + shown + extra;
  }

  function refreshCountyRows() {
    var list = element('propose-county-list');
    if (!list) return;
    var visible = RegionScopeHelpers.countyFeaturesForStates(countyFeatures, countyStatesFilter);
    var truncated = visible.length > countyRowLimit;
    var shown = truncated ? visible.slice(0, countyRowLimit) : visible;
    var wanted = new Set();
    shown.forEach(function (feature) {
      wanted.add(String(feature.properties.GEOID));
    });
    Array.from(countyRowNodes.keys()).forEach(function (geoid) {
      if (!wanted.has(geoid)) {
        list.removeChild(countyRowNodes.get(geoid));
        countyRowNodes.delete(geoid);
      }
    });
    var fragment = document.createDocumentFragment();
    shown.forEach(function (feature) {
      var geoid = String(feature.properties.GEOID);
      var row = countyRowNodes.get(geoid);
      if (!row) {
        row = buildCountyRow(feature);
        countyRowNodes.set(geoid, row);
      }
      fragment.appendChild(row);
    });
    list.replaceChildren(fragment);
    var help = element('propose-county-help');
    if (help) {
      var emptyText = '';
      if (truncated) {
        emptyText = 'Showing the first ' + countyRowLimit + ' of ' + visible.length +
          ' counties \u2014 narrow the state filter to see the rest (selections outside the list are cleared only by Clear county selection).';
      } else if (!shown.length) {
        emptyText = countyStatesFilter.length
          ? 'No counties match the current state filter.'
          : 'Pick at least one state button to list its counties.';
      }
      help.textContent = emptyText;
    }
  }

  function buildCountyRow(feature) {
    var props = feature.properties;
    var geoid = String(props.GEOID);
    var label = document.createElement('label');
    label.className = 'propose-county-row';
    var checkbox = document.createElement('input');
    checkbox.type = 'checkbox';
    checkbox.id = 'propose-county-' + geoid;
    checkbox.setAttribute('aria-label', String(props.STUSPS) + ' \u2014 ' +
      String(props.NAMELSAD || props.NAME) + ' county');
    checkbox.checked = countySelection.indexOf(geoid) >= 0;
    checkbox.addEventListener('change', function (event) {
      var changedGeoID = String(event.target.id).replace(/^propose-county-/, '');
      countySelection = RegionScopeHelpers.updateSelection(countySelection, changedGeoID, event.target.checked);
      invalidateCountyGeometry();
      invalidateReviewedProposal();
      label.classList.toggle('is-selected', event.target.checked);
      updateCountySelectionStatus();
    });
    var text = document.createElement('span');
    text.textContent = String(props.STUSPS) + ' \u2014 ' + String(props.NAMELSAD || props.NAME);
    label.appendChild(checkbox);
    label.appendChild(text);
    label.htmlFor = checkbox.id;
    if (checkbox.checked) label.classList.add('is-selected');
    return label;
  }

  function renderCountyStateButtons() {
    var container = element('propose-county-states');
    if (!container) return;
    var nodes = new Map();
    Array.from(container.children).forEach(function (child) {
      if (child.dataset && child.dataset.countyState) nodes.set(child.dataset.countyState, child);
    });
    var wanted = new Set(countyStates);
    nodes.forEach(function (node, state) {
      if (!wanted.has(state)) {
        container.removeChild(node);
        nodes.delete(state);
      }
    });
    var fragment = document.createDocumentFragment();
    countyStates.forEach(function (state) {
      var button = nodes.get(state);
      if (!button) {
        button = document.createElement('button');
        button.type = 'button';
        button.className = 'btn-secondary propose-county-state';
        button.dataset.countyState = state;
        button.textContent = state;
        button.addEventListener('click', function () {
          toggleCountyStateFilter(state);
        });
      }
      var on = countyStatesFilter.indexOf(state) >= 0;
      button.setAttribute('aria-pressed', on ? 'true' : 'false');
      button.classList.toggle('is-active-state', on);
      fragment.appendChild(button);
    });
    container.replaceChildren(fragment);
  }

  function toggleCountyStateFilter(state) {
    if (countyStatesFilter.indexOf(state) >= 0) {
      countyStatesFilter = RegionScopeHelpers.updateSelection(countyStatesFilter, state, false);
    } else {
      countyStatesFilter = RegionScopeHelpers.updateSelection(countyStatesFilter, state, true);
    }
    // A filter change keeps every selected county in the candidate geometry, so it
    // never invalidates a reviewed preview; only what the list shows changes.
    renderCountyStateButtons();
    refreshCountyRows();
    updateCountySelectionStatus();
  }

  function clearCountySelection() {
    if (!countySelection.length) return;
    countySelection = [];
    countyRowNodes.forEach(function (row) {
      row.querySelector('input').checked = false;
      row.classList.remove('is-selected');
    });
    invalidateCountyGeometry();
    invalidateReviewedProposal();
    updateCountySelectionStatus();
  }

  function toggleCountyModeButton() {
    var button = element('propose-county-mode');
    var status = element('propose-status');
    var help = element('propose-county-help');
    if (!button) return;
    if (countyModeOn) {
      countyModeOn = false;
      button.setAttribute('aria-pressed', 'false');
      button.classList.remove('is-active-input');
      var picker = element('propose-county-picker');
      if (picker) picker.hidden = true;
      countyPickerVisible = false;
      invalidateReviewedProposal();
      updateCountySelectionStatus();
      if (status && countySelection.length) {
        status.textContent = 'County selection is kept but not used. Review again before submitting: the candidate now comes from Paste GeoJSON or the chosen file, not the county selection.';
      }
      return;
    }
    var mountGeneration = loadGeneration;
    if (status) status.textContent = 'Loading U.S. county boundaries\u2026';
    button.setAttribute('aria-pressed', 'true');
    ensureCountiesLoaded().then(function (ok) {
      if (mountGeneration !== loadGeneration) return;
      if (!ok) {
        countyModeOn = false;
        button.setAttribute('aria-pressed', 'false');
        button.classList.remove('is-active-input');
        if (help) help.textContent = 'County data could not load. Upload and paste GeoJSON still work: retry counties later or continue with either.';
        if (status) status.textContent = 'County data is unavailable right now. Upload GeoJSON or paste GeoJSON still work.';
        return;
      }
      countyModeOn = true;
      countyPickerVisible = true;
      button.classList.add('is-active-input');
      var picker = element('propose-county-picker');
      if (picker) picker.hidden = false;
      renderCountyStateButtons();
      refreshCountyRows();
      updateCountySelectionStatus();
      invalidateReviewedProposal();
      if (status) {
        status.textContent = String(element('propose-paste').value || '').trim() && countySelection.length
          ? 'The pasted GeoJSON stays the candidate: clear Paste GeoJSON to apply the county selection.'
          : 'County picker ready. Pick one or more states, then tick counties. Tap a row or press Space on a focused county checkbox.';
      }
    });
  }

  function proposalParentValue() {
    var select = element('propose-parent');
    return select ? select.value : '';
  }

  function updateProposalParentSelector() {
    var select = element('propose-parent');
    if (!select) return;
    var previous = select.value;
    select.replaceChildren();
    var none = document.createElement('option');
    none.value = '';
    none.textContent = 'No parent';
    select.appendChild(none);
    definitions.forEach(function (definition) {
      var option = document.createElement('option');
      option.value = definition.name;
      option.textContent = definition.name;
      select.appendChild(option);
    });
    select.value = previous;
  }

  function renderProposalPreview(candidateGeometry) {
    if (!proposalCandidateLayer) return;
    proposalCandidateLayer.clearLayers();
    if (!candidateGeometry) return;
    showBoundaries();
    L.geoJSON(candidateGeometry, {
      style: function () {
        return {
          color: color('--region-scope-proposal-color', 'var(--accent)'),
          weight: 3,
          dashArray: '6 4',
          fillOpacity: 0.12,
        };
      },
      interactive: false,
    }).addTo(proposalCandidateLayer);
  }

  function fitProposalBounds(bounds) {
    if (!map || !bounds) return;
    map.fitBounds([[bounds.south, bounds.west], [bounds.north, bounds.east]], { weight: 0.2 });
  }

  function reviewProposal() {
    var status = element('propose-status');
    var confirmation = element('propose-confirmation');
    var submitBtn = element('propose-submit');
    reviewedProposalSnapshot = '';
    proposalLiveSubmissionSnapshot = '';
    if (submitBtn) submitBtn.disabled = true;
    confirmation.textContent = '';
    var pastedActive = trim(element('propose-paste').value);
    var text = proposalInputText();
    if (!text) {
      renderProposalPreview(null);
      status.textContent = 'Paste GeoJSON, choose a GeoJSON file, or select U.S. counties to preview a proposal.';
      return null;
    }
    try {
      var view = RegionProposalHelpers.buildProposalCandidate(text,
        element('propose-name').value, proposalParentValue(), element('propose-note').value,
        definitions);
      renderProposalPreview(view.candidate.geometry);
      fitProposalBounds(view.preview.bounds);
      var problemText = view.problems.length ? ' Resolve these before submitting: ' + view.problems.join('; ') : '';
      var countyAdvisory = '';
      if (countySelection.length && pastedActive) {
        countyAdvisory = ' The pasted GeoJSON is the active candidate: clear it to use the county selection instead (inputs are not merged).';
      } else if (countySelection.length && !countyModeOn) {
        countyAdvisory = ' The county selection is kept but not active: press Select U.S. counties to use it.';
      }
        status.textContent = 'Candidate "' + view.candidate.name + '" with parent ' +
          (view.candidate.parentName ? view.candidate.parentName : 'none') + ' \u00b7 ' + view.preview.vertexCount +
          ' ring positions \u00b7 ' + view.preview.approvedBoundaryCount +
          ' approved boundaries drawn for orientation. approval is pending until an administrator approves it.' +
          problemText + countyAdvisory;
      reviewedProposalSnapshot = proposalFormSnapshot();
      if (submitBtn) submitBtn.disabled = view.problems.length > 0;
      return view;
    } catch (error) {
      renderProposalPreview(null);
      var countyLimitHelp = !pastedActive && countyModeOn && countySelection.length && /size cap|too many|work limit/i.test(error.message)
        ? ' Select fewer counties and preview again.' : '';
      status.textContent = 'Cannot preview the proposal: ' + error.message + countyLimitHelp;
      return null;
    }
  }

  function proposalFormSnapshot() {
    var paste = element('propose-paste');
    var name = element('propose-name');
    var note = element('propose-note');
    return JSON.stringify([
      name ? String(name.value || '') : '',
      proposalParentValue(),
      note ? String(note.value || '') : '',
      trim(paste ? paste.value : '') || (countyModeOn && countySelection.length ? '' : trim(proposalUploadText)),
      countyModeOn ? 'counties' : '',
      countyModeOn ? countySelectionKey() : '',
    ]);
  }

  function invalidateReviewedProposal() {
    reviewedProposalSnapshot = '';
    proposalLiveSubmissionSnapshot = '';
    var hadConfirmation = false;
    var confirmation = element('propose-confirmation');
    if (confirmation && confirmation.textContent) {
      confirmation.textContent = '';
      hadConfirmation = true;
    }
    var submitBtn = element('propose-submit');
    if (submitBtn) submitBtn.disabled = true;
    var status = element('propose-status');
    var showingReview = proposalCandidateLayer ||
      (status && /Candidate "|approval is pending|Cannot preview/.test(status.textContent));
    if (showingReview) {
      renderProposalPreview(null);
      if (status) {
        status.textContent = 'The proposal changed since it was checked. Review it again before submitting.';
      }
    } else if (hadConfirmation && status) {
      status.textContent = 'The proposal changed since it was submitted. Check a new candidate before submitting again.';
    }
  }

  function submitProposal() {
    var status = element('propose-status');
    var confirmation = element('propose-confirmation');
    if (!reviewedProposalSnapshot || reviewedProposalSnapshot !== proposalFormSnapshot()) {
      reviewedProposalSnapshot = '';
      status.textContent = 'The proposal changed since it was checked. Review it again before submitting.';
      return;
    }
    var view = reviewProposal();
    if (!view) return;
    if (view.problems.length) {
      status.textContent = 'Resolve the listed problems before submitting.';
      return;
    }
    var payload;
    try {
      var candidateJSON = JSON.stringify(view.candidate);
      if (!proposalFormSessionKey || proposalFormSessionKeyCandidate !== candidateJSON) {
        proposalFormSessionKey = RegionProposalHelpers.newSubmissionKey();
        proposalFormSessionKeyCandidate = candidateJSON;
      }
      payload = RegionProposalHelpers.submissionPayload(view.candidate, proposalFormSessionKey);
    } catch (error) {
      status.textContent = 'Submission refused: ' + error.message;
      return;
    }
    var submittedSnapshot = reviewedProposalSnapshot;
    var submittedKey = proposalFormSessionKey;
    var submittedKeyCandidate = proposalFormSessionKeyCandidate;
    reviewedProposalSnapshot = '';
    status.textContent = 'Submitting proposal\u2026';
    var requestId = ++proposalLatestRequestId;
    proposalLiveSubmissionSnapshot = submittedSnapshot;
    var mountGeneration = loadGeneration;
    var request = fetch(RegionProposalHelpers.proposalSubmissionEndpoint, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    });
    function completionOwnsPage() {
      if (mountGeneration !== loadGeneration) return false;
      if (proposalLatestRequestId !== requestId) return false;
      if (proposalLiveSubmissionSnapshot !== submittedSnapshot) return false;
      if (proposalFormSessionKeyCandidate !== submittedKeyCandidate) return false;
      return true;
    }
    request.then(function (response) {
      return response.json().catch(function () { return null; }).then(function (body) {
        if (!completionOwnsPage()) return;
        proposalLiveSubmissionSnapshot = '';
        if (response.ok) {
          if (proposalFormSessionKey === submittedKey &&
              proposalFormSessionKeyCandidate === submittedKeyCandidate) {
            proposalFormSessionKey = '';
            proposalFormSessionKeyCandidate = '';
          }
          confirmation.textContent = RegionProposalHelpers.pendingConfirmationText(body);
          if (body && body.proposalName) {
            confirmation.textContent += ' Recorded as ' + body.proposalName + ' at revision ' +
              body.revision + ' with status ' + body.status + '.';
          }
          status.textContent = 'Submitted for review. It won\'t appear on the map until approved.';
          return;
        }
        var message = body && body.error ? String(body.error) : '';
        confirmation.textContent = '';
        if (submittedSnapshot === proposalFormSnapshot()) reviewedProposalSnapshot = submittedSnapshot;
        status.textContent = submissionFailurePrefix +
          RegionProposalHelpers.visitorSubmissionError(response.status, message);
      });
    }).catch(function (error) {
      if (!completionOwnsPage()) return;
      proposalLiveSubmissionSnapshot = '';
      if (submittedSnapshot === proposalFormSnapshot()) reviewedProposalSnapshot = submittedSnapshot;
      status.textContent = submissionFailurePrefix + RegionProposalHelpers.visitorSubmissionError(0, error.message);
    });
  }

  function uploadIsFallback() {
    return Boolean(trim(element('propose-paste').value) || (countyModeOn && countySelection.length));
  }

  function reportFallbackUpload(message) {
    var status = element('propose-status');
    if (proposalLiveSubmissionSnapshot || element('propose-confirmation').textContent ||
        status.textContent.indexOf(submissionFailurePrefix) === 0) return;
    status.textContent = message;
  }

  function wireProposalFileInput() {
    var chooser = element('propose-file');
    if (!chooser) return;
    chooser.addEventListener('change', function (event) {
      var files = (event.target && event.target.files) || chooser.files;
      var readSeq = ++proposalUploadReadSeq;
      proposalUploadText = '';
      if (!uploadIsFallback()) invalidateReviewedProposal();
      if (!files || !files.length) return;
      var mountGeneration = loadGeneration;
      var reader = new FileReader();
      reader.readAsText(files[0]);
      reader.onload = function () {
        if (proposalUploadReadSeq !== readSeq || mountGeneration !== loadGeneration) return;
        var liveFiles = (event.target && event.target.files) || chooser.files;
        if (!liveFiles || liveFiles[0] !== files[0]) return;
        proposalUploadText = String(reader.result == null ? '' : reader.result);
        if (String(element('propose-paste').value || '').trim()) {
          reportFallbackUpload('The pasted GeoJSON stays the candidate: clear it to use another input.');
          return;
        }
        if (countyModeOn && countySelection.length) {
          reportFallbackUpload('The county selection stays the active candidate: clear it to use the uploaded file instead (inputs are not merged).');
          return;
        }
        invalidateReviewedProposal();
        reviewProposal();
      };
      reader.onerror = function () {
        if (proposalUploadReadSeq !== readSeq || mountGeneration !== loadGeneration) return;
        var liveFilesErr = (event.target && event.target.files) || chooser.files;
        if (!liveFilesErr || liveFilesErr[0] !== files[0]) return;
        proposalUploadText = '';
        if (uploadIsFallback()) {
          reportFallbackUpload('The fallback file could not be read. The current candidate is unchanged.');
          return;
        }
        invalidateReviewedProposal();
        element('propose-status').textContent = 'The selected file could not be read. Paste GeoJSON instead.';
      };
    });
  }

  registerPage('tools-propose-hash-region', {
    init: function (container) {
      var generation = ++loadGeneration;
      proposalUploadReadSeq++;
      reviewedProposalSnapshot = '';
      definitions = [];
      colorByName = new Map();
      proposalUploadText = '';
      proposalFormSessionKey = '';
      proposalFormSessionKeyCandidate = '';
      countyModeOn = false;
      countySelection = [];
      countyStatesFilter = [];
      countyStates = [];
      countyFeatures = [];
      countyByGeoID.clear();
      countyRowNodes.clear();
      countyPickerVisible = false;
      countyData.loaded = false;
      countyData.loadingPromise = null;
      countyData.failed = false;
      invalidateCountyGeometry();

      container.innerHTML =
        '<div class="propose-page">' +
          '<header class="propose-header">' +
            '<h2>Propose a Hash Region</h2>' +
            '<p>Anyone can propose a new named hash region by uploading a GeoJSON file, pasting GeoJSON, or selecting U.S. counties with the built-in county picker (filter by state, then tick counties). The preview draws the exact parsed candidate against the existing approved boundaries, and lists the name, parent and note the record will keep. The three inputs are alternatives, never merged. Approval is pending: the proposal becomes a published hash region only after an administrator approves it, and visitors cannot see pending proposals.</p>' +
          '</header>' +
          '<div class="propose-layout">' +
            '<section class="propose-form-card" aria-labelledby="propose-form-title">' +
              '<h3 id="propose-form-title">Proposal details</h3>' +
              '<form id="propose-form">' +
                '<p class="propose-help" id="propose-privacy">Do not include personal information or secrets in the name, note, pasted GeoJSON, or uploaded file. Your note is visible to administrators only and is not published with approval.</p>' +
                '<label for="propose-name">Region name</label>' +
                '<input id="propose-name" name="name" type="text" aria-describedby="propose-privacy" required>' +
                '<label for="propose-parent">Optional approved parent region</label>' +
                '<select id="propose-parent"><option value="">No parent</option></select>' +
                '<label for="propose-note">Optional note (max 2000 characters)</label>' +
                '<textarea id="propose-note" name="note" rows="3" aria-describedby="propose-privacy"></textarea>' +
                '<label for="propose-paste">Paste GeoJSON</label>' +
                '<textarea id="propose-paste" name="paste" rows="4" spellcheck="false" aria-describedby="propose-privacy"></textarea>' +
                '<label for="propose-file">Or choose a GeoJSON file</label>' +
                '<input id="propose-file" name="file" type="file" accept=".json,.geojson,application/json" aria-describedby="propose-privacy">' +
                '<button type="button" class="btn-secondary propose-county-toggle" id="propose-county-mode" aria-pressed="false">Select U.S. counties</button>' +
                '<p class="propose-help" id="propose-county-help" aria-live="polite"></p>' +
                '<div class="propose-county-picker" id="propose-county-picker" hidden>' +
                  '<div class="propose-county-states" id="propose-county-states" role="group" aria-label="State filter for county search"></div>' +
                  '<div class="propose-county-list" id="propose-county-list"></div>' +
                  '<button type="button" class="btn-secondary" id="propose-county-clear">Clear county selection</button>' +
                '</div>' +
                '<p class="propose-status" id="propose-county-selection" aria-live="polite"></p>' +
                '<button type="button" class="btn-secondary" id="propose-review">Preview proposal</button>' +
                '<button type="button" class="btn-secondary" id="propose-submit" disabled>Submit for review</button>' +
              '</form>' +
              '<p id="propose-status" role="status" aria-live="polite" class="propose-status">Preview shows the parsed candidate: confirm the name, parent and shape before submitting.</p>' +
              '<p id="propose-confirmation" role="status" aria-live="polite" class="propose-status"></p>' +
            '</section>' +
            '<section class="propose-map-card" aria-labelledby="propose-map-title">' +
              '<h3 id="propose-map-title">Proposed region</h3>' +
              '<p class="propose-help">The map shows existing approved boundaries. After checking your proposal, the preview draws the candidate geometry with a dashed outline.</p>' +
              '<div id="propose-map" role="application" aria-label="Map showing existing boundaries and proposal preview"></div>' +
            '</section>' +
          '</div>' +
        '</div>';

      wireProposalFileInput();
      ['propose-name', 'propose-parent', 'propose-note', 'propose-paste'].forEach(function (id) {
        var field = element(id);
        if (!field) return;
        field.addEventListener('input', invalidateReviewedProposal);
        field.addEventListener('change', invalidateReviewedProposal);
      });
      element('propose-county-mode').addEventListener('click', function () { toggleCountyModeButton(); });
      element('propose-county-clear').addEventListener('click', function () { clearCountySelection(); });
      element('propose-review').addEventListener('click', function () { reviewProposal(); });
      element('propose-submit').addEventListener('click', function () { submitProposal(); });

      themeColorHandler = function () {
        rebuildColorTable();
        showBoundaries();
      };
      window.addEventListener('theme-changed', themeColorHandler);

      initMap();
      loadDefinitions(generation);
    },
    destroy: function () {
      loadGeneration++;
      proposalUploadReadSeq++;
      reviewedProposalSnapshot = '';
      if (themeColorHandler) { window.removeEventListener('theme-changed', themeColorHandler); themeColorHandler = null; }
      if (map) { map.remove(); map = null; }
      boundaryLayer = null;
      proposalCandidateLayer = null;
      proposalUploadText = '';
      proposalFormSessionKey = '';
      proposalFormSessionKeyCandidate = '';
      countyModeOn = false;
      countySelection = [];
      countyStatesFilter = [];
      countyFeatures = [];
      countyStates = [];
      countyByGeoID.clear();
      countyRowNodes.clear();
      countyPickerVisible = false;
      countyData.loaded = false;
      countyData.loadingPromise = null;
      countyData.failed = false;
      invalidateCountyGeometry();
    },
  });
})();
