package report

import (
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestMiMoImportExclusionSurvivesProjectionChange(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "same scan", true: "later scan"}[late], func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			a, b := filepath.Join(root, "a.db"), filepath.Join(root, "b.db")
			miMoFixture(t, a)
			miMoFixture(t, b)
			if got := len(miMoReopenAndScan(t, root, a, b)); got != 3 {
				t.Fatal(got)
			}
			miMoExec(t, a, `INSERT INTO external_import VALUES('cc','s','["a"]')`)
			if late {
				if got := len(miMoReopenAndScan(t, root, a)); got != 2 {
					t.Fatal(got)
				}
			}
			miMoExec(t, a, `UPDATE message SET data=json_set(data,'$.modelID','fixed') WHERE id='a'`)
			for _, path := range []string{a, b, a, b} {
				if rows := miMoReopenAndScan(t, root, path); len(rows) != 2 {
					t.Fatalf("excluded mirror reappeared: %v", rows["a"])
				}
			}
		})
	}
}

func TestMiMoChangedImportOnNonOwner(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	a, b := filepath.Join(root, "a.db"), filepath.Join(root, "b.db")
	miMoFixture(t, a)
	miMoFixture(t, b)
	miMoReopenAndScan(t, root, a, b)
	miMoExec(t, b, `UPDATE message SET data=json_set(data,'$.modelID','fixed') WHERE id='a';
 INSERT INTO external_import VALUES('cc','s','["a"]')`)
	for _, paths := range [][]string{{b}, {a}, {b, a}} {
		if rows := miMoReopenAndScan(t, root, paths...); len(rows) != 2 {
			t.Fatal(rows["a"])
		}
	}
}

func TestMiMoConflictNeedsMatchingStep(t *testing.T) {
	for _, kind := range []string{"mismatch", "multiple", "previously unverified", "damaged"} {
		t.Run(kind, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			p := filepath.Join(root, "a.db")
			miMoFixture(t, p)
			want := ""
			switch kind {
			case "previously unverified":
				miMoExec(t, p, `DELETE FROM part`)
				if r := miMoReopenAndScan(t, root, p)["a"]; r.InputTokens != "10" {
					t.Fatal(r)
				}
				want = "10"
				miMoExec(t, p, `INSERT INTO part SELECT 'step',session_id,id,json_object('type','step-finish','tokens',json_extract(data,'$.tokens')) FROM message WHERE id='a';
 UPDATE message SET data=json_set(data,'$.tokens.input',20,'$.tokens.total',88) WHERE id='a'`)
			case "multiple":
				miMoExec(t, p, `INSERT INTO part SELECT 'p3',session_id,message_id,data FROM part WHERE id='p1'`)
			case "damaged":
				miMoExec(t, p, `UPDATE part SET data='bad' WHERE id='p1'`)
			default:
				miMoExec(t, p, `UPDATE part SET data=json_set(data,'$.tokens.input',20,'$.tokens.total',88) WHERE id='p1'`)
			}
			for i := 0; i < 3; i++ {
				if i == 1 {
					miMoExec(t, p, `DELETE FROM part`)
				}
				if r := miMoReopenAndScan(t, root, p)["a"]; r.InputTokens != want {
					t.Fatalf("round %d accepted unresolved input %s", i, r.InputTokens)
				}
			}
			miMoExec(t, p, `INSERT INTO part SELECT 'fixed',session_id,id,json_object('type','step-finish','tokens',json_extract(data,'$.tokens')) FROM message WHERE id='a'`)
			if r := miMoReopenAndScan(t, root, p)["a"]; r.InputTokens != map[bool]string{true: "20", false: "10"}[want != ""] {
				t.Fatal(r)
			}
		})
	}
}

