/* Public Region Scope proposal form logic. Browser global + CommonJS, no dependencies. */
(function (root, factory) {
  var api = factory();
  if (typeof module === 'object' && module.exports) module.exports = api;
  if (root) root.RegionProposalHelpers = api;
})(typeof window !== 'undefined' ? window : (typeof globalThis !== 'undefined' ? globalThis : this), function () {
  'use strict';

  var maxSubmissionRequestBytes = 1048576;
  var maxProposalGeometryBytes = 262144;
  var maxProposalNameChars = 64;
  var maxProposalNoteChars = 2000;
  // Match the canonical limits in cmd/server/hash_region_definitions.go.
  var maxMembers = 256, maxRings = 256, maxRingPositions = 4096, maxTotalPositions = 16384;
  var maxValidationWork = 16000000;
  var proposalSubmissionEndpoint = '/api/proposals/hash-regions';
  var pendingProposalConfirmation = 'Proposal recorded for administrator review — approval is pending. ' +
    'It becomes a published hash region only once an administrator approves it; visitors cannot see pending proposals.';

  function normalizeProposalName(raw) {
    var name = String(raw == null ? '' : raw).trim();
    if (!name) return '';
    return name.charAt(0) === '#' ? name : '#' + name;
  }

  function utf8Bytes(value) {
    return new TextEncoder().encode(String(value == null ? '' : value)).length;
  }

  function parseProposalDocument(text) {
    var trimmed = String(text == null ? '' : text).trim();
    if (!trimmed) throw new Error('GeoJSON is required.');
    var parsed;
    try {
      parsed = JSON.parse(trimmed);
    } catch (_) {
      throw new Error('GeoJSON must be valid JSON.');
    }
    var kind = parsed && parsed.type;
    if (kind !== 'Polygon' && kind !== 'MultiPolygon' && kind !== 'Feature' && kind !== 'FeatureCollection') {
      throw new Error('GeoJSON must contain a Polygon or MultiPolygon.');
    }
    return parsed;
  }

  function proposalMember(geometry) {
    if (geometry && geometry.type === 'Feature') {
      geometry = geometry.geometry;
      if (geometry == null) throw new Error('Feature must include geometry.');
    }
    if (!geometry || (geometry.type !== 'Polygon' && geometry.type !== 'MultiPolygon')) {
      throw new Error('GeoJSON must contain a Polygon or MultiPolygon.');
    }
    if (!Array.isArray(geometry.coordinates) || !geometry.coordinates.length) {
      throw new Error(geometry.type + ' coordinates must be a non-empty array.');
    }
    return { type: geometry.type, coordinates: geometry.coordinates };
  }

  function bareProposalGeometry(parsed) {
    if (parsed.type !== 'FeatureCollection') return proposalMember(parsed);
    if (!Array.isArray(parsed.features) || !parsed.features.length) {
      throw new Error('FeatureCollection must contain at least one feature.');
    }
    if (parsed.features.length === 1) return proposalMember(parsed.features[0]);
    // Every member must resolve; the county helper intentionally skips entries
    // and must not be used to interpret an uploaded/pasted document.
    var polygons = [];
    for (var feature of parsed.features) {
      var member = proposalMember(feature);
      var coordinates = member.type === 'Polygon' ? [member.coordinates] : member.coordinates;
      if (polygons.length + coordinates.length > maxMembers) throw tooManyMembers();
      for (var polygon of coordinates) polygons.push(polygon);
    }
    return { type: 'MultiPolygon', coordinates: polygons };
  }

  function tooManyMembers() {
    return new Error('MultiPolygon has too many members (max ' + maxMembers + ').');
  }

  function emptyBounds() {
    return { south: Infinity, west: Infinity, north: -Infinity, east: -Infinity };
  }

  function boundsOverlap(a, b) {
    return a.east >= b.west && b.east >= a.west && a.north >= b.south && b.north >= a.south;
  }

  // Bound both the shape and pairwise work before doing any intersection tests.
  // The Go validator remains authoritative at submission; this checks the same
  // planar rules on the exact bare geometry sent by the form.
  function inspectProposalGeometry(geometry) {
    var polygons = geometry.type === 'Polygon' ? [geometry.coordinates] : geometry.coordinates;
    if (polygons.length > maxMembers) throw tooManyMembers();
    var positions = 0, work = 0, bounds = emptyBounds();
    var metrics = polygons.map(function (polygon) {
      if (!Array.isArray(polygon) || !polygon.length) throw new Error('Polygon must contain at least one ring.');
      if (polygon.length > maxRings) throw new Error('Polygon has too many rings (max ' + maxRings + ').');
      var polygonBounds = emptyBounds(), edges = 0;
      for (var i = 0; i < polygon.length; i++) {
        var ring = polygon[i];
        if (!Array.isArray(ring) || ring.length < 4) throw new Error('Each Polygon ring must contain at least four positions.');
        if (ring.length > maxRingPositions) throw new Error('Polygon ring has too many positions (max ' + maxRingPositions + ').');
        positions += ring.length;
        if (positions > maxTotalPositions) throw new Error('Geometry has too many total positions (max ' + maxTotalPositions + ').');
        for (var position of ring) {
          if (!Array.isArray(position) || position.length < 2) {
            throw new Error('Positions must contain longitude [-180,180] and latitude [-90,90].');
          }
          if (!position.every(Number.isFinite)) throw new Error('Coordinate ordinates must be finite numbers.');
          var lon = position[0], lat = position[1];
          if (lon < -180 || lon > 180 || lat < -90 || lat > 90) {
            throw new Error('Positions must contain longitude [-180,180] and latitude [-90,90].');
          }
          polygonBounds.west = Math.min(polygonBounds.west, lon);
          polygonBounds.east = Math.max(polygonBounds.east, lon);
          polygonBounds.south = Math.min(polygonBounds.south, lat);
          polygonBounds.north = Math.max(polygonBounds.north, lat);
        }
        var ringEdges = ring.length - 1;
        // Non-adjacent pairs in this ring, then shell/hole and hole/hole work.
        work += ringEdges * (ringEdges - 3) / 2;
        if (i > 0) {
          work += edges * (ringEdges + 1) + (i - 1) * ringEdges;
        }
        edges += ringEdges;
      }
      bounds.west = Math.min(bounds.west, polygonBounds.west);
      bounds.east = Math.max(bounds.east, polygonBounds.east);
      bounds.south = Math.min(bounds.south, polygonBounds.south);
      bounds.north = Math.max(bounds.north, polygonBounds.north);
      return { bounds: polygonBounds, edges: edges, shellEdges: polygon[0].length - 1 };
    });
    for (var i = 0; i < metrics.length; i++) {
      var a = metrics[i];
      for (var j = 0; j < i; j++) {
        var b = metrics[j];
        if (boundsOverlap(a.bounds, b.bounds)) {
          work += a.edges * b.edges + a.shellEdges * b.edges + b.shellEdges * a.edges;
        }
      }
    }
    if (work > maxValidationWork) throw new Error('Geometry exceeds validation work limit (' + maxValidationWork + ').');
    var bytes = utf8Bytes(JSON.stringify(geometry));
    if (bytes > maxProposalGeometryBytes) {
      throw new Error('Geometry exceeds the ' + maxProposalGeometryBytes + ' byte proposal size cap.');
    }
    var filledSides = polygons.map(validatePolygon);
    for (var p = 0; p < polygons.length; p++) {
      for (var q = 0; q < p; q++) {
        if (boundsOverlap(metrics[p].bounds, metrics[q].bounds) &&
            polygonsOverlap(polygons[q], polygons[p], filledSides[q], filledSides[p])) {
          throw new Error('MultiPolygon members ' + q + ' and ' + p + ' overlap.');
        }
      }
    }
    return { vertexCount: positions, geometryBytes: bytes, bounds: bounds };
  }

  function orientation(a, b, c) {
    return (b[0] - a[0]) * (c[1] - a[1]) - (b[1] - a[1]) * (c[0] - a[0]);
  }

  // Only called for collinear points. No epsilon: near-collinear edges and
  // very small non-zero areas are supported by the canonical validator.
  function onSegment(p, a, b) {
    return p[0] >= Math.min(a[0], b[0]) && p[0] <= Math.max(a[0], b[0]) &&
      p[1] >= Math.min(a[1], b[1]) && p[1] <= Math.max(a[1], b[1]);
  }

  function opposite(a, b) {
    return (a > 0 && b < 0) || (a < 0 && b > 0);
  }

  function segmentsIntersect(a, b, c, d) {
    var o1 = orientation(a, b, c), o2 = orientation(a, b, d);
    var o3 = orientation(c, d, a), o4 = orientation(c, d, b);
    return (opposite(o1, o2) && opposite(o3, o4)) ||
      (o1 === 0 && onSegment(c, a, b)) || (o2 === 0 && onSegment(d, a, b)) ||
      (o3 === 0 && onSegment(a, c, d)) || (o4 === 0 && onSegment(b, c, d));
  }

  // Return 1 for strictly inside, 2 for boundary, 0 for outside.
  function ringLocation(point, ring) {
    var inside = false;
    for (var i = 0, j = ring.length - 2; i < ring.length - 1; j = i++) {
      var a = ring[j], b = ring[i];
      if (orientation(a, b, point) === 0 && onSegment(point, a, b)) return 2;
      if ((b[1] > point[1]) !== (a[1] > point[1]) &&
          point[0] < (a[0] - b[0]) * (point[1] - b[1]) / (a[1] - b[1]) + b[0]) inside = !inside;
    }
    return inside ? 1 : 0;
  }

  function ringsIntersect(a, b) {
    for (var i = 0; i < a.length - 1; i++) {
      for (var j = 0; j < b.length - 1; j++) {
        if (segmentsIntersect(a[i], a[i + 1], b[j], b[j + 1])) return true;
      }
    }
    return false;
  }

  function validateRing(ring) {
    var last = ring.length - 1, origin = ring[0];
    if (origin.length !== ring[last].length || !origin.every(function (n, i) { return n === ring[last][i]; })) {
      throw new Error('Polygon rings must be closed.');
    }
    var vertices = new Set(), twiceArea = 0;
    for (var i = 0; i < last; i++) {
      if (vertices.size < 3) vertices.add(ring[i][0] + ',' + ring[i][1]);
      twiceArea += orientation(origin, ring[i], ring[i + 1]);
    }
    if (vertices.size < 3) throw new Error('Each Polygon ring must contain at least three distinct vertices.');
    if (twiceArea === 0) throw new Error('Polygon rings must have non-zero area.');
    for (var i = 0; i < last; i++) {
      for (var j = i + 2; j < last; j++) {
        if (i === 0 && j === last - 1) continue;
        if (segmentsIntersect(ring[i], ring[i + 1], ring[j], ring[j + 1])) {
          throw new Error('Polygon rings must not self-intersect.');
        }
      }
    }
    return twiceArea > 0 ? 1 : -1;
  }

  function validatePolygon(polygon) {
    var sides = polygon.map(function (ring, i) { return validateRing(ring) * (i === 0 ? 1 : -1); });
    var shell = polygon[0];
    for (var i = 1; i < polygon.length; i++) {
      var hole = polygon[i];
      if (ringsIntersect(shell, hole) || ringLocation(hole[0], shell) !== 1) {
        throw new Error('Polygon hole ' + i + ' must be strictly inside and not intersect the shell.');
      }
      for (var j = 1; j < i; j++) {
        var other = polygon[j];
        if (ringsIntersect(hole, other) || ringLocation(hole[0], other) === 1 || ringLocation(other[0], hole) === 1) {
          throw new Error('Polygon holes ' + j + ' and ' + i + ' intersect or contain one another.');
        }
      }
    }
    return sides;
  }

  function edgePairOverlaps(a, b, c, d, sideA, sideB) {
    var o1 = orientation(a, b, c), o2 = orientation(a, b, d);
    if (opposite(o1, o2) && opposite(orientation(c, d, a), orientation(c, d, b))) return true;
    if (o1 !== 0 || o2 !== 0) return false;
    // A collinear interval only overlaps the filled area if the interiors are
    // on the same side. Point contacts and shared borders alone do not overlap.
    var dx = b[0] - a[0], dy = b[1] - a[1];
    var axis = Math.abs(dx) >= Math.abs(dy) ? 0 : 1;
    return Math.min(Math.max(a[axis], b[axis]), Math.max(c[axis], d[axis])) >
      Math.max(Math.min(a[axis], b[axis]), Math.min(c[axis], d[axis])) &&
      sideA === (dx * (d[0] - c[0]) + dy * (d[1] - c[1]) < 0 ? -sideB : sideB);
  }

  function shellVertexInside(shell, polygon) {
    for (var i = 0; i < shell.length - 1; i++) {
      if (ringLocation(shell[i], polygon[0]) !== 1) continue;
      var j = 1;
      while (j < polygon.length && ringLocation(shell[i], polygon[j]) === 0) j++;
      if (j === polygon.length) return true;
    }
    return false;
  }

  function polygonsOverlap(a, b, sidesA, sidesB) {
    for (var i = 0; i < a.length; i++) {
      for (var j = 0; j < b.length; j++) {
        for (var u = 0; u < a[i].length - 1; u++) {
          for (var v = 0; v < b[j].length - 1; v++) {
            if (edgePairOverlaps(a[i][u], a[i][u + 1], b[j][v], b[j][v + 1], sidesA[i], sidesB[j])) return true;
          }
        }
      }
    }
    return shellVertexInside(a[0], b) || shellVertexInside(b[0], a);
  }

  function buildProposalCandidate(documentText, name, parentName, note, definitions) {
    var geometry = bareProposalGeometry(parseProposalDocument(documentText));
    var preview = inspectProposalGeometry(geometry);
    preview.approvedBoundaryCount = (definitions || []).length;
    var normalized = normalizeProposalName(name);
    var parent = normalizeProposalName(parentName);
    var noteText = String(note == null ? '' : note).trim();
    var problems = [];
    if (!normalized) {
      problems.push('hash region name is required');
    } else if (normalized.length > maxProposalNameChars) {
      problems.push('hash region name "' + normalized + '" exceeds ' + maxProposalNameChars + ' characters');
    }
    if (parent && parent === normalized) {
      problems.push('hash region "' + normalized + '" cannot be its own parent');
    }
    if (parent) {
      var approvedNames = new Set((definitions || []).map(function (definition) {
        return definition && definition.name ? definition.name : '';
      }));
      if (!approvedNames.has(parent)) {
        problems.push('selected parent "' + parent + '" is not an approved hash region');
      }
    }
    if (noteText.length > maxProposalNoteChars) {
      problems.push('proposal note exceeds ' + maxProposalNoteChars + ' characters');
    }
    return {
      candidate: { name: normalized, parentName: parent, note: noteText, geometry: geometry },
      preview: preview,
      problems: problems,
    };
  }

  function submissionPayload(candidate, submissionKey) {
    var payload = {
      name: String(candidate.name || ''),
      parentName: String(candidate.parentName || ''),
      note: String(candidate.note || ''),
      geometry: candidate.geometry,
      submissionKey: String(submissionKey || ''),
    };
    var geometryBytes = utf8Bytes(JSON.stringify(payload.geometry));
    if (geometryBytes > maxProposalGeometryBytes) {
      throw new Error('geometry exceeds the ' + maxProposalGeometryBytes + ' byte proposal size cap');
    }
    var requestBytes = utf8Bytes(JSON.stringify(payload));
    if (requestBytes > maxSubmissionRequestBytes) {
      throw new Error('submission payload exceeds the ' + maxSubmissionRequestBytes + ' byte request cap');
    }
    return payload;
  }

  function newSubmissionKey() {
    var alphabet = 'abcdefghijklmnopqrstuvwxyz0123456789';
    var token = '';
    if (typeof crypto !== 'undefined' && crypto.getRandomValues) {
      var bytes = crypto.getRandomValues(new Uint8Array(24));
      for (var index = 0; index < bytes.length; index += 1) token += alphabet.charAt(bytes[index] % alphabet.length);
      return token;
    }
    while (token.length < 24) token += Math.random().toString(36).slice(2);
    return token.slice(0, 24);
  }

  function pendingConfirmationText(response) {
    var provided = response && typeof response.confirmation === 'string' ? response.confirmation.trim() : '';
    return provided || pendingProposalConfirmation;
  }

  function visitorSubmissionError(status, message) {
    var code = Number(status);
    if (code === 413 || code === 429) return 'Pending hash region proposal capacity is full right now — try again later.';
    if (code >= 500) return 'Your proposal could not be recorded. Try again.';
    var text = String(message == null ? '' : message).trim();
    return text || 'Your proposal could not be accepted.';
  }

  return {
    parseProposalDocument: parseProposalDocument,
    buildProposalCandidate: buildProposalCandidate,
    submissionPayload: submissionPayload,
    newSubmissionKey: newSubmissionKey,
    pendingConfirmationText: pendingConfirmationText,
    visitorSubmissionError: visitorSubmissionError,
    proposalSubmissionEndpoint: proposalSubmissionEndpoint,
    maxSubmissionRequestBytes: maxSubmissionRequestBytes,
    maxProposalGeometryBytes: maxProposalGeometryBytes,
    maxProposalNameChars: maxProposalNameChars,
    maxProposalNoteChars: maxProposalNoteChars,
  };
});
