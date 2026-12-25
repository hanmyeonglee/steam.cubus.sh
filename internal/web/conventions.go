package web

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"

	"steam.cubus.sh/internal/auth"
	"steam.cubus.sh/internal/mcp"
	"steam.cubus.sh/internal/search"
)

const defaultPublicBaseURL = "https://steam.cubus.sh"

func resolvePublicBaseURL(raw string) string {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		return defaultPublicBaseURL
	}
	return base
}

type sitemapURLSet struct {
	XMLName xml.Name     `xml:"urlset"`
	Xmlns   string       `xml:"xmlns,attr"`
	URLs    []sitemapURL `xml:"url"`
}

type sitemapURL struct {
	Loc string `xml:"loc"`
}

type webManifest struct {
	Name            string            `json:"name"`
	ShortName       string            `json:"short_name"`
	StartURL        string            `json:"start_url"`
	Display         string            `json:"display"`
	BackgroundColor string            `json:"background_color"`
	ThemeColor      string            `json:"theme_color"`
	Icons           []webManifestIcon `json:"icons"`
}

type webManifestIcon struct {
	Src   string `json:"src"`
	Sizes string `json:"sizes"`
	Type  string `json:"type"`
}

const serverCardSchemaURL = "https://static.modelcontextprotocol.io/schemas/v1/server-card.schema.json"

type mcpServerCard struct {
	Schema       string                    `json:"$schema"`
	Name         string                    `json:"name"`
	Version      string                    `json:"version"`
	Title        string                    `json:"title"`
	Description  string                    `json:"description"`
	WebsiteURL   string                    `json:"websiteUrl"`
	Repository   *mcpServerCardRepository  `json:"repository,omitempty"`
	Icons        []mcpServerCardIcon       `json:"icons,omitempty"`
	Remotes      []mcpServerCardRemote     `json:"remotes"`
	Capabilities mcpServerCardCapabilities `json:"capabilities"`
	Meta         map[string]any            `json:"_meta,omitempty"`
}

type mcpServerCardRepository struct {
	URL string `json:"url"`
}

type mcpServerCardIcon struct {
	Src      string   `json:"src"`
	MimeType string   `json:"mimeType,omitempty"`
	Sizes    []string `json:"sizes,omitempty"`
	Theme    string   `json:"theme,omitempty"`
}

type mcpServerCardRemote struct {
	Type                      string   `json:"type"`
	URL                       string   `json:"url"`
	SupportedProtocolVersions []string `json:"supportedProtocolVersions,omitempty"`
}

type mcpServerCardCapabilities struct {
	Tools      map[string]any            `json:"tools,omitempty"`
	Resources  map[string]any            `json:"resources,omitempty"`
	Extensions map[string]map[string]any `json:"extensions,omitempty"`
}

type mcpServerCardAuth struct {
	Mode                           string   `json:"mode"`
	ResourceMetadataURL            string   `json:"resourceMetadataUrl,omitempty"`
	AuthorizationServerMetadataURL string   `json:"authorizationServerMetadataUrl,omitempty"`
	Scopes                         []string `json:"scopes,omitempty"`
}

