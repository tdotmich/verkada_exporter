package verkada

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"
)

// parseNumber reads a JSON value as a finite number. Verkada sends some numbers as JSON
// numbers (20.8), some as strings ("1700000000") and some flags as booleans (true).
// It returns false for null, empty, non-finite (NaN/Inf), or text values.
func parseNumber(raw json.RawMessage) (float64, bool) {
	text := strings.TrimSpace(string(raw))
	text = strings.Trim(text, `"`)

	switch text {
	case "", "null":
		return 0, false
	case "true":
		return 1, true
	case "false":
		return 0, true
	}

	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}

	return value, true
}

// parseTimestamp reads a Verkada timestamp as Unix seconds. It handles Unix epoch
// seconds, milliseconds, microseconds, nanoseconds, and ISO 8601 / RFC3339 strings.
func parseTimestamp(raw json.RawMessage) (float64, bool) {
	if value, ok := parseNumber(raw); ok && value > 0 {
		switch {
		case value > 1e18:
			return value / 1e9, true
		case value > 1e15:
			return value / 1e6, true
		case value > 1e12:
			return value / 1e3, true
		default:
			return value, true
		}
	}

	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return 0, false
	}

	text = strings.TrimSpace(text)
	if text == "" {
		return 0, false
	}

	if ts, err := time.Parse(time.RFC3339Nano, text); err == nil {
		return float64(ts.UnixMilli()) / 1000.0, true
	}

	return 0, false
}

// parseOnlineStatus interprets boolean or recognized string online status fields.
// Unrecognized values return (false, false) so unknown states do not fire false offline alerts.
func parseOnlineStatus(raw json.RawMessage) (bool, bool) {
	text := strings.TrimSpace(string(raw))
	text = strings.Trim(text, `"`)
	if text == "" || text == "null" {
		return false, false
	}

	switch strings.ToLower(text) {
	case "true", "online", "live", "1":
		return true, true
	case "false", "offline", "0":
		return false, true
	default:
		return false, false
	}
}
