package models

import "testing"

func TestTaxonomyMeaningKey(t *testing.T) {
	t.Parallel()

	cases := []struct{ a, b string }{
		{"Billing", "billing"},
		{"  Late   delivery ", "late delivery"},
		{"Straße", "STRASSE"},
		{"ﬁle uploads", "file uploads"}, // NFKC folds the ligature.
	}
	for _, c := range cases {
		if TaxonomyMeaningKey(c.a) != TaxonomyMeaningKey(c.b) {
			t.Errorf("TaxonomyMeaningKey(%q) != TaxonomyMeaningKey(%q)", c.a, c.b)
		}
	}

	if TaxonomyMeaningKey("Billing") == TaxonomyMeaningKey("Billing errors") {
		t.Error("distinct meanings must not share a key")
	}
}