// registerConventionRoutes wires standard web and AI/MCP discovery endpoints.
func registerConventionRoutes(
	mux *http.ServeMux,
	deps Deps,
	baseURL string,
	readLimiter *BoundedIPRateLimiter,
	enforceLimit func(http.ResponseWriter, *http.Request, *BoundedIPRateLimiter) bool,
) {
	burst := mcp.DefaultGlobalBurst
	refill := mcp.DefaultGlobalRatePerSec
	if deps.MCPHealthStatus != nil {
		rl := deps.MCPHealthStatus().RateLimit
		if rl.Capacity > 0 {
			burst = rl.Capacity
		}
		if rl.RefillPerSec > 0 {
			refill = rl.RefillPerSec
		}
	}

	robotsBody := buildRobotsTxt(baseURL)
	sitemapBody := buildSitemapXML(baseURL)
	llmsBody := buildLLMsTxt(baseURL, deps.AllowAnonymous)
	llmsFullBody := buildLLMsFullTxt(baseURL, deps.AllowAnonymous, burst, refill)
	securityBody := buildSecurityTxt(baseURL)
	manifestBody := buildWebManifest()
	humansBody := buildHumansTxt()
	serverCardBody := buildMCPServerCard(baseURL, deps.AllowAnonymous)

	serveBytes := func(contentType, cacheControl string, body []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !enforceLimit(w, r, readLimiter) {
				return
			}
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("Cache-Control", cacheControl)
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(body)
			}
		}
	}

	mux.HandleFunc("GET /robots.txt", serveBytes("text/plain; charset=utf-8", "public, max-age=3600", robotsBody))
	mux.HandleFunc("GET /sitemap.xml", serveBytes("application/xml; charset=utf-8", "public, max-age=3600", sitemapBody))
	mux.HandleFunc("GET /llms.txt", serveBytes("text/plain; charset=utf-8", "public, max-age=3600", llmsBody))
	mux.HandleFunc("GET /llms-full.txt", serveBytes("text/plain; charset=utf-8", "public, max-age=3600", llmsFullBody))

	securityHandler := serveBytes("text/plain; charset=utf-8", "public, max-age=3600", securityBody)
	mux.HandleFunc("GET /.well-known/security.txt", securityHandler)
	mux.HandleFunc("GET /security.txt", securityHandler)

	mux.HandleFunc("GET /site.webmanifest", serveBytes("application/manifest+json; charset=utf-8", "public, max-age=86400", manifestBody))
	mux.HandleFunc("GET /humans.txt", serveBytes("text/plain; charset=utf-8", "public, max-age=86400", humansBody))

	// CORS-enabled MCP server card for browser-based MCP clients and registries.
	serverCardHandler := auth.CORSMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD, OPTIONS")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !enforceLimit(w, r, readLimiter) {
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(serverCardBody)
		}
	}))
	mux.Handle("/.well-known/mcp/server-card.json", serverCardHandler)
}

func buildRobotsTxt(baseURL string) []byte {
	return []byte(fmt.Sprintf(`User-agent: *
Allow: /
Allow: /llms.txt
Allow: /llms-full.txt
Allow: /sitemap.xml
Allow: /.well-known/security.txt
Allow: /humans.txt
Disallow: /api/
Disallow: /mcp
Disallow: /login
Disallow: /signup
Disallow: /logout
Disallow: /oauth/
Disallow: /healthz

Sitemap: %s/sitemap.xml
`, baseURL))
}

func buildSitemapXML(baseURL string) []byte {
	doc := sitemapURLSet{
		Xmlns: "http://www.sitemaps.org/schemas/sitemap/0.9",
		URLs: []sitemapURL{
			{Loc: baseURL + "/"},
			{Loc: baseURL + "/llms.txt"},
			{Loc: baseURL + "/llms-full.txt"},
		},
	}
	encoded, _ := xml.MarshalIndent(doc, "", "  ")
	return append([]byte(xml.Header), append(encoded, '\n')...)
}

func buildLLMsTxt(baseURL string, allowAnonymous bool) []byte {
	authSummary := "OAuth 2.1 (`steam:read` scope) or Bearer token (`/.well-known/oauth-protected-resource`)"
	if allowAnonymous {
		authSummary = "Public anonymous read-only access (no authentication required)"
	}

	var toolLines strings.Builder
	for _, t := range mcp.ToolDescriptors() {
		fmt.Fprintf(&toolLines, "- `%s` (cost: %d): %s\n", t.Name, t.Cost, t.Description)
	}
	var skillLines strings.Builder
	for _, s := range mcp.SkillEntries() {
		name, _ := s.Frontmatter["name"].(string)
		desc, _ := s.Frontmatter["description"].(string)
		fmt.Fprintf(&skillLines, "- `%s` (`%s`): %s\n", name, s.URI, desc)
	}

	return []byte(fmt.Sprintf(`# STEAMCP

> Read-only Model Context Protocol (MCP) server for multimodal Steam catalog discovery over Streamable HTTP.

STEAMCP indexes Steam titles across full-text search, multilingual text embeddings (BGE-M3), screenshot visual embeddings (SigLIP 2), trailer audio embeddings (CLAP), structured store metadata, reviews, and Valve's related-app graph.

## Connection

- MCP Endpoint: %s/mcp (Streamable HTTP, JSON-RPC 2.0 POST, protocols %s)
- Authentication: %s
- Health & Telemetry: %s/api/v1/health

## MCP Tools

%s
## Agent Skills (SEP-2640 `+"`io.modelcontextprotocol/skills`"+`)

%s
## Documentation & Discovery

- [Full Reference](%s/llms-full.txt): MCP JSON-RPC 2.0 examples, search channels, filter fields, and global cost-based rate-limit policy.
- [MCP Server Card](%s/.well-known/mcp/server-card.json): Machine-readable SEP-2127 MCP discovery document.
- [Live Health JSON](%s/api/v1/health): Component health, catalog counts, and real-time MCP rate-limit budget.
`,
		baseURL, strings.Join(mcp.SupportedProtocolVersions, ", "),
		authSummary,
		baseURL,
		toolLines.String(),
		skillLines.String(),
		baseURL,
		baseURL,
		baseURL,
	))
}

