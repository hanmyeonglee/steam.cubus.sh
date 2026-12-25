package web

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"steam.cubus.sh/internal/auth"
	"steam.cubus.sh/internal/models"
)

const (
	maxFormBodyBytes = 16 << 10

	// AuthShellCSP protects /login and /signup with strict CSP and zero inline scripts/styles.
	AuthShellCSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; font-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

	// AuthorizeCSP protects /oauth/authorize consent screens.
	// Deliberately omits form-action because Chromium enforces form-action across
	// HTTP 302/303 OAuth callback redirect chains (e.g. https://claude.ai or
	// http://127.0.0.1:<port>); default-src does not fall back to form-action.
	AuthorizeCSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; frame-src 'none'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"
)

type authUI struct {
	store           auth.Store
	sessions        *auth.SessionManager
	hasher          *auth.PasswordHasher
	oauth           *auth.OAuthServer
	templates       *template.Template
	cssVersion      string
	csrfProtect     *http.CrossOriginProtection
	loginIPLimit    *auth.Limiter
	loginUserLimit  *auth.Limiter
	signupIPLimit   *auth.Limiter
	signupUserLimit *auth.Limiter
}

func newAuthUI(deps Deps, cssVer string) *authUI {
	tmpl, err := template.ParseFS(staticFS, "templates/*.html")
	if err != nil {
		panic("failed to parse embedded auth templates: " + err.Error())
	}

	csrf := http.NewCrossOriginProtection()
	baseURL := strings.TrimRight(strings.TrimSpace(deps.PublicBaseURL), "/")
	if baseURL != "" {
		if err := csrf.AddTrustedOrigin(baseURL); err != nil {
			slog.Warn("failed to register PUBLIC_BASE_URL as trusted CSRF origin", "url", baseURL, "err", err)
		}
	}

	return &authUI{
		store:           deps.AuthStore,
		sessions:        deps.SessionManager,
		hasher:          deps.PasswordHasher,
		oauth:           deps.OAuthServer,
		templates:       tmpl,
		cssVersion:      cssVer,
		csrfProtect:     csrf,
		loginIPLimit:    auth.NewLimiter(15, 15),
		loginUserLimit:  auth.NewLimiter(8, 8),
		signupIPLimit:   auth.NewLimiter(5, 5),
		signupUserLimit: auth.NewLimiter(3, 3),
	}
}

func (a *authUI) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /login", a.handleLoginGet)
	mux.Handle("POST /login", a.csrfProtect.Handler(http.HandlerFunc(a.handleLoginPost)))
	mux.Handle("POST /logout", a.csrfProtect.Handler(http.HandlerFunc(a.handleLogoutPost)))
	mux.HandleFunc("GET /signup", a.handleSignupGet)
	mux.Handle("POST /signup", a.csrfProtect.Handler(http.HandlerFunc(a.handleSignupPost)))
	if a.oauth != nil {
		mux.HandleFunc("GET /oauth/authorize", a.handleAuthorizeGet)
		mux.Handle("POST /oauth/authorize", a.csrfProtect.Handler(http.HandlerFunc(a.handleAuthorizePost)))
	}
}

type loginViewData struct {
	CSRFToken string
	Next      string
	Username  string
	Error     string
	Notice    string
}

func (a *authUI) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", AuthShellCSP)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Cookie")

	nextPath := auth.SafeNextPath(r.URL.Query().Get("next"))
	if _, _, ok := a.sessions.Current(r.Context(), r); ok {
		http.Redirect(w, r, nextPath, http.StatusSeeOther)
		return
	}

	csrfTok, err := a.sessions.IssuePreLoginCSRF(w, r)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	a.renderTemplate(w, http.StatusOK, "login.html", loginViewData{
		CSRFToken: csrfTok,
		Next:      nextPath,
	})
}

