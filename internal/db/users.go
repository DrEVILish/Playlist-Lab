package db

import (
	"database/sql"
	"errors"
	"time"
)

// User mirrors the subset of the users table auth needs. Hand-rolling just
// what's used keeps this from becoming a premature ORM.
type User struct {
	ID            int64
	PlexUserID    string
	PlexUsername  string
	PlexToken     string
	PlexThumb     sql.NullString
	IsEnabled     bool
	AccessManaged bool
}

var ErrUserNotFound = errors.New("user not found")

const userCols = "id, plex_user_id, plex_username, plex_token, plex_thumb, is_enabled, access_managed"

func migrateManagedUserAccess(sqlDB *sql.DB, addColumn string) error {
	tx, err := sqlDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(addColumn); err != nil {
		return err
	}
	// Legacy rows cannot distinguish a manual block from failed membership.
	if _, err := tx.Exec(`UPDATE users SET access_managed = 1 WHERE is_enabled = 0`); err != nil {
		return err
	}
	return tx.Commit()
}

func GetUserByID(sqlDB *sql.DB, id int64) (*User, error) {
	return scanUser(sqlDB.QueryRow(
		"SELECT "+userCols+" FROM users WHERE id = ?", id,
	))
}

func GetUserByPlexID(sqlDB *sql.DB, plexUserID string) (*User, error) {
	return scanUser(sqlDB.QueryRow(
		"SELECT "+userCols+" FROM users WHERE plex_user_id = ?", plexUserID,
	))
}

func GetFirstUser(sqlDB *sql.DB) (*User, error) {
	return scanUser(sqlDB.QueryRow(
		"SELECT " + userCols + " FROM users ORDER BY id ASC LIMIT 1",
	))
}

func GetFirstAdmin(sqlDB *sql.DB) (*User, error) {
	return scanUser(sqlDB.QueryRow(
		`SELECT u.id, u.plex_user_id, u.plex_username, u.plex_token, u.plex_thumb, u.is_enabled, u.access_managed
		 FROM users u
		 JOIN admin_users a ON a.user_id = u.id
		 ORDER BY u.id ASC LIMIT 1`,
	))
}

func scanUser(row *sql.Row) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.PlexUserID, &u.PlexUsername, &u.PlexToken, &u.PlexThumb, &u.IsEnabled, &u.AccessManaged)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}
	u.PlexToken = decryptSecret(u.PlexToken)
	return &u, nil
}

func CreateUser(sqlDB *sql.DB, plexUserID, username, token string, thumb string) (*User, error) {
	id, err := insertUser(sqlDB, plexUserID, username, token, thumb, true)
	if err != nil {
		return nil, err
	}
	return GetUserByID(sqlDB, id)
}

