package main

import (
	"slices"
	"testing"
)

func TestParseCSVList(t *testing.T) {
	items := parseCSVList(" sensor-1, sensor-2,,sensor-1 ")

	expected := []string{"sensor-1", "sensor-2"}
	if !slices.Equal(items, expected) {
		t.Errorf("expected %v, got %v", expected, items)
	}

	if len(parseCSVList("")) != 0 {
		t.Error("expected no items for an empty flag")
	}
}
