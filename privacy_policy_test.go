package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPrivacyPolicyConsentAndDeletion(t *testing.T) {
	server := newPrivacyPolicyTestServer(t)
	const registration = `{"email":"new@example.com","password":"testing-password","privacyPolicyContactEmail":"privacy@example.com"}`
	guestPolicy := server.call(http.MethodGet, "/api/privacy-policy", "", "", "", http.StatusOK)
	if !strings.Contains(guestPolicy.Body.String(), `"acceptedAt":null`) ||
		strings.Contains(guestPolicy.Body.String(), `"contactEmail"`) {
		t.Fatalf("guest policy = %s", guestPolicy.Body)
	}
	server.call(http.MethodGet, "/api/songs/example.mp3", "", "", "", http.StatusPreconditionRequired)
	server.call(http.MethodGet, "/api/songs/example.mp3", "", "1", "", http.StatusNoContent)
	server.call(http.MethodGet, "/api/songs/example.mp3", "", "invalid", "", http.StatusBadRequest)
	server.call(http.MethodPost, "/api/auth/register", "", "2", registration, http.StatusPreconditionRequired)
	server.call(http.MethodPost, "/api/auth/register", "", "1",
		strings.Replace(registration, "privacy@example.com", "invalid address", 1), http.StatusBadRequest)

	response := server.call(http.MethodPost, "/api/auth/register", "", "1", registration, http.StatusCreated)
	var registered authResponse
	if err := json.Unmarshal(response.Body.Bytes(), &registered); err != nil {
		t.Fatal(err)
	}
	server.call(http.MethodGet, "/api/auth/me", registered.AccessToken, "", "", http.StatusOK)
	server.call(http.MethodPost, "/api/auth/register", "", "1",
		`{"email":"another@example.com","password":"testing-password","privacyPolicyContactEmail":"another@example.com"}`,
		http.StatusConflict)
	policy := server.call(http.MethodGet, "/api/privacy-policy", "", "", "", http.StatusOK)
	if !strings.Contains(policy.Body.String(), `"contactEmail":"privacy@example.com"`) {
		t.Fatalf("initial contact was not saved: %s", policy.Body)
	}
	public := server.call(http.MethodGet, "/privacy-policy", "", "", "", http.StatusOK)
	if !strings.Contains(public.Body.String(), `href="mailto:privacy@example.com"`) {
		t.Fatalf("initial contact is missing from public policy: %s", public.Body)
	}

	const account = `{"email":"existing@example.com","password":"testing-password"}`
	passwordHash, err := hashPassword("testing-password")
	if err != nil {
		t.Fatal(err)
	}
	existing, err := server.store.createUser("existing@example.com", passwordHash)
	if err != nil {
		t.Fatal(err)
	}
	login := server.call(http.MethodPost, "/api/auth/login", "", "", account, http.StatusOK)
	var signedIn authResponse
	if err := json.Unmarshal(login.Body.Bytes(), &signedIn); err != nil {
		t.Fatal(err)
	}
	token := signedIn.AccessToken
	blocked := server.call(http.MethodGet, "/api/auth/me", token, "1", "", http.StatusPreconditionRequired)
	if !strings.Contains(blocked.Body.String(), `"code":"privacy_policy_acceptance_required"`) ||
		!strings.Contains(blocked.Body.String(), `"policyVersion":1`) {
		t.Fatalf("gate response = %s", blocked.Body)
	}
	server.call(http.MethodPost, "/api/privacy-policy/acceptance", token, "", `{"version":2}`, http.StatusConflict)
	server.call(http.MethodPost, "/api/privacy-policy/acceptance", token, "", `{"version":1}`, http.StatusNoContent)
	accepted := server.call(http.MethodGet, "/api/privacy-policy", token, "", "", http.StatusOK).Body.String()
	if strings.Contains(accepted, `"acceptedAt":null`) {
		t.Fatalf("no acceptance recorded: %s", accepted)
	}
	server.call(http.MethodPost, "/api/privacy-policy/acceptance", token, "", `{"version":1}`, http.StatusNoContent)
	if got := server.call(http.MethodGet, "/api/privacy-policy", token, "", "", http.StatusOK).Body.String(); got != accepted {
		t.Fatalf("acceptance retry changed policy response: %s", got)
	}
	server.call(http.MethodGet, "/api/auth/me", token, "", "", http.StatusOK)

	// Once a new version activates, a signed-in listener can still delete their account.
	server.insertActiveVersion()
	server.call(http.MethodGet, "/api/auth/me", token, "", "", http.StatusPreconditionRequired)
	server.call(http.MethodGet, "/api/songs/example.mp3", "", "1", "", http.StatusPreconditionRequired)
	server.call(http.MethodGet, "/api/songs/example.mp3", "", "2", "", http.StatusNoContent)
	refreshBody := fmt.Sprintf(`{"refreshToken":%q}`, signedIn.RefreshToken)
	server.call(http.MethodPost, "/api/auth/refresh", "", "", refreshBody, http.StatusOK)
	receipt, err := randomToken(32)
	if err != nil {
		t.Fatal(err)
	}
	server.call(http.MethodPost, "/api/auth/account-deletion", token, "",
		fmt.Sprintf(`{"password":"testing-password","receipt":%q}`, receipt), http.StatusOK)
	server.call(http.MethodPost, "/api/auth/account-deletion/status", "", "",
		fmt.Sprintf(`{"receipt":%q}`, receipt), http.StatusOK)
	var count int
	if err := server.store.db.QueryRow(`SELECT COUNT(*) FROM privacy_policy_acceptances WHERE user_id = ?`, existing.ID).
		Scan(&count); err != nil || count != 0 {
		t.Fatalf("acceptances remaining after deletion = %d, err = %v", count, err)
	}
}

