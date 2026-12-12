package main

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/mail"
	"time"
)

//go:embed privacy-policy-template.md
var initialPrivacyPolicyMarkdown string

const initialPrivacyPolicyVersion = 1

var (
	errNoActivePrivacyPolicy            = errors.New("no active privacy policy")
	errPrivacyPolicyOrder               = errors.New("effectiveDate must be later than the last submitted policy's effective date")
	errInitialPrivacyContactUnavailable = errors.New("privacyPolicyContactEmail can only be set for the initial policy during first admin registration")
)

type privacyPolicyVersionMismatch struct {
	activeVersion int64
}

func (e privacyPolicyVersionMismatch) Error() string {
	return "the active privacy policy must be accepted"
}

type privacyPolicyVersion struct {
	Version      int64     `json:"version"`
	EffectiveAt  time.Time `json:"effectiveAt"`
	PublishedAt  time.Time `json:"publishedAt"`
	ContactEmail string    `json:"contactEmail,omitempty"`
	PublicURL    string    `json:"publicUrl"`
}

type privacyPolicy struct {
	privacyPolicyVersion
	Markdown string `json:"markdown"`
}

func migratePrivacyPolicies(ctx context.Context, tx *sql.Tx) error {
	statements := []string{
		`CREATE TABLE privacy_policies (
			version INTEGER PRIMARY KEY,
			effective_at INTEGER NOT NULL UNIQUE,
			published_at INTEGER NOT NULL,
			contact_email TEXT NOT NULL,
			markdown TEXT NOT NULL
		)`,
		`CREATE TABLE privacy_policy_acceptances (
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			policy_version INTEGER NOT NULL REFERENCES privacy_policies(version),
			accepted_at INTEGER NOT NULL,
			PRIMARY KEY (user_id, policy_version)
		)`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, `INSERT INTO privacy_policies
		(version, effective_at, published_at, contact_email, markdown) VALUES (?, ?, ?, '', ?)`,
		initialPrivacyPolicyVersion, now.UnixMilli(), now.UnixMilli(), initialPrivacyPolicyMarkdown); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO permissions (code, description, created_at) VALUES (?, ?, ?)`,
		permissionPrivacyPolicyManage, "View and publish server privacy policy versions", formatSQLiteTime(now)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO role_permissions (role_id, permission_id)
		SELECT roles.id, permissions.id FROM roles CROSS JOIN permissions
		WHERE roles.name = 'admin' AND permissions.code = ?`, permissionPrivacyPolicyManage)
	return err
}

func scanPrivacyPolicyVersion(row rowScanner, item *privacyPolicyVersion, more ...any) error {
	var effectiveAt, publishedAt int64
	fields := []any{&item.Version, &effectiveAt, &publishedAt, &item.ContactEmail}
	if err := row.Scan(append(fields, more...)...); err != nil {
		return err
	}
	item.EffectiveAt = time.UnixMilli(effectiveAt).UTC()
	item.PublishedAt = time.UnixMilli(publishedAt).UTC()
	item.PublicURL = fmt.Sprintf("/privacy-policy/%d", item.Version)
	return nil
}

func (r *sqliteRepositories) privacyPolicyVersions(ctx context.Context) (_ []privacyPolicyVersion, returnErr error) {
	rows, err := r.q.QueryContext(ctx, `SELECT version, effective_at, published_at, contact_email
		FROM privacy_policies ORDER BY version DESC`)
	if err != nil {
		return nil, translateSQLiteError(err)
	}
	defer joinRowsCloseError(&returnErr, rows, "list privacy policies")
	items := make([]privacyPolicyVersion, 0)
	for rows.Next() {
		var item privacyPolicyVersion
		if err := scanPrivacyPolicyVersion(rows, &item); err != nil {
			return nil, translateSQLiteError(err)
		}
		items = append(items, item)
	}
	return items, translateSQLiteError(rows.Err())
}

func (r *sqliteRepositories) findPrivacyPolicy(ctx context.Context, version int64) (privacyPolicy, error) {
	var item privacyPolicy
	row := r.q.QueryRowContext(ctx, `SELECT version, effective_at, published_at, contact_email, markdown
		FROM privacy_policies WHERE version = ?`, version)
	err := scanPrivacyPolicyVersion(row, &item.privacyPolicyVersion, &item.Markdown)
	if errors.Is(err, sql.ErrNoRows) {
		return item, errRepositoryNotFound
	}
	return item, translateSQLiteError(err)
}

