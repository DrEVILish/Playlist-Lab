package shared

import "testing"

func TestSimilarityHandlesUnicodeAndRejectsEmpty(t *testing.T) {
	if got := Similarity("夜に駆ける", "夜に駆ける"); got != 100 {
		t.Fatalf("identical Japanese titles = %v, want 100", got)
	}
	if got := Similarity("夜に駆ける", "残酷な天使のテーゼ"); got >= 50 {
		t.Fatalf("unrelated Japanese titles = %v, want < 50", got)
	}
	if got := Similarity("!!!", "???"); got != 0 {
		t.Fatalf("punctuation-only titles = %v, want 0", got)
	}
}

func TestSimilarity_RuneLengthVsByteLength(t *testing.T) {
	// "ああああ" is 4 runes (12 UTF-8 bytes); "ああ1234" is 6 runes (10 UTF-8 bytes).
	// Longer by runes is 6, with 2 matching runes -> Round(2/6*100) = 33 (not 50).
	if got := Similarity("ああああ", "ああ1234"); got != 33 {
		t.Fatalf("Similarity(4-rune CJK, 6-rune mixed) = %v, want 33", got)
	}
}
