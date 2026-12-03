package pricing

import (
	"encoding/json"
	"fmt"

	"github.com/ywltby/tokenscope/internal/core/bigint"
	"github.com/ywltby/tokenscope/internal/core/decimal"
)

type costLineWire struct {
	Kind      CostLineKind     `json:"kind"`
	Tokens    *bigint.BigUint  `json:"tokens"`
	UnitPrice *decimal.Decimal `json:"unit_price"`
	Subtotal  *decimal.Decimal `json:"subtotal"`
	Priced    *bool            `json:"priced"`
	RateKind  RateKind         `json:"rate_kind"`
	Overflow  bool             `json:"overflow"`
}

// MarshalJSON uses the same safe integer wire as the report. Large token
// quantities remain exact when consumed by a JavaScript client.
func (line CostLine) MarshalJSON() ([]byte, error) {
	tokens := bigint.FromUint64(line.Tokens)
	kind := line.RateKind
	if kind == "" {
		kind = RateUnknown
	}
	return json.Marshal(costLineWire{
		Kind: line.Kind, Tokens: &tokens, UnitPrice: line.UnitPrice, Subtotal: &line.Subtotal,
		Priced: &line.Priced, RateKind: kind, Overflow: line.Overflow,
	})
}

func (line *CostLine) UnmarshalJSON(data []byte) error {
	var wire costLineWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	switch wire.Kind {
	case CostInput, CostOutput, CostCacheWrite, CostCacheRead, CostCacheWrite5m, CostCacheWrite1h:
	default:
		return fmt.Errorf("未知分项 %q", wire.Kind)
	}
	switch wire.RateKind {
	case "":
		wire.RateKind = RateUnknown
	case RateFixed, RateSameAsInput, RateAssumedZero, RateUnknown:
	default:
		return fmt.Errorf("未知单价来源 %q", wire.RateKind)
	}
	if wire.Tokens == nil || wire.Subtotal == nil || wire.Priced == nil {
		return fmt.Errorf("缺少费用分项的 token、金额或计价标识")
	}
	tokens, ok := wire.Tokens.Uint64()
	if !ok {
		return fmt.Errorf("费用分项 token 超出可表示范围")
	}
	*line = CostLine{
		Kind: wire.Kind, Tokens: tokens, UnitPrice: wire.UnitPrice, Subtotal: *wire.Subtotal,
		Priced: *wire.Priced, RateKind: wire.RateKind, Overflow: wire.Overflow,
	}
	return nil
}
