package cleaner

import "testing"

func TestConfidenceMeets(t *testing.T) {
	bands := []ConfidenceBand{ConfidenceSafe, ConfidenceReview, ConfidenceCaution, ""}
	minimums := []ConfidenceBand{ConfidenceSafe, ConfidenceReview, ConfidenceCaution, "bogus"}
	want := map[ConfidenceBand]map[ConfidenceBand]bool{
		ConfidenceSafe:    {ConfidenceSafe: true, ConfidenceReview: true, ConfidenceCaution: true, "bogus": true},
		ConfidenceReview:  {ConfidenceReview: true, ConfidenceCaution: true},
		ConfidenceCaution: {ConfidenceCaution: true},
		"":                {},
	}
	for _, band := range bands {
		for _, minimum := range minimums {
			if got := (Confidence{Band: band}).Meets(minimum); got != want[band][minimum] {
				t.Errorf("Confidence{Band: %q}.Meets(%q) = %v, want %v", band, minimum, got, want[band][minimum])
			}
		}
	}
}
