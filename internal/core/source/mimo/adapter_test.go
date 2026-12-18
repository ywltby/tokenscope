package mimo

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func fixture(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "testdata", "fixtures", "mimo", "ledger.sql"))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(testutil.RecycledTempDir(t), "mimocode.db")
	exec(t, p, string(b))
	return p
}

func exec(t *testing.T, p, sql string) {
	t.Helper()
	c, err := sqliteengine.OpenReadWrite(p, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.ExecContext(t.Context(), sql)
	if err = errors.Join(err, c.Close()); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) Result {
	t.Helper()
	r, err := Read(t.Context(), p, "", MaxRoundEvents, MaxRoundBytes)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestMiMoUsage(t *testing.T) {
	p := fixture(t)
	r := read(t, p)
	if len(r.Events) != 3 || r.Stats.SkippedZeroUsage != 1 || len(r.Imported) != 1 || r.Unverified != 2 || r.Stats.BadLines != 0 {
		t.Fatalf("%+v", r)
	}
	a, b, d := r.Events[0], r.Events[1], r.Events[2]
	if a.RecordID != "a" || a.InputTokens != 10 || a.OutputTokens != 23 || a.CacheReadTokens != 40 || a.CacheWriteTokens != 5 || a.Project != "C:/work" || *a.EventCWD != "C:/work/src" || a.Model != "mimo-v2.6-pro" {
		t.Fatal(a)
	}
	if b.Project != "D:/tools" || b.Model != "unknown" || b.ModelMissing || !d.ModelMissing || d.Project != "C:/work" || *d.EventCWD != "C:/work/lib" {
		t.Fatal(b, d)
	}
	if _, err := Read(t.Context(), p, "", 1, MaxRoundBytes); !errors.Is(err, ErrBudget) {
		t.Fatal(err)
	}
}

func TestMiMoOptionalMetadataDoesNotDropUsage(t *testing.T) {
	p := fixture(t)
	exec(t, p, `UPDATE message SET data=json_set(data,'$.parentID',17,'$.agent',json('{}')) WHERE id='a'`)
	got := read(t, p)
	if len(got.Events) != 3 || got.Events[0].RecordID != "a" || got.Events[0].Model != "mimo-v2.6-pro" ||
		got.Events[0].Project != "C:/work" || got.Events[0].OutputTokens != 23 || got.Pending != 0 {
		t.Fatalf("optional metadata dropped a verified request: events=%d pending=%d", len(got.Events), got.Pending)
	}
}

func TestMiMoImportListValidatesEachIDWithinBudget(t *testing.T) {
	p := fixture(t)
	for _, raw := range []string{`[]`, `null`, `["x",null]`, `["x",10]`, `[""]`, `["x"][]`, `["x",`, `["` + strings.Repeat("a", 65537) + `"]`} {
		exec(t, p, "UPDATE external_import SET message_ids='"+raw+"'")
		if _, err := Read(t.Context(), p, "", MaxFileEvents, MaxFileBytes); !errors.Is(err, ErrSchema) {
			t.Fatalf("accepted malformed import list (%d bytes): %v", len(raw), err)
		}
	}
	// Stop at the first over-budget ID before decoding the rest of the array.
	exec(t, p, `UPDATE external_import SET message_ids='["x","y","z",null]'`)
	if _, err := Read(t.Context(), p, "", MaxFileEvents, 400); !errors.Is(err, ErrBudget) {
		t.Fatalf("expected a bounded incremental read, got %v", err)
	}
}

func TestMiMoStepTransitions(t *testing.T) {
	p := fixture(t)
	exec(t, p, `UPDATE message SET data=json_set(data,'$.tokens',json_extract((SELECT data FROM message WHERE id='c'),'$.tokens')) WHERE id='a'`)
	if r := read(t, p); len(r.Events) != 2 || r.Pending != 1 {
		t.Fatal(r)
	}
	exec(t, p, `UPDATE message SET data=json_set(data,'$.tokens',json_extract((SELECT data FROM part WHERE id='p1'),'$.tokens')) WHERE id='a'`)
	if r := read(t, p); len(r.Events) != 3 || r.Pending != 0 {
		t.Fatal(r)
	}
	exec(t, p, `INSERT INTO part SELECT 'p3',session_id,message_id,data FROM part WHERE id='p1'`)
	if r := read(t, p); len(r.Events) != 2 || r.Pending != 1 {
		t.Fatal(r)
	}
}

func TestMiMoNumeric(t *testing.T) {
	for _, n := range []string{"-1", "null", "1.0", "true", "1e2", "18446744073709551616", `"1"`, `1,"input":1`, "9007199254740993", "9223372036854775808", "18446744073709551615"} {
		raw := strings.Replace(`{"input":N,"output":0,"reasoning":0,"cache":{"read":0,"write":0}}`, "N", n, 1)
		u, issue := parseUsage([]byte(raw))
		ok := issue == validUsage
		if ok != (n == "9007199254740993" || n == "9223372036854775808" || n == "18446744073709551615") || ok && u.Input < 9007199254740993 {
			t.Fatal(n, u, ok)
		}
	}
}

func TestMiMoRawNumbersAndMissingFields(t *testing.T) {
	for _, raw := range []string{
		`{"input":0,"output":18446744073709551615,"reasoning":1,"cache":{"read":0,"write":0}}`,
		`{"input":1,"output":0,"reasoning":0,"cache":{"read":18446744073709551615,"write":0}}`,
		`{"input":1,"output":0,"reasoning":0,"cache":{"read":0,"write":0},"total":null}`,
		`{"input":1,"output":0,"reasoning":0,"cache":{"read":0,"write":0},"total":1.0}`,
		`{"input":1,"output":0,"cache":{"read":0,"write":0}}`,
		`{"input":1,"output":0,"reasoning":0,"cache":{"read":0,"write":0,"read":1}}`,
	} {
		if _, issue := parseUsage([]byte(raw)); issue == validUsage {
			t.Fatal("accepted malformed counts", raw)
		}
	}
	u, issue := parseUsage([]byte(`{"input":0,"output":9223372036854775808,"reasoning":0,"cache":{"read":0,"write":9223372036854775807},"total":18446744073709551615}`))
	if issue != validUsage || u.Output != 1<<63 || u.Write != 1<<63-1 {
		t.Fatal(u, issue)
	}
}

func TestMiMoZeroFailuresAndPlaceholders(t *testing.T) {
	p := fixture(t)
	exec(t, p, `INSERT INTO message SELECT 'idle', session_id, agent_id, 1011, json_remove(data,'$.error') FROM message WHERE id='c';
 INSERT INTO message SELECT 'empty', session_id, agent_id, 1012, json_set(data,'$.error',null) FROM message WHERE id='c';`)
	r := read(t, p)
	if r.Stats.SkippedZeroUsage != 3 || r.ZeroFailures != 1 || len(r.Events) != 3 {
		t.Fatalf("zero=%d failures=%d requests=%d", r.Stats.SkippedZeroUsage, r.ZeroFailures, len(r.Events))
	}
}
