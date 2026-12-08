package e2e

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"

	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
)

// The source rates intentionally disagree. Claude uses its confirmed official
// quote, while the unrelated fallback probe keeps cross-source highest-cost,
// same-as-input and excluded-incomplete-candidate checks independent.
const businessModelsBody = `{"anthropic":{"models":{
	"claude-opus-5.5":{"name":"Synthetic Opus 5.5","cost":{"input":5,"output":25,"cache_read":0.5,"cache_write":6.25}},
	"gpt-5.6":{"name":"Synthetic GPT 5.6","cost":{"input":4,"output":20,"cache_read":0.4,"cache_write":5}}
}},"synthetic":{"models":{
	"highest-fallback-probe":{"name":"Synthetic fallback probe","cost":{"input":5,"output":25,"cache_read":0.5,"cache_write":6.25}}
}}}`
const businessRouterBody = `{"data":[
	{"id":"synthetic/claude-opus-5.5","name":"Synthetic Opus 5.5","pricing":{"prompt":"0.000006","completion":"0.000030","input_cache_read":"0.0000006","input_cache_write":"0.0000075"}},
	{"id":"synthetic/gpt-5.6","name":"Synthetic GPT 5.6","pricing":{"prompt":"0.000003","completion":"0.000015","input_cache_read":"0.0000003","input_cache_write":"0.000004"}},
	{"id":"synthetic/highest-fallback-probe","name":"Synthetic fallback probe","pricing":{"prompt":"0.000006","completion":"0.000030","input_cache_read":"0.0000006","input_cache_write":"0.0000075"}}
]}`

type businessPricingFixture struct {
	server                                 *httptest.Server
	modelsHits, routerHits, unexpectedHits atomic.Int64
	failOpenRouter, offline                atomic.Bool
}

func newBusinessPricingFixture() *businessPricingFixture {
	f := &businessPricingFixture{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.Host)
		if host != "127.0.0.1" || r.Method != http.MethodGet || r.URL.RawQuery != "" {
			f.unexpectedHits.Add(1)
			http.Error(w, "unexpected acceptance pricing request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case modelsdev.Endpoint:
			f.modelsHits.Add(1)
			if f.offline.Load() {
				http.Error(w, "offline", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, businessModelsBody)
		case openrouter.Endpoint:
			f.routerHits.Add(1)
			if f.offline.Load() || f.failOpenRouter.Load() {
				http.Error(w, "offline", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, businessRouterBody)
		default:
			f.unexpectedHits.Add(1)
			http.NotFound(w, r)
		}
	}))
	return f
}

const businessPricingRules = `[[model]]
prefix = "external/claude-opus-5-5"
input = 8.0
output = 30.0
cache_write = 10.0

[[model.schedule]]
label = "Synthetic peak/off-peak"
timezone = "Asia/Shanghai"
[[model.schedule.period]]
label = "Peak"
start_time = "09:00"
end_time = "18:00"
input = 12.0
output = 35.0
[[model.schedule.period]]
label = "Off-peak"
start_time = "00:00"
end_time = "09:00"
input = 2.0
output = 10.0

[[model]]
prefix = "incomplete/claude-opus-5-5"
input = 999.0

[[model]]
prefix = "external/highest-fallback-probe"
input = 12.0
output = 35.0
cache_write = 10.0

[[model]]
prefix = "incomplete/highest-fallback-probe"
input = 999.0

[[model_policy]]
prefix = "highest-fallback-probe"
channel = "external"
source = "external"
cache_read = "same_as_input"

[[model]]
prefix = "external/gpt-5.6"
input = 4.0
output = 20.0
cache_read = 0.4
cache_write = 5.0
[[model.segment]]
label = "Through 272K"
min_tokens = 0
max_tokens = 272001
input = 4.0
output = 20.0
cache_read = 0.4
cache_write = 5.0
[[model.segment]]
label = "Over 272K"
min_tokens = 272001
input = 8.0
output = 30.0
cache_read = 0.8
cache_write = 10.0

[[model_policy]]
prefix = "claude-opus-5-5"
channel = "external"
source = "external"
cache_read = "same_as_input"

[[model]]
prefix = "external/schedule-only-probe"
input = 4.0
output = 20.0
cache_write = 1.0
cache_read = 0.5
[[model.schedule]]
label = "B2 peak"
timezone = "Asia/Shanghai"
[[model.schedule.period]]
start_time = "09:00"
end_time = "18:00"
input = 12.0
output = 35.0
[[model.schedule]]
label = "B2 off-peak"
timezone = "Asia/Shanghai"
[[model.schedule.period]]
start_time = "00:00"
end_time = "09:00"
input = 2.0
output = 10.0
`

func writePricingFixture(root string) error {
	if _, err := writeIdentityFixture(root, false); err != nil {
		return err
	}
	return writeBusinessRows(filepath.Join(businessClaudeDir(root), "schedule.jsonl"),
		businessClaude("msg-pricing-schedule-0", "schedule-only-probe", "2026-10-08T01:00:00Z", "C:/acceptance/workspace/pricing", 1000, 100, 10, 50, nil),
		businessClaude("msg-pricing-schedule-1", "schedule-only-probe", "2026-10-08T17:00:00Z", "C:/acceptance/workspace/pricing", 1000, 100, 10, 50, nil),
		businessClaude("msg-pricing-fallback", "highest-fallback-probe", "2026-10-06T01:00:00Z", "C:/acceptance/workspace/pricing", 1200, 640, 100, 3000, nil))
}

func writeCacheTiersFixture(root, data string) error {
	const rules = `[[model]]
prefix = "external/tiers-probe"
input = 3.0
output = 15.0
cache_write = 3.75
cache_read = 0.3
cache_write_5m = 3.75
cache_write_1h = 6.0
`
	if err := writeBusinessFixtureFile(filepath.Join(data, "pricing.toml"), []byte(rules)); err != nil {
		return err
	}
	// Distinct minutes let the acceptance driver target the actual row rather
	// than guessing a sibling's position when both rows share the same model.
	const project = "C:/acceptance/workspace/tiers"
	return writeBusinessRows(filepath.Join(businessClaudeDir(root), "session-cache-tiers.jsonl"),
		businessClaude("m-tiers-known", "external/tiers-probe", "2026-10-06T01:00:00Z", project, 1000, 100, 2000000, 50000,
			businessJSON{"ephemeral_5m_input_tokens": 1000000, "ephemeral_1h_input_tokens": 1000000}),
		businessClaude("m-tiers-unknown", "external/tiers-probe", "2026-10-06T01:01:00Z", project, 1000, 100, 2000000, 50000, nil))
}
