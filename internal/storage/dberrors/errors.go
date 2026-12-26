package dberrors

import (
	"database/sql"
	"errors"
	"regexp"
	"strings"

	mysql "github.com/go-sql-driver/mysql"
)

// IsNoRows reports whether err is a "no rows in result set" error — a single-row
// query (QueryRow/Scan) that matched nothing. Repository Get methods surface a
// missing row as the bare sql.ErrNoRows; classifying it here lets callers detect
// a missing row without importing database/sql into higher layers.
func IsNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

var (
	quotedTableMissingPattern   = regexp.MustCompile(`(?i)\btable\s+'[^']+'\s+(doesn't exist|does not exist)\b`)
	unquotedTableMissingPattern = regexp.MustCompile("(?i)^table\\s+`?[^\\s'`]+`?\\s+(doesn't exist|does not exist)\\b")
)

// IsTableNotExist reports whether err is specifically a MySQL/Dolt
// table-not-found error. It intentionally does not classify missing columns,
// schemas, or other objects as optional-table absence.
func IsTableNotExist(err error) bool {
	if err == nil {
		return false
	}

	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return mysqlErr.Number == 1146
	}

	s := strings.ToLower(err.Error())
	return strings.Contains(s, "error 1146") ||
		quotedTableMissingPattern.MatchString(s) ||
		unquotedTableMissingPattern.MatchString(s)
}

var missingTableNamePatterns = []*regexp.Regexp{
	// go-mysql-server (embedded Dolt and sql-server alike): "table not found: x".
	regexp.MustCompile("(?i)table not found:\\s*`?([^\\s'`,;]+)`?"),
	// Stock MySQL: "Table 'schema.x' doesn't exist".
	regexp.MustCompile(`(?i)\btable\s+'([^']+)'\s+(?:doesn't exist|does not exist)\b`),
	// Same, unquoted or backticked.
	regexp.MustCompile("(?i)\\btable\\s+`?([^\\s'`]+)`?\\s+(?:doesn't exist|does not exist)\\b"),
}

// MissingTableName returns the table named by a table-not-exist error, with any
// schema qualifier stripped. It reports false when err is not a table-not-exist
// error (as IsTableNotExist classifies it) or when the message names no table,
// so callers that tolerate one specific optional table cannot accidentally
// tolerate a different missing one.
func MissingTableName(err error) (string, bool) {
	if !IsTableNotExist(err) {
		return "", false
	}
	for _, pattern := range missingTableNamePatterns {
		m := pattern.FindStringSubmatch(err.Error())
		if m == nil {
			continue
		}
		name := strings.Trim(m[1], "`'\"")
		if i := strings.LastIndex(name, "."); i >= 0 {
			name = name[i+1:]
		}
		if name != "" {
			return name, true
		}
	}
	return "", false
}

// IsMissingTable reports whether err is a table-not-exist error naming exactly
// the given table. Use it instead of IsTableNotExist wherever a query's FROM
// clause spans more than one table and only one of them is optional: a blanket
// table-not-exist check over a joined FROM tolerates the absence of tables the
// tolerance was never written for.
func IsMissingTable(err error, table string) bool {
	name, ok := MissingTableName(err)
	return ok && strings.EqualFold(name, table)
}

// IsAccessDenied reports whether err is a MySQL/Dolt privilege refusal: the
// connected user lacks the right to run the statement. Covers 1044
// (ER_DBACCESS_DENIED_ERROR), 1045 (ER_ACCESS_DENIED_ERROR), 1142
// (ER_TABLEACCESS_DENIED_ERROR), 1143 (ER_COLUMNACCESS_DENIED_ERROR) and
// 1227 (ER_SPECIFIC_ACCESS_DENIED_ERROR). Callers use it to classify a
// deliberately read-only-privileged client, which is a configuration, not a
// fault worth repeating warnings about.
func IsAccessDenied(err error) bool {
	if err == nil {
		return false
	}

	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		switch mysqlErr.Number {
		case 1044, 1045, 1142, 1143, 1227:
			return true
		}
		return false
	}

	s := strings.ToLower(err.Error())
	return strings.Contains(s, "access denied") || strings.Contains(s, "command denied")
}

// IsDuplicateKey reports whether err is a uniqueness violation: MySQL 1062
// (ER_DUP_ENTRY) and its multi-row sibling 1586 (ER_DUP_ENTRY_WITH_KEY_NAME).
// Dolt reports both through the same codes.
func IsDuplicateKey(err error) bool {
	if err == nil {
		return false
	}

	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return mysqlErr.Number == 1062 || mysqlErr.Number == 1586
	}

	s := strings.ToLower(err.Error())
	return strings.Contains(s, "error 1062") || strings.Contains(s, "error 1586") ||
		strings.Contains(s, "duplicate primary key") || strings.Contains(s, "duplicate entry")
}

// IsMissingForeignKeyTarget reports whether err is the integrity-constraint
// violation a write hits when it references a row that does not exist: MySQL
// 1452 (ER_NO_REFERENCED_ROW_2) and its older 1216 (ER_NO_REFERENCED_ROW).
// It deliberately does not classify 1451 (ER_ROW_IS_REFERENCED_2), which is
// the opposite direction — deleting a row other rows still point at.
func IsMissingForeignKeyTarget(err error) bool {
	if err == nil {
		return false
	}

	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return mysqlErr.Number == 1452 || mysqlErr.Number == 1216
	}

	s := strings.ToLower(err.Error())
	return strings.Contains(s, "error 1452") || strings.Contains(s, "error 1216")
}

// valueTooLongColumnPattern extracts the column a width refusal names: Dolt's
// "string '…' is too large for column 'id'" and MySQL's 1406 "Data too long
// for column 'payload' at row 1".
var valueTooLongColumnPattern = regexp.MustCompile(`(?i)(?:is too large|data too long) for column '([^']*)'`)

// ValueTooLongColumn reports whether err is a backend refusing a value wider
// than its column, and the column it names ("" when the error names none):
// MySQL 1406 (ER_DATA_TOO_LONG), and Dolt's "string '…' is too large for
// column '…'", which it reports under the generic 1105.
//
// It is the CALLER'S input refused by the schema, not a fault, so a write path
// may answer it as a validation refusal — but never by quoting err: Dolt's and
// MySQL's texts quote (or locate) the offending value, which is row content.
//
// Ported from bd-enterprise (internal/storage/dberrors/errors.go@b5794e35),
// contributed by gascity under the MIT license; the PostgreSQL arm is
// bd-enterprise's own and stays there.
func ValueTooLongColumn(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		if mysqlErr.Number != 1406 && mysqlErr.Number != 1105 {
			return "", false
		}
		if m := valueTooLongColumnPattern.FindStringSubmatch(mysqlErr.Message); m != nil {
			return m[1], true
		}
		return "", mysqlErr.Number == 1406
	}
	if m := valueTooLongColumnPattern.FindStringSubmatch(err.Error()); m != nil {
		return m[1], true
	}
	return "", false
}
