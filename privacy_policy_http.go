package main

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

const privacyPolicyVersionHeader = "X-Privacy-Policy-Version"

type privacyPolicyHTTP struct {
	store      *trackStore
	repository *sqliteRepositories
	auth       *authManager
}

func (service privacyPolicyHTTP) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/privacy-policy", service.current)
	mux.Handle("POST /api/privacy-policy/acceptance", requireAuth(service.auth, service.store, http.HandlerFunc(service.accept)))
	mux.Handle("GET /api/privacy-policies", service.manage(service.list))
	mux.Handle("POST /api/privacy-policies", service.manage(service.publish))
	mux.Handle("GET /api/privacy-policies/{version}", service.manage(service.detail))
	mux.Handle("GET /api/privacy-policies/{version}/download", service.manage(service.download))
	mux.HandleFunc("GET /privacy-policy", service.publicPage)
	mux.HandleFunc("GET /privacy-policy/{version}", service.publicPage)
}

func (service privacyPolicyHTTP) manage(handler http.HandlerFunc) http.Handler {
	return requirePermission(service.auth, service.store, permissionPrivacyPolicyManage, handler)
}

func privacyPolicyExempt(r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api/agent-internal" ||
		strings.HasPrefix(r.URL.Path, "/api/agent-internal/") {
		return true
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		switch r.URL.Path {
		case "/api/privacy-policy", "/api/privacy-policies", "/api/openapi.yaml", "/api/docs", "/api/redoc":
			return true
		}
		return strings.HasPrefix(r.URL.Path, "/api/privacy-policies/")
	case http.MethodPost:
		switch r.URL.Path {
		case "/api/privacy-policy/acceptance", "/api/privacy-policies", "/api/auth/login", "/api/auth/refresh",
			"/api/auth/logout", "/api/auth/account-deletion", "/api/auth/account-deletion/status", "/api/mcp/uploads":
			return true
		}
	}
	return false
}

func (service privacyPolicyHTTP) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if privacyPolicyExempt(r) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "private, no-cache")
		w.Header().Add("Vary", "Authorization, "+privacyPolicyVersionHeader)

		userID, ok := service.requestUser(w, r)
		if !ok {
			return
		}
		version, acceptedAt, err := service.repository.activePrivacyPolicy(r.Context(), userID, time.Now())
		if err != nil {
			writePrivacyPolicyError(w, r, err)
			return
		}
		if userID == 0 || (r.Method == http.MethodPost && r.URL.Path == "/api/auth/register") {
			guestVersion, ok := readPrivacyPolicyVersionHeader(w, r)
			if !ok {
				return
			}
			if guestVersion == version {
				next.ServeHTTP(w, r)
				return
			}
		} else if acceptedAt != nil {
			next.ServeHTTP(w, r)
			return
		}
		writePrivacyPolicyMismatch(w, version, false)
	})
}

func (service privacyPolicyHTTP) requestUser(w http.ResponseWriter, r *http.Request) (int64, bool) {
	userID, err := userIDFromOptionalAuthorization(r, service.auth, service.store)
	if errors.Is(err, errAuthenticationStorage) {
		writePrivacyPolicyError(w, r, err)
		return 0, false
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return 0, false
	}
	if userID == nil {
		return 0, true
	}
	return *userID, true
}

func readPrivacyPolicyVersionHeader(w http.ResponseWriter, r *http.Request) (int64, bool) {
	value := strings.TrimSpace(r.Header.Get(privacyPolicyVersionHeader))
	if value == "" {
		return 0, true
	}
	version, err := strconv.ParseInt(value, 10, 64)
	if err != nil || version < 1 {
		http.Error(w, privacyPolicyVersionHeader+" must be a positive integer", http.StatusBadRequest)
		return 0, false
	}
	return version, true
}

