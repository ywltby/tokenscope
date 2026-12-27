package report

import (
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestMiMoSeparatedProjectionAndImport(t *testing.T) {
	for _, order := range []string{"edit before import", "edit after ledger removed", "same round", "multiple edits", "non-owner import"} {
		t.Run(order, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			a, b := filepath.Join(root, "a.db"), filepath.Join(root, "b.db")
			miMoFixture(t, a)
			miMoFixture(t, b)
			if n := len(miMoReopenAndScan(t, root, a, b)); n != 3 {
				t.Fatal(n)
			}
			if order == "non-owner import" {
				a, b = b, a
			}
			const ledger = `INSERT INTO external_import VALUES('cc','s','["a"]')`
			const edit = `UPDATE message SET data=json_set(data,'$.modelID','fixed') WHERE id='a'`
			if order == "edit after ledger removed" || order == "same round" {
				miMoExec(t, a, ledger)
				if n := len(miMoReopenAndScan(t, root, a)); n != 2 {
					t.Fatal(n)
				}
				miMoExec(t, a, `DELETE FROM external_import WHERE source='cc'`)
				miMoExec(t, a, edit)
				miMoExec(t, b, edit)
			} else {
				miMoExec(t, a, edit)
				miMoReopenAndScan(t, root, a)
				if order == "multiple edits" {
					miMoExec(t, a, `UPDATE message SET data=json_set(data,'$.modelID','second correction') WHERE id='a'`)
					miMoReopenAndScan(t, root, a)
				}
				miMoExec(t, a, ledger)
			}
			first := []string{a}
			if order == "same round" {
				first = []string{b, a}
			}
			for _, paths := range [][]string{first, {b}, {b, a}, {b}} {
				rows := miMoReopenAndScan(t, root, paths...)
				if _, seen := rows["a"]; seen || len(rows) != 2 {
					t.Fatalf("mirror restored, count=%d", len(rows))
				}
			}
		})
	}
}

func TestMiMoImportedRootPreservesInheritedSubdirectory(t *testing.T) {
	for _, prune := range []bool{false, true} {
		root := testutil.RecycledTempDir(t)
		p := filepath.Join(root, "a.db")
		miMoFixture(t, p)
		miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/repo') WHERE id='a';
 UPDATE message SET data=json_set(data,'$.path.cwd','D:/repo/src') WHERE id='d';
 INSERT INTO actor_registry VALUES('s','child','main',1007);
 INSERT INTO message SELECT 'switch',session_id,'main',1009,json_set(data,'$.path.cwd','F:/unrelated') FROM message WHERE id='d';
 INSERT INTO message SELECT 'child1',session_id,'child',1011,json_remove(data,'$.path.cwd') FROM message WHERE id='d'`)
		before := miMoReopenAndScan(t, root, p)["child1"]
		const sub = "D:/repo/src"
		if miMoPath(before.ProjectKey) != "D:/repo" || miMoPath(before.EventCwd) != sub {
			t.Fatal("child did not inherit parent at creation")
		}
		if prune {
			miMoExec(t, p, `DELETE FROM message WHERE id='child1'`)
		}
		miMoExec(t, p, `INSERT INTO external_import VALUES('cc','s','["a"]')`)
		for i := 0; i < 2; i++ {
			after := miMoReopenAndScan(t, root, p)["child1"]
			if after.ID != before.ID || miMoPath(after.ProjectKey) != sub || miMoPath(after.EventCwd) != sub || miMoPath(after.SessionInitialCwd) != sub {
				t.Fatalf("pruned=%v round=%d project=%s cwd=%s initial=%s", prune, i, miMoPath(after.ProjectKey), miMoPath(after.EventCwd), miMoPath(after.SessionInitialCwd))
			}
		}
	}
}

func TestMiMoCorrectPrunedWorkspacesAfterMigration(t *testing.T) {
	for _, version := range []string{"7", "8"} {
		t.Run(version, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			p := filepath.Join(root, "a.db")
			miMoFixture(t, p)
			miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/repo') WHERE id='a';
 UPDATE message SET data=json_remove(data,'$.path.cwd') WHERE id='d'`)
			initial := miMoReopenAndScan(t, root, p)
			ddl := `DROP TABLE mimo_source_signatures;
ALTER TABLE usage_events DROP COLUMN speed_tier;
ALTER TABLE usage_events DROP COLUMN reasoning_effort;
ALTER TABLE usage_events DROP COLUMN effort_from_ccs;
ALTER TABLE event_file_observations DROP COLUMN reasoning_effort;`
			if version == "7" {
				ddl += `DROP TABLE mimo_workspaces; DROP TABLE mimo_import_signatures;`
			}
			miMoExec(t, filepath.Join(root, "history.db"), ddl+" PRAGMA user_version="+version)
			miMoExec(t, p, `DELETE FROM message WHERE id='d'; INSERT INTO external_import VALUES('cc','s','["a"]')`)
			final := miMoReopenAndScan(t, root, p)
			if len(final) != 2 || final["d"].ID != initial["d"].ID || miMoPath(final["d"].ProjectKey) != "C:/work" {
				t.Fatalf("pruned d still at %s, count %d", miMoPath(final["d"].ProjectKey), len(final))
			}
		})
	}
}

