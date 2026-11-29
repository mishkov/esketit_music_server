package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAccountDeletionLifecycle(t *testing.T) {
	store := newTestTrackStore(t)
	password := "test-password"
	hash, err := hashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	createUser := func(email string) user {
		t.Helper()
		account, err := store.createUser(email, hash)
		if err != nil {
			t.Fatal(err)
		}
		return account
	}
	admin := createUser("admin@example.com")
	listener := createUser("listener@example.com")
	other := createUser("other@example.com")
	auth := newAuthManager([]byte("account-deletion-tests-secret"), time.Hour, time.Hour)
	mux := http.NewServeMux()
	accountDeletionService{store: store}.registerRoutes(mux, auth)
	mux.Handle("GET /api/auth/me", requireAuth(auth, store, meHandler(store)))
	mux.HandleFunc("POST /api/auth/refresh", refreshHandler(store, auth))
	token := func(id int64) string {
		t.Helper()
		value, _, err := auth.createAccessToken(id)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	call := func(method, path, access, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if access != "" {
			req.Header.Set("Authorization", "Bearer "+access)
		}
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, req)
		if recorder.Code != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, recorder.Code, want, recorder.Body.String())
		}
		return recorder
	}

	const start = "/api/auth/account-deletion"
	const receipts = "/api/auth/account-deletion/status"
	const queue = "/api/account-deletion-requests"
	receipt, err := randomToken(32)
	if err != nil {
		t.Fatal(err)
	}
	request := fmt.Sprintf(`{"password":%q,"receipt":%q}`, password, receipt)
	statusRequest := fmt.Sprintf(`{"receipt":%q}`, receipt)
	adminToken, listenerToken := token(admin.ID), token(listener.ID)
	call(http.MethodPost, start, adminToken, request, http.StatusConflict)
	call(http.MethodGet, "/api/auth/me", adminToken, "", http.StatusOK)
	call(http.MethodPost, receipts, "", statusRequest, http.StatusNotFound)
	call(http.MethodPost, start, listenerToken, fmt.Sprintf(`{"password":"wrong","receipt":%q}`, receipt), http.StatusForbidden)

	published, err := store.createAuthorSubmission(listener.ID, upsertAuthorRequest{CurrentName: "Published artist"})
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.acquireCatalogReviewLease(admin.ID, listener.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.approveCatalogSubmission(admin.ID, published.ID, lease.LeaseToken); err != nil {
		t.Fatal(err)
	}
	private, err := store.createAuthorSubmission(listener.ID, upsertAuthorRequest{CurrentName: "Private artist"})
	if err != nil {
		t.Fatal(err)
	}
	_, refreshToken, err := store.createRefreshSession(listener.ID, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.db.Exec(`INSERT INTO analytics_events
		(event_id, user_id, client_id, session_id, event_type, metadata_json, client_time, received_at, platform, app_version)
		VALUES ('event-1', ?, 'client', 'session', 'test', '{}', '2026-01-01', '2026-01-01', 'test', 'test')`, listener.ID)
	if err != nil {
		t.Fatal(err)
	}

	call(http.MethodPost, start, listenerToken, request, http.StatusAccepted)
	call(http.MethodGet, "/api/auth/me", listenerToken, "", http.StatusUnauthorized)
	call(http.MethodPost, "/api/auth/refresh", "", fmt.Sprintf(`{"refreshToken":%q}`, refreshToken), http.StatusUnauthorized)
	call(http.MethodGet, queue, token(other.ID), "", http.StatusForbidden)
	call(http.MethodPost, receipts, "", statusRequest, http.StatusAccepted)
	if _, err := store.db.Exec(`INSERT INTO analytics_events
		(event_id, user_id, client_id, session_id, event_type, metadata_json, client_time, received_at, platform, app_version)
		VALUES ('event-2', ?, 'client', 'session', 'test', '{}', '2026-01-01', '2026-01-01', 'test', 'test')`, listener.ID); err != nil {
		t.Fatal(err)
	}
	// A restart must preserve the request and must not recreate erased system playlists.
	if err := runSQLiteStartupRepairs(context.Background(), store.db); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"playlists", "refresh_sessions", "analytics_events", "user_roles"} {
		var count int
		if err := store.db.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE user_id = ?", listener.ID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s count = %d, err = %v", table, count, err)
		}
	}
	newAccount := createUser(listener.Email)
	if newAccount.ID == listener.ID {
		t.Fatal("signup reused the deleted account")
	}
	if _, found, err := store.authorRepository.FindByID(context.Background(), private.EntityID); !found || err != nil {
		t.Fatalf("private contribution removed before manager reviewed it: %v", err)
	}
	if got := optionalUserIDFromRequest(authorizedDeletionTestRequest(listenerToken), auth, store); got != 0 {
		t.Fatal("deleted user retained access through an optional-auth route")
	}

	response := call(http.MethodGet, queue, adminToken, "", http.StatusOK)
	var items []accountDeletionRequest
	if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil || len(items) != 1 || len(items[0].Submissions) != 2 {
		t.Fatalf("queue = %s, err = %v", response.Body.String(), err)
	}
	if strings.Contains(response.Body.String(), listener.Email) || strings.Contains(response.Body.String(), receipt) {
		t.Fatal("manager queue leaked account credentials or the private receipt")
	}
	complete := fmt.Sprintf("%s/%d/complete", queue, items[0].ID)
	call(http.MethodPost, complete, adminToken, `{}`, http.StatusConflict)
	if _, err := store.deleteAuthor(published.EntityID); err != nil {
		t.Fatal(err)
	}
	call(http.MethodPost, complete, adminToken, `{"publishedContributionsResolved":true}`, http.StatusOK)
	call(http.MethodPost, complete, adminToken, `{"publishedContributionsResolved":true}`, http.StatusOK)
	call(http.MethodPost, receipts, "", statusRequest, http.StatusOK)
	if _, found, err := store.authorRepository.FindByID(context.Background(), private.EntityID); found || err != nil {
		t.Fatalf("private contribution survived completion: found = %t, err = %v", found, err)
	}
	var count int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM users WHERE id = ?", listener.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("account survived completion: count = %d, err = %v", count, err)
	}
}

func authorizedDeletionTestRequest(token string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/tracks", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}
