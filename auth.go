package main

import (
	"bufio"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Accounts and sessions (C10, C12, C13, C14). Roles stored in the database
// are admin and user; a guest is anyone not logged in.

const authSchema = `
CREATE TABLE IF NOT EXISTS users (
	id          INTEGER PRIMARY KEY,
	name        TEXT NOT NULL UNIQUE,
	role        TEXT NOT NULL CHECK (role IN ('admin', 'user')),
	pass_hash   BLOB NOT NULL,
	pass_salt   BLOB NOT NULL,
	pass_iter   INTEGER NOT NULL,
	must_change INTEGER NOT NULL DEFAULT 0,
	created     INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
	token_hash BLOB PRIMARY KEY,   -- sha256 of the cookie value; the token itself is never stored
	user       INTEGER NOT NULL,   -- users.id
	expires    INTEGER NOT NULL    -- unix ms
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS sessions_user ON sessions(user);
`

const (
	roleAdmin = "admin"
	roleUser  = "user"
	roleGuest = "guest"

	defaultAdminName = "admin"
	defaultAdminPass = "admin"
	minPasswordLen   = 8
	sessionTTL       = 30 * 24 * time.Hour
)

// pbkdf2Iter is the PBKDF2-SHA256 work factor for new hashes (OWASP 2023
// figure). Each row stores its own count, so raising it later is safe.
// Tests lower it.
var pbkdf2Iter = 600_000

var (
	errBadLogin    = errors.New("wrong user or password")
	errLastAdmin   = errors.New("this would leave no admin account")
	errNoUser      = errors.New("no such user")
	errUserExists  = errors.New("user already exists")
	errBadRole     = errors.New("role must be admin or user")
	errBadName     = errors.New("user name must be 1-64 characters, without ':' or spaces")
	errShortPass   = fmt.Errorf("password must be at least %d characters", minPasswordLen)
	errSamePass    = errors.New("new password must differ from the old one")
	errWrongOldPwd = errors.New("current password is wrong")
)

// Ident is who a request comes from.
type Ident struct {
	ID         int64  `json:"-"`
	Name       string `json:"name,omitempty"`
	Role       string `json:"role"`
	MustChange bool   `json:"must_change,omitempty"`
}

func roleRank(r string) int {
	switch r {
	case roleAdmin:
		return 2
	case roleUser:
		return 1
	}
	return 0
}

type userRow struct {
	ID         int64
	Name, Role string
	Hash, Salt []byte
	Iter       int
	MustChange bool
	Created    int64
}

func hashPassword(pass string, salt []byte, iter int) []byte {
	k, err := pbkdf2.Key(sha256.New, pass, salt, iter, 32)
	if err != nil {
		panic(err) // only for invalid parameters, which are fixed here
	}
	return k
}

func (u *userRow) check(pass string) bool {
	return subtle.ConstantTimeCompare(hashPassword(pass, u.Salt, u.Iter), u.Hash) == 1
}

func validName(n string) bool {
	return n != "" && len(n) <= 64 && !strings.ContainsAny(n, ": \t\r\n")
}

func validRole(r string) bool { return r == roleAdmin || r == roleUser }

func newSaltedHash(pass string) (hash, salt []byte) {
	salt = make([]byte, 16)
	rand.Read(salt)
	return hashPassword(pass, salt, pbkdf2Iter), salt
}

func (s *Store) userByName(name string) (*userRow, error) {
	u := &userRow{}
	var mc int
	err := s.r.QueryRow(`SELECT id, name, role, pass_hash, pass_salt, pass_iter, must_change, created FROM users WHERE name=?`, name).
		Scan(&u.ID, &u.Name, &u.Role, &u.Hash, &u.Salt, &u.Iter, &mc, &u.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNoUser
	}
	u.MustChange = mc != 0
	return u, err
}

func (s *Store) userByID(id int64) (*userRow, error) {
	var name string
	if err := s.r.QueryRow(`SELECT name FROM users WHERE id=?`, id).Scan(&name); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errNoUser
		}
		return nil, err
	}
	return s.userByName(name)
}