func (a *authUI) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", AuthShellCSP)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Cookie")

	r.Body = http.MaxBytesReader(w, r.Body, maxFormBodyBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form submission", http.StatusBadRequest)
		return
	}

	nextPath := auth.SafeNextPath(r.PostForm.Get("next"))
	rawUser := strings.TrimSpace(r.PostForm.Get("username"))
	password := r.PostForm.Get("password")

	renderErr := func(status int, msg string) {
		csrfTok, _ := a.sessions.IssuePreLoginCSRF(w, r)
		a.renderTemplate(w, status, "login.html", loginViewData{
			CSRFToken: csrfTok,
			Next:      nextPath,
			Username:  rawUser,
			Error:     msg,
		})
	}

	if !a.sessions.VerifyPreLoginCSRF(r, r.PostForm.Get("csrf_token")) {
		renderErr(http.StatusForbidden, "Session verification expired. Please try again.")
		return
	}

	ipKey := auth.RateLimitIPKey(auth.ExtractClientIP(r))
	userKey := strings.ToLower(rawUser)
	if userKey == "" {
		userKey = "_"
	}
	if !a.loginIPLimit.Allow(ipKey) || !a.loginUserLimit.Allow(ipKey+":"+userKey) {
		w.Header().Set("Retry-After", "60")
		renderErr(http.StatusTooManyRequests, "Too many sign-in attempts. Please wait a minute and try again.")
		return
	}

	const genericAuthErr = "Invalid username or password, or account pending approval."

	normUser, err := models.NormalizeUsername(rawUser)
	if err != nil {
		if dummyErr := a.hasher.VerifyDummy(r.Context(), password); errors.Is(dummyErr, auth.ErrHasherBusy) {
			w.Header().Set("Retry-After", "2")
			renderErr(http.StatusServiceUnavailable, "Authentication service is busy. Please try again shortly.")
			return
		}
		renderErr(http.StatusUnauthorized, genericAuthErr)
		return
	}

	u, err := a.store.GetUserByUsername(r.Context(), normUser)
	if err != nil || u.Status != models.UserStatusActive {
		if dummyErr := a.hasher.VerifyDummy(r.Context(), password); errors.Is(dummyErr, auth.ErrHasherBusy) {
			w.Header().Set("Retry-After", "2")
			renderErr(http.StatusServiceUnavailable, "Authentication service is busy. Please try again shortly.")
			return
		}
		renderErr(http.StatusUnauthorized, genericAuthErr)
		return
	}

	matched, err := a.hasher.Verify(r.Context(), password, u.PasswordHash)
	if errors.Is(err, auth.ErrHasherBusy) {
		w.Header().Set("Retry-After", "2")
		renderErr(http.StatusServiceUnavailable, "Authentication service is busy. Please try again shortly.")
		return
	}
	if err != nil || !matched {
		renderErr(http.StatusUnauthorized, genericAuthErr)
		return
	}

	// Rotate any pre-existing session in DB without emitting duplicate Set-Cookie headers (RFC 6265 §4.1.1).
	a.sessions.DeleteCurrentSession(r.Context(), r)
	if _, err := a.sessions.Create(r.Context(), w, u.ID); err != nil {
		if errors.Is(err, models.ErrUserInactive) {
			renderErr(http.StatusUnauthorized, genericAuthErr)
			return
		}
		slog.Error("create user session failed", "err", err)
		renderErr(http.StatusInternalServerError, "Failed to establish session.")
		return
	}
	http.Redirect(w, r, nextPath, http.StatusSeeOther)
}

func (a *authUI) handleLogoutPost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", AuthShellCSP)
	w.Header().Set("Cache-Control", "private, no-store")

	sess, _, ok := a.sessions.Current(r.Context(), r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBodyBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form submission", http.StatusBadRequest)
		return
	}
	if !auth.VerifyCSRFToken(sess.CSRFToken, r.PostForm.Get("csrf_token")) {
		http.Error(w, "Invalid CSRF token", http.StatusForbidden)
		return
	}
	a.sessions.Destroy(r.Context(), w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

type signupViewData struct {
	CSRFToken string
	Username  string
	Error     string
	Notice    string
}

func (a *authUI) handleSignupGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", AuthShellCSP)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Cookie")

	csrfTok, err := a.sessions.IssuePreLoginCSRF(w, r)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	a.renderTemplate(w, http.StatusOK, "signup.html", signupViewData{CSRFToken: csrfTok})
}

