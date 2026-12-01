package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/meshcore-analyzer/admindb"
)

// Public hash-region proposal submission (PRO-1427 slice 2).
//
// One bounded server-side parse path serves BOTH the uploaded file and the
// pasted GeoJSON: the frontend sends the same document through
// POST /api/proposals/hash-regions either way, so the parser/preview and the
// stored candidate can never drift apart. Geometry validation reuses the
// canonical Polygon/MultiPolygon validators in hash_region_definitions.go
// (normalizeHashRegionGeometry + its aggregate work caps) — there is no
// weaker proposal-only path. Wrapper properties (contact strings, raw source
// text, anything unrelated) are dropped here before permanent storage: only
// the validated bare Polygon/MultiPolygon survives.
//
// Pending proposals live in the admindb proposal tables (slice 1) and never
// enter the approved hash_regions set the ingestor reloads; this route never
// wraps in requireAdmin, so a public submission cannot inherit admin
// privileges. Anonymous rate limiting stays minimal and short-lived (slice 8):
// the pending-thread capacity plus the per-submission idempotency key bound
// re-submits without storing visitor identity.
const (
	maxPublicProposalRequestBytes  = 1 << 20
	maxPublicProposalGeometryBytes = 256 * 1024 // mirrors the admindb storage cap
)

type publicRegionProposalRequest struct {
	Name          string          `json:"name"`
	ParentName    string          `json:"parentName"`
	Note          string          `json:"note"`
	Geometry      json.RawMessage `json:"geometry"`
	SubmissionKey string          `json:"submissionKey"`
}

type publicRegionProposalSubmissionResponse struct {
	ProposalID   int64  `json:"proposalId"`
	ProposalName string `json:"proposalName"`
	ParentName   string `json:"parentName,omitempty"`
	Revision     int64  `json:"revision"`
	Status       string `json:"status"`
	Confirmation string `json:"confirmation"`
}

const publicProposalPendingConfirmation = "Proposal recorded for administrator review — approval is pending. " +
	"It becomes a published hash region only once an administrator approves it; " +
	"visitors cannot see pending proposals."

type publicRegionProposalCandidate struct {
	Name         string
	ParentName   string
	Note         string
	GeometryJSON string
}

type publicRegionProposalEnvelope struct {
	Type        string            `json:"type"`
	Coordinates json.RawMessage   `json:"coordinates"`
	Geometry    json.RawMessage   `json:"geometry"`
	Features    []json.RawMessage `json:"features"`
}

// decodePublicGeoJSONEnvelope reads one GeoJSON object. Unrelated keys
// (properties, bbox, raw source text, ...) are never named by the envelope
// struct, so they decode into nothing and cannot reach permanent storage.
func decodePublicGeoJSONEnvelope(raw json.RawMessage) (publicRegionProposalEnvelope, error) {
	var envelope publicRegionProposalEnvelope
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&envelope); err != nil {
		return envelope, errors.New("must be valid GeoJSON")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return envelope, errors.New("must contain exactly one JSON value")
	}
	return envelope, nil
}

// encodeProposalGeometry re-emits a bare {type, coordinates} payload,
// dropping every wrapper/property key that accompanied the member.
func encodeProposalGeometry(kind string, coordinates json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(coordinates)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", errors.New("coordinates are required")
	}
	encoded, err := json.Marshal(hashRegionGeometryPayload{Type: kind, Coordinates: trimmed})
	if err != nil {
		return "", fmt.Errorf("encode geometry: %w", err)
	}
	return string(encoded), nil
}

// resolvePublicProposalGeometry resolves a bare geometry object or a Feature
// wrapper (recursing through Feature.geometry) into a polygon kind plus the
// raw coordinates slice. Everything the struct does not name — properties,
// bbox, raw source text — decays away here, before any storage decision.
func resolvePublicProposalGeometry(raw json.RawMessage) (string, json.RawMessage, error) {
	envelope, envelopeErr := decodePublicGeoJSONEnvelope(raw)
	if envelopeErr != nil {
		return "", nil, envelopeErr
	}
	switch envelope.Type {
	case "Polygon", "MultiPolygon":
		return envelope.Type, envelope.Coordinates, nil
	case "Feature":
		inner := bytes.TrimSpace(envelope.Geometry)
		if len(inner) == 0 || bytes.Equal(inner, []byte("null")) {
			return "", nil, errors.New("Feature wrapper must include geometry")
		}
		geometry, err := decodePublicGeoJSONEnvelope(inner)
		if err != nil {
			return "", nil, err
		}
		if geometry.Type != "Polygon" && geometry.Type != "MultiPolygon" {
			return "", nil, errors.New("Feature.geometry must be a Polygon or MultiPolygon")
		}
		return geometry.Type, geometry.Coordinates, nil
	default:
		return "", nil, fmt.Errorf("GeoJSON type must be Polygon or MultiPolygon (got %q)", envelope.Type)
	}
}

