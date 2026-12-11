package pgschema

import "testing"

func TestDestructive(t *testing.T) {
	p := &Plan{Steps: []Step{
		{SQL: "CREATE TABLE a (id int);"},
		{SQL: "ALTER TABLE a ADD COLUMN b text;"},
		{SQL: "ALTER TABLE a DROP COLUMN c;"},
		{SQL: "DROP INDEX IF EXISTS a_idx;"},
		{SQL: "REVOKE ALL ON FUNCTION f() FROM PUBLIC;"},
		{SQL: "REVOKE SELECT ON TABLE a FROM app_rw;"},
		{SQL: "GRANT SELECT ON TABLE a TO app_rw;"},
		{SQL: "CREATE OR REPLACE FUNCTION dropped() RETURNS int AS $$ SELECT 1 $$ LANGUAGE sql;"},
	}}
	got := p.Destructive()
	want := []string{"ALTER TABLE a DROP COLUMN c;", "DROP INDEX IF EXISTS a_idx;", "REVOKE SELECT ON TABLE a FROM app_rw;"}
	if len(got) != len(want) {
		t.Fatalf("got %q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}