func (a *authUI) handleSignupPost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", AuthShellCSP)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Cookie")

	r.Body = http.MaxBytesReader(w, r.Body, maxFormBodyBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form submission", http.StatusBadRequest)
		return
	}

	rawUser := strings.TrimSpace(r.PostForm.Get("username"))
	password := r.PostForm.Get("password")

	renderPage := func(status int, errMsg, noticeMsg string) {
		csrfTok, _ := a.sessions.IssuePreLoginCSRF(w, r)
		userVal := rawUser
		if noticeMsg != "" {
			userVal = ""
		}
		a.renderTemplate(w, status, "signup.html", signupViewData{
			CSRFToken: csrfTok,
			Username:  userVal,
			Error:     errMsg,
			Notice:    noticeMsg,
		})
	}

	if !a.sessions.VerifyPreLoginCSRF(r, r.PostForm.Get("csrf_token")) {
		renderPage(http.StatusForbidden, "Session verification expired. Please try again.", "")
		return
	}

	ipKey := auth.RateLimitIPKey(auth.ExtractClientIP(r))
	userKey := strings.ToLower(rawUser)
	if userKey == "" {
		userKey = "_"
	}
	if !a.signupIPLimit.Allow(ipKey) || !a.signupUserLimit.Allow(ipKey+":"+userKey) {
		w.Header().Set("Retry-After", "60")
		renderPage(http.StatusTooManyRequests, "Too many account requests. Please wait a minute.", "")
		return
	}

	normUser, err := models.NormalizeUsername(rawUser)
	if err != nil {
		renderPage(http.StatusBadRequest, "Username must be 3-64 characters using lowercase letters, numbers, '.', '_', or '-'.", "")
		return
	}

	hash, err := a.hasher.Hash(r.Context(), password)
	if errors.Is(err, auth.ErrPasswordTooShort) || errors.Is(err, auth.ErrPasswordTooLong) {
		renderPage(http.StatusBadRequest, fmt.Sprintf("Password must be between %d and %d bytes.", auth.MinPasswordBytes, auth.MaxPasswordBytes), "")
		return
	}
	if errors.Is(err, auth.ErrHasherBusy) {
		w.Header().Set("Retry-After", "2")
		renderPage(http.StatusServiceUnavailable, "Service is busy. Please try again shortly.", "")
		return
	}
	if err != nil {
		renderPage(http.StatusInternalServerError, "Failed to process account request.", "")
		return
	}

	_, err = a.store.CreateUser(r.Context(), normUser, hash, models.UserStatusPending)
	if err != nil && !errors.Is(err, models.ErrConflict) {
		slog.Error("create pending user failed", "err", err)
		renderPage(http.StatusInternalServerError, "Failed to create account request.", "")
		return
	}

	// Uniform response on success and username conflict to prevent username enumeration.
	renderPage(http.StatusOK, "", "Account request submitted. An administrator must approve your account before you can sign in.")
}

type scopeOption struct {
	Name        string
	Description string
	Required    bool
}

type consentViewData struct {
	User           models.User
	CSRFToken      string
	ClientID       string
	ClientName     string
	RedirectURI    string
	CodeChallenge  string
	State          string
	RequestedScope string
	Resource       string
	ScopeOptions   []scopeOption
	Error          string
}

func (a *authUI) handleAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", AuthorizeCSP)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Cookie")

	authReq, err := a.oauth.ValidateAuthorizeParams(r, r.URL.Query())
	if err != nil {
		a.handleAuthorizeValidationErr(w, r, err)
		return
	}

	sess, u, ok := a.sessions.Current(r.Context(), r)
	if !ok {
		loginURL := "/login?next=" + url.QueryEscape(r.URL.RequestURI())
		http.Redirect(w, r, loginURL, http.StatusFound)
		return
	}

	a.renderTemplate(w, http.StatusOK, "consent.html", buildConsentViewData(u, sess.CSRFToken, authReq, ""))
}

