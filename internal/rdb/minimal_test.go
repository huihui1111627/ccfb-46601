package rdb

import "testing"

func TestMinimalBySource(t *testing.T) {
	sql := `
CREATE TABLE target (pk INTEGER NOT NULL, code TEXT NOT NULL, a INTEGER NOT NULL, b INTEGER NOT NULL, c INTEGER NOT NULL);
CREATE UNIQUE INDEX ux_target_pk ON target(pk);
CREATE UNIQUE INDEX ux_target_code ON target(code);
INSERT INTO target(pk,code,a,b,c) VALUES (6,'c1',16,13,7);
CREATE TABLE source (pk INTEGER NOT NULL, code TEXT NOT NULL, a INTEGER NOT NULL, b INTEGER NOT NULL, c INTEGER NOT NULL);
CREATE UNIQUE INDEX ux_source_pk ON source(pk);
INSERT INTO source(pk,code,a,b,c) VALUES (1,'c3',5,0,10);
MERGE INTO target AS t
USING (SELECT pk, code, a, b, c FROM source) AS s(pk,code,a,b,c)
ON t.pk = s.pk
WHEN MATCHED THEN DO NOTHING
WHEN NOT MATCHED BY SOURCE AND t.c <> 7 THEN UPDATE SET a = t.a + 1
WHEN NOT MATCHED BY SOURCE AND t.c >= 9 THEN UPDATE SET a = t.a + 1;
`
	engine := NewDB()
	ref := newRefDB()
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stmts {
		_, e1 := engine.execParsed(st)
		e2 := ref.apply(st)
		if (e1 == nil) != (e2 == nil) {
			t.Fatalf("引擎 %v 参照 %v", e1, e2)
		}
	}
	et, _ := engine.getTable("TARGET")
	for _, row := range et.snapshotRows() {
		t.Logf("ENG: %v", row.Values)
	}
	for _, row := range ref.tables["TARGET"].rows {
		t.Logf("REF: %v", row)
	}
}
