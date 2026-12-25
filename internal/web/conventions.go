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

type mcpServerCard struct {
	ServerInfo       mcpServerCardInfo      `json:"serverInfo"`
	ProtocolVersion  string                 `json:"protocolVersion"`
	Transport        mcpServerCardTransport `json:"transport"`
	Authentication   mcpServerCardAuth      `json:"authentication"`
	Tools            []mcpServerCardTool    `json:"tools"`
	DocumentationURL string                 `json:"documentationUrl"`
	HealthURL        string                 `json:"healthUrl"`
}

type mcpServerCardInfo struct {
	Name       string `json:"name"`
	Title      string `json:"title"`
	Version    string `json:"version"`
	WebsiteURL string `json:"websiteUrl"`
}

type mcpServerCardTransport struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

type mcpServerCardAuth struct {
	Mode                           string   `json:"mode"`
	ResourceMetadataURL            string   `json:"resourceMetadataUrl,omitempty"`
	AuthorizationServerMetadataURL string   `json:"authorizationServerMetadataUrl,omitempty"`
	Scopes                         []string `json:"scopes,omitempty"`
}

type mcpServerCardTool struct {
	Name        string `json:"name"`
	Cost        int    `json:"cost"`
	Description string `json:"description"`
}

// registerConventionRoutes wires standard web and AI/MCP discovery endpoints.
func registerConventionRoutes(
	mux *http.ServeMux,
	deps Deps,
	baseURL string,
	readLimiter *BoundedIPRateLimiter,
	enforceLimit func(http.ResponseWriter, *http.Request, *BoundedIPRateLimiter) bool,
) {
	robotsBody := buildRobotsTxt(baseURL)
	sitemapBody := buildSitemapXML(baseURL)
	llmsBody := buildLLMsTxt(baseURL, deps.AllowAnonymous)
	llmsFullBody := buildLLMsFullTxt(baseURL, deps.AllowAnonymous)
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

	return []byte(fmt.Sprintf(`# STEAMCP

> Read-only Model Context Protocol (MCP) server for multimodal Steam catalog discovery over Streamable HTTP.

STEAMCP indexes Steam titles across full-text search, multilingual text embeddings (BGE-M3), screenshot visual embeddings (SigLIP 2), trailer audio embeddings (CLAP), structured store metadata, reviews, and Valve's related-app graph.

## Connection

- MCP Endpoint: %s/mcp (Streamable HTTP, JSON-RPC 2.0 POST, protocol %s)
- Authentication: %s
- Health & Telemetry: %s/api/v1/health

## MCP Tools

- `+"`search_titles`"+` (cost: %d): Hybrid text, visual, audio, full-text, and structured filter search. Combine `+"`text_query`"+` with filters, add `+"`visual_query`"+` for art style/atmosphere, and include `+"`audio_query`"+` only when music or sound mood is explicitly requested.
- `+"`find_similar_titles`"+` (cost: %d): Find lookalikes from a seed AppID or title name across text/visual/audio channels and Valve's related-app graph. Prefer this when the user names a reference game.
- `+"`get_title_details`"+` (cost: %d): Retrieve full metadata, tags, English/Korean/negative reviews, achievements, and patch notes for an AppID. Use to verify top candidates before recommending.
- `+"`inspect_title_visuals`"+` (cost: %d): Return verified Steam CDN screenshot, GIF, and header URLs plus the Steam store link so vision-capable clients can inspect art style and UI.
- `+"`get_catalog_stats`"+` (cost: %d): Return live catalog coverage across signals, embedding channels, and background crawler/embedder status.

## Documentation & Discovery

- [Full Reference](%s/llms-full.txt): MCP JSON-RPC 2.0 examples, search channels, filter fields, and global cost-based rate-limit policy.
- [MCP Server Card](%s/.well-known/mcp/server-card.json): Machine-readable MCP discovery document.
- [Live Health JSON](%s/api/v1/health): Component health, catalog counts, and real-time MCP rate-limit budget.
`,
		baseURL, mcp.ProtocolVersion,
		authSummary,
		baseURL,
		mcp.CostForTool("search_titles"),
		mcp.CostForTool("find_similar_titles"),
		mcp.CostForTool("get_title_details"),
		mcp.CostForTool("inspect_title_visuals"),
		mcp.CostForTool("get_catalog_stats"),
		baseURL,
		baseURL,
		baseURL,
	))
}