// unwrapPublicGeoJSON collapses every supported wrapper into exactly one
// bare Polygon or MultiPolygon payload: a single FeatureCollection member
// keeps its own kind, multiple members merge into one MultiPolygon whose
// members are then overlap-checked by the canonical validator.
func unwrapPublicGeoJSON(raw json.RawMessage) (string, error) {
	envelope, envelopeErr := decodePublicGeoJSONEnvelope(raw)
	if envelopeErr != nil {
		return "", envelopeErr
	}
	switch envelope.Type {
	case "Polygon", "MultiPolygon", "Feature":
		kind, coordinates, resolveErr := resolvePublicProposalGeometry(raw)
		if resolveErr != nil {
			return "", resolveErr
		}
		return encodeProposalGeometry(kind, coordinates)
	case "FeatureCollection":
		if len(envelope.Features) == 0 {
			return "", errors.New("FeatureCollection must contain at least one feature")
		}
		var polygons []string
		soleKind, soleCoordinates := "", json.RawMessage(nil)
		for _, feature := range envelope.Features {
			kind, coordinates, memberErr := resolvePublicProposalGeometry(feature)
			if memberErr != nil {
				return "", memberErr
			}
			soleKind, soleCoordinates = kind, coordinates
			if kind == "Polygon" {
				polygons = append(polygons, string(bytes.TrimSpace(coordinates)))
				continue
			}
			var members []json.RawMessage
			if err := json.Unmarshal(coordinates, &members); err != nil || len(members) == 0 {
				return "", errors.New("MultiPolygon member coordinates are invalid")
			}
			for _, member := range members {
				polygons = append(polygons, string(bytes.TrimSpace(member)))
			}
		}
		if len(polygons) == 0 {
			return "", errors.New("FeatureCollection members carry no polygons")
		}
		if len(polygons) == 1 && len(envelope.Features) == 1 {
			return encodeProposalGeometry(soleKind, soleCoordinates)
		}
		merged := "[" + strings.Join(polygons, ",") + "]"
		return encodeProposalGeometry("MultiPolygon", json.RawMessage(merged))
	default:
		return "", fmt.Errorf("GeoJSON type must be Polygon or MultiPolygon (got %q)", envelope.Type)
	}
}

// validatePublicProposalGeometry is the bounded submission path: byte cap,
// one wrapper unwrap, then the canonical validator/aggregate-work path from
// hash_region_definitions.go — the same Polygon/MultiPolygon checks the admin
// editor uses, so preview and permanent storage can never disagree.
func validatePublicProposalGeometry(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", errors.New("geometry is required")
	}
	if len(trimmed) > maxPublicProposalRequestBytes {
		return "", fmt.Errorf("geometry payload exceeds %d byte submission cap", maxPublicProposalRequestBytes)
	}
	bare, unwrapErr := unwrapPublicGeoJSON(trimmed)
	if unwrapErr != nil {
		return "", unwrapErr
	}
	canonical, _, canonicalErr := normalizeHashRegionGeometry(
		json.RawMessage(bare), maxGeoJSONValidationWork)
	if canonicalErr != nil {
		return "", canonicalErr
	}
	if len(canonical) > maxPublicProposalGeometryBytes {
		return "", fmt.Errorf(
			"geometry exceeds the %d byte proposal size limit", maxPublicProposalGeometryBytes)
	}
	return canonical, nil
}

const publicProposalMaxNoteRunes = 2000

