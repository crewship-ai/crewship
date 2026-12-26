package api

import (
	"encoding/json"
	"fmt"
	"regexp"
)

var pageThemeColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// Appearance only: no arbitrary CSS, URLs, credentials or execution settings.
// An empty object resets to the SDK defaults; omitted keys inherit defaults.
func validateWorkspacePagesTheme(raw json.RawMessage) error {
	if len(raw) > 1024 {
		return fmt.Errorf("pages_theme exceeds 1 KiB")
	}
	var values map[string]string
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		return fmt.Errorf("pages_theme must be a color object")
	}
	allowed := map[string]bool{"accent": true, "background": true, "surface": true, "text": true, "muted": true, "border": true}
	for key, value := range values {
		if !allowed[key] || !pageThemeColor.MatchString(value) {
			return fmt.Errorf("pages_theme supports accent, background, surface, text, muted and border as #RRGGBB colors")
		}
	}
	return nil
}

// The changed colours alone, by the same rules. An empty object names no
// change; resetting is what `pages_theme: {}` is for.
func validateWorkspacePagesThemeChanges(raw json.RawMessage) error {
	if err := validateWorkspacePagesTheme(raw); err != nil {
		return fmt.Errorf("pages_theme_changes: %w", err)
	}
	var values map[string]string
	if err := json.Unmarshal(raw, &values); err != nil || len(values) == 0 {
		return fmt.Errorf("pages_theme_changes must name at least one color")
	}
	return nil
}

// mergeWorkspacePagesTheme lays the changed colours over the stored ones. A
// stored value that does not validate counts as unset, as it does on read.
func mergeWorkspacePagesTheme(stored, changes json.RawMessage) (string, error) {
	theme := map[string]string{}
	if validateWorkspacePagesTheme(stored) == nil {
		if err := json.Unmarshal(stored, &theme); err != nil {
			return "", err
		}
	}
	if err := json.Unmarshal(changes, &theme); err != nil {
		return "", err
	}
	merged, err := json.Marshal(theme)
	return string(merged), err
}