func writePrivacyPolicyMismatch(w http.ResponseWriter, activeVersion int64, staleAcceptance bool) {
	status := http.StatusPreconditionRequired
	code := "privacy_policy_acceptance_required"
	message := "Accept the current privacy policy before continuing."
	if staleAcceptance {
		status = http.StatusConflict
		code = "privacy_policy_version_changed"
		message = "The policy you tried to accept is not active. Read and accept the current privacy policy."
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, struct {
		Code          string `json:"code"`
		Message       string `json:"message"`
		PolicyVersion int64  `json:"policyVersion"`
	}{code, message, activeVersion})
}

func writePrivacyPolicyError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errRepositoryNotFound):
		http.Error(w, "privacy policy version not found", http.StatusNotFound)
	case errors.Is(err, errPrivacyPolicyOrder):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, errNoActivePrivacyPolicy):
		http.Error(w, "no active privacy policy is available", http.StatusServiceUnavailable)
	default:
		writeSentryInternalError(w, r, err, "failed to process privacy policy request", "database", "privacy_policy")
	}
}

func (service privacyPolicyHTTP) current(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	userID, ok := service.requestUser(w, r)
	if !ok {
		return
	}
	version, acceptedAt, err := service.repository.activePrivacyPolicy(r.Context(), userID, time.Now())
	if err != nil {
		writePrivacyPolicyError(w, r, err)
		return
	}
	item, err := service.repository.findPrivacyPolicy(r.Context(), version)
	if err != nil {
		writePrivacyPolicyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		privacyPolicy
		AcceptedAt *time.Time `json:"acceptedAt"`
	}{item, acceptedAt})
}

func (service privacyPolicyHTTP) accept(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Version int64 `json:"version"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeRequestDecodeError(w, err)
		return
	}
	if request.Version < 1 {
		http.Error(w, "version must be a positive integer", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	userID, _ := userIDFromContext(ctx)
	err := service.store.unitOfWork.WithinTransaction(ctx, func(repositories domainRepositories) error {
		_, active, err := repositories.users.FindByID(ctx, userID)
		if err != nil {
			return err
		}
		if !active {
			return errInvalidCredentials
		}
		now := time.Now().UTC()
		if err := repositories.privacy.requirePrivacyPolicyVersion(ctx, request.Version, now); err != nil {
			return err
		}
		return repositories.privacy.recordPrivacyPolicyAcceptance(ctx, userID, request.Version, now)
	})
	var mismatch privacyPolicyVersionMismatch
	switch {
	case errors.As(err, &mismatch):
		writePrivacyPolicyMismatch(w, mismatch.activeVersion, true)
	case errors.Is(err, errInvalidCredentials):
		http.Error(w, "authentication required", http.StatusUnauthorized)
	case err != nil:
		writePrivacyPolicyError(w, r, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (service privacyPolicyHTTP) list(w http.ResponseWriter, r *http.Request) {
	items, err := service.repository.privacyPolicyVersions(r.Context())
	if err != nil {
		writePrivacyPolicyError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, items)
}

func (service privacyPolicyHTTP) publish(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Markdown      string `json:"markdown"`
		EffectiveDate string `json:"effectiveDate"`
		ContactEmail  string `json:"contactEmail"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeRequestDecodeError(w, err)
		return
	}
	if strings.TrimSpace(request.Markdown) == "" {
		http.Error(w, "markdown must not be empty", http.StatusBadRequest)
		return
	}
	contact := strings.TrimSpace(request.ContactEmail)
	if !validPrivacyContactEmail(contact) {
		http.Error(w, "contactEmail must be a valid email address", http.StatusBadRequest)
		return
	}
	effectiveAt, err := time.Parse(time.DateOnly, request.EffectiveDate)
	if err != nil || effectiveAt.Format(time.DateOnly) != request.EffectiveDate || effectiveAt.Year() < 1 {
		http.Error(w, "effectiveDate must be a valid date in YYYY-MM-DD format (UTC)", http.StatusBadRequest)
		return
	}
	now := time.Now().UTC()
	tomorrow := now.Truncate(24*time.Hour).AddDate(0, 0, 1)
	if effectiveAt.Before(tomorrow) {
		http.Error(w, "effectiveDate must be tomorrow or later in UTC", http.StatusBadRequest)
		return
	}
	item := privacyPolicy{
		privacyPolicyVersion: privacyPolicyVersion{
			EffectiveAt: effectiveAt, PublishedAt: now, ContactEmail: contact,
		},
		Markdown: request.Markdown,
	}
	if err := service.repository.publishPrivacyPolicy(r.Context(), &item); err != nil {
		writePrivacyPolicyError(w, r, err)
		return
	}
	w.Header().Set("Location", fmt.Sprintf("/api/privacy-policies/%d", item.Version))
	writeJSON(w, http.StatusCreated, item)
}

