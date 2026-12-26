package schema

// splitMigrationBody splits a frozen migration body into individually
// executable statements, each keeping its leading comments and its trailing
// semicolon. Chunks that carry no executable content (pure whitespace or
// comments between statements) are dropped rather than sent.
//
// Why statement-by-statement at all (#8818): Dolt's server executes a
// multi-statement batch past a statement that errors — measured on dolt
// 2.6.0, an account without ALTER runs a body whose guarded ALTER is denied:
// the statements before it apply, the denial is returned, and the statements
// AFTER it still run and stream their results behind the error. go-sql-driver
// cannot consume those: mysqlRows.nextResultSet clears the
// more-results-exists flag when it reads the error packet, so no later Close
// or drain ever reads past it, and the next command on that pinned connection
// dies with "busy buffer". A body executed one statement at a time cannot
// strand that tail — a failing statement is the batch's last unread response,
// exactly the shape that leaves the connection clean — which is what lets the
// failed-step revert (#8818) keep using the pinned connection to read
// dolt_status and check the step's tables out after a denied mid-body
// statement.
//
// The grammar is the one the frozen migration files actually use (verified by
// TestSplitMigrationBodyCoversEveryFrozenBody): -- line comments (only when
// the second dash is followed by whitespace or end-of-line, MySQL's rule, so
// decrements never open one), /* */ block comments, '...' and "..." strings
// with backslash escapes and doubled quotes, and `backtick` identifiers. No
// frozen body carries a client-side DELIMITER directive — the driver rejects
// them, so the files cannot contain one — and # line comments are honored
// defensively. A mis-split fails closed: a boundary invented inside a string
// sends an unbalanced-quote statement the server rejects loudly, and a missed
// boundary merely sends two statements as one batch, which Dolt accepts.
//
// sqlText is always a compile-time embedded migration body (frozen once
// merged per scripts/check-migration-hygiene.sh) or that body with a
// compile-time, hash-gated execution plan applied — never runtime or user
// input; see execMigrationBody's SAST note.
func splitMigrationBody(sqlText string) []string {
	var (
		stmts      []string
		chunkStart int
		hasContent bool
	)
	n := len(sqlText)
	i := 0
	for i < n {
		c := sqlText[i]
		switch c {
		case '\'', '"':
			i = skipQuoted(sqlText, i)
			hasContent = true
		case '`':
			i = skipBackquoted(sqlText, i)
			hasContent = true
		case '-':
			if i+1 < n && sqlText[i+1] == '-' && (i+2 >= n || isBodySpace(sqlText[i+2])) {
				for i < n && sqlText[i] != '\n' {
					i++
				}
			} else {
				i++
				hasContent = true
			}
		case '#':
			for i < n && sqlText[i] != '\n' {
				i++
			}
		case '/':
			if i+1 < n && sqlText[i+1] == '*' {
				i += 2
				for i < n && !(sqlText[i] == '*' && i+1 < n && sqlText[i+1] == '/') {
					i++
				}
				i += 2 // past the closing */ (or past EOF for an unterminated comment)
			} else {
				i++
				hasContent = true
			}
		case ';':
			if hasContent {
				stmts = append(stmts, sqlText[chunkStart:i+1])
			}
			i++
			chunkStart = i
			hasContent = false
		default:
			if !isBodySpace(c) {
				hasContent = true
			}
			i++
		}
	}
	if hasContent {
		stmts = append(stmts, sqlText[chunkStart:])
	}
	return stmts
}

// skipQuoted returns the index just past a '...' or "..." literal opened at
// i, honoring backslash escapes and doubled quotes. An unterminated literal
// runs to the end of the text; the server rejects that statement loudly.
func skipQuoted(sqlText string, i int) int {
	quote := sqlText[i]
	n := len(sqlText)
	i++
	for i < n {
		switch sqlText[i] {
		case '\\':
			i += 2
		case quote:
			if i+1 < n && sqlText[i+1] == quote {
				i += 2
				continue
			}
			return i + 1
		default:
			i++
		}
	}
	return n
}

// skipBackquoted returns the index just past a `...` identifier opened at i,
// honoring doubled backticks.
func skipBackquoted(sqlText string, i int) int {
	n := len(sqlText)
	i++
	for i < n {
		if sqlText[i] == '`' {
			if i+1 < n && sqlText[i+1] == '`' {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return n
}

// isBodySpace reports whether c is whitespace between statements. Only the
// characters the frozen files actually contain matter; the set is MySQL's.
func isBodySpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}
