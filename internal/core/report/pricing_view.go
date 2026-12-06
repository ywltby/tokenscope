package report

import (
	"context"
	"errors"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/pricing"
)

// PricingView is the settings price table, including the exact paths read
// and nullable synchronization timestamps from those same source bodies.
type PricingView struct {
	Path               string                 `json:"path"`
	ModelsDevPath      string                 `json:"modelsdev_path"`
	ModelsDevSyncedAt  *string                `json:"modelsdev_synced_at"`
	ModelsDevCount     int                    `json:"modelsdev_count"`
	OpenRouterPath     string                 `json:"openrouter_path"`
	OpenRouterSyncedAt *string                `json:"openrouter_synced_at"`
	OpenRouterCount    int                    `json:"openrouter_count"`
	ExternalCount      int                    `json:"external_count"`
	Entries            []pricing.PricingEntry `json:"entries"`
	Warnings           []string               `json:"warnings"`
}

// PricingViewFor reads only the supplied price sources. It doesn't open
// history, start collection, write an index, or impose a presentation order.
func PricingViewFor(ctx context.Context, opts SummaryOptions) (PricingView, error) {
	if err := ctx.Err(); err != nil {
		return PricingView{}, err
	}
	if strings.TrimSpace(opts.DataDir) == "" {
		return PricingView{}, errors.New("价格视图需要显式指定 TokenScope 数据目录")
	}
	paths := pricing.SourcePaths{
		External:   optionPath(opts.PricingPaths.External, opts.DataDir, "pricing.toml"),
		ModelsDev:  optionPath(opts.PricingPaths.ModelsDev, opts.DataDir, "pricing-modelsdev.json"),
		OpenRouter: optionPath(opts.PricingPaths.OpenRouter, opts.DataDir, "pricing-openrouter.json"),
	}
	root := opts.AcceptanceRoot
	if opts.Discovery != nil {
		if scoped := opts.Discovery.AcceptanceRoot; scoped != "" {
			if root != "" && !strings.EqualFold(root, scoped) {
				return PricingView{}, errors.New("价格视图与来源计划的验收隔离根不一致")
			}
			root = scoped
		}
		if opts.Discovery.Env.AcceptanceIsolated && root == "" {
			return PricingView{}, errors.New("价格视图缺少验收隔离根")
		}
	}
	for _, path := range []string{paths.External, paths.ModelsDev, paths.OpenRouter} {
		if err := checkOwnedFixturePath(path, root); err != nil {
			return PricingView{}, err
		}
	}
	result := pricing.Load(paths)
	if err := ctx.Err(); err != nil {
		return PricingView{}, err
	}
	return PricingView{
		Path: paths.External, ModelsDevPath: paths.ModelsDev, OpenRouterPath: paths.OpenRouter,
		ModelsDevSyncedAt: result.ModelsDevSyncStamp, OpenRouterSyncedAt: result.OpenRouterSyncStamp,
		ModelsDevCount: result.Pricing.ModelsDevCount(), OpenRouterCount: result.Pricing.OpenRouterCount(),
		ExternalCount: result.Pricing.ExternalCount(), Entries: result.Pricing.Entries(),
		Warnings: append([]string{}, result.Warnings()...),
	}, nil
}
