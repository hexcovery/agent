package safeconv

import (
	"math"
	"testing"
)

func TestU32Clamps(t *testing.T) {
	tests := []struct {
		name string
		got  uint32
		want uint32
	}{
		{"negative int32", U32(int32(-1)), 0},
		{"most negative int32", U32(int32(math.MinInt32)), 0},
		{"zero", U32(0), 0},
		{"ordinary", U32(int32(7)), 7},
		{"largest int32", U32(int32(math.MaxInt32)), math.MaxInt32},
		{"int64 past uint32", U32(int64(math.MaxUint32) + 1), math.MaxUint32},
		{"int64 at uint32", U32(int64(math.MaxUint32)), math.MaxUint32},
		{"negative int", U32(-5), 0},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s: got %d, want %d", tt.name, tt.got, tt.want)
		}
	}
}

func TestU64Clamps(t *testing.T) {
	tests := []struct {
		name string
		got  uint64
		want uint64
	}{
		{"negative", U64(int64(-1)), 0},
		{"most negative", U64(int64(math.MinInt64)), 0},
		{"ordinary", U64(int64(7)), 7},
		{"largest int64", U64(int64(math.MaxInt64)), math.MaxInt64},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s: got %d, want %d", tt.name, tt.got, tt.want)
		}
	}
}

func TestI64Clamps(t *testing.T) {
	tests := []struct {
		name string
		got  int64
		want int64
	}{
		{"ordinary", I64(uint64(7)), 7},
		{"largest int64", I64(uint64(math.MaxInt64)), math.MaxInt64},
		{"past int64", I64(uint64(math.MaxInt64) + 1), math.MaxInt64},
		{"largest uint64", I64(uint64(math.MaxUint64)), math.MaxInt64},
		{"negative stays negative", I64(int64(-7)), -7},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s: got %d, want %d", tt.name, tt.got, tt.want)
		}
	}
}

// A nice value is legitimately negative; clamping it to zero would report a
// deprioritized process as an ordinary one.
func TestI32KeepsTheSign(t *testing.T) {
	tests := []struct {
		name string
		got  int32
		want int32
	}{
		{"nice -20", I32(int64(-20)), -20},
		{"nice 19", I32(int64(19)), 19},
		{"past int32", I32(int64(math.MaxInt32) + 1), math.MaxInt32},
		{"below int32", I32(int64(math.MinInt32) - 1), math.MinInt32},
		{"largest uint64", I32(uint64(math.MaxUint64)), math.MaxInt32},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s: got %d, want %d", tt.name, tt.got, tt.want)
		}
	}
}

// procfs hands back uint64 where the Kubernetes API hands back int32; the
// helpers take both.
func TestUnsignedSourcesNarrowToo(t *testing.T) {
	if got := U32(uint64(math.MaxUint64)); got != math.MaxUint32 {
		t.Errorf("U32(MaxUint64) = %d, want %d", got, uint32(math.MaxUint32))
	}
	if got := U64(uint64(42)); got != 42 {
		t.Errorf("U64(42) = %d, want 42", got)
	}
}

// The reason the helpers exist: a subtraction that goes negative must not
// become four billion.
func TestASubtractionThatGoesNegativeClampsInsteadOfWrapping(t *testing.T) {
	desired, available := int32(2), int32(5)
	if got := U32(desired - available); got != 0 {
		t.Errorf("got %d, want 0 — a negative difference wrapped", got)
	}
}
