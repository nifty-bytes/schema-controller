package services

import (
	"encoding/json"
	"fmt"

	"github.com/nifty-bytes/schema-controller/internal/models"
	"go.yaml.in/yaml/v4"
)

// databaseFromBlueprint reads the top-level `database:` key of blueprint.yaml.
// ok is false when the blueprint has none.
func databaseFromBlueprint(raw []byte) (db models.Database, ok bool, err error) {
	var bp struct {
		Database map[string]any `yaml:"database"`
	}
	if err := yaml.Unmarshal(raw, &bp); err != nil {
		return db, false, fmt.Errorf("blueprint.yaml: %w", err)
	}
	if bp.Database == nil {
		return db, false, nil
	}
	// Round-trip through JSON so the field names match models.Database's tags.
	b, err := json.Marshal(bp.Database)
	if err != nil {
		return db, false, fmt.Errorf("blueprint.yaml database: %w", err)
	}
	if err := json.Unmarshal(b, &db); err != nil {
		return db, false, fmt.Errorf("blueprint.yaml database: %w", err)
	}
	return db, true, nil
}