func (r *sqliteRepositories) activePrivacyPolicy(ctx context.Context, userID int64, now time.Time) (int64, *time.Time, error) {
	var version int64
	var acceptedAt sql.NullInt64
	err := r.q.QueryRowContext(ctx, `SELECT policy.version, acceptance.accepted_at
		FROM privacy_policies AS policy
		LEFT JOIN privacy_policy_acceptances AS acceptance
			ON acceptance.policy_version = policy.version AND acceptance.user_id = ?
		WHERE policy.effective_at <= ?
		ORDER BY policy.effective_at DESC LIMIT 1`, userID, now.UnixMilli()).Scan(&version, &acceptedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, nil, errNoActivePrivacyPolicy
	case err != nil:
		return 0, nil, translateSQLiteError(err)
	case acceptedAt.Valid:
		accepted := time.UnixMilli(acceptedAt.Int64).UTC()
		return version, &accepted, nil
	default:
		return version, nil, nil
	}
}

func (r *sqliteRepositories) publishPrivacyPolicy(ctx context.Context, item *privacyPolicy) error {
	// Compare and insert in one write statement so concurrent publishers cannot
	// submit dates out of order.
	row := r.q.QueryRowContext(ctx, `INSERT INTO privacy_policies (effective_at, published_at, contact_email, markdown)
		SELECT ?, ?, ?, ? WHERE ? > (SELECT MAX(effective_at) FROM privacy_policies)
		RETURNING version, effective_at, published_at, contact_email`,
		item.EffectiveAt.UnixMilli(), item.PublishedAt.UnixMilli(), item.ContactEmail, item.Markdown,
		item.EffectiveAt.UnixMilli())
	err := scanPrivacyPolicyVersion(row, &item.privacyPolicyVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return errPrivacyPolicyOrder
	}
	return translateSQLiteError(err)
}

func (r *sqliteRepositories) requirePrivacyPolicyVersion(ctx context.Context, version int64, now time.Time) error {
	active, _, err := r.activePrivacyPolicy(ctx, 0, now)
	if err == nil && active != version {
		return privacyPolicyVersionMismatch{activeVersion: active}
	}
	return err
}

func (r *sqliteRepositories) recordPrivacyPolicyAcceptance(ctx context.Context, userID, version int64, now time.Time) error {
	_, err := r.q.ExecContext(ctx, `INSERT INTO privacy_policy_acceptances (user_id, policy_version, accepted_at)
		VALUES (?, ?, ?) ON CONFLICT (user_id, policy_version) DO NOTHING`, userID, version, now.UnixMilli())
	return translateSQLiteError(err)
}

func (r *sqliteRepositories) setInitialPrivacyContact(ctx context.Context, email string) error {
	result, err := r.q.ExecContext(ctx, `UPDATE privacy_policies SET contact_email = ?
		WHERE version = ? AND contact_email = ''`, email, initialPrivacyPolicyVersion)
	if err != nil {
		return translateSQLiteError(err)
	}
	err = requireAffected(result)
	if errors.Is(err, errRepositoryNotFound) {
		return errInitialPrivacyContactUnavailable
	}
	return err
}

func (s *trackStore) registerUser(ctx context.Context, email, passwordHash string, version int64, initialContact string) (user, error) {
	var item user
	err := s.withinStateTransactionContext(ctx, stateUsers|statePlaylists, func(state *domainState) error {
		now := time.Now().UTC()
		if err := state.repositories.privacy.requirePrivacyPolicyVersion(ctx, version, now); err != nil {
			return err
		}
		if initialContact != "" {
			if len(state.users) != 0 || version != initialPrivacyPolicyVersion {
				return errInitialPrivacyContactUnavailable
			}
			if err := state.repositories.privacy.setInitialPrivacyContact(ctx, initialContact); err != nil {
				return err
			}
		}
		var err error
		item, err = state.createUser(email, passwordHash)
		if err != nil {
			return err
		}
		return state.repositories.privacy.recordPrivacyPolicyAcceptance(ctx, item.ID, version, now)
	})
	return item, err
}

func validPrivacyContactEmail(value string) bool {
	address, err := mail.ParseAddress(value)
	return err == nil && address.Address == value
}
