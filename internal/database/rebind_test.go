package database

import "testing"

func TestRebind(t *testing.T) {
	cases := []struct{ in, want string }{
		{"SELECT * FROM users WHERE id = ?1", "SELECT * FROM users WHERE id = $1"},
		{"UPDATE t SET a = ?1, b = ?2 WHERE c = ?1", "UPDATE t SET a = $1, b = $2 WHERE c = $1"},
		{"INSERT INTO t VALUES (?, ?)", "INSERT INTO t VALUES ($1, $2)"},
		{"SELECT '?1' AS literal, ?2", "SELECT '?1' AS literal, $2"},
		{`SELECT "a?" FROM t WHERE x = ?10`, `SELECT "a?" FROM t WHERE x = $10`},
		{"SELECT count(*) FROM users WHERE role = 'admin' AND active", "SELECT count(*) FROM users WHERE role = 'admin' AND active"},
	}
	for _, c := range cases {
		if got := rebind(c.in); got != c.want {
			t.Errorf("rebind(%q) = %q, want %q", c.in, got, c.want)
		}
		if got := rebind(c.in); got != c.want { // the second call answers from the cache
			t.Errorf("cached rebind(%q) = %q", c.in, got)
		}
	}
}
