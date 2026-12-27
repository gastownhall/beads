package managedroot

import (
	"context"
	"crypto/sha1" //nolint:gosec // G505: mysql_native_password stores SHA1(SHA1(password)); NativeHash computes that stored form, it is not a security primitive of bd's
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	mysql "github.com/go-sql-driver/mysql"

	"github.com/steveyegge/beads/internal/storage/sqltap"
)

// RootUser is the account a managed server's root password belongs to.
const RootUser = "root"

// RootHost is the host part of the root account a managed server creates:
// Dolt creates root@localhost, and loopback TCP connections authenticate
// against it.
const RootHost = "localhost"

// ApplyTimeout bounds all of Apply's and CloseEmpty's work against the
// server. A listener that accepts connections but never completes the MySQL
// handshake would otherwise hold its caller forever. It is below the 15s a bd
// client waits for a proxied server to start, so a proxy child that cannot
// apply the password says why before the client gives up on it. A var so
// tests can shorten it.
var ApplyTimeout = 10 * time.Second

// ApplyError is a failure to give a managed server's root account its stored
// password, or to make it refuse the empty one: a server that must not be
// handed to any client, and a failure no retry fixes. The proxy child exits
// with a dedicated status for it (see db-proxy-child), so the client stops
// respawning it and reports this error.
type ApplyError struct{ Err error }

func (e *ApplyError) Error() string { return e.Err.Error() }
func (e *ApplyError) Unwrap() error { return e.Err }

// IsApplyError reports whether err is, or wraps, an ApplyError.
func IsApplyError(err error) bool {
	var ae *ApplyError
	return errors.As(err, &ae)
}

// Apply makes sure the server reached through dsnFor accepts password for
// the root account and refuses root with an empty password, and reports
// whether it had to change the account. Dolt applies DOLT_ROOT_PASSWORD only
// when it creates the account, so a server whose account was created
// passwordless (by a bd from before the stored password) keeps accepting the
// empty password until it is changed here: the account an empty-password
// login matches gets password, set by its mysql_native_password hash so the
// password itself never appears in a statement the server could log. dsnFor
// returns the DSN for the root account with the given password. It gives up,
// with an error, after ApplyTimeout; the caller must then not use the server.
//
// This depends on Dolt keeping the mysql_native_password method, which
// MySQL 9 dropped: a Dolt without it fails the ALTER, and the caller fails
// closed.
func Apply(ctx context.Context, dsnFor func(password string) string, password string) (changed bool, err error) {
	if !Valid(password) {
		return false, errors.New("root password: refusing to apply a malformed password")
	}
	ctx, cancel := context.WithTimeout(ctx, ApplyTimeout)
	defer cancel()

	storedErr := pingDSN(ctx, dsnFor(password))
	if storedErr != nil && !IsAccessDenied(storedErr) {
		return false, fmt.Errorf("root password: connect as %s: %w", RootUser, storedErr)
	}
	// Whether or not the stored password works, an empty one must not.
	changed, err = CloseEmpty(ctx, dsnFor, password)
	if err != nil {
		return changed, err
	}
	if storedErr == nil && !changed {
		return false, nil
	}
	if err := pingDSN(ctx, dsnFor(password)); err != nil {
		if IsAccessDenied(err) {
			return changed, fmt.Errorf("root password: the server refuses %s both with the password stored in %s and with an empty one, "+
				"so its root account has some other password (was %s replaced or deleted after the account got its password?). "+
				"Put the original file back; or, with the server stopped (bd dolt stop), move the server's .doltcfg/privileges.db aside "+
				"(it also holds any other SQL accounts and grants) so the next start gives %s the stored password: %w",
				RootUser, FileName, FileName, RootUser, err)
		}
		return changed, fmt.Errorf("root password: connect as %s after setting its password: %w", RootUser, err)
	}
	return changed, nil
}

// emptyDSN is the DSN that reaches the same server dsnFor(password) reaches
// but with an empty password, keeping that DSN's protections (the literal
// 127.0.0.1, the pinned key, the guarded network): the empty-password
// connections CloseEmpty makes to close or check the root account must reach
// the same loopback server the stored password does, not a squatter the
// configured host might resolve to. It falls back to dsnFor("") only when the
// stored DSN cannot be re-parsed, which never happens for bd's own builders.
func emptyDSN(dsnFor func(password string) string, password string) string {
	if empty, err := ProtectedEmptyDSN(dsnFor(password)); err == nil {
		return empty
	}
	return dsnFor("")
}

