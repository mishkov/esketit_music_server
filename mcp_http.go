package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (s *mcpService) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(s.accessToken) < 32 {
			writeMCPHTTPError(w, errMCPCredentialDisabled, http.StatusServiceUnavailable)
			return
		}
		value := r.Header.Get("Authorization")
		token, ok := strings.CutPrefix(value, "Bearer ")
		expected, received := sha256.Sum256([]byte(s.accessToken)), sha256.Sum256([]byte(token))
		if !ok || subtle.ConstantTimeCompare(expected[:], received[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="esketit-mcp"`)
			writeMCPHTTPError(w, &mcpProblem{Code: "unauthorized", Message: "A valid MCP Bearer credential is required.", Fields: []string{}, Recovery: "Configure the MCP access credential in your client."}, http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
func writeMCPHTTPError(w http.ResponseWriter, err error, status int) {
	writeJSON(w, status, mcpEnvelope{OK: false, Error: mcpError(err)})
}
func mcpHTTPStatus(err error) int {
	var problem *mcpProblem
	if errors.As(err, &problem) && problem.Code == "media_validator_unavailable" {
		return http.StatusServiceUnavailable
	}
	switch {
	case errors.Is(err, errMCPForbidden), errors.Is(err, errTrackNumberForbidden):
		return http.StatusForbidden
	case errors.Is(err, errMCPDisabled):
		return http.StatusServiceUnavailable
	case errors.Is(err, errMCPStaleRevision), errors.Is(err, errMCPRequestConflict), errors.Is(err, errCatalogUploadClaimed), errors.Is(err, errTrackNumberStale), errors.Is(err, errTrackNumberState), errors.Is(err, errTrackNumberHidden):
		return http.StatusConflict
	case errors.Is(err, errRepositoryPersistence), errors.Is(err, errRepositoryConflict):
		return http.StatusServiceUnavailable
	case errors.Is(err, errCatalogUploadNotFound):
		return http.StatusNotFound
	default:
		return http.StatusBadRequest
	}
}
func (s *mcpService) settingsHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actorID, ok := userIDFromContext(r.Context())
		if !ok {
			writeMCPHTTPError(w, errMCPForbidden, http.StatusForbidden)
			return
		}
		var patch map[string]json.RawMessage
		if r.Method == http.MethodPatch {
			r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
			if err := decodeJSON(r, &patch); err != nil {
				writeMCPHTTPError(w, mcpInvalid("body", "invalid settings JSON"), http.StatusBadRequest)
				return
			}
			for key := range patch {
				if key != "actingUserId" && key != "workflowGuidance" && key != "uploadGuidance" && key != "expectedVersion" {
					writeMCPHTTPError(w, mcpInvalid(key, "unknown settings field"), http.StatusBadRequest)
					return
				}
			}
			if len(patch) < 2 || argID(patch, "expectedVersion") < 1 {
				writeMCPHTTPError(w, mcpInvalid("expectedVersion", "expectedVersion and at least one changed field are required"), http.StatusBadRequest)
				return
			}
		}
		var settings mcpSettings
		operation := func(repos domainRepositories) error {
			allowed, err := repos.access.UserHasPermission(r.Context(), actorID, permissionAccessControlManage)
			if err != nil {
				return err
			}
			if !allowed {
				return errMCPForbidden
			}
			settings, err = repos.mcp.GetMCPSettings(r.Context())
			if err != nil {
				return err
			}
			if r.Method != http.MethodPatch {
				return nil
			}
			if raw, ok := patch["actingUserId"]; ok {
				if string(raw) == "null" {
					settings.ActingUserID = nil
				} else {
					var id int64
					if err := json.Unmarshal(raw, &id); err != nil || id < 1 {
						return mcpInvalid("actingUserId", "must be a positive user ID or null")
					}
					if _, found, err := repos.users.FindByID(r.Context(), id); err != nil {
						return err
					} else if !found {
						return mcpInvalid("actingUserId", "selected user does not exist")
					}
					settings.ActingUserID = &id
				}
			}
			for _, field := range []string{"workflowGuidance", "uploadGuidance"} {
				if raw, ok := patch[field]; ok {
					var value string
					if string(raw) == "null" || json.Unmarshal(raw, &value) != nil || len(value) > 32000 {
						return mcpInvalid(field, "must be text with at most 32000 bytes")
					}
					if field == "workflowGuidance" {
						settings.WorkflowGuidance = value
					} else {
						settings.UploadGuidance = value
					}
				}
			}
			if err := repos.mcp.PatchMCPSettings(r.Context(), settings, argID(patch, "expectedVersion")); err != nil {
				return err
			}
			settings.Version++
			return repos.access.InsertAuditEvent(r.Context(), accessControlAuditEvent{ActorUserID: &actorID, Action: "mcp.settings.update", TargetUserID: settings.ActingUserID, Details: map[string]any{"version": settings.Version}, CreatedAt: time.Now().UTC()})
		}
		var err error
		if r.Method == http.MethodPatch {
			err = s.store.unitOfWork.WithinTransaction(r.Context(), operation)
		} else {
			err = s.store.unitOfWork.WithinReadTransaction(r.Context(), operation)
		}
		if err != nil {
			writeMCPHTTPError(w, err, mcpHTTPStatus(err))
			return
		}
		// The configured credential itself is never exposed through this API.
		writeJSON(w, http.StatusOK, map[string]any{"actingUserId": settings.ActingUserID, "workflowGuidance": settings.WorkflowGuidance, "uploadGuidance": settings.UploadGuidance, "version": settings.Version, "credentialConfigured": len(s.accessToken) >= 32})
	}
}

func (s *mcpService) handler() http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "esketit-catalog-review", Version: "1.0.0"}, &mcp.ServerOptions{Instructions: "Call get_context before working. Search before submitting. Upload file bytes over the dedicated HTTP endpoint. Follow feedback and allowedActions. Reuse requestId and payload after timeouts; refresh submission revision before a changed operation."})
	for _, spec := range mcpToolSpecs() {
		encoded, _ := json.Marshal(spec.schema)
		var schema jsonschema.Schema
		if err := json.Unmarshal(encoded, &schema); err != nil {
			panic(err)
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			panic(err)
		}
		tool := &mcp.Tool{Name: spec.name, Description: spec.description, InputSchema: spec.schema, OutputSchema: map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}, "data": map[string]any{"type": "object"}, "error": map[string]any{"type": "object"}}, "required": []string{"ok"}}, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: !spec.write, IdempotentHint: true, DestructiveHint: boolPointer(spec.name == "cancel_submission" || strings.HasPrefix(spec.name, "update_")), OpenWorldHint: boolPointer(false)}}
		server.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			raw := req.Params.Arguments
			if len(raw) == 0 {
				raw = []byte("{}")
			}
			var input any
			var data any
			var callErr error
			if err := json.Unmarshal(raw, &input); err != nil {
				callErr = mcpInvalid("arguments", "expected a JSON object")
			} else if err := resolved.Validate(input); err != nil {
				callErr = mcpInvalid("arguments", err.Error())
			} else {
				data, callErr = s.call(ctx, spec.name, raw, spec.write)
			}
			envelope := mcpEnvelope{OK: callErr == nil, Data: data}
			if callErr != nil {
				envelope.Data = nil
				envelope.Error = mcpError(callErr)
			}
			encoded, _ := json.Marshal(envelope)
			return &mcp.CallToolResult{IsError: callErr != nil, StructuredContent: envelope, Content: []mcp.Content{&mcp.TextContent{Text: string(encoded)}}}, nil
		})
	}
	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, DisableLocalhostProtection: s.publicBaseURL != ""})
	protection := http.NewCrossOriginProtection()
	if origin := strings.TrimSpace(os.Getenv("CORS_ALLOW_ORIGIN")); origin != "" {
		if err := protection.AddTrustedOrigin(origin); err != nil {
			log.Print("MCP ignored an invalid configured CORS origin; cross-origin protection remains enabled")
		}
	}
	return s.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.publicBaseURL != "" {
			public, _ := url.Parse(s.publicBaseURL)
			hostname := (&url.URL{Host: r.Host}).Hostname()
			local := hostname == "localhost" || net.ParseIP(hostname) != nil && net.ParseIP(hostname).IsLoopback()
			if !local && !strings.EqualFold(r.Host, public.Host) {
				http.Error(w, "Invalid MCP Host header", http.StatusForbidden)
				return
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
		protection.Handler(transport).ServeHTTP(w, r)
	}))
}
func boolPointer(v bool) *bool { return &v }

type mcpToolSpec struct {
	name, description string
	schema            map[string]any
	write             bool
}

func mcpToolSpecs() []mcpToolSpec {
	text := func(description string) map[string]any {
		return map[string]any{"type": "string", "minLength": 1, "maxLength": 1000, "description": description}
	}
	id := map[string]any{"type": "integer", "minimum": 1}
	kind := map[string]any{"type": "string", "enum": []string{"author", "album", "track"}}
	ids := map[string]any{"type": "array", "items": id, "minItems": 1, "maxItems": 100, "uniqueItems": true}
	token := text("An owned, unused token returned by POST /api/mcp/uploads.")
	tokenList := map[string]any{"type": "array", "items": token, "maxItems": maxSubmissionAuthorPhotos, "uniqueItems": true}
	metadata := map[string]any{"type": "array", "maxItems": 100, "items": map[string]any{"type": "object", "required": []string{"type"}, "properties": map[string]any{"type": text("Metadata type: text or external_link."), "title": text("Required title for text records."), "text": text("Required content for text records."), "provider": text("Required provider for external_link records."), "url": text("Required URL for external_link records.")}}}
	page := map[string]any{"type": "integer", "minimum": 1, "default": 1}
	pageSize := map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "default": 25}
	schema := func(properties map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
	}
	lyricsLine := schema(map[string]any{"startMs": map[string]any{"type": "integer", "minimum": 0}, "endMs": map[string]any{"type": []string{"integer", "null"}, "minimum": 0}, "text": text("Lyric line text.")}, "startMs", "text")
	lyrics := schema(map[string]any{"type": map[string]any{"type": "string", "enum": []string{"plain", "synced"}}, "plainText": text("Required for plain lyrics; omit for synced lyrics."), "languageCode": text("Sourced language code, if known."), "source": text("Lyrics provenance, if known."), "isVerified": map[string]any{"type": "boolean"}, "lines": map[string]any{"type": "array", "items": lyricsLine, "description": "For synced lyrics, strictly increasing startMs; no overlap; endMs required except on the last line."}}, "type")
	specs := []mcpToolSpec{
		{"get_context", "Read acting identity, permissions, editable workflow/upload guidance, upload limits and server-enforced rules. Call at session start.", schema(map[string]any{}), false},
		{"list_tracks_missing_lyrics", "List approved tracks by published lyrics in ascending track ID order. none means no lyrics, plain means plain only, not_synced includes both. By default, include only tracks where lyrics are applicable and exclude tracks with active lyrics, audio, or lyrics-applicability proposals from any requester. Optionally filter by artist, album, or both. Continue with nextAfterTrackId while hasMore is true, keeping the same filters.", schema(map[string]any{
			"lyricsStatus":         map[string]any{"type": "string", "enum": []string{"none", "plain", "not_synced"}},
			"authorId":             map[string]any{"type": "integer", "minimum": 1, "description": "Include tracks credited to this author, including collaborations."},
			"albumId":              map[string]any{"type": "integer", "minimum": 1, "description": "Include tracks belonging to this album."},
			"excludePending":       map[string]any{"type": "boolean", "default": true, "description": "Exclude tracks with pending_review or changes_requested lyrics proposals, or track updates that change lyrics, audio or lyrics applicability. Set false to include them based on published lyrics."},
			"lyricsApplicableOnly": map[string]any{"type": "boolean", "default": true, "description": "Include only tracks where lyrics are applicable. Set false to also list tracks marked as having no applicable lyrics."},
			"afterTrackId":         id, "limit": pageSize,
		}, "lyricsStatus"), false},
		{"search_catalog", "Find candidate matches among published entities and the acting user's pending entities. Search before creating; inspect IDs and relationships to confirm matches.", schema(map[string]any{"query": text("Case-insensitive substring search."), "entityType": kind, "page": page, "pageSize": pageSize}, "query"), false},
		{"get_catalog_item", "Read a visible author, album or track, including track lyrics and relationship IDs. Albums include trackIds and orderRevision from one snapshot; trackIds exclude invisible pending tracks. Reordering requires the complete album membership.", schema(map[string]any{"entityType": kind, "entityId": id}, "entityType", "entityId"), false},
		{"list_submissions", "List owned submissions, feedback, revisions, dependencies and allowedActions, including terminal records. Poll this tool to discover reviewer feedback.", schema(map[string]any{"status": map[string]any{"type": "string", "enum": []string{"pending_review", "changes_requested", "approved", "rejected", "cancelled"}}, "entityType": map[string]any{"type": "string", "enum": []string{"author", "album", "track", "album_track_order", "track_lyrics", "track_update", "author_update", "album_update"}}, "updatedSince": map[string]any{"type": "string", "format": "date-time"}, "page": page, "pageSize": pageSize}), false},
		{"get_submission", "Read full current entity data, feedback history, revision, dependencies and permitted next actions. Call before correcting or resubmitting.", schema(map[string]any{"submissionId": id}, "submissionId"), false},
		{"get_upload", "Read an owned upload's kind, byte size, checksum and claimed submission ID. Claimed tokens cannot be reused for new submissions.", schema(map[string]any{"uploadToken": token}, "uploadToken"), false},
	}
	fields := map[string]map[string]any{
		"author": {"currentName": text("Author's canonical display name."), "photoUploadTokens": tokenList},
		"album":  {"title": text("Album title."), "authorIds": ids, "releaseDate": map[string]any{"type": "string", "format": "date-time", "description": "Required sourced release date in RFC3339 format; do not invent a date."}, "isPublished": map[string]any{"type": "boolean", "description": "Whether the album is released content after approval. Omit on creation to use true; omit on updates to preserve the current value. Approval is still required for public visibility."}, "coverUploadToken": token, "additionalInfo": metadata},
		"track":  {"isLyricsApplicable": map[string]any{"type": "boolean", "description": "False only when meaningful lyrics are confirmed not applicable to this recording. Absence of search results is not evidence. Defaults to true on creation; omitted updates preserve it unless the audio changes. Cannot be false while lyrics exist."}, "lyrics": lyrics, "name": text("Track title."), "authorIds": ids, "albumId": id, "audioUploadToken": token, "trackNumber": map[string]any{"type": "integer", "minimum": 1, "description": "Required one-based album track number. Gaps are allowed; occupied numbers are rejected without shifting other tracks. Omit only on metadata patches to preserve the number."}, "additionalInfo": metadata, "sourceMetadata": map[string]any{"type": "array", "maxItems": 100, "items": map[string]any{"type": "object", "required": []string{"provider", "identity"}, "properties": map[string]any{"provider": text("Source provider, e.g. website or youtube."), "identity": map[string]any{"type": "object", "minProperties": 1, "description": "Stable source identifiers, e.g. {url: https://example.com/recording}."}, "url": text("Canonical source URL.")}}, "description": "Provenance records; retain original identity and URL when correcting metadata."}},
	}
	required := map[string][]string{"author": {"currentName"}, "album": {"title", "authorIds", "releaseDate"}, "track": {"name", "authorIds", "albumId", "audioUploadToken", "trackNumber"}}
	requestID := map[string]any{"type": "string", "minLength": 1, "maxLength": 128, "pattern": `\S`, "description": "Stable unique operation ID. Repeat the same ID and exact payload after timeout; use a new ID for changed work."}
	assignments := map[string]any{"type": "array", "items": schema(map[string]any{"trackId": id, "trackNumber": id}, "trackId", "trackNumber"), "description": "Assign a distinct positive trackNumber to every existing album track exactly once; gaps are allowed."}
	specs = append(specs,
		mcpToolSpec{"submit_track_lyrics", "Propose plain or synced lyrics for a published track. Requires tracks.submit. The track and its current lyrics stay published until human approval.", schema(map[string]any{"requestId": requestID, "trackId": id, "lyrics": lyrics}, "requestId", "trackId", "lyrics"), true},
		mcpToolSpec{"update_track_lyrics_submission", "Patch an owned changes_requested lyrics proposal and refresh its published baseline. Omitted lyrics are preserved.", schema(map[string]any{"requestId": requestID, "submissionId": id, "expectedRevision": id, "lyrics": lyrics}, "requestId", "submissionId", "expectedRevision"), true},
		mcpToolSpec{"reorder_album_tracks", "Immediately assign explicit track numbers in an approved album. Requires albums.reorder_tracks and the current order revision. No tracks are added, removed or automatically shifted.", schema(map[string]any{"requestId": requestID, "albumId": id, "tracks": assignments, "expectedOrderRevision": id}, "requestId", "albumId", "tracks", "expectedOrderRevision"), true},
		mcpToolSpec{"submit_album_track_order", "Propose explicit track-number assignments for every track in an approved album. No catalog changes until review approval. Requires albums.submit_track_order.", schema(map[string]any{"requestId": requestID, "albumId": id, "tracks": assignments, "expectedOrderRevision": id, "reason": map[string]any{"type": "string", "maxLength": 1000}}, "requestId", "albumId", "tracks", "expectedOrderRevision"), true},
		mcpToolSpec{"update_album_track_order_submission", "Patch an owned changes_requested number proposal. Refresh tracks and expectedOrderRevision if stale; omitted fields are preserved.", schema(map[string]any{"requestId": requestID, "submissionId": id, "expectedRevision": id, "tracks": assignments, "expectedOrderRevision": id, "reason": map[string]any{"type": "string", "maxLength": 1000}}, "requestId", "submissionId", "expectedRevision"), true},
	)
	for _, update := range []bool{false, true} {
		props := map[string]any{"requestId": requestID, "reason": map[string]any{"type": "string", "maxLength": 1000}}
		for key, value := range fields["track"] {
			props[key] = value
		}
		props["lyrics"] = map[string]any{"anyOf": []any{lyrics, map[string]any{"type": "null"}}}
		props["audioUploadToken"] = map[string]any{"type": "string", "description": "Owned unused audio token from POST /api/mcp/uploads. Omit to preserve; empty string removes a proposed replacement."}
		name := "submit_track_update"
		description := "Propose edits to a published track. Valid updates apply immediately with catalog_submissions.auto_approve; otherwise they enter review. Requires tracks.submit. Omitted fields stay unchanged except lyrics applicability resets to true on an audio change unless explicitly set; [] clears metadata and null clears lyrics."
		props["trackId"] = id
		required := []string{"requestId", "trackId"}
		if update {
			name = "update_track_update_submission"
			description = "Patch an owned changes_requested track update. Fetch get_submission first and use its revision. Inspect current/before/after before refreshBaseline=true; rebasing preserves only proposed field changes."
			delete(props, "trackId")
			props["submissionId"] = id
			props["expectedRevision"] = id
			props["refreshBaseline"] = map[string]any{"type": "boolean"}
			required = []string{"requestId", "submissionId", "expectedRevision"}
		}
		specs = append(specs, mcpToolSpec{name, description, schema(props, required...), true})
	}
	for _, entityType := range []string{"author", "album"} {
		idField := entityType + "Id"
		for _, correction := range []bool{false, true} {
			props := map[string]any{"requestId": requestID, "reason": map[string]any{"type": "string", "maxLength": 1000}}
			for key, value := range fields[entityType] {
				props[key] = value
			}
			if entityType == "album" {
				props["coverUploadToken"] = map[string]any{"anyOf": []any{token, map[string]any{"type": "null"}}, "description": "Owned unused album cover upload token. Use null to clear the cover."}
				props["authorIds"] = map[string]any{"type": "array", "items": id, "minItems": 1, "description": "Approved authors. Albums with tracks derive their authors from those tracks."}
			}
			name := "submit_" + entityType + "_update"
			description := "Propose metadata or image edits to a published " + entityType + ". Omitted fields are preserved. Valid updates apply immediately with catalog_submissions.auto_approve; otherwise they enter review."
			required := []string{"requestId", idField}
			props[idField] = id
			if correction {
				name = "update_" + entityType + "_update_submission"
				description = "Correct an owned changes_requested " + entityType + " update. Use its current revision. Inspect before/after/current before using refreshBaseline=true, then resubmit."
				delete(props, idField)
				props["submissionId"], props["expectedRevision"] = id, id
				props["refreshBaseline"] = map[string]any{"type": "boolean"}
				required = []string{"requestId", "submissionId", "expectedRevision"}
			}
			specs = append(specs, mcpToolSpec{name, description, schema(props, required...), true})
		}
	}
	for _, entityType := range []string{"author", "album", "track"} {
		for _, create := range []bool{true, false} {
			props := map[string]any{"requestId": requestID}
			for key, value := range fields[entityType] {
				props[key] = value
			}
			req := []string{"requestId"}
			name := "submit_" + entityType
			description := "Submit a new " + entityType + ". Valid submissions are approved immediately with catalog_submissions.auto_approve and approved dependencies; otherwise they enter review. Search first. Use entity IDs for relationships and HTTP upload tokens for files."
			if create {
				req = append(req, required[entityType]...)
			} else {
				name = "update_" + entityType + "_submission"
				description = "Patch an owned " + entityType + " submission in changes_requested state. Omitted fields stay unchanged. Fetch get_submission first; use its revision. Empty photo/metadata arrays clear those fields; null coverUploadToken clears the cover."
				props["submissionId"] = id
				props["expectedRevision"] = id
				req = append(req, "submissionId", "expectedRevision")
				if entityType == "album" {
					props["coverUploadToken"] = map[string]any{"anyOf": []any{token, map[string]any{"type": "null"}}}
				}
			}
			input := schema(props, req...)
			if !create {
				input["minProperties"] = 4
			}
			specs = append(specs, mcpToolSpec{name, description, input, true})
		}
	}
	for _, name := range []string{"resubmit_submission", "cancel_submission"} {
		description := "Return an owned corrected submission to pending_review. Resolve dependency feedback first; use the current revision."
		if name == "cancel_submission" {
			description = "Cancel an owned pending_review or changes_requested submission if no catalog items depend on it. Use current revision; inspect allowedActions first."
		}
		specs = append(specs, mcpToolSpec{name, description, schema(map[string]any{"requestId": requestID, "submissionId": id, "expectedRevision": id}, "requestId", "submissionId", "expectedRevision"), true})
	}
	return specs
}

func (s *mcpService) uploadHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get("Idempotency-Key")
		if strings.TrimSpace(requestID) == "" || len(requestID) > 128 {
			writeMCPHTTPError(w, mcpInvalid("Idempotency-Key", "must contain 1–128 characters"), http.StatusBadRequest)
			return
		}
		// Verify identity before accepting a potentially large request body. Check
		// it again inside the commit transaction to handle configuration changes.
		var userID, settingsVersion int64
		err := s.store.unitOfWork.WithinReadTransaction(r.Context(), func(repos domainRepositories) error {
			settings, id, err := mcpIdentity(r.Context(), repos, "")
			userID = id
			settingsVersion = settings.Version
			return err
		})
		if err != nil {
			writeMCPHTTPError(w, err, mcpHTTPStatus(err))
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxSongUploadSize+(1<<20))
		if err := r.ParseMultipartForm(multipartUploadMemoryThreshold); err != nil {
			if r.MultipartForm != nil {
				_ = r.MultipartForm.RemoveAll()
			}
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				writeMCPHTTPError(w, mcpInvalid("file", "upload exceeds the body size limit"), http.StatusRequestEntityTooLarge)
			} else {
				writeMCPHTTPError(w, mcpInvalid("body", "expected multipart kind and file fields"), http.StatusBadRequest)
			}
			return
		}
		defer r.MultipartForm.RemoveAll()
		if len(r.MultipartForm.Value) != 1 || len(r.MultipartForm.Value["kind"]) != 1 || len(r.MultipartForm.File) != 1 || len(r.MultipartForm.File["file"]) != 1 {
			writeMCPHTTPError(w, mcpInvalid("body", "exactly one kind and one file are required"), http.StatusBadRequest)
			return
		}
		kind := r.MultipartForm.Value["kind"][0]
		permission := permissionTracksSubmit
		dir := s.store.catalogSubmissionAudioDir()
		prefix := ""
		switch kind {
		case "audio":
		case "author_photo":
			permission = permissionAuthorsSubmit
			dir = s.authorPhotosDir
			prefix = "/api/author-photos/"
		case "album_cover":
			permission = permissionAlbumsSubmit
			dir = s.albumCoversDir
			prefix = "/api/album-covers/"
		default:
			writeMCPHTTPError(w, mcpInvalid("kind", "must be audio, author_photo or album_cover"), http.StatusBadRequest)
			return
		}
		allowed, err := s.store.userHasPermission(userID, permission)
		if err != nil || !allowed {
			if err == nil {
				err = errMCPForbidden
			}
			writeMCPHTTPError(w, err, mcpHTTPStatus(err))
			return
		}
		header := r.MultipartForm.File["file"][0]
		limit := int64(maxSongUploadSize)
		if kind != "audio" {
			limit = maxSubmissionImageSize
		}
		if header.Size <= 0 || header.Size > limit {
			writeMCPHTTPError(w, mcpInvalid("file", "file is empty or exceeds its kind's size limit"), http.StatusBadRequest)
			return
		}
		source, err := header.Open()
		if err != nil {
			writeMCPHTTPError(w, errRepositoryPersistence, http.StatusInternalServerError)
			return
		}
		defer source.Close()
		if dir == "" || (kind == "audio" && s.store.songsDir == "") {
			writeMCPHTTPError(w, errRepositoryPersistence, http.StatusServiceUnavailable)
			return
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			writeMCPHTTPError(w, errRepositoryPersistence, http.StatusInternalServerError)
			return
		}
		tempDir := dir
		if kind != "audio" {
			tempDir = os.TempDir()
		}
		temp, err := os.CreateTemp(tempDir, "mcp-upload-*.mp3")
		if err != nil {
			writeMCPHTTPError(w, errRepositoryPersistence, http.StatusInternalServerError)
			return
		}
		tempPath := temp.Name()
		defer func() {
			if tempPath != "" {
				_ = os.Remove(tempPath)
			}
		}()
		hash := sha256.New()
		size, copyErr := io.Copy(io.MultiWriter(temp, hash), io.LimitReader(source, limit+1))
		syncErr := temp.Sync()
		closeErr := temp.Close()
		if copyErr != nil || syncErr != nil || closeErr != nil {
			writeMCPHTTPError(w, errRepositoryPersistence, http.StatusInternalServerError)
			return
		}
		if size != header.Size || size > limit {
			writeMCPHTTPError(w, mcpInvalid("file", "invalid file size"), http.StatusBadRequest)
			return
		}
		digest := hex.EncodeToString(hash.Sum(nil))
		originalName := filepath.Base(header.Filename)
		payloadHash, _ := hashMCPPayload(map[string]any{"kind": kind, "originalName": originalName, "sizeBytes": size, "sha256": digest})
		// Resolve known retries before media validation or image re-encoding. The
		// input bytes have already been hashed, so changed payloads always conflict.
		var previous json.RawMessage
		err = s.store.unitOfWork.WithinReadTransaction(r.Context(), func(repos domainRepositories) error {
			settings, currentUser, err := mcpIdentity(r.Context(), repos, permission)
			if err != nil {
				return err
			}
			if currentUser != userID || settings.Version != settingsVersion {
				return &mcpProblem{Code: "configuration_changed", Message: "MCP settings changed during upload.", Recovery: "Refresh get_context, then retry the upload."}
			}
			receipt, found, err := repos.mcp.FindMCPRequest(r.Context(), userID, requestID)
			if err != nil {
				return err
			}
			if found {
				if receipt.Operation != "upload" || receipt.PayloadHash != payloadHash {
					return errMCPRequestConflict
				}
				previous = receipt.Result
			}
			return nil
		})
		if err != nil {
			writeMCPHTTPError(w, err, mcpHTTPStatus(err))
			return
		}
		if previous != nil {
			writeJSON(w, http.StatusOK, mcpEnvelope{OK: true, Data: previous})
			return
		}
		token, err := randomFileNameToken(24)
		if err != nil {
			writeMCPHTTPError(w, errRepositoryPersistence, http.StatusInternalServerError)
			return
		}
		upload := mcpUpload{Token: token, UserID: userID, Kind: kind, OriginalName: originalName, SizeBytes: size, SHA256: digest, CreatedAt: time.Now().UTC()}
		// Files are prepared before the database write lock; failed commits remove
		// them. Audio registration joins existing approval/cleanup machinery.
		if kind == "audio" {
			if err := validateMCPMP3(r.Context(), tempPath); err != nil {
				writeMCPHTTPError(w, err, mcpHTTPStatus(err))
				return
			}
			upload.MediaType = "audio/mpeg"
			upload.StoredName = filepath.Base(tempPath)
		} else {
			data, err := os.ReadFile(tempPath)
			if err != nil {
				writeMCPHTTPError(w, errRepositoryPersistence, http.StatusInternalServerError)
				return
			}
			name, err := saveCatalogSubmissionImage(data, dir)
			if err != nil {
				writeMCPHTTPError(w, mcpInvalid("file", err.Error()), http.StatusBadRequest)
				return
			}
			upload.StoredName = name
			upload.MediaPath = prefix + name
			upload.MediaType = "image/png"
			if filepath.Ext(name) == ".jpg" {
				upload.MediaType = "image/jpeg"
			}
		}
		persisted := false
		defer func() {
			if !persisted && kind != "audio" {
				_ = os.Remove(filepath.Join(dir, upload.StoredName))
			}
		}()
		var result any
		err = s.store.unitOfWork.WithinTransaction(r.Context(), func(repos domainRepositories) error {
			settings, currentUser, err := mcpIdentity(r.Context(), repos, permission)
			if err != nil {
				return err
			}
			if currentUser != userID || settings.Version != settingsVersion {
				return &mcpProblem{Code: "configuration_changed", Message: "MCP settings changed during upload.", Fields: []string{}, Recovery: "Refresh get_context and retry using the same upload request ID."}
			}
			receipt, found, err := repos.mcp.FindMCPRequest(r.Context(), userID, requestID)
			if err != nil {
				return err
			}
			if found {
				if receipt.Operation != "upload" || receipt.PayloadHash != payloadHash {
					return errMCPRequestConflict
				}
				return json.Unmarshal(receipt.Result, &result)
			}
			if kind == "audio" {
				if err := repos.submissions.InsertSubmissionUpload(r.Context(), catalogSubmissionUpload{Token: token, RequesterUserID: userID, StoredFileName: upload.StoredName, OriginalName: originalName, CreatedAt: upload.CreatedAt}); err != nil {
					return err
				}
			}
			if err := repos.mcp.InsertMCPUpload(r.Context(), upload); err != nil {
				return err
			}
			encoded, _ := json.Marshal(upload)
			result = upload
			return repos.mcp.InsertMCPRequest(r.Context(), mcpRequestReceipt{UserID: userID, RequestID: requestID, Operation: "upload", PayloadHash: payloadHash, Result: encoded})
		})
		if err != nil {
			writeMCPHTTPError(w, err, mcpHTTPStatus(err))
			return
		}
		if v, ok := result.(mcpUpload); ok && v.Token == token {
			persisted = true
			if kind == "audio" {
				tempPath = ""
			}
		}
		writeJSON(w, http.StatusOK, mcpEnvelope{OK: true, Data: result})
	}
}

// Preserve the MCP error contract while sharing validation with HTTP uploads.
func validateMCPMP3(ctx context.Context, path string) error {
	err := validateMP3Audio(ctx, path)
	if err == nil {
		return nil
	}
	var invalid invalidAudioError
	if errors.As(err, &invalid) {
		return mcpInvalid("file", invalid.Error())
	}
	if errors.Is(err, errAudioValidatorUnavailable) {
		return &mcpProblem{Code: "media_validator_unavailable", Message: "The MP3 validator is unavailable.", Fields: []string{}, Retryable: true, Recovery: "Ask the administrator to check FFMPEG_BINARY, then retry the same upload."}
	}
	return errRepositoryPersistence
}