func (service privacyPolicyHTTP) findVersion(w http.ResponseWriter, r *http.Request) (privacyPolicy, bool) {
	version, err := strconv.ParseInt(r.PathValue("version"), 10, 64)
	if err != nil || version < 1 {
		http.Error(w, "privacy policy version must be a positive integer", http.StatusBadRequest)
		return privacyPolicy{}, false
	}
	item, err := service.repository.findPrivacyPolicy(r.Context(), version)
	if err != nil {
		writePrivacyPolicyError(w, r, err)
		return privacyPolicy{}, false
	}
	return item, true
}

func (service privacyPolicyHTTP) detail(w http.ResponseWriter, r *http.Request) {
	if item, ok := service.findVersion(w, r); ok {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, item)
	}
}

func (service privacyPolicyHTTP) download(w http.ResponseWriter, r *http.Request) {
	if item, ok := service.findVersion(w, r); ok {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="privacy-policy-v%d.md"`, item.Version))
		_, _ = fmt.Fprint(w, item.Markdown)
	}
}

var privacyPolicyMarkdownRenderer = goldmark.New(goldmark.WithExtensions(extension.GFM))

// RFC 6068 reserves these characters even though PathEscape leaves them intact.
var mailtoAddressEscaper = strings.NewReplacer("&", "%26", "=", "%3D")

var privacyPolicyPage = template.Must(template.New("privacy policy").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Privacy policy</title>
<style>
body { margin: 3rem auto; max-width: 46rem; padding: 0 1.25rem; font: 1rem/1.6 system-ui, sans-serif; }
pre { overflow: auto; }
</style>
</head>
<body><main>
<p>Version {{.Version}} · Effective <time datetime="{{.EffectiveDate}}">{{.EffectiveDate}}</time> (UTC)</p>
{{.Body}}
{{if .ContactEmail}}<p>Privacy contact <a href="{{.ContactURL}}">{{.ContactEmail}}</a></p>{{end}}
</main></body>
</html>`))

func (service privacyPolicyHTTP) publicPage(w http.ResponseWriter, r *http.Request) {
	var item privacyPolicy
	if r.PathValue("version") == "" {
		version, _, err := service.repository.activePrivacyPolicy(r.Context(), 0, time.Now())
		if err != nil {
			writePrivacyPolicyError(w, r, err)
			return
		}
		item, err = service.repository.findPrivacyPolicy(r.Context(), version)
		if err != nil {
			writePrivacyPolicyError(w, r, err)
			return
		}
	} else {
		var ok bool
		item, ok = service.findVersion(w, r)
		if !ok {
			return
		}
	}

	var body, page bytes.Buffer
	if err := privacyPolicyMarkdownRenderer.Convert([]byte(item.Markdown), &body); err != nil {
		writePrivacyPolicyError(w, r, err)
		return
	}
	data := struct {
		Version       int64
		EffectiveDate string
		ContactEmail  string
		ContactURL    string
		Body          template.HTML
	}{
		item.Version,
		item.EffectiveAt.Format(time.DateOnly),
		item.ContactEmail,
		"mailto:" + mailtoAddressEscaper.Replace(url.PathEscape(item.ContactEmail)),
		template.HTML(body.String()), // Goldmark's safe renderer suppresses raw HTML and unsafe URLs.
	}
	if err := privacyPolicyPage.Execute(&page, data); err != nil {
		writePrivacyPolicyError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodHead {
		_, _ = w.Write(page.Bytes())
	}
}
