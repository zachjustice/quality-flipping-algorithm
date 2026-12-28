package estimators

import "testing"

type ouHalfLifeCase struct {
	Name  string `json:"name"`
	Input struct {
		Mid         []nf    `json:"mid"`
		BucketHours float64 `json:"bucket_hours"`
	} `json:"input"`
	Output *float64 `json:"output"`
}

func TestOUHalfLifeParity(t *testing.T) {
	var cases []ouHalfLifeCase
	loadFixture(t, "ou_half_life.json", &cases)
	if len(cases) == 0 {
		t.Fatal("no cases loaded")
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			got, ok := OUHalfLife(toF64(c.Input.Mid), c.Input.BucketHours)
			if (c.Output == nil) != !ok {
				t.Fatalf("presence mismatch: got ok=%v (value %v), want present=%v", ok, got, c.Output != nil)
			}
			if c.Output != nil {
				assertAlmostEqual(t, c.Name, got, *c.Output, epsSlope)
			}
		})
	}
}

func TestOUHalfLifeRoundedRetention(t *testing.T) {
	// Opposite half-gp deviations from steady growth yield β ≈ -2.51e-17.
	mid := make([]float64, 289)
	for i := range mid {
		mid[i] = 600_000 + 100_000*float64(i)
	}
	mid[100] += 0.5
	mid[150] -= 0.5
	if got, ok := OUHalfLife(mid, 1); ok {
		t.Fatalf("retention rounded to one, got half-life %g", got)
	}

	// Double the deviations for retention 1 - 2⁻⁵³, or about 2⁵³ ln(2) hours.
	mid[100] += 0.5
	mid[150] -= 0.5
	if got, ok := OUHalfLife(mid, 1); !ok || !(got > 6.24e15 && got < 6.25e15) {
		t.Fatalf("nearest retention below one: got (%g, %v), want ~6.24e15 hours", got, ok)
	}
}