func TestMiMoDirectoryEvidenceAcrossRestarts(t *testing.T) {
	for _, kind := range []string{"rollback", "pruned dependent", "zero", "zero import", "pruned child", "pruned root"} {
		t.Run(kind, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			p := filepath.Join(root, "a.db")
			miMoFixture(t, p)
			miMoExec(t, p, `ALTER TABLE message ADD COLUMN time_updated INTEGER DEFAULT 100;
 UPDATE message SET data=json_remove(data,'$.path.cwd') WHERE id='d'`)
			switch kind {
			case "zero", "zero import":
				miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/other') WHERE id='c'`)
			default:
				miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/other') WHERE id='a'`)
			}
			if kind == "pruned child" {
				miMoExec(t, p, `INSERT INTO actor_registry VALUES('s','child','main',1003); UPDATE message SET agent_id='child' WHERE id='d'`)
			}
			if kind == "pruned root" {
				miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/other/src') WHERE id='d'`)
			}
			old := miMoReopenAndScan(t, root, p)
			if len(old) != 3 || miMoPath(old["d"].ProjectKey) != "D:/other" {
				t.Fatal(old)
			}
			miMoExec(t, p, `INSERT INTO message SELECT 'e',session_id,'main',1010,json_remove(data,'$.path.cwd'),1010 FROM message WHERE id='d'`)
			want, other := "D:/other", "D:/other"
			switch kind {
			case "rollback":
				miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','E:/wrong'),time_updated=50 WHERE id='a'`)
			case "zero", "zero import":
				miMoExec(t, p, `DELETE FROM message WHERE id='c'`)
				if kind == "zero import" {
					miMoExec(t, p, `INSERT INTO external_import VALUES('cc','s','["c"]')`)
					want, other = "C:/work", "C:/work"
				}
			default:
				miMoExec(t, p, `DELETE FROM message WHERE id='d'; INSERT INTO external_import VALUES('cc','s','["a"]')`)
				want, other = "C:/work", "C:/work"
				if kind == "pruned root" {
					want, other = "D:/other/src", "D:/other/src"
				}
			}
			for i := 0; i < 2; i++ {
				rows := miMoReopenAndScan(t, root, p)
				if rows["d"].ID != old["d"].ID || rows["d"].InputTokens != old["d"].InputTokens || miMoPath(rows["d"].ProjectKey) != want || miMoPath(rows["e"].ProjectKey) != other {
					t.Fatalf("d=%s e=%s, want %s %s", miMoPath(rows["d"].ProjectKey), miMoPath(rows["e"].ProjectKey), want, other)
				}
			}
		})
	}
}

func TestMiMoPendingStepCannotRedirectLaterWork(t *testing.T) {
	for _, kind := range []string{"first conflict", "known conflict", "changed usage"} {
		t.Run(kind, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			p := filepath.Join(root, "a.db")
			miMoFixture(t, p)
			miMoExec(t, p, `UPDATE message SET data=json_remove(data,'$.path.cwd') WHERE id='d'`)
			want := "C:/work"
			if kind != "first conflict" {
				miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/trusted') WHERE id='a'`)
				miMoReopenAndScan(t, root, p)
				want = "D:/trusted"
			}
			miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','E:/pending','$.tokens.input',20,'$.tokens.total',88) WHERE id='a'`)
			if kind != "changed usage" {
				miMoReopenAndScan(t, root, p)
			}
			miMoExec(t, p, `DELETE FROM part;
INSERT INTO message SELECT 'e',session_id,agent_id,1007,data FROM message WHERE id='d'`)
			rows := miMoReopenAndScan(t, root, p)
			for _, id := range []string{"d", "e"} {
				if got := miMoPath(rows[id].ProjectKey); got != want {
					t.Errorf("%s inherited %q, want %q", id, got, want)
				}
			}
			miMoExec(t, p, `INSERT INTO part SELECT 'fixed',session_id,id,json_object('type','step-finish','tokens',json_extract(data,'$.tokens')) FROM message WHERE id='a'`)
			rows = miMoReopenAndScan(t, root, p)
			if got := miMoPath(rows["e"].ProjectKey); got != "E:/pending" {
				t.Errorf("repaired project %q", got)
			}
		})
	}
}

func TestMiMoRepairedZeroWorkspaceSurvivesPruning(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p := filepath.Join(root, "a.db")
	miMoFixture(t, p)
	miMoExec(t, p, `UPDATE message SET data=json_remove(data,'$.path.cwd') WHERE id='d';
UPDATE message SET data=json_set(data,'$.path.cwd','D:/confirmed') WHERE id='c';
INSERT INTO part SELECT 'step-c','s','c',data FROM part WHERE id='p1'`)
	if rows := miMoReopenAndScan(t, root, p); miMoPath(rows["d"].ProjectKey) != "C:/work" {
		t.Fatal("pending zero affected project")
	}
	miMoExec(t, p, `DELETE FROM part WHERE id='step-c';
INSERT INTO part SELECT 'step-c',session_id,id,json_object('type','step-finish','tokens',json_extract(data,'$.tokens')) FROM message WHERE id='c'`)
	if rows := miMoReopenAndScan(t, root, p); miMoPath(rows["d"].ProjectKey) != "D:/confirmed" {
		t.Fatal("confirmed zero ignored")
	}
	miMoExec(t, p, `DELETE FROM part WHERE id='step-c'; DELETE FROM message WHERE id='c';
INSERT INTO message SELECT 'e',session_id,agent_id,1007,data FROM message WHERE id='d'`)
	rows := miMoReopenAndScan(t, root, p)
	if got := miMoPath(rows["e"].ProjectKey); got != "D:/confirmed" || len(rows) != 4 {
		t.Fatalf("project=%q requests=%d", got, len(rows))
	}
}
