package repository

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/zaius/rota/core/internal/database"
	"github.com/zaius/rota/core/internal/models"
)

// SettingsRepository handles settings database operations
type SettingsRepository struct {
	db *database.DB
}

// NewSettingsRepository creates a new SettingsRepository
func NewSettingsRepository(db *database.DB) *SettingsRepository {
	return &SettingsRepository{db: db}
}

// Get retrieves a setting by key
func (r *SettingsRepository) Get(ctx context.Context, key string) (map[string]any, error) {
	query := `SELECT value FROM settings WHERE key = $1`

	var valueJSON []byte
	err := r.db.Pool.QueryRow(ctx, query, key).Scan(&valueJSON)

	if err == pgx.ErrNoRows {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("failed to get setting: %w", err)
	}

	var value map[string]any
	if err := json.Unmarshal(valueJSON, &value); err != nil {
		return nil, fmt.Errorf("failed to unmarshal setting: %w", err)
	}

	return value, nil
}

// GetAll retrieves all settings
func (r *SettingsRepository) GetAll(ctx context.Context) (*models.Settings, error) {
	query := `SELECT key, value FROM settings`

	rows, err := r.db.Pool.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to get all settings: %w", err)
	}
	defer rows.Close()

	settingsMap := make(map[string]map[string]any)
	for rows.Next() {
		var key string
		var valueJSON []byte

		if err := rows.Scan(&key, &valueJSON); err != nil {
			return nil, fmt.Errorf("failed to scan setting: %w", err)
		}

		var value map[string]any
		if err := json.Unmarshal(valueJSON, &value); err != nil {
			return nil, fmt.Errorf("failed to unmarshal setting: %w", err)
		}

		settingsMap[key] = value
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read settings: %w", err)
	}

	// Convert map to Settings struct
	return r.mapToSettings(settingsMap)
}

// Set updates or creates a setting
func (r *SettingsRepository) Set(ctx context.Context, key string, value map[string]any) error {
	valueJSON, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("failed to marshal value: %w", err)
	}

	query := `
		INSERT INTO settings (key, value, updated_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (key) DO UPDATE
		SET value = EXCLUDED.value, updated_at = NOW()
	`

	_, err = r.db.Pool.Exec(ctx, query, key, string(valueJSON))
	if err != nil {
		return fmt.Errorf("failed to set setting: %w", err)
	}

	return nil
}

// UpdateAll updates multiple settings atomically, so a mid-write failure can't
// leave the settings half-applied.
func (r *SettingsRepository) UpdateAll(ctx context.Context, settings *models.Settings) error {
	settingsMap := r.settingsToMap(settings)

	return pgx.BeginFunc(ctx, r.db.Pool, func(tx pgx.Tx) error {
		for key, value := range settingsMap {
			valueJSON, err := json.Marshal(value)
			if err != nil {
				return fmt.Errorf("failed to marshal value for %q: %w", key, err)
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO settings (key, value, updated_at)
				 VALUES ($1, $2, NOW())
				 ON CONFLICT (key) DO UPDATE
				 SET value = EXCLUDED.value, updated_at = NOW()`,
				key, string(valueJSON)); err != nil {
				return fmt.Errorf("failed to set setting %q: %w", key, err)
			}
		}
		return nil
	})
}

// defaultSettings is the single source of truth for default settings values.
// Both SeedDefaults (fresh install) and Reset use it, so the two can't drift —
// previously the migration seed and Reset defined defaults separately and
// disagreed (the migration omitted rotation's protocol/response-time/success
// filters; Reset omitted proxy_cleanup entirely).
func defaultSettings() map[string]map[string]any {
	return map[string]map[string]any{
		"rotation": {
			"follow_redirect":     false,
			"timeout":             90,
			"session_ttl_minutes": 10,
		},
		"healthcheck": {
			"interval_minutes": 30,
			"timeout":          60,
			"workers":          20,
			"url":              "https://api.ipify.org",
			"status":           200,
			"headers":          []string{"User-Agent: Rota-HealthCheck/1.0"},
			"strict_tls":       false,
		},
		"proxy_cleanup": {
			"enabled":                false,
			"max_failed_days":        7,
			"min_success_rate":       0,
			"cleanup_interval_hours": 24,
		},
	}
}

// SeedDefaults inserts any default settings keys that don't exist yet. It is
// called once on startup (after migrations) and never overwrites existing
// values, so it is safe to run every boot.
func (r *SettingsRepository) SeedDefaults(ctx context.Context) error {
	return r.writeSettings(ctx, defaultSettings(), false)
}

// Reset resets all settings to their defaults, overwriting existing values.
func (r *SettingsRepository) Reset(ctx context.Context) error {
	return r.writeSettings(ctx, defaultSettings(), true)
}

// writeSettings upserts each key atomically. When overwrite is false, existing
// keys are left untouched (seed); when true, they are replaced (reset).
func (r *SettingsRepository) writeSettings(ctx context.Context, values map[string]map[string]any, overwrite bool) error {
	onConflict := "DO NOTHING"
	if overwrite {
		onConflict = "DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()"
	}
	query := `INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, NOW()) ON CONFLICT (key) ` + onConflict

	return pgx.BeginFunc(ctx, r.db.Pool, func(tx pgx.Tx) error {
		for key, value := range values {
			valueJSON, err := json.Marshal(value)
			if err != nil {
				return fmt.Errorf("failed to marshal default for %q: %w", key, err)
			}
			if _, err := tx.Exec(ctx, query, key, string(valueJSON)); err != nil {
				return fmt.Errorf("failed to write setting %q: %w", key, err)
			}
		}
		return nil
	})
}

// Helper functions to convert between Settings struct and map

// mapToSettings decodes the stored values over the defaults, so a field added
// after a key was first seeded reads as its default rather than zero.
func (r *SettingsRepository) mapToSettings(m map[string]map[string]any) (*models.Settings, error) {
	settings := &models.Settings{}
	for _, values := range []map[string]map[string]any{defaultSettings(), m} {
		settingsJSON, err := json.Marshal(values)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal settings map: %w", err)
		}
		if err := json.Unmarshal(settingsJSON, settings); err != nil {
			return nil, fmt.Errorf("failed to unmarshal settings: %w", err)
		}
	}
	return settings, nil
}

func (r *SettingsRepository) settingsToMap(s *models.Settings) map[string]map[string]any {
	m := make(map[string]map[string]any)

	// Convert struct to JSON and then to map
	settingsJSON, _ := json.Marshal(s)
	var settingsMap map[string]any
	json.Unmarshal(settingsJSON, &settingsMap)

	for key, value := range settingsMap {
		if valueMap, ok := value.(map[string]any); ok {
			m[key] = valueMap
		}
	}

	return m
}