func buildLLMsFullTxt(baseURL string, allowAnonymous bool) []byte {
	authSection := fmt.Sprintf(`- Mode: `+"`oauth2`"+` (OAuth 2.1 with `+"`steam:read`"+` scope, or static Bearer token)
- Protected Resource Metadata: `+"`%s/.well-known/oauth-protected-resource`"+`
- Authorization Server Metadata: `+"`%s/.well-known/oauth-authorization-server`"+`
- Include `+"`Authorization: Bearer <token>`"+` on `+"`POST %s/mcp`"+``, baseURL, baseURL, baseURL)
	if allowAnonymous {
		authSection = fmt.Sprintf(`- Mode: `+"`public`"+` (anonymous read-only access enabled; no `+"`Authorization`"+` header required)
- OAuth 2.1 and login routes are disabled in public mode`)
	}

	return []byte(fmt.Sprintf(`# STEAMCP — Full MCP Reference

> Extended machine-readable guide for STEAMCP (`+"`%s`"+`), a read-only Model Context Protocol server for Steam catalog discovery.

## Transport & Endpoint

- URL: `+"`%s/mcp`"+`
- Transport: Streamable HTTP (stateless JSON-RPC 2.0 over `+"`POST`"+`; `+"`GET`"+` SSE streams are disabled and return 405; `+"`DELETE`"+` returns 204)
- Protocol Version: `+"`%s`"+`
- Server Info: `+"`%s`"+` (`+"`STEAMCP`"+`) v%s
- Max Request Body: 1 MiB (`+"`%d`"+` bytes)
- Max Batch Size: 20 JSON-RPC requests per array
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

1. `+"`search_titles`"+` (cost: %d): Hybrid multimodal + FTS + structured filter search.
2. `+"`find_similar_titles`"+` (cost: %d): Seed-based lookalike search by `+"`appid_or_title`"+`, optional `+"`channels`"+` (`+"`[\"text\",\"visual\",\"audio\"]`"+`), `+"`include_valve_graph`"+` (default `+"`true`"+`), and `+"`limit`"+`.
3. `+"`get_title_details`"+` (cost: %d): Full signals for `+"`appid`"+` (metadata, tags, EN/KO/negative reviews, achievements, patch notes).
4. `+"`inspect_title_visuals`"+` (cost: %d): Verified Steam CDN screenshot/GIF/header URLs and store link for `+"`appid`"+` (`+"`max_images`"+` 1..%d, default 4).
5. `+"`get_catalog_stats`"+` (cost: %d): Live catalog coverage and crawler/embedder status (no arguments).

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
- Default Budget: burst capacity %d tokens, steady refill %.0f tokens/second.
- Per-Request Costs:
  - `+"`search_titles`"+`: %d tokens
  - `+"`find_similar_titles`"+`: %d tokens
  - `+"`get_title_details`"+`: %d token
  - `+"`inspect_title_visuals`"+`: %d token
  - `+"`get_catalog_stats`"+`: %d token
  - Protocol methods (`+"`initialize`"+`, `+"`ping`"+`, `+"`tools/list`"+`): 1 token
  - JSON-RPC batches charge the sum of each request's cost upfront.
- Throttling: When the shared budget is exhausted, `+"`/mcp`"+` responds with HTTP `+"`429 Too Many Requests`"+` and a `+"`Retry-After`"+` header (seconds). Back off and retry.
- Live Telemetry: Inspect remaining tokens, load state (`+"`healthy`"+`, `+"`busy`"+`, `+"`saturated`"+`), and tool costs at `+"`GET %s/api/v1/health`"+`.
`,
		baseURL,
		baseURL,
		mcp.ProtocolVersion,
		mcp.ServerName, mcp.ServerVersion,
		mcp.MaxMCPRequestBodyBytes,
		baseURL,
		baseURL,
		authSection,
		baseURL,
		mcp.ProtocolVersion,
		mcp.MaxQueryChars, mcp.MaxQueryChars, mcp.MaxQueryChars,
		mcp.CostForTool("search_titles"),
		mcp.CostForTool("find_similar_titles"),
		mcp.CostForTool("get_title_details"),
		mcp.CostForTool("inspect_title_visuals"), mcp.MaxVisualImages,
		mcp.CostForTool("get_catalog_stats"),
		search.MaxSearchLimit, search.MaxSearchOffset,
		mcp.DefaultGlobalBurst, mcp.DefaultGlobalRatePerSec,
		mcp.CostForTool("search_titles"),
		mcp.CostForTool("find_similar_titles"),
		mcp.CostForTool("get_title_details"),
		mcp.CostForTool("inspect_title_visuals"),
		mcp.CostForTool("get_catalog_stats"),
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

	card := mcpServerCard{
		ServerInfo: mcpServerCardInfo{
			Name:       mcp.ServerName,
			Title:      "STEAMCP",
			Version:    mcp.ServerVersion,
			WebsiteURL: baseURL,
		},
		ProtocolVersion: mcp.ProtocolVersion,
		Transport: mcpServerCardTransport{
			Type: "streamable-http",
			URL:  baseURL + "/mcp",
		},
		Authentication: authCard,
		Tools: []mcpServerCardTool{
			{
				Name:        "search_titles",
				Cost:        mcp.CostForTool("search_titles"),
				Description: "Hybrid 3-channel (text, visual, audio) + FTS + structured filter search across Steam titles.",
			},
			{
				Name:        "find_similar_titles",
				Cost:        mcp.CostForTool("find_similar_titles"),
				Description: "Find Steam titles similar to a seed AppID or title name across multimodal channels and Valve's graph.",
			},
			{
				Name:        "get_title_details",
				Cost:        mcp.CostForTool("get_title_details"),
				Description: "Retrieve metadata, tags, EN/KO/negative reviews, achievements, and patch notes for a Steam title.",
			},
			{
				Name:        "inspect_title_visuals",
				Cost:        mcp.CostForTool("inspect_title_visuals"),
				Description: "Return verified Steam CDN screenshot, GIF, and header URLs plus the store link for a title.",
			},
			{
				Name:        "get_catalog_stats",
				Cost:        mcp.CostForTool("get_catalog_stats"),
				Description: "Return Steam catalog coverage across signals, search channels, and worker telemetry.",
			},
		},
		DocumentationURL: baseURL + "/llms.txt",
		HealthURL:        baseURL + "/api/v1/health",
	}
	b, _ := json.MarshalIndent(card, "", "  ")
	return append(b, '\n')
}