func (s *Store) ListUsers() ([]userRow, error) {
	rows, err := s.r.Query(`SELECT id, name, role, must_change, created FROM users ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []userRow
	for rows.Next() {
		var u userRow
		var mc int
		if err := rows.Scan(&u.ID, &u.Name, &u.Role, &mc, &u.Created); err != nil {
			return nil, err
		}
		u.MustChange = mc != 0
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) CreateUser(name, role, pass string, mustChange bool) error {
	if !validName(name) {
		return errBadName
	}
	if !validRole(role) {
		return errBadRole
	}
	if len(pass) < minPasswordLen && !(mustChange && pass == defaultAdminPass) {
		return errShortPass
	}
	hash, salt := newSaltedHash(pass)
	_, err := s.w.Exec(`INSERT INTO users(name, role, pass_hash, pass_salt, pass_iter, must_change, created) VALUES (?,?,?,?,?,?,?)`,
		name, role, hash, salt, pbkdf2Iter, mustChange, time.Now().UnixMilli())
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return errUserExists
	}
	if err == nil && role == roleAdmin {
		err = s.adoptOrphans()
	}
	return err
}

// EnsureDefaultAdmin creates admin/admin, which must change its password
// before doing anything else, only when there is no account at all (C14).
// It reports whether the default password is still in use.
func (s *Store) EnsureDefaultAdmin() (stillDefault bool, err error) {
	var n int
	if err := s.w.QueryRow(`SELECT count(*) FROM users`).Scan(&n); err != nil {
		return false, err
	}
	if n == 0 {
		if err := s.CreateUser(defaultAdminName, roleAdmin, defaultAdminPass, true); err != nil {
			return false, err
		}
		return true, nil
	}
	u, err := s.userByName(defaultAdminName)
	if errors.Is(err, errNoUser) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return u.check(defaultAdminPass), nil
}

// countOtherAdmins counts admins other than the named user, inside tx.
func countOtherAdmins(tx *sql.Tx, name string) (int, error) {
	var n int
	err := tx.QueryRow(`SELECT count(*) FROM users WHERE role='admin' AND name<>?`, name).Scan(&n)
	return n, err
}

// SetRole changes a user's role, refusing to demote the last admin.
func (s *Store) SetRole(name, role string) error {
	if !validRole(role) {
		return errBadRole
	}
	tx, err := s.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if role != roleAdmin {
		if n, err := countOtherAdmins(tx, name); err != nil {
			return err
		} else if n == 0 {
			return errLastAdmin
		}
	}
	res, err := tx.Exec(`UPDATE users SET role=? WHERE name=?`, role, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNoUser
	}
	if _, err := tx.Exec(adoptSQL); err != nil {
		return err
	}
	return tx.Commit()
}

// SetPassword replaces a password and ends every session of that user.
func (s *Store) SetPassword(name, pass string, mustChange bool) error {
	if len(pass) < minPasswordLen {
		return errShortPass
	}
	hash, salt := newSaltedHash(pass)
	tx, err := s.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id int64
	if err := tx.QueryRow(`SELECT id FROM users WHERE name=?`, name).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errNoUser
		}
		return err
	}
	if _, err := tx.Exec(`UPDATE users SET pass_hash=?, pass_salt=?, pass_iter=?, must_change=? WHERE id=?`,
		hash, salt, pbkdf2Iter, mustChange, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE user=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteUser removes an account and its sessions; its dashboards go to the
// oldest remaining admin. The last admin cannot go.
func (s *Store) DeleteUser(name string) error {
	tx, err := s.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id int64
	var role string
	if err := tx.QueryRow(`SELECT id, role FROM users WHERE name=?`, name).Scan(&id, &role); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errNoUser
		}
		return err
	}
	if role == roleAdmin {
		if n, err := countOtherAdmins(tx, name); err != nil {
			return err
		} else if n == 0 {
			return errLastAdmin
		}
	}
	for _, q := range []string{
		`DELETE FROM sessions WHERE user=?`,
		`UPDATE dashboards SET owner=NULL WHERE owner=?`,
		`DELETE FROM users WHERE id=?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(adoptSQL); err != nil { // its dashboards go to the oldest admin
		return err
	}
	return tx.Commit()
}

func tokenHash(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// NewSession returns a fresh random token for the user.
func (s *Store) NewSession(userID int64, now time.Time) (string, time.Time, error) {
	b := make([]byte, 32)
	rand.Read(b)
	token := base64.RawURLEncoding.EncodeToString(b)
	exp := now.Add(sessionTTL)
	_, err := s.w.Exec(`INSERT INTO sessions(token_hash, user, expires) VALUES (?,?,?)`, tokenHash(token), userID, exp.UnixMilli())
	return token, exp, err
}

// SessionIdent returns who holds a token, or false when it is unknown or
// expired. Role and must_change are read live, so changes apply at once.
func (s *Store) SessionIdent(token string, now time.Time) (Ident, bool) {
	var id Ident
	var mc int
	err := s.r.QueryRow(`SELECT u.id, u.name, u.role, u.must_change FROM sessions s JOIN users u ON u.id = s.user
		WHERE s.token_hash=? AND s.expires>?`, tokenHash(token), now.UnixMilli()).Scan(&id.ID, &id.Name, &id.Role, &mc)
	if err != nil {
		return Ident{}, false
	}
	id.MustChange = mc != 0
	return id, true
}

func (s *Store) DeleteSession(token string) error {
	_, err := s.w.Exec(`DELETE FROM sessions WHERE token_hash=?`, tokenHash(token))
	return err
}

func (s *Store) CleanSessions(now time.Time) error {
	_, err := s.w.Exec(`DELETE FROM sessions WHERE expires<=?`, now.UnixMilli())
	return err
}

// ---------------------------------------------------------------- login checks

// Authenticator verifies user name and password, with a small cache so API
// scripts using basic auth do not pay for PBKDF2 on every request, and one
// limit on failed attempts shared by every client (C13, C16): behind a proxy
// all clients share an address anyway.
type Authenticator struct {
	s *Store

	mu    sync.Mutex
	cache map[[32]byte][]byte // sha256(name, password) -> pass_hash it matched
	fails failWindow
}

type failWindow struct {
	start time.Time
	n     int
}

const (
	maxFails    = 5
	failWindowD = time.Minute
)

func NewAuthenticator(s *Store) *Authenticator {
	return &Authenticator{s: s, cache: map[[32]byte][]byte{}}
}

// Limited reports whether the failed attempts of the current window are
// used up; logins are then refused for everyone until the window ends.
func (a *Authenticator) Limited(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return now.Sub(a.fails.start) < failWindowD && a.fails.n >= maxFails
}

func (a *Authenticator) fail(now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if now.Sub(a.fails.start) >= failWindowD {
		a.fails = failWindow{start: now}
	}
	a.fails.n++
}

// Check verifies credentials. The caller checks Limited first.
func (a *Authenticator) Check(name, pass string, now time.Time) (Ident, error) {
	u, err := a.s.userByName(name)
	if errors.Is(err, errNoUser) {
		hashPassword(pass, make([]byte, 16), pbkdf2Iter) // same work as a real check
		a.fail(now)
		return Ident{}, errBadLogin
	}
	if err != nil {
		return Ident{}, err
	}
	key := sha256.Sum256([]byte(name + "\x00" + pass))
	a.mu.Lock()
	cached, hit := a.cache[key]
	a.mu.Unlock()
	// The cache holds the hash a password matched, so a password changed by
	// another process (the CLI) invalidates the entry by itself.
	ok := hit && subtle.ConstantTimeCompare(cached, u.Hash) == 1
	if !ok {
		ok = u.check(pass)
		if ok {
			a.mu.Lock()
			if len(a.cache) > 1000 {
				clear(a.cache)
			}
			a.cache[key] = u.Hash
			a.mu.Unlock()
		}
	}
	if !ok {
		a.fail(now)
		return Ident{}, errBadLogin
	}
	return Ident{ID: u.ID, Name: u.Name, Role: u.Role, MustChange: u.MustChange}, nil
}

// ---------------------------------------------------------------- CLI

const userUsage = `usage: mqmetry user [-db file] <command>

  list                     list accounts
  add <name> <admin|user>  create an account (password read from stdin)
  passwd <name>            set a password (read from stdin); the user must change it at next login
  role <name> <admin|user> change a role
  remove <name>            delete an account
`

// runUserCmd implements "mqmetry user ...". It works on the database file
// directly, also while the service is running.
func runUserCmd(dbPath string, args []string) error {
	if len(args) == 0 {
		return errors.New(userUsage)
	}
	s, err := OpenStore(dbPath)
	if err != nil {
		return err
	}
	defer s.Close()
	need := func(n int) error {
		if len(args) != n {
			return errors.New(userUsage)
		}
		return nil
	}
	switch args[0] {
	case "list":
		us, err := s.ListUsers()
		if err != nil {
			return err
		}
		for _, u := range us {
			flag := ""
			if u.MustChange {
				flag = "  (must change password)"
			}
			fmt.Printf("%-24s %-6s%s\n", u.Name, u.Role, flag)
		}
		return nil
	case "add":
		if err := need(3); err != nil {
			return err
		}
		pass, err := readPassword("password for " + args[1])
		if err != nil {
			return err
		}
		return s.CreateUser(args[1], args[2], pass, false)
	case "passwd":
		if err := need(2); err != nil {
			return err
		}
		if _, err := s.userByName(args[1]); err != nil {
			return err
		}
		pass, err := readPassword("new password for " + args[1])
		if err != nil {
			return err
		}
		return s.SetPassword(args[1], pass, true)
	case "role":
		if err := need(3); err != nil {
			return err
		}
		return s.SetRole(args[1], args[2])
	case "remove":
		if err := need(2); err != nil {
			return err
		}
		return s.DeleteUser(args[1])
	}
	return errors.New(userUsage)
}

// readPassword reads one line from stdin, hiding it when stdin is a
// terminal (via stty, to avoid a dependency).
func readPassword(prompt string) (string, error) {
	fi, _ := os.Stdin.Stat()
	tty := fi != nil && fi.Mode()&os.ModeCharDevice != 0
	if tty {
		fmt.Fprint(os.Stderr, prompt+": ")
		stty := func(arg string) {
			c := exec.Command("stty", arg)
			c.Stdin = os.Stdin
			_ = c.Run()
		}
		stty("-echo")
		defer func() { stty("echo"); fmt.Fprintln(os.Stderr) }()
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("reading password: %w", err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}
