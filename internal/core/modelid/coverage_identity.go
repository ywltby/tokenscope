package modelid

import (
	"errors"
	"math"
)

// CoverageIdentity freezes the exact models.dev price IDs admitted by the
// pricing loader. It does not accept catalog names, stats base_model claims,
// OpenRouter IDs, or external price overrides as identity evidence.
type CoverageIdentity struct {
	byLeaf map[string]string
}

func NewCoverageIdentity(trustedPriceIDs []string) CoverageIdentity {
	if len(trustedPriceIDs) == 0 {
		return CoverageIdentity{}
	}
	index := make(map[string]string)
	for _, raw := range trustedPriceIDs {
		id := Parse(raw)
		if id.IsEmptyKey() {
			continue
		}
		key, leaf := id.IdentityKey(), id.LeafKey()
		if prev, ok := index[leaf]; !ok {
			index[leaf] = key
		} else if prev != key {
			index[leaf] = "" // permanently ambiguous, including under another name spelling
		}
	}
	return CoverageIdentity{byLeaf: index}
}

// ConfirmedCoverageBase looks up the historically verified full structural
// key, including the canonical key itself. Statistics can use this same
// evidence, but statistics-only aliases never affect coverage.
func ConfirmedCoverageBase(normalizedKey string) (string, bool) {
	const anthropicFable = "anthropic/claudefable52"
	switch normalizedKey {
	case "claudefable52", anthropicFable:
		return anthropicFable, true
	default:
		return "", false
	}
}

// CanonicalIdentityKey identifies an exact confirmed CCS coverage model. An
// unqualified ID can use a unique trusted leaf match. A qualified ID retains
// its own structural key unless it is an explicitly verified alias.
func (c CoverageIdentity) CanonicalIdentityKey(raw string) string {
	id := Parse(raw)
	structural := id.IdentityKey()
	if id.IsEmptyKey() {
		return structural
	}
	if base, ok := ConfirmedCoverageBase(structural); ok {
		return base
	}
	if trusted := c.byLeaf[id.LeafKey()]; trusted != "" && !id.hasNamespace {
		return trusted
	}
	return structural
}

// RetainedBytes budgets the dynamic prefix map, excluding static aliases.
// Provisioning is conservative because Go does not expose map capacity.
func (c CoverageIdentity) RetainedBytes() (int, error) {
	if c.byLeaf == nil {
		return 0, nil
	}
	const header, bucketAllowance = 256, 128
	overflow := errors.New("模型覆盖身份的内存计量溢出")
	if len(c.byLeaf) > (math.MaxInt-header)/bucketAllowance {
		return 0, overflow
	}
	n := header + len(c.byLeaf)*bucketAllowance
	for k, v := range c.byLeaf {
		for _, text := range [...]string{k, v} {
			if len(text) > math.MaxInt-n {
				return 0, overflow
			}
			n += len(text)
		}
	}
	return n, nil
}
