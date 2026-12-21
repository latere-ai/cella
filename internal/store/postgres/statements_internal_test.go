// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package postgres

import "testing"

// TestLabelsTextTakesForeignText: the labels column is written for a label
// that is not valid UTF-8, with the bad bytes replaced.
func TestLabelsTextTakesForeignText(t *testing.T) {
	got, err := labelsText(map[string]string{"b": "2", "a": "x\xff"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "{\"a\":\"x�\",\"b\":\"2\"}"; got != want {
		t.Errorf("labels = %s, want %s", got, want)
	}
}
