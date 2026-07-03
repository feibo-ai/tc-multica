package main

import "testing"

func candidatesFixture() []idCandidate {
	return []idCandidate{
		{ID: "11111111-1111-4111-8111-111111111111", Display: "Team Context"},
		{ID: "22222222-2222-4222-8222-222222222222", Display: "team-context-mcp"},
		{ID: "33333333-3333-4333-8333-333333333333", Display: "内部工具"},
		{ID: "44444444-4444-4444-8444-444444444444", Display: "内部工具平台"},
		{ID: "55555555-5555-4555-8555-555555555555", Display: "Billing"},
		{ID: "", Display: "orphan-no-id"},
		{ID: "66666666-6666-4666-8666-666666666666", Display: ""},
	}
}

func TestMatchCandidatesByDisplayExactBeatsPrefix(t *testing.T) {
	// "内部工具" is an exact title AND a prefix of "内部工具平台" — exact must win alone.
	got := matchCandidatesByDisplay(candidatesFixture(), "内部工具")
	if len(got) != 1 || got[0].ID != "33333333-3333-4333-8333-333333333333" {
		t.Fatalf("exact match should win alone, got %v", got)
	}
}

func TestMatchCandidatesByDisplayCaseInsensitiveExact(t *testing.T) {
	got := matchCandidatesByDisplay(candidatesFixture(), "team context")
	if len(got) != 1 || got[0].ID != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("case-insensitive exact match failed, got %v", got)
	}
}

func TestMatchCandidatesByDisplayPrefixTier(t *testing.T) {
	// No exact "内部" title; both 内部工具 and 内部工具平台 share the prefix →
	// ambiguous at the prefix tier, caller must error.
	got := matchCandidatesByDisplay(candidatesFixture(), "内部")
	if len(got) != 2 {
		t.Fatalf("prefix tier should return both candidates, got %v", got)
	}
}

func TestMatchCandidatesByDisplaySubstringTier(t *testing.T) {
	got := matchCandidatesByDisplay(candidatesFixture(), "mcp")
	if len(got) != 1 || got[0].ID != "22222222-2222-4222-8222-222222222222" {
		t.Fatalf("substring tier failed, got %v", got)
	}
}

func TestMatchCandidatesByDisplayNoMatch(t *testing.T) {
	if got := matchCandidatesByDisplay(candidatesFixture(), "nonexistent"); len(got) != 0 {
		t.Fatalf("expected no matches, got %v", got)
	}
}

func TestMatchCandidatesByDisplaySkipsEmptyIDAndDisplay(t *testing.T) {
	if got := matchCandidatesByDisplay(candidatesFixture(), "orphan-no-id"); len(got) != 0 {
		t.Fatalf("candidates without an ID must be skipped, got %v", got)
	}
}

func TestMatchCandidatesByDisplayBlankInput(t *testing.T) {
	if got := matchCandidatesByDisplay(candidatesFixture(), "   "); got != nil {
		t.Fatalf("blank input must match nothing, got %v", got)
	}
}

func TestCandidateDisplayFallsBackToID(t *testing.T) {
	c := idCandidate{ID: "66666666-6666-4666-8666-666666666666"}
	if got := candidateDisplay(c); got != c.ID {
		t.Fatalf("expected ID fallback, got %q", got)
	}
}
