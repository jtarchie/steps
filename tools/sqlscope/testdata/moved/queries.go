// Package moved is a fixture: its one statement is on a table whose DDL lives in schema.sql, where the checker cannot read it.
package moved

const query = `DELETE FROM hidden WHERE id = ?`