// CreateLoginUser approves the first account and assigns its admin role in
// one transaction. Other accounts await an explicit or Plex membership grant.
func CreateLoginUser(sqlDB *sql.DB, plexUserID, username, token, thumb string) (*User, error) {
	tx, err := sqlDB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var first bool
	if err := tx.QueryRow("SELECT NOT EXISTS (SELECT 1 FROM users)").Scan(&first); err != nil {
		return nil, err
	}
	id, err := insertUser(tx, plexUserID, username, token, thumb, first)
	if err != nil {
		return nil, err
	}
	if first {
		if _, err := tx.Exec("INSERT INTO admin_users (user_id) VALUES (?)", id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return GetUserByID(sqlDB, id)
}

func insertUser(conn interface {
	Exec(string, ...any) (sql.Result, error)
}, plexUserID, username, token, thumb string, enabled bool) (int64, error) {
	storedToken, err := encryptSecret(token)
	if err != nil {
		return 0, err
	}
	now := time.Now().UnixMilli()
	res, err := conn.Exec(
		`INSERT INTO users (plex_user_id, plex_username, plex_token, plex_thumb, created_at, last_login, is_enabled)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		plexUserID, username, storedToken, thumb, now, now, enabled,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func UpdateUserLogin(sqlDB *sql.DB, userID int64) error {
	_, err := sqlDB.Exec("UPDATE users SET last_login = ? WHERE id = ?", time.Now().UnixMilli(), userID)
	return err
}

func UpdateUserToken(sqlDB *sql.DB, userID int64, token string) error {
	storedToken, err := encryptSecret(token)
	if err != nil {
		return err
	}
	_, err = sqlDB.Exec("UPDATE users SET plex_token = ? WHERE id = ?", storedToken, userID)
	return err
}

func UpdateUserProfile(sqlDB *sql.DB, userID int64, username, thumb string) error {
	_, err := sqlDB.Exec("UPDATE users SET plex_username = ?, plex_thumb = ? WHERE id = ?", username, thumb, userID)
	return err
}

func GetUserCount(sqlDB *sql.DB) (int, error) {
	var count int
	err := sqlDB.QueryRow("SELECT COUNT(*) FROM users").Scan(&count)
	return count, err
}

// GetAdminUserIDs lists every admin, for server-wide notices (e.g. a failed
// Deemix ARL check) that belong to whoever administers the instance rather
// than whichever user happens to be logged in when it's detected.
func GetAdminUserIDs(sqlDB *sql.DB) ([]int64, error) {
	rows, err := sqlDB.Query("SELECT user_id FROM admin_users")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func IsAdmin(sqlDB *sql.DB, userID int64) (bool, error) {
	var exists int
	err := sqlDB.QueryRow("SELECT 1 FROM admin_users WHERE user_id = ?", userID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func AddAdmin(sqlDB *sql.DB, userID int64) error {
	_, err := sqlDB.Exec("INSERT OR IGNORE INTO admin_users (user_id) VALUES (?)", userID)
	return err
}

// RemoveAdmin demotes a user, the inverse of AddAdmin - used by the admin
// Users tab's "revoke admin" action.
func RemoveAdmin(sqlDB *sql.DB, userID int64) error {
	_, err := sqlDB.Exec("DELETE FROM admin_users WHERE user_id = ?", userID)
	return err
}

func EnableUser(sqlDB *sql.DB, userID int64) error {
	_, err := sqlDB.Exec("UPDATE users SET is_enabled = 1, access_managed = 1 WHERE id = ?", userID)
	return err
}

func DisableUser(sqlDB *sql.DB, userID int64) error {
	_, err := sqlDB.Exec("UPDATE users SET is_enabled = 0, access_managed = 1 WHERE id = ?", userID)
	return err
}

func SetUserMembershipAccess(sqlDB *sql.DB, userID int64, enabled bool) error {
	_, err := sqlDB.Exec("UPDATE users SET is_enabled = ? WHERE id = ? AND access_managed = 0", enabled, userID)
	return err
}

// AdminUserRow is one row of the admin Users table: a User plus the
// admin/server-config flags that table needs, which plain User doesn't carry.
type AdminUserRow struct {
	User
	LastLogin int64
	IsAdmin   bool
	HasServer bool
}

// GetAllUsers lists every user for the admin Users tab, newest first
// (admin/enabled/server lookups collapsed into one query).
func GetAllUsers(sqlDB *sql.DB) ([]AdminUserRow, error) {
	rows, err := sqlDB.Query(
		`SELECT u.id, u.plex_user_id, u.plex_username, u.plex_thumb, u.last_login, u.is_enabled, u.access_managed,
		        EXISTS(SELECT 1 FROM admin_users a WHERE a.user_id = u.id),
		        EXISTS(SELECT 1 FROM user_servers s WHERE s.user_id = u.id)
		 FROM users u ORDER BY u.id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AdminUserRow
	for rows.Next() {
		var u AdminUserRow
		var isEnabled, isAdmin, hasServer int
		if err := rows.Scan(&u.ID, &u.PlexUserID, &u.PlexUsername, &u.PlexThumb, &u.LastLogin, &isEnabled, &u.AccessManaged, &isAdmin, &hasServer); err != nil {
			return nil, err
		}
		u.IsEnabled = isEnabled != 0
		u.IsAdmin = isAdmin != 0
		u.HasServer = hasServer != 0
		out = append(out, u)
	}
	return out, rows.Err()
}

// DeleteUser removes a user, their sessions, and every row referencing them.
func DeleteUser(sqlDB *sql.DB, userID int64) error {
	tx, err := sqlDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM sessions WHERE user_id = ?", userID); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM users WHERE id = ?", userID); err != nil {
		return err
	}
	return tx.Commit()
}