// CloseEmpty sets password on the account root logs in as with an empty
// password, when it can, and reports whether it did. It fails when root can
// still log in with an empty password afterwards, or when the account the
// empty login matched is not root's. Callers bound it with a context; Apply
// does so with ApplyTimeout. The empty-password connections reach the same
// loopback server as the stored-password one (emptyDSN).
func CloseEmpty(ctx context.Context, dsnFor func(password string) string, password string) (bool, error) {
	if !Valid(password) {
		return false, errors.New("root password: refusing to apply a malformed password")
	}
	empty := emptyDSN(dsnFor, password)
	db, err := sql.Open(sqltap.MySQLDriverName, empty)
	if err != nil {
		return false, fmt.Errorf("root password: open: %w", err)
	}
	defer func() { _ = db.Close() }()
	conn, err := db.Conn(ctx)
	if err != nil {
		if IsAccessDenied(err) {
			return false, nil
		}
		return false, fmt.Errorf("root password: check that %s with an empty password is refused: %w", RootUser, err)
	}
	defer func() { _ = conn.Close() }()

	var current string
	if err := conn.QueryRowContext(ctx, "SELECT CURRENT_USER()").Scan(&current); err != nil {
		return false, fmt.Errorf("root password: read the account an empty-password login matched: %w", err)
	}
	user, host, ok := splitAccount(current)
	if !ok || user != RootUser {
		return false, fmt.Errorf("root password: %s with an empty password logs in as %q; not changing that account", RootUser, current)
	}
	if _, err := conn.ExecContext(ctx, alterStatement(user, host, password)); err != nil {
		return false, fmt.Errorf("root password: set the stored password on the existing account %s: %w", current, err)
	}
	_ = conn.Close()
	switch err := pingDSN(ctx, empty); {
	case err == nil:
		return true, fmt.Errorf("root password: %s can still log in with an empty password after the stored password was set on %s", RootUser, current)
	case !IsAccessDenied(err):
		return true, fmt.Errorf("root password: check that %s with an empty password is refused: %w", RootUser, err)
	}
	return true, nil
}

// alterStatement sets password on user@host by its mysql_native_password
// hash. user and host have passed splitAccount (or are RootUser and a host
// that matched accountHostRE), so neither can break out of its quoted
// literal; nor can the hash, which is '*' and hex.
func alterStatement(user, host, password string) string {
	return fmt.Sprintf("ALTER USER '%s'@'%s' IDENTIFIED WITH mysql_native_password AS '%s'", user, host, NativeHash(password))
}

// accountHostRE is the host part of an account bd will alter: a host name, an
// IP literal or a wildcard pattern, nothing that needs quoting.
var accountHostRE = regexp.MustCompile(`^[A-Za-z0-9._%:-]+$`)

// splitAccount splits CURRENT_USER()'s user@host.
func splitAccount(account string) (user, host string, ok bool) {
	i := strings.LastIndex(account, "@")
	if i <= 0 || i == len(account)-1 {
		return "", "", false
	}
	user, host = account[:i], account[i+1:]
	return user, host, accountHostRE.MatchString(host)
}

// NativeHash is password as mysql_native_password stores it: '*' and the
// upper-case hex of SHA1(SHA1(password)).
func NativeHash(password string) string {
	first := sha1.Sum([]byte(password)) //nolint:gosec // G401: the mysql_native_password stored form, not a choice of hash
	second := sha1.Sum(first[:])        //nolint:gosec // G401: as above
	return "*" + strings.ToUpper(hex.EncodeToString(second[:]))
}

func pingDSN(ctx context.Context, dsn string) error {
	db, err := sql.Open(sqltap.MySQLDriverName, dsn)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return db.PingContext(ctx)
}

// IsAccessDenied reports whether err is the server refusing a login (MySQL
// error 1045).
func IsAccessDenied(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1045
}

