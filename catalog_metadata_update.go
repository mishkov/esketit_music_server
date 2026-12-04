package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	catalogSubmissionEntityAuthorUpdate = "author_update"
	catalogSubmissionEntityAlbumUpdate  = "album_update"
	permissionCatalogAutoApprove        = "catalog_submissions.auto_approve"
)

type catalogMetadataUpdate struct {
	EntityID      int64          `json:"entityId"`
	Before        map[string]any `json:"before"`
	After         map[string]any `json:"after"`
	ChangedFields []string       `json:"changedFields"`
	Reason        string         `json:"reason,omitempty"`
}

type catalogMetadataUpdateView struct {
	catalogMetadataUpdate
	Current         map[string]any `json:"current"`
	TargetAvailable bool           `json:"targetAvailable"`
	IsOutdated      bool           `json:"isOutdated"`
}

func migrateCatalogMetadataUpdates(ctx context.Context, tx *sql.Tx) error {
	if err := rebuildProposalSubmissions(ctx, tx, catalogSubmissionEntityTrackLyrics, catalogSubmissionEntityTrackUpdate,
		catalogSubmissionEntityAuthorUpdate, catalogSubmissionEntityAlbumUpdate); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO permissions (code, description, created_at) VALUES (?, ?, ?)`,
		permissionCatalogAutoApprove, "Automatically approve MCP updates to published authors, albums, and tracks", formatSQLiteTime(time.Now().UTC()))
	return err
}

func migrateCatalogAutoApprovalDescription(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "UPDATE permissions SET description = ? WHERE code = ?",
		"Automatically approve eligible MCP submissions for authors, albums, and tracks", permissionCatalogAutoApprove)
	return err
}

func decodeCatalogMetadataUpdate(sub catalogSubmission) (catalogMetadataUpdate, error) {
	var proposal catalogMetadataUpdate
	raw, err := json.Marshal(sub.Snapshot)
	if err == nil {
		err = json.Unmarshal(raw, &proposal)
	}
	return proposal, err
}

func publishedMetadataUpdateTarget(ctx context.Context, repos domainRepositories, kind string, id int64) (any, map[string]any, error) {
	item, err := catalogEntityByType(ctx, repos, strings.TrimSuffix(kind, "_update"), id)
	if err != nil {
		return nil, nil, err
	}
	status, _ := catalogEntityLifecycle(item)
	if status != catalogPublicationPublished {
		return nil, nil, fmt.Errorf("%w: the target must be an approved catalog entry", errCatalogSubmissionState)
	}
	metadata, err := catalogMetadataSnapshot(item)
	return item, metadata, err
}

func catalogMetadataSnapshot(item any) (map[string]any, error) {
	switch item := item.(type) {
	case author:
		return catalogSubmissionSnapshot(upsertAuthorRequest{CurrentName: item.CurrentName, Photos: item.Photos})
	case album:
		return catalogSubmissionSnapshot(upsertAlbumRequest{
			Title: item.Title, CoverImagePath: item.CoverImagePath, AuthorIDs: item.AuthorIDs,
			ReleaseDate: item.ReleaseDate, IsPublished: item.IsPublished, AdditionalInfo: item.AdditionalInfo,
		})
	default:
		return nil, fmt.Errorf("unsupported metadata update target %T", item)
	}
}

func updatedCatalogMetadata(ctx context.Context, repos domainRepositories, item any, metadata map[string]any) (any, error) {
	raw, err := json.Marshal(metadata)
	if err != nil {
		return nil, err
	}
	switch item := item.(type) {
	case author:
		var req upsertAuthorRequest
		if err := decodeMCPArguments(raw, &req); err != nil {
			return nil, mcpInvalid("arguments", err.Error())
		}
		item.CurrentName, item.Photos = strings.TrimSpace(req.CurrentName), normalizePhotos(req.Photos)
		return item, validateAuthor(item)
	case album:
		var req upsertAlbumRequest
		if err := decodeMCPArguments(raw, &req); err != nil {
			return nil, mcpInvalid("arguments", err.Error())
		}
		authorIDs := normalizeAuthorIDs(req.AuthorIDs)
		if !slices.Equal(item.AuthorIDs, authorIDs) {
			if len(item.TrackIDs) > 0 {
				return nil, mcpInvalid("authorIds", "An album with tracks derives its authors from those tracks.")
			}
			if len(authorIDs) == 0 {
				return nil, mcpInvalid("authorIds", "Specify at least one approved author.")
			}
			for _, id := range authorIDs {
				if err := checkCatalogDependency(ctx, repos, catalogSubmissionEntityAuthor, id, true); err != nil {
					return nil, err
				}
			}
			item.AuthorIDs = authorIDs
		}
		item.Title, item.CoverImagePath = strings.TrimSpace(req.Title), req.CoverImagePath
		item.ReleaseDate, item.IsPublished = req.ReleaseDate.UTC(), req.IsPublished
		item.AdditionalInfo = normalizeAdditionalInfo(req.AdditionalInfo)
		return item, validateAlbumMetadata(item)
	default:
		return nil, fmt.Errorf("unsupported metadata update target %T", item)
	}
}

func catalogMetadataUpdateReviewTarget(ctx context.Context, repos domainRepositories, sub catalogSubmission) (catalogMetadataUpdate, any, error) {
	proposal, err := decodeCatalogMetadataUpdate(sub)
	if err != nil {
		return proposal, nil, err
	}
	item, current, err := publishedMetadataUpdateTarget(ctx, repos, sub.EntityType, sub.EntityID)
	if errors.Is(err, errCatalogSubmissionNotFound) || errors.Is(err, errCatalogSubmissionState) {
		return proposal, nil, fmt.Errorf("%w: the published target is unavailable", errCatalogSubmissionDependency)
	}
	if err != nil {
		return proposal, nil, err
	}
	if !reflect.DeepEqual(current, proposal.Before) {
		return proposal, nil, fmt.Errorf("%w: published metadata changed; inspect current and refresh the proposal baseline", errCatalogSubmissionDependency)
	}
	updated, err := updatedCatalogMetadata(ctx, repos, item, proposal.After)
	var invalid *mcpProblem
	if errors.As(err, &invalid) || errors.Is(err, errCatalogRejectedDependency) || errors.Is(err, errCatalogTrackReviewPrerequisite) {
		err = fmt.Errorf("%w: %w", errCatalogSubmissionDependency, err)
	}
	return proposal, updated, err
}

func catalogMetadataUpdateDetails(ctx context.Context, repos domainRepositories, sub catalogSubmission) (catalogMetadataUpdateView, error) {
	proposal, err := decodeCatalogMetadataUpdate(sub)
	view := catalogMetadataUpdateView{catalogMetadataUpdate: proposal}
	if err != nil {
		return view, err
	}
	_, current, err := publishedMetadataUpdateTarget(ctx, repos, sub.EntityType, sub.EntityID)
	active := sub.Status == catalogSubmissionStatusPendingReview || sub.Status == catalogSubmissionStatusChangesRequested
	if errors.Is(err, errCatalogSubmissionNotFound) || errors.Is(err, errCatalogSubmissionState) {
		view.IsOutdated = active
		return view, nil
	}
	if err != nil {
		return view, err
	}
	view.Current, view.TargetAvailable = current, true
	view.IsOutdated = active && !reflect.DeepEqual(current, proposal.Before)
	return view, nil
}

func applyCatalogMetadataUpdate(ctx context.Context, repos domainRepositories, sub catalogSubmission) (catalogMetadataUpdate, error) {
	proposal, item, err := catalogMetadataUpdateReviewTarget(ctx, repos, sub)
	if err != nil {
		return proposal, err
	}
	switch item := item.(type) {
	case author:
		err = repos.authors.Update(ctx, item)
	case album:
		err = repos.catalog.UpdateAlbum(ctx, &item)
	}
	return proposal, err
}

// submitMCPMetadataUpdate creates a proposal or corrects an owned proposal
// inside the same transaction that records the MCP request receipt.
func (s *mcpService) submitMCPMetadataUpdate(ctx context.Context, repos domainRepositories, userID int64, kind string, args map[string]json.RawMessage, correction bool) (catalogSubmissionResponse, error) {
	var result catalogSubmissionResponse
	var sub catalogSubmission
	var proposal catalogMetadataUpdate
	fields := maps.Clone(args)
	delete(fields, "requestId")
	if correction {
		id := argID(fields, "submissionId")
		existing, found, err := repos.submissions.FindSubmissionByID(ctx, id)
		if err != nil {
			return result, err
		}
		if !found || existing.EntityType != kind {
			return result, errCatalogSubmissionNotFound
		}
		if err := validateSubmissionOwner(existing, userID); err != nil {
			return result, err
		}
		if existing.Revision != argID(fields, "expectedRevision") {
			return result, errMCPStaleRevision
		}
		if err := validateSubmissionEditable(existing); err != nil {
			return result, err
		}
		sub = existing
		proposal, err = decodeCatalogMetadataUpdate(sub)
		if err != nil {
			return result, err
		}
		delete(fields, "submissionId")
		delete(fields, "expectedRevision")
	} else {
		idField := strings.TrimSuffix(kind, "_update") + "Id"
		proposal.EntityID = argID(fields, idField)
		if proposal.EntityID < 1 {
			return result, mcpInvalid(idField, "must be a positive entity ID")
		}
		delete(fields, idField)
	}
	item, current, err := publishedMetadataUpdateTarget(ctx, repos, kind, proposal.EntityID)
	if err != nil {
		return result, err
	}
	if correction {
		var refresh bool
		if raw, supplied := fields["refreshBaseline"]; supplied {
			if string(raw) == "null" || json.Unmarshal(raw, &refresh) != nil {
				return result, mcpInvalid("refreshBaseline", "must be a boolean")
			}
			delete(fields, "refreshBaseline")
		}
		if !reflect.DeepEqual(current, proposal.Before) {
			if !refresh {
				return result, fmt.Errorf("%w: published metadata changed; inspect current and set refreshBaseline=true", errCatalogSubmissionDependency)
			}
			rebased := maps.Clone(current)
			for _, field := range proposal.ChangedFields {
				rebased[field] = proposal.After[field]
			}
			proposal.Before, proposal.After = current, rebased
		}
	} else {
		proposal.Before, proposal.After = current, current
	}
	if raw, ok := fields["reason"]; ok {
		if string(raw) == "null" || json.Unmarshal(raw, &proposal.Reason) != nil || utf8.RuneCountInString(proposal.Reason) > 1000 {
			return result, mcpInvalid("reason", "must be a string of at most 1000 characters")
		}
		proposal.Reason = strings.TrimSpace(proposal.Reason)
		delete(fields, "reason")
	}
	for key, raw := range fields {
		_, editable := current[key]
		image := key == "photoUploadTokens" && kind == catalogSubmissionEntityAuthorUpdate ||
			key == "coverUploadToken" && kind == catalogSubmissionEntityAlbumUpdate
		if (!editable && !image) || key == "photos" || key == "coverImagePath" {
			return result, mcpInvalid(key, "field cannot be edited by this tool")
		}
		if string(raw) == "null" && key != "coverUploadToken" {
			return result, mcpInvalid(key, "omit the field to preserve its current value")
		}
	}
	tokens, _, err := s.resolveMCPImages(ctx, repos, userID, fields)
	if err != nil {
		return result, err
	}
	patch := maps.Clone(proposal.After)
	for key, raw := range fields {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return result, mcpInvalid(key, err.Error())
		}
		patch[key] = value
	}
	updated, err := updatedCatalogMetadata(ctx, repos, item, patch)
	if err != nil {
		return result, err
	}
	proposal.After, err = catalogMetadataSnapshot(updated)
	if err != nil {
		return result, err
	}
	proposal.ChangedFields = nil
	for key, value := range proposal.After {
		if !reflect.DeepEqual(proposal.Before[key], value) {
			proposal.ChangedFields = append(proposal.ChangedFields, key)
		}
	}
	slices.Sort(proposal.ChangedFields)
	if len(proposal.ChangedFields) == 0 {
		return result, mcpInvalid("arguments", "the proposal must change at least one editable field")
	}
	if correction {
		if err := updateSubmissionSnapshot(ctx, repos, &sub, proposal, &result); err != nil {
			return result, err
		}
	} else {
		sub, err = newCatalogSubmission(kind, proposal.EntityID, userID, proposal, time.Now().UTC())
		if err != nil {
			return result, err
		}
		sub, err = repos.submissions.InsertSubmission(ctx, sub)
		if errors.Is(err, errRepositoryConflict) {
			return result, fmt.Errorf("%w: an active update proposal already exists for this entry", errCatalogSubmissionState)
		}
		if err != nil {
			return result, err
		}
		result.catalogSubmission = sub
	}
	for _, token := range tokens {
		if err := repos.mcp.ClaimMCPUpload(ctx, userID, token, sub.ID); err != nil {
			return result, err
		}
	}
	return result, nil
}
