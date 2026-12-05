package store

import (
	"fmt"
	"math"
	"testing"
)

func TestLogHistogramAccuracyMergeAndRoundTrip(t *testing.T) {
	var h1, h2 LogHistogram
	// 10,000 samples linearly spread across 1ms..1000ms (half in h1, half in h2).
	for i := 1; i <= 10000; i++ {
		ms := float64(i) * 0.1
		if i%2 == 0 {
			h1.Add(ms)
		} else {
			h2.Add(ms)
		}
	}

	var merged LogHistogram
	merged.Merge(&h1)
	merged.Merge(&h2)
	if merged.Total() != 10000 {
		t.Fatalf("Total = %d, want 10000", merged.Total())
	}

	for _, tc := range []struct {
		q    float64
		want float64
	}{
		{0.50, 500.0},
		{0.95, 950.0},
		{0.99, 990.0},
	} {
		got := merged.Quantile(tc.q)
		relErr := math.Abs(got-tc.want) / tc.want
		if relErr > 0.06 {
			t.Errorf("Quantile(%.2f) = %.2f, want ~%.2f (relErr=%.4f)", tc.q, got, tc.want, relErr)
		}
	}

	blob := merged.MarshalBinary()
	if len(blob) == 0 {
		t.Fatal("expected non-empty marshaled histogram")
	}
	var decoded LogHistogram
	if err := decoded.UnmarshalBinary(blob); err != nil {
		t.Fatalf("UnmarshalBinary: %v", err)
	}
	if decoded.Total() != merged.Total() {
		t.Fatalf("decoded Total = %d, want %d", decoded.Total(), merged.Total())
	}
	if math.Abs(decoded.Quantile(0.95)-merged.Quantile(0.95)) > 1e-9 {
		t.Fatalf("decoded p95 = %v, want %v", decoded.Quantile(0.95), merged.Quantile(0.95))
	}
}

func TestVisitorSketchSparseExactDenseHLLAndRoundTrip(t *testing.T) {
	var v VisitorSketch
	v.Add("") // empty must be ignored
	for i := range 100 {
		v.Add(fmt.Sprintf("user-%d", i))
		v.Add(fmt.Sprintf("user-%d", i)) // duplicate
	}
	if v.dense != nil {
		t.Fatal("expected sparse mode below 256 unique visitors")
	}
	if got := v.Count(); got != 100 {
		t.Fatalf("sparse Count = %d, want exact 100", got)
	}

	// Round-trip sparse.
	var vSparseCopy VisitorSketch
	if err := vSparseCopy.UnmarshalBinary(v.MarshalBinary()); err != nil {
		t.Fatalf("UnmarshalBinary sparse: %v", err)
	}
	if vSparseCopy.Count() != 100 {
		t.Fatalf("round-trip sparse Count = %d, want 100", vSparseCopy.Count())
	}

	// Promote to dense with 5,000 unique visitors across two sketches and merge.
	var a, b VisitorSketch
	for i := range 3000 {
		a.Add(fmt.Sprintf("visitor-%d", i))
	}
	for i := 2000; i < 5000; i++ {
		b.Add(fmt.Sprintf("visitor-%d", i))
	}
	a.Merge(&b)
	if a.dense == nil {
		t.Fatal("expected dense mode above 256 unique visitors")
	}
	got := a.Count()
	relErr := math.Abs(float64(got)-5000.0) / 5000.0
	if relErr > 0.08 {
		t.Fatalf("dense HLL Count = %d, want ~5000 (relErr=%.4f)", got, relErr)
	}

	// Round-trip dense.
	blob := a.MarshalBinary()
	if len(blob) != 1+hllRegisters {
		t.Fatalf("dense blob len = %d, want %d", len(blob), 1+hllRegisters)
	}
	var decoded VisitorSketch
	if err := decoded.UnmarshalBinary(blob); err != nil {
		t.Fatalf("UnmarshalBinary dense: %v", err)
	}
	if decoded.Count() != got {
		t.Fatalf("decoded dense Count = %d, want %d", decoded.Count(), got)
	}
}
