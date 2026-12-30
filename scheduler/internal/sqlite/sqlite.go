// Package sqlite opens databases the way Python's sqlite3 module does (5 s busy wait) and
// reads rows with less overhead than database/sql, which matters for reports over 100,000s
// of rows.
package sqlite

import (
	"database/sql/driver"
	"io"

	sqlite3 "github.com/mattn/go-sqlite3"
)

type Conn struct{ c *sqlite3.SQLiteConn }

// Open takes a path or a file: URI.
func Open(name string) (*Conn, error) {
	c, err := (&sqlite3.SQLiteDriver{}).Open(name)
	if err != nil {
		return nil, err
	}
	return &Conn{c.(*sqlite3.SQLiteConn)}, nil
}

func (c *Conn) Close() { c.c.Close() }

func values(args []any) []driver.Value {
	out := make([]driver.Value, len(args))
	for i, a := range args {
		if n, ok := a.(int); ok {
			a = int64(n)
		}
		out[i] = a
	}
	return out
}

func (c *Conn) Exec(query string, args ...any) error {
	_, err := c.c.Exec(query, values(args))
	return err
}

// Row is one result row. Numbers come back as int64 or float64, text as string, NULL as nil.
type Row []driver.Value

func (r Row) Str(i int) string {
	switch v := r[i].(type) {
	case string:
		return v
	case []byte:
		return string(v)
	}
	return ""
}

func (r Row) Float(i int) float64 {
	switch v := r[i].(type) {
	case float64:
		return v
	case int64:
		return float64(v)
	}
	return 0
}

func (r Row) Int(i int) int64 {
	switch v := r[i].(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	}
	return 0
}

// Each calls f for every row. The row is reused between calls.
func (c *Conn) Each(query string, args []any, f func(Row)) error {
	rows, err := c.c.Query(query, values(args))
	if err != nil {
		return err
	}
	defer rows.Close()
	return each(rows, f)
}

func each(rows driver.Rows, f func(Row)) error {
	row := make(Row, len(rows.Columns()))
	for {
		if err := rows.Next(row); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		f(row)
	}
}

// One returns the first row, or nil if there is none.
func (c *Conn) One(query string, args ...any) (Row, error) {
	var out Row
	err := c.Each(query, args, func(r Row) {
		if out == nil {
			out = append(Row{}, r...)
		}
	})
	return out, err
}

// Stmt is a prepared statement.
type Stmt struct{ s driver.Stmt }

func (c *Conn) Prepare(query string) (*Stmt, error) {
	s, err := c.c.Prepare(query)
	return &Stmt{s}, err
}

func (s *Stmt) Exec(args ...any) error { _, err := s.s.Exec(values(args)); return err }
func (s *Stmt) Close()                 { s.s.Close() }

func (s *Stmt) Each(args []any, f func(Row)) error {
	rows, err := s.s.Query(values(args))
	if err != nil {
		return err
	}
	defer rows.Close()
	return each(rows, f)
}

// Tx runs f in a transaction, undoing it if f fails.
func (c *Conn) Tx(f func() error) error {
	if err := c.Exec("BEGIN"); err != nil {
		return err
	}
	if err := f(); err != nil {
		c.Exec("ROLLBACK")
		return err
	}
	return c.Exec("COMMIT")
}