func TestMiMoWorkspaceChangesAcrossRestarts(t *testing.T) {
	for _, mode := range []string{"obsolete zero", "pruned obsolete zero", "correct", "insert", "late zero"} {
		t.Run(mode, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			p := filepath.Join(root, "a.db")
			miMoFixture(t, p)
			miMoExec(t, p, `UPDATE message SET data=json_remove(data,'$.path.cwd') WHERE id='d'`)
			if mode == "obsolete zero" || mode == "pruned obsolete zero" {
				miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/repo') WHERE id='c'; DELETE FROM message WHERE id='a'; DELETE FROM part`)
			} else {
				miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/repo') WHERE id='a'`)
			}
			initial := miMoReopenAndScan(t, root, p)
			if miMoPath(initial["d"].ProjectKey) != "D:/repo" {
				t.Fatal("missing initial workspace")
			}
			miMoExec(t, p, `INSERT INTO message SELECT 'e',session_id,agent_id,1010,data FROM message WHERE id='d'`)
			if mode != "obsolete zero" {
				miMoExec(t, p, `DELETE FROM message WHERE id='d'`)
			}
			switch mode {
			case "obsolete zero", "pruned obsolete zero":
				miMoExec(t, p, `DELETE FROM message WHERE id='c'; UPDATE session SET directory='E:/new'`)
			case "insert":
				miMoExec(t, p, `INSERT INTO message SELECT 'f',session_id,agent_id,1003,json_set(data,'$.path.cwd','E:/new') FROM message WHERE id='e'`)
			case "late zero":
				miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','E:/new') WHERE id='c'`)
			case "correct":
				miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','E:/new') WHERE id='a'`)
			}
			for i := 0; i < 2; i++ {
				rows := miMoReopenAndScan(t, root, p)
				d := rows["d"]
				if d.ID != initial["d"].ID || d.InputTokens != initial["d"].InputTokens || miMoPath(d.ProjectKey) != "E:/new" || miMoPath(d.EventCwd) != "E:/new" || miMoPath(rows["e"].ProjectKey) != "E:/new" {
					t.Fatalf("round=%d d=%s cwd=%s e=%s", i, miMoPath(d.ProjectKey), miMoPath(d.EventCwd), miMoPath(rows["e"].ProjectKey))
				}
			}
		})
	}
}

func TestMiMoRollbackKeepsStepConflict(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	p := filepath.Join(root, "a.db")
	miMoFixture(t, p)
	miMoExec(t, p, `ALTER TABLE message ADD COLUMN time_updated INTEGER DEFAULT 100;
 UPDATE message SET data=json_set(data,'$.path.cwd','D:/confirmed') WHERE id='a';
 UPDATE message SET data=json_remove(data,'$.path.cwd') WHERE id='d'`)
	miMoReopenAndScan(t, root, p)
	miMoExec(t, p, `UPDATE message SET time_updated=50 WHERE id='a';
 UPDATE part SET data=json_set(data,'$.tokens.input',20,'$.tokens.total',88) WHERE id='p1'`)
	miMoReopenAndScan(t, root, p)
	miMoExec(t, p, `UPDATE message SET time_updated=101,data=json_set(data,'$.path.cwd','E:/pending') WHERE id='a';
 DELETE FROM part`)
	if got := miMoPath(miMoReopenAndScan(t, root, p)["d"].ProjectKey); got != "D:/confirmed" {
		t.Fatalf("ignored conflict: %s", got)
	}
	miMoExec(t, p, `INSERT INTO part SELECT 'fixed',session_id,id,json_object('type','step-finish','tokens',json_extract(data,'$.tokens')) FROM message WHERE id='a'`)
	if got := miMoPath(miMoReopenAndScan(t, root, p)["d"].ProjectKey); got != "E:/pending" {
		t.Fatalf("missing correction: %s", got)
	}
}

func TestMiMoPrunedChildUsesParentAtCreation(t *testing.T) {
	for _, mode := range []string{"parent corrected", "late switch", "no registry", "late first switch"} {
		t.Run(mode, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			p := filepath.Join(root, "a.db")
			miMoFixture(t, p)
			miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','D:/repo') WHERE id='a';
 INSERT INTO actor_registry VALUES('s','child','main',1005);
 INSERT INTO message SELECT 'child1',session_id,'child',1011,json_remove(data,'$.path.cwd') FROM message WHERE id='d';
 UPDATE message SET data=json_set(data,'$.path.cwd','F:/later') WHERE id='d'`)
			if mode == "late first switch" {
				miMoExec(t, p, `UPDATE message SET data=json_remove(data,'$.path.cwd') WHERE id='a'`)
			}
			old := miMoReopenAndScan(t, root, p)["child1"]
			miMoExec(t, p, `DELETE FROM message WHERE id='child1'`)
			switch mode {
			case "late switch", "late first switch":
				miMoExec(t, p, `INSERT INTO message SELECT 'late',session_id,'main',1004,json_set(data,'$.path.cwd','E:/correct') FROM message WHERE id='d'`)
			default:
				miMoExec(t, p, `UPDATE message SET data=json_set(data,'$.path.cwd','E:/correct') WHERE id='a'`)
			}
			if mode == "no registry" {
				miMoExec(t, p, `DELETE FROM actor_registry`)
			}
			for i := 0; i < 2; i++ {
				after := miMoReopenAndScan(t, root, p)["child1"]
				if old.ID != after.ID || miMoPath(after.ProjectKey) != "E:/correct" || miMoPath(after.EventCwd) != "E:/correct" || miMoPath(after.SessionInitialCwd) != "E:/correct" {
					t.Fatalf("pruned child %s %s %s", miMoPath(after.ProjectKey), miMoPath(after.EventCwd), miMoPath(after.SessionInitialCwd))
				}
			}
		})
	}
}
