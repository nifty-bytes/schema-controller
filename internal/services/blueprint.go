package services

import (
	"encoding/json"
	"fmt"

	"github.com/nifty-bytes/schema-controller/internal/models"
	"go.yaml.in/yaml/v4"
)

// blueprint is the part of blueprint.yaml the controller reads.
type blueprint struct {
	// Database is the top-level `database:` key; nil when there is none.
	Database *models.Database
	// Databases is the top-level `databases:` list: extra databases whose
	// schema another app publishes.
	Databases []models.Database
}

// readBlueprint reads the top-level `database:` and `databases:` keys of blueprint.yaml.
func readBlueprint(raw []byte) (blueprint, error) {
	var bp struct {
		Database  map[string]any   `yaml:"database"`
		Databases []map[string]any `yaml:"databases"`
	}
	var out blueprint
	if err := yaml.Unmarshal(raw, &bp); err != nil {
		return out, fmt.Errorf("blueprint.yaml: %w", err)
	}
	if bp.Database != nil {
		var db models.Database
		if err := viaJSON(bp.Database, &db); err != nil {
			return out, fmt.Errorf("blueprint.yaml database: %w", err)
		}
		out.Database = &db
	}
	for i, d := range bp.Databases {
		var db models.Database
		if err := viaJSON(d, &db); err != nil {
			return out, fmt.Errorf("blueprint.yaml databases[%d]: %w", i, err)
		}
		out.Databases = append(out.Databases, db)
	}
	return out, nil
}

// viaJSON round-trips through JSON so the field names match the models' tags.
func viaJSON(in any, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// componentTags reads the deploy's components map (`{web: {}, auth: {tag: abc}}`)
// and returns each component's tag override. Components without one are left out.
func componentTags(raw []byte) (map[string]string, error) {
	var m map[string]struct {
		Tag any `yaml:"tag"`
	}
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("components: %w", err)
	}
	out := map[string]string{}
	for name, c := range m {
		if c.Tag != nil {
			out[name] = fmt.Sprint(c.Tag)
		}
	}
	return out, nil
}