func buildLLMsFullTxt(baseURL string, allowAnonymous bool, burst int, refillPerSec float64) []byte {
	authSection := fmt.Sprintf(`- Mode: `+"`oauth2`"+` (OAuth 2.1 with `+"`steam:read`"+` scope, or static Bearer token)
- Protected Resource Metadata: `+"`%s/.well-known/oauth-protected-resource`"+`
- Authorization Server Metadata: `+"`%s/.well-known/oauth-authorization-server`"+`
- Include `+"`Authorization: Bearer <token>`"+` on `+"`POST %s/mcp`"+``, baseURL, baseURL, baseURL)
	if allowAnonymous {
		authSection = `- Mode: ` + "`public`" + ` (anonymous read-only access enabled; no ` + "`Authorization`" + ` header required)
- OAuth 2.1 and login routes are disabled in public mode`
	}

	tools := mcp.ToolDescriptors()
	var numberedTools strings.Builder
	var costLines strings.Builder
	for i, t := range tools {
		fmt.Fprintf(&numberedTools, "%d. `%s` (cost: %d): %s\n", i+1, t.Name, t.Cost, t.Description)
		unit := "tokens"
		if t.Cost == 1 {
			unit = "token"
		}
		fmt.Fprintf(&costLines, "  - `%s`: %d %s\n", t.Name, t.Cost, unit)
	}

	return []byte(fmt.Sprintf(`# STEAMCP — Full MCP Reference

> Extended machine-readable guide for STEAMCP (`+"`%s`"+`), a read-only Model Context Protocol server for Steam catalog discovery.

## Transport & Endpoint

- URL: `+"`%s/mcp`"+`
- Transport: Streamable HTTP (stateless JSON-RPC 2.0 over `+"`POST`"+`; `+"`GET`"+` SSE streams are disabled and return 405; `+"`DELETE`"+` returns 204)
- Protocol Versions: `+"`%s`"+` (supports both `+"`initialize`"+` and stateless `+"`server/discover`"+`, plus `+"`io.modelcontextprotocol/skills`"+` SEP-2640)
- Server Info: `+"`%s`"+` (`+"`STEAMCP`"+`) v%s
- Max Request Body: 1 MiB (`+"`%d`"+` bytes)
- Max Batch Size: %d JSON-RPC requests per array
- Health Endpoint: `+"`%s/api/v1/health`"+`
- Server Card: `+"`%s/.well-known/mcp/server-card.json`"+`

## Authentication

%s

## JSON-RPC 2.0 Examples

All requests target `+"`POST %s/mcp`"+` with `+"`Content-Type: application/json`"+` and `+"`Accept: application/json, text/event-stream`"+`.

### 1. initialize

`+"```json"+`
{
  "jsonrpc": "2.0",
  "id": 1,
  "method": "initialize",
  "params": {
    "protocolVersion": "%s",
    "capabilities": {},
    "clientInfo": {
      "name": "example-client",
      "version": "1.0.0"
    }
  }
}
`+"```"+`

### 2. tools/list

`+"```json"+`
{
  "jsonrpc": "2.0",
  "id": 2,
  "method": "tools/list"
}
`+"```"+`

### 3. tools/call (`+"`search_titles`"+`)

`+"```json"+`
{
  "jsonrpc": "2.0",
  "id": 3,
  "method": "tools/call",
  "params": {
    "name": "search_titles",
    "arguments": {
      "text_query": "cozy farming sim with deep town relationships",
      "visual_query": "warm pixel art top-down village",
      "has_korean_subtitles": true,
      "min_positive_pct": 85,
      "limit": 10
    }
  }
}
`+"```"+`

### 4. tools/call (`+"`find_similar_titles`"+`)

`+"```json"+`
{
  "jsonrpc": "2.0",
  "id": 4,
  "method": "tools/call",
  "params": {
    "name": "find_similar_titles",
    "arguments": {
      "appid_or_title": "Hollow Knight",
      "channels": ["text", "visual", "audio"],
      "include_valve_graph": true,
      "limit": 10
    }
  }
}
`+"```"+`

## Search Channels

- `+"`fts`"+`: PostgreSQL full-text search over titles, descriptions, developers, publishers, and tags.
- `+"`text`"+`: BGE-M3 dense multilingual text embeddings (`+"`text_query`"+`, max %d chars).
- `+"`visual`"+`: SigLIP 2 screenshot/header visual embeddings (`+"`visual_query`"+`, max %d chars) for art style, camera angle, palette, and atmosphere.
- `+"`audio`"+`: CLAP trailer audio embeddings (`+"`audio_query`"+`, max %d chars). Use only when music, soundtrack, or sound mood is explicitly requested; omit for purely mechanical queries to avoid genre drift.
- `+"`valve_graph`"+`: Valve's store-level related-app graph (`+"`include_valve_graph: true`"+` in `+"`find_similar_titles`"+`).

## MCP Tools

%s
## Filter Fields (`+"`search_titles`"+`)

- `+"`tags`"+` (string[]): Required Steam user tags.
- `+"`has_korean_subtitles`"+` (boolean): Require Korean interface/subtitles support.
- `+"`has_korean_audio`"+` (boolean): Require Korean voice audio support.
- `+"`min_playtime_hours`"+` / `+"`max_playtime_hours`"+` (number >= 0): Median playtime bounds in hours.
- `+"`min_reviews`"+` / `+"`max_reviews`"+` (integer >= 0): Total review count bounds.
- `+"`min_positive_pct`"+` (integer 0..100): Minimum positive review percentage.
- `+"`max_price_cents`"+` (integer >= 0): Maximum price in USD cents.
- `+"`is_free`"+` (boolean): Restrict to free-to-play (`+"`true`"+`) or paid (`+"`false`"+`) titles.
- `+"`deck_verified`"+` (boolean): Require Steam Deck Verified status.
- `+"`has_demo`"+` (boolean): Require a playable demo.
- `+"`has_ost`"+` (boolean): Require an official soundtrack DLC.
- `+"`release_after`"+` / `+"`release_before`"+` (string `+"`YYYY-MM-DD`"+`): Release date window.
- `+"`exclude_early_access`"+` (boolean): Exclude Early Access titles.
- `+"`exclude_coming_soon`"+` (boolean): Exclude unreleased / Coming Soon titles.
- `+"`limit`"+` (integer 1..%d, default 20) and `+"`offset`"+` (integer 0..%d, default 0): Pagination controls.

## Global Cost-Based Rate Limit Policy

- Scope: Single global token bucket shared across all `+"`/mcp`"+` callers (no per-IP MCP limit).
- Budget: burst capacity %d tokens, steady refill %.0f tokens/second.
- Per-Request Costs:
%s  - Protocol & skill methods (`+"`initialize`"+`, `+"`server/discover`"+`, `+"`ping`"+`, `+"`tools/list`"+`, `+"`skills/list`"+`, `+"`skills/get`"+`, `+"`resources/list`"+`, `+"`resources/read`"+`): 1 token
  - JSON-RPC batches charge the sum of each request's cost upfront.
- Throttling: When the shared budget is exhausted, `+"`/mcp`"+` responds with HTTP `+"`429 Too Many Requests`"+` and a `+"`Retry-After`"+` header (seconds). Back off and retry.
- Live Telemetry: Inspect remaining tokens, load state (`+"`healthy`"+`, `+"`busy`"+`, `+"`saturated`"+`), and tool costs at `+"`GET %s/api/v1/health`"+`.
`,
		baseURL,
		baseURL,
		strings.Join(mcp.SupportedProtocolVersions, ", "),
		mcp.ServerName, mcp.ServerVersion,
		mcp.MaxMCPRequestBodyBytes,
		mcp.MaxBatchSize,
		baseURL,
		baseURL,
		authSection,
		baseURL,
		mcp.ProtocolVersion,
		mcp.MaxQueryChars, mcp.MaxQueryChars, mcp.MaxQueryChars,
		numberedTools.String(),
		search.MaxSearchLimit, search.MaxSearchOffset,
		burst, refillPerSec,
		costLines.String(),
		baseURL,
	))
}

