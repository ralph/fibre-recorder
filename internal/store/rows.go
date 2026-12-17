package store

import (
	"database/sql"
	"strings"
)

// In is a list for `x IN …` with a placeholder for each value, and the
// values as arguments. Without values it's `(NULL)`, which nothing is in.
func In[T any](vs []T) (string, []any) {
	if len(vs) == 0 {
		return "(NULL)", nil
	}
	args := make([]any, len(vs))
	for i, v := range vs {
		args[i] = v
	}
	return "(?" + strings.Repeat(", ?", len(vs)-1) + ")", args
}

// Scanner is a *sql.Row or *sql.Rows.
type Scanner interface{ Scan(...any) error }

// Collect scans every row; err is the query's.
func Collect[T any](rows *sql.Rows, err error, scan func(Scanner) (T, error)) ([]T, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Null is s, or NULL when s is empty.
func Null(s string) any {
	if s == "" {
		return nil
	}
	return s
}