func (a *authUI) handleAuthorizePost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", AuthorizeCSP)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Cookie")

	sess, u, ok := a.sessions.Current(r.Context(), r)
	if !ok {
		http.Error(w, "Authentication required", http.StatusUnauthorized)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxFormBodyBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form submission", http.StatusBadRequest)
		return
	}
	if !auth.VerifyCSRFToken(sess.CSRFToken, r.PostForm.Get("csrf_token")) {
		http.Error(w, "Invalid CSRF token", http.StatusForbidden)
		return
	}

	authReq, err := a.oauth.ValidateAuthorizeParams(r, r.PostForm)
	if err != nil {
		a.handleAuthorizeValidationErr(w, r, err)
		return
	}

	if r.PostForm.Get("decision") != "approve" {
		denyURL := auth.BuildRedirectURL(authReq.RedirectURI, map[string]string{
			"error":             "access_denied",
			"error_description": "user denied authorization",
			"state":             authReq.State,
		})
		http.Redirect(w, r, denyURL, http.StatusFound)
		return
	}

	var granted []string
	for _, sc := range r.PostForm["granted_scope"] {
		if slices.Contains(authReq.Scopes, sc) && !slices.Contains(granted, sc) {
			granted = append(granted, sc)
		}
	}
	if len(granted) == 0 {
		a.renderTemplate(w, http.StatusBadRequest, "consent.html", buildConsentViewData(u, sess.CSRFToken, authReq, "Select at least one permission to approve."))
		return
	}

	redirectURL, err := a.oauth.IssueAuthorizationCode(r, authReq, u.ID, granted)
	if err != nil {
		slog.Error("issue oauth authorization code failed", "err", err)
		errURL := auth.BuildRedirectURL(authReq.RedirectURI, map[string]string{
			"error":             "server_error",
			"error_description": "failed to issue authorization code",
			"state":             authReq.State,
		})
		http.Redirect(w, r, errURL, http.StatusFound)
		return
	}

	http.Redirect(w, r, redirectURL, http.StatusFound)
}

func (a *authUI) handleAuthorizeValidationErr(w http.ResponseWriter, r *http.Request, err error) {
	var authErr *auth.AuthorizeError
	if errors.As(err, &authErr) {
		target := auth.BuildRedirectURL(authErr.RedirectURI, map[string]string{
			"error":             authErr.Code,
			"error_description": authErr.Description,
			"state":             authErr.State,
		})
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	// Invalid client_id or redirect_uri MUST return HTTP 400 directly and NEVER redirect.
	http.Error(w, "Invalid OAuth authorization request: "+err.Error(), http.StatusBadRequest)
}

func buildConsentViewData(u models.User, csrfToken string, req auth.AuthorizeRequest, errMsg string) consentViewData {
	opts := make([]scopeOption, 0, len(req.Scopes))
	for _, sc := range req.Scopes {
		switch sc {
		case auth.ScopeRead:
			opts = append(opts, scopeOption{
				Name:        sc,
				Description: "Search Steam catalog, inspect visuals, and read title details via MCP",
				Required:    true,
			})
		}
	}
	return consentViewData{
		User:           u,
		CSRFToken:      csrfToken,
		ClientID:       req.Client.ClientID,
		ClientName:     req.Client.ClientName,
		RedirectURI:    req.RedirectURI,
		CodeChallenge:  req.CodeChallenge,
		State:          req.State,
		RequestedScope: req.Scope,
		Resource:       req.Resource,
		ScopeOptions:   opts,
		Error:          errMsg,
	}
}

func (a *authUI) renderTemplate(w http.ResponseWriter, status int, name string, data any) {
	var buf bytes.Buffer
	if err := a.templates.ExecuteTemplate(&buf, name, data); err != nil {
		slog.Error("render auth template failed", "template", name, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	out := buf.Bytes()
	if a.cssVersion != "" {
		out = bytes.ReplaceAll(out, []byte(`href="/static/styles.css"`), []byte(`href="/static/styles.css?v=`+a.cssVersion+`"`))
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(out)
}