// cleanPublicRegionProposalSubmission validates a visitor proposal end to end
// and returns the exact candidate that will be stored: normalized name,
// normalized optional parent, trimmed note, canonical bounded geometry.
// Field rules mirror the admin-side rules (same "#" normalization, 64-rune
// names, 2000-rune notes) so the visitor preview shows what the store will
// actually keep.
func cleanPublicRegionProposalSubmission(
	name, parentName, note string,
	raw json.RawMessage,
) (publicRegionProposalCandidate, error) {
	proposalName := normalizeHashRegionName(name)
	if proposalName == "" {
		return publicRegionProposalCandidate{}, errors.New("hash region name is required")
	}
	if utf8.RuneCountInString(proposalName) > maxHashRegionNameLen {
		return publicRegionProposalCandidate{}, fmt.Errorf(
			"hash region name %q exceeds %d characters", proposalName, maxHashRegionNameLen)
	}
	parent := normalizeHashRegionName(parentName)
	if parent != "" && parent == proposalName {
		return publicRegionProposalCandidate{}, fmt.Errorf(
			"hash region %q cannot be its own parent", proposalName)
	}
	noteText := strings.TrimSpace(note)
	if utf8.RuneCountInString(noteText) > publicProposalMaxNoteRunes {
		return publicRegionProposalCandidate{}, fmt.Errorf(
			"proposal note exceeds %d characters", publicProposalMaxNoteRunes)
	}
	geometryJSON, geometryErr := validatePublicProposalGeometry(raw)
	if geometryErr != nil {
		return publicRegionProposalCandidate{}, geometryErr
	}
	return publicRegionProposalCandidate{
		Name:         proposalName,
		ParentName:   parent,
		Note:         noteText,
		GeometryJSON: geometryJSON,
	}, nil
}

// handlePublicProposalSubmission is the unauthenticated public endpoint for
// BOTH uploaded files and pasted GeoJSON — the same handler, parser and
// preview rules either way. It is deliberately NOT wrapped in requireAdmin:
// a visitor submission must never inherit admin privileges. Validation runs
// server-side (a client preview is never server validation); the recorded
// thread lands in the pending proposal queue and cannot become an approved
// hash region until an administrator approves it (slice 3 moderation).
func (s *Server) handlePublicProposalSubmission(w http.ResponseWriter, r *http.Request) {
	// PRO-1427 finding 10: bounded anonymous admission runs BEFORE any
	// expensive geometry parsing/validation. Refusals store nothing and leak
	// no visitor identity; the 1 MiB read cap stays in front either way.
	if !s.publicProposalAdmit(r) {
		writeError(w, http.StatusTooManyRequests,
			"too many anonymous proposal submissions — please try again later")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPublicProposalRequestBytes)
	var body publicRegionProposalRequest
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&body); err != nil {
		if _, overflow := err.(*http.MaxBytesError); overflow {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB limit")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "request body must contain exactly one JSON value")
		return
	}
	candidate, cleanErr := cleanPublicRegionProposalSubmission(
		body.Name, body.ParentName, body.Note, body.Geometry)
	if cleanErr != nil {
		writeError(w, http.StatusBadRequest, cleanErr.Error())
		return
	}
	recorded, recordErr := s.admin.RecordPublicHashRegionProposal(
		candidate.Name, candidate.ParentName, candidate.Note,
		candidate.GeometryJSON, strings.TrimSpace(body.SubmissionKey))
	if recordErr != nil {
		if errors.Is(recordErr, admindb.ErrProposalRetryUnverifiable) {
			writeError(w, http.StatusConflict, admindb.ErrProposalRetryUnverifiable.Error())
			return
		}
		if errors.Is(recordErr, admindb.ErrProposalParentUnapproved) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf(
				"selected parent %q is not an approved hash region", candidate.ParentName))
			return
		}
		if errors.Is(recordErr, admindb.ErrProposalNameTaken) {
			writeError(w, http.StatusBadRequest, recordErr.Error())
			return
		}
		if errors.Is(recordErr, admindb.ErrProposalLimitReached) {
			writeError(w, http.StatusTooManyRequests, recordErr.Error())
			return
		}
		log.Printf("[proposals] record failed: %v", recordErr)
		writeError(w, http.StatusInternalServerError, "failed to record proposal")
		return
	}
	writeJSON(w, publicRegionProposalSubmissionResponse{
		ProposalID:   recorded.ProposalID,
		ProposalName: recorded.ProposalName,
		ParentName:   recorded.ParentName,
		Revision:     recorded.Revision,
		Status:       recorded.Status,
		Confirmation: publicProposalPendingConfirmation,
	})
}