func buildSecurityTxt(baseURL string) []byte {
	return []byte(fmt.Sprintf(`Contact: https://github.com/hanmyeonglee/steam.cubus.sh/security/advisories/new
Canonical: %s/.well-known/security.txt
Preferred-Languages: ko, en
Expires: 2027-12-31T00:00:00.000Z
`, baseURL))
}

func buildWebManifest() []byte {
	m := webManifest{
		Name:            "STEAMCP",
		ShortName:       "STEAMCP",
		StartURL:        "/",
		Display:         "standalone",
		BackgroundColor: "#0e0e11",
		ThemeColor:      "#0e0e11",
		Icons: []webManifestIcon{
			{Src: "/static/icons/icon-128.png", Sizes: "128x128", Type: "image/png"},
			{Src: "/static/icons/icon-512.png", Sizes: "512x512", Type: "image/png"},
		},
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	return append(b, '\n')
}

func buildHumansTxt() []byte {
	return []byte(`/* SITE */
Name: STEAMCP
Domain: steam.cubus.sh
Platform: cubus.sh
Source: https://github.com/hanmyeonglee/steam.cubus.sh

/* STACK */
Backend: Go
Database: PostgreSQL + pgvector
Protocol: MCP Streamable HTTP (JSON-RPC 2.0)
Search: PostgreSQL FTS, BGE-M3, SigLIP 2, CLAP, Valve related-app graph
`)
}

func buildMCPServerCard(baseURL string, allowAnonymous bool) []byte {
	authCard := mcpServerCardAuth{
		Mode:                           "oauth2",
		ResourceMetadataURL:            baseURL + "/.well-known/oauth-protected-resource",
		AuthorizationServerMetadataURL: baseURL + "/.well-known/oauth-authorization-server",
		Scopes:                         []string{auth.ScopeRead},
	}
	if allowAnonymous {
		authCard = mcpServerCardAuth{Mode: "public"}
	}

	versions := make([]string, len(mcp.SupportedProtocolVersions))
	copy(versions, mcp.SupportedProtocolVersions)

	card := mcpServerCard{
		Schema:      serverCardSchemaURL,
		Name:        "sh.cubus.steam/steamcp",
		Version:     mcp.ServerVersion,
		Title:       "STEAMCP",
		Description: "Read-only multimodal Steam catalog discovery MCP server (FTS + BGE-M3 + SigLIP 2 + CLAP + Valve graph) with bundled Agent Skills.",
		WebsiteURL:  baseURL,
		Repository:  &mcpServerCardRepository{URL: "https://github.com/hanmyeonglee/steam.cubus.sh"},
		Icons: []mcpServerCardIcon{
			{Src: baseURL + "/static/icons/icon-128.png", MimeType: "image/png", Sizes: []string{"128x128"}},
			{Src: baseURL + "/static/icons/icon-512.png", MimeType: "image/png", Sizes: []string{"512x512"}},
			{Src: baseURL + "/static/icons/icon-light-128.png", MimeType: "image/png", Sizes: []string{"128x128"}, Theme: "light"},
			{Src: baseURL + "/static/icons/icon-dark-128.png", MimeType: "image/png", Sizes: []string{"128x128"}, Theme: "dark"},
		},
		Remotes: []mcpServerCardRemote{
			{
				Type:                      "streamable-http",
				URL:                       baseURL + "/mcp",
				SupportedProtocolVersions: versions,
			},
		},
		Capabilities: mcpServerCardCapabilities{
			Tools:     map[string]any{"listChanged": false},
			Resources: map[string]any{"subscribe": false, "listChanged": false},
			Extensions: map[string]map[string]any{
				mcp.SkillsExtensionID: {},
			},
		},
		Meta: map[string]any{
			"sh.cubus/authentication":   authCard,
			"sh.cubus/documentationUrl": baseURL + "/llms.txt",
			"sh.cubus/healthUrl":        baseURL + "/api/v1/health",
		},
	}
	b, _ := json.MarshalIndent(card, "", "  ")
	return append(b, '\n')
}