func TestPrivacyPolicyMigrationLeavesExistingServersWithoutContact(t *testing.T) {
	ctx := context.Background()
	db, err := openSQLiteDB(filepath.Join(t.TempDir(), "legacy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	migrations := defaultSchemaMigrations()
	if err := runSQLiteMigrations(ctx, db, migrations[:18]); err != nil {
		t.Fatal(err)
	}
	if err := runSQLiteStartupRepairs(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := &trackStore{unitOfWork: &sqliteUnitOfWork{db: db}}
	if _, err := store.createUser("existing-admin@example.com", "hash"); err != nil {
		t.Fatal(err)
	}
	if err := runSQLiteMigrations(ctx, db, migrations); err != nil {
		t.Fatal(err)
	}
	repository := newDomainRepositories(db).privacy
	policy, err := repository.findPrivacyPolicy(ctx, initialPrivacyPolicyVersion)
	if err != nil || policy.ContactEmail != "" || policy.Markdown != initialPrivacyPolicyMarkdown {
		t.Fatalf("migrated policy = %#v, err = %v", policy, err)
	}
}

func TestPrivacyPolicyScheduleHistoryAndPublicRendering(t *testing.T) {
	server := newPrivacyPolicyTestServer(t)
	admin := server.createUserToken("admin@example.com")
	listener := server.createUserToken("listener@example.com")
	server.call(http.MethodGet, "/api/privacy-policies", listener, "", "", http.StatusForbidden)
	server.call(http.MethodGet, "/api/privacy-policies/1/download", "", "", "", http.StatusUnauthorized)
	server.call(http.MethodGet, "/api/privacy-policies/100", admin, "", "", http.StatusNotFound)
	server.call(http.MethodGet, "/privacy-policy/invalid", "", "", "", http.StatusBadRequest)

	const markdown = "# New policy\n\n**Terms**\n\n<script>hidden</script>\n"
	now := time.Now().UTC()
	publication := func(date, contact string) string {
		return fmt.Sprintf(`{"markdown":%q,"effectiveDate":%q,"contactEmail":%q}`, markdown, date, contact)
	}
	const history = "/api/privacy-policies"
	const contact = "contact&privacy@example.com"
	later := now.AddDate(0, 0, 3).Format(time.DateOnly)
	earlier := now.AddDate(0, 0, 2).Format(time.DateOnly)
	server.call(http.MethodPost, history, admin, "", publication(now.Format(time.DateOnly), contact), http.StatusBadRequest)
	server.call(http.MethodPost, history, admin, "", publication("tomorrow", contact), http.StatusBadRequest)
	server.call(http.MethodPost, history, admin, "", publication(later, ""), http.StatusBadRequest)
	server.call(http.MethodPost, history, admin, "", publication(later, contact), http.StatusCreated)
	server.call(http.MethodPost, history, admin, "", publication(later, contact), http.StatusConflict)
	server.call(http.MethodPost, history, admin, "", publication(earlier, contact), http.StatusConflict)
	server.call(http.MethodPost, history, admin, "", publication(now.AddDate(0, 0, 4).Format(time.DateOnly), contact), http.StatusCreated)

	var versions []privacyPolicyVersion
	response := server.call(http.MethodGet, history, admin, "", "", http.StatusOK)
	if err := json.Unmarshal(response.Body.Bytes(), &versions); err != nil ||
		len(versions) != 3 || versions[0].Version != 3 || versions[1].Version != 2 || versions[2].Version != 1 ||
		versions[1].PublicURL != "/privacy-policy/2" || versions[1].EffectiveAt.Format(time.RFC3339) != later+"T00:00:00Z" {
		t.Fatalf("history = %s, err = %v", response.Body, err)
	}
	detail := server.call(http.MethodGet, history+"/2", admin, "", "", http.StatusOK)
	var version privacyPolicy
	if err := json.Unmarshal(detail.Body.Bytes(), &version); err != nil || version.Markdown != markdown {
		t.Fatalf("detail = %s, err = %v", detail.Body, err)
	}
	download := server.call(http.MethodGet, history+"/2/download", admin, "", "", http.StatusOK)
	if download.Body.String() != markdown ||
		download.Header().Get("Content-Disposition") != `attachment; filename="privacy-policy-v2.md"` {
		t.Fatalf("download = %s, headers = %v", download.Body, download.Header())
	}
	latest := server.call(http.MethodGet, "/privacy-policy", "", "", "", http.StatusOK)
	if !strings.Contains(latest.Body.String(), "<h1>Privacy policy</h1>") || strings.Contains(latest.Body.String(), "New policy") {
		t.Fatalf("scheduled version replaced the active policy: %s", latest.Body)
	}
	public := server.call(http.MethodGet, version.PublicURL, "", "", "", http.StatusOK)
	if !strings.Contains(public.Body.String(), "<strong>Terms</strong>") ||
		!strings.Contains(public.Body.String(), `href="mailto:contact%26privacy@example.com"`) ||
		strings.Contains(public.Body.String(), "<script>") ||
		public.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("rendered public policy = %s", public.Body)
	}
}

type privacyPolicyTestServer struct {
	t       *testing.T
	store   *trackStore
	auth    *authManager
	handler http.Handler
}

func newPrivacyPolicyTestServer(t *testing.T) privacyPolicyTestServer {
	store := newTestTrackStore(t)
	auth := newAuthManager([]byte("privacy-policy-test-secret"), time.Hour, time.Hour)
	service := privacyPolicyHTTP{
		store: store, auth: auth, repository: newDomainRepositories(store.db).privacy,
	}
	mux := http.NewServeMux()
	service.registerRoutes(mux)
	accountDeletionService{store: store}.registerRoutes(mux, auth)
	mux.Handle("GET /api/auth/me", requireAuth(auth, store, meHandler(store)))
	mux.HandleFunc("POST /api/auth/register", registerHandler(store, auth))
	mux.HandleFunc("POST /api/auth/login", loginHandler(store, auth))
	mux.HandleFunc("POST /api/auth/refresh", refreshHandler(store, auth))
	mux.HandleFunc("GET /api/songs/example.mp3", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	return privacyPolicyTestServer{t, store, auth, service.protect(mux)}
}

func (s privacyPolicyTestServer) call(method, path, token, guestVersion, body string, status int) *httptest.ResponseRecorder {
	s.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if guestVersion != "" {
		request.Header.Set(privacyPolicyVersionHeader, guestVersion)
	}
	response := httptest.NewRecorder()
	s.handler.ServeHTTP(response, request)
	if response.Code != status {
		s.t.Fatalf("%s %s = %d, want %d: %s", method, path, response.Code, status, response.Body)
	}
	return response
}

func (s privacyPolicyTestServer) createUserToken(email string) string {
	s.t.Helper()
	item, err := s.store.createUser(email, "hash")
	if err != nil {
		s.t.Fatal(err)
	}
	token, _, err := s.auth.createAccessToken(item.ID)
	if err != nil {
		s.t.Fatal(err)
	}
	return token
}

func (s privacyPolicyTestServer) insertActiveVersion() {
	s.t.Helper()
	if _, err := s.store.db.Exec(`INSERT INTO privacy_policies (effective_at, published_at, contact_email, markdown)
		SELECT effective_at + 1, published_at, contact_email, ? FROM privacy_policies WHERE version = ?`,
		"# Updated policy", initialPrivacyPolicyVersion); err != nil {
		s.t.Fatal(err)
	}
}
