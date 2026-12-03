package platform

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// netProfile is one Windows network connection profile as emitted by the
// NetworkWarnings PowerShell script (Get-NetConnectionProfile).
type netProfile struct {
	Name     string `json:"Name"`
	Category string `json:"Category"` // "Public", "Private", "DomainAuthenticated" (or 0/1/2)
}

// parseNetProfiles decodes the JSON printed by ConvertTo-Json: an array, a single
// object (PowerShell unrolls one-element arrays in some versions), null or nothing.
func parseNetProfiles(data []byte) ([]netProfile, error) {
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return nil, nil
	}
	switch data[0] {
	case '[':
		var raw []json.RawMessage
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, fmt.Errorf("parse network profiles: %w", err)
		}
		out := make([]netProfile, 0, len(raw))
		for _, r := range raw {
			p, err := decodeNetProfile(r)
			if err != nil {
				return nil, err
			}
			out = append(out, p)
		}
		return out, nil
	case '{':
		p, err := decodeNetProfile(data)
		if err != nil {
			return nil, err
		}
		return []netProfile{p}, nil
	default:
		return nil, errors.New("parse network profiles: unexpected output")
	}
}

// decodeNetProfile decodes one profile object, accepting a string or numeric Category.
func decodeNetProfile(data []byte) (netProfile, error) {
	var raw struct {
		Name     any `json:"Name"`
		Category any `json:"Category"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return netProfile{}, fmt.Errorf("parse network profile: %w", err)
	}
	return netProfile{Name: jsonScalar(raw.Name), Category: jsonScalar(raw.Category)}, nil
}

// jsonScalar renders a decoded JSON scalar as a string ("" for null/objects).
func jsonScalar(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return fmt.Sprintf("%g", t)
	case bool:
		return fmt.Sprint(t)
	default:
		return ""
	}
}

// publicNetworkWarnings returns one warning per distinct network whose category is
// Public (NetworkCategory 0).
func publicNetworkWarnings(profiles []netProfile) []string {
	var warnings []string
	seen := map[string]bool{}
	for _, p := range profiles {
		if !strings.EqualFold(strings.TrimSpace(p.Category), "Public") && strings.TrimSpace(p.Category) != "0" {
			continue
		}
		name := singleLine(sanitizeText(p.Name, 80))
		if name == "" {
			name = "Unidentified network"
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		warnings = append(warnings, fmt.Sprintf("Your network \"%s\" is set to Public, so other devices can't see this PC. Set it to Private in Settings → Network & Internet.", name))
	}
	return warnings
}
