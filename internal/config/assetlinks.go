package config

import (
	"encoding/json"
	"errors"
	"strings"
)

// validAssetLinks checks that raw is a non-empty list of Digital Asset Links statements, each with
// a relation and a target.
func validAssetLinks(raw string) error {
	var statements []*struct {
		Relation []string       `json:"relation"`
		Target   map[string]any `json:"target"`
	}
	bad := json.Unmarshal([]byte(raw), &statements) != nil || len(statements) == 0
	for _, st := range statements {
		if st == nil || len(st.Relation) == 0 || len(st.Target) == 0 {
			bad = true
			break
		}
		for _, rel := range st.Relation {
			bad = bad || strings.TrimSpace(rel) == ""
		}
	}
	if bad {
		return errors.New("KY_ANDROID_ASSETLINKS_JSON must be a non-empty JSON array of Digital Asset Links statements")
	}
	return nil
}
