package migrate

import (
	"encoding/json"
	"testing"
)

// TestAWholeNumberReadsAsEveryStoreAnswersIt: a field comes back from
// PostgreSQL as the integer type of its column, from InfluxDB 3 and
// Elasticsearch through a decoder that keeps JSON numbers, from a JSON
// decoder without it as a float, and from a tag as text. Each reads as the
// same whole number, and what is not one, a fraction or a word, reads as
// none, so that a rule never compares a run by a number it does not have.
func TestAWholeNumberReadsAsEveryStoreAnswersIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		value any
		want  int64
		whole bool
	}{
		{"bigint", int64(29164375211), 29164375211, true},
		{"integer", int32(2), 2, true},
		{"int", 3, 3, true},
		{"float", float64(29164375211), 29164375211, true},
		{"float fraction", 1.5, 1, false},
		{"json integer", json.Number("29164375211"), 29164375211, true},
		{"json float", json.Number("2.0"), 2, true},
		{"json fraction", json.Number("2.5"), 2, false},
		{"json word", json.Number("many"), 0, false},
		{"text", "7", 7, true},
		{"text word", "seven", 0, false},
		{"absent", nil, 0, false},
	} {
		got, whole := wholeNumber(tc.value)
		if whole != tc.whole || whole && got != tc.want {
			t.Errorf("%s: %v reads %d (whole %v), want %d (whole %v)", tc.name, tc.value, got, whole, tc.want, tc.whole)
		}
	}
}

// TestACountIsWrittenWithItsThousands: the plan writes every count with a
// comma every three digits, a negative one too, which is what a store that
// answered its rows short of the doubles it named would leave as kept.
func TestACountIsWrittenWithItsThousands(t *testing.T) {
	t.Parallel()
	for n, want := range map[int64]string{
		0: "0", 999: "999", 1000: "1,000", 1393: "1,393", 29164375211: "29,164,375,211",
		-7: "-7", -1393: "-1,393", -1000000: "-1,000,000",
	} {
		if got := thousands(n); got != want {
			t.Errorf("thousands(%d) = %q, want %q", n, got, want)
		}
	}
}
