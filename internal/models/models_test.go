package models

import (
	"encoding/json"
	"testing"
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
}
