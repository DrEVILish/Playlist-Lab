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
