// schedules.go holds the schedule/schedule_executions operations as plain
// functions over *sql.DB, matching this package's existing convention (see
// cross_import.go, playlists.go).
package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/drevilish/playlist-lab/internal/logging"
)

// Schedule mirrors the schedules table. Config is left as a raw JSON string
// (like Playlist.SourceURL and MixTemplate.Configuration elsewhere in this
// package) - callers that need typed access parse it with ScheduleConfig.
type Schedule struct {
	ID           int64
	UserID       int64
	PlaylistID   sql.NullInt64
	CollectionID sql.NullInt64
	ScheduleType string // "playlist_refresh", "mix_generation", or "collection_refresh"
	Frequency    string // "daily", "weekly", "fortnightly", "monthly"
	StartDate    string // "YYYY-MM-DD"
	LastRun      sql.NullInt64
	LastAttempt  sql.NullInt64
	Config       sql.NullString
	CreatedAt    int64
}

// ScheduleConfig is the parsed shape of Schedule.Config. RunTime is
// "HH:MM" or empty (any time). UpdateMode governs playlist_refresh
// schedules only; MixType/PlaylistName govern mix_generation schedules -
// see scheduler.ExecuteMixGeneration.
type ScheduleConfig struct {
	RunTime      string `json:"run_time,omitempty"`
	UpdateMode   string `json:"updateMode,omitempty"` // "replace" | "accumulate"
	MixType      string `json:"mixType,omitempty"`
	PlaylistName string `json:"playlistName,omitempty"`
}

func (s Schedule) ParsedConfig() ScheduleConfig {
	var cfg ScheduleConfig
	if s.Config.String != "" {
		logging.Check(json.Unmarshal([]byte(s.Config.String), &cfg))
	}
	return cfg
}

type ScheduleExecution struct {
	ID              int64
	ScheduleID      int64
	UserID          int64
	Status          string // "running", "success", "failed"
	StartedAt       int64
	CompletedAt     sql.NullInt64
	TracksMatched   int
	TracksUnmatched int
	ErrorMessage    sql.NullString
	PlaylistName    sql.NullString
}

const scheduleCols = "id, user_id, playlist_id, collection_id, schedule_type, frequency, start_date, last_run, last_attempt, config, COALESCE(created_at, 0)"

