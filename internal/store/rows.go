package store

import "database/sql"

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

// Strings collects the only column of a query.
func Strings(rows *sql.Rows, err error) ([]string, error) {
	return Collect(rows, err, func(row Scanner) (s string, err error) { err = row.Scan(&s); return s, err })
}

// Null is s, or NULL when s is empty.
func Null(s string) any {
	if s == "" {
		return nil
	}
	return s
}