// expectedAccounts are the exact user@host accounts a managed Dolt server
// has: root on the loopback spellings and at % (DOLT_ROOT_HOST), Dolt's
// locked event scheduler account, and the ephemeral account a dolt
// sql-server makes for the dolt CLI on its host. Any other account, including
// another host for one of these users, is listed.
var expectedAccounts = map[string]bool{
	RootUser + "@localhost":         true,
	RootUser + "@127.0.0.1":         true,
	RootUser + "@::1":               true,
	RootUser + "@%":                 true,
	"event_scheduler@localhost":     true,
	"__dolt_local_user__@localhost": true,
}

// Querier is the subset of *sql.DB and *sql.Conn UnexpectedAccounts needs.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// UnexpectedAccounts lists the server's SQL accounts other than
// expectedAccounts, as 'user'@'host' with every character outside a safe
// set replaced by '?' (an account name is chosen by whoever created it, and
// the list is printed to a terminal and kept in a file). An account with no
// password is marked so, since it lets anyone on the host log in. On a
// server whose root account had no password, any local user could have
// created them.
func UnexpectedAccounts(ctx context.Context, q Querier) ([]string, error) {
	rows, err := q.QueryContext(ctx, "SELECT user, host, authentication_string = '' FROM mysql.user")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var user, host string
		var noPassword bool
		if err := rows.Scan(&user, &host, &noPassword); err != nil {
			return nil, err
		}
		if expectedAccounts[user+"@"+host] {
			continue
		}
		a := "'" + safeAccountPart(user) + "'@'" + safeAccountPart(host) + "'"
		if noPassword {
			a += " (no password)"
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// safeAccountPart is s with every character outside letters, digits and
// _ . % : - replaced by '?', at most 64 characters.
func safeAccountPart(s string) string {
	var b strings.Builder
	for i, r := range s {
		if i >= 64 {
			b.WriteString("...")
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '.', r == '%', r == ':', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('?')
		}
	}
	return b.String()
}

// UnexpectedAccountsWarning is the warning for accounts UnexpectedAccounts
// listed on the server whose data is in dataDir.
func UnexpectedAccountsWarning(dataDir string, accounts []string) string {
	return fmt.Sprintf("Warning: the Dolt server for %s has SQL accounts besides root: %s. "+
		"While its root account had no password, any local user could connect as root and create accounts; "+
		"an account with no password still lets anyone on this host log in. "+
		"List them with: bd sql \"SELECT user, host FROM mysql.user\". "+
		"If you did not create these, remove them (bd sql \"DROP USER 'name'@'host'\"), or stop the server (bd dolt stop) "+
		"and move the privileges file its config names (.doltcfg/privileges.db by default) aside, which drops every account but root.",
		dataDir, strings.Join(accounts, ", "))
}

var warnedAccounts sync.Map // data directory -> struct{}

// WarnUnexpectedAccounts lists the unexpected accounts of the server q
// reaches, whose data is in dataDir (UnexpectedAccounts), and writes the
// warning for them to w once per data directory and process. A failed
// listing is not reported: the warning is advice, not a check.
func WarnUnexpectedAccounts(ctx context.Context, q Querier, dataDir string, w io.Writer) {
	if _, done := warnedAccounts.Load(dataDir); done {
		return
	}
	accounts, err := UnexpectedAccounts(ctx, q)
	if err != nil || len(accounts) == 0 {
		return
	}
	if _, done := warnedAccounts.LoadOrStore(dataDir, struct{}{}); done {
		return
	}
	_, _ = fmt.Fprintln(w, UnexpectedAccountsWarning(dataDir, accounts))
}

// WarnUnexpectedAccountsAt is WarnUnexpectedAccounts over a connection of
// its own to dsn, which logs in as root with the managed root password.
func WarnUnexpectedAccountsAt(ctx context.Context, dsn, dataDir string, w io.Writer) {
	if _, done := warnedAccounts.Load(dataDir); done {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, ApplyTimeout)
	defer cancel()
	db, err := sql.Open(sqltap.MySQLDriverName, dsn)
	if err != nil {
		return
	}
	defer func() { _ = db.Close() }()
	WarnUnexpectedAccounts(ctx, db, dataDir, w)
}
