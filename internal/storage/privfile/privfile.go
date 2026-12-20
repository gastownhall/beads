// Package privfile changes the root accounts in a managed Dolt server's
// privileges file in this process, through the Dolt library, with no server
// running: no dolt CLI, no login and no connection is involved.
package privfile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	gmssql "github.com/dolthub/go-mysql-server/sql"
	"github.com/dolthub/go-mysql-server/sql/mysql_db"

	"github.com/steveyegge/beads/internal/managedroot"
)

// privilegesMax bounds the privileges file ReadPrivateFile accepts.
const privilegesMax = 64 << 20

// privilegesPersister captures the bytes MySQLDb.Persist produces.
type privilegesPersister struct{ data []byte }

func (p *privilegesPersister) Persist(_ *gmssql.Context, data []byte) error {
	p.data = append([]byte(nil), data...)
	return nil
}

// loadPrivileges reads privFile (this user's regular file, never through a
// symlink) into an in-memory account table, as the Dolt server loads it.
func loadPrivileges(privFile string) (*mysql_db.MySQLDb, error) {
	data, err := managedroot.ReadPrivateFile(privFile, privilegesMax)
	if err != nil {
		return nil, fmt.Errorf("root password: read the privileges file: %w", err)
	}
	db := mysql_db.CreateEmptyMySQLDb()
	if err := db.LoadData(gmssql.NewEmptyContext(), data); err != nil {
		return nil, fmt.Errorf("root password: the privileges file %s cannot be read: %w", privFile, err)
	}
	return db, nil
}

// editPrivileges loads privFile, lets edit change the root accounts (it
// reports whether it changed any), and when it did writes the file back
// (temp file renamed over it, mode 0600) and reloads it to check that the
// change holds. Nothing goes through the dolt CLI or a server: there is no
// connection to hand a credential to, and nothing it reports carries a hash.
func editPrivileges(privFile string, edit func(root []*mysql_db.User) bool, check func(root []*mysql_db.User) error) (bool, error) {
	db, err := loadPrivileges(privFile)
	if err != nil {
		return false, err
	}
	ed := db.Editor()
	root := ed.GetUsersByUsername(managedroot.RootUser)
	changed := edit(root)
	if changed {
		for _, u := range root {
			ed.PutUser(u)
		}
	}
	var p privilegesPersister
	if changed {
		db.SetPersister(&p)
		if err := db.Persist(gmssql.NewEmptyContext(), ed); err != nil {
			ed.Close()
			return false, fmt.Errorf("root password: serialize the privileges file: %w", err)
		}
	}
	ed.Close()
	if changed {
		if err := managedroot.WritePrivateFile(privFile, p.data); err != nil {
			return false, err
		}
	}
	after, err := loadPrivileges(privFile)
	if err != nil {
		return changed, err
	}
	red := after.Editor()
	defer red.Close()
	return changed, check(red.GetUsersByUsername(managedroot.RootUser))
}

// SecureOffline sets password, by its mysql_native_password hash, on every
// root account in the server's privileges file that has no password, before
// the server starts, so the server never accepts root with an empty
// password. It reports whether it changed any account. It edits the file in
// this process through the Dolt library, as the server would on ALTER USER,
// so no login, CLI or other server is involved.
//
// It must run with no server serving the data (the caller holds the
// server's start lock). A failure is fatal for the start.
func SecureOffline(_ context.Context, c managedroot.OfflineCommand, password string) (bool, error) {
	if !managedroot.Valid(password) {
		return false, errors.New("root password: refusing to apply a malformed password")
	}
	hash := managedroot.NativeHash(password)
	return editPrivileges(c.PrivFile, func(root []*mysql_db.User) bool {
		changed := false
		for _, u := range root {
			if u.AuthString == "" {
				u.Plugin = "mysql_native_password"
				u.AuthString = hash
				u.PasswordLastChanged = time.Now().UTC()
				changed = true
			}
		}
		return changed
	}, func(root []*mysql_db.User) error {
		var left []string
		for _, u := range root {
			if u.AuthString == "" {
				left = append(left, u.Host)
			}
		}
		if len(left) > 0 {
			return fmt.Errorf("root password: %s@%s still has no password after the stored password was set on it", managedroot.RootUser, strings.Join(left, ", "+managedroot.RootUser+"@"))
		}
		return nil
	})
}

