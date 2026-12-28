// Package safeconv narrows integers into the widths the proto messages use.
//
// Clamping, not wrapping: most of what we convert is non-negative by
// construction — replica counts, restart counts, resource quantities — but
// "by construction" is the kubelet's word, not a type. A negative that slips
// through a plain conversion becomes four billion in storage and a spike on
// the customer's dashboard; clamped, it becomes zero and reads as missing.
package safeconv

import "math"

// Integer is every integer the collectors convert from: procfs hands back
// uint64 where the Kubernetes API hands back int32.
type Integer interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64
}

func U32[T Integer](v T) uint32 {
	if v < 0 {
		return 0
	}
	if uint64(v) > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(v)
}

func U64[T Integer](v T) uint64 {
	if v < 0 {
		return 0
	}
	return uint64(v)
}

func I64[T Integer](v T) int64 {
	if v > 0 && uint64(v) > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

// I32 keeps the sign: a process nice value is legitimately negative, and
// clamping it to zero would report a deprioritized process as an ordinary one.
func I32[T Integer](v T) int32 {
	if v > 0 && uint64(v) > math.MaxInt32 {
		return math.MaxInt32
	}
	if int64(v) < math.MinInt32 {
		return math.MinInt32
	}
	return int32(v)
}
