// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package store

// Remembered is how many objects the bridge holds a version and a phase of.
func (c *Controlled) Remembered() (versions, phases int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.versions), len(c.phases)
}