func scanSchedule(row interface{ Scan(...any) error }) (*Schedule, error) {
	var s Schedule
	err := row.Scan(scheduleFields(&s)...)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func scheduleFields(s *Schedule) []any {
	return []any{&s.ID, &s.UserID, &s.PlaylistID, &s.CollectionID, &s.ScheduleType, &s.Frequency, &s.StartDate, &s.LastRun, &s.LastAttempt, &s.Config, &s.CreatedAt}
}

var (
	ErrScheduleTargetNotFound = errors.New("schedule target not found")
	ErrScheduleExists         = errors.New("schedule already exists")
)

// CreateSchedule inserts a schedule row. playlistID/collectionID of 0 store
// NULL. Only schedules linked to an already-imported playlist or
// collection row are supported (see scheduler package doc), so callers always pass a real id for playlist_refresh/
// collection_refresh; mix_generation schedules pass 0 for both until their
// first run links a playlist.
func CreateSchedule(sqlDB *sql.DB, userID, playlistID, collectionID int64, scheduleType, frequency, startDate, configJSON string) (*Schedule, error) {
	now := time.Now().Unix()
	res, err := sqlDB.Exec(
		`INSERT INTO schedules (user_id, playlist_id, collection_id, schedule_type, frequency, start_date, config, created_at)
		 SELECT ?, ?, ?, ?, ?, ?, ?, ?
		 WHERE (? = 0 OR EXISTS (SELECT 1 FROM playlists WHERE id = ? AND user_id = ?))
		   AND (? = 0 OR EXISTS (SELECT 1 FROM collections WHERE id = ? AND user_id = ?))`,
		userID, nullIfZero(playlistID), nullIfZero(collectionID), scheduleType, frequency, startDate, nullIfEmpty(configJSON), now,
		playlistID, playlistID, userID, collectionID, collectionID, userID,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return nil, ErrScheduleExists
		}
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if n == 0 {
		return nil, ErrScheduleTargetNotFound
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return GetScheduleByID(sqlDB, id)
}

func GetScheduleByID(sqlDB *sql.DB, id int64) (*Schedule, error) {
	return scanSchedule(sqlDB.QueryRow("SELECT "+scheduleCols+" FROM schedules WHERE id = ?", id))
}

// GetScheduleByPlaylistID finds the (at most one) schedule tied to a given
// playlist - what the schedule modal needs to decide between
// "Create Schedule" and "Manage Schedule" for a given playlist row.
func GetScheduleByPlaylistID(sqlDB *sql.DB, playlistID int64) (*Schedule, error) {
	return scanSchedule(sqlDB.QueryRow("SELECT "+scheduleCols+" FROM schedules WHERE playlist_id = ? AND user_id = (SELECT user_id FROM playlists WHERE id = ?) LIMIT 1", playlistID, playlistID))
}

// GetScheduleByCollectionID is GetScheduleByPlaylistID's Collections
// sibling.
func GetScheduleByCollectionID(sqlDB *sql.DB, collectionID int64) (*Schedule, error) {
	return scanSchedule(sqlDB.QueryRow("SELECT "+scheduleCols+" FROM schedules WHERE collection_id = ? AND user_id = (SELECT user_id FROM collections WHERE id = ?) LIMIT 1", collectionID, collectionID))
}

func GetUserSchedules(sqlDB *sql.DB, userID int64) ([]Schedule, error) {
	rows, err := sqlDB.Query("SELECT "+scheduleCols+" FROM schedules WHERE user_id = ? ORDER BY created_at DESC", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Schedule
	for rows.Next() {
		s, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

// AdminSchedule is a Schedule plus the cross-user context the admin-wide
// Schedules tab needs and a per-user view has no reason to carry: whose
// schedule it is and, for playlist_refresh schedules, which playlist.
type AdminSchedule struct {
	Schedule
	Username     string
	PlaylistName sql.NullString
}

// GetAllSchedules returns every schedule across every user, for the admin
// Schedules tab. GetUserSchedules stays scoped to one user because every
// other caller (the playlists page, the scheduler) only ever needs that.
func GetAllSchedules(sqlDB *sql.DB) ([]AdminSchedule, error) {
	rows, err := sqlDB.Query(`
		SELECT s.id, s.user_id, s.playlist_id, s.collection_id, s.schedule_type, s.frequency,
		       s.start_date, s.last_run, s.last_attempt, s.config, COALESCE(s.created_at, 0), u.plex_username, COALESCE(p.name, c.name)
		FROM schedules s
		JOIN users u ON u.id = s.user_id
		LEFT JOIN playlists p ON p.id = s.playlist_id AND p.user_id = s.user_id
		LEFT JOIN collections c ON c.id = s.collection_id AND c.user_id = s.user_id
		ORDER BY s.created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AdminSchedule
	for rows.Next() {
		var a AdminSchedule
		if err := rows.Scan(append(scheduleFields(&a.Schedule), &a.Username, &a.PlaylistName)...); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetDueSchedules returns every schedule belonging to an enabled user -
// scheduler.IsDue still has to be applied by the caller to filter down to
// schedules actually due right now (kept as a pure function there so it's
// unit-testable without a DB, see scheduler/scheduler_test.go).
func GetDueSchedules(sqlDB *sql.DB) ([]Schedule, error) {
	rows, err := sqlDB.Query(`
		SELECT schedules.id, schedules.user_id, schedules.playlist_id, schedules.collection_id, schedules.schedule_type,
		       schedules.frequency, schedules.start_date, schedules.last_run, schedules.last_attempt, schedules.config, COALESCE(schedules.created_at, 0)
		FROM schedules
		JOIN users ON users.id = schedules.user_id
		WHERE users.is_enabled = 1
		   OR EXISTS (SELECT 1 FROM admin_users WHERE admin_users.user_id = users.id)
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Schedule
	for rows.Next() {
		s, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

type ScheduleUpdate struct {
	Frequency *string
	StartDate *string
	Config    *string // raw JSON, nil means "don't touch"
}

func UpdateSchedule(sqlDB *sql.DB, id int64, u ScheduleUpdate) error {
	fields := []string{}
	values := []any{}
	if u.Frequency != nil {
		fields = append(fields, "frequency = ?")
		values = append(values, *u.Frequency)
	}
	if u.StartDate != nil {
		fields = append(fields, "start_date = ?")
		values = append(values, *u.StartDate)
	}
	if u.Config != nil {
		fields = append(fields, "config = ?")
		values = append(values, *u.Config)
	}
	if len(fields) == 0 {
		return nil
	}
	values = append(values, id)
	q := "UPDATE schedules SET "
	for i, f := range fields {
		if i > 0 {
			q += ", "
		}
		q += f
	}
	q += " WHERE id = ?"
	_, err := sqlDB.Exec(q, values...)
	return err
}

func UpdateScheduleLastRun(sqlDB *sql.DB, id int64) error {
	_, err := sqlDB.Exec("UPDATE schedules SET last_run = ? WHERE id = ?", time.Now().Unix(), id)
	return err
}

func ClaimScheduleAttempt(sqlDB *sql.DB, schedule Schedule, at time.Time) (bool, error) {
	res, err := sqlDB.Exec(`UPDATE schedules SET last_attempt = ?
		WHERE id = ? AND user_id = ? AND last_attempt IS ?
		AND EXISTS (
			SELECT 1 FROM users
			WHERE id = schedules.user_id
			  AND (is_enabled = 1 OR EXISTS (SELECT 1 FROM admin_users WHERE admin_users.user_id = users.id))
		)`,
		at.Unix(), schedule.ID, schedule.UserID, schedule.LastAttempt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// LinkSchedulePlaylist points a schedule at the playlist row its first run
// resolved/created - only needed for mix_generation schedules, which have no
// playlist to link at creation time (see CreateSchedule's doc).
func LinkSchedulePlaylist(sqlDB *sql.DB, scheduleID, playlistID int64) error {
	_, err := sqlDB.Exec("UPDATE schedules SET playlist_id = ? WHERE id = ?", playlistID, scheduleID)
	return err
}

func DeleteSchedule(sqlDB *sql.DB, id int64) error {
	_, err := sqlDB.Exec("DELETE FROM schedules WHERE id = ?", id)
	return err
}

// ==================== Schedule Executions ====================

func CreateScheduleExecution(sqlDB *sql.DB, scheduleID, userID int64, playlistName string) (int64, error) {
	res, err := sqlDB.Exec(
		`INSERT INTO schedule_executions (schedule_id, user_id, status, started_at, playlist_name)
		 VALUES (?, ?, 'running', ?, ?)`,
		scheduleID, userID, time.Now().Unix(), nullIfEmpty(playlistName),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FailInterruptedScheduleExecutions marks executions still 'running' as
// failed. Run once at startup, before anything can start a new execution:
// a row left 'running' then can only be one a previous process was stopped
// in the middle of, and would otherwise show as in progress forever.
func FailInterruptedScheduleExecutions(sqlDB *sql.DB) (int64, error) {
	res, err := sqlDB.Exec(
		`UPDATE schedule_executions SET status = 'failed', completed_at = ?, error_message = 'Interrupted by a server restart' WHERE status = 'running'`,
		time.Now().Unix(),
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func CompleteScheduleExecution(sqlDB *sql.DB, executionID int64, status string, tracksMatched, tracksUnmatched int, errMsg string) error {
	_, err := sqlDB.Exec(
		`UPDATE schedule_executions SET status = ?, completed_at = ?, tracks_matched = ?, tracks_unmatched = ?, error_message = ? WHERE id = ?`,
		status, time.Now().Unix(), tracksMatched, tracksUnmatched, nullIfEmpty(errMsg), executionID,
	)
	return err
}

func GetScheduleExecutions(sqlDB *sql.DB, scheduleID int64, limit int) ([]ScheduleExecution, error) {
	rows, err := sqlDB.Query(
		`SELECT id, schedule_id, user_id, status, started_at, completed_at, tracks_matched, tracks_unmatched, error_message, playlist_name
		 FROM schedule_executions WHERE schedule_id = ? ORDER BY started_at DESC LIMIT ?`,
		scheduleID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanExecutions(rows)
}

// GetUserRecentExecutions returns a user's most recent schedule executions
// across all their schedules, newest first - powers the Status page's
// succeeded/failed tally.
func GetUserRecentExecutions(sqlDB *sql.DB, userID int64, limit int) ([]ScheduleExecution, error) {
	rows, err := sqlDB.Query(
		`SELECT id, schedule_id, user_id, status, started_at, completed_at, tracks_matched, tracks_unmatched, error_message, playlist_name
		 FROM schedule_executions WHERE user_id = ? ORDER BY started_at DESC LIMIT ?`,
		userID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanExecutions(rows)
}

// LatestExecution is a schedule's most recent run: its outcome and when it
// started. The Playlists page needs both - the status drives "Needs
// Attention" (a schedule whose last
// run failed counts alongside playlists with missing tracks) and the
// timestamp fills its "Last Run" column.
type LatestExecution struct {
	Status    string
	StartedAt int64
}

// GetLatestExecutionStatuses returns each of a user's schedules' most
// recent execution, keyed by schedule ID.
func GetLatestExecutionStatuses(sqlDB *sql.DB, userID int64) (map[int64]LatestExecution, error) {
	rows, err := sqlDB.Query(
		`SELECT schedule_id, status, started_at FROM schedule_executions
		 WHERE user_id = ? AND id IN (
		   SELECT MAX(id) FROM schedule_executions WHERE user_id = ? GROUP BY schedule_id
		 )`,
		userID, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]LatestExecution)
	for rows.Next() {
		var scheduleID int64
		var e LatestExecution
		// started_at is nullable for a run that never recorded a start.
		var startedAt sql.NullInt64
		if err := rows.Scan(&scheduleID, &e.Status, &startedAt); err != nil {
			return nil, err
		}
		e.StartedAt = startedAt.Int64
		out[scheduleID] = e
	}
	return out, rows.Err()
}

func scanExecutions(rows *sql.Rows) ([]ScheduleExecution, error) {
	var out []ScheduleExecution
	for rows.Next() {
		var e ScheduleExecution
		if err := rows.Scan(&e.ID, &e.ScheduleID, &e.UserID, &e.Status, &e.StartedAt, &e.CompletedAt, &e.TracksMatched, &e.TracksUnmatched, &e.ErrorMessage, &e.PlaylistName); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func nullIfZero(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

// DeleteOldScheduleExecutions prunes schedule execution history older than maxAgeDays.
func DeleteOldScheduleExecutions(sqlDB *sql.DB, maxAgeDays int) (int64, error) {
	cutoff := time.Now().AddDate(0, 0, -maxAgeDays).Unix()
	res, err := sqlDB.Exec("DELETE FROM schedule_executions WHERE started_at < ?", cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
