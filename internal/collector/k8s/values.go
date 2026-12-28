package k8s

type number interface {
	uint32 | uint64 | float32 | float64
}

// sum adds two values, nil being one that is not known.
func sum[T number](a, b *T) *T {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return new(*a + *b)
}

func firstSet[T any](a, b *T) *T {
	if a != nil {
		return a
	}
	return b
}

// valueOf is what a value adds to a total: nothing when it is not set.
func valueOf[T number](p *T) T {
	if p == nil {
		return 0
	}
	return *p
}

// pct is part as a percentage of whole, nil when the part is not known or there
// is no whole.
func pct[P, W number](part *P, whole W) *float32 {
	if part == nil || whole <= 0 {
		return nil
	}
	return new(float32(float64(*part) / float64(whole) * 100))
}

func nanoCores(p *uint64) *float32 {
	if p == nil {
		return nil
	}
	return new(float32(float64(*p) / 1e9))
}
