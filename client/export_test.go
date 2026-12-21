// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"testing"
	"time"
)

// ShortenFirstByte gives the clients a test builds after it a first-byte
// deadline of d, so a case that outlives the deadline takes no ten seconds.
func ShortenFirstByte(t *testing.T, d time.Duration) {
	t.Helper()
	was := firstByteTimeout
	firstByteTimeout = d
	t.Cleanup(func() { firstByteTimeout = was })
}
