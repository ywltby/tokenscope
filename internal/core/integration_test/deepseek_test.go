package integration_test

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestDeepSeekGenerationsAndMidnight(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	sessions := filepath.Join(root, "sessions")
	dir := filepath.Join(sessions, "p", "s")
	at := time.Date(2026, 7, 11, 16, 0, 0, 0, time.UTC).UnixMilli()
	const head = `{"type":"session","id":"s","version":%d,"isSeeded":false}` + "\n"
	const message = `{"type":"assistant/message","seq":%d,"time":%d,"data":{"turn":1,"step":1,"usage":{"inputTokens":12,"outputTokens":3,"cacheReadTokens":5}}}` + "\n"
	const summary = `{"type":"%s/summary","seq":%d,"time":%d,"data":{%s"usage":{"inputTokens":4,"outputTokens":1}}}` + "\n"
	portWrite(t, filepath.Join(dir, "session.jsonl"), fmt.Sprintf(head, 0)+fmt.Sprintf(message, 0, at-1)+
		`{"type":"compact/start","seq":1,"time":1,"data":{"compactionId":"real"}}`+"\n"+fmt.Sprintf(summary, "compact", 2, at, ""))
	opts := portReportOptions(filepath.Join(root, "owned"), []report.SourcePlan{{Agent: model.DeepSeekHarness, Root: sessions}})
	tz := "Asia/Shanghai"
	opts.Timezone = &tz
	opts.By = aggregate.ByDay
	for i := 0; i < 2; i++ {
		if i == 1 {
			portWrite(t, filepath.Join(dir, "session.v4.jsonl"), fmt.Sprintf(head, 4)+fmt.Sprintf(message, 0, at-1)+fmt.Sprintf(summary, "compaction", 1, at, `"compactionId":"real",`))
		}
		func() {
			s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New()})
			defer s.Close()
			r, err := s.Summary(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			if r.Totals.Requests != 2 || r.Totals.Tokens.Total().String() != "25" || len(r.DataGroups()) != 2 || len(r.Sources) != 1 || r.Sources[0].Stats.FilesScanned != 1 {
				t.Fatalf("round %d: %+v, %+v", i, r.Totals, r.Sources)
			}
			page, err := s.QueryEvents(t.Context(), r.QueryID, query.EventFilter{})
			if err != nil || len(page.Rows) != 2 || page.Rows[0].RecordID != `["compact","real"]` || page.Rows[1].Model != model.UnknownModel {
				t.Fatalf("round %d: %+v, %v", i, page, err)
			}
		}()
	}
}