// ClearRoot takes password, a managed server's root password, off that
// server's root accounts, with no server running: every root account whose
// stored hash is password's (NativeHash) gets an empty password, and
// ClearRoot then checks that none still has it. A root account with any
// other password (one an operator set) is left as it is. The reverse
// migrations out of proxied-server mode, and a start on the shared server's
// data, run it, so the accounts proxied mode secured return to the
// passwordless state server and shared-server mode serve. Like
// SecureOffline it edits the privileges file in this process.
func ClearRoot(_ context.Context, c managedroot.OfflineCommand, password string) error {
	if !managedroot.Valid(password) {
		return errors.New("root password: refusing to clear a malformed password")
	}
	hash := managedroot.NativeHash(password)
	_, err := editPrivileges(c.PrivFile, func(root []*mysql_db.User) bool {
		changed := false
		for _, u := range root {
			if strings.EqualFold(u.AuthString, hash) {
				u.AuthString = ""
				u.PasswordLastChanged = time.Now().UTC()
				changed = true
			}
		}
		return changed
	}, func(root []*mysql_db.User) error {
		var left []string
		for _, u := range root {
			if strings.EqualFold(u.AuthString, hash) {
				left = append(left, u.Host)
			}
		}
		if len(left) > 0 {
			return fmt.Errorf("root password: %s@%s still has the stored password after it was cleared", managedroot.RootUser, strings.Join(left, ", "+managedroot.RootUser+"@"))
		}
		return nil
	})
	return err
}

// RootHoldsPassword reports whether a root account in privFile has
// password's hash: the privileges file the server reads already knows that
// password (a restored backup, a copied root).
func RootHoldsPassword(privFile, password string) bool {
	if privFile == "" || !managedroot.Valid(password) {
		return false
	}
	db, err := loadPrivileges(privFile)
	if err != nil {
		return false
	}
	rd := db.Editor()
	defer rd.Close()
	hash := managedroot.NativeHash(password)
	for _, u := range rd.GetUsersByUsername(managedroot.RootUser) {
		if strings.EqualFold(u.AuthString, hash) {
			return true
		}
	}
	return false
}

// HasPasswordlessRoot reports whether a root account in privFile has no
// password: the account an older bd's server left, which accepts root with an
// empty password. It is false for a privileges file whose root accounts all
// have a password, or that has none, and for one it cannot read.
func HasPasswordlessRoot(privFile string) bool {
	passwordless, _ := PasswordlessRoot(privFile)
	return passwordless
}

// PasswordlessRoot is HasPasswordlessRoot that also reports whether bd could
// read privFile at all (ok false: missing, not this user's regular file, too
// large, or not loadable), so a caller can tell "no passwordless root" from
// "cannot tell".
func PasswordlessRoot(privFile string) (passwordless, ok bool) {
	if privFile == "" {
		return false, false
	}
	db, err := loadPrivileges(privFile)
	if err != nil {
		return false, false
	}
	rd := db.Editor()
	defer rd.Close()
	for _, u := range rd.GetUsersByUsername(managedroot.RootUser) {
		if u.AuthString == "" {
			return true, true
		}
	}
	return false, true
}

// HasRootAccount reports whether privFile has any root account. It is false
// for a file it cannot read.
func HasRootAccount(privFile string) bool {
	if privFile == "" {
		return false
	}
	db, err := loadPrivileges(privFile)
	if err != nil {
		return false
	}
	rd := db.Editor()
	defer rd.Close()
	return len(rd.GetUsersByUsername(managedroot.RootUser)) > 0
}
