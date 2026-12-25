package models

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestDateOnlyJSON(t *testing.T) {
	d, err := ParseDateOnly("2024-05-12")
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(d)
	if err != nil || string(b) != `"2024-05-12"` {
		t.Fatalf("unexpected DateOnly JSON: %s err=%v", string(b), err)
	}
	var parsed DateOnly
	if err := json.Unmarshal(b, &parsed); err != nil || parsed.Format("2006-01-02") != "2024-05-12" {
		t.Fatalf("DateOnly unmarshal failed: %v %v", parsed, err)
	}
	if _, err := ParseDateOnly("not-a-date"); err == nil {
		t.Fatal("expected error for invalid date")
	}
}

func TestSearchFiltersValidation(t *testing.T) {
	f := &SearchFilters{Tags: []string{" Action, Indie ", "Action", ""}}
	if err := f.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}
	if len(f.Tags) != 2 || f.Tags[0] != "Action" || f.Tags[1] != "Indie" {
		t.Fatalf("unexpected normalized tags: %v", f.Tags)
	}

	badPct := 101
	f2 := &SearchFilters{MinPositivePct: &badPct}
	if err := f2.NormalizeAndValidate(); err == nil {
		t.Fatal("expected error for min_positive_pct > 100")
	}

	// Reject excessive tag entries before splitting.
	tooMany := make([]string, MaxTags*2+1)
	for i := range tooMany {
		tooMany[i] = "tag"
	}
	if err := (&SearchFilters{Tags: tooMany}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected error for > MaxTags*2 tag entries")
	}

	// Reject oversized raw tag string before splitting.
	if err := (&SearchFilters{Tags: []string{strings.Repeat("a,", MaxRawTagLen)}}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected error for oversized raw tag entry")
	}

	// Reject NUL byte in tags.
	if err := (&SearchFilters{Tags: []string{"Action\x00RPG"}}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected error for NUL byte in tags")
	}

	// Reject inverted ranges.
	minP, maxP := 20.0, 10.0
	if err := (&SearchFilters{MinPlaytimeHours: &minP, MaxPlaytimeHours: &maxP}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected error for min_playtime_hours > max_playtime_hours")
	}
	minR, maxR := 500, 100
	if err := (&SearchFilters{MinReviews: &minR, MaxReviews: &maxR}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected error for min_reviews > max_reviews")
	}
	dAfter, _ := ParseDateOnly("2025-05-01")
	dBefore, _ := ParseDateOnly("2024-01-01")
	if err := (&SearchFilters{ReleaseAfter: &dAfter, ReleaseBefore: &dBefore}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected error for release_after > release_before")
	}
	// Equal date bounds are valid.
	if err := (&SearchFilters{ReleaseAfter: &dAfter, ReleaseBefore: &dAfter}).NormalizeAndValidate(); err != nil {
		t.Fatalf("equal release date bounds should pass: %v", err)
	}
}

func TestPublicCatalogStatsRedaction(t *testing.T) {
	appID := int64(367520)
	ch := "text"
	now := time.Now().UTC()
	full := CatalogStats{
		TotalTitles:          100,
		TextEmbedded:         80,
		ErrorTitles:          7,
		Total429Count:        99,
		Last429At:            &now,
		RuntimeSettings:      RuntimeSettings{CrawlerEnabled: true, StorefrontDelayMS: 1750, EmbedderEnabled: true},
		Crawler:              CrawlerStatus{Running: true, Phase: "details", CurrentAppID: &appID, Total429Count: 99, LastError: "secret crawler err", LastCycleAt: &now},
		Embedder:             EmbedderStatus{Running: true, ActiveChannel: &ch, GPUWorkerStatus: "http://gpu:8080/internal", LastError: "secret embedder err", LastCycleAt: &now},
	}

	raw, err := json.Marshal(full.ToPublic())
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, forbidden := range []string{
		"secret crawler err",
		"secret embedder err",
		"storefront_delay_ms",
		"runtime_settings",
		"current_appid",
		"total_429_count",
		"error_titles",
		"gpu_worker_status",
		"last_error",
	} {
		if strings.Contains(s, forbidden) {
			t.Fatalf("PublicCatalogStats leaked %q: %s", forbidden, s)
		}
	}
	if !strings.Contains(s, `"total_titles":100`) || !strings.Contains(s, `"phase":"details"`) {
		t.Fatalf("PublicCatalogStats missing expected fields: %s", s)
	}
}

func TestAuthModelRedaction(t *testing.T) {
	now := time.Now().UTC()
	u := User{ID: "u1", Username: "alice", PasswordHash: "super-secret-argon2-hash", Status: UserStatusActive, CreatedAt: now, UpdatedAt: now}
	sess := UserSession{TokenHash: []byte("secret-session-hash"), UserID: "u1", CSRFToken: "secret-csrf-token", ExpiresAt: now, CreatedAt: now}
	code := OAuthAuthCode{CodeHash: []byte("secret-code-hash"), FamilyID: "f1", ClientID: "c1", UserID: "u1", ExpiresAt: now, CreatedAt: now}
	tok := OAuthToken{ID: "t1", FamilyID: "f1", AccessTokenHash: []byte("secret-access-hash"), RefreshTokenHash: []byte("secret-refresh-hash"), ClientID: "c1", UserID: "u1", AccessExpiresAt: now, CreatedAt: now}

	secrets := []string{
		"super-secret-argon2-hash",
		"secret-session-hash",
		"secret-csrf-token",
		"secret-code-hash",
		"secret-access-hash",
		"secret-refresh-hash",
	}
	items := []any{u, sess, code, tok}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	for _, item := range items {
		b, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		logger.Info("check", "item", item)
		outputs := []string{string(b), fmt.Sprint(item), fmt.Sprintf("%#v", item), logBuf.String()}
		for _, out := range outputs {
			for _, sec := range secrets {
				if strings.Contains(out, sec) {
					t.Fatalf("secret %q leaked in %s", sec, out)
				}
			}
		}
	}
}
