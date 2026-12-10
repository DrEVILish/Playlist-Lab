package db

import "database/sql"

// GetAdminConfig reads one admin-editable server-wide setting (see
// schema.sql's admin_config table), returning ("", false, nil) if unset.
func GetAdminConfig(sqlDB *sql.DB, key string) (string, bool, error) {
	var value string
	err := sqlDB.QueryRow("SELECT value FROM admin_config WHERE key = ?", key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if isSecretAdminConfigKey(key) {
		var ok bool
		value, ok = decryptSecretChecked(value)
		if !ok {
			return "", false, nil
		}
	}
	return value, true, nil
}

// SetAdminConfig upserts one admin-editable server-wide setting.
func SetAdminConfig(sqlDB *sql.DB, key, value string) error {
	stored := value
	if isSecretAdminConfigKey(key) {
		var err error
		stored, err = encryptSecret(value)
		if err != nil {
			return err
		}
	}
	_, err := sqlDB.Exec(
		`INSERT INTO admin_config (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, stored,
	)
	return err
}
