package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type persistedState struct {
	AutoPauseEnabled bool      `json:"auto_pause_enabled"`
	PauseActive      bool      `json:"pause_active"`
	PauseScheduled   bool      `json:"pause_scheduled,omitempty"`
	PausePermanent   bool      `json:"pause_permanent,omitempty"`
	PauseUntil       time.Time `json:"pause_until,omitempty"`
	PauseDuration    string    `json:"pause_duration,omitempty"`
	SavedHeatingProg string    `json:"saved_heating_program,omitempty"`
	SavedWaterProg   string    `json:"saved_water_program,omitempty"`
	SkipSchedUntil   time.Time `json:"skip_scheduled_until,omitempty"`

	BoostActive    bool      `json:"boost_active"`
	BoostBaseWT    string    `json:"boost_base_wt,omitempty"`
	BoostTargetWT  string    `json:"boost_target_wt,omitempty"`
	BoostStartedAt time.Time `json:"boost_started_at,omitempty"`
	LastBoostDone  time.Time `json:"last_boost_done,omitempty"`
}

func loadState(path string) (persistedState, error) {
	if path == "" {
		return persistedState{}, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return persistedState{}, nil
		}
		return persistedState{}, fmt.Errorf("read state %s: %w", path, err)
	}
	var st persistedState
	if err := json.Unmarshal(b, &st); err != nil {
		return persistedState{}, fmt.Errorf("parse state %s: %w", path, err)
	}
	return st, nil
}

func saveState(path string, st persistedState) error {
	if path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir state dir %s: %w", dir, err)
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".hoval_state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp state file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename state file: %w", err)
	}
	return nil
}
